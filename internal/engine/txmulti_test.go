package engine

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// 跨表原子：两张表的两条记录必须落在同一个提交序号上，要么都在、要么都不在。
func TestBatchMultiAtomicAcrossTables(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)

	res, err := e.BatchMulti([]TableOp{
		{Table: "orders", Op: Op{ID: "o1", Doc: json.RawMessage(`{"n":1}`)}},
		{Table: "items", Op: Op{ID: "i1", Doc: json.RawMessage(`{"n":2}`)}},
	}, "", 0)
	if err != nil {
		t.Fatalf("BatchMulti: %v", err)
	}
	if res.Applied != 2 {
		t.Fatalf("applied=%d want 2", res.Applied)
	}
	s := e.db.NewSnapshot()
	_, ts1, _ := s.GetVersioned(recKey("orders", "o1"))
	_, ts2, _ := s.GetVersioned(recKey("items", "i1"))
	if ts1 != res.Ts || ts2 != res.Ts {
		t.Fatalf("两张表的版本号不同: %d vs %d (want %d)", ts1, ts2, res.Ts)
	}
}

// 第二张表的前置条件不满足时，第一张表也不能生效——这是原来逐表提交时最典型的半个事务。
func TestBatchMultiRollsBackFirstTableOnConflict(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)

	if _, err := e.PutRecord("items", "i1", json.RawMessage(`{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	_, ts, err := e.GetRecord("items", "i1")
	if err != nil {
		t.Fatal(err)
	}

	// orders 无条件，items 期望一个错误版本 → 整笔必须失败且 orders 不能留下。
	_, err = e.BatchMulti([]TableOp{
		{Table: "orders", Op: Op{ID: "o1", Doc: json.RawMessage(`{"n":1}`)}, Expect: -1},
		{Table: "items", Op: Op{ID: "i1", Doc: json.RawMessage(`{"n":9}`)}, Expect: int64(ts) + 99},
	}, "", 0)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err=%v want ErrConflict", err)
	}
	if _, _, err := e.GetRecord("orders", "o1"); !errors.Is(err, arc.ErrNotFound) {
		t.Fatalf("冲突后 orders/o1 不该存在: %v", err)
	}
	if v, _, err := e.GetRecord("items", "i1"); err != nil || string(v) != `{"n":1}` {
		t.Fatalf("items/i1 不该被改: %q %v", v, err)
	}
}

// 索引也要跟着跨表事务一起改：读回来的行必须能按字段查到。
func TestBatchMultiKeepsIndexesConsistent(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if _, err := e.BatchMulti([]TableOp{
		{Table: "a", Op: Op{ID: "1", Doc: json.RawMessage(`{"s":"x","v":1}`)}, Expect: -1},
		{Table: "b", Op: Op{ID: "2", Doc: json.RawMessage(`{"s":"y","v":2}`)}, Expect: -1},
	}, "", 0); err != nil {
		t.Fatal(err)
	}
	rows, err := e.QueryByField("a", "s", "x", 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("表 a 的字段索引失效: %d %v", len(rows), err)
	}
	rows, err = e.QueryByField("b", "s", "y", 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("表 b 的字段索引失效: %d %v", len(rows), err)
	}
}
