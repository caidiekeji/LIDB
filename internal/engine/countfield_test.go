package engine

import (
	"encoding/json"
	"testing"
)

// CountField / FieldValueSet 是「覆盖索引式计数」的底座：
// 只扫记录键值、按字节取列，结果必须与逐行解码完全一致。
func TestCountFieldMatchesDecode(t *testing.T) {
	e, err := Open(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer e.Close()
	docs := []map[string]any{
		{"id": "a", "g": "x", "n": 1},
		{"id": "b", "g": "y", "n": 2},
		{"id": "c", "g": "x", "n": 3},
		{"id": "d", "g": nil, "n": 4},    // NULL 不计入 COUNT(g)
		{"id": "e", "n": 5},              // 列缺失也不计入
		{"id": "f", "g": "z", "paid": 9}, // 名字里含 "id" 的列不能被 "id" 误命中
	}
	for _, d := range docs {
		b, _ := json.Marshal(d)
		if _, err := e.PutRecord("cf", d["id"].(string), b); err != nil {
			t.Fatalf("put: %v", err)
		}
	}

	// 逐行解码的基准答案
	var want int64
	var wantSet = map[string]bool{}
	var recs []Record
	p, err := e.ListPage("cf", "", "", 100)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	recs = p.Records
	for _, r := range recs {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(r.Doc, &obj); err != nil {
			t.Fatal(err)
		}
		if raw, ok := obj["g"]; ok && string(raw) != "null" {
			want++
			var s string
			if json.Unmarshal(raw, &s) == nil {
				wantSet[s] = true
			}
		}
	}
	got, err := e.CountField("cf", "g", false)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("CountField = %d, want %d", got, want)
	}
	distinct, err := e.CountField("cf", "g", true)
	if err != nil {
		t.Fatal(err)
	}
	if int(distinct) != len(wantSet) {
		t.Fatalf("CountField distinct = %d, want %d", distinct, len(wantSet))
	}
	set, err := e.FieldValueSet("cf", "g")
	if err != nil {
		t.Fatal(err)
	}
	if len(set) != len(wantSet) {
		t.Fatalf("FieldValueSet = %d, want %d", len(set), len(wantSet))
	}

	// "id" 列在所有行上都存在（主键），不能被 "paid" 之类的名字串味
	if n, err := e.CountField("cf", "id", false); err != nil || n != int64(len(docs)) {
		t.Fatalf("CountField(id) = %d, %v", n, err)
	}
	if n, err := e.CountField("cf", "nosuch", false); err != nil || n != 0 {
		t.Fatalf("CountField(nosuch) = %d, %v", n, err)
	}
}

// 快照读：历史提交序号上必须看到当时的数据，而不是最新数据。
func TestSnapshotReadSeesOldVersion(t *testing.T) {
	e, err := Open(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer e.Close()
	if _, err := e.PutRecord("sn", "a", json.RawMessage(`{"id":"a","v":1}`)); err != nil {
		t.Fatal(err)
	}
	ts := e.SnapshotTs()
	if _, err := e.PutRecord("sn", "a", json.RawMessage(`{"id":"a","v":2}`)); err != nil {
		t.Fatal(err)
	}
	old, _, err := e.GetRecordAt("sn", "a", ts)
	if err != nil {
		t.Fatalf("get at %d: %v", ts, err)
	}
	if string(old) != `{"id":"a","v":1}` {
		t.Fatalf("old version = %s", old)
	}
	cur, _, err := e.GetRecord("sn", "a")
	if err != nil || string(cur) != `{"id":"a","v":2}` {
		t.Fatalf("latest = %s, %v", cur, err)
	}
	// 快照翻页也必须是旧版本
	p, err := e.ListPageAt("sn", "", "", 10, ts)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Records) != 1 || string(p.Records[0].Doc) != `{"id":"a","v":1}` {
		t.Fatalf("page at snapshot = %+v", p.Records)
	}
}
