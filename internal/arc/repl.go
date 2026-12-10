package arc

// 物理复制（WAL 流复制）。
//
// 为什么是物理复制而不是「把变更推过去按 LWW 合并」：LWW 依赖各节点的墙钟，
// 且合并是按键的、不是按提交的；一次跨表事务推到从库只能逐条落，中间态可见，
// 故障切换时「哪些事务完整」无法界定。物理复制的语义只有一句话：
// **从库的 (ts, 数据) 与主库逐条相同**，所以从库提升之后不需要任何转换，
// 也不需要「先追平再切换」这种靠人判断的动作。
//
// 契约（写清楚，因为它是 HA 的全部依据）：
//   - 主库按 ts 顺序吐出 WAL 记录，每条 = 一次提交（一个 batch）。
//   - 从库必须**严格连续**应用：要应用的 ts 必须等于本地 LastTs+1，否则报 gap。
//     gap 意味着主库的 WAL 被 GC 掉了一段，此时从库数据不可信，必须重建，
//     不能「跳过去接着应用」——那会得到一份看起来完整、实际缺行的库。
//   - 从库在复制模式下拒绝本地写（ErrReadOnlyReplica），只接受 apply。

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// ErrReadOnlyReplica 表示这是从库，本地写被拒绝。
var ErrReadOnlyReplica = errors.New("arc: this instance is a read-only replica; write to the primary")

// ErrReplicaAckTimeout 表示半同步复制下副本没有在超时内确认本次提交。
// 注意语义：这条提交已经持久化且可读，只缺副本确认。
var ErrReplicaAckTimeout = errors.New("arc: replica did not acknowledge the commit in time")

// ErrReplGap 表示要应用的序号与本地不连续：主库的 WAL 已经滚掉了一段。
var ErrReplGap = errors.New("arc: replication gap, the primary no longer has this range")

// ReplOp 是一条被复制的操作（导出用；内部 op 不导出）。
type ReplOp struct {
	Key string
	Val []byte
	Del bool
}

// ReplRecord 是主库的一次提交。
type ReplRecord struct {
	Ts  uint64
	Ops []ReplOp
}

// WALSince 返回 ts > after 的记录（按 ts 升序，最多 limit 条）。
//
// 只读、不改文件：坏掉的尾部当「没有更多」处理，中段损坏明确报错——
// 复制路径绝不允许「悄悄少给一段」，那会让从库安静地落后。
func (d *DB) WALSince(after uint64, limit int) ([]ReplRecord, error) {
	if limit <= 0 {
		limit = 512
	}
	out := make([]ReplRecord, 0, limit)
	paths := d.walFiles()
	for _, p := range paths {
		if len(out) >= limit {
			break
		}
		recs, err := scanWALFile(p, d.crypt, after, limit-len(out))
		if err != nil {
			return out, err
		}
		out = append(out, recs...)
	}
	// 只给到「水位已推进」的边界。write 里是 w.append 之后才 Store 水位，
	// 这两个操作之间扫 WAL 能读到 ts=X，而 SubmittedTs() 还是 X-1：从库把 X
	// apply 掉之后，下一次请求 after=X 就会因 after>head 被判成「从库领先主库」
	// 直接踢掉（线上 5 万条压测里真实发生过）。水位单调递增，读到旧值最多让
	// 本次少返回一条，下一轮轮询补上——绝不能反过来（先报后写）。
	if s := d.SubmittedTs(); len(out) > 0 && out[len(out)-1].Ts > s {
		n := sort.Search(len(out), func(i int) bool { return out[i].Ts > s })
		out = out[:n]
	}
	return out, nil
}

// walFiles 列出目录里全部 WAL 文件，按文件号升序（= 写入顺序）。
func (d *DB) walFiles() []string {
	var out []string
	for _, pat := range []string{"wal-*.log", "wal-*.enc"} {
		m, err := filepath.Glob(filepath.Join(d.opts.Dir, pat))
		if err != nil {
			continue
		}
		out = append(out, m...)
	}
	sort.Slice(out, func(i, j int) bool { return walNumFromPath(out[i]) < walNumFromPath(out[j]) })
	return out
}

func scanWALFile(path string, c *cipherBox, after uint64, limit int) ([]ReplRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(bufio.NewReader(f))
	if err != nil {
		return nil, err
	}
	fileID := walNumFromPath(path)
	off := 0
	encrypted := false
	if len(data) >= walHeaderLen && string(data[:8]) == walHeaderMagic {
		encrypted = true
		if c == nil {
			return nil, fmt.Errorf("%w: %s is encrypted", ErrEncryptionRequired, path)
		}
		box, ok := c.pick(binary.LittleEndian.Uint64(data[8:16]))
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrWrongKey, path)
		}
		c = box
		off = walHeaderLen
	}
	var out []ReplRecord
	for off+8 <= len(data) && len(out) < limit {
		want := binary.LittleEndian.Uint32(data[off : off+4])
		n := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		if n <= 0 || off+8+n > len(data) {
			break // 尾部残写：没有更多记录
		}
		payload := data[off+8 : off+8+n]
		if crc32.ChecksumIEEE(payload) != want {
			// 长度合法但 CRC 不对：可能是尾部残写，也可能是中段损坏。
			// 中段损坏时拒绝继续，避免从库把「后面还有数据」当成已追平。
			if _, ok := hasIntactRecordAfter(data, off+8+n, c, fileID); ok {
				return out, fmt.Errorf("%w: %s: record at %d is corrupt but later records are intact",
					ErrWALCorrupt, path, off)
			}
			break
		}
		if encrypted {
			plain, derr := c.open(payload, encAAD(fileID, int64(off)))
			if derr != nil {
				return out, fmt.Errorf("%s: %w", path, derr)
			}
			payload = plain
		}
		ts, ops, derr := decodeBatch(payload)
		if derr != nil {
			break
		}
		off += 8 + n
		if ts <= after {
			continue
		}
		r := ReplRecord{Ts: ts, Ops: make([]ReplOp, 0, len(ops))}
		for _, o := range ops {
			r.Ops = append(r.Ops, ReplOp{Key: o.key, Val: o.val, Del: o.del})
		}
		out = append(out, r)
	}
	return out, nil
}

// WaitAfter 等到本地出现 ts > after 的提交，或超时（返回超时时的 LastTs）。
//
// 用途是复制端点的长轮询：从库拉完最后一条之后不要空转重连，
// 让请求挂在主库等下一次提交。这决定了半同步的写延迟——没有长轮询时
// 每笔写都要等一个完整的轮询间隔（实测 200ms 间隔 → 每笔写 200ms），
// 有了它写延迟只由「提交 → 从库 apply」的往返决定。
func (d *DB) WaitAfter(after uint64, timeout time.Duration) uint64 {
	if d.LastTs() > after {
		return d.LastTs()
	}
	deadline := time.Now().Add(timeout)
	for {
		remain := time.Until(deadline)
		if remain <= 0 {
			return d.LastTs()
		}
		// 5ms 粒度的检查：主库的 LastTs 是原子读，代价可以忽略（每个挂起的
		// 从库请求 = 每秒 200 次原子读），而引入 channel 广播要在每笔提交上
		// 加一次唤醒——那条路径是组提交，宁可让等待方多醒几次。
		// 实测：20ms 粒度对这种长轮询能测出 19ms 的写延迟，5ms 后约 6ms。
		d.sleepUntilCommit(remain)
		if d.LastTs() > after {
			return d.LastTs()
		}
	}
}

// ApplyReplicated 把主库的记录按原 ts 落进本地：写 WAL（与本地写同一格式，
// 所以崩溃恢复走同一条回放路径）+ 进内存表。
//
// 严格连续是这里唯一不能松的约束：ts 必须是 LastTs+1。已经不早于本地的不重复应用
// （网络重试导致的重复推送是常态），中间的缺口直接报 ErrReplGap。
func (d *DB) ApplyReplicated(recs []ReplRecord) (uint64, error) {
	if len(recs) == 0 {
		return 0, nil
	}
	// 注意锁的范围：整批 append/fsync/进内存都在 writeMu 内，但 afterCommit 必须放到
	// writeMu 之外——它可能同步刷盘，而 flush 的第一件事就是拿 writeMu（自己等自己）。
	// 实测：逐条调用时单条记录很小、几乎不会触发同步刷盘，这个死锁被掩盖了；
	// 改成整批一次 fsync 之后，批量大小很容易越过刷盘阈值，测试立刻挂住。
	lastTs, total, err := d.applyBatch(recs)
	if err != nil {
		return lastTs, err
	}
	d.afterCommit(total)
	return lastTs, nil
}

// applyBatch 是 ApplyReplicated 的持锁部分：返回应用到哪、以及这一批进了多少字节。
func (d *DB) applyBatch(recs []ReplRecord) (uint64, int, error) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	// 1) 先算出要应用的连续区间：重复推送（r.Ts <= 本地 LastTs）跳过，
	//    中间出现跳号就整批拒绝（gap 之后的数据一律不信）。
	d.mu.Lock()
	last := d.man.LastTs
	d.mu.Unlock()
	start := 0
	for start < len(recs) && recs[start].Ts <= last {
		start++
	}
	if start == len(recs) {
		return last, 0, nil // 全是重复推送
	}
	want := last + 1
	for i := start; i < len(recs); i++ {
		if recs[i].Ts != want {
			return last, 0, fmt.Errorf("%w: want ts %d, got %d", ErrReplGap, want, recs[i].Ts)
		}
		want++
	}
	batch := recs[start:]

	// 2) 整批追加 WAL，只 fsync 一次。
	//
	// 这一步是「从库能不能追上」的全部：原来每条记录一次 fsync，
	// 实测追平速度约 1000 行/秒（主库写入是 7000+ 行/秒），
	// 也就是说落后只会越追越远。WAL 是顺序追加，一次 fsync 覆盖到最后一个
	// offset 就等于保证了前面所有记录都已落盘，语义没有放宽。
	w := d.wal
	target := int64(0)
	sizes := make([]int, 0, len(batch))
	for _, r := range batch {
		ops := make([]op, 0, len(r.Ops))
		for _, o := range r.Ops {
			ops = append(ops, op{key: o.Key, val: o.Val, del: o.Del})
		}
		off, err := w.append(r.Ts, ops)
		if err != nil {
			return last, 0, err
		}
		target = off
		sizes = append(sizes, len(ops))
	}
	// 整批记录都已在 WAL 里：复制水位先推到底。从库被 promote 成主库时，
	// 它报给下游的 head 必须包含这批，而不是等 man.LastTs 追上来。
	d.submitted.Store(batch[len(batch)-1].Ts)
	if err := w.syncAt(target); err != nil {
		d.mu.Lock()
		d.syncErr = err
		d.syncFails++
		d.mu.Unlock()
		return last, 0, fmt.Errorf("%w: %v", ErrWALSyncFailed, err)
	}

	// 3) 整批进内存表与索引（这一步在锁内，读者看到的要么是整批之前、要么是整批之后）。
	d.mu.Lock()
	total := 0
	for _, r := range batch {
		ops := make([]op, 0, len(r.Ops))
		for _, o := range r.Ops {
			ops = append(ops, op{key: o.Key, val: o.Val, del: o.Del})
		}
		total += d.applyOps(r.Ts, ops)
		d.man.LastTs = r.Ts
		d.sampleTsLocked(r.Ts)
	}
	d.mu.Unlock()
	return batch[len(batch)-1].Ts, total, nil
}

// SetReadOnly 切换本地写闸门（从库模式）。apply 路径不走这道闸。
// 提升主库（promote）就是把它关掉：不改变任何数据，只是允许本地写。
func (d *DB) SetReadOnly(on bool) {
	if on {
		d.replicaRO.Store(true)
		return
	}
	d.replicaRO.Store(false)
}

// ReadOnly 报告本地写是否被闸住。
func (d *DB) ReadOnly() bool { return d.replicaRO.Load() }

// replicaGate 供 admitWriteLocked 调用（在 d.mu 内）。
func (d *DB) replicaGate() error {
	if d.replicaRO.Load() {
		return ErrReadOnlyReplica
	}
	return nil
}

// replRetainFloor 返回复制槽要求保留的最小 ts（0 表示没有槽，不必保留旧 WAL）。
func (d *DB) replRetainFloor() uint64 {
	if d.opts.ReplRetain == nil {
		return 0
	}
	return d.opts.ReplRetain()
}

// mustRetainWAL 判断一个「记录已全部落进 SST」的 WAL 文件还要不要留。
//
// 只有「存在复制槽（floor>0）且文件里的记录还没全被拿走（maxTs>floor）」才留。
// floor==0 是「一个从库都没注册」，此时必须照旧回收——否则不开复制的实例
// WAL 会无限增长，写满磁盘（实测：400 条写完，wal-000001.log 仍在，
// 因为 floor=0 被当成「全都留着」，语义正好反了）。
func (d *DB) mustRetainWAL(maxTs, floor uint64) bool {
	return floor > 0 && maxTs > floor
}

// sleepUntilCommit 是 WaitAfter 的单步等待：睡 min(20ms, 剩余时间)。
// 单独抽出来是为了让 WaitAfter 读起来是「检查-等待-检查」而不是嵌套计时器。
func (d *DB) sleepUntilCommit(remain time.Duration) {
	step := 5 * time.Millisecond
	if remain < step {
		step = remain
	}
	time.Sleep(step)
}
