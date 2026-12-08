package arc

import (
	"container/list"
	"sync"
	"sync/atomic"
)

// blockCache 是 SSTable 数据块的 LRU 缓存。
//
// 冷读的瓶颈是每次 Get 都要 pread 一个 4KB 块；缓存命中后整个读路径只剩
// 「布隆判断 + 索引二分 + 内存解码」。键用 (文件号, 块偏移) 直接定位，不做字符串拼接，
// 避免高频读路径上的额外分配。
type blockCache struct {
	mu  sync.Mutex
	max int64
	cur int64
	ll  *list.List
	m   map[blockKey]*list.Element

	hits   atomic.Uint64
	misses atomic.Uint64
}

type blockKey struct {
	num uint64
	off int64
}

type blockEntry struct {
	key blockKey
	val []byte
}

func newBlockCache(maxBytes int64) *blockCache {
	if maxBytes <= 0 {
		return nil
	}
	return &blockCache{max: maxBytes, ll: list.New(), m: make(map[blockKey]*list.Element)}
}

func (c *blockCache) get(k blockKey) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	el, ok := c.m[k]
	if !ok {
		c.mu.Unlock()
		c.misses.Add(1)
		return nil, false
	}
	c.ll.MoveToFront(el)
	v := el.Value.(*blockEntry).val
	c.mu.Unlock()
	c.hits.Add(1)
	return v, true
}

func (c *blockCache) put(k blockKey, v []byte) {
	if c == nil || int64(len(v)) > c.max {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[k]; ok {
		c.ll.MoveToFront(el)
		return
	}
	el := c.ll.PushFront(&blockEntry{key: k, val: v})
	c.m[k] = el
	c.cur += int64(len(v))
	for c.cur > c.max {
		back := c.ll.Back()
		if back == nil {
			break
		}
		be := back.Value.(*blockEntry)
		c.ll.Remove(back)
		delete(c.m, be.key)
		c.cur -= int64(len(be.val))
	}
}

// drop 清掉某个文件的所有块（压实删文件时调用，避免陈旧块长期占内存）。
func (c *blockCache) drop(num uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, el := range c.m {
		if k.num != num {
			continue
		}
		be := el.Value.(*blockEntry)
		c.cur -= int64(len(be.val))
		c.ll.Remove(el)
		delete(c.m, k)
	}
}

func (c *blockCache) stats() (hits, misses uint64, bytes int64) {
	if c == nil {
		return 0, 0, 0
	}
	c.mu.Lock()
	b := c.cur
	c.mu.Unlock()
	return c.hits.Load(), c.misses.Load(), b
}
