package arc

import (
	"math/rand"
	"sync"
)

const (
	skipMaxHeight = 12
	skipP         = 0.25
)

type memNode struct {
	key  internalKey
	val  []byte
	del  bool
	next [skipMaxHeight]*memNode
}

// memtable 是跳表实现的按内部键有序的内存表，支持并发读、单写。
type memtable struct {
	mu    sync.RWMutex
	head  *memNode
	bytes int
	count int
	rnd   *rand.Rand
}

func newMemtable() *memtable {
	return &memtable{head: &memNode{}, rnd: rand.New(rand.NewSource(rand.Int63()))}
}

func (m *memtable) randomHeight() int {
	h := 1
	for h < skipMaxHeight && m.rnd.Float64() < skipP {
		h++
	}
	return h
}

// put 插入或覆盖同一内部键（user+ts 相同视为同一版本）。
func (m *memtable) put(key internalKey, val []byte, del bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var update [skipMaxHeight]*memNode
	x := m.head
	for i := skipMaxHeight - 1; i >= 0; i-- {
		for x.next[i] != nil && cmpKey(x.next[i].key, key) < 0 {
			x = x.next[i]
		}
		update[i] = x
	}
	if n := update[0].next[0]; n != nil && n.key == key {
		m.bytes += len(val) - len(n.val)
		n.val, n.del = val, del
		return
	}
	h := m.randomHeight()
	n := &memNode{key: key, val: val, del: del}
	for i := 0; i < h; i++ {
		n.next[i] = update[i].next[i]
		update[i].next[i] = n
	}
	m.bytes += len(key.user) + len(val) + 24
	m.count++
}

// get 返回 user 在 ts 快照下可见的最新版本。
func (m *memtable) get(user string, ts uint64) (val []byte, del, ok bool) {
	v, _, del, ok := m.getV(user, ts)
	return v, del, ok
}

// getV 与 get 相同，但额外返回命中的版本号（条件写与 X-Arc-Ts 需要它）。
func (m *memtable) getV(user string, ts uint64) (val []byte, ets uint64, del, ok bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	target := internalKey{user: user, ts: ts}
	x := m.head
	for i := skipMaxHeight - 1; i >= 0; i-- {
		for x.next[i] != nil && cmpKey(x.next[i].key, target) < 0 {
			x = x.next[i]
		}
	}
	n := x.next[0]
	if n != nil && n.key.user == user {
		return n.val, n.key.ts, n.del, true
	}
	return nil, 0, false, false
}

// walk 按内部键顺序遍历，fn 返回 false 时停止。
func (m *memtable) walk(fn func(k internalKey, val []byte, del bool) bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for n := m.head.next[0]; n != nil; n = n.next[0] {
		if !fn(n.key, n.val, n.del) {
			return
		}
	}
}

// seekLocked 返回第一个 key >= target 的节点。调用方必须已持有 m.mu 的读锁：
// 同一个 RWMutex 上再 RLock 一次，在有写者排队时会自锁死。
func (m *memtable) seekLocked(target internalKey) *memNode {
	x := m.head
	for lvl := skipMaxHeight - 1; lvl >= 0; lvl-- {
		for x.next[lvl] != nil && cmpKey(x.next[lvl].key, target) < 0 {
			x = x.next[lvl]
		}
	}
	return x.next[0]
}

func (m *memtable) size() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.bytes
}
