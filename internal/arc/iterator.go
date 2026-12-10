package arc

import (
	"container/heap"
	"sort"
)

// iterEntry 是一条带版本号的内部条目。
type iterEntry struct {
	k   internalKey
	v   []byte
	del bool
}

// iterator 是按 internalKey 升序的只前向迭代器，用于刷盘、压实与扫描，
// 避免把整层数据物化到内存。
type iterator interface {
	valid() bool
	entry() iterEntry
	next() error
	seek(k internalKey) error
	err() error
	close()
}

// memIter 把跳表快照成切片后迭代。单个 memtable 受 MemtableSize 限制（默认 4MB），
// 物化成本有界；跳表本身不支持并发安全的增量游标。
type memIter struct {
	es []iterEntry
	i  int
	ve error
}

func newMemIter(m *memtable) *memIter {
	it := &memIter{es: make([]iterEntry, 0, 64)}
	if m != nil {
		m.walk(func(k internalKey, v []byte, del bool) bool {
			it.es = append(it.es, iterEntry{k: k, v: v, del: del})
			return true
		})
	}
	return it
}

// newMemLiveIter 直接沿着跳表节点走，**不预先把整张 memtable 复制成数组**。
//
// 为什么要有这个：原来的 newMemIter 每次构造都把 memtable 里所有条目拷进
// []iterEntry。memtable 攒到 150 万条倒排键时，一次 Scan 就是 150 万次结构体拷贝 +
// 一个巨大的切片分配；而 SQL 的一次全表扫要 98 次 Scan（每页 512 条），
// 于是一次「带 WHERE 的 SELECT」变成 1.5 亿次拷贝——实测 5 万行表上的
// MATCH 查询 12 秒，CPU profile 里 memtable.walk + memmove + GC 占了 80%。
//
// 遍历期间持 memtable 读锁（跳表插入会改 next 指针，不持锁就是 data race）。
// 一次 Scan 只走一页（512 条），持锁时间在微秒级；写路径本来就是单线程 + fsync，
// 这点读锁不会成为瓶颈。刷盘/迁移这类「要长期遍历」的路径继续用快照式的 newMemIter。
type memLiveIter struct {
	m      *memtable
	cur    *memNode
	locked bool
}

func newMemLiveIter(m *memtable) *memLiveIter {
	it := &memLiveIter{m: m}
	if m != nil {
		m.mu.RLock()
		it.locked = true
		it.cur = m.head.next[0]
	}
	return it
}

func (it *memLiveIter) valid() bool { return it.cur != nil }

func (it *memLiveIter) entry() iterEntry {
	return iterEntry{k: it.cur.key, v: it.cur.val, del: it.cur.del}
}

func (it *memLiveIter) next() error {
	if it.cur != nil {
		it.cur = it.cur.next[0]
	}
	return nil
}

func (it *memLiveIter) seek(k internalKey) error {
	if it.m != nil && it.locked {
		it.cur = it.m.seekLocked(k)
	}
	return nil
}

func (it *memLiveIter) err() error { return nil }

func (it *memLiveIter) close() {
	if it.locked {
		it.locked = false
		it.m.mu.RUnlock()
	}
}

func (it *memIter) valid() bool { return it.ve == nil && it.i < len(it.es) }
func (it *memIter) entry() iterEntry {
	return it.es[it.i]
}
func (it *memIter) next() error {
	if it.i < len(it.es) {
		it.i++
	}
	return nil
}

// seek 二分定位到第一个 >= k 的条目。
func (it *memIter) seek(k internalKey) error {
	it.i = sort.Search(len(it.es), func(i int) bool { return cmpKey(it.es[i].k, k) >= 0 })
	return nil
}
func (it *memIter) err() error { return it.ve }
func (it *memIter) close()     {}

// sstIter 逐块顺序遍历一个 SSTable，同一时刻只持有一个块。
type sstIter struct {
	r    *sstReader
	bi   int
	dec  *blockDecoder
	cur  iterEntry
	ok   bool
	verr error
}

func newSSTIter(r *sstReader) *sstIter {
	it := &sstIter{r: r}
	if err := it.fill(); err != nil {
		it.verr = err
	}
	return it
}

// fill 从当前块或下一个块里取出一个条目。
func (it *sstIter) fill() error {
	for {
		if it.dec == nil || len(it.dec.buf) == 0 {
			if it.bi >= len(it.r.index) {
				it.ok = false
				return nil
			}
			b, err := it.r.readBlock(it.r.index[it.bi])
			if err != nil {
				return err
			}
			it.bi++
			it.dec = &blockDecoder{buf: b}
		}
		e, ok, err := it.dec.next()
		if err != nil {
			return err
		}
		if !ok {
			it.dec = nil
			continue
		}
		it.cur, it.ok = e, true
		return nil
	}
}

func (it *sstIter) valid() bool { return it.verr == nil && it.ok }
func (it *sstIter) entry() iterEntry {
	return it.cur
}
func (it *sstIter) next() error {
	if it.verr != nil {
		return it.verr
	}
	if err := it.fill(); err != nil {
		it.verr = err
		it.ok = false
		return err
	}
	return nil
}
func (it *sstIter) err() error { return it.verr }

// seek 先用索引块二分定位块，再在块内找到第一个 >= k 的条目；
// 没有 seek 时范围扫描要从每个文件头开始翻，代价与文件大小成正比。
func (it *sstIter) seek(k internalKey) error {
	if it.verr != nil {
		return it.verr
	}
	lo, hi := 0, len(it.r.index)
	for lo < hi {
		mid := (lo + hi) / 2
		if cmpKey(it.r.index[mid].last, k) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	it.bi = lo
	it.dec = nil
	it.ok = false
	for {
		if err := it.fill(); err != nil {
			it.verr = err
			return err
		}
		if !it.ok {
			return nil
		}
		if cmpKey(it.cur.k, k) >= 0 {
			return nil
		}
	}
}
func (it *sstIter) close() { it.dec = nil }

// mergeIter 把多个有序迭代器归并成一条有序流。
// dedupe 为 true 时，完全相同的内部键（同一 user + 同一 ts）只保留一份，
// 这是压实合并重叠文件时必须的语义。
type mergeIter struct {
	its    []iterator
	h      iterHeap
	cur    iterEntry
	ok     bool
	verr   error
	dedupe bool
	last   internalKey
	seen   bool
}

func newMergeIter(its []iterator, dedupe bool) *mergeIter {
	m := &mergeIter{its: its, dedupe: dedupe, h: iterHeap{its: its}}
	for i, it := range its {
		if it.err() != nil {
			m.verr = it.err()
			return m
		}
		if it.valid() {
			m.h.idx = append(m.h.idx, i)
		}
	}
	heap.Init(&m.h)
	// 先把第一条推进来，valid() 才有意义。
	if m.verr == nil {
		m.verr = m.advance()
	}
	return m
}

// advance 取堆顶并补位，必要时跳过重复内部键。
func (m *mergeIter) advance() error {
	for {
		if m.h.Len() == 0 {
			m.ok = false
			return nil
		}
		idx := heap.Pop(&m.h).(int)
		it := m.its[idx]
		e := it.entry()
		if err := it.next(); err != nil {
			return err
		}
		if it.valid() {
			heap.Push(&m.h, idx)
		}
		if m.dedupe && m.seen && cmpKey(m.last, e.k) == 0 {
			continue
		}
		if m.dedupe {
			m.last, m.seen = e.k, true
		}
		m.cur, m.ok = e, true
		return nil
	}
}

func (m *mergeIter) valid() bool { return m.verr == nil && m.ok }
func (m *mergeIter) entry() iterEntry {
	return m.cur
}

// seek 把全部子迭代器定位到 k，再把堆重建一次。
func (m *mergeIter) seek(k internalKey) error {
	if m.verr != nil {
		return m.verr
	}
	m.h.idx = m.h.idx[:0]
	m.seen = false
	for i, it := range m.its {
		if err := it.seek(k); err != nil {
			m.verr = err
			m.ok = false
			return err
		}
		if it.valid() {
			m.h.idx = append(m.h.idx, i)
		}
	}
	heap.Init(&m.h)
	m.ok = false
	if err := m.advance(); err != nil {
		m.verr = err
		return err
	}
	return nil
}

func (m *mergeIter) next() error {
	if m.verr != nil {
		return m.verr
	}
	if err := m.advance(); err != nil {
		m.verr = err
		m.ok = false
		return err
	}
	return nil
}
func (m *mergeIter) err() error { return m.verr }
func (m *mergeIter) close() {
	for _, it := range m.its {
		it.close()
	}
}

// iterHeap 是按「当前条目内部键」排序的最小堆，堆里存的是迭代器下标。
type iterHeap struct {
	its []iterator
	idx []int
}

func (h *iterHeap) Len() int { return len(h.idx) }
func (h *iterHeap) Less(i, j int) bool {
	return cmpKey(h.its[h.idx[i]].entry().k, h.its[h.idx[j]].entry().k) < 0
}
func (h *iterHeap) Swap(i, j int) { h.idx[i], h.idx[j] = h.idx[j], h.idx[i] }
func (h *iterHeap) Push(x any)    { h.idx = append(h.idx, x.(int)) }
func (h *iterHeap) Pop() any {
	old := h.idx
	n := len(old)
	v := old[n-1]
	h.idx = old[:n-1]
	return v
}
