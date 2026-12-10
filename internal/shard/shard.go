// Package shard 把一个逻辑库水平切分到多个独立的 engine 实例上，每个实例有自己的目录、
// WAL、SSTable 与 HNSW 索引。
//
// 为什么这样切：LSM 的写入串行点、内存表体积和 HNSW 的常驻内存都随单库规模增长，
// 单库再优化也有上限。按主键哈希切开后，写并发、刷盘、压实、向量索引都能并行，
// 单条记录/向量的读写仍然只落一个分片（不发生跨分片事务）。
//
// 语义边界（重要，不做静默降级）：
//   - 记录与向量都按「名字 + id」哈希路由，同一 id 永远落同一分片；
//   - 列表与字段查询要扇出到全部分片再归并，limit 在归并之后生效；
//   - 向量检索扇出到全部分片，各自取 k 条后按距离归并——这条才是 RAG 场景要的分片；
//   - 任何一个分片报错，整体就报错，不会用部分结果假装成功；
//   - 跨分片批写要么全生效要么全不生效（协调记录 + 幂等重放），并且有**可见性屏障**：
//     提交期间持写屏障，任何单个读操作都不会读到半提交状态；
//   - 屏障只保证「单个读操作看不到中间态」，不提供快照隔离：两次读之间数据可以被改。
package shard

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/engine"
)

// Options 是分片集群配置。
type Options struct {
	// Dir 是分片根目录，每个分片落在 Dir/shard-00、Dir/shard-01 下。
	Dir string
	// Count 是分片数，<=0 时取 1（退化为单库，便于灰度）。
	Count int
	// Engine 是各分片共用的引擎配置（Dir 会被覆盖为分片目录）。
	Engine engine.Options
}

// Shards 是分片后的逻辑库，方法签名与 engine.Engine 对齐。
type Shards struct {
	// barrier 是跨分片提交的可见性屏障。
	//
	// 为什么需要它：跨分片批写只能逐片提交，中间必然存在「A 片已写、B 片未写」的窗口。
	// 没有屏障时，读者能读到半个事务（比如转账只扣了款没到账）。
	// 约定：读与单片写持读锁（几乎零成本，只在提交瞬间被挡住），跨片提交持写锁，
	// 于是「任一读操作」看到的状态要么全在、要么全不在。
	//
	// 边界：这不是 MVCC，两次独立读之间数据可以被别人改；也不是多进程协议——
	// 同一个目录只允许一个进程打开（LSM 本来就有这个前提）。
	barrier sync.RWMutex

	engines []*engine.Engine

	// dir 与 opts 在改分片数（Reshard）时要用：重新打开引擎需要原始配置。
	dir  string
	opts Options
	// pending 是「待补完的跨片事务数」：>0 时读路径必须等（见 txpump.go）。
	pending atomic.Int64
	// pendSeq 在 pending 归零时自增，只是给调试与测试一个「确实清空过」的可观察点。
	pendSeq atomic.Uint64
	// pumpStop/pumpWG 控制后台补偿协程。
	pumpStop chan struct{}
	pumpWG   sync.WaitGroup
	// legacyRoot 为 true 表示这是旧布局：唯一的分片引擎直接开在根目录上
	// （lidb -shards 1 的历史目录）。reshard 时要把根目录的文件也挪进备份。
	legacyRoot bool
}

// Open 打开或创建全部分片。
func Open(opts Options) (*Shards, error) {
	n := opts.Count
	if n <= 0 {
		n = 1
	}
	if opts.Dir == "" {
		return nil, fmt.Errorf("%w: dir required", engine.ErrInvalid)
	}
	if err := os.MkdirAll(opts.Dir, 0o755); err != nil {
		return nil, err
	}
	// 分片数以目录里的清单为准：改过 N 之后重启必须自动沿用，否则会用错路由把数据读乱。
	onDisk, err := readShardManifest(opts.Dir)
	if err != nil {
		return nil, err
	}
	legacy := false
	if onDisk > 0 {
		if opts.Count > 0 && opts.Count != onDisk {
			return nil, fmt.Errorf("%w: dir holds %d shards but %d requested; run `lidbctl reshard` to change it",
				engine.ErrInvalid, onDisk, opts.Count)
		}
		n = onDisk
	} else if dirs := shardDirsOnDisk(opts.Dir); len(dirs) > 0 {
		// 有 shard-XX 但没有清单（老版本或手工拷贝）：按实际目录数认领，补写清单。
		n = len(dirs)
		if opts.Count > 0 && opts.Count != n {
			return nil, fmt.Errorf("%w: dir holds %d shard dirs but %d requested", engine.ErrInvalid, n, opts.Count)
		}
		if err := writeShardManifest(opts.Dir, n); err != nil {
			return nil, err
		}
	} else if isEngineDir(opts.Dir) {
		// 旧布局：单库直接开在根目录。这里不能悄悄改成 shard-00/——那会让原有数据「消失」。
		if opts.Count > 1 {
			return nil, fmt.Errorf("%w: dir is a single-engine layout; run `lidbctl reshard -dir %s -shards %d` to convert",
				engine.ErrInvalid, opts.Dir, opts.Count)
		}
		n, legacy = 1, true
	} else {
		if err := writeShardManifest(opts.Dir, n); err != nil {
			return nil, err
		}
	}
	opts.Count = n
	s := &Shards{engines: make([]*engine.Engine, 0, n), dir: opts.Dir, opts: opts, legacyRoot: legacy}
	for i := 0; i < n; i++ {
		eo := opts.Engine
		eo.Dir = shardDir(opts.Dir, i)
		if legacy {
			eo.Dir = opts.Dir
		}
		e, err := engine.Open(eo)
		if err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("open shard %d: %w", i, err)
		}
		s.engines = append(s.engines, e)
	}
	// 启动时先把上次没走完的跨分片事务补一遍。
	// 补不完不再拒绝启动：进程起来之后由常驻 pump 继续重试，
	// 这期间读被挡住（明确报错），写与新事务照常——比「整个库起不来」更可控，
	// 也不会出现「启动成功但偷偷少了半个事务」这种更坏的情况。
	s.recoverTx()
	s.startPump()
	return s, nil
}

func shardDir(root string, i int) string {
	return fmt.Sprintf("%s/shard-%02d", root, i)
}

// Close 依次关闭全部分片，返回第一个错误。
func (s *Shards) Close() error {
	s.stopPump()
	s.barrier.Lock()
	defer s.barrier.Unlock()
	var first error
	for _, e := range s.engines {
		if err := e.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// WaitIdle 等待全部分片的后台刷盘与压实排空。
func (s *Shards) WaitIdle() error {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	var first error
	for _, e := range s.engines {
		if err := e.WaitIdle(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (s *Shards) Len() int { return len(s.engines) }

// pick 用 FNV-1a 把 (name, id) 映射到分片；不用 maphash，避免进程重启后路由变化。
// pick 按哈希选分片。不做加锁：所有调用方都已经持有屏障锁，
// 在这里再 RLock 会形成嵌套读锁（写者排队时内层 RLock 会死锁）。
func (s *Shards) pick(name, id string) *engine.Engine {
	return s.engines[s.shardIndex(name, id)]
}

// ShardOf 返回一条记录会被路由到哪个分片。
// 排障要用（「这条数据到底在哪一片」），也用于提交前预判事务是否跨片。
func (s *Shards) ShardOf(table, id string) int { return s.shardIndex(table, id) }

// shardIndex 返回 (名字, id) 落在哪个分片。哈希只在这里实现一次，路由与批写分组必须用同一个。
// getRecordNoLock 供已经持有屏障锁的内部调用。
// RWMutex 不可重入：写者已经在排队时，再次 RLock 会死锁，所以内部只能用不带锁的版本。
func (s *Shards) getRecordNoLock(table, id string) (json.RawMessage, uint64, error) {
	return s.pick(table, id).GetRecord(table, id)
}

func (s *Shards) shardIndex(name, id string) int {
	return shardIndexFor(len(s.engines), name, id)
}

// shardIndexFor 是路由的唯一实现：写入、批写分组、迁移都要用同一份，
// 否则改了分片数就会出现「写进 A 片、迁移按 B 片搬」这种查不到又不报错的问题。
func shardIndexFor(n int, name, id string) int {
	if n <= 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(id))
	return int(h.Sum64() % uint64(n))
}

// ---------- 鉴权与统计（集中在 0 号分片） ----------

// IssueKey 只在 0 号分片签发：Key 是集群级凭据，复制多份只会带来不一致。
func (s *Shards) IssueKey(name, scope string) (string, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	return s.engines[0].IssueKey(name, scope)
}

func (s *Shards) Authorize(tok string) (string, bool) { return s.engines[0].Authorize(tok) }

func (s *Shards) KeyCount() (int, error) { return s.engines[0].KeyCount() }

// 账户同样只落在 0 号分片：登录不该因为分片数变化而认不出人。

func (s *Shards) CreateUser(name, password, scope string) error {
	return s.engines[0].CreateUser(name, password, scope)
}

func (s *Shards) SetUserPassword(name, password string, mustChange bool) error {
	return s.engines[0].SetUserPassword(name, password, mustChange)
}

func (s *Shards) VerifyUser(name, password string) (engine.Session, bool) {
	return s.engines[0].VerifyUser(name, password)
}

func (s *Shards) DeleteUser(name string) error { return s.engines[0].DeleteUser(name) }

func (s *Shards) SetUserScope(name, scope string) error {
	return s.engines[0].SetUserScope(name, scope)
}

func (s *Shards) ListUsers() ([]engine.UserInfo, error) { return s.engines[0].ListUsers() }

func (s *Shards) UserCount() (int, error) { return s.engines[0].UserCount() }

func (s *Shards) IssueSessionKey(owner, scope string, ttl time.Duration, mustChange bool) (string, time.Time, error) {
	return s.engines[0].IssueSessionKey(owner, scope, ttl, mustChange)
}

func (s *Shards) KeyInfo(tok string) (engine.KeyMeta, bool) { return s.engines[0].KeyInfo(tok) }

func (s *Shards) RevokeKey(tok string) error { return s.engines[0].RevokeKey(tok) }

// Key 管理、审计、登录退避都只落 0 号分片：它们描述的是「谁是谁」，
// 不该因为分片数变化而分散成多份互相看不见的账本（同账户的取舍）。
func (s *Shards) IssueKeyEx(sp engine.KeySpec) (string, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	return s.engines[0].IssueKeyEx(sp)
}

func (s *Shards) ListKeys() ([]engine.KeyEntry, error) { return s.engines[0].ListKeys() }

func (s *Shards) RevokeKeyByFingerprint(fp string) (engine.KeyEntry, error) {
	return s.engines[0].RevokeKeyByFingerprint(fp)
}

func (s *Shards) Audit(en engine.AuditEntry) error { return s.engines[0].Audit(en) }

func (s *Shards) ListAudit(limit int, since uint64) ([]engine.AuditEntry, error) {
	return s.engines[0].ListAudit(limit, since)
}

func (s *Shards) AuditCount() (int, error) { return s.engines[0].AuditCount() }

// VerifyAudit 只校验 0 号引擎：审计（含 Key/账户/登录）是全局数据，只写在分片 0。
func (s *Shards) VerifyAudit() (engine.AuditVerifyReport, error) { return s.engines[0].VerifyAudit() }

// AnchorAudit / VerifyAnchor 只作用于 0 号引擎：审计是全局数据，只写在分片 0。
func (s *Shards) AnchorAudit() (engine.AnchorRecord, error) { return s.engines[0].AnchorAudit() }

func (s *Shards) VerifyAnchor() (engine.AuditAnchorReport, error) {
	return s.engines[0].VerifyAnchor()
}

// SetAuditAnchor 把锚定文件配到 0 号引擎。
func (s *Shards) SetAuditAnchor(path string) { s.engines[0].SetAuditAnchor(path) }

// StartAuditAnchor 在 0 号引擎上起后台锚定。
func (s *Shards) StartAuditAnchor(interval time.Duration) { s.engines[0].StartAuditAnchor(interval) }

// SetAuditSink 给每个引擎挂上镜像回调（多分片时只有分片 0 会产生审计）。
func (s *Shards) SetAuditSink(fn func(engine.AuditEntry)) {
	for _, e := range s.engines {
		e.SetAuditSink(fn)
	}
}

// SetEncryptKey 不适用：密钥在 Open 时确定，迁移走 lidb -encrypt。
func (s *Shards) EncryptionEnabled() bool { return s.engines[0].EncryptionEnabled() }

func (s *Shards) LoginLocked(key string) time.Duration { return s.engines[0].LoginLocked(key) }

func (s *Shards) LoginFail(key string) time.Duration { return s.engines[0].LoginFail(key) }

func (s *Shards) LoginOK(key string) { s.engines[0].LoginOK(key) }

func (s *Shards) LockKeys() (map[string]uint64, error) { return s.engines[0].LockKeys() }

func (s *Shards) PruneLocks() int { return s.engines[0].PruneLocks() }

// LastTs 取各分片的最大提交号：集群视角只需要单调上界。
// Export 输出增量变更流，供只读副本拉取（分片库同样可用）。
//
// 分片库没有「全局有序 ts」：每片的提交序号各自独立，用同一个 since 过滤会把
// ts 落后的分片里的变更全滤掉。所以增量靠两个数组，都按片号索引：
//
//   - cursors[i]：第 i 片「上一轮已经确认同步到」的 ts；
//   - round[i]：本轮开始时刻第 i 片的 LastTs（服务端在本轮第一次请求时快照，客户端原样回传）。
//
// 一轮 = after 从空扫到末尾。轮次结束（raw_count < limit）时，本轮见过了所有键的
// 最新版本，于是 cursors 可以整体推进到 round。轮次中途不推进 ts，只用 after 翻页，
// 这样「ts 更大但 key 更小」的更新不会因为游标已经越过它而漏掉。
//
// 只在单库模式下无意义地传 since 的调用方（例如旧的 replica）会得到 since=0 的全量轮。
func (s *Shards) Export(after string, limit int, cursors, round []uint64) (engine.ExportResult, []uint64, error) {
	if err := s.awaitTx(); err != nil {
		return engine.ExportResult{}, round, err
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	if limit <= 0 {
		limit = 500
	}
	if limit > 5000 {
		limit = 5000
	}
	pick := func(xs []uint64, i int) uint64 {
		if i < len(xs) {
			return xs[i]
		}
		return 0
	}
	// 本轮开始：快照各片 LastTs。之后所有过滤都用这份快照，不能边扫边变。
	next := make([]uint64, len(s.engines))
	for i := range s.engines {
		if after == "" && len(round) == len(s.engines) && round[i] > 0 {
			next[i] = round[i]
		} else if after == "" {
			next[i] = s.engines[i].LastTs()
		} else if i < len(round) {
			next[i] = round[i]
		}
	}
	var all []engine.Change
	for i, e := range s.engines {
		res, err := e.Export(pick(cursors, i), after, limit)
		if err != nil {
			return engine.ExportResult{}, next, err
		}
		all = append(all, res.Changes...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Key < all[j].Key })
	// RawCount 必须是「合并后、截断前」的条数：副本靠 raw_count < limit 判断一轮结束。
	rawCount := len(all)
	if len(all) > limit {
		all = all[:limit]
	}
	out := engine.ExportResult{RawCount: rawCount, Changes: all}
	if len(all) > 0 {
		out.After = all[len(all)-1].Key
	}
	return out, next, nil
}

func (s *Shards) LastTs() uint64 {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	var max uint64
	for _, e := range s.engines {
		if ts := e.LastTs(); ts > max {
			max = ts
		}
	}
	return max
}

// ShardStats 是单分片的统计快照，用于暴露分片不均衡。
type ShardStats struct {
	Dir       string `json:"dir"`
	LastTs    uint64 `json:"last_ts"`
	SSTFiles  int    `json:"sst_files"`
	MemBytes  int    `json:"mem_bytes"`
	KeyCount  int    `json:"keys"`
	Vectors   int    `json:"vectors"`
	Compacted uint64 `json:"compactions"`
}

// Stats 聚合全部分片的引擎统计：文件数、内存表、压实、缓存都按位相加，ts 取最大。
// 返回 arc.Stats 是为了让 API 层对「单库」和「分片」用同一套指标代码。
// Ready 汇总各片的就绪状态：任一分片不可写，整体就不可写
// （否则请求被路由到坏片时才失败，客户端看到的是随机 50x）。
func (s *Shards) Ready() error {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	for i, e := range s.engines {
		if err := e.Ready(); err != nil {
			return fmt.Errorf("shard %d not ready: %w", i, err)
		}
	}
	if n := s.pending.Load(); n > 0 {
		return fmt.Errorf("%w: %d cross-shard transaction(s) not yet applied", ErrTxPending, n)
	}
	return nil
}

func (s *Shards) Stats() arc.Stats {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	agg := arc.Stats{LevelFiles: nil}
	for _, e := range s.engines {
		st := e.Stats()
		agg.SSTFiles += st.SSTFiles
		agg.MemBytes += st.MemBytes
		agg.Compactions += st.Compactions
		agg.CompactMs += st.CompactMs
		agg.CompactOut += st.CompactOut
		agg.CacheHits += st.CacheHits
		agg.CacheMisses += st.CacheMisses
		agg.CacheBytes += st.CacheBytes
		if st.LastTs > agg.LastTs {
			agg.LastTs = st.LastTs
		}
		if st.Immutable {
			agg.Immutable = true
		}
		if agg.LevelFiles == nil {
			agg.LevelFiles = make([]int, len(st.LevelFiles))
		}
		for i, n := range st.LevelFiles {
			if i < len(agg.LevelFiles) {
				agg.LevelFiles[i] += n
			}
		}
	}
	return agg
}

// ShardStats 返回各分片明细，用于发现路由不均衡（某个分片文件数/向量数远高于其他）。
func (s *Shards) ShardStats() []ShardStats {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	out := make([]ShardStats, 0, len(s.engines))
	for _, e := range s.engines {
		st := e.Stats()
		keys, _ := e.KeyCount()
		var vecs int
		for _, c := range e.Collections() {
			vecs += c.Count
		}
		out = append(out, ShardStats{Dir: e.Dir(), LastTs: st.LastTs, SSTFiles: st.SSTFiles,
			MemBytes: st.MemBytes, KeyCount: keys, Vectors: vecs, Compacted: st.Compactions})
	}
	return out
}

// ---------- 文档记录 ----------

func (s *Shards) PutRecord(table, id string, doc json.RawMessage) (uint64, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	return s.pick(table, id).PutRecord(table, id, doc)
}

func (s *Shards) GetRecord(table, id string) (json.RawMessage, uint64, error) {
	if err := s.awaitTx(); err != nil {
		return nil, 0, err
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	return s.pick(table, id).GetRecord(table, id)
}

func (s *Shards) DeleteRecord(table, id string) (uint64, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	return s.pick(table, id).DeleteRecord(table, id)
}

// ListRecords 扇出到全部分片，按 id 归并后取前 limit 条。
func (s *Shards) ListRecords(table, idPrefix string, limit int) ([]engine.Record, error) {
	if err := s.awaitTx(); err != nil {
		return nil, err
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	if limit <= 0 {
		limit = 100
	}
	res := make([][]engine.Record, len(s.engines))
	errs := make([]error, len(s.engines))
	var wg sync.WaitGroup
	for i, e := range s.engines {
		wg.Add(1)
		go func(i int, e *engine.Engine) {
			defer wg.Done()
			// 每个分片都要给足 limit：合并后可能全部来自同一分片。
			res[i], errs[i] = e.ListRecords(table, idPrefix, limit)
		}(i, e)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return mergeRecords(res, limit), nil
}

// QueryByField 扇出字段索引查询后归并。
func (s *Shards) QueryByField(table, field, value string, limit int) ([]engine.Record, error) {
	if err := s.awaitTx(); err != nil {
		return nil, err
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	if limit <= 0 {
		limit = 100
	}
	res := make([][]engine.Record, len(s.engines))
	errs := make([]error, len(s.engines))
	var wg sync.WaitGroup
	for i, e := range s.engines {
		wg.Add(1)
		go func(i int, e *engine.Engine) {
			defer wg.Done()
			res[i], errs[i] = e.QueryByField(table, field, value, limit)
		}(i, e)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return mergeRecords(res, limit), nil
}

// DeleteRange 在每个分片上各删一段前缀，返回总数。
// limit 是「每片的上限」：分片模式下没有全局顺序，跨片凑一个「前 N 条」只会制造歧义。
func (s *Shards) DeleteRange(table, idPrefix string, limit int) (int, uint64, error) {
	s.barrier.Lock()
	defer s.barrier.Unlock()
	total := 0
	var maxTs uint64
	for _, e := range s.engines {
		n, ts, err := e.DeleteRange(table, idPrefix, limit)
		if err != nil {
			return total, maxTs, err
		}
		total += n
		if ts > maxTs {
			maxTs = ts
		}
	}
	return total, maxTs, nil
}

// ReindexTable 在全部有该表数据的分片上重建索引；不存在的分片返回 0 条，不算错误。
// CountRecords 数一张表的总行数：分片模式下各片求和（并行），单片模式下就是一次计数扫。
func (s *Shards) CountRecords(table, idPrefix string) (int64, error) {
	if err := s.awaitTx(); err != nil {
		return 0, err
	}
	s.barrier.RLock()
	engines := append([]*engine.Engine(nil), s.engines...)
	s.barrier.RUnlock()
	var total int64
	var firstErr error
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, e := range engines {
		wg.Add(1)
		go func(e *engine.Engine) {
			defer wg.Done()
			n, err := e.CountRecords(table, idPrefix)
			mu.Lock()
			defer mu.Unlock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			total += n
		}(e)
	}
	wg.Wait()
	if firstErr != nil {
		return 0, firstErr
	}
	return total, nil
}

// SnapshotTs 取最新的提交序号（各分片取最大；分片之间时间戳同源递增）。
func (s *Shards) SnapshotTs() uint64 {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	var max uint64
	for _, e := range s.engines {
		if ts := e.SnapshotTs(); ts > max {
			max = ts
		}
	}
	return max
}

// GetRecordAt 在指定提交序号上读一行。
func (s *Shards) GetRecordAt(table, id string, ts uint64) (json.RawMessage, uint64, error) {
	if err := s.awaitTx(); err != nil {
		return nil, 0, err
	}
	s.barrier.RLock()
	e := s.pick(table, id)
	s.barrier.RUnlock()
	return e.GetRecordAt(table, id, ts)
}

// ListPageAt 各分片并行按指定快照翻页后归并。
func (s *Shards) ListPageAt(table, idPrefix, after string, limit int, ts uint64) (engine.Page, error) {
	if err := s.awaitTx(); err != nil {
		return engine.Page{}, err
	}
	s.barrier.RLock()
	engines := append([]*engine.Engine(nil), s.engines...)
	s.barrier.RUnlock()
	res := make([]engine.Page, len(engines))
	errs := make([]error, len(engines))
	var wg sync.WaitGroup
	for i, e := range engines {
		wg.Add(1)
		go func(i int, e *engine.Engine) {
			defer wg.Done()
			res[i], errs[i] = e.ListPageAt(table, idPrefix, after, limit, ts)
		}(i, e)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return engine.Page{}, err
		}
	}
	parts := make([][]engine.Record, len(res))
	more := false
	for i, p := range res {
		parts[i] = p.Records
		more = more || p.More
	}
	return mergePage(parts, more, limit), nil
}

// QueryFieldPageAt 各分片并行按指定快照做字段等值翻页后归并。
func (s *Shards) QueryFieldPageAt(table, field, value, after string, limit int, ts uint64) (engine.Page, error) {
	if err := s.awaitTx(); err != nil {
		return engine.Page{}, err
	}
	s.barrier.RLock()
	engines := append([]*engine.Engine(nil), s.engines...)
	s.barrier.RUnlock()
	res := make([]engine.Page, len(engines))
	errs := make([]error, len(engines))
	var wg sync.WaitGroup
	for i, e := range engines {
		wg.Add(1)
		go func(i int, e *engine.Engine) {
			defer wg.Done()
			res[i], errs[i] = e.QueryFieldPageAt(table, field, value, after, limit, ts)
		}(i, e)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return engine.Page{}, err
		}
	}
	parts := make([][]engine.Record, len(res))
	more := false
	for i, p := range res {
		parts[i] = p.Records
		more = more || p.More
	}
	return mergePage(parts, more, limit), nil
}

// CountField 各分片并行数某一列的非空行数（distinct 时数不同取值）。
func (s *Shards) CountField(table, field string, distinct bool) (int64, error) {
	if err := s.awaitTx(); err != nil {
		return 0, err
	}
	s.barrier.RLock()
	engines := append([]*engine.Engine(nil), s.engines...)
	s.barrier.RUnlock()
	var total int64
	var firstErr error
	var mu sync.Mutex
	sets := make([]map[string]struct{}, len(engines))
	var wg sync.WaitGroup
	for i, e := range engines {
		wg.Add(1)
		go func(i int, e *engine.Engine) {
			defer wg.Done()
			if distinct {
				set, err := e.FieldValueSet(table, field)
				mu.Lock()
				defer mu.Unlock()
				if err != nil && firstErr == nil {
					firstErr = err
				}
				sets[i] = set
				return
			}
			n, err := e.CountField(table, field, false)
			mu.Lock()
			defer mu.Unlock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			total += n
		}(i, e)
	}
	wg.Wait()
	if firstErr != nil {
		return 0, firstErr
	}
	if distinct {
		// 跨分片同值要算一个：用小集合合并，最后取大小
		merged := map[string]struct{}{}
		for _, set := range sets {
			for v := range set {
				merged[v] = struct{}{}
			}
		}
		return int64(len(merged)), nil
	}
	return total, nil
}

func (s *Shards) ReindexTable(table string) (int, error) {
	s.barrier.Lock()
	defer s.barrier.Unlock()
	total := 0
	for _, e := range s.engines {
		n, err := e.ReindexTable(table)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// CompactVectors 逐片重建向量索引，返回压缩后的活条目总数。
// 每个集合在每片各有一份段式索引，所以这里必须扇出到全部分片，不能只压 0 号。
// DeleteCollection 要扇出到每个分片：向量按 id 哈希分布，只删一片会留下孤儿。
// 任何一个分片报错就整体报错，但已删的部分不会回滚——重试是幂等的。
func (s *Shards) DeleteCollection(collection string) error {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	var firstErr error
	for _, e := range s.engines {
		if err := e.DeleteCollection(collection); err != nil && !errors.Is(err, arc.ErrNotFound) {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr != nil {
		return firstErr
	}
	// 每个分片都「不存在」时才算整体不存在
	for _, e := range s.engines {
		if _, err := e.VectorStats(collection); err == nil {
			return nil
		}
	}
	return nil
}

func (s *Shards) CompactVectors(collection string) (int, error) {
	s.barrier.Lock()
	defer s.barrier.Unlock()
	total := 0
	var firstErr error
	for i, e := range s.engines {
		n, err := e.CompactVectors(collection)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("shard %d: %w", i, err)
			}
			continue
		}
		total += n
	}
	return total, firstErr
}

// VectorStats 汇总各分片的段式索引形态。
func (s *Shards) VectorStats(collection string) (arc.VecStoreStats, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	var out arc.VecStoreStats
	var firstErr error
	for i, e := range s.engines {
		st, err := e.VectorStats(collection)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("shard %d: %w", i, err)
			}
			continue
		}
		out.Segments += st.Segments
		out.Active += st.Active
		out.Live += st.Live
		out.Debt += st.Debt
		out.SegBytes += st.SegBytes
	}
	return out, firstErr
}

// VerifyIndex 逐片校验并汇总：分片模式下每条索引键只属于一个分片，
// 所以「差异数相加」就是全表差异数，不需要跨片归并差异明细。
//
// 注意 fix 是逐片独立修复：某一分片修失败不影响其他分片（差异仍然会被报告），
// 因为索引键的修复天然是分片内局部操作，没有跨片依赖。
func (s *Shards) VerifyIndex(table string, fix bool, maxIssues int) (engine.VerifyReport, error) {
	// 修复会写索引键：持写屏障，避免读者看到修了一半的表；只读校验持读屏障即可。
	if fix {
		s.barrier.Lock()
		defer s.barrier.Unlock()
	} else {
		s.barrier.RLock()
		defer s.barrier.RUnlock()
	}
	out := engine.VerifyReport{Table: table, Issues: make([]engine.IndexIssue, 0, 16)}
	per := maxIssues
	if per > 0 {
		// 每片最多留 limit 条，汇总后再截断，保证总量可控且不偏向 0 号分片。
		per = maxIssues
	}
	var firstErr error
	for i, e := range s.engines {
		rep, err := e.VerifyIndex(table, fix, per)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("shard %d: %w", i, err)
			}
			continue
		}
		out.Records += rep.Records
		out.FieldKeys += rep.FieldKeys
		out.SortKeys += rep.SortKeys
		out.TTLKeys += rep.TTLKeys
		out.ExpKeys += rep.ExpKeys
		out.Missing += rep.Missing
		out.Dangling += rep.Dangling
		out.Fixed += rep.Fixed
		out.Truncated = out.Truncated || rep.Truncated
		out.FixErrors = append(out.FixErrors, rep.FixErrors...)
		out.Issues = append(out.Issues, rep.Issues...)
	}
	if maxIssues > 0 && len(out.Issues) > maxIssues {
		out.Issues = out.Issues[:maxIssues]
		out.Truncated = true
	}
	out.Consistent = out.Missing == 0 && out.Dangling == 0 && len(out.FixErrors) == 0
	return out, firstErr
}

// mergePage 归并各分片结果：More 必须在截断之前判断——
// 各片都可能恰好返回 limit 条且都没有下一页，但合起来远超 limit，按片的 More 判断会提前收工。
func mergePage(parts [][]engine.Record, anyMore bool, limit int) engine.Page {
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	merged := mergeRecords(parts, 0)
	more := anyMore || total > limit
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return engine.Page{Records: merged, More: more}
}

func mergeRecords(parts [][]engine.Record, limit int) []engine.Record {
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	all := make([]engine.Record, 0, total)
	for _, p := range parts {
		all = append(all, p...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	return all
}

// ---------- 向量集合 ----------

// CreateCollection 在每个分片上都建同名集合（维度/度量必须一致）。
// 部分分片失败时返回错误，但下次以相同参数重试即可补齐——单分片创建是幂等的。
func (s *Shards) CreateCollection(name string, dim int, metric string, opts engine.Options) error {
	s.barrier.Lock()
	defer s.barrier.Unlock()
	var first error
	for i, e := range s.engines {
		if err := e.CreateCollection(name, dim, metric, opts); err != nil && first == nil {
			first = fmt.Errorf("shard %d: %w", i, err)
		}
	}
	return first
}

// Collections 以 0 号分片的定义为基准，向量数按分片求和。
func (s *Shards) Collections() []engine.CollectionInfo {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	counts := map[string]int{}
	var order []string
	for _, e := range s.engines {
		for _, c := range e.Collections() {
			if _, ok := counts[c.Name]; !ok {
				order = append(order, c.Name)
				counts[c.Name] = 0
			}
			counts[c.Name] += c.Count
		}
	}
	out := make([]engine.CollectionInfo, 0, len(order))
	base := map[string]engine.CollectionInfo{}
	for _, c := range s.engines[0].Collections() {
		base[c.Name] = c
	}
	sort.Strings(order)
	for _, name := range order {
		info, ok := base[name]
		if !ok {
			// 只有别的分片有这个集合：说明上一次创建没补齐，仍然如实报出来。
			info = engine.CollectionInfo{Name: name, Count: counts[name]}
		}
		info.Count = counts[name]
		out = append(out, info)
	}
	return out
}

func (s *Shards) UpsertVector(collection, id string, vec []float32, meta json.RawMessage) (uint64, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	return s.pick(collection, id).UpsertVector(collection, id, vec, meta)
}

func (s *Shards) DeleteVector(collection, id string) error {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	return s.pick(collection, id).DeleteVector(collection, id)
}

// SearchVectors 扇出到全部分片取各自 top-k，再按距离归并出全局 top-k。
// 距离是同一度量下的定义，跨分片可直接比较。
func (s *Shards) SearchVectors(collection string, q []float32, k, ef int) ([]engine.VectorHit, error) {
	if err := s.awaitTx(); err != nil {
		return nil, err
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	res := make([][]engine.VectorHit, len(s.engines))
	errs := make([]error, len(s.engines))
	var wg sync.WaitGroup
	for i, e := range s.engines {
		wg.Add(1)
		go func(i int, e *engine.Engine) {
			defer wg.Done()
			res[i], errs[i] = e.SearchVectors(collection, q, k, ef)
		}(i, e)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	all := make([]engine.VectorHit, 0, k*len(res))
	for _, part := range res {
		all = append(all, part...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Distance < all[j].Distance })
	if len(all) > k {
		all = all[:k]
	}
	return all, nil
}

// ---------- 事务 / 条件写 / 游标 / TTL ----------

// PutRecordEx 写入一条记录（带 TTL 与 CAS 期望版本）。单条记录永远只落一个分片，天然原子。
func (s *Shards) PutRecordEx(table, id string, doc json.RawMessage, ttl int64, expect *int64) (uint64, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	return s.pick(table, id).PutRecordEx(table, id, doc, ttl, expect)
}

// DeleteRecordEx 删除一条记录（带 CAS 期望版本）。
func (s *Shards) DeleteRecordEx(table, id string, expect *int64) (uint64, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	return s.pick(table, id).DeleteRecordEx(table, id, expect)
}

// Batch 原子批写。
//
// 单分片内的批写直接用引擎事务；涉及多个分片时走「协调记录 + 幂等重放」（见 tx.go），
// 并在提交期间持写屏障：要么全生效、要么全不生效，且任何单个读操作都看不到半提交状态。
// 跨分片 + if 前置条件：条件按 key 路由到各自分片，在片内原子判定；片间不隔离。
func (s *Shards) Batch(table string, ops []engine.Op, conds []engine.Cond, idem string, idemTTL int64) (engine.BatchResult, error) {
	if len(ops) == 0 && len(conds) == 0 {
		return engine.BatchResult{}, fmt.Errorf("%w: empty batch", engine.ErrInvalid)
	}
	groups := make(map[int][]engine.Op)
	order := make([]int, 0, len(s.engines))
	for _, op := range ops {
		i := s.shardIndex(table, op.ID)
		if _, ok := groups[i]; !ok {
			order = append(order, i)
		}
		groups[i] = append(groups[i], op)
	}
	for _, c := range conds {
		i := s.shardIndex(table, c.ID)
		if _, ok := groups[i]; !ok {
			// 纯条件、无对应 op：条件在目标分片上判定，归到该片即可。
			order = append(order, i)
			groups[i] = nil
		}
	}
	if len(order) == 1 {
		// 单分片：引擎内部事务本身原子，只需持读屏障，保证不会被跨片提交挡在中间。
		s.barrier.RLock()
		defer s.barrier.RUnlock()
		return s.engines[order[0]].Batch(table, ops, conds, idem, idemTTL)
	}
	sort.Ints(order)
	list := make([]txGroup, 0, len(order))
	for _, i := range order {
		list = append(list, txGroup{Shard: i, Ops: groups[i]})
	}
	// 前置条件跟着跨片走：每个条件的 ID 决定它落在哪片，由该片引擎在自己的事务里
	// 判定——「片内原子」这个前提没变。以前这里一律拒绝，等于 SQL 的批量 INSERT
	// （每行都带「必须不存在」）在 4 分片上必然 400；而放开又不能在
	// prepare/apply 里丢掉条件，否则跨片写入会静默覆盖已有 key。
	return s.batchCrossShard(table, list, conds, idem)
}

// FlushAll 让每个分片各自刷盘，返回其中的最大提交序号。
// 各片序号本来就不等（分片提交独立），PITR 是按片恢复的，所以取最大只用于日志/提示。
func (s *Shards) FlushAll() (uint64, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	var maxTs uint64
	for _, e := range s.engines {
		ts, err := e.FlushAll()
		if err != nil {
			return maxTs, err
		}
		if ts > maxTs {
			maxTs = ts
		}
	}
	return maxTs, nil
}

// BatchAutoIdem 与 Batch 相同，但允许内部调用方（SQL）不带 token。
//
// 为什么需要它：跨片批写强制要幂等 token，而 SQL 层没有「一次请求」的天然 id——
// 一句 `INSERT ... VALUES (多行)` 落到 4 片时必然 400，跨片下单直接不可用。
// 这里由分片层生成一次性 token，幂等记录只保留 10 分钟：
// 崩溃恢复靠协调记录（txID），不靠这个 token；token 只用于「同一次调用内部的重试」。
//
// 代价：跨请求重试（客户端超时重发同一句 SQL）不会被去重。这与单分片模式一致
// （单分片本来就没有 idem），且 2PC 的预提交保证不会写出半个事务。
func (s *Shards) BatchAutoIdem(table string, ops []engine.Op, conds []engine.Cond) (engine.BatchResult, error) {
	tok, err := randomToken()
	if err != nil {
		return engine.BatchResult{}, err
	}
	return s.Batch(table, ops, conds, tok, autoIdemTTL)
}

// autoIdemTTL 是自动生成的幂等标记保留时长：只需覆盖「一次 HTTP 请求的重试」窗口。
const autoIdemTTL = 600

func randomToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate idempotency token: %w", err)
	}
	return "auto-" + hex.EncodeToString(b[:]), nil
}

// ListPage 扇出到全部分片（各带同一个游标），按 id 归并后截断，More 取各片的并。
func (s *Shards) ListPage(table, idPrefix, after string, limit int) (engine.Page, error) {
	if err := s.awaitTx(); err != nil {
		return engine.Page{}, err
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	if limit <= 0 {
		limit = 100
	}
	res := make([]engine.Page, len(s.engines))
	errs := make([]error, len(s.engines))
	var wg sync.WaitGroup
	for i, e := range s.engines {
		wg.Add(1)
		go func(i int, e *engine.Engine) {
			defer wg.Done()
			// 每个分片都要给足 limit：归并后可能全部来自同一分片。
			res[i], errs[i] = e.ListPage(table, idPrefix, after, limit)
		}(i, e)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return engine.Page{}, err
		}
	}
	parts := make([][]engine.Record, len(res))
	more := false
	for i, p := range res {
		parts[i] = p.Records
		more = more || p.More
	}
	return mergePage(parts, more, limit), nil
}

// ListPageFrom 与 ListPage 相同，但下界可以是「含 start」的。扇出逻辑照抄 ListPage：
// 每个分片都要给足 limit，归并后可能全部来自同一分片。
func (s *Shards) ListPageFrom(table, idPrefix, start string, inclusive bool, limit int) (engine.Page, error) {
	if err := s.awaitTx(); err != nil {
		return engine.Page{}, err
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	if limit <= 0 {
		limit = 100
	}
	res := make([]engine.Page, len(s.engines))
	errs := make([]error, len(s.engines))
	var wg sync.WaitGroup
	for i, e := range s.engines {
		wg.Add(1)
		go func(i int, e *engine.Engine) {
			defer wg.Done()
			res[i], errs[i] = e.ListPageFrom(table, idPrefix, start, inclusive, limit)
		}(i, e)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return engine.Page{}, err
		}
	}
	parts := make([][]engine.Record, len(res))
	more := false
	for i, p := range res {
		parts[i] = p.Records
		more = more || p.More
	}
	return mergePage(parts, more, limit), nil
}

// QueryFieldPage 扇出字段等值查询（各带游标）后按 id 归并。
func (s *Shards) QueryFieldPage(table, field, value, after string, limit int) (engine.Page, error) {
	if err := s.awaitTx(); err != nil {
		return engine.Page{}, err
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	if limit <= 0 {
		limit = 100
	}
	res := make([]engine.Page, len(s.engines))
	errs := make([]error, len(s.engines))
	var wg sync.WaitGroup
	for i, e := range s.engines {
		wg.Add(1)
		go func(i int, e *engine.Engine) {
			defer wg.Done()
			res[i], errs[i] = e.QueryFieldPage(table, field, value, after, limit)
		}(i, e)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return engine.Page{}, err
		}
	}
	parts := make([][]engine.Record, len(res))
	more := false
	for i, p := range res {
		parts[i] = p.Records
		more = more || p.More
	}
	return mergePage(parts, more, limit), nil
}

// QueryOrdered 按声明排序字段升序：每片取前 limit 条，再按「排序值 + id」归并。
// 每片给足 limit 是正确性前提：全局前 N 一定落在各片的前 N 里。
func (s *Shards) QueryOrdered(table, field, after string, limit int) (engine.Page, error) {
	if err := s.awaitTx(); err != nil {
		return engine.Page{}, err
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	if limit <= 0 {
		limit = 100
	}
	// 游标记录只落在一个分片上：先在全库范围把它解析成排序值，再让每个分片按同一个键定位。
	var enc []byte
	if after != "" {
		doc, _, err := s.getRecordNoLock(table, after)
		if err != nil {
			return engine.Page{}, fmt.Errorf("%w: cursor record %q not found", engine.ErrInvalid, after)
		}
		v, ok := engine.SortValue(doc, field)
		if !ok {
			return engine.Page{}, fmt.Errorf("%w: cursor record %q has no sort value for %q", engine.ErrInvalid, after, field)
		}
		enc = v
	}
	res := make([]engine.Page, len(s.engines))
	errs := make([]error, len(s.engines))
	var wg sync.WaitGroup
	for i, e := range s.engines {
		wg.Add(1)
		go func(i int, e *engine.Engine) {
			defer wg.Done()
			res[i], errs[i] = e.QueryOrderedKey(table, field, enc, after, limit)
		}(i, e)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return engine.Page{}, err
		}
	}
	type item struct {
		rec engine.Record
		enc []byte
	}
	all := make([]item, 0, len(s.engines)*limit)
	more := false
	for _, p := range res {
		more = more || p.More
		for _, r := range p.Records {
			enc, ok := engine.SortValue(r.Doc, field)
			if !ok {
				continue
			}
			all = append(all, item{rec: r, enc: enc})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if c := bytes.Compare(all[i].enc, all[j].enc); c != 0 {
			return c < 0
		}
		return all[i].rec.ID < all[j].rec.ID
	})
	if len(all) > limit {
		all = all[:limit]
		more = true
	}
	out := make([]engine.Record, len(all))
	for i, it := range all {
		out[i] = it.rec
	}
	return engine.Page{Records: out, More: more}, nil
}

// SetSortKeys 在全部候选分片上登记同一份排序字段定义。
// 分片模式下某个 id 可能还没写进来，所以不能在「数据所在分片」上做，必须全片一致。
func (s *Shards) SetSortKeys(table string, fields []string) error {
	s.barrier.Lock()
	defer s.barrier.Unlock()
	for _, e := range s.engines {
		if err := e.SetSortKeys(table, fields); err != nil {
			return err
		}
	}
	return nil
}

// SortKeys 读任意一片的定义（所有分片保持同一份）。
func (s *Shards) SortKeys(table string) ([]string, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	if len(s.engines) == 0 {
		return nil, nil
	}
	return s.engines[0].SortKeys(table)
}

// ---------- 降序（反向迭代器） ----------

// QueryOrderedDesc 按声明排序字段降序：每片取前 limit 条，再按「排序值降序 + id 降序」归并。
func (s *Shards) QueryOrderedDesc(table, field, before string, limit int) (engine.Page, error) {
	if err := s.awaitTx(); err != nil {
		return engine.Page{}, err
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	if limit <= 0 {
		limit = 100
	}
	var enc []byte
	if before != "" {
		doc, _, err := s.getRecordNoLock(table, before)
		if err != nil {
			return engine.Page{}, fmt.Errorf("%w: cursor record %q not found", engine.ErrInvalid, before)
		}
		v, ok := engine.SortValue(doc, field)
		if !ok {
			return engine.Page{}, fmt.Errorf("%w: cursor record %q has no sort value for %q", engine.ErrInvalid, before, field)
		}
		enc = v
	}
	res := make([]engine.Page, len(s.engines))
	errs := make([]error, len(s.engines))
	var wg sync.WaitGroup
	for i, e := range s.engines {
		wg.Add(1)
		go func(i int, e *engine.Engine) {
			defer wg.Done()
			res[i], errs[i] = e.QueryOrderedDescKey(table, field, enc, before, limit)
		}(i, e)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return engine.Page{}, err
		}
	}
	return mergeOrdered(res, field, limit, true), nil
}

// ListPageDesc 按 id 降序扇出归并。
func (s *Shards) ListPageDesc(table, idPrefix, before string, limit int) (engine.Page, error) {
	if err := s.awaitTx(); err != nil {
		return engine.Page{}, err
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	if limit <= 0 {
		limit = 100
	}
	res := make([]engine.Page, len(s.engines))
	errs := make([]error, len(s.engines))
	var wg sync.WaitGroup
	for i, e := range s.engines {
		wg.Add(1)
		go func(i int, e *engine.Engine) {
			defer wg.Done()
			res[i], errs[i] = e.ListPageDesc(table, idPrefix, before, limit)
		}(i, e)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return engine.Page{}, err
		}
	}
	parts := make([][]engine.Record, len(res))
	more := false
	for i, p := range res {
		parts[i] = p.Records
		more = more || p.More
	}
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	all := make([]engine.Record, 0, total)
	for _, p := range parts {
		all = append(all, p...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID > all[j].ID })
	more = more || total > limit
	if len(all) > limit {
		all = all[:limit]
	}
	return engine.Page{Records: all, More: more}, nil
}

// mergeOrdered 按排序值归并「已按排序值排好序」的各片结果。
// 每片都给足了 limit，所以全局前 N 一定落在各片的前 N 里（归并正确性的前提）。
func mergeOrdered(res []engine.Page, field string, limit int, desc bool) engine.Page {
	type item struct {
		rec engine.Record
		enc []byte
	}
	all := make([]item, 0, len(res)*limit)
	more := false
	for _, p := range res {
		more = more || p.More
		for _, r := range p.Records {
			enc, ok := engine.SortValue(r.Doc, field)
			if !ok {
				continue
			}
			all = append(all, item{rec: r, enc: enc})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		c := bytes.Compare(all[i].enc, all[j].enc)
		if desc {
			c = -c
		}
		if c != 0 {
			return c < 0
		}
		if desc {
			return all[i].rec.ID > all[j].rec.ID
		}
		return all[i].rec.ID < all[j].rec.ID
	})
	if len(all) > limit {
		all = all[:limit]
		more = true
	}
	out := make([]engine.Record, len(all))
	for i, it := range all {
		out[i] = it.rec
	}
	return engine.Page{Records: out, More: more}
}

// RotateKey 在线轮换所有分片的密钥（各分片独立、幂等）。
func (s *Shards) RotateKey() (arc.RotateReport, error) {
	var total arc.RotateReport
	for _, e := range s.engines {
		rep, err := e.RotateKey()
		if err != nil {
			return total, err
		}
		total.Files += rep.Files
		total.Bytes += rep.Bytes
		total.VecSegments += rep.VecSegments
		total.WALRolled = total.WALRolled || rep.WALRolled
		total.NoOldKey = total.NoOldKey && rep.NoOldKey
	}
	return total, nil
}

// SnapshotConsistent 报告分片模式能否给出跨表一致快照：不能。
// LastTs 取的是各片最大值，同一事务里两次读之间别的请求仍可能落在不同分片，
// 拼起来不是任何一个时间点的全局状态。既然给不出，就明确拒绝 REPEATABLE READ，
// 而不是「看起来支持、实际只是读了几个不同时刻」。
func (s *Shards) SnapshotConsistent() bool { return false }

// ErrCrossShardTx 表示一个需要跨表原子的事务落在了多个分片上。
// 明确拒绝而不是「逐片提交、祈祷都成功」：后者一旦中途失败就是数据损坏。
var ErrCrossShardTx = errors.New("shard: this transaction writes to more than one shard; cross-table atomic commits are only supported inside a single shard")

// BatchMulti 一次性提交跨表的写。
//
// 语义：只要所有写都落在同一个分片，就用该分片引擎的 BatchMulti（一次 WAL 记录，真正原子）；
// 跨分片时明确报 ErrCrossShardTx。之所以不做跨片 2PC：本项目没有全局事务表、
// 也没有读端的 intent 阻塞，硬做出来的 2PC 只能在「提交失败」时给出半个事务，
// 那比直接拒绝危险得多。
func (s *Shards) BatchMulti(ops []engine.TableOp, idem string, idemTTL int64) (engine.BatchResult, error) {
	if len(ops) == 0 {
		return engine.BatchResult{}, fmt.Errorf("%w: empty batch", engine.ErrInvalid)
	}
	target := -1
	shards := make(map[int]bool, 2)
	for _, to := range ops {
		i := s.shardIndex(to.Table, to.Op.ID)
		shards[i] = true
		target = i
	}
	if len(shards) > 1 {
		return engine.BatchResult{}, fmt.Errorf("%w: %d shards involved", ErrCrossShardTx, len(shards))
	}
	if err := s.awaitTx(); err != nil {
		return engine.BatchResult{}, err
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	return s.engines[target].BatchMulti(ops, idem, idemTTL)
}

// SetWriteGuard 把集群写栅栏装到每个分片上：每个分片的写事务临界区内都会检查，
// 「先问是不是主、再写」的窗口因此消失。
func (s *Shards) SetWriteGuard(fn func() error) {
	for _, e := range s.engines {
		e.SetWriteGuard(fn)
	}
}
