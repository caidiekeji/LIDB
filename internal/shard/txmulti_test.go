package shard

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// 同一分片内的跨表事务必须原子提交；跨分片必须明确拒绝（而不是逐片提交）。
func TestBatchMultiSingleShardAtomic(t *testing.T) {
	s := openTest(t, t.TempDir(), 4)
	defer s.Close()

	// 固定表 ta 的一条记录，再找一条落在同一个分片的表 tb 记录。
	a := "x-000"
	target := s.shardIndex("ta", a)
	b := ""
	for i := 0; i < 5000 && b == ""; i++ {
		id := fmt.Sprintf("x-%03d", i)
		if s.shardIndex("tb", id) == target {
			b = id
		}
	}
	if b == "" {
		t.Skip("找不到同分片的两个 id")
	}
	if _, err := s.BatchMulti([]engine.TableOp{
		{Table: "ta", Op: engine.Op{ID: a, Doc: json.RawMessage(`{"n":1}`)}, Expect: -1},
		{Table: "tb", Op: engine.Op{ID: b, Doc: json.RawMessage(`{"n":2}`)}, Expect: -1},
	}, "", 0); err != nil {
		t.Fatalf("同分片跨表事务应成功: %v", err)
	}
	if _, _, err := s.GetRecord("ta", a); err != nil {
		t.Fatalf("ta/%s 未写入: %v", a, err)
	}
	if _, _, err := s.GetRecord("tb", b); err != nil {
		t.Fatalf("tb/%s 未写入: %v", b, err)
	}
}

func TestBatchMultiCrossShardRejected(t *testing.T) {
	s := openTest(t, t.TempDir(), 4)
	defer s.Close()

	var a, b string
	for i := 0; i < 500 && b == ""; i++ {
		id := fmt.Sprintf("y-%03d", i)
		if a == "" {
			a = id
			continue
		}
		if s.shardIndex("t", id) != s.shardIndex("t", a) {
			b = id
		}
	}
	if b == "" {
		t.Fatal("找不到跨分片的两个 id")
	}
	_, err := s.BatchMulti([]engine.TableOp{
		{Table: "t", Op: engine.Op{ID: a, Doc: json.RawMessage(`{"n":1}`)}, Expect: -1},
		{Table: "t", Op: engine.Op{ID: b, Doc: json.RawMessage(`{"n":2}`)}, Expect: -1},
	}, "", 0)
	if !errors.Is(err, ErrCrossShardTx) {
		t.Fatalf("跨分片事务必须被拒绝，实际 %v", err)
	}
	// 拒绝就意味着一条都没写。
	for _, id := range []string{a, b} {
		if _, _, err := s.GetRecord("t", id); err == nil {
			t.Fatalf("%s 不该被写入", id)
		}
	}
}
