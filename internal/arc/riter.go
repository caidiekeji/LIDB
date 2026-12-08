package arc

import (
	"container/heap"
	"fmt"
	"sort"
)

// 反向迭代：降序列表、以及「取最近 N 条」都要求从大到小扫。
// 正向链路（刷盘、压实、Scan）完全不受影响，这里只读存量数据。
//
// 语义与正向对齐：内部键顺序是「user 升序、ts 降序」，反着走就是「user 降序、ts 升序」。
// 因此同一个 user key 的多版本会从小到大依次出现，可见版本是「ts ≤ 快照的最大那个」，
// 也就是这组里最后一个满足条件的——ScanBack 里按 user 分组后再挑。

type riter interface {
	valid() bool
	entry() iterEntry
	prev() error
	// seekLast 定位到最后一个「内部键 < k」的条目。
	seekLast(k internalKey) error
	// seekEnd 定位到本数据源的最后一个条目（范围无上界时用）。
	seekEnd() error
	err() error
	close()
}

// memRiter 在内存表快照切片上反向走；单个内存表受 MemtableSize 限制，物化成本有界。
type memRiter struct {
	es []iterEntry
	i  int
}

func newMemRiter(m *memtable) *memRiter {
	r := &memRiter{es: make([]iterEntry, 0, 64)}
	if m != nil {
		m.walk(func(k internalKey, v []byte, del bool) bool {
			r.es = append(r.es, iterEntry{k: k, v: v, del: del})
			return true
		})
	}
	r.i = len(r.es) - 1
	return r
}

func (r *memRiter) valid() bool      { return r.i >= 0 && r.i < len(r.es) }
func (r *memRiter) entry() iterEntry { return r.es[r.i] }
func (r *memRiter) prev() error {
	r.i--
	return nil
}
func (r *memRiter) seekLast(k internalKey) error {
	// 第一个 >= k 的位置往前一步，就是最后一个 < k。
	pos := sort.Search(len(r.es), func(i int) bool { return cmpKey(r.es[i].k, k) >= 0 })
	r.i = pos - 1
	return nil
}
func (r *memRiter) seekEnd() error {
	r.i = len(r.es) - 1
	return nil
}
func (r *memRiter) err() error { return nil }
func (r *memRiter) close()     {}

// sstRiter 反向遍历一个 SSTable：按需把一个块完整解码成切片，再在块内倒着走。
// 块很小（4KB），代价可控；换来的是不需要为「反向」再实现一套流式块解码。
type sstRiter struct {
	r    *sstReader
	bi   int // 当前块下标
	es   []iterEntry
	i    int
	cur  iterEntry
	ok   bool
	verr error
}

func newSSTRiter(r *sstReader) *sstRiter {
	it := &sstRiter{r: r}
	if err := it.seekEnd(); err != nil {
		it.verr = err
	}
	return it
}

func (it *sstRiter) loadBlock(bi int) error {
	b, err := it.r.readBlock(it.r.index[bi])
	if err != nil {
		return err
	}
	dec := &blockDecoder{buf: b}
	es := make([]iterEntry, 0, 32)
	for {
		e, ok, err := dec.next()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		es = append(es, e)
	}
	it.bi, it.es = bi, es
	return nil
}

func (it *sstRiter) valid() bool { return it.verr == nil && it.ok }

func (it *sstRiter) entry() iterEntry { return it.cur }

// step 把游标退一格，必要时切到前一个块。
func (it *sstRiter) step() error {
	if it.i > 0 {
		it.i--
		it.cur, it.ok = it.es[it.i], true
		return nil
	}
	if it.bi == 0 {
		it.ok = false
		return nil
	}
	if err := it.loadBlock(it.bi - 1); err != nil {
		return err
	}
	it.i = len(it.es) - 1
	it.cur, it.ok = it.es[it.i], true
	return nil
}

func (it *sstRiter) prev() error {
	if !it.ok {
		return nil
	}
	return it.step()
}

func (it *sstRiter) seekEnd() error {
	if it.verr != nil {
		return it.verr
	}
	if len(it.r.index) == 0 {
		it.ok = false
		return nil
	}
	if err := it.loadBlock(len(it.r.index) - 1); err != nil {
		it.verr = err
		return err
	}
	if len(it.es) == 0 {
		it.ok = false
		return nil
	}
	it.i = len(it.es) - 1
	it.cur, it.ok = it.es[it.i], true
	return nil
}

func (it *sstRiter) seekLast(k internalKey) error {
	if it.verr != nil {
		return it.verr
	}
	// 第一个「块尾 >= k」的块，可能包含最后一个 < k 的条目。
	lo := sort.Search(len(it.r.index), func(i int) bool {
		return cmpKey(it.r.index[i].last, k) >= 0
	})
	if lo >= len(it.r.index) {
		lo = len(it.r.index) - 1
	}
	for bi := lo; bi >= 0; bi-- {
		if err := it.loadBlock(bi); err != nil {
			it.verr = err
			return err
		}
		pos := sort.Search(len(it.es), func(i int) bool { return cmpKey(it.es[i].k, k) >= 0 })
		if pos > 0 {
			it.i = pos - 1
			it.cur, it.ok = it.es[it.i], true
			return nil
		}
	}
	it.ok = false
	return nil
}

func (it *sstRiter) err() error { return it.verr }
func (it *sstRiter) close()     { it.es = nil }

// mergeRiter 把多个反向迭代器归并成一条降序流（最大堆）。
type mergeRiter struct {
	its  []riter
	h    riterHeap
	cur  iterEntry
	ok   bool
	verr error
}

func newMergeRiter(its []riter) *mergeRiter {
	m := &mergeRiter{its: its, h: riterHeap{its: its}}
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
	if m.verr == nil {
		m.advance()
	}
	return m
}

func (m *mergeRiter) advance() {
	if m.h.Len() == 0 {
		m.ok = false
		return
	}
	idx := heap.Pop(&m.h).(int)
	it := m.its[idx]
	m.cur, m.ok = it.entry(), true
	if err := it.prev(); err != nil {
		m.verr = err
		return
	}
	if it.valid() {
		heap.Push(&m.h, idx)
	}
}

func (m *mergeRiter) valid() bool      { return m.verr == nil && m.ok }
func (m *mergeRiter) entry() iterEntry { return m.cur }
func (m *mergeRiter) prev() error {
	if m.verr != nil {
		return m.verr
	}
	m.advance()
	return m.verr
}
func (m *mergeRiter) seekLast(k internalKey) error {
	m.h.idx = m.h.idx[:0]
	for i, it := range m.its {
		if err := it.seekLast(k); err != nil {
			m.verr = err
			m.ok = false
			return err
		}
		if it.valid() {
			m.h.idx = append(m.h.idx, i)
		}
	}
	heap.Init(&m.h)
	m.advance()
	return m.verr
}
func (m *mergeRiter) seekEnd() error {
	m.h.idx = m.h.idx[:0]
	for i, it := range m.its {
		if err := it.seekEnd(); err != nil {
			m.verr = err
			m.ok = false
			return err
		}
		if it.valid() {
			m.h.idx = append(m.h.idx, i)
		}
	}
	heap.Init(&m.h)
	m.advance()
	return m.verr
}
func (m *mergeRiter) err() error { return m.verr }
func (m *mergeRiter) close() {
	for _, it := range m.its {
		it.close()
	}
}

type riterHeap struct {
	its []riter
	idx []int
}

func (h *riterHeap) Len() int { return len(h.idx) }
func (h *riterHeap) Less(i, j int) bool {
	// 降序流：内部键大的先出。
	return cmpKey(h.its[h.idx[i]].entry().k, h.its[h.idx[j]].entry().k) > 0
}
func (h *riterHeap) Swap(i, j int) { h.idx[i], h.idx[j] = h.idx[j], h.idx[i] }
func (h *riterHeap) Push(x any)    { h.idx = append(h.idx, x.(int)) }
func (h *riterHeap) Pop() any {
	old := h.idx
	n := len(old)
	v := old[n-1]
	h.idx = old[:n-1]
	return v
}

// ScanBack 在 [prefix, prefixEnd(prefix)) 内按键**降序**返回可见键值，
// before 非空时只返回严格小于 before 的键（降序游标）。
//
// 可见性：同一个 user key 的多版本在降序流里按 ts 升序出现，取「ts ≤ 快照的最大者」。
func (s *Snapshot) ScanBack(prefix, before string, limit int) ([]KV, error) {
	if prefix == "" {
		return nil, fmt.Errorf("arc: ScanBack requires a prefix")
	}
	db := s.db
	mem, imm, levels, release := db.view()
	defer release()

	its := make([]riter, 0, 4+len(levels))
	if mem != nil {
		its = append(its, newMemRiter(mem))
	}
	if imm != nil {
		its = append(its, newMemRiter(imm))
	}
	for _, lvl := range levels {
		for _, r := range lvl {
			its = append(its, newSSTRiter(r))
		}
	}
	mi := newMergeRiter(its)
	defer mi.close()

	hi := prefixUpper(prefix)
	if hi == "" {
		hi = prefix + "\xff\xff\xff\xff"
	}
	upper := hi
	if before != "" && before < upper {
		upper = before
	}
	if err := mi.seekLast(internalKey{user: upper, ts: ^uint64(0)}); err != nil {
		return nil, err
	}

	out := make([]KV, 0, 32)
	// 同一个 user key 的版本会连续出现（ts 升序）：攒到换 key 时再决定哪个可见。
	var cand entry2
	for mi.valid() {
		e := mi.entry()
		if e.k.user < prefix {
			break // 降序，越过下界就可以停
		}
		if cand.ok && e.k.user != cand.user {
			if kv, keep := cand.pick(); keep {
				out = append(out, kv)
				if limit > 0 && len(out) >= limit {
					return out, nil
				}
			}
			cand = entry2{}
		}
		// 同一 key 的版本按 ts 升序到达：后来的更大，直接覆盖（ts > 快照的跳过）。
		if e.k.ts <= s.ts {
			cand = entry2{user: e.k.user, val: e.v, del: e.del, ok: true, ts: e.k.ts}
		}
		if err := mi.prev(); err != nil {
			return nil, err
		}
	}
	if cand.ok {
		if kv, keep := cand.pick(); keep {
			out = append(out, kv)
		}
	}
	if err := mi.err(); err != nil {
		return nil, err
	}
	return out, nil
}

type entry2 struct {
	user string
	val  []byte
	del  bool
	ok   bool
	ts   uint64
}

func (c entry2) pick() (KV, bool) {
	if c.del {
		return KV{}, false
	}
	return KV{Key: c.user, Value: append([]byte(nil), c.val...), Ts: c.ts}, true
}

// prefixUpper 返回前缀的上界（末字节进位）；全部为 0xff 时返回空串（表示无上界）。
func prefixUpper(p string) string {
	b := []byte(p)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1])
		}
	}
	return ""
}
