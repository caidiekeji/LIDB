package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/caidiekeji/LIDB/internal/api2"
	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/repl"
	"github.com/caidiekeji/LIDB/internal/witness"
)

// 自动故障切换的端到端：真主库 + 真从库 + 真仲裁者。
// 这里断言的是 0.23.0 唯一要守的不变量——「主库不在了，且我有权接班」时，
// 从库能自己变成主库并接受写；条件不满足时它必须一直是只读。
func TestAutoPromoteTakesOverWhenPrimaryDies(t *testing.T) {
	primary, srv, replica, rdir := setupPair(t)
	wit := httptest.NewServer(witness.New("wtok", "").Handler())
	defer wit.Close()

	cfg := failoverCfg{
		dir: rdir, upstream: srv.URL, witnessURL: wit.URL, witnessToken: "wtok",
		holder: "node-b", ttl: 3 * time.Second, after: 700 * time.Millisecond, maxDataLoss: 10 * time.Second,
	}
	var watch = &replWatch{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	replCtx, cancelRepl := context.WithCancel(ctx)
	go func() { _ = runReplica(replCtx, replica, srv.URL, "tok", "r1", 20*time.Millisecond, watch) }()

	// 先让它真的追上一批数据：没有追平就没有接班资格。
	if _, err := primary.PutRecord("t", "k1", json.RawMessage(`{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { _, _, err := replica.GetRecord("t", "k1"); return err == nil })

	go runFailover(ctx, replica, watch, cfg, cancelRepl)

	// 主库消失。
	srv.Close()

	waitFor(t, 10*time.Second, func() bool {
		_, err := replica.PutRecord("t", "after-failover", json.RawMessage(`{"n":2}`))
		return err == nil
	})
	if _, err := os.Stat(filepath.Join(cfg.dir, "replica.state")); !os.IsNotExist(err) {
		t.Fatalf("replica marker still present after promotion: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.dir, promoteMark)); err != nil {
		t.Fatalf("promote marker missing: %v", err)
	}
	// 数据必须还在：提升不是重新开库。
	if _, _, err := replica.GetRecord("t", "k1"); err != nil {
		t.Fatalf("promoted node lost the replicated data: %v", err)
	}
}

// 主库空闲（很久没写）时也必须能接班。
//
// 这是演练里真踩到的坑：RPO 闸门原本问「最后一条记录应用了多久」，
// 主库一安静，从库的答案就一路变老，主库这时死掉反而被判「数据太旧」拒绝提升——
// 一条写都没丢，却被自己的判据锁死。闸门改成「是否追平主库水位 + 最近一次同步距今多久」。
func TestAutoPromoteWorksWhenPrimaryWasIdle(t *testing.T) {
	primary, srv, replica, rdir := setupPair(t)
	wit := httptest.NewServer(witness.New("wtok", "").Handler())
	defer wit.Close()

	cfg := failoverCfg{
		dir: rdir, upstream: srv.URL, witnessURL: wit.URL, witnessToken: "wtok",
		holder: "node-b", ttl: 2 * time.Second, after: 500 * time.Millisecond, maxDataLoss: 4 * time.Second,
	}
	var watch = &replWatch{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	replCtx, cancelRepl := context.WithCancel(ctx)
	go func() { _ = runReplica(replCtx, replica, srv.URL, "tok", "r1", 50*time.Millisecond, watch) }()

	if _, err := primary.PutRecord("t", "k1", json.RawMessage(`{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { _, _, err := replica.GetRecord("t", "k1"); return err == nil })

	// 关键：让主库完全安静，超过 maxDataLoss 的时长。
	time.Sleep(6 * time.Second)
	if _, _, err := replica.GetRecord("t", "k1"); err != nil {
		t.Fatalf("replica lost the replicated row while idle: %v", err)
	}

	go runFailover(ctx, replica, watch, cfg, cancelRepl)
	srv.Close()

	waitFor(t, 15*time.Second, func() bool {
		_, err := replica.PutRecord("t", "after-idle-failover", json.RawMessage(`{"n":2}`))
		return err == nil
	})
	if _, _, err := replica.GetRecord("t", "k1"); err != nil {
		t.Fatalf("promoted node lost the replicated data: %v", err)
	}
}

// 数据不新鲜时不许提升：主库死之前可能有没来得及复制的写，提升等于永久丢它们。
func TestAutoPromoteRefusesStaleData(t *testing.T) {
	_, srv, replica, rdir := setupPair(t)
	wit := httptest.NewServer(witness.New("wtok", "").Handler())
	defer wit.Close()

	cfg := failoverCfg{
		dir: rdir, upstream: srv.URL, witnessURL: wit.URL, witnessToken: "wtok",
		holder: "node-b", ttl: 3 * time.Second, after: 300 * time.Millisecond, maxDataLoss: 50 * time.Millisecond,
	}
	watch := &replWatch{} // 从未成功同步过 → 永远不新鲜
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runFailover(ctx, replica, watch, cfg, func() {})
	srv.Close()

	time.Sleep(2 * time.Second)
	if _, err := replica.PutRecord("t", "x", json.RawMessage(`{}`)); !errors.Is(err, arc.ErrReadOnlyReplica) {
		t.Fatalf("stale replica promoted itself: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.dir, promoteMark)); !os.IsNotExist(err) {
		t.Fatal("promote marker written despite stale data")
	}
}

// 租约在别人手里时不许提升：那说明已经有人是主库了（真正的双主就这么产生的）。
func TestAutoPromoteRefusesWhenLeaseHeld(t *testing.T) {
	_, srv, replica, rdir := setupPair(t)
	lease := witness.New("wtok", "")
	if _, ok, _, _ := lease.Acquire("someone-else", 10*time.Second); !ok {
		t.Fatal("setup: could not seed the lease")
	}
	wit := httptest.NewServer(lease.Handler())
	defer wit.Close()

	cfg := failoverCfg{
		dir: rdir, upstream: srv.URL, witnessURL: wit.URL, witnessToken: "wtok",
		holder: "node-b", ttl: 3 * time.Second, after: 200 * time.Millisecond, maxDataLoss: 10 * time.Second,
	}
	watch := &replWatch{}
	watch.applied()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runFailover(ctx, replica, watch, cfg, func() {})
	srv.Close()

	time.Sleep(1500 * time.Millisecond)
	if _, err := replica.PutRecord("t", "x", json.RawMessage(`{}`)); !errors.Is(err, arc.ErrReadOnlyReplica) {
		t.Fatalf("promoted while another node held the lease: %v", err)
	}
}

// 主库丢租约必须停写：这是 fencing，也是「不会有两个主库」的另一半。
func TestKeeperStepsDownWhenLeaseCannotBeRenewed(t *testing.T) {
	lease := witness.New("wtok", "")
	wit := httptest.NewServer(lease.Handler())
	k := &witness.Keeper{
		C:    &witness.Client{Base: wit.URL, Token: "wtok", Holder: "node-a", TTL: 2 * time.Second},
		Logf: t.Logf,
	}
	lost := make(chan error, 1)
	k.OnLost = func(err error) { lost <- err }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := k.AcquireInitial(); err != nil {
		t.Fatal(err)
	}
	go k.Run(ctx)

	// 仲裁者消失 → 续不上租 → TTL 到点必须停。
	wit.Close()
	select {
	case <-lost:
	case <-time.After(6 * time.Second):
		t.Fatal("keeper never reported a lost lease: a primary that cannot renew would keep writing (split brain)")
	}
	if !k.Lost() {
		t.Fatal("Lost() = false after OnLost")
	}
}

// ---- helpers ----

func setupPair(t *testing.T) (*engine.Engine, *httptest.Server, *engine.Engine, string) {
	t.Helper()
	primary, err := engine.Open(engine.Options{Dir: t.TempDir(), MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = primary.Close() })
	for i := 0; i < 5; i++ {
		if _, err := primary.PutRecord("t", fmt.Sprintf("seed%d", i), json.RawMessage(`{"n":0}`)); err != nil {
			t.Fatal(err)
		}
	}
	slots, err := repl.Open(filepath.Join(t.TempDir(), "slots.json"), 1, time.Second, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api2.New(primary).WithReplication("tok", slots).Routes())

	dir := t.TempDir()
	snap := filepath.Join(t.TempDir(), "snap")
	if _, err := primary.SnapshotTo(snap); err != nil {
		t.Fatal(err)
	}
	if _, err := arc.RestoreFrom(snap, dir); err != nil {
		t.Fatal(err)
	}
	replica, err := engine.Open(engine.Options{Dir: dir, MemtableSize: 1 << 16, ReadOnlyReplica: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replica.Close() })
	// 真实启动路径会写这个标记；自动提升必须把它清掉。
	if err := os.WriteFile(filepath.Join(dir, "replica.state"), []byte(`{"id":"r1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return primary, srv, replica, dir
}

// cancelReplicaOnly 等在跑 runReplica 的 goroutine 收尾（它会因为 ctx 取消而返回 nil）。
