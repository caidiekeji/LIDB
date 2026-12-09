package arc

import (
	"errors"
	"fmt"
)

// Tx 是一次 Update 内部的事务上下文：读的是「已提交的最新状态 + 自己未提交的写」，
// 写只进缓冲区，fn 返回 nil 后由 Update 一次性提交。
//
// 限制（有意为之，不是没做完）：
//   - 只提供点查，不提供 Scan。fn 执行期间持有 d.mu 写锁，把大范围扫描放进来会挡住所有读；
//   - 不支持嵌套 Update（会自死锁），也不支持在 fn 里调 DB.Put/Delete；
//   - 不做多版本并发控制回滚：fn 报错就没有提交，已经分配的 ts 也不复用（不提交就没有 ts）。
type Tx struct {
	ts   uint64
	read func(key string) (val []byte, ts uint64, del, ok bool, err error)
	ops  []op
}

// Get 读取一个键。不存在或已删除返回 ErrNotFound（ts=0）。
func (t *Tx) Get(key string) ([]byte, uint64, error) {
	for i := len(t.ops) - 1; i >= 0; i-- {
		o := t.ops[i]
		if o.key != key {
			continue
		}
		if o.del {
			return nil, 0, ErrNotFound
		}
		return t.ops[i].val, t.ts, nil
	}
	v, ts, del, ok, err := t.read(key)
	if err != nil {
		return nil, 0, err
	}
	if !ok || del {
		return nil, 0, ErrNotFound
	}
	return v, ts, nil
}

// Put 写入一个键值。值在提交时拷贝，调用方可以复用缓冲区。
func (t *Tx) Put(key string, val []byte) {
	t.ops = append(t.ops, op{key: key, val: val})
}

// Delete 写入墓碑。
func (t *Tx) Delete(key string) {
	t.ops = append(t.ops, op{key: key, del: true})
}

// Ts 返回本次事务将使用的提交版本号（提交前即可读，供幂等键记录）。
func (t *Tx) Ts() uint64 { return t.ts }

// Ops 返回本次事务累积的操作数，仅供调用方做「空事务直接返回」这类判断。
func (t *Tx) Ops() int { return len(t.ops) }

// Update 在一个写者临界区里执行 fn，把 fn 产生的写一次性提交（同一 ts、同一条 WAL 记录）。
//
// 为什么需要它：引擎原来的「读旧值 → 算索引改动 → 提交」是两段，两个并发写同一 id 时会留下
// 指向旧值的索引键；多键原子写、条件写（CAS）、TTL 元数据与记录的一致性也都要求读和写落在同一临界区。
//
// 代价：fn 里的点查若未命中内存可能触发 SST 冷读，这期间持有写锁会挡住并发读。
// 单键/十键级别的读是微秒量级；不要把重活放进 fn。
func (d *DB) Update(fn func(tx *Tx) error) (uint64, error) {
	d.writeMu.Lock()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		d.writeMu.Unlock()
		return 0, errors.New("arc: db closed")
	}
	// 与 write() 同一套背压：后台刷盘失败或内存表超硬上限时，事务写也必须被挡回。
	// 少了这一处，只有 REST 单键写会被限流，SQL 写仍能一路把内存吃光。
	if err := d.admitWriteLocked(); err != nil {
		d.mu.Unlock()
		d.writeMu.Unlock()
		return 0, err
	}
	prev := d.man.LastTs
	ts := prev + 1
	tx := &Tx{ts: ts, read: func(key string) ([]byte, uint64, bool, bool, error) {
		return lookup(d.mem, d.imm, d.levels, key, prev)
	}}
	if err := fn(tx); err != nil {
		d.mu.Unlock()
		d.writeMu.Unlock()
		return 0, err
	}
	if len(tx.ops) == 0 {
		d.mu.Unlock()
		d.writeMu.Unlock()
		return prev, nil
	}
	ops := tx.ops
	w := d.wal
	d.mu.Unlock()

	target, err := w.append(ts, ops)
	if err != nil {
		d.writeMu.Unlock()
		return 0, err
	}

	d.mu.Lock()
	size := d.applyOps(ts, ops)
	d.man.LastTs = ts
	d.sampleTsLocked(ts)
	d.mu.Unlock()
	d.writeMu.Unlock()

	// 与 write 一样：放开写锁后再 fsync，别的写者的提交会被同一次 fsync 覆盖（组提交）。
	if err := w.syncAt(target); err != nil {
		return ts, fmt.Errorf("%w: %v (this commit is visible to readers but not confirmed durable; the engine now rejects writes until restart)", ErrWALSyncFailed, err)
	}
	// 半同步与 write() 同一条语义：本地已持久化，副本没确认就把这件事报给调用方。
	if d.opts.SyncAck != nil {
		if aerr := d.opts.SyncAck(ts); aerr != nil {
			return ts, fmt.Errorf("%w: %v (this commit IS durable on the primary and visible to readers; retrying the same write will apply it twice)", ErrReplicaAckTimeout, aerr)
		}
	}
	d.afterCommit(size)
	return ts, nil
}

// GetVersioned 读取键的值与版本号，墓碑返回 ErrNotFound。
//
// 返回的切片是调用方独占的副本：SST 读路径会把解压后的块缓存在 block cache 里，
// 直接把块内的切片交出去，调用方一改就把缓存里的数据改了（是被缓存持有，
// 不是 Go GC 的 UAF）。拷贝一份代价是一次 memcpy，换掉整类「越读越坏」的问题。
func (s *Snapshot) GetVersioned(key string) ([]byte, uint64, error) {
	if err := s.checkHistory(); err != nil {
		return nil, 0, err
	}
	d := s.db
	d.mu.RLock()
	val, ts, del, ok, err := lookup(d.mem, d.imm, d.levels, key, s.ts)
	d.mu.RUnlock()
	if err != nil {
		return nil, 0, err
	}
	if !ok || del {
		return nil, 0, ErrNotFound
	}
	return append([]byte(nil), val...), ts, nil
}
