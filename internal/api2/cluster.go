package api2

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// 集群相关的 HTTP 接口：
//
//	POST /v2/cluster/vote       投票（集群内互访，不走数据面 API Key）
//	POST /v2/cluster/heartbeat  主的心跳
//	GET  /v2/cluster/status     角色/任期/主/合并能力
//	POST /v2/merge              对端推送变更，按 LWW 合并（admin scope）
//
// 为什么投票不复用 API Key：数据面的 key 是业务凭据（read/write/admin），
// 一旦让它同时具备投票权，一个泄漏的写 key 就能把集群搅成脑裂。集群互访用独立共享密钥。

// merger 由单库与分片实现；没实现就返回 501，不做静默降级。
type merger interface {
	MergeChange(key string, val []byte, del bool, ts uint64, origin string) (engine.MergeResult, error)
}

// clusterTokenOK 校验集群互访密钥。协调器要求必须配置 token，否则这些端点直接 503。
func (a *App) clusterTokenOK(w http.ResponseWriter, r *http.Request) bool {
	if a.coord.Token() == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]string{
			"code": "cluster_disabled", "message": "cluster endpoints need -cluster-token",
		}})
		return false
	}
	if !a.coord.CheckToken(r.Header.Get("X-Arc-Cluster-Token")) {
		a.errs.Add(1)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{
			"code": "unauthorized", "message": "bad cluster token",
		}})
		return false
	}
	return true
}

func (a *App) clusterVote(w http.ResponseWriter, r *http.Request) {
	if !a.clusterTokenOK(w, r) {
		return
	}
	var req struct {
		Term      uint64 `json:"term"`
		Candidate string `json:"candidate"`
		PreVote   bool   `json:"pre_vote"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		fail(w, fmt.Errorf("%w: bad vote body: %v", engine.ErrInvalid, err))
		return
	}
	if req.Candidate == "" {
		fail(w, fmt.Errorf("%w: candidate required", engine.ErrInvalid))
		return
	}
	granted, term := a.coord.HandleVote(req.Term, req.Candidate, req.PreVote)
	writeJSON(w, http.StatusOK, map[string]any{"granted": granted, "term": term, "voter": a.coord.Node()})
}

func (a *App) clusterHeartbeat(w http.ResponseWriter, r *http.Request) {
	if !a.clusterTokenOK(w, r) {
		return
	}
	var req struct {
		Term   uint64 `json:"term"`
		Leader string `json:"leader"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		fail(w, fmt.Errorf("%w: bad heartbeat body: %v", engine.ErrInvalid, err))
		return
	}
	if req.Leader == "" {
		fail(w, fmt.Errorf("%w: leader required", engine.ErrInvalid))
		return
	}
	ok, term := a.coord.HandleHeartbeat(req.Term, req.Leader)
	writeJSON(w, http.StatusOK, map[string]any{"granted": ok, "term": term, "voter": a.coord.Node()})
}

func (a *App) clusterStatus(w http.ResponseWriter, r *http.Request) {
	// 状态页给运维/负载均衡看，用集群密钥保护；它不暴露任何业务数据。
	if !a.clusterTokenOK(w, r) {
		return
	}
	st := a.coord.Status()
	_, mergeable := a.eng.(merger)
	// replication 是这台机器上最容易被误读的字段，所以给死值：目前没有任何推送方，
	// 故障切换丢主上全部已确认写入。运维看 status 就能知道这不是 HA。
	writeJSON(w, http.StatusOK, map[string]any{
		"cluster":     st,
		"replication": "none",
		"ha_safe":     false,
		"leader":      st.Leader,
		"term":        st.Term,
		"role":        st.Role,
		"node":        st.Node,
		"merge":       mergeable,
		"last_ts":     a.eng.LastTs(),
	})
}

// changeJSON 与 /v2/changes 的输出保持一致（value 是 base64）。
type mergeChangeJSON struct {
	Key    string `json:"key"`
	Ts     uint64 `json:"ts"`
	Origin string `json:"origin"`
	Del    bool   `json:"del,omitempty"`
	Value  []byte `json:"value,omitempty"`
}

// mergeChanges 接收对端推送的变更并按 LWW 逐条裁决。
//
// 逐条而不是整批：合并的结果是「每条各自新旧不同」，整批要么全收要么全拒没有意义。
// 所以响应里给出每条的结果，调用方据此知道自己哪些被本地更旧的版本挡住。
func (a *App) mergeChanges(w http.ResponseWriter, r *http.Request) {
	m, ok := a.eng.(merger)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": map[string]string{
			"code": "not_implemented", "message": "merge is not supported by this store",
		}})
		return
	}
	var body struct {
		Changes []mergeChangeJSON `json:"changes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<20)).Decode(&body); err != nil {
		fail(w, fmt.Errorf("%w: bad merge body: %v", engine.ErrInvalid, err))
		return
	}
	if len(body.Changes) == 0 {
		fail(w, fmt.Errorf("%w: empty merge batch", engine.ErrInvalid))
		return
	}
	if len(body.Changes) > 5000 {
		fail(w, fmt.Errorf("%w: merge batch has %d changes (max 5000)", engine.ErrInvalid, len(body.Changes)))
		return
	}
	results := make([]map[string]any, 0, len(body.Changes))
	applied, rejected := 0, 0
	for _, c := range body.Changes {
		res, err := m.MergeChange(c.Key, c.Value, c.Del, c.Ts, c.Origin)
		if err != nil {
			results = append(results, map[string]any{
				"key":     c.Key,
				"applied": false,
				"error":   err.Error(),
			})
			rejected++
			continue
		}
		if res.Applied {
			applied++
		} else {
			rejected++
		}
		results = append(results, map[string]any{
			"key":     c.Key,
			"applied": res.Applied,
			"reason":  res.Reason,
			"ts":      res.Ts,
			"origin":  res.Origin,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"results":  results,
		"applied":  applied,
		"rejected": rejected,
		"last_ts":  a.eng.LastTs(),
	})
}
