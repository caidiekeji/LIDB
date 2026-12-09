package cluster

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// newTwoNode 造一个「有 peers、有状态文件」的协调器。
func newTwoNode(t *testing.T, dir string) *Coordinator {
	t.Helper()
	c, err := New(Config{
		NodeID:            "n1",
		Peers:             map[string]string{"n2": "http://127.0.0.1:1"},
		Token:             "tok",
		ElectionTimeout:   time.Second,
		HeartbeatInterval: 10 * time.Millisecond,
		StatePath:         filepath.Join(dir, "raft.state"),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// 核心安全性：同一任期只投一票，且重启不忘记。
// 这是「重启 → 重建 Coordinator（等价于 kill -9 后拉起）」的直接复现。
func TestVoteIsDurableAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	c := newTwoNode(t, dir)
	if ok, term := c.HandleVote(5, "n2", false); !ok || term != 5 {
		t.Fatalf("首票应授予, got ok=%v term=%d", ok, term)
	}

	// 重启：同一个目录、同一份状态文件，新进程。
	c2 := newTwoNode(t, dir)
	if got := c2.Term(); got != 5 {
		t.Fatalf("重启后 term 应为 5，实际 %d", got)
	}
	if ok, _ := c2.HandleVote(5, "n3", false); ok {
		t.Fatal("同一任期给第二个候选投票：会造出双主")
	}
	// 同候选重复请求（网络重传）应当幂等授予。
	if ok, _ := c2.HandleVote(5, "n2", false); !ok {
		t.Fatal("同一候选的重复投票请求应当幂等授予")
	}
}

// term 也必须持久：否则重启后 term 归零，旧任期的票可以重投。
func TestTermDurableAfterStepDown(t *testing.T) {
	dir := t.TempDir()
	c := newTwoNode(t, dir)
	if ok, _ := c.HandleHeartbeat(9, "n2"); !ok {
		t.Fatal("心跳应被接受")
	}
	c2 := newTwoNode(t, dir)
	if got := c2.Term(); got != 9 {
		t.Fatalf("重启后 term 应为 9，实际 %d", got)
	}
	if ok, _ := c2.HandleVote(9, "n3", false); !ok {
		t.Fatal("新任期还没投过票，应当可以授予")
	}
}

// 状态文件损坏必须拒绝启动：把它当 0 继续跑，等于放行同任期二次投票。
func TestCorruptStateRefusesStart(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "raft.state")
	if err := os.WriteFile(p, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{
		NodeID: "n1", Peers: map[string]string{"n2": "http://127.0.0.1:1"},
		Token: "tok", ElectionTimeout: time.Second, HeartbeatInterval: 10 * time.Millisecond,
		StatePath: p,
	}); err == nil {
		t.Fatal("损坏的 raft.state 必须拒绝启动")
	}
}

// 配了 peers 却没给状态文件路径：拒绝启动，而不是静默退回纯内存投票。
func TestPeersRequireStatePath(t *testing.T) {
	if _, err := New(Config{
		NodeID: "n1", Peers: map[string]string{"n2": "http://127.0.0.1:1"},
		Token: "tok", ElectionTimeout: time.Second, HeartbeatInterval: 10 * time.Millisecond,
	}); err == nil {
		t.Fatal("有 peers 且没有 StatePath 时必须报错")
	}
}

// 单节点不需要状态文件，也不该因为缺它启动失败。
func TestSoloNeedsNoState(t *testing.T) {
	c, err := New(Config{NodeID: "n1"})
	if err != nil {
		t.Fatalf("单节点不应要求 StatePath: %v", err)
	}
	if !c.IsLeader() {
		t.Fatal("单节点应直接是主")
	}
}

// 落盘后的 term 不回退：先看到 9，再收到 7 的心跳必须拒绝。
func TestStaleTermRejected(t *testing.T) {
	dir := t.TempDir()
	c := newTwoNode(t, dir)
	if ok, _ := c.HandleHeartbeat(9, "n2"); !ok {
		t.Fatal("心跳应被接受")
	}
	if ok, term := c.HandleHeartbeat(7, "n2"); ok || term != 9 {
		t.Fatalf("旧任期心跳必须拒绝, got ok=%v term=%d", ok, term)
	}
}
