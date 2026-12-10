package engine

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/policy"
)

// 键空间布局。所有键都以单字符类型前缀开头，避免不同对象互相踩踏。
//
//	d|<table>|<id>        文档记录，值为 JSON
//	v|<collection>|<id>   向量记录，值为 dim|float32*dim|metadata
//	#collections|<name>   集合元数据，值为 JSON
//	#auth|<sha256>        API Key 摘要，值为 JSON
const (
	recPrefix   = "d|"
	vecPrefix   = "v|"
	colPrefix   = "#collections|"
	authPrefix  = "#auth|"
	indexSubdir = "idx"
)

// ErrConflict 表示集合已存在且参数不一致。
var ErrConflict = errors.New("engine: conflict")

// ErrInvalid 表示入参不合法。
var ErrInvalid = errors.New("engine: invalid argument")

// Record 是一条文档记录。
type Record struct {
	ID  string          `json:"id"`
	Doc json.RawMessage `json:"doc"`
	Ts  uint64          `json:"ts,omitempty"`
}

// VectorHit 是一条向量检索结果。
type VectorHit struct {
	ID       string          `json:"id"`
	Distance float32         `json:"distance"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// CollectionInfo 描述一个向量集合。
type CollectionInfo struct {
	Name     string `json:"name"`
	Dim      int    `json:"dim"`
	Metric   string `json:"metric"`
	Count    int    `json:"count"`
	Segments int    `json:"segments"` // 已封盘的段数（段式索引的诊断信息）
}

// Engine 是建立在自研 LSM 引擎之上的数据库实例：文档记录 + 向量集合。
type Engine struct {
	db  *arc.DB
	dir string

	mu   sync.RWMutex
	cols map[string]*collection

	// 声明式排序字段：写路径每次都要用，缓存在内存，改动时同步更新。
	sortMu   sync.RWMutex
	sortKeys map[string][]string

	// nodeID 是集群模式下的本节点身份；为空表示单机（不写合并水位）。
	nodeID string

	// encKey 是静态加密密钥（nil 表示不加密）；打开向量集合时要一起传下去。
	// encOld 是轮换期间的只读旧钥，读旧段要用。
	encKey []byte
	encOld [][]byte

	// 审计链：auditMu 串行化「读链尾→算 MAC→写库」，auditKey 是 HMAC 密钥。
	auditMu   sync.Mutex
	auditKey  []byte
	auditLast string
	auditTs   uint64
	auditSink func(AuditEntry)
	// anchorPath 非空时把链尾定期锚定到库外文件（见 anchor.go）。
	anchorPath string
	anchor     anchorState

	// 第三方时间戳（RFC 3161，见 tsa.go）：tsaURL 非空时每条锚定都要拿到 TSA 的签名，
	// tsaRoots 非空才做证书链校验，否则只验签名自洽（并在报告里说清楚）。
	tsaURL     string
	tsaRoots   *x509.CertPool
	tsaTimeout time.Duration

	// vecSegSize 是向量活跃段封盘阈值的默认值（来自引擎配置），集合级 Options 可覆盖。
	vecSegSize int

	closeOnce  sync.Once
	clock      func() time.Time // 测试注入；nil 表示用系统时间
	guardMu    sync.RWMutex
	writeGuard func() error // 集群写栅栏（在写事务临界区内调用）
	stopCh     chan struct{}
	sweepWG    sync.WaitGroup
	anchorWG   sync.WaitGroup
	sweepErr   atomic.Value // string，后台清理最近一次错误
}

type collection struct {
	name   string
	dim    int
	metric string

	mu sync.Mutex // 串行化同一集合的写入（记录与索引必须同序推进）
	// vec 是段式向量索引：历史段只读 mmap，内存里只有活跃段与热点页。
	// id 映射由它自己维护，引擎不再需要 byID/ids 两份并行结构。
	vec *arc.VecStore
}

// Options 是引擎启动参数。
type Options struct {
	Dir            string
	MemtableSize   int
	SyncWrites     bool
	L0Trigger      int
	LevelSize      []int64
	BlockCacheSize int64
	M              int // HNSW 每层邻居上限
	EfConstruction int
	// CompactBytesPerSec 限制每个分片的压实写入速率（字节/秒），0 表示不限速。
	CompactBytesPerSec int64
	// TTLSweepInterval 是过期记录清理周期，<=0 表示关闭后台清理（仍可手动调 SweepExpired）。
	TTLSweepInterval time.Duration
	// Now 注入时钟，仅测试使用。
	Now func() time.Time
	// VecSegSize 是向量活跃段的封盘阈值（默认 20000）。测试用小值强制多段。
	VecSegSize int
	// NodeID 是集群模式下的节点身份：非空时本地写会记合并水位（见 merge.go）。
	NodeID string
	// AuditKey 是审计链的 HMAC 密钥（库外提供）。为空时用纯哈希链，
	// 仍能发现未重算的篡改，但挡不住有写权限的人整链重算。
	AuditKey []byte
	// EncryptionKey 非空时整个数据目录静态加密（32 字节）：
	// SST/WAL/向量段全部密文落盘。启用后明文目录会拒绝启动，需先 `lidb -encrypt`。
	EncryptionKey []byte
	// EncryptionOldKeys 是只读旧钥（在线轮换期间）：读旧文件用，写永远用 EncryptionKey。
	EncryptionOldKeys [][]byte
	// KeepVersions / HistoryWindow 是版本回收的两个参数，含义见 arc.Options。
	// 0 表示用引擎默认值（3 个版本 / 24h）。
	KeepVersions  int
	HistoryWindow time.Duration
	// WALArchiveDir 非空时把轮转前的 WAL 归档到该目录（PITR 用，必须在数据目录之外）。
	WALArchiveDir string
	// ReadOnlyReplica 让本实例拒绝本地写（从库模式，只能通过复制应用数据）。
	ReadOnlyReplica bool
	// ReplRetain 由主库的复制槽提供：刷盘后删旧 WAL 时，文件里还有 ts 大于它就必须留着。
	ReplRetain func() uint64
	// SyncAck 在半同步模式下于提交落盘后调用，返回错误表示副本未确认（提交本身已持久化）。
	SyncAck func(uint64) error
}

func (o Options) arcOptions() arc.Options {
	if o.BlockCacheSize == 0 {
		o.BlockCacheSize = 64 << 20
	}
	return arc.Options{
		Dir:                o.Dir,
		MemtableSize:       o.MemtableSize,
		SyncWrites:         o.SyncWrites,
		L0Trigger:          o.L0Trigger,
		LevelSize:          o.LevelSize,
		BlockCacheSize:     o.BlockCacheSize,
		CompactBytesPerSec: o.CompactBytesPerSec,
		EncryptionKey:      o.EncryptionKey,
		EncryptionOldKeys:  o.EncryptionOldKeys,
		KeepVersions:       o.KeepVersions,
		HistoryWindow:      o.HistoryWindow,
		ReadOnlyReplica:    o.ReadOnlyReplica,
		WALArchiveDir:      o.WALArchiveDir,
		ReplRetain:         o.ReplRetain,
		SyncAck:            o.SyncAck,
	}
}

// SetWriteGuard 安装集群写栅栏。fn 在写事务的临界区内被调用，
// 返回错误即拒绝这次写——这样「是不是主」的判断和写入之间没有窗口。
func (e *Engine) SetWriteGuard(fn func() error) {
	e.guardMu.Lock()
	e.writeGuard = fn
	e.guardMu.Unlock()
}

func (e *Engine) checkGuard() error {
	e.guardMu.RLock()
	fn := e.writeGuard
	e.guardMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// ErrNotLeader 由写栅栏返回：本节点不是主，这次写必须换主重试。
var ErrNotLeader = errors.New("engine: this node is not the leader")

// SnapshotConsistent 报告本引擎能否给出「跨表一致」的快照读。
// 单库所有表共用一条 WAL 与同一个提交序号，所以可以（REPEATABLE READ 成立）。
func (e *Engine) SnapshotConsistent() bool { return true }

// Open 打开数据库目录，装载记录与向量集合索引。
func Open(opts Options) (*Engine, error) {
	if opts.Dir == "" {
		return nil, fmt.Errorf("%w: dir required", ErrInvalid)
	}
	if err := os.MkdirAll(filepath.Join(opts.Dir, indexSubdir), 0o755); err != nil {
		return nil, err
	}
	db, err := arc.Open(opts.Dir, opts.arcOptions())
	if err != nil {
		return nil, err
	}
	e := &Engine{
		nodeID:     opts.NodeID,
		encKey:     opts.EncryptionKey,
		encOld:     opts.EncryptionOldKeys,
		auditKey:   opts.AuditKey,
		vecSegSize: opts.VecSegSize,
		db:         db,
		dir:        opts.Dir,
		cols:       make(map[string]*collection),
		sortKeys:   make(map[string][]string),
		clock:      opts.Now,
		stopCh:     make(chan struct{}),
	}
	if err := e.loadCollections(opts); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := e.loadSortKeys(); err != nil {
		_ = db.Close()
		return nil, err
	}
	// 恢复审计链尾：不恢复的话每次重启后新记录的 prev 都是空串，
	// verify 会把「重启」当成「链被截断」。
	e.loadAuditTail()
	if opts.TTLSweepInterval > 0 {
		e.sweepWG.Add(1)
		go func() {
			defer e.sweepWG.Done()
			e.sweepLoop(opts.TTLSweepInterval)
		}()
	}
	return e, nil
}

// EncryptionEnabled 报告本实例是否启用了静态加密（只读诊断用）。
func (e *Engine) EncryptionEnabled() bool { return len(e.encKey) > 0 }

// Close 关闭引擎。可重复调用（测试与运维脚本会顺手关两次），第二次为空操作。
func (e *Engine) Close() error {
	e.closeOnce.Do(func() {
		close(e.stopCh)
	})
	e.sweepWG.Wait()
	e.anchorWG.Wait()
	e.mu.Lock()
	cols := make([]*collection, 0, len(e.cols))
	for _, c := range e.cols {
		cols = append(cols, c)
	}
	e.mu.Unlock()
	for _, c := range cols {
		c.mu.Lock()
		if err := e.saveIndex(c); err != nil {
			c.mu.Unlock()
			return err
		}
		c.mu.Unlock()
	}
	return e.db.Close()
}

func (e *Engine) LastTs() uint64 { return e.db.LastTs() }

// SubmittedTs 是复制流的上界：已写进 WAL 的最大序号（≥ LastTs）。
// 复制端点判「从库是否领先主库」必须用它，见 arc.DB.SubmittedTs。
func (e *Engine) SubmittedTs() uint64 { return e.db.SubmittedTs() }

// WALSince / ApplyReplicated / SetReadOnly 是物理复制在引擎层的三个入口。
func (e *Engine) WALSince(after uint64, limit int) ([]arc.ReplRecord, error) {
	return e.db.WALSince(after, limit)
}
func (e *Engine) ApplyReplicated(recs []arc.ReplRecord) (uint64, error) {
	return e.db.ApplyReplicated(recs)
}
func (e *Engine) WaitAfter(ts uint64, timeout time.Duration) uint64 {
	return e.db.WaitAfter(ts, timeout)
}

func (e *Engine) SetReadOnly(on bool) { e.db.SetReadOnly(on) }
func (e *Engine) ReadOnly() bool      { return e.db.ReadOnly() }
func (e *Engine) Stats() arc.Stats    { return e.db.Stats() }

// SnapshotTo 把整库导出一份在线一致副本（不停写，见 arc.DB.SnapshotTo）。
// 目录必须为空：备份覆盖别人的目录是最难查的事故之一。
func (e *Engine) SnapshotTo(dst string) (arc.SnapshotManifest, error) {
	info, err := e.db.SnapshotTo(dst)
	if err != nil {
		return arc.SnapshotManifest{}, err
	}
	m := arc.SnapshotManifest{
		Format:    1,
		CreatedAt: time.Now().UTC(),
		Shards:    1,
		// 用 arc 给的边界，不能用 e.db.LastTs()：那是写完之后的时钟，
		// 复制过程中还在往前走，拿它当标签会标出一个副本里并不存在的点。
		ShardTs: []uint64{info.Ts},
		Files:   info.SSTFiles,
		Bytes:   info.Bytes,
		Dir:     dst,
	}
	if err := arc.WriteSnapshotManifest(dst, m); err != nil {
		return m, err
	}
	return m, nil
}
func (e *Engine) Dir() string { return e.dir }

// WaitIdle 等后台刷盘与压实排空。写入返回只代表已进 WAL，要确认落盘或校验压实结果时用它。
func (e *Engine) WaitIdle() error { return e.db.WaitIdle() }

// Verify 校验 LSM 结构（层内不重叠、SST 可读、MANIFEST 与层结构一致）。
// 只读，可以对着线上副本跑；返回空切片表示通过。
func (e *Engine) Verify() ([]arc.IntegrityIssue, error) { return e.db.Verify() }

// Ready 报告引擎是否可写（后台刷盘失败时不可写）。
func (e *Engine) Ready() error { return e.db.Ready() }

func key(prefix, name, id string) string { return prefix + name + "|" + id }

// prefixEnd 返回前缀的上界（末字节进位），用于半开区间扫描。
func prefixEnd(p string) string {
	b := []byte(p)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1])
		}
	}
	return ""
}

func validName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func validID(s string) bool {
	if s == "" || len(s) > 512 {
		return false
	}
	return !strings.ContainsAny(s, "|\n\r\x00")
}

// ---------- 文档记录 ----------

// PutRecord 写入或覆盖一条 JSON 文档，返回提交版本号。
// PutRecord 写入/覆盖一条文档（无 TTL、无前置条件）。
// 走 PutRecordEx 的同一套事务路径：记录、字段索引、排序索引、TTL 元数据在同一个临界区里改。
func (e *Engine) PutRecord(table, id string, doc json.RawMessage) (uint64, error) {
	return e.PutRecordEx(table, id, doc, 0, nil)
}

// GetRecord 读取一条文档，返回内容与当前版本号（X-Arc-Ts / CAS 用）。
// 已过期（TTL 到期）的记录视同不存在：读路径过滤，物理删除交给后台清理。
func (e *Engine) GetRecord(table, id string) (json.RawMessage, uint64, error) {
	if !validName(table) || !validID(id) {
		return nil, 0, fmt.Errorf("%w: bad table or id", ErrInvalid)
	}
	v, ts, err := e.db.GetVersioned(recKey(table, id))
	if err != nil {
		return nil, 0, err
	}
	exp, err := e.expired(table, id)
	if err != nil {
		return nil, 0, err
	}
	if exp {
		return nil, 0, arc.ErrNotFound
	}
	return json.RawMessage(v), ts, nil
}

// DeleteRecord 删除一条文档（写墓碑，旧版本在压实时淘汰），并清掉它的索引键。
func (e *Engine) DeleteRecord(table, id string) (uint64, error) {
	return e.DeleteRecordEx(table, id, nil)
}

// ListRecords 是 ListPage 的便捷版：只要这一页的记录，不要 More 标记。
func (e *Engine) ListRecords(table, idPrefix string, limit int) ([]Record, error) {
	p, err := e.ListPage(table, idPrefix, "", limit)
	if err != nil {
		return nil, err
	}
	return p.Records, nil
}

// ListPage 按 id 升序分页。prefix 限定 id 前缀，after 是上一页最后一条的 id（严格大于，游标）。
// 返回的 Page.More 由引擎继续向后扫一条确认，不由调用方按条数猜。
func (e *Engine) ListPage(table, idPrefix, after string, limit int) (Page, error) {
	if !validName(table) {
		return Page{}, fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	limit = clampLimit(limit)
	head := recPrefix + table + "|"
	start := idPrefix
	if after != "" {
		if c := idAfter(after); c > start {
			start = c
		}
	}
	end := prefixEnd(head + idPrefix)
	if end == "" {
		end = prefixEnd(head)
	}
	if idPrefix == "" && after != "" {
		end = prefixEnd(head)
	}
	return e.scanRecordPage(table, head, start, end, limit)
}

// ListPageFrom 从「id 与 start 的关系」划定区间起点取一页：inclusive 时含 start 本身，
// 否则等价于 ListPage 的 after（严格大于）。
//
// 存在的理由：SQL 的 `WHERE id >= $1 ORDER BY id LIMIT 20`（订单列表第一页的写法）
// 过去没有对应口子——引擎只有 after 语义，于是整条查询退回全表扫：实测 21 万行的表
// 直接撞上 20 万行扫描上限返回 400，20 万行以内则是 1.3 秒。区间下界是 B 树式索引
// 最基本的用法，缺了它「分页」在大表上不可用。
func (e *Engine) ListPageFrom(table, idPrefix, start string, inclusive bool, limit int) (Page, error) {
	if !validName(table) {
		return Page{}, fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	limit = clampLimit(limit)
	head := recPrefix + table + "|"
	// start 与 after 同语义：完整的 id（含前缀），不是「前缀后面的那段」。
	from := idPrefix
	if start != "" {
		from = start
		if !inclusive {
			from = idAfter(start)
		}
		if idPrefix != "" && from < idPrefix {
			from = idPrefix
		}
	}
	end := prefixEnd(head + idPrefix)
	if end == "" {
		end = prefixEnd(head)
	}
	return e.scanRecordPage(table, head, from, end, limit)
}

// listPageBudget 与 ListPage 同参，但额外限制一页正文的累计字节数。
// 管理类全表扫描（索引重建、集合重建）不能只按条数分页：1000 行 × 1MB 正文
// 就是一页 1GB，比整表条数限制失效得多。maxBytes<=0 表示不限制。
func (e *Engine) listPageBudget(table, after string, limit, maxBytes int) (Page, error) {
	if !validName(table) {
		return Page{}, fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	limit = clampLimit(limit)
	head := recPrefix + table + "|"
	start := ""
	if after != "" {
		if c := idAfter(after); c > start {
			start = c
		}
	}
	return e.scanRecordPageAt(table, head, start, prefixEnd(head), limit, e.db.NewSnapshot(), maxBytes)
}

// ListPageAt 在指定提交序号上翻页（可重复读 / 时间旅行）。
func (e *Engine) ListPageAt(table, idPrefix, after string, limit int, ts uint64) (Page, error) {
	if !validName(table) {
		return Page{}, fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	limit = clampLimit(limit)
	head := recPrefix + table + "|"
	start := idPrefix
	if after != "" {
		if c := idAfter(after); c > start {
			start = c
		}
	}
	end := prefixEnd(head + idPrefix)
	if end == "" {
		end = prefixEnd(head)
	}
	if idPrefix == "" && after != "" {
		end = prefixEnd(head)
	}
	return e.scanRecordPageAt(table, head, start, end, limit, e.db.NewSnapshotAt(ts), 0)
}

// GetRecordAt 读指定提交序号上的版本。
func (e *Engine) GetRecordAt(table, id string, ts uint64) (json.RawMessage, uint64, error) {
	if !validName(table) || !validID(id) {
		return nil, 0, fmt.Errorf("%w: bad table or id", ErrInvalid)
	}
	snap := e.db.NewSnapshotAt(ts)
	v, err := snap.Get(recKey(table, id))
	if err != nil {
		return nil, 0, err
	}
	exp, err := e.expiredAt(table, id, snap.Ts())
	if err != nil {
		return nil, 0, err
	}
	if exp {
		return nil, 0, arc.ErrNotFound
	}
	return json.RawMessage(v), snap.Ts(), nil
}

// SnapshotTs 返回当前最新提交序号，作为「可重复读」定格点。
// FlushAll 强制刷盘并返回刷盘后的提交序号（PITR 前推进归档点用）。
func (e *Engine) FlushAll() (uint64, error) { return e.db.FlushAll() }

func (e *Engine) SnapshotTs() uint64 { return e.db.LastTs() }

// tableHasTTL 判断这张表是否有过 TTL 写入。没有就不必为每一行做一次
// 「查过期时间」的点查——这是全表扫描里最大的一笔冤枉开销（每行多一次读）。
func (e *Engine) tableHasTTL(table string) bool {
	kv, err := e.db.NewSnapshot().Scan(ttlPrefix+table+"|", prefixEnd(ttlPrefix+table+"|"), 1)
	return err == nil && len(kv) > 0
}

// CountField 数某一列的非空行数（distinct=true 时数不同取值）。
// 实现上只扫记录键值、按字节找 `"col":`，不做 JSON 反序列化——
// 这就是「覆盖索引式」的计数：省掉解码，但不省 LSM 顺序扫。
func (e *Engine) CountField(table, field string, distinct bool) (int64, error) {
	if !validName(table) || !validName(field) {
		return 0, fmt.Errorf("%w: bad table or field", ErrInvalid)
	}
	snap := e.db.NewSnapshot()
	head := recPrefix + table + "|"
	end := prefixEnd(head)
	hasTTL := e.tableHasTTL(table)
	needle := []byte(`"` + field + `":`)
	var n int64
	var seen map[string]struct{}
	if distinct {
		seen = map[string]struct{}{}
	}
	cursor := head
	for {
		kv, err := snap.Scan(cursor, end, 2000)
		if err != nil {
			return 0, err
		}
		if len(kv) == 0 {
			break
		}
		for _, p := range kv {
			if hasTTL {
				id := strings.TrimPrefix(p.Key, head)
				exp, err := e.expired(table, id)
				if err != nil {
					return 0, err
				}
				if exp {
					continue
				}
			}
			v, ok := fieldValueBytes(p.Value, needle)
			if !ok {
				continue
			}
			if !distinct {
				n++
				continue
			}
			if _, dup := seen[string(v)]; !dup {
				seen[string(v)] = struct{}{}
			}
		}
		cursor = idAfter(kv[len(kv)-1].Key)
		if len(kv) < 2000 {
			break
		}
	}
	if distinct {
		return int64(len(seen)), nil
	}
	return n, nil
}

// FieldValueSet 取某一列的全部非空取值（原始 JSON 片段），供跨分片合并 distinct。
func (e *Engine) FieldValueSet(table, field string) (map[string]struct{}, error) {
	if !validName(table) || !validName(field) {
		return nil, fmt.Errorf("%w: bad table or field", ErrInvalid)
	}
	snap := e.db.NewSnapshot()
	head := recPrefix + table + "|"
	end := prefixEnd(head)
	hasTTL := e.tableHasTTL(table)
	needle := []byte(`"` + field + `":`)
	out := map[string]struct{}{}
	cursor := head
	for {
		kv, err := snap.Scan(cursor, end, 2000)
		if err != nil {
			return nil, err
		}
		if len(kv) == 0 {
			break
		}
		for _, p := range kv {
			if hasTTL {
				id := strings.TrimPrefix(p.Key, head)
				exp, err := e.expired(table, id)
				if err != nil {
					return nil, err
				}
				if exp {
					continue
				}
			}
			if v, ok := fieldValueBytes(p.Value, needle); ok {
				out[string(v)] = struct{}{}
			}
		}
		cursor = idAfter(kv[len(kv)-1].Key)
		if len(kv) < 2000 {
			break
		}
	}
	return out, nil
}

// fieldValueBytes 在文档原始字节里取出某列的 JSON 值（不算 NULL）。
// 必须精确截出一个值：直接把「列名之后的全部字节」当值会让不同行的同一取值
// 因为后面的字段不同而被当成两个值（distinct 计数就错了）。
func fieldValueBytes(doc, needle []byte) ([]byte, bool) {
	i := bytes.Index(doc, needle)
	if i < 0 {
		return nil, false
	}
	rest := bytes.TrimLeft(doc[i+len(needle):], " ")
	if len(rest) == 0 || bytes.HasPrefix(rest, []byte("null")) {
		return nil, false
	}
	end := jsonValueEnd(rest)
	if end <= 0 {
		return nil, false
	}
	return rest[:end], true
}

// jsonValueEnd 返回从 b 开头的一个完整 JSON 值的字节长度（b 已是合法 JSON 片段）。
func jsonValueEnd(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	switch b[0] {
	case '"':
		for i := 1; i < len(b); i++ {
			switch b[i] {
			case '\\':
				i++
			case '"':
				return i + 1
			}
		}
		return 0
	case '{', '[':
		depth := 0
		inStr := false
		for i := 0; i < len(b); i++ {
			c := b[i]
			if inStr {
				if c == '\\' {
					i++
				} else if c == '"' {
					inStr = false
				}
				continue
			}
			switch c {
			case '"':
				inStr = true
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return 0
	default:
		for i := 0; i < len(b); i++ {
			switch b[i] {
			case ',', '}', ']', ' ', '\n', '\t', '\r':
				return i
			}
		}
		return len(b)
	}
}

// CountRecords 只数行数，不读文档内容：用于 COUNT(*) 这类不关心具体值的查询。
// 仍然是一次顺序扫，但省掉了「每行查一次过期时间」与 JSON 拷贝。
func (e *Engine) CountRecords(table, idPrefix string) (int64, error) {
	if !validName(table) {
		return 0, fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	snap := e.db.NewSnapshot()
	head := recPrefix + table + "|"
	end := prefixEnd(head + idPrefix)
	if end == "" {
		end = prefixEnd(head)
	}
	hasTTL := e.tableHasTTL(table)
	var n int64
	from := head + idPrefix
	for {
		kv, err := snap.Scan(from, end, 2000)
		if err != nil {
			return 0, err
		}
		if len(kv) == 0 {
			break
		}
		for _, p := range kv {
			if hasTTL {
				id := strings.TrimPrefix(p.Key, head)
				exp, err := e.expired(table, id)
				if err != nil {
					return 0, err
				}
				if exp {
					continue
				}
			}
			n++
		}
		from = idAfter(kv[len(kv)-1].Key)
		if len(kv) < 2000 {
			break
		}
	}
	return n, nil
}

// scanRecordPage 扫记录区间并在读路径过滤过期项。
func (e *Engine) scanRecordPage(table, head, start, end string, limit int) (Page, error) {
	return e.scanRecordPageAt(table, head, start, end, limit, e.db.NewSnapshot(), 0)
}

// scanRecordPageAt 与 scanRecordPage 相同，只是读指定的快照（时间旅行 / 可重复读）。
func (e *Engine) scanRecordPageAt(table, head, start, end string, limit int, snap *arc.Snapshot, maxBytes int) (Page, error) {
	hasTTL := e.tableHasTTL(table)
	used := 0
	out := make([]Record, 0, limit)
	from := head + start
	if start == "" {
		from = head
	}
	for {
		need := limit - len(out) + 1
		if need < 16 {
			need = 16
		}
		// 预算透传到库层：按条数要 1001 条会把 1001 个大 value 全部复制出来，
		// 到 engine 层再截断已经晚了。
		budget := 0
		if maxBytes > 0 {
			budget = maxBytes - used
			if budget <= 0 {
				budget = 1
			}
		}
		kv, err := snap.ScanBudget(from, end, need, budget)
		if err != nil {
			return Page{}, err
		}
		if len(kv) == 0 {
			break
		}
		for _, p := range kv {
			id := strings.TrimPrefix(p.Key, head)
			if hasTTL {
				exp, err := e.expiredAt(table, id, snap.Ts())
				if err != nil {
					return Page{}, err
				}
				if exp {
					continue
				}
			}
			if len(out) == limit {
				return Page{Records: out, More: true}, nil
			}
			// 字节预算：已经攒够一页正文就收尾（至少留一行，保证游标能前进）。
			if maxBytes > 0 && used+len(p.Value) > maxBytes && len(out) > 0 {
				return Page{Records: out, More: true}, nil
			}
			used += len(p.Value)
			out = append(out, Record{ID: id, Doc: json.RawMessage(p.Value), Ts: p.Ts})
		}
		from = idAfter(kv[len(kv)-1].Key)
		if len(kv) < need {
			break
		}
	}
	return Page{Records: out}, nil
}

// ---------- 向量集合 ----------

func (e *Engine) colMetaPath(name string) string {
	return filepath.Join(e.dir, indexSubdir, name+".meta")
}

// vecDir 是段式索引的目录：里面是 seg-*.vseg / *.tomb / ids.json。
// 旧的 <name>.hnsw 单文件不再使用；升级后首次启动会按记录重建索引（见 restoreCollection）。
func (e *Engine) vecDir(name string) string {
	return filepath.Join(e.dir, indexSubdir, name+".vec")
}

type colMeta struct {
	Dim      int    `json:"dim"`
	Metric   string `json:"metric"`
	Ts       uint64 `json:"ts"`       // 落盘时的引擎版本号
	Nodes    int    `json:"nodes"`    // 活条目数
	Segments int    `json:"segments"` // 已封盘的段数
}

// CreateCollection 创建向量集合；已存在且参数一致时幂等返回。
func (e *Engine) CreateCollection(name string, dim int, metric string, opts Options) error {
	if !validName(name) {
		return fmt.Errorf("%w: bad collection name", ErrInvalid)
	}
	if dim <= 0 || dim > 4096 {
		return fmt.Errorf("%w: dim must be in 1..4096", ErrInvalid)
	}
	if metric == "" {
		metric = "l2"
	}
	if metric != "l2" && metric != "cosine" {
		return fmt.Errorf("%w: metric must be l2 or cosine", ErrInvalid)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if c, ok := e.cols[name]; ok {
		if c.dim != dim || c.metric != metric {
			return fmt.Errorf("%w: collection %s exists with dim=%d metric=%s", ErrConflict, name, c.dim, c.metric)
		}
		return nil
	}
	meta, _ := json.Marshal(map[string]any{"dim": dim, "metric": metric})
	if _, err := e.db.Put(colPrefix+name, meta); err != nil {
		return err
	}
	vec, err := arc.OpenVecStore(arc.VecStoreOptions{
		Dir: e.vecDir(name), Dim: dim, M: mOf(opts), EfConstruction: efOf(opts),
		SegSize: e.segSizeOf(opts), Seed: 1, EncryptionKey: e.encKey, EncryptionOldKeys: e.encOld,
	})
	if err != nil {
		return err
	}
	e.cols[name] = &collection{name: name, dim: dim, metric: metric, vec: vec}
	return nil
}

// segSizeOf 是活跃段封盘阈值：集合级 Options > 引擎配置 > 默认 20000。
// 集合级优先是为了让单个集合能单独调小（比如实验性集合），引擎级是运维的默认值。
func (e *Engine) segSizeOf(o Options) int {
	if o.VecSegSize > 0 {
		return o.VecSegSize
	}
	if e.vecSegSize > 0 {
		return e.vecSegSize
	}
	return 20000
}

func mOf(o Options) int {
	if o.M > 0 {
		return o.M
	}
	return 16
}

func efOf(o Options) int {
	if o.EfConstruction > 0 {
		return o.EfConstruction
	}
	return 200
}

// Collections 列出全部集合。
func (e *Engine) Collections() []CollectionInfo {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]CollectionInfo, 0, len(e.cols))
	for _, c := range e.cols {
		info := CollectionInfo{Name: c.name, Dim: c.dim, Metric: c.metric}
		if c.vec != nil {
			info.Count = c.vec.Count()
			info.Segments = c.vec.Segments()
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (e *Engine) collection(name string) (*collection, error) {
	e.mu.RLock()
	c, ok := e.cols[name]
	e.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: collection %s not found", ErrInvalid, name)
	}
	return c, nil
}

func encodeVector(vec []float32, meta json.RawMessage) []byte {
	buf := make([]byte, 0, 8+len(vec)*4+len(meta))
	buf = binary.AppendUvarint(buf, uint64(len(vec)))
	for _, f := range vec {
		buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(f))
	}
	if len(meta) > 0 {
		buf = append(buf, meta...)
	}
	return buf
}

func decodeVector(b []byte) ([]float32, json.RawMessage, error) {
	n, sz := binary.Uvarint(b)
	if sz <= 0 || len(b) < sz+int(n)*4 {
		return nil, nil, fmt.Errorf("engine: corrupt vector record")
	}
	b = b[sz:]
	vec := make([]float32, n)
	for i := range vec {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	var meta json.RawMessage
	rest := b[int(n)*4:]
	if len(rest) > 0 {
		meta = json.RawMessage(append([]byte(nil), rest...))
	}
	return vec, meta, nil
}

func normalize(vec []float32) []float32 {
	var s float64
	for _, f := range vec {
		s += float64(f) * float64(f)
	}
	if s == 0 {
		return vec
	}
	inv := float32(1 / math.Sqrt(s))
	out := make([]float32, len(vec))
	for i, f := range vec {
		out[i] = f * inv
	}
	return out
}

// UpsertVector 写入向量：记录是真相，索引是可重建的派生结构。
func (e *Engine) UpsertVector(collection, id string, vec []float32, meta json.RawMessage) (uint64, error) {
	if !validID(id) {
		return 0, fmt.Errorf("%w: bad vector id", ErrInvalid)
	}
	c, err := e.collection(collection)
	if err != nil {
		return 0, err
	}
	if len(vec) != c.dim {
		return 0, fmt.Errorf("%w: vector dim %d != collection dim %d", ErrInvalid, len(vec), c.dim)
	}
	if len(meta) > 0 && !json.Valid(meta) {
		return 0, fmt.Errorf("%w: metadata is not valid JSON", ErrInvalid)
	}
	stored := vec
	if c.metric == "cosine" {
		stored = normalize(vec)
	}
	ts, err := e.db.Put(key(vecPrefix, collection, id), encodeVector(stored, meta))
	if err != nil {
		return ts, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// 段式索引自己处理「替换 = 旧节点打墓碑 + 新节点入活跃段」。
	if err := c.vec.Upsert(id, stored); err != nil {
		return ts, err
	}
	e.stampLocal(key(vecPrefix, collection, id), false)
	return ts, nil
}

// DeleteVector 删除向量记录并给索引节点打墓碑。
// DeleteCollection 删掉一个向量集合：元数据、全部向量、磁盘上的段目录。
//
// 为什么必须能删：集合建了就删不掉，等于把「建错名字」变成永久成本；
// 更实际的代价是启动——向量索引要按集合重建，剩一堆废弃集合会让每次开机都更慢。
// 语义：整集合一起消失，不提供「只删一半」（那是 DeleteVector 的事）。
func (e *Engine) DeleteCollection(name string) error {
	e.mu.Lock()
	c, ok := e.cols[name]
	if ok {
		delete(e.cols, name)
	}
	e.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: no such collection %q", arc.ErrNotFound, name)
	}
	// 先把向量记录删干净，再关索引、删目录；反过来会出现「索引没了但记录还在」。
	prefix := vecPrefix + name + "|"
	for {
		kv, err := e.db.NewSnapshot().Scan(prefix, prefixEnd(prefix), 512)
		if err != nil {
			return err
		}
		if len(kv) == 0 {
			break
		}
		for _, p := range kv {
			if _, err := e.db.Delete(string(p.Key)); err != nil {
				return err
			}
		}
	}
	if c.vec != nil {
		_ = c.vec.Close()
	}
	if _, err := e.db.Delete(colPrefix + name); err != nil {
		return err
	}
	if err := os.RemoveAll(e.vecDir(name)); err != nil {
		return err
	}
	return nil
}

func (e *Engine) DeleteVector(collection, id string) error {
	c, err := e.collection(collection)
	if err != nil {
		return err
	}
	if _, err := e.db.Get(key(vecPrefix, collection, id)); err != nil {
		return err // 不存在的向量返回 not found，避免客户端误以为删除成功
	}
	if _, err := e.db.Delete(key(vecPrefix, collection, id)); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.vec.Delete(id)
	e.stampLocal(key(vecPrefix, collection, id), true)
	return nil
}

// SearchVectors 返回最近的 k 条向量；ef<=0 时取 k 的 4 倍（下限 64）。
func (e *Engine) SearchVectors(collection string, q []float32, k, ef int) ([]VectorHit, error) {
	c, err := e.collection(collection)
	if err != nil {
		return nil, err
	}
	if len(q) != c.dim {
		return nil, fmt.Errorf("%w: query dim %d != collection dim %d", ErrInvalid, len(q), c.dim)
	}
	if k <= 0 || k > 1000 {
		return nil, fmt.Errorf("%w: k must be in 1..1000, got %d", ErrInvalid, k)
	}
	if ef <= 0 {
		ef = k * 4
		if ef < 64 {
			ef = 64
		}
	}
	query := q
	if c.metric == "cosine" {
		query = normalize(q)
	}
	ids, dists, err := c.vec.Search(query, k, ef)
	if err != nil {
		return nil, err
	}
	hits := make([]VectorHit, 0, len(ids))
	for i, rid := range ids {
		if rid == "" {
			continue
		}
		val, err := e.db.Get(key(vecPrefix, collection, rid))
		if err != nil {
			continue // 记录已删但索引还没压缩掉
		}
		_, meta, err := decodeVector(val)
		if err != nil {
			continue
		}
		hits = append(hits, VectorHit{ID: rid, Distance: dists[i], Metadata: meta})
	}
	return hits, nil
}

// CompactVectors 重建一个集合的向量索引：扔掉墓碑与碎片，返回压缩后的活条目数。
// 这是管理操作：重建期间内存峰值约等于活数据量，所以不做自动触发。
func (e *Engine) CompactVectors(collection string) (int, error) {
	c, err := e.collection(collection)
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vec.Compact()
}

// VectorStats 返回集合的段式索引形态（段数、活跃条目、墓碑、段文件体积）。
func (e *Engine) VectorStats(collection string) (arc.VecStoreStats, error) {
	c, err := e.collection(collection)
	if err != nil {
		return arc.VecStoreStats{}, err
	}
	return c.vec.Stats(), nil
}

// ---------- 索引持久化 ----------

// saveIndex 把段式索引与集合元数据落盘。
// 段文件本身在封盘时就已写盘，这里只需要把活跃段封盘、写下 id 映射。
func (e *Engine) saveIndex(c *collection) error {
	if c.vec == nil {
		return nil
	}
	if err := c.vec.Persist(); err != nil {
		return err
	}
	st := c.vec.Stats()
	meta, _ := json.Marshal(colMeta{Dim: c.dim, Metric: c.metric, Ts: e.db.LastTs(),
		Nodes: st.Live, Segments: st.Segments})
	tmp := e.colMetaPath(c.name) + ".tmp"
	if err := os.WriteFile(tmp, meta, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, e.colMetaPath(c.name))
}

// loadCollections 依次恢复集合：元数据 → 记录扫描 → 索引（有效则复用，否则重建）。
func (e *Engine) loadCollections(opts Options) error {
	kv, err := e.db.NewSnapshot().Scan(colPrefix, prefixEnd(colPrefix), 0)
	if err != nil {
		return err
	}
	for _, p := range kv {
		name := strings.TrimPrefix(p.Key, colPrefix)
		var m struct {
			Dim    int    `json:"dim"`
			Metric string `json:"metric"`
		}
		if err := json.Unmarshal(p.Value, &m); err != nil || m.Dim <= 0 {
			return fmt.Errorf("engine: corrupt collection meta for %s", name)
		}
		c, err := e.restoreCollection(name, m.Dim, m.Metric, opts)
		if err != nil {
			return err
		}
		e.cols[name] = c
	}
	return nil
}

// scanPrefixStream 按前缀流式扫描：每页 page 条，逐条回调，内存只有一页。
// 不能用 Scan(prefix, end, 0)：那是「把整个前缀读进内存」，百万级集合直接 OOM。
func (e *Engine) scanPrefixStream(prefix string, page int, fn func(key string, val []byte) error) error {
	if page <= 0 {
		page = 512
	}
	end := prefixEnd(prefix)
	start := prefix
	for {
		kv, err := e.db.NewSnapshot().Scan(start, end, page)
		if err != nil {
			return err
		}
		for _, p := range kv {
			if err := fn(p.Key, p.Value); err != nil {
				return err
			}
		}
		if len(kv) < page {
			return nil
		}
		// 下一段的起点：上一段的最后一个 key 加一个 0 字节，
		// 因为 Scan 的起点是闭区间，直接用它会把同一条再读一次。
		start = kv[len(kv)-1].Key + "\x00"
	}
}

func (e *Engine) restoreCollection(name string, dim int, metric string, opts Options) (*collection, error) {
	prefix := vecPrefix + name + "|"
	c := &collection{name: name, dim: dim, metric: metric}

	// 打开段式索引：段文件与 ids.json 都自洽时直接复用，否则按记录重建（下面的对齐逻辑）。
	if raw, err := os.ReadFile(e.colMetaPath(name)); err == nil {
		var meta colMeta
		if json.Unmarshal(raw, &meta) == nil && (meta.Dim != dim || meta.Metric != metric) {
			// 元数据与集合声明不一致：说明目录被换过，直接重建，不猜。
			_ = os.RemoveAll(e.vecDir(name))
		}
	}
	vec, err := arc.OpenVecStore(arc.VecStoreOptions{
		Dir: e.vecDir(name), Dim: dim, M: mOf(opts), EfConstruction: efOf(opts),
		SegSize: e.segSizeOf(opts), Seed: 1, EncryptionKey: e.encKey, EncryptionOldKeys: e.encOld,
	})
	if err != nil {
		return nil, err
	}
	c.vec = vec

	// 双向对齐：记录里有、索引里没有的补插；索引里有、记录已删的删掉。
	// 这里只保留「存活 id」集合（短字符串），不再持有每条向量正文——
	// 后者才是百万级集合启动时的内存大头。
	live := make(map[string]struct{}, 1<<10)
	err = e.scanPrefixStream(prefix, 512, func(key string, val []byte) error {
		rid := strings.TrimPrefix(key, prefix)
		live[rid] = struct{}{}
		if vec.Has(rid) {
			return nil
		}
		v, _, err := decodeVector(val)
		if err != nil {
			return fmt.Errorf("engine: corrupt vector record %s/%s", name, rid)
		}
		return vec.Upsert(rid, v)
	})
	if err != nil {
		return nil, err
	}
	for _, rid := range vec.IDs() {
		if _, ok := live[rid]; ok {
			continue
		}
		vec.Delete(rid)
	}
	return c, nil
}

// ---------- API Key ----------

// KeyMeta 是 token 的身份：作用域之外还带过期时间与属主。
// 普通 API Key 的 Expires/Owner 为空（永不过期、无归属）；
// 登录换来的会话 Key 两者都有，改密或禁用账户时按 Owner 批量作废。
type KeyMeta struct {
	Name       string `json:"name"`
	Scope      string `json:"scope"`
	Created    uint64 `json:"created"`
	Expires    uint64 `json:"expires,omitempty"`
	Owner      string `json:"owner,omitempty"`
	MustChange bool   `json:"must_change,omitempty"`

	// Tables 是这把 Key 允许碰的表白名单（小写）；空表示全库。
	// 表级边界在解析后、执行前挡掉；行级/列级再看 Policy。
	Tables []string `json:"tables,omitempty"`
	// Policy 是行级（等值）与列级（拒绝）策略，在 SQL 执行器的 Store 层生效
	// （见 sqlcore.PolicyStore）。集合名与表名共用 Tables 白名单。
	Policy policy.Policy `json:"policy,omitempty"`
	// Roles 是这把 Key 绑定的角色（sqlcore 的 GRANT 主体）。空表示不启用表级判定，
	// 沿用 Scope/Tables 的粗粒度边界——升级到角色的库不会因为「没配角色」突然全线 42501。
	Roles []string `json:"roles,omitempty"`
	// AllowDDL 表示允许建表/删表/改表/建索引。默认只给 admin：
	// 一个 write Key 能 DROP TABLE 等于它能毁掉整个库。
	AllowDDL bool `json:"allow_ddl,omitempty"`
}

// PolicyEmpty 报告这把 Key 是否没有任何行/列策略。
func (m KeyMeta) PolicyEmpty() bool { return m.Policy.Empty() }

// AllowsTable 判断这把 Key 是否可访问表 t（空白名单=全库）。
func (m KeyMeta) AllowsTable(t string) bool {
	if len(m.Tables) == 0 {
		return true
	}
	t = strings.ToLower(strings.TrimSpace(t))
	for _, x := range m.Tables {
		if x == t {
			return true
		}
	}
	return false
}

// CanDDL 判断能否改表结构：admin 天生可以，其它作用域要看 AllowDDL。
func (m KeyMeta) CanDDL() bool {
	return m.Scope == ScopeAdmin || m.AllowDDL
}

const (
	ScopeAdmin = "admin"
	ScopeWrite = "write"
	ScopeRead  = "read"
)

// TokenHash 是对外暴露的摘要函数：管理面用它算指纹，
// 与库内 #auth|<hash> 的键完全一致（不另造一套哈希，避免「指纹对不上」）。
func TokenHash(tok string) string { return hashToken(tok) }

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// KeySpec 是签发一把 API Key 的完整规格。
type KeySpec struct {
	Name     string
	Scope    string
	Roles    []string      // 绑定到 sqlcore 的 GRANT 角色（空 = 不启用表级判定）
	Tables   []string      // 空 = 全库
	AllowDDL bool          // 仅对非 admin 作用域有意义
	TTL      time.Duration // 0 = 永不过期（会话 Key 由 IssueSessionKey 管）
	Policy   policy.Policy // 行级/列级策略（空 = 不限制）
}

// normalizeTables 统一表名大小写并去重，避免 "Orders" 与 "orders" 绕过白名单。
func normalizeTables(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, t := range in {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// normalizePolicy 统一策略里的表名与列名大小写（与白名单同口径），
// 并清掉空规则：一条「列名为空」的规则会让整张表对所有行都不匹配，
// 那种"意外全禁"不是调用方想要的。
func normalizePolicy(p policy.Policy, tables []string) policy.Policy {
	var out policy.Policy
	for _, r := range p.Rows {
		t := strings.ToLower(strings.TrimSpace(r.Table))
		c := strings.TrimSpace(r.Column)
		if ex := strings.TrimSpace(r.Expr); ex != "" {
			// 表达式规则：表必须有，列/操作符没有意义。表达式本身的语法由签发接口
			// （api2，能 import sqlcore）校验，engine 只负责把字符串原样存住。
			if t == "" {
				continue
			}
			out.Rows = append(out.Rows, policy.RowRule{Table: t, Expr: ex})
			continue
		}
		if t == "" || c == "" {
			continue
		}
		op := strings.ToLower(strings.TrimSpace(r.Op))
		switch op {
		case "", "=", "==":
			op = policy.OpEq
		case "!=", "<>":
			op = policy.OpNe
		case "<", "<=", ">", ">=", "in", "not in", "notin":
			if op == "notin" {
				op = policy.OpNotIn
			}
		default:
			continue // 不认识的操作符：宁可少一条规则也不能让它变成「不限制」
		}
		rule := policy.RowRule{Table: t, Column: c, Op: op}
		switch op {
		case policy.OpIn, policy.OpNotIn:
			for _, v := range r.Values {
				if v = strings.TrimSpace(v); v != "" {
					rule.Values = append(rule.Values, v)
				}
			}
			if len(rule.Values) == 0 {
				continue
			}
		default:
			v := strings.TrimSpace(r.Value)
			if v == "" && len(r.Values) > 0 {
				v = strings.TrimSpace(r.Values[0])
			}
			if v == "" {
				continue
			}
			rule.Value = v
		}
		out.Rows = append(out.Rows, rule)
	}
	for _, cr := range p.Cols {
		t := strings.ToLower(strings.TrimSpace(cr.Table))
		var cols []string
		for _, c := range cr.Columns {
			if c = strings.TrimSpace(c); c != "" {
				cols = append(cols, c)
			}
		}
		if t == "" || len(cols) == 0 {
			continue
		}
		mask, err := policy.NormalizedMask(cr.Mask)
		if err != nil {
			continue // 未知掩码：这条规则作废，签发时由调用方另行校验
		}
		out.Cols = append(out.Cols, policy.ColRule{Table: t, Columns: cols, Mask: mask})
	}
	_ = tables
	return out
}

// ValidatePolicy 校验策略本身是否合法（操作符、掩码算法、必须有值）。
// 签发接口先校验再落库：静默丢掉一条规则的后果是「权限比预期大」，
// 与其让人以为收窄了，不如让签发直接失败。
func ValidatePolicy(p policy.Policy) error {
	for _, r := range p.Rows {
		if ex := strings.TrimSpace(r.Expr); ex != "" {
			if strings.TrimSpace(r.Table) == "" {
				return fmt.Errorf("%w: row expression rule needs a table", ErrInvalid)
			}
			continue // 表达式语法由 api2 用 sqlcore.CheckPolicyExpr 校验（engine 不能 import sqlcore）
		}
		if strings.TrimSpace(r.Table) == "" || strings.TrimSpace(r.Column) == "" {
			return fmt.Errorf("%w: row rule needs table.column", ErrInvalid)
		}
		op := strings.ToLower(strings.TrimSpace(r.Op))
		switch op {
		case "", "=", "==", "!=", "<>", "<", "<=", ">", ">=":
			v := strings.TrimSpace(r.Value)
			if v == "" && len(r.Values) > 0 {
				v = strings.TrimSpace(r.Values[0])
			}
			if v == "" {
				return fmt.Errorf("%w: row rule %s.%s needs a value", ErrInvalid, r.Table, r.Column)
			}
		case "in", "not in", "notin":
			n := 0
			for _, v := range r.Values {
				if strings.TrimSpace(v) != "" {
					n++
				}
			}
			if n == 0 {
				return fmt.Errorf("%w: row rule %s.%s needs values", ErrInvalid, r.Table, r.Column)
			}
		default:
			return fmt.Errorf("%w: row rule %s.%s has unknown operator %q", ErrInvalid, r.Table, r.Column, r.Op)
		}
	}
	for _, cr := range p.Cols {
		if strings.TrimSpace(cr.Table) == "" || len(cr.Columns) == 0 {
			return fmt.Errorf("%w: column rule needs table.columns", ErrInvalid)
		}
		if _, err := policy.NormalizedMask(cr.Mask); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
	}
	return nil
}

// IssueKey 生成一个 API Key，库内只保存摘要。等价于「沿用旧默认」的 IssueKeyEx：
// admin 可 DDL，write/read 不可 DDL、不限表。
func (e *Engine) IssueKey(name, scope string) (string, error) {
	return e.IssueKeyEx(KeySpec{Name: name, Scope: scope})
}

// IssueKeyEx 按规格签发 Key：作用域 + 表白名单 + 是否允许 DDL + 过期时间。
func (e *Engine) IssueKeyEx(sp KeySpec) (string, error) {
	scope := sp.Scope
	if scope == "" {
		scope = ScopeAdmin
	}
	if scope != ScopeAdmin && scope != ScopeWrite && scope != ScopeRead {
		return "", fmt.Errorf("%w: bad scope", ErrInvalid)
	}
	if err := ValidatePolicy(sp.Policy); err != nil {
		return "", err
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(raw)
	meta := KeyMeta{
		Name: sp.Name, Scope: scope, Created: e.db.LastTs(), Roles: normalizeTables(sp.Roles),
		Tables: normalizeTables(sp.Tables), AllowDDL: sp.AllowDDL || scope == ScopeAdmin,
		Policy: normalizePolicy(sp.Policy, sp.Tables),
	}
	if sp.TTL > 0 {
		meta.Expires = uint64(time.Now().Add(sp.TTL).Unix())
	}
	val, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	if _, err := e.db.Put(authPrefix+hashToken(tok), val); err != nil {
		return "", err
	}
	return tok, nil
}

// Authorize 校验明文 Key，返回作用域。过期即失效（见 KeyInfo）。
func (e *Engine) Authorize(tok string) (string, bool) {
	m, ok := e.KeyInfo(tok)
	if !ok {
		return "", false
	}
	return m.Scope, true
}

// KeyCount 返回已签发的 Key 数量。
func (e *Engine) KeyCount() (int, error) {
	kv, err := e.db.NewSnapshot().Scan(authPrefix, prefixEnd(authPrefix), 0)
	return len(kv), err
}

// RotateKey 在线把整个目录的数据改写成当前密钥（新钥加密，旧钥只读解密）。
// 没有挂旧钥时是无操作：返回值里的 NoOldKey 为真，不会白白重写一遍。
func (e *Engine) RotateKey() (arc.RotateReport, error) {
	var rep arc.RotateReport
	if !e.EncryptionEnabled() {
		return rep, fmt.Errorf("%w: encryption is not enabled", ErrInvalid)
	}
	return e.db.Rotate()
}
