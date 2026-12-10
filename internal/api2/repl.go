package api2

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/repl"
	"github.com/caidiekeji/LIDB/internal/shard"
)

// 复制端点。它是「从库能不能追上」的唯一入口，所以：
//   - 独立密钥（X-Arc-Repl-Token），不复用业务 Key：拿到它就能把全库内容拉走；
//   - 每次请求都上报自己的 applied ts，主库据此推进复制槽（保留哪段 WAL）；
//   - 拉不到（after 太旧，那段 WAL 已回收）明确报 410 + gap，让从库去重建，
//     绝不「从下一条开始给」——那会让从库安静地缺一段。

// replSource 抹平单库与分片：分片模式下每片一套 ts，复制流也按片走。
type replSource interface {
	Shards() int
	WALSince(shard int, after uint64, limit int) ([]arc.ReplRecord, error)
	// HeadTs 是「已写进 WAL 的最大序号」，不是 man.LastTs。
	// 用 LastTs 判 after>head 会撞上「WAL 已有记录、内存表还没应用」的窗口，
	// 把正在追平的从库判成 ahead 并让它退出（实测复现）。
	HeadTs(shard int) uint64
	WaitAfter(shard int, after uint64, timeout time.Duration) uint64
}

type replEngine struct{ e *engine.Engine }

func (r replEngine) Shards() int { return 1 }
func (r replEngine) WALSince(_ int, after uint64, limit int) ([]arc.ReplRecord, error) {
	return r.e.WALSince(after, limit)
}
func (r replEngine) HeadTs(int) uint64 { return r.e.SubmittedTs() }
func (r replEngine) WaitAfter(_ int, after uint64, timeout time.Duration) uint64 {
	return r.e.WaitAfter(after, timeout)
}

type replShards struct{ s *shard.Shards }

func (r replShards) Shards() int { return r.s.Len() }
func (r replShards) WALSince(sh int, after uint64, limit int) ([]arc.ReplRecord, error) {
	return r.s.WALSince(sh, after, limit)
}
func (r replShards) HeadTs(sh int) uint64 { return r.s.ShardSubmittedTs(sh) }
func (r replShards) WaitAfter(sh int, after uint64, timeout time.Duration) uint64 {
	return r.s.WaitAfter(sh, after, timeout)
}

// WithReplication 打开复制端点。token 为空表示不开放（默认关闭）。
func (a *App) WithReplication(token string, slots *repl.Slots) *App {
	if token == "" || slots == nil {
		return a
	}
	switch s := a.eng.(type) {
	case *engine.Engine:
		a.replSrc = replEngine{e: s}
	case *shard.Shards:
		a.replSrc = replShards{s: s}
	default:
		return a // 不认识的存储：不注册路由，避免出现半残的复制入口
	}
	a.replTok = token
	a.replSlots = slots
	return a
}

// WithReplicaHold 设置复制端点的长轮询上限（0 = 立即返回，从库退化成定时轮询）。
func (a *App) WithReplicaHold(d time.Duration) *App {
	a.replHold = d
	return a
}

func (a *App) replTokenOK(w http.ResponseWriter, r *http.Request) bool {
	// 常量时间比较：这个 token 能拉走全库，逐字节比较的短路时序足够被远程测出前缀。
	if a.replTok == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Arc-Repl-Token")), []byte(a.replTok)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": "replication token required (X-Arc-Repl-Token)",
		})
		return false
	}
	return true
}

type replOpJSON struct {
	Key   string `json:"key"`
	Value string `json:"value,omitempty"`
	Del   bool   `json:"del,omitempty"`
}

type replRecJSON struct {
	Ts  uint64       `json:"ts"`
	Ops []replOpJSON `json:"ops"`
}

// replWAL: GET /v2/repl/wal?replica=ID&shard=N&after=TS&applied=TS&limit=N
//
// applied 是「从库本地已经应用到哪」，与 after（这次要从哪开始拿）分开：
// 拉取失败重试时两者可能不同，混成一个字段就会把「已应用」误报成「未应用」，
// 槽水位倒退，WAL 被提前回收。
func (a *App) replWAL(w http.ResponseWriter, r *http.Request) {
	if !a.replTokenOK(w, r) {
		return
	}
	q := r.URL.Query()
	id := q.Get("replica")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "replica id required"})
		return
	}
	shardIdx, _ := strconv.Atoi(q.Get("shard"))
	after, _ := strconv.ParseUint(q.Get("after"), 10, 64)
	applied, _ := strconv.ParseUint(q.Get("applied"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))

	total := a.replSrc.Shards()
	if shardIdx < 0 || shardIdx >= total {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "shard out of range", "shards": total,
		})
		return
	}
	if applied > 0 {
		if err := a.replSlots.Ack(id+"#"+strconv.Itoa(shardIdx), applied); err != nil {
			fail(w, err)
			return
		}
	}
	head := a.replSrc.HeadTs(shardIdx)
	if after > head {
		// 从库比主库新：这是「拿旧主库继续服务」或「从库被写脏」的信号，必须报出来。
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "replica is ahead of primary", "replica_ts": after, "primary_ts": head,
		})
		return
	}
	recs, err := a.replSrc.WALSince(shardIdx, after, limit)
	if err == nil && len(recs) == 0 && after == head {
		// 长轮询：从库已经把本地追到主库 head，请求先挂住，等下一次提交再返回。
		// 没有它，半同步的每笔写都要等一个完整的轮询间隔（实测 200ms → 每笔写 200ms）。
		if hold := a.replHold; hold > 0 {
			a.replSrc.WaitAfter(shardIdx, after, hold)
			head = a.replSrc.HeadTs(shardIdx)
			recs, err = a.replSrc.WALSince(shardIdx, after, limit)
		}
	}
	if err != nil {
		fail(w, err)
		return
	}
	// 主库还有 after 之后的记录，但一条都拿不到 = 那段 WAL 已经被回收（复制槽没盖住）。
	// 首条记录跳号 = 只回收了一部分（旧段删了、新段还在）：同样是 hole，
	// 从库的 ApplyReplicated 会拒收，但这里报 410 更早、原因更准。
	// 两种情况都必须报 gap，让从库走「重新 bootstrap」，不能假装追平。
	if len(recs) > 0 && recs[0].Ts > after+1 {
		writeJSON(w, http.StatusGone, map[string]any{
			"error":      "the primary no longer has the records right after your position (retention floor moved past it); re-bootstrap this replica",
			"replica_ts": after,
			"oldest_ts":  recs[0].Ts,
			"primary_ts": head,
		})
		return
	}
	if after < head && len(recs) == 0 {
		writeJSON(w, http.StatusGone, map[string]any{
			"error":      "requested range is no longer in the primary WAL (replica fell behind the retention floor); re-bootstrap this replica",
			"replica_ts": after, "primary_ts": head,
		})
		return
	}
	out := make([]replRecJSON, 0, len(recs))
	for _, rec := range recs {
		jr := replRecJSON{Ts: rec.Ts, Ops: make([]replOpJSON, 0, len(rec.Ops))}
		for _, o := range rec.Ops {
			jr.Ops = append(jr.Ops, replOpJSON{
				Key:   o.Key,
				Value: base64.StdEncoding.EncodeToString(o.Val),
				Del:   o.Del,
			})
		}
		out = append(out, jr)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"shard":   shardIdx,
		"shards":  total,
		"head":    head,
		"records": out,
	})
}

// replStatus: GET /v2/repl/status —— 运维看「从库追到哪、落后多久」。
func (a *App) replStatus(w http.ResponseWriter, r *http.Request) {
	if !a.replTokenOK(w, r) {
		return
	}
	heads := make([]uint64, a.replSrc.Shards())
	for i := range heads {
		heads[i] = a.replSrc.HeadTs(i)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"shards":       len(heads),
		"head_ts":      heads,
		"sync_need":    a.replSlots.Need(),
		"sync_active":  a.replSlots.Active(),
		"retain_floor": a.replSlots.Floor(),
		"replicas":     a.replSlots.Snapshot(),
	})
}

// DecodeReplRecords 把线上格式解回 arc 记录（内置从库与测试共用）。
func DecodeReplRecords(body []byte) ([]arc.ReplRecord, error) {
	var in struct {
		Records []replRecJSON `json:"records"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	out := make([]arc.ReplRecord, 0, len(in.Records))
	for _, r := range in.Records {
		rec := arc.ReplRecord{Ts: r.Ts, Ops: make([]arc.ReplOp, 0, len(r.Ops))}
		for _, o := range r.Ops {
			v, err := base64.StdEncoding.DecodeString(o.Value)
			if err != nil {
				return nil, err
			}
			rec.Ops = append(rec.Ops, arc.ReplOp{Key: o.Key, Val: v, Del: o.Del})
		}
		out = append(out, rec)
	}
	return out, nil
}
