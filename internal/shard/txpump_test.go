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
