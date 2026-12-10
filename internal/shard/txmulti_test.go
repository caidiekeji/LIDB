package shard

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/arc"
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

// 预提交阶段：只要有一片会被拒绝，整笔跨片事务一条都不写。
//
// 这是补 2PC 之前做不到的——那时第一片已经落盘、第二片才报「记录不存在」，
// 调用方拿到错误、库里却多了半笔数据。断言的正是「错误 + 零落盘」同时成立。
func TestCrossShardPrepareAbortsBeforeAnyWrite(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, 4)

	var a, b string
	for i := 0; i < 200 && b == ""; i++ {
		id := fmt.Sprintf("p-%03d", i)
		if a == "" {
			a = id
			continue
		}
		if s.shardIndex("t", id) != s.shardIndex("t", a) {
			b = id
		}
	}
	if b == "" {
		t.Fatal("找不到落在不同分片的两个 id")
	}

	// 第二片的 op 是「删除一条不存在的记录」：这是预提交一定能判出来的错误。
	_, err := s.Batch("t", []engine.Op{
		{ID: a, Doc: json.RawMessage(`{"n":1}`)},
		{ID: b, Del: true},
	}, nil, "prep-abort-1", 0)
	if err == nil {
		t.Fatal("删除不存在的记录应让整笔失败")
	}
	if !strings.Contains(err.Error(), "prepare phase") {
		t.Fatalf("错误应说明是预提交阶段拒的: %v", err)
	}
	// 关键断言：a 那条也不能写进去。
	if _, _, gerr := s.GetRecord("t", a); !errors.Is(gerr, arc.ErrNotFound) {
		t.Fatalf("预提交失败后 a 不该被写入: %v", gerr)
	}
	// 也不该留下协调记录（否则重启后会把它前滚，半笔数据就真的写进去了）。
	if kv, _ := s.engines[0].InternalScan(txPrefix, 100); len(kv) != 0 {
		t.Fatalf("预提交失败不该留协调记录, 得到 %d 条", len(kv))
	}

	// 同一 token 在修正后重试应当成功（失败的预提交不能把 token 用掉）。
	if _, err := s.Batch("t", []engine.Op{
		{ID: a, Doc: json.RawMessage(`{"n":1}`)},
		{ID: b, Doc: json.RawMessage(`{"n":2}`)},
	}, nil, "prep-abort-1", 0); err != nil {
		t.Fatalf("修正后重试应成功: %v", err)
	}
	for _, id := range []string{a, b} {
		if _, _, gerr := s.GetRecord("t", id); gerr != nil {
			t.Fatalf("%s 未写入: %v", id, gerr)
		}
	}
}

// 文档不是 JSON 对象（比如顶层是数组）时，预提交也要拦住。
func TestCrossShardPrepareRejectsNonObjectDoc(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, 4)
	var a, b string
	for i := 0; i < 200 && b == ""; i++ {
		id := fmt.Sprintf("q-%03d", i)
		if a == "" {
			a = id
			continue
		}
		if s.shardIndex("t", id) != s.shardIndex("t", a) {
			b = id
		}
	}
	_, err := s.Batch("t", []engine.Op{
		{ID: a, Doc: json.RawMessage(`{"n":1}`)},
		{ID: b, Doc: json.RawMessage(`[1,2,3]`)},
	}, nil, "prep-obj-1", 0)
	if err == nil {
		t.Fatal("顶层是数组的 doc 应被拒")
	}
	if _, _, gerr := s.GetRecord("t", a); !errors.Is(gerr, arc.ErrNotFound) {
		t.Fatalf("预提交失败后 a 不该被写入: %v", gerr)
	}
}
