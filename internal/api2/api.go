package api2

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/authgate"
	"github.com/caidiekeji/LIDB/internal/cluster"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/policy"
	"github.com/caidiekeji/LIDB/internal/repl"
	"github.com/caidiekeji/LIDB/internal/shard"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// Store 是接口层依赖的最小存储契约。engine.Engine（单库）与 shard.Shards（分片）
// 都实现它，接口层不为分片与否写两套代码。
type Store interface {
	Authorize(tok string) (string, bool)
	LastTs() uint64
	// Ready 报告存储是否可写：后台刷盘失败时返回错误，映射成 503。
	Ready() error
	Stats() arc.Stats
	Collections() []engine.CollectionInfo
	KeyCount() (int, error)
	IssueKey(name, scope string) (string, error)

	// 账户与登录：Key 是机器凭据，账户是人的凭据，两条路并存。
	ListUsers() ([]engine.UserInfo, error)
	UserCount() (int, error)
	CreateUser(name, password, scope string) error
	SetUserPassword(name, password string, mustChange bool) error
	SetUserScope(name, scope string) error
	DeleteUser(name string) error
	VerifyUser(name, password string) (engine.Session, bool)
	IssueSessionKey(owner, scope string, ttl time.Duration, mustChange bool) (string, time.Time, error)
	KeyInfo(tok string) (engine.KeyMeta, bool)
	RevokeKey(tok string) error

	// Key 管理：按指纹列出与吊销（指纹=sha256 前 12 位，库里没有明文）。
	IssueKeyEx(sp engine.KeySpec) (string, error)
	ListKeys() ([]engine.KeyEntry, error)
	RevokeKeyByFingerprint(fp string) (engine.KeyEntry, error)

	// 审计与登录退避：都落在同一份存储里，重启不丢。
	Audit(en engine.AuditEntry) error
	ListAudit(limit int, since uint64) ([]engine.AuditEntry, error)
	AuditCount() (int, error)
	VerifyAudit() (engine.AuditVerifyReport, error)
	// 审计链锚定（库外 append-only 文件）；未配置时返回 ErrInvalid。
	AnchorAudit() (engine.AnchorRecord, error)
	VerifyAnchor() (engine.AuditAnchorReport, error)
	LoginLocked(key string) time.Duration
	LoginFail(key string) time.Duration
	LoginOK(key string)
	LockKeys() (map[string]uint64, error)

	PutRecordEx(table, id string, doc json.RawMessage, ttl int64, expect *int64) (uint64, error)
	GetRecord(table, id string) (json.RawMessage, uint64, error)
	DeleteRecordEx(table, id string, expect *int64) (uint64, error)
	Batch(table string, ops []engine.Op, conds []engine.Cond, idem string, idemTTL int64) (engine.BatchResult, error)
	// SetWriteGuard 安装写栅栏：非主节点在写事务临界区里被拒绝。
	SetWriteGuard(fn func() error)
	DeleteRange(table, idPrefix string, limit int) (int, uint64, error)
	ListPage(table, idPrefix, after string, limit int) (engine.Page, error)
	QueryFieldPage(table, field, value, after string, limit int) (engine.Page, error)
	QueryOrdered(table, field, after string, limit int) (engine.Page, error)
	QueryOrderedDesc(table, field, before string, limit int) (engine.Page, error)
	ListPageDesc(table, idPrefix, before string, limit int) (engine.Page, error)
	SetSortKeys(table string, fields []string) error
	SortKeys(table string) ([]string, error)
	ReindexTable(table string) (int, error)
	VerifyIndex(table string, fix bool, maxIssues int) (engine.VerifyReport, error)

	CreateCollection(name string, dim int, metric string, opts engine.Options) error
	DeleteCollection(name string) error
	UpsertVector(collection, id string, vec []float32, meta json.RawMessage) (uint64, error)
	DeleteVector(collection, id string) error
	SearchVectors(collection string, q []float32, k, ef int) ([]engine.VectorHit, error)
	CompactVectors(collection string) (int, error)
	VectorStats(collection string) (arc.VecStoreStats, error)
}

// snapshotter 由存储实现提供「在线一致快照」：不停写导出一份可恢复的副本。
// 单库与分片库都实现；分片库的代价是拷贝期间写被挡住（跨片事务的可见性窗口）。
type snapshotter interface {
	SnapshotTo(dst string) (shard.SnapshotManifest, error)
}

// shardReporter 由分片实现额外提供，用于在 /v2/stats 里暴露分片明细。
type shardReporter interface {
	ShardStats() []shard.ShardStats
}

// App 是 v2 接口层：把自研引擎暴露成 JSON HTTP 服务。
type App struct {
	eng         Store
	sql         *sqlcore.DB // 非空时开放 POST /v2/sql
	sqlSessions *sessionPool
	// coord 非空表示这是集群模式的写节点：写请求要过选主栅栏。
	coord *cluster.Coordinator

	reqs   atomic.Uint64
	reads  atomic.Uint64
	writes atomic.Uint64
	errs   atomic.Uint64

	latMu sync.Mutex
	lat   map[string]*routeLatency

	// metricsPublic 决定 /v2/metrics 是否免鉴权。默认 false：指标里有表数量、
	// QPS、错误率、逐路由延迟，够攻击者做一轮侦察，没有理由裸奔。
	metricsPublic bool

	// rl 非空时开启令牌桶限流（per-key + 全局）；rls 是被拒请求计数。
	rl  *limiter
	rls atomic.Uint64

	// authGate 是认证尝试闸门（按来源 IP + 全局），始终开启：口令哈希单次约 0.5 s CPU，
	// 匿名可达，不能等运维记得开 -rate-limit。authBlocked 是被挡下的尝试数。
	authGateMu  sync.Mutex
	authGate    *authgate.Gate
	authBlocked atomic.Uint64

	// replTok / replSlots / replSrc 非空时开放复制端点（主库侧）。
	replTok   string
	replSlots *repl.Slots
	replSrc   replSource
	// replHold 是复制端点单次请求的最长等待（长轮询）：从库追平后请求挂在这里，
	// 主库下一次提交立刻返回。默认 1s，0 表示不等待。
	replHold time.Duration

	// backupRoot 非空时开放 POST /v2/admin/snapshot，快照只能写进这个根目录下的子目录。
	// 参数不许客户端给绝对路径：那等于把「任意写盘」开成 HTTP 接口。
	backupRoot string

	// guard 非空时拦截「一把抹掉整张表」的语句（无 WHERE 的 UPDATE/DELETE、DROP TABLE…）。
	guard *GuardConfig

	// info 是运行时身份（版本/端口/目录/能力开关），由 cmd 层注入。
	info ServerInfo
	// ha 返回高可用状态（单机 / 租约仲裁 / 从库跟随），由 cmd 层决定结构。
	ha func() any
	// restoreRoot 非空且 restorer 非空时开放「列快照 / 校验快照 / 还原到新目录」。
	restoreRoot string
	restorer    Restorer
}

// routeLatency 记录单条路由的请求数、总耗时与最坏耗时，
// 用于暴露 avg / max 延迟；完整分位图需要额外开销，这里先给最朴素的可用指标。
type routeLatency struct {
	count int64
	total time.Duration
	max   time.Duration
}

func New(e Store) *App {
	return &App{eng: e, lat: make(map[string]*routeLatency)}
}

// WithCluster 挂上选主协调器。nil 表示单机模式：不栅栏、不暴露集群端点。
func (a *App) WithCluster(c *cluster.Coordinator) *App {
	a.coord = c
	if c == nil {
		// 单机模式：必须把栅栏卸掉。装一个「闭包里调 c.IsLeader()」的栅栏，
		// 在 c 为 nil 时会直接在写事务里空指针——实测就是这样把单机实例写成
		// 「一建表就 500」的（panic 被 net/http 吞成本次请求失败，进程还活着，
		// 比崩溃更难发现）。
		a.eng.SetWriteGuard(nil)
		return a
	}
	// 把栅栏下沉到写事务临界区：HTTP 层那次 IsLeader 检查只是快速失败，
	// 真正保证「旧主不能写」的是这里的 guard——它在写锁内执行，
	// 与写入之间没有任何窗口。
	a.eng.SetWriteGuard(func() error {
		if c.IsLeader() {
			return nil
		}
		return engine.ErrNotLeader
	})
	return a
}

// Routes 返回挂载了全部 v2 路由的 handler（Go 1.22+ 方法+通配符路由）。
func (a *App) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v2/health", a.health)
	// 就绪探针与存活探针分开：/v2/health 只回答「进程活着」，
	// /v2/ready 回答「现在能不能写」。磁盘故障时前者仍应 200（重启救不了磁盘），
	// 后者 503 让负载均衡摘流量。
	mux.HandleFunc("GET /v2/ready", a.ready)

	// 账户与登录：login 是唯一的免鉴权业务端点（其它免鉴权端点只有 health）
	mux.HandleFunc("POST /v2/auth/login", a.login)
	mux.HandleFunc("GET /v2/auth/me", a.auth(engine.ScopeRead, a.whoami))
	mux.HandleFunc("POST /v2/auth/password", a.auth(engine.ScopeRead, a.changePassword))
	mux.HandleFunc("POST /v2/auth/logout", a.auth(engine.ScopeRead, a.logout))
	mux.HandleFunc("GET /v2/users", a.auth(engine.ScopeAdmin, a.listUsers))
	mux.HandleFunc("POST /v2/users", a.auth(engine.ScopeAdmin, a.fence(a.createUser)))
	mux.HandleFunc("PATCH /v2/users/{name}", a.auth(engine.ScopeAdmin, a.fence(a.patchUser)))
	mux.HandleFunc("POST /v2/users/{name}/password", a.auth(engine.ScopeAdmin, a.fence(a.resetUserPassword)))
	mux.HandleFunc("DELETE /v2/users/{name}", a.auth(engine.ScopeAdmin, a.fence(a.deleteUser)))
	mux.HandleFunc("GET /v2/stats", a.auth(engine.ScopeRead, a.stats))
	mux.HandleFunc("GET /v2/metrics", a.metricsRoute())
	mux.HandleFunc("GET /v2/keys", a.auth(engine.ScopeAdmin, a.listKeys))
	mux.HandleFunc("POST /v2/keys", a.auth(engine.ScopeAdmin, a.fence(a.issueKey)))
	mux.HandleFunc("DELETE /v2/keys/{fingerprint}", a.auth(engine.ScopeAdmin, a.fence(a.revokeKey)))
	mux.HandleFunc("GET /v2/audit", a.auth(engine.ScopeAdmin, a.listAudit))
	mux.HandleFunc("GET /v2/audit/verify", a.auth(engine.ScopeAdmin, a.verifyAudit))
	mux.HandleFunc("GET /v2/audit/anchor", a.auth(engine.ScopeAdmin, a.verifyAnchor))
	mux.HandleFunc("POST /v2/audit/anchor", a.auth(engine.ScopeAdmin, a.fence(a.anchorNow)))
	// 强制刷盘：PITR 之前把归档点推进到现在（活跃 WAL 段里的写入本来不在归档里）。
	mux.HandleFunc("POST /v2/admin/flush", a.auth(engine.ScopeAdmin, a.fence(a.flushNow)))
	mux.HandleFunc("GET /v2/locks", a.auth(engine.ScopeAdmin, a.listLocks))
	if a.replSrc != nil {
		mux.HandleFunc("GET /v2/repl/wal", a.replWAL)
		mux.HandleFunc("GET /v2/repl/status", a.replStatus)
	}
	if a.backupRoot != "" {
		// 集群模式下只有主能出快照：从节点可能是落后的，让它出备份等于用备份掩盖滞后。
		mux.HandleFunc("POST /v2/admin/snapshot", a.auth(engine.ScopeAdmin, a.fence(a.snapshotNow)))
		// 列表只读目录，不需要 fence：从库也该能看见主库出的快照（同一块盘时）。
		mux.HandleFunc("GET /v2/admin/snapshots", a.auth(engine.ScopeAdmin, a.listSnapshots))
	}
	if a.restorer != nil {
		mux.HandleFunc("POST /v2/admin/snapshot/verify", a.auth(engine.ScopeAdmin, a.fence(a.verifySnapshot)))
		if a.restoreRoot != "" {
			mux.HandleFunc("POST /v2/admin/restore", a.auth(engine.ScopeAdmin, a.fence(a.restoreSnapshot)))
		}
	}
	mux.HandleFunc("GET /v2/server/info", a.auth(engine.ScopeRead, a.serverInfo))
	mux.HandleFunc("GET /v2/ha/status", a.auth(engine.ScopeAdmin, a.haStatus))

	mux.HandleFunc("PUT /v2/tables/{table}/records/{id}", a.auth(engine.ScopeWrite, a.fence(a.putRecord)))
	mux.HandleFunc("GET /v2/tables/{table}/records/{id}", a.auth(engine.ScopeRead, a.getRecord))
	mux.HandleFunc("DELETE /v2/tables/{table}/records/{id}", a.auth(engine.ScopeWrite, a.fence(a.deleteRecord)))
	mux.HandleFunc("GET /v2/tables/{table}/records", a.auth(engine.ScopeRead, a.listRecords))
	mux.HandleFunc("DELETE /v2/tables/{table}/records", a.auth(engine.ScopeWrite, a.fence(a.deleteRange)))
	mux.HandleFunc("POST /v2/tables/{table}/batch", a.auth(engine.ScopeWrite, a.fence(a.batchRecords)))
	mux.HandleFunc("GET /v2/tables/{table}/sort-keys", a.auth(engine.ScopeRead, a.getSortKeys))
	mux.HandleFunc("POST /v2/tables/{table}/sort-keys", a.auth(engine.ScopeAdmin, a.fence(a.setSortKeys)))
	mux.HandleFunc("POST /v2/tables/{table}/reindex", a.auth(engine.ScopeAdmin, a.fence(a.reindexTable)))
	mux.HandleFunc("POST /v2/tables/{table}/verify-index", a.auth(engine.ScopeAdmin, a.verifyIndex))

	mux.HandleFunc("GET /v2/changes", a.auth(engine.ScopeRead, a.changes))

	// 自研 SQL 通道：HTTP + API Key，不需要驱动，也不需要数据库账号
	if a.sql != nil {
		mux.HandleFunc("POST /v2/sql", a.authSQL(a.fence(a.sqlExec)))
		// 库清单与控制台建库入口：与 SQL 通道同样的鉴权与围栏，作用域按读/管理区分。
		mux.HandleFunc("GET /v2/databases", a.auth(engine.ScopeRead, a.listDatabases))
		mux.HandleFunc("POST /v2/databases", a.auth(engine.ScopeWrite, a.fence(a.createDatabase)))
	}

	mux.HandleFunc("POST /v2/collections", a.auth(engine.ScopeWrite, a.fence(a.createCollection)))
	mux.HandleFunc("GET /v2/collections", a.auth(engine.ScopeRead, a.listCollections))
	mux.HandleFunc("DELETE /v2/collections/{name}", a.auth(engine.ScopeAdmin, a.fence(a.deleteCollection)))
	mux.HandleFunc("PUT /v2/collections/{name}/vectors/{id}", a.auth(engine.ScopeWrite, a.fence(a.upsertVector)))
	mux.HandleFunc("DELETE /v2/collections/{name}/vectors/{id}", a.auth(engine.ScopeWrite, a.fence(a.deleteVector)))
	mux.HandleFunc("POST /v2/collections/{name}/search", a.auth(engine.ScopeRead, a.searchVectors))
	mux.HandleFunc("POST /v2/collections/{name}/compact", a.auth(engine.ScopeAdmin, a.fence(a.compactVectors)))
	mux.HandleFunc("GET /v2/collections/{name}/stats", a.auth(engine.ScopeRead, a.vectorStats))

	if a.coord != nil {
		// 集群端点不复用数据面 API Key：投票权不该跟着业务凭据统计。
		mux.HandleFunc("POST /v2/cluster/vote", a.clusterVote)
		mux.HandleFunc("POST /v2/cluster/heartbeat", a.clusterHeartbeat)
		mux.HandleFunc("GET /v2/cluster/status", a.clusterStatus)
		mux.HandleFunc("POST /v2/merge", a.auth(engine.ScopeAdmin, a.mergeChanges))
	}
	// 顺序：限流最外层（拒绝时不花鉴权与审计开销）→ 安全头 → 计数。
	h := a.count(securityHeaders(mux))
	if a.rl != nil {
		h = a.rateLimit(h)
	}
	return h
}

// metricsRoute 按开关决定 /v2/metrics 要不要 Key。
func (a *App) metricsRoute() http.HandlerFunc {
	if a.metricsPublic {
		return a.metrics
	}
	return a.auth(engine.ScopeRead, a.metrics)
}

func (a *App) count(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.reqs.Add(1)
		if r.Method == http.MethodGet {
			a.reads.Add(1)
		} else {
			a.writes.Add(1)
		}
		start := time.Now()
		next.ServeHTTP(w, r)
		// 用路由模板做标签，避免把具体 id 变成指标维度。
		route := r.Method + " " + r.Pattern
		d := time.Since(start)
		a.latMu.Lock()
		rl := a.lat[route]
		if rl == nil {
			rl = &routeLatency{}
			a.lat[route] = rl
		}
		rl.count++
		rl.total += d
		if d > rl.max {
			rl.max = d
		}
		a.latMu.Unlock()
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	kind := "internal"
	switch {
	case errors.Is(err, engine.ErrInvalid):
		code, kind = http.StatusBadRequest, "invalid_argument"
	case errors.Is(err, arc.ErrNotFound):
		code, kind = http.StatusNotFound, "not_found"
	case errors.Is(err, engine.ErrConflict):
		code, kind = http.StatusConflict, "conflict"
	case errors.Is(err, policy.ErrForbidden):
		// 行/列策略拒绝必须是 403：500 会让调用方以为是服务故障并重试，
		// 而重试永远不会成功。
		code, kind = http.StatusForbidden, "forbidden"
	case errors.Is(err, sqlcore.ErrForbidden):
		code, kind = http.StatusForbidden, "forbidden"
	case errors.Is(err, arc.ErrWALSyncFailed):
		// 数据和落盘已经二义了：再重试也不会变好，必须让人来查盘。
		// 用 503 + 明确的 code，运维看 code 就知道要重启而不是重试。
		code, kind = http.StatusServiceUnavailable, "wal_sync_failed"
	case errors.Is(err, arc.ErrBackpressure):
		// 引擎明确表示「现在不收写」：503 + Retry-After，让调用方退避重试，
		// 而不是当成 500 业务错误、更不是当成成功。
		code, kind = http.StatusServiceUnavailable, "storage_backpressure"
		w.Header().Set("Retry-After", "1")
	case errors.Is(err, arc.ErrFlushPending):
		code, kind = http.StatusServiceUnavailable, "flush_pending"
		w.Header().Set("Retry-After", "1")
	case errors.Is(err, engine.ErrNotLeader):
		code, kind = http.StatusConflict, "not_leader"
	case errors.Is(err, shard.ErrTxPending):
		// 有跨分片事务还没补完：读被明确挡住，给 503 让调用方退避重试，
		// 绝不返回「只写了一半」的数据。
		code, kind = http.StatusServiceUnavailable, "tx_pending"
		w.Header().Set("Retry-After", "1")
	case errors.Is(err, arc.ErrHistoryUnavailable):
		// 请求的历史/增量位置已经被回收：400 而不是 200 + 少了中间一段的数据。
		// 调用方（副本）据此必须做一次全量重建，而不是继续增量。
		code, kind = http.StatusBadRequest, "history_unavailable"
	}
	writeJSON(w, code, map[string]any{"error": map[string]string{"code": kind, "message": err.Error()}})
}

// fence 是写栅栏：只有当前任期的主能写。旧主在收到更高任期后会退位，
// 它的写请求到这里就被 409 挡住（附带 X-Arc-Leader 告诉客户端该找谁）。
func (a *App) fence(next http.HandlerFunc) http.HandlerFunc {
	if a.coord == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if a.coord.IsLeader() {
			next(w, r)
			return
		}
		leader, term := a.coord.Leader()
		a.errs.Add(1)
		w.Header().Set("X-Arc-Leader", leader)
		w.Header().Set("X-Arc-Term", strconv.FormatUint(term, 10))
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": map[string]string{
				"code":    "not_leader",
				"message": "this node is not the leader (term " + strconv.FormatUint(term, 10) + ", leader " + leaderOrUnknown(leader) + ")",
			},
			"leader": leader,
			"term":   term,
		})
	}
}

func leaderOrUnknown(id string) string {
	if id == "" {
		return "unknown"
	}
	return id
}

func scopeAllows(have, need string) bool {
	rank := map[string]int{engine.ScopeRead: 1, engine.ScopeWrite: 2, engine.ScopeAdmin: 3}
	return rank[have] >= rank[need]
}

func (a *App) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "ts": a.eng.LastTs(), "time": time.Now().UTC()})
}

// ready 是就绪探针：后台刷盘/MANIFEST 失败时返回 503，并带上原因与是否可自动恢复。
// 这是「不静默降级」在网络面的落点——旧实现里刷盘失败被 return nil 吞掉，
// 健康检查永远 ok，运维看不到任何信号。
func (a *App) ready(w http.ResponseWriter, _ *http.Request) {
	if err := a.eng.Ready(); err != nil {
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "degraded",
			"error":  map[string]string{"code": "storage_not_ready", "message": err.Error()},
			"ts":     a.eng.LastTs(),
		})
		return
	}
	st := a.eng.Stats()
	body := map[string]any{"status": "ready", "ts": a.eng.LastTs()}
	if st.CompactErr != "" {
		// 压实失败不影响可写性，但要让运维看见（空间会被吃）。
		body["warning"] = map[string]string{"compact": st.CompactErr}
	}
	writeJSON(w, http.StatusOK, body)
}

func (a *App) stats(w http.ResponseWriter, _ *http.Request) {
	st := a.eng.Stats()
	keys, _ := a.eng.KeyCount()
	body := map[string]any{
		"engine": map[string]any{
			"mem_bytes": st.MemBytes, "immutable": st.Immutable,
			"level_files": st.LevelFiles, "sst_files": st.SSTFiles, "last_ts": st.LastTs,
			"compactions": st.Compactions, "compact_ms": st.CompactMs,
			"bg_error": st.BgErr, "flush_fails": st.FlushFails,
			"wal_error": st.SyncErr, "wal_sync_fails": st.SyncFails,
			"compact_error": st.CompactErr, "retained_wal": st.RetainWAL,
			"earliest_ts": st.EarliestTs,
			"cache":       map[string]any{"hits": st.CacheHits, "misses": st.CacheMisses, "bytes": st.CacheBytes},
		},
		"collections": a.eng.Collections(),
		"keys":        keys,
		"requests":    map[string]uint64{"total": a.reqs.Load(), "reads": a.reads.Load(), "writes": a.writes.Load(), "errors": a.errs.Load()},
	}
	if sr, ok := a.eng.(shardReporter); ok {
		body["shards"] = sr.ShardStats()
	}
	writeJSON(w, http.StatusOK, body)
}

func boolNum(v bool) int {
	if v {
		return 1
	}
	return 0
}

// metrics 输出 Prometheus 文本格式，便于直接接入现有监控。
func (a *App) metrics(w http.ResponseWriter, _ *http.Request) {
	st := a.eng.Stats()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	var b strings.Builder
	fmt.Fprintf(&b, "lidb_last_ts %d\n", st.LastTs)
	fmt.Fprintf(&b, "lidb_memtable_bytes %d\n", st.MemBytes)
	fmt.Fprintf(&b, "lidb_sst_files %d\n", st.SSTFiles)
	for i, n := range st.LevelFiles {
		fmt.Fprintf(&b, "lidb_level_files{level=\"%d\"} %d\n", i, n)
	}
	fmt.Fprintf(&b, "lidb_requests_total %d\n", a.reqs.Load())
	fmt.Fprintf(&b, "lidb_reads_total %d\n", a.reads.Load())
	fmt.Fprintf(&b, "lidb_writes_total %d\n", a.writes.Load())
	fmt.Fprintf(&b, "lidb_errors_total %d\n", a.errs.Load())
	fmt.Fprintf(&b, "lidb_block_cache_hits_total %d\n", st.CacheHits)
	fmt.Fprintf(&b, "lidb_block_cache_misses_total %d\n", st.CacheMisses)
	fmt.Fprintf(&b, "lidb_block_cache_bytes %d\n", st.CacheBytes)
	fmt.Fprintf(&b, "lidb_compactions_total %d\n", st.Compactions)
	fmt.Fprintf(&b, "lidb_earliest_ts %d\n", st.EarliestTs)
	fmt.Fprintf(&b, "lidb_bg_error %d\n", boolNum(st.BgErr != ""))
	fmt.Fprintf(&b, "lidb_wal_sync_fails_total %d\n", st.SyncFails)
	fmt.Fprintf(&b, "lidb_wal_error %d\n", boolNum(st.SyncErr != ""))
	fmt.Fprintf(&b, "lidb_flush_fails_total %d\n", st.FlushFails)
	fmt.Fprintf(&b, "lidb_retained_wal %d\n", st.RetainWAL)
	fmt.Fprintf(&b, "lidb_tx_pending %d\n", st.TxPending)
	// 快照会短暂停写：备份变慢时业务只感觉「偶发卡顿」，没有这两个指标就查不到源头。
	fmt.Fprintf(&b, "lidb_snapshot_total %d\n", st.SnapCount)
	fmt.Fprintf(&b, "lidb_snapshot_stall_millis_total %d\n", st.SnapStallMs)
	fmt.Fprintf(&b, "lidb_snapshot_stall_millis_max %d\n", st.SnapStallMaxMs)
	fmt.Fprintf(&b, "lidb_compaction_millis_total %d\n", st.CompactMs)
	if a.coord != nil {
		cs := a.coord.Status()
		fmt.Fprintf(&b, "lidb_is_leader %d\n", boolNum(cs.Role == cluster.RoleLeader))
		fmt.Fprintf(&b, "lidb_term %d\n", cs.Term)
		fmt.Fprintf(&b, "lidb_lease_lost_total %d\n", cs.LeaseLost)
		if !cs.LastQuorum.IsZero() {
			fmt.Fprintf(&b, "lidb_last_quorum_unix %d\n", cs.LastQuorum.Unix())
		}
	}
	a.latMu.Lock()
	routes := make([]string, 0, len(a.lat))
	for k := range a.lat {
		routes = append(routes, k)
	}
	sort.Strings(routes)
	for _, k := range routes {
		rl := a.lat[k]
		avg := float64(rl.total.Microseconds()) / float64(rl.count)
		fmt.Fprintf(&b, "lidb_route_requests_total{route=%q} %d\n", k, rl.count)
		fmt.Fprintf(&b, "lidb_route_latency_avg_microseconds{route=%q} %.1f\n", k, avg)
		fmt.Fprintf(&b, "lidb_route_latency_max_microseconds{route=%q} %d\n", k, rl.max.Microseconds())
	}
	a.latMu.Unlock()
	for _, c := range a.eng.Collections() {
		fmt.Fprintf(&b, "lidb_collection_vectors{collection=%q} %d\n", c.Name, c.Count)
	}
	_, _ = io.WriteString(w, b.String())
}

// sqlManagedTable 判断这张表是不是 SQL 建的表（catalog 里有 schema）。
//
// 为什么 KV 侧必须拦：SQL 行和 KV 文档共用同一份「表 + 主键」空间，SQL 行是按
// schema 把列拼成 JSON 存的。对同主键做一次 KV PUT 会整份覆盖，schema 里的列就此
// 消失，SQL 再查这行全是 NULL —— 数据没删、但内容没了，且没有任何报错。
// 现在把这条路直接堵掉：SQL 表只能走 SQL 写。纯 KV 用法的表（没建过 schema）不受影响。
func (a *App) sqlManagedTable(table string) bool {
	if a.sql == nil {
		return false
	}
	if sqlcore.IsReservedTable(table) {
		return true
	}
	_, ok := a.sql.Columns(table)
	return ok
}

// denySQLManaged 对 SQL 表上的 KV 写入给出可执行的错误，而不是静默覆盖。
func (a *App) denySQLManaged(w http.ResponseWriter, table string) {
	a.errs.Add(1)
	writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{
		"code":    "sql_managed_table",
		"message": fmt.Sprintf("table %q is created by SQL: write it with INSERT/UPDATE via /v2/sql (the KV records API would overwrite whole rows and drop the columns the schema owns)", table),
	}})
}

func (a *App) putRecord(w http.ResponseWriter, r *http.Request) {
	table, id := r.PathValue("table"), r.PathValue("id")
	if a.sqlManagedTable(table) {
		a.denySQLManaged(w, table)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		fail(w, err)
		return
	}
	// 行策略在写入时判定：不允许把行写到策略范围外（否则 UPDATE 一次就能搬走一整行）。
	if meta, ok := metaOf(r); ok && !meta.PolicyEmpty() {
		if err := meta.Policy.CheckWrite(table, id, json.RawMessage(body)); err != nil {
			a.errs.Add(1)
			fail(w, err)
			return
		}
	}
	ttl, err := queryInt(r, "ttl")
	if err != nil {
		fail(w, err)
		return
	}
	expect, err := expectOf(r)
	if err != nil {
		fail(w, err)
		return
	}
	ts, err := a.eng.PutRecordEx(table, id, json.RawMessage(body), ttl, expect)
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	w.Header().Set("X-Arc-Ts", strconv.FormatUint(ts, 10))
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "table": table, "ts": ts})
}

func (a *App) getRecord(w http.ResponseWriter, r *http.Request) {
	table := r.PathValue("table")
	doc, ts, err := a.eng.GetRecord(table, r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	// 不在策略内的行按「不存在」返回：404 而不是 403，后者等于确认这行存在。
	if meta, ok := metaOf(r); ok && !meta.PolicyEmpty() {
		if !meta.Policy.AllowsRow(table, doc) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]string{
				"code": "not_found", "message": "record not found"}})
			return
		}
		doc = meta.Policy.Apply(table, doc)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Arc-Ts", strconv.FormatUint(ts, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(doc)
}

func (a *App) deleteRecord(w http.ResponseWriter, r *http.Request) {
	table, id := r.PathValue("table"), r.PathValue("id")
	if a.sqlManagedTable(table) {
		a.denySQLManaged(w, table)
		return
	}
	expect, err := expectOf(r)
	if err != nil {
		fail(w, err)
		return
	}
	// 删之前先确认这行归自己：否则知道 id 就能删掉别人策略范围内的行。
	if meta, ok := metaOf(r); ok && !meta.PolicyEmpty() {
		doc, _, gerr := a.eng.GetRecord(table, id)
		if gerr != nil || !meta.Policy.AllowsRow(table, doc) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]string{
				"code": "not_found", "message": "record not found"}})
			return
		}
	}
	ts, err := a.eng.DeleteRecordEx(table, id, expect)
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "ts": ts})
}

// queryInt 读取整型查询参数；缺省返回 0。
func queryInt(r *http.Request, name string) (int64, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %s must be an integer", engine.ErrInvalid, name)
	}
	return n, nil
}

// expectOf 解析条件写的前置版本。三种写法等价：
//   - ?if_ts=N（0 = 必须不存在）
//   - If-Match: N（HTTP 语义，支持 * = 必须存在、未加引号的数字）
//   - If-None-Match: * （必须不存在）
//
// 同时给出且不一致时直接报错：宁可让调用方改代码，也不猜他到底要哪个。
func expectOf(r *http.Request) (*int64, error) {
	q := r.URL.Query()
	var fromQuery *int64
	if v := q.Get("if_ts"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: if_ts must be an integer", engine.ErrInvalid)
		}
		fromQuery = &n
	}
	var fromHeader *int64
	if v := strings.Trim(strings.TrimSpace(r.Header.Get("If-Match")), `"`); v != "" {
		n := int64(-1) // * → 必须存在
		if v != "*" {
			parsed, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%w: If-Match must be a version number or *", engine.ErrInvalid)
			}
			n = parsed
		}
		fromHeader = &n
	}
	if strings.TrimSpace(r.Header.Get("If-None-Match")) == "*" {
		zero := int64(0)
		fromHeader = &zero
	}
	if fromQuery != nil && fromHeader != nil && *fromQuery != *fromHeader {
		return nil, fmt.Errorf("%w: if_ts and If-Match disagree", engine.ErrInvalid)
	}
	if fromQuery != nil {
		return fromQuery, nil
	}
	return fromHeader, nil
}

// pageJSON 把一页结果写成统一形状：records + count + next（仅当还有下一页）。
func pageJSON(w http.ResponseWriter, p engine.Page) {
	body := map[string]any{"records": p.Records, "count": len(p.Records), "has_more": p.More}
	if p.More && len(p.Records) > 0 {
		body["next"] = p.Records[len(p.Records)-1].ID
	}
	writeJSON(w, http.StatusOK, body)
}

func (a *App) listRecords(w http.ResponseWriter, r *http.Request) {
	// 行策略下的列表分页无法保证「每页都满、游标仍连续」：过滤掉的行会变成空档。
	// 与其给一个看起来正常、实际漏行的列表，不如明确让这类 Key 走 SQL（SQL 的策略是精确的）。
	if meta, ok := metaOf(r); ok && !meta.PolicyEmpty() {
		a.deny(w, r, http.StatusForbidden, "policy_requires_sql",
			"this key has row/column policies: use POST /v2/sql (SELECT ... FROM "+r.PathValue("table")+
				") instead of the record list endpoint", "sql.denied")
		return
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 1000 {
			limit = n
		}
	}
	table := r.PathValue("table")
	q := r.URL.Query()
	after := q.Get("after")

	if order := q.Get("order"); order != "" {
		field, dir, hasDir := strings.Cut(order, ":")
		desc := hasDir && dir == "desc"
		if hasDir && dir != "asc" && dir != "desc" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{
				"code": "invalid_argument", "message": "order direction must be asc or desc"}})
			return
		}
		if field == "id" {
			// 没声明过同名字段的 "id" 表示按主键排序，省掉「为了按 id 排序先声明一个排序字段」。
			declared, _ := a.eng.SortKeys(table)
			isSortField := false
			for _, f := range declared {
				if f == field {
					isSortField = true
				}
			}
			if !isSortField {
				var page engine.Page
				var err error
				if desc {
					page, err = a.eng.ListPageDesc(table, q.Get("prefix"), after, limit)
				} else {
					page, err = a.eng.ListPage(table, q.Get("prefix"), after, limit)
				}
				if err != nil {
					fail(w, err)
					return
				}
				pageJSON(w, page)
				return
			}
		}
		var page engine.Page
		var err error
		if desc {
			page, err = a.eng.QueryOrderedDesc(table, field, after, limit)
		} else {
			page, err = a.eng.QueryOrdered(table, field, after, limit)
		}
		if err != nil {
			fail(w, err)
			return
		}
		pageJSON(w, page)
		return
	}
	if field := q.Get("field"); field != "" {
		page, err := a.eng.QueryFieldPage(table, field, q.Get("value"), after, limit)
		if err != nil {
			fail(w, err)
			return
		}
		pageJSON(w, page)
		return
	}
	page, err := a.eng.ListPage(table, q.Get("prefix"), after, limit)
	if err != nil {
		fail(w, err)
		return
	}
	pageJSON(w, page)
}

// batchRequest 是 POST /v2/tables/{table}/batch 的入参。
type batchRequest struct {
	Ops []struct {
		Put *struct {
			ID  string          `json:"id"`
			Doc json.RawMessage `json:"doc"`
			TTL int64           `json:"ttl"`
		} `json:"put"`
		Delete *struct {
			ID string `json:"id"`
		} `json:"delete"`
	} `json:"ops"`
	If      []engine.Cond `json:"if"`
	Idem    string        `json:"idem"`
	IdemTTL int64         `json:"idem_ttl"`
}

func (a *App) batchRecords(w http.ResponseWriter, r *http.Request) {
	if meta, ok := metaOf(r); ok && !meta.PolicyEmpty() {
		a.deny(w, r, http.StatusForbidden, "policy_requires_sql",
			"this key has row/column policies: use SQL statements so every row can be checked against the policy", "sql.denied")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		fail(w, err)
		return
	}
	var req batchRequest
	if err := json.Unmarshal(body, &req); err != nil {
		fail(w, fmt.Errorf("%w: malformed batch body: %v", engine.ErrInvalid, err))
		return
	}
	ops := make([]engine.Op, 0, len(req.Ops))
	for i, o := range req.Ops {
		switch {
		case o.Put != nil && o.Delete != nil:
			fail(w, fmt.Errorf("%w: ops[%d] has both put and delete", engine.ErrInvalid, i))
			return
		case o.Put != nil:
			ops = append(ops, engine.Op{ID: o.Put.ID, Doc: o.Put.Doc, TTL: o.Put.TTL})
		case o.Delete != nil:
			ops = append(ops, engine.Op{ID: o.Delete.ID, Del: true})
		default:
			fail(w, fmt.Errorf("%w: ops[%d] is empty", engine.ErrInvalid, i))
			return
		}
	}
	res, err := a.eng.Batch(r.PathValue("table"), ops, req.If, req.Idem, req.IdemTTL)
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	w.Header().Set("X-Arc-Ts", strconv.FormatUint(res.Ts, 10))
	writeJSON(w, http.StatusOK, res)
}

func (a *App) getSortKeys(w http.ResponseWriter, r *http.Request) {
	fields, err := a.eng.SortKeys(r.PathValue("table"))
	if err != nil {
		fail(w, err)
		return
	}
	if fields == nil {
		fields = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"fields": fields})
}

func (a *App) setSortKeys(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Fields []string `json:"fields"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		fail(w, fmt.Errorf("%w: malformed body: %v", engine.ErrInvalid, err))
		return
	}
	if err := a.eng.SetSortKeys(r.PathValue("table"), req.Fields); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"fields": req.Fields})
}

// deleteRange 删除一段 id 前缀：DELETE /v2/tables/{t}/records?prefix=u-&limit=100。
// 空前缀等于清空整表，必须显式带 all=1 —— 误删整表的代价太大，不做「省略即全删」的推断。
func (a *App) deleteRange(w http.ResponseWriter, r *http.Request) {
	if meta, ok := metaOf(r); ok && !meta.PolicyEmpty() {
		a.deny(w, r, http.StatusForbidden, "policy_requires_sql",
			"this key has row/column policies: bulk delete by id prefix cannot be checked row by row; use SQL DELETE with a condition", "sql.denied")
		return
	}
	q := r.URL.Query()
	prefix := q.Get("prefix")
	table := r.PathValue("table")
	if a.sqlManagedTable(table) {
		a.denySQLManaged(w, table)
		return
	}
	if prefix == "" && q.Get("all") != "1" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{
			"code": "invalid_argument", "message": "prefix is empty; pass all=1 explicitly to delete every record of the table"}})
		return
	}
	if prefix == "" {
		// 整表清空与 SQL 的 DELETE 不带 WHERE 是同一类操作，走同一套守卫与确认头。
		d := sqlcore.Danger{Kind: sqlcore.DangerDeleteAll, Table: strings.ToLower(table),
			Level: sqlcore.LevelWhole, Reason: "delete all records of the table"}
		if msg, confirmed := a.checkGuard(r, d, "rest"); msg != "" {
			a.deny(w, r, http.StatusForbidden, "guard_blocked", msg, "guard.deny")
			return
		} else if confirmed {
			a.audit(engine.AuditEntry{
				Actor: actorOf(r), Action: "guard.confirm", Target: strings.ToLower(table),
				Result: "ok", Detail: "delete-all via REST confirmed by X-LIDB-Danger", Remote: clientIP(r),
			})
		}
	}
	limit, err := queryInt(r, "limit")
	if err != nil {
		fail(w, err)
		return
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	n, ts, err := a.eng.DeleteRange(table, prefix, int(limit))
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	w.Header().Set("X-Arc-Ts", strconv.FormatUint(ts, 10))
	writeJSON(w, http.StatusOK, map[string]any{"deleted": n, "ts": ts})
}

func (a *App) reindexTable(w http.ResponseWriter, r *http.Request) {
	n, err := a.eng.ReindexTable(r.PathValue("table"))
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"table": r.PathValue("table"), "records": n})
}

// verifyIndex 校验（可选修复）一张表的二级索引与记录是否一致。
// 只读路径（fix 缺省）也要求 admin：全表扫描是重操作，不该给普通读权限。
func (a *App) verifyIndex(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fix := q.Get("fix") == "1" || q.Get("fix") == "true"
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			fail(w, fmt.Errorf("%w: bad limit %q", engine.ErrInvalid, v))
			return
		}
		limit = n
	}
	rep, err := a.eng.VerifyIndex(r.PathValue("table"), fix, limit)
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// compactVectors 重建集合的向量索引：清掉墓碑与碎片。管理操作，重建期间内存峰值约等于活数据量。
func (a *App) compactVectors(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	n, err := a.eng.CompactVectors(name)
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	st, _ := a.eng.VectorStats(name)
	writeJSON(w, http.StatusOK, map[string]any{"collection": name, "live": n, "stats": st})
}

// vectorStats 暴露段式索引的形态：段数、活跃条目、墓碑、段文件体积。
func (a *App) vectorStats(w http.ResponseWriter, r *http.Request) {
	st, err := a.eng.VectorStats(r.PathValue("name"))
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (a *App) createCollection(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name   string `json:"name"`
		Dim    int    `json:"dim"`
		Metric string `json:"metric"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		fail(w, fmt.Errorf("%w: bad json: %v", engine.ErrInvalid, err))
		return
	}
	// 建集合也要过白名单：否则一把表级 Key 可以先建一个自己名字的集合，
	// 再从 /v2/collections/{name} 把整库向量搬进去（写入越多，这份「白名单」越像装饰）。
	if meta, ok := metaOf(r); ok && !meta.AllowsTable(body.Name) {
		a.deny(w, r, http.StatusForbidden, "collection_forbidden",
			"this key is not allowed to create collection "+body.Name, "sql.denied")
		return
	}
	if err := a.eng.CreateCollection(body.Name, body.Dim, body.Metric, engine.Options{}); err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"name": body.Name, "dim": body.Dim, "metric": body.Metric})
}

// deleteCollection: DELETE /v2/collections/{name}（admin）
// 整集合删除：元数据、向量、磁盘段目录一起消失。建错名字不该是永久成本。
func (a *App) deleteCollection(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := a.eng.DeleteCollection(name); err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	a.audit(engine.AuditEntry{Actor: actorOf(r), Action: "collection.drop",
		Target: name, Result: "ok", Remote: clientIP(r)})
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "deleted": true})
}

func (a *App) listCollections(w http.ResponseWriter, r *http.Request) {
	all := a.eng.Collections()
	// 表级 Key 只该看见自己的集合：列表本身就是一份「库里有啥」的清单，
	// 不筛等于把白名单绕过去（虽然读不到内容，但名字也会泄漏业务结构）。
	meta, restricted := metaOf(r)
	if restricted && len(meta.Tables) > 0 {
		kept := make([]engine.CollectionInfo, 0, len(all))
		for _, c := range all {
			if meta.AllowsTable(c.Name) {
				kept = append(kept, c)
			}
		}
		all = kept
	}
	writeJSON(w, http.StatusOK, map[string]any{"collections": all})
}

func (a *App) upsertVector(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Vector   []float32       `json:"vector"`
		Metadata json.RawMessage `json:"metadata"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&body); err != nil {
		fail(w, fmt.Errorf("%w: bad json: %v", engine.ErrInvalid, err))
		return
	}
	ts, err := a.eng.UpsertVector(r.PathValue("name"), r.PathValue("id"), body.Vector, body.Metadata)
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "ts": ts})
}

func (a *App) deleteVector(w http.ResponseWriter, r *http.Request) {
	if err := a.eng.DeleteVector(r.PathValue("name"), r.PathValue("id")); err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (a *App) searchVectors(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Vector []float32 `json:"vector"`
		K      int       `json:"k"`
		Ef     int       `json:"ef"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&body); err != nil {
		fail(w, fmt.Errorf("%w: bad json: %v", engine.ErrInvalid, err))
		return
	}
	start := time.Now()
	// 检索是最高频路径，不逐请求写日志：高并发下 log.Printf 会带来明显串行化开销，
	// 耗时已通过响应体 took_ms 与 /v2/metrics 的路由延迟指标暴露。
	hits, err := a.eng.SearchVectors(r.PathValue("name"), body.Vector, body.K, body.Ef)
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hits": hits, "took_ms": float64(time.Since(start).Microseconds()) / 1000})
}

// exporter 由单库实现：全局 ts 有序，直接按 (since, after) 吐变更。
type exporter interface {
	Export(since uint64, after string, limit int) (engine.ExportResult, error)
}

// shardExporter 由分片库实现：各片 ts 独立，增量靠「每片游标 + 轮次快照」，
// 不能用一个全局 since 过滤（会把 ts 落后的分片整个滤掉）。
//
// cursors[i] 是第 i 片已同步到的 ts；round[i] 是本轮开始时刻第 i 片的 LastTs，
// 由服务端在 after=="" 时快照、客户端原样回传。
type shardExporter interface {
	Export(after string, limit int, cursors, round []uint64) (engine.ExportResult, []uint64, error)
}

type changeJSON struct {
	Key   string `json:"key"`
	Ts    uint64 `json:"ts"`
	Del   bool   `json:"del,omitempty"`
	Value []byte `json:"value,omitempty"` // encoding/json 自动 base64
}

// parseCursorList 解析 "0:100,1:50" 形式的按片游标，返回定长数组（缺项补 0）。
// 也接受逗号分隔的纯数字列表（片号即下标）。
func parseCursorList(raw string) ([]uint64, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []uint64
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if i := strings.IndexByte(part, ':'); i >= 0 {
			idx, err1 := strconv.Atoi(strings.TrimSpace(part[:i]))
			val, err2 := strconv.ParseUint(strings.TrimSpace(part[i+1:]), 10, 64)
			if err1 != nil || err2 != nil || idx < 0 {
				return nil, fmt.Errorf("%w: bad cursor item %q", engine.ErrInvalid, part)
			}
			for len(out) <= idx {
				out = append(out, 0)
			}
			out[idx] = val
			continue
		}
		val, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: bad cursor item %q", engine.ErrInvalid, part)
		}
		out = append(out, val)
	}
	return out, nil
}

func formatCursorList(xs []uint64) string {
	parts := make([]string, 0, len(xs))
	for i, v := range xs {
		parts = append(parts, strconv.Itoa(i)+":"+strconv.FormatUint(v, 10))
	}
	return strings.Join(parts, ",")
}

// changesSharded 输出分片库的增量变更流。
//
// 语义与单库不同，必须让客户端看得见：ts 不是全局的，所以响应里给 round（本轮各片
// 的 ts 快照），客户端一轮结束（raw_count < limit）后把 cursors 推进成 round。
func (a *App) changesSharded(w http.ResponseWriter, q url.Values, sx shardExporter) {
	var since uint64
	if v := q.Get("since"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			fail(w, fmt.Errorf("%w: bad since", engine.ErrInvalid))
			return
		}
		since = n
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			fail(w, fmt.Errorf("%w: bad limit", engine.ErrInvalid))
			return
		}
		limit = n
	}
	cursors, err := parseCursorList(q.Get("cursors"))
	if err != nil {
		fail(w, err)
		return
	}
	round, err := parseCursorList(q.Get("round"))
	if err != nil {
		fail(w, err)
		return
	}
	if len(cursors) == 0 && since > 0 {
		// 老客户端把 max_ts 当下一次 since：分片库里这个值没有全局意义，
		// 直接当成「每片都至少到这个 ts」会漏数据，所以只能拒绝。
		fail(w, fmt.Errorf("%w: a sharded database has no global ts; use cursors/round from the previous response instead of since",
			engine.ErrInvalid))
		return
	}
	page, next, err := sx.Export(q.Get("after"), limit, cursors, round)
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	out := make([]changeJSON, 0, len(page.Changes))
	for _, c := range page.Changes {
		out = append(out, changeJSON{Key: c.Key, Ts: c.Ts, Del: c.Del, Value: c.Value})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"changes":   out,
		"count":     len(out),
		"raw_count": page.RawCount,
		"after":     page.After,
		"cursors":   formatCursorList(cursors),
		"round":     formatCursorList(next),
		"sharded":   true,
		"last_ts":   a.eng.LastTs(),
	})
}

// changes 输出增量变更流，供只读副本拉取。
func (a *App) changes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if sx, ok := a.eng.(shardExporter); ok {
		a.changesSharded(w, q, sx)
		return
	}
	ex, ok := a.eng.(exporter)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": map[string]string{
			"code": "not_implemented", "message": "changes feed is only available in single-engine or sharded mode",
		}})
		return
	}
	var since uint64
	if v := q.Get("since"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			fail(w, fmt.Errorf("%w: bad since", engine.ErrInvalid))
			return
		}
		since = n
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			fail(w, fmt.Errorf("%w: bad limit", engine.ErrInvalid))
			return
		}
		limit = n
	}
	page, err := ex.Export(since, q.Get("after"), limit)
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	out := make([]changeJSON, 0, len(page.Changes))
	for _, c := range page.Changes {
		out = append(out, changeJSON{Key: c.Key, Ts: c.Ts, Del: c.Del, Value: c.Value})
	}
	maxTs := since
	if page.MaxTs > maxTs {
		maxTs = page.MaxTs
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"changes":   out,
		"count":     len(out),
		"raw_count": page.RawCount,
		"after":     page.After,
		"max_ts":    maxTs,
		"last_ts":   a.eng.LastTs(),
	})
}
