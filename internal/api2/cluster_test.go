package api2

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/caidiekeji/LIDB/internal/cluster"
	"github.com/caidiekeji/LIDB/internal/engine"
)

// cn 是测试里的一个集群节点：真引擎 + 真协调器 + 真 HTTP 服务（用 App.Routes）。
type cn struct {
	id    string
	eng   *engine.Engine
	key   string
	app   *App
	coord *cluster.Coordinator
	srv   *httptest.Server
	url   string
}

func newClusterNode(t *testing.T, id, dir string) *cn {
	t.Helper()
	eng, err := engine.Open(engine.Options{Dir: dir, MemtableSize: 1 << 16, NodeID: id})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	key, err := eng.IssueKey("it", engine.ScopeAdmin)
	if err != nil {
		t.Fatal(err)
	}
	// 先起监听（未服务），拿到端口后才能把 URL 填进其它节点的 peers。
	srv := httptest.NewUnstartedServer(nil)
	return &cn{id: id, eng: eng, key: key, srv: srv, url: "http://" + srv.Listener.Addr().String()}
}

// 双节点集群：验证「只有主能写」「旧主/从节点写被 409」「/v2/merge 按 LWW 落地」。
func TestClusterFenceAndMergeOverHTTP(t *testing.T) {
	const token = "cluster-secret"

	dirs := t.TempDir()
	n1 := newClusterNode(t, "n1", dirs+"/n1")
	n2 := newClusterNode(t, "n2", dirs+"/n2")
	nodes := []*cn{n1, n2}

	for _, n := range nodes {
		peers := map[string]string{}
		for _, o := range nodes {
			if o.id != n.id {
				peers[o.id] = o.url
			}
		}
		coord, err := cluster.New(cluster.Config{
			NodeID:            n.id,
			Peers:             peers,
			Token:             token,
			ElectionTimeout:   300 * time.Millisecond,
			HeartbeatInterval: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		n.coord = coord
		n.app = New(n.eng).WithCluster(coord)
		handler := n.app.Routes()
		n.srv.Config.Handler = handler
	}
	for _, n := range nodes {
		n.srv.Start()
		n.coord.Start()
		t.Cleanup(func() { n.coord.Stop(); n.srv.Close() })
	}

	// 等选举稳定：唯一的主，且所有节点都已收到它的心跳（Leader() 一致、任期一致）。
	// 只等「有个主」会在第一次心跳到达之前就继续，那是对测试的误判，不是对实现的检验。
	var leader, follower *cn
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var ls []*cn
		for _, n := range nodes {
			if n.coord.IsLeader() {
				ls = append(ls, n)
			}
		}
		if len(ls) == 1 {
			agree := true
			term := ls[0].coord.Term()
			for _, n := range nodes {
				id, t := n.coord.Leader()
				if id != ls[0].id || t != term {
					agree = false
				}
			}
			if agree {
				leader = ls[0]
				for _, n := range nodes {
					if n != leader {
						follower = n
					}
				}
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if leader == nil {
		for _, n := range nodes {
			t.Logf("%s: %+v", n.id, n.coord.Status())
		}
		t.Fatal("10s 内选举未稳定")
	}

	// 主的写成功
	code, body := doReq(t, "PUT", leader.url+"/v2/tables/t/records/a", `{"v":"leader"}`, leader.key, nil)
	if code != 200 {
		t.Fatalf("主写入应成功: %d %s", code, body)
	}

	// 从节点的写被栅栏挡住，并告诉客户端主是谁
	hdr := map[string]string{}
	code, body = doReq(t, "PUT", follower.url+"/v2/tables/t/records/a", `{"v":"follower"}`, follower.key, hdr)
	if code != http.StatusConflict {
		t.Fatalf("从节点写入应 409: %d %s", code, body)
	}
	if !strings.Contains(string(body), "not_leader") {
		t.Fatalf("409 应说明 not_leader: %s", body)
	}
	if got := hdr["X-Arc-Leader"]; got != leader.id {
		t.Fatalf("X-Arc-Leader=%q，期望 %q", got, leader.id)
	}

	// 对端推送变更到从节点：合并是被允许的（否则复制永远追不上）
	payload := fmt.Sprintf(`{"changes":[{"key":"d|t|m","ts":%d,"origin":%q,"value":"%s"}]}`,
		1000, leader.id, b64(`{"v":"merged"}`))
	code, body = doReq(t, "POST", follower.url+"/v2/merge", payload, follower.key, nil)
	if code != 200 || !strings.Contains(string(body), `"applied":1`) {
		t.Fatalf("merge 应成功: %d %s", code, body)
	}
	code, body = doReq(t, "GET", follower.url+"/v2/tables/t/records/m", "", follower.key, nil)
	if code != 200 || !strings.Contains(string(body), "merged") {
		t.Fatalf("合并后的记录应可读: %d %s", code, body)
	}

	// 更老的同一变更被拒绝（LWW）
	payload = fmt.Sprintf(`{"changes":[{"key":"d|t|m","ts":%d,"origin":%q,"value":"%s"}]}`,
		999, "zzz", b64(`{"v":"stale"}`))
	code, body = doReq(t, "POST", follower.url+"/v2/merge", payload, follower.key, nil)
	if code != 200 || !strings.Contains(string(body), `"applied":0`) {
		t.Fatalf("过期变更应被拒绝: %d %s", code, body)
	}
	code, body = doReq(t, "GET", follower.url+"/v2/tables/t/records/m", "", follower.key, nil)
	if code != 200 || strings.Contains(string(body), "stale") {
		t.Fatalf("过期变更不该覆盖: %d %s", code, body)
	}

	// 非数据键（索引）不能走合并：派生结构由本地写路径重建
	payload = fmt.Sprintf(`{"changes":[{"key":"idx|t|f|6162|m","ts":%d,"origin":%q,"value":"%s"}]}`,
		2000, "n1", b64("x"))
	code, body = doReq(t, "POST", follower.url+"/v2/merge", payload, follower.key, nil)
	if code != 200 || !strings.Contains(string(body), "not mergeable") {
		t.Fatalf("索引键应被拒绝: %d %s", code, body)
	}

	// 集群端点要集群密钥，数据面 key 不算
	code, _ = doReq(t, "GET", follower.url+"/v2/cluster/status", "", follower.key, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("集群端点用数据面 key 应 401，得到 %d", code)
	}
	code, body = doReq(t, "GET", follower.url+"/v2/cluster/status", "", "", map[string]string{"X-Arc-Cluster-Token": token})
	if code != 200 {
		t.Fatalf("带集群密钥应 200: %d %s", code, body)
	}
	if !strings.Contains(string(body), `"merge":true`) {
		t.Fatalf("status 应声明支持合并: %s", body)
	}
}

// doReq 发请求并返回状态码与响应体。extra 作为请求头带上去（如集群密钥），
// 非 nil 时回填响应头 X-Arc-Leader —— 栅栏测试需要它。
func doReq(t *testing.T, method, url, body, key string, extra map[string]string) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if extra != nil {
		if v := resp.Header.Get("X-Arc-Leader"); v != "" {
			extra["X-Arc-Leader"] = v
		}
	}
	return resp.StatusCode, out
}

func b64(s string) string {
	b, _ := json.Marshal([]byte(s))
	return strings.Trim(string(b), `"`)
}
