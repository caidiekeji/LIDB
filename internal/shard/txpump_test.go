package shard

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// 跨分片批写必须带幂等 token：没有它，一次超时重试就是两份数据。
func TestCrossShardRequiresIdempotencyToken(t *testing.T) {
	s := openTest(t, t.TempDir(), 2)
	defer s.Close()
	var ops []engine.Op
	for i := 0; i < 50 && len(ops) < 2; i++ {
		id := fmt.Sprintf("k-%03d", i)
		if len(ops) == 0 || s.shardIndex("t", id) != s.shardIndex("t", ops[0].ID) {
			ops = append(ops, engine.Op{ID: id, Doc: json.RawMessage(`{"n":1}`)})
		}
	}
	if len(ops) != 2 {
		t.Fatal("找不到落在不同分片的两个 id")
	}
	if _, err := s.Batch("t", ops, nil, "", 0); !errors.Is(err, engine.ErrInvalid) {
		t.Fatalf("无 token 的跨片批写应被拒绝，实际 %v", err)
	}
	// 带上 token 就能成功——拒绝的是「没有幂等键」，不是跨片本身。
	if _, err := s.Batch("t", ops, nil, "tok-1", 0); err != nil {
		t.Fatalf("带 token 的跨片批写应成功: %v", err)
	}
}

// 有未补完的跨片事务时，读必须被挡住并明确报错，而不是返回半个事务。
func TestTxPendingBlocksReads(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, 2)
	defer s.Close()

	old := txWaitLimit
	txWaitLimit = 50 * time.Millisecond
	defer func() { txWaitLimit = old }()

	rec := txRecord{ID: "pending-1", Table: "t", Groups: []txGroup{
		{Shard: s.shardIndex("t", "r-1"), Ops: []engine.Op{{ID: "r-1", Doc: json.RawMessage(`{"n":1}`)}}},
		{Shard: s.shardIndex("t", "r-2"), Ops: []engine.Op{{ID: "r-2", Doc: json.RawMessage(`{"n":2}`)}}},
	}}
	raw, _ := json.Marshal(rec)
	if _, err := s.engines[0].InternalPut(txKey(rec.ID), raw); err != nil {
		t.Fatal(err)
	}
	s.setPending(1)

	if _, _, err := s.GetRecord("t", "r-1"); !errors.Is(err, ErrTxPending) {
		t.Fatalf("pending 期间读应报 ErrTxPending，实际 %v", err)
	}
	if _, err := s.ListRecords("t", "", 10); !errors.Is(err, ErrTxPending) {
		t.Fatalf("pending 期间列表读也应报错，实际 %v", err)
	}
	if err := s.Ready(); !errors.Is(err, ErrTxPending) {
		t.Fatalf("ready 应报告 tx pending，实际 %v", err)
	}

	// 补完之后读立刻恢复，两片的数据都完整。
	if _, err := s.drainTx(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if n := s.TxPending(); n != 0 {
		t.Fatalf("补完后 pending 应为 0，实际 %d", n)
	}
	for _, id := range []string{"r-1", "r-2"} {
		if _, _, err := s.GetRecord("t", id); err != nil {
			t.Fatalf("补完后 %s 应可读: %v", id, err)
		}
	}
}

// 运行期的补偿不依赖重启：置 pending 后不重启、不手动调用，只靠后台 pump 补完。
func TestTxPumpReplaysWithoutRestart(t *testing.T) {
	s := openTest(t, t.TempDir(), 2)
	defer s.Close()

	rec := txRecord{ID: "pump-1", Table: "t", Groups: []txGroup{
		{Shard: s.shardIndex("t", "p-1"), Ops: []engine.Op{{ID: "p-1", Doc: json.RawMessage(`{"n":1}`)}}},
		{Shard: s.shardIndex("t", "p-2"), Ops: []engine.Op{{ID: "p-2", Doc: json.RawMessage(`{"n":2}`)}}},
	}}
	raw, _ := json.Marshal(rec)
	if _, err := s.engines[0].InternalPut(txKey(rec.ID), raw); err != nil {
		t.Fatal(err)
	}
	s.setPending(1)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s.TxPending() == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := s.TxPending(); n != 0 {
		t.Fatalf("后台补偿没有完成，pending=%d", n)
	}
	for _, id := range []string{"p-1", "p-2"} {
		if _, _, err := s.GetRecord("t", id); err != nil {
			t.Fatalf("补偿后 %s 应可读: %v", id, err)
		}
	}
	if kv, err := s.engines[0].InternalScan(txPrefix, 10); err != nil || len(kv) != 0 {
		t.Fatalf("协调记录应已清理: n=%d err=%v", len(kv), err)
	}
}

// 协调记录里不能存分片号：Reshard 之后按旧编号重放会把数据写进「读路径不会
// 去查」的分片——pending 清零、/v2/ready 变绿，但 GetRecord 查不到。
func TestTxReplayFollowsCurrentRoutingAfterReshard(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, 2)
	defer s.Close()

	// 找一个在 2 片与 3 片布局下路由结果不同的 id。
	id := ""
	for i := 0; i < 500 && id == ""; i++ {
		cand := fmt.Sprintf("move-%03d", i)
		if shardIndexFor(2, "t", cand) != shardIndexFor(3, "t", cand) {
			id = cand
		}
	}
	if id == "" {
		t.Fatal("找不到路由会变的 id（用例前提）")
	}
	oldShard := shardIndexFor(2, "t", id)

	// 一条「旧布局」下写下的协调记录：只补写这一条，正文还没落盘。
	rec := txRecord{ID: "rec-move", Table: "t", Token: "tok-move", Groups: []txGroup{
		{Shard: oldShard, Ops: []engine.Op{{ID: id, Doc: json.RawMessage(`{"v":"moved"}`)}}},
	}}

	// 先改分片数（此时没有 pending，允许），再重放。
	if _, err := s.Reshard(3); err != nil {
		t.Fatalf("reshard: %v", err)
	}
	if len(s.engines) != 3 {
		t.Fatalf("分片数 = %d，期望 3", len(s.engines))
	}
	if _, _, err := s.applyTxRecord(rec); err != nil {
		t.Fatalf("重放: %v", err)
	}

	v, _, err := s.GetRecord("t", id)
	if err != nil {
		t.Fatalf("重放后 GetRecord 查不到（写进了旧分片）: %v", err)
	}
	if string(v) != `{"v":"moved"}` {
		t.Fatalf("读到 %s", v)
	}
	// 再钉一次落点：必须在新布局下该去的那个分片里。
	if got, _, err := s.engines[shardIndexFor(3, "t", id)].GetRecord("t", id); err != nil {
		t.Fatalf("数据不在新路由算出的分片上: %v", err)
	} else if string(got) != `{"v":"moved"}` {
		t.Fatalf("新路由分片上的值 = %s", got)
	}
}

// 有未补完的跨片事务时不许改分片数：一半老布局、一半新布局写出来的库无法自证正确。
func TestReshardRefusesWhileTxPending(t *testing.T) {
	s := openTest(t, t.TempDir(), 2)
	defer s.Close()
	s.setPending(1)
	defer s.setPending(0)
	if _, err := s.Reshard(3); !errors.Is(err, engine.ErrConflict) {
		t.Fatalf("pending>0 时 Reshard 应报 ErrConflict，实际 %v", err)
	}
	if len(s.engines) != 2 {
		t.Fatalf("被拒绝的分片数不该变，实际 %d", len(s.engines))
	}
}
