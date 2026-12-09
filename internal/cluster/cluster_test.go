package cluster

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 测试用节点：一个真实的 HTTP 服务器 + 一个协调器，端点语义与 lidb 的 /v2/cluster/* 一致。
type testNode struct {
	id   string
	srv  *httptest.Server
	url  string
	c    *Coordinator
	mu   sync.Mutex
	dead bool
}

func newCluster(t *testing.T, n int) []*testNode {
	t.Helper()
	token := "test-token"
	nodes := make([]*testNode, n)
	for i := 0; i < n; i++ {
		node := &testNode{id: "n" + string(rune('1'+i))}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /v2/cluster/vote", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Term      uint64 `json:"term"`
				Candidate string `json:"candidate"`
				PreVote   bool   `json:"pre_vote"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if r.Header.Get("X-Arc-Cluster-Token") != token {
				w.WriteHeader(401)
				return
			}
			granted, term := node.c.HandleVote(req.Term, req.Candidate, req.PreVote)
			_ = json.NewEncoder(w).Encode(map[string]any{"granted": granted, "term": term})
		})
		mux.HandleFunc("POST /v2/cluster/heartbeat", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Term   uint64 `json:"term"`
				Leader string `json:"leader"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if r.Header.Get("X-Arc-Cluster-Token") != token {
				w.WriteHeader(401)
				return
			}
			ok, term := node.c.HandleHeartbeat(req.Term, req.Leader)
			_ = json.NewEncoder(w).Encode(map[string]any{"granted": ok, "term": term})
		})
		node.srv = httptest.NewServer(mux)
		node.url = node.srv.URL
		nodes[i] = node
	}
	for _, node := range nodes {
		peers := map[string]string{}
		for _, other := range nodes {
			if other.id != node.id {
				peers[other.id] = other.url
			}
		}
		c, err := New(Config{
			NodeID:            node.id,
			Peers:             peers,
			Token:             token,
			ElectionTimeout:   400 * time.Millisecond,
			HeartbeatInterval: 60 * time.Millisecond,
			// 每个测试节点一个独立的状态文件：投票与任期在真机上要落盘，
			// 这里给一个临时目录就让测试走的是和生产同一条路径。
			StatePath: filepath.Join(t.TempDir(), node.id+".raft.state"),
		})
		if err != nil {
			t.Fatal(err)
		}
		node.c = c
	}
	for _, node := range nodes {
		node.c.Start()
	}
	t.Cleanup(func() {
		for _, node := range nodes {
			node.c.Stop()
			node.srv.Close()
		}
	})
	return nodes
}

// waitFor 轮询直到条件成立；超时即失败。
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", what)

}

func leaders(nodes []*testNode) []*testNode {
	var out []*testNode
	for _, n := range nodes {
		if n.c.IsLeader() {
			out = append(out, n)
		}
	}
	return out
}

// 三节点选出一个主，且所有节点对「主是谁、任期内」达成一致。
func TestElectionPicksSingleLeader(t *testing.T) {
	nodes := newCluster(t, 3)
	waitFor(t, 5*time.Second, "选出唯一的主", func() bool { return len(leaders(nodes)) == 1 })
	lead := leaders(nodes)[0]
	// 这里不能把「刚才抓到的主」钉死再比对：选主本来就可能在观察窗口内换人（任期 +1），
	// 拿旧快照比新状态会造出假失败。要验的是不变量——任何时刻只有一个主，且全员认同它。
	dumpState := func() string {
		var b strings.Builder
		for _, n := range nodes {
			id, term := n.c.Leader()
			fmt.Fprintf(&b, "%s: leader=%q term=%d isLeader=%v | ", n.id, id, term, n.c.IsLeader())
		}
		return b.String()
	}
	consensus := func() bool {
		var leadID string
		var leadTerm uint64
		for _, n := range nodes {
			if n.c.IsLeader() {
				if leadID != "" {
					return false // 同一时刻出现两个主
				}
				leadID = n.id
				leadTerm = n.c.Term()
			}
		}
		if leadID == "" {
			return false
		}
		for _, n := range nodes {
			if id, term := n.c.Leader(); id != leadID || term != leadTerm {
				return false
			}
		}
		return true
	}
	deadline := time.Now().Add(5 * time.Second)
	for !consensus() {
		if time.Now().After(deadline) {
			t.Fatalf("等待超时: 全员认同同一个主；实际 %s", dumpState())
		}
		time.Sleep(10 * time.Millisecond)
	}
	lead = leaders(nodes)[0]
	// 再观察 300ms，确认不是一闪而过的假一致（真正双主在这里会冒出来）
	stableUntil := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(stableUntil) {
		if !consensus() {
			t.Fatalf("主在观察期内发生漂移: %s", dumpState())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 只有主能写
	for _, n := range nodes {
		if n.id == lead.id {
			continue
		}
		if n.c.IsLeader() {
			t.Fatalf("%s 不该同时是主", n.id)
		}
	}
}

// 主消失后，剩下的节点要在若干个选举超时内选出新主，且任期递增。
func TestLeaderFailoverAfterCrash(t *testing.T) {
	nodes := newCluster(t, 3)
	waitFor(t, 5*time.Second, "首个主", func() bool { return len(leaders(nodes)) == 1 })
	old := leaders(nodes)[0]
	oldTerm := old.c.Term()
	// 模拟进程崩溃：停掉协调器并让端口不可达。
	old.c.Stop()
	old.srv.Close()

	var rest []*testNode
	for _, n := range nodes {
		if n != old {
			rest = append(rest, n)
		}
	}
	waitFor(t, 6*time.Second, "残存节点选出新主", func() bool { return len(leaders(rest)) == 1 })
	newLead := leaders(rest)[0]
	if newLead.c.Term() <= oldTerm {
		t.Fatalf("新主任期 %d 应大于旧任期 %d", newLead.c.Term(), oldTerm)
	}
}

// 旧主收到更高任期的心跳/投票后必须立刻退位——这是「旧主写被拒」的前提。
func TestOldLeaderStepsDownOnHigherTerm(t *testing.T) {
	nodes := newCluster(t, 3)
	waitFor(t, 5*time.Second, "首个主", func() bool { return len(leaders(nodes)) == 1 })
	old := leaders(nodes)[0]
	term := old.c.Term()

	granted, cur := old.c.HandleVote(term+5, "someone-else", false)
	if !granted || cur != term+5 {
		t.Fatalf("更高任期应被接受: granted=%v term=%d", granted, cur)
	}
	if old.c.IsLeader() {
		t.Fatal("收到更高任期后旧主必须退位")
	}
	if st := old.c.Status(); st.StepDowns == 0 {
		t.Fatal("StepDowns 计数应增加")
	}
	// 同一任期内再次投票给不同候选人要被拒绝
	if granted, _ := old.c.HandleVote(term+5, "third-party", false); granted {
		t.Fatal("同一任期已投过票，不能改投")
	}
	// 更低任期的心跳要被拒绝
	if ok, _ := old.c.HandleHeartbeat(1, "stale"); ok {
		t.Fatal("更低任期的心跳应被拒绝")
	}
}

// 单节点（没配 peers）不需要选举，直接就是主：单机部署不能被自己的栅栏挡住。
func TestSingleNodeIsLeaderImmediately(t *testing.T) {
	c, err := New(Config{NodeID: "solo"})
	if err != nil {
		t.Fatal(err)
	}
	if !c.IsLeader() {
		t.Fatal("单节点应直接是主")
	}
	if id, _ := c.Leader(); id != "solo" {
		t.Fatalf("leader=%q", id)
	}
}

// 配置校验：自我入列、非法 URL、心跳 >= 超时都要在启动前报错。
func TestConfigValidation(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("缺 node id 应报错")
	}
	if _, err := New(Config{NodeID: "a", Peers: map[string]string{"a": "http://x"}}); err == nil {
		t.Fatal("peers 含自己应报错")
	}
	if _, err := New(Config{NodeID: "a", Peers: map[string]string{"b": "10.0.0.2:1"}}); err == nil {
		t.Fatal("相对 URL 应报错")
	}
	if _, err := New(Config{NodeID: "a", Peers: map[string]string{"b": "http://b:1"},
		ElectionTimeout: time.Second, HeartbeatInterval: time.Second,
		StatePath: filepath.Join(t.TempDir(), "raft.state")}); err == nil {
		t.Fatal("心跳间隔不小于选举超时应报错")
	}
	// 尾部斜杠被规整掉
	c, err := New(Config{NodeID: "a", Peers: map[string]string{"b": "http://b:1/"},
		StatePath: filepath.Join(t.TempDir(), "raft.state")})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.peers[0].url; strings.HasSuffix(got, "/") || got != "http://b:1" {
		t.Fatalf("peer url 未规整: %q", got)
	}
	// token 比较
	c.cfg.Token = "secret"
	if !c.CheckToken("secret") || c.CheckToken("secre") || c.CheckToken("") {
		t.Fatal("CheckToken 判定错误")
	}
}

// 主与多数派失联后必须自己下台。
//
// 「role=leader」只是自我声明，不是别人的认可。一个被网络隔离的主如果无限期
// 自认为主，就会在多数派已经选出新主之后继续接受写入——两边同时写，事后无法合并。
// 判据只能是「最近一次拿到多数派 ack 是什么时候」，超过租约就下台。
func TestLeaderResignsWithoutQuorum(t *testing.T) {
	nodes := newCluster(t, 3)
	waitFor(t, 5*time.Second, "首个主", func() bool { return len(leaders(nodes)) == 1 })
	lead := leaders(nodes)[0]

	// 让另外两个节点彻底不可达（等价于主被网络隔离）。
	for _, n := range nodes {
		if n != lead {
			n.c.Stop()
			n.srv.Close()
		}
	}

	// lease = 2×ElectionTimeout(400ms) = 800ms，留足观察窗口。
	waitFor(t, 5*time.Second, "失联的主自己下台", func() bool { return !lead.c.IsLeader() })
	st := lead.c.Status()
	if st.LeaseLost == 0 {
		t.Fatalf("应记录 lease_lost，实际 status=%+v", st)
	}
	if st.LeaseErr == "" {
		t.Fatalf("应记录下台原因，实际 %+v", st)
	}
}

// 孤立节点不能靠「不停 term++」在恢复联系后把健康的主踢下去。
// 预投票拿不到多数就止步：term 不变、不写盘。
func TestIsolatedNodeDoesNotInflateTerm(t *testing.T) {
	dir := t.TempDir()
	// 两个 peer 指向不可达地址：这个节点永远拿不到多数派。
	c, err := New(Config{
		NodeID:            "lonely",
		Peers:             map[string]string{"a": "http://127.0.0.1:1", "b": "http://127.0.0.1:2"},
		Token:             "t",
		ElectionTimeout:   60 * time.Millisecond,
		HeartbeatInterval: 20 * time.Millisecond,
		StatePath:         filepath.Join(dir, "lonely.raft.state"),
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Start()
	defer c.Stop()

	time.Sleep(600 * time.Millisecond) // 10 个选举超时
	if c.IsLeader() {
		t.Fatal("拿不到多数派却自认主")
	}
	if term := c.Term(); term > 1 {
		t.Fatalf("孤立节点把 term 涨到 %d；预投票应拦住（term 不该超过 1）", term)
	}
}
