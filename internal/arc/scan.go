package arc

import "time"

// KV 是一条键值对。Ts 是这条记录在当前视图里的版本号（提交序号）——
// 条件写要用它做「我基于哪一版改的」的比较基准，扫描路径必须带出来，
// 否则调用方只能写前重读，把读值到写回之间的并发更新覆盖掉。
type KV struct {
	Key   string
	Value []byte
	Ts    uint64
}

// Stats 是引擎运行态快照，用于指标展示。
type Stats struct {
	MemBytes   int
	Immutable  bool
	LevelFiles []int
	SSTFiles   int
	LastTs     uint64

	CacheHits   uint64
	CacheMisses uint64
	CacheBytes  int64
	Compactions uint64
	CompactMs   int64
	CompactOut  int64 // 压实累计写出的 SST 字节数

	// SyncErr 非空表示 WAL fsync 失败：引擎已拒绝新写（只读），必须重启恢复。
	// SyncFails 是累计次数（一次失败就进只读，所以正常只会是 1）。
	SyncErr   string
	SyncFails uint64
	// BgErr 非空表示后台刷盘/MANIFEST 失败，引擎已拒绝新写（只读）。
	BgErr      string
	FlushFails uint64 // 连续刷盘失败次数（成功后归零）
	CompactErr string // 最近一次压实失败原因：只影响空间与读放大，不阻断写
	RetainWAL  int    // 因元数据未提交而暂时不能删的 WAL 个数
	// EarliestTs 是历史回收边界：ts < EarliestTs 的旧版本已被丢弃，
	// 对它的历史读会报 ErrHistoryUnavailable。运维要能看到这个水位。
	EarliestTs uint64
	// TxPending 是还没补完的跨分片事务数（分片层填充，单库恒为 0）。
	TxPending int64
	// 快照的停写开销：导出快照期间持 writeMu 的时长（会挡住所有提交）。
	// 不暴露它，备份慢下来的唯一表现就是「业务偶发卡顿」，没人能定位到备份。
	SnapCount      uint64
	SnapStallMs    int64 // 累计停写毫秒
	SnapStallMaxMs int64 // 单次最长停写毫秒
}

// noteSnapshotStall 记录一次快照导出的停写时长。
func (d *DB) noteSnapshotStall(dur time.Duration) {
	ms := dur.Milliseconds()
	d.snapCount.Add(1)
	d.snapStallMs.Add(ms)
	for {
		old := d.snapStallMax.Load()
		if ms <= old || d.snapStallMax.CompareAndSwap(old, ms) {
			return
		}
	}
}

// Stats 返回当前引擎统计。
func (d *DB) Stats() Stats {
	d.mu.RLock()
	defer d.mu.RUnlock()
	st := Stats{MemBytes: d.mem.size(), Immutable: d.imm != nil, LastTs: d.man.LastTs,
		FlushFails: d.flushFails, RetainWAL: len(d.retainWAL), EarliestTs: d.man.EarliestTs,
		SyncFails: d.syncFails,
		SnapCount: d.snapCount.Load(), SnapStallMs: d.snapStallMs.Load(),
		SnapStallMaxMs: d.snapStallMax.Load()}
	if d.bgErr != nil {
		st.BgErr = d.bgErr.Error()
	}
	if d.syncErr != nil {
		st.SyncErr = d.syncErr.Error()
	}
	if d.compactErr != nil {
		st.CompactErr = d.compactErr.Error()
	}
	st.LevelFiles = make([]int, len(d.levels))
	for i, l := range d.levels {
		st.LevelFiles[i] = len(l)
		st.SSTFiles += len(l)
	}
	st.CacheHits, st.CacheMisses, st.CacheBytes = d.cache.stats()
	st.Compactions = d.compactions.Load()
	st.CompactMs = d.compactNano.Load() / int64(time.Millisecond)
	st.CompactOut = d.compactOut.Load()
	return st
}

// Snapshot 是某一提交序号上的只读视图；读不阻塞写，写不阻塞读。
type Snapshot struct {
	db *DB
	ts uint64
}

// NewSnapshot 创建当前最新提交序号的快照。
func (d *DB) NewSnapshot() *Snapshot { return &Snapshot{db: d, ts: d.LastTs()} }

// NewSnapshotAt 在历史提交序号上建快照（时间旅行读）。
// ts 超过当前最新序号时按最新处理——调用方拿到的 ts 一定来自本节点，
// 这种越界只可能出现在切主/重启之后，按最新读比报错更有用。
func (d *DB) NewSnapshotAt(ts uint64) *Snapshot {
	if last := d.LastTs(); ts == 0 || ts > last {
		ts = last
	}
	return &Snapshot{db: d, ts: ts}
}

// Ts 返回快照序号。
func (s *Snapshot) Ts() uint64 { return s.ts }

// Get 在快照内读取键。
func (s *Snapshot) Get(key string) ([]byte, error) {
	if err := s.checkHistory(); err != nil {
		return nil, err
	}
	return s.db.get(key, s.ts)
}

// checkHistory 拒绝读已经回收的历史。
// 这是「不静默降级」的关键一环：回收之后仍然返回成功，等于告诉调用方
// 「这个版本的库就长这样」，而真相是数据被删了。
func (s *Snapshot) checkHistory() error {
	d := s.db
	d.mu.RLock()
	earliest := d.man.EarliestTs
	d.mu.RUnlock()
	if earliest > 0 && s.ts < earliest {
		return ErrHistoryUnavailable
	}
	return nil
}

// EarliestTs 返回「还能读到的更老边界」：小于它的历史版本已被回收。
func (d *DB) EarliestTs() uint64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.man.EarliestTs
}

// Scan 在 [start, end) 范围内按键升序返回可见键值；limit<=0 表示不限。
// 实现为多源流式归并：内存表与各层文件各出一个迭代器，按内部键归并后
// 每个 user key 取首个可见版本，内存占用与结果规模成正比，而不是与数据总量成正比。
func (s *Snapshot) Scan(start, end string, limit int) ([]KV, error) {
	return s.ScanBudget(start, end, limit, 0)
}

// ScanBudget 是带字节预算的 Scan：累计返回值字节达到 maxBytes 就收尾（至少返回一条，
// 否则调用方拿不到推进游标会死循环）。limit<=0 / maxBytes<=0 表示对应维度不限。
//
// 为什么必须在库层限而不是调用方限：Scan 会把命中的每个 value 复制出来，调用方
// 拿到结果时内存已经分配完了——按条数限流挡不住大 value（1000 条 × 1MB = 1GB）。
func (s *Snapshot) ScanBudget(start, end string, limit, maxBytes int) ([]KV, error) {
	if err := s.checkHistory(); err != nil {
		return nil, err
	}
	db := s.db
	mem, imm, levels, release := db.view()
	defer release()

	its := make([]iterator, 0, 4+len(levels))
	if mem != nil {
		its = append(its, newMemLiveIter(mem))
	}
	if imm != nil {
		its = append(its, newMemLiveIter(imm))
	}
	for _, lvl := range levels {
		for _, r := range lvl {
			its = append(its, newSSTIter(r))
		}
	}
	mi := newMergeIter(its, false)
	defer mi.close()
	if start != "" {
		if err := mi.seek(internalKey{user: start, ts: ^uint64(0)}); err != nil {
			return nil, err
		}
	}

	out := make([]KV, 0, 32)
	got := 0
	seen := ""
	hasSeen := false
	for mi.valid() {
		e := mi.entry()
		if end != "" && e.k.user >= end {
			break // 有序，越界即可终止
		}
		if e.k.user < start || e.k.ts > s.ts || (hasSeen && e.k.user == seen) {
			if err := mi.next(); err != nil {
				return nil, err
			}
			continue
		}
		seen, hasSeen = e.k.user, true
		if !e.del {
			out = append(out, KV{Key: e.k.user, Value: append([]byte(nil), e.v...), Ts: e.k.ts})
			got += len(e.v)
			if limit > 0 && len(out) >= limit {
				break
			}
			if maxBytes > 0 && got >= maxBytes {
				break
			}
		}
		if err := mi.next(); err != nil {
			return nil, err
		}
	}
	if err := mi.err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Change 是变更流里的一条记录：user key、提交序号、是否墓碑、值。
type Change struct {
	Key   string
	Ts    uint64
	Del   bool
	Value []byte
}

// Changes 返回 user key 大于 after、且最新版本 ts > since 的变更，按键升序，最多 limit 条。
// 墓碑也会返回（Del=true），否则副本无法感知删除。
//
// 注意：这是「每键最新版本」的增量视图，不是完整的历史变更日志——副本只需要收敛到最新状态。
func (s *Snapshot) Changes(since uint64, after string, limit int) ([]Change, error) {
	db := s.db
	// since 落在已回收的区间里时必须报错，不能「能捞多少捞多少」：
	// 增量消费者拿到一批看起来正常、实际缺了中间变更的数据，比失败糟糕得多。
	if since > 0 {
		db.mu.RLock()
		earliest := db.man.EarliestTs
		db.mu.RUnlock()
		if earliest > 0 && since < earliest {
			return nil, ErrHistoryUnavailable
		}
	}
	mem, imm, levels, release := db.view()
	defer release()

	its := make([]iterator, 0, 4+len(levels))
	if mem != nil {
		its = append(its, newMemLiveIter(mem))
	}
	if imm != nil {
		its = append(its, newMemLiveIter(imm))
	}
	for _, lvl := range levels {
		for _, r := range lvl {
			its = append(its, newSSTIter(r))
		}
	}
	mi := newMergeIter(its, false)
	defer mi.close()
	if after != "" {
		if err := mi.seek(internalKey{user: after, ts: ^uint64(0)}); err != nil {
			return nil, err
		}
	}

	out := make([]Change, 0, 64)
	seen := ""
	hasSeen := false
	for mi.valid() {
		e := mi.entry()
		if after != "" && e.k.user <= after {
			if err := mi.next(); err != nil {
				return nil, err
			}
			continue
		}
		if e.k.ts > s.ts || (hasSeen && e.k.user == seen) {
			if err := mi.next(); err != nil {
				return nil, err
			}
			continue
		}
		seen, hasSeen = e.k.user, true
		// 分页时（after != ""）不做 ts 过滤：这一趟要的就是「游标之后的所有键」，
		// 否则一个高 ts 的键（比如末尾才发生的删除）会把水位抬上去，导致后面的键全被跳过。
		// ts 过滤只在每趟开始时（after == ""）生效，用来跳过已经同步过的旧数据。
		if after != "" || e.k.ts > since {
			out = append(out, Change{Key: e.k.user, Ts: e.k.ts, Del: e.del, Value: append([]byte(nil), e.v...)})
			if limit > 0 && len(out) >= limit {
				break
			}
		}
		if err := mi.next(); err != nil {
			return nil, err
		}
	}
	if err := mi.err(); err != nil {
		return nil, err
	}
	return out, nil
}
