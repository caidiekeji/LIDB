package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caidiekeji/LIDB/internal/api2"
	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/repl"
)

// 端到端：真主库（HTTP 端点）+ 真从库（runReplica 循环）。
// 覆盖三件上线必须成立的事：追得平、断了能续、本地写被拒。
func TestReplicaCatchUpAndResume(t *testing.T) {
	primaryDir := t.TempDir()
	primary, err := engine.Open(engine.Options{Dir: primaryDir, MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	for i := 0; i < 12; i++ {
		put(t, primary, fmt.Sprintf("k%02d", i))
	}
	slots, err := repl.Open(filepath.Join(t.TempDir(), "slots.json"), 1, time.Second, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api2.New(primary).WithReplication("tok", slots).Routes())
	defer srv.Close()

	// 从库基线：用在线快照拷贝一份，和真实上线流程一致。
	replicaDir := t.TempDir()
	snap := filepath.Join(t.TempDir(), "snap")
	m, err := primary.SnapshotTo(snap)
	if err != nil {
		t.Fatal(err)
	}
	if m.ShardTs[0] != 12 {
		t.Fatalf("snapshot ts=%d want 12", m.ShardTs[0])
	}
	if _, err := arc.RestoreFrom(snap, replicaDir); err != nil {
		t.Fatal(err)
	}
	replica, err := engine.Open(engine.Options{Dir: replicaDir, MemtableSize: 1 << 16, ReadOnlyReplica: true})
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()

	// 只读副本拒绝本地写：这条不成立的话"从库"就是第二个主库。
	if _, err := replica.PutRecord("t", "k99", json.RawMessage(`{}`)); !errors.Is(err, arc.ErrReadOnlyReplica) {
		t.Fatalf("read-only replica accepted a local write: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runReplica(ctx, replica, srv.URL, "tok", "r1", 20*time.Millisecond, nil) }()

	// 主库继续写，从库必须跟上。
	for i := 12; i < 30; i++ {
		put(t, primary, fmt.Sprintf("k%02d", i))
	}
	waitFor(t, 5*time.Second, func() bool { return replica.LastTs() == 30 })
	assertSameAll(t, primary, replica, 30)

	// 断掉一段时间再重启：期间主库继续写，重启后必须自己续上。
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("replica loop: %v", err)
	}
	for i := 30; i < 40; i++ {
		put(t, primary, fmt.Sprintf("k%02d", i))
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- runReplica(ctx2, replica, srv.URL, "tok", "r1", 20*time.Millisecond, nil) }()
	waitFor(t, 5*time.Second, func() bool { return replica.LastTs() == 40 })
	assertSameAll(t, primary, replica, 40)
	cancel2()
	if err := <-done2; err != nil {
		t.Fatalf("replica loop after restart: %v", err)
	}

	// 槽水位应该停在从库真正落盘的位置，而不是主库的 head：这是 WAL 不被提前回收的依据。
	if got := slots.Floor(); got != 40 {
		t.Fatalf("slot floor=%d want 40 (the replica's applied ts)", got)
	}
}

// 空目录硬拉必须报错退出，而不是静默从中间接上去（那会缺一截数据）。
func TestReplicaRefusesEmptyBootstrap(t *testing.T) {
	primary, err := engine.Open(engine.Options{Dir: t.TempDir(), MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	for i := 0; i < 5; i++ {
		put(t, primary, fmt.Sprintf("k%d", i))
	}
	srv := httptest.NewServer(api2.New(primary).WithReplication("tok", mustSlots(t)).Routes())
	defer srv.Close()

	empty, err := engine.Open(engine.Options{Dir: t.TempDir(), ReadOnlyReplica: true})
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	err = runReplica(context.Background(), empty, srv.URL, "tok", "r1", 20*time.Millisecond, nil)
	if err == nil {
		t.Fatal("runReplica accepted an empty replica instead of demanding a bootstrap")
	}
	if !contains(err.Error(), "bootstrap") {
		t.Fatalf("error must tell the operator to bootstrap, got: %v", err)
	}
}

// 从库比主库「新」时必须拒绝：这通常意味着它属于另一个主库（双主）。
func TestReplicaRefusesAhead(t *testing.T) {
	primary, err := engine.Open(engine.Options{Dir: t.TempDir(), MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	for i := 0; i < 3; i++ {
		put(t, primary, fmt.Sprintf("k%d", i))
	}
	srv := httptest.NewServer(api2.New(primary).WithReplication("tok", mustSlots(t)).Routes())
	defer srv.Close()

	aheadDir := t.TempDir()
	warm, err := engine.Open(engine.Options{Dir: aheadDir, MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 7; i++ {
		put(t, warm, fmt.Sprintf("x%d", i))
	}
	if err := warm.Close(); err != nil {
		t.Fatal(err)
	}
	ahead, err := engine.Open(engine.Options{Dir: aheadDir, MemtableSize: 1 << 16, ReadOnlyReplica: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ahead.Close()
	err = runReplica(context.Background(), ahead, srv.URL, "tok", "r1", 20*time.Millisecond, nil)
	if err == nil || !contains(err.Error(), "AHEAD") {
		t.Fatalf("want an AHEAD refusal, got %v", err)
	}
}

// 从库落在主库已回收的 WAL 之后：必须说「需要重新 bootstrap」，
// 不能因为 probe 拿不到 head 就报「本地领先」（那会把运维引向错误处理）。
func TestReplicaReportsGapNotAhead(t *testing.T) {
	primary, err := engine.Open(engine.Options{Dir: t.TempDir(), MemtableSize: 1 << 13})
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	for i := 0; i < 400; i++ {
		put(t, primary, fmt.Sprintf("k%03d", i))
	}
	if err := primary.WaitIdle(); err != nil { // 刷盘会回收 WAL（没有复制槽）
		t.Fatal(err)
	}
	srv := httptest.NewServer(api2.New(primary).WithReplication("tok", mustSlots(t)).Routes())
	defer srv.Close()

	// 从库：本地只有 5 条，远落后于主库（head=400 + 快照/索引写），且它需要的段已被回收。
	dir := t.TempDir()
	warm, err := engine.Open(engine.Options{Dir: dir, MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		put(t, warm, fmt.Sprintf("o%d", i))
	}
	if err := warm.Close(); err != nil {
		t.Fatal(err)
	}
	lag, err := engine.Open(engine.Options{Dir: dir, MemtableSize: 1 << 16, ReadOnlyReplica: true})
	if err != nil {
		t.Fatal(err)
	}
	defer lag.Close()

	err = runReplica(context.Background(), lag, srv.URL, "tok", "r1", 20*time.Millisecond, nil)
	if err == nil {
		t.Fatal("runReplica accepted a replica that cannot catch up")
	}
	if contains(err.Error(), "AHEAD") {
		t.Fatalf("misdiagnosed a WAL gap as a stale-primary conflict: %v", err)
	}
	if !contains(err.Error(), "re-bootstrap") {
		t.Fatalf("error must tell the operator to re-bootstrap, got: %v", err)
	}
}

func mustSlots(t *testing.T) *repl.Slots {
	t.Helper()
	s, err := repl.Open(filepath.Join(t.TempDir(), "s.json"), 1, time.Second, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func put(t *testing.T, e *engine.Engine, key string) {
	t.Helper()
	if _, err := e.PutRecord("t", key, json.RawMessage(`{"n":`+fmt.Sprintf("%q", key)+`}`)); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, limit time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", limit)
}

// 不只是比行数：逐键比对值，从库必须与主库逐条一致。
func assertSameAll(t *testing.T, primary, replica *engine.Engine, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		k := fmt.Sprintf("k%02d", i)
		pv, pts, err := primary.GetRecord("t", k)
		if err != nil {
			t.Fatalf("primary read %s: %v", k, err)
		}
		rv, rts, err := replica.GetRecord("t", k)
		if err != nil {
			t.Fatalf("replica missing %s: %v", k, err)
		}
		if string(pv) != string(rv) || pts != rts {
			t.Fatalf("%s differs: primary ts=%d %s, replica ts=%d %s", k, pts, pv, rts, rv)
		}
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
