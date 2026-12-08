package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sync"
	"testing"

	"github.com/caidiekeji/LIDB/internal/arc"
)

func openEngine(t *testing.T, dir string) *Engine {
	t.Helper()
	e, err := Open(Options{Dir: dir, MemtableSize: 4096, L0Trigger: 2, LevelSize: []int64{32 << 10, 128 << 10, 512 << 10}})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func TestRecordCRUD(t *testing.T) {
	e := openEngine(t, t.TempDir())
	doc := json.RawMessage(`{"title":"vector db","tag":"rag"}`)
	if _, err := e.PutRecord("docs", "a1", doc); err != nil {
		t.Fatal(err)
	}
	got, _, err := e.GetRecord("docs", "a1")
	if err != nil || string(got) != string(doc) {
		t.Fatalf("get = %s, %v", got, err)
	}
	if _, err := e.PutRecord("docs", "a2", json.RawMessage(`{"title":"lsm"}`)); err != nil {
		t.Fatal(err)
	}
	list, err := e.ListRecords("docs", "", 0)
	if err != nil || len(list) != 2 || list[0].ID != "a1" {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if _, err := e.DeleteRecord("docs", "a1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.GetRecord("docs", "a1"); !errors.Is(err, arc.ErrNotFound) {
		t.Fatalf("deleted record still readable: %v", err)
	}
	if _, err := e.PutRecord("docs", "bad|id", doc); !errors.Is(err, ErrInvalid) {
		t.Fatalf("pipe in id should be rejected, got %v", err)
	}
	if _, err := e.PutRecord("docs", "x", json.RawMessage(`{bad`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid json should be rejected, got %v", err)
	}
}

func TestVectorSearch(t *testing.T) {
	e := openEngine(t, t.TempDir())
	const dim, n = 24, 800
	if err := e.CreateCollection("chunks", dim, "cosine", Options{}); err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(7))
	base := make([][]float32, n)
	for i := 0; i < n; i++ {
		v := make([]float32, dim)
		for j := range v {
			v[j] = float32(r.NormFloat64())
		}
		base[i] = v
		meta, _ := json.Marshal(map[string]string{"source": fmt.Sprintf("doc-%d", i)})
		if _, err := e.UpsertVector("chunks", fmt.Sprintf("c%04d", i), v, meta); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.Collections(); len(got) != 1 || got[0].Count != n {
		t.Fatalf("collections = %+v", got)
	}

	// 用同一条向量检索：必须把自己排在第一位。
	hits, err := e.SearchVectors("chunks", base[42], 5, 64)
	if err != nil || len(hits) == 0 {
		t.Fatalf("search: %v", err)
	}
	if hits[0].ID != "c0042" {
		t.Fatalf("top1 = %s, want c0042", hits[0].ID)
	}
	if len(hits[0].Metadata) == 0 {
		t.Fatalf("metadata lost")
	}
	// 召回率：cosine 下用点积等价比较。
	q := base[7]
	hits, _ = e.SearchVectors("chunks", q, 10, 64)
	hit := 0
	for _, h := range hits {
		for _, want := range topK(base, q, 10) {
			if h.ID == fmt.Sprintf("c%04d", want) {
				hit++
			}
		}
	}
	if hit < 9 {
		t.Fatalf("recall@10 = %d/10", hit)
	}

	// 删除后不能再被召回。
	if err := e.DeleteVector("chunks", "c0042"); err != nil {
		t.Fatal(err)
	}
	hits, _ = e.SearchVectors("chunks", base[42], 3, 64)
	for _, h := range hits {
		if h.ID == "c0042" {
			t.Fatalf("deleted vector returned")
		}
	}
	if _, err := e.UpsertVector("chunks", "bad", make([]float32, dim+1), nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("dim mismatch should be rejected, got %v", err)
	}
}

// cos 计算余弦相似度：排序基准必须与集合声明的 metric 一致，
// 直接用点积会在向量模长不等时得出不同的名次。
func cos(a, b []float32) float64 {
	var ab, na, nb float64
	for i := range a {
		ab += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return ab / math.Sqrt(na*nb)
}

func topK(base [][]float32, q []float32, k int) []int {
	idx := make([]int, len(base))
	for i := range idx {
		idx[i] = i
	}
	for i := 1; i < len(idx); i++ {
		for j := i; j > 0 && cos(base[idx[j]], q) > cos(base[idx[j-1]], q); j-- {
			idx[j], idx[j-1] = idx[j-1], idx[j]
		}
	}
	return idx[:k]
}

// TestReopenKeepsVectors 验证重启后记录与索引都还在（索引可用或自动重建）。
func TestReopenKeepsVectors(t *testing.T) {
	dir := t.TempDir()
	e := openEngine(t, dir)
	if err := e.CreateCollection("c", 8, "l2", Options{}); err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(3))
	for i := 0; i < 200; i++ {
		v := make([]float32, 8)
		for j := range v {
			v[j] = float32(r.NormFloat64())
		}
		if _, err := e.UpsertVector("c", fmt.Sprintf("v%03d", i), v, nil); err != nil {
			t.Fatal(err)
		}
	}
	target := []float32{1, 2, 3, 4, 5, 6, 7, 8}
	if _, err := e.UpsertVector("c", "target", target, json.RawMessage(`{"k":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e2, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer e2.Close()
	hits, err := e2.SearchVectors("c", target, 3, 64)
	if err != nil || len(hits) == 0 || hits[0].ID != "target" {
		t.Fatalf("after reopen hits = %+v, %v", hits, err)
	}
	if _, _, err := e2.GetRecord("c", "target"); err == nil {
		t.Fatalf("vectors should not leak into record namespace")
	}
}

// TestConcurrentVectors 并发写入 + 检索，检验索引与 id 映射的一致性。
func TestConcurrentVectors(t *testing.T) {
	e := openEngine(t, t.TempDir())
	if err := e.CreateCollection("c", 16, "l2", Options{}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(w)))
			for i := 0; i < 100; i++ {
				v := make([]float32, 16)
				for j := range v {
					v[j] = float32(r.NormFloat64())
				}
				if _, err := e.UpsertVector("c", fmt.Sprintf("w%d-%03d", w, i), v, nil); err != nil {
					t.Errorf("upsert: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		q := make([]float32, 16)
		for i := 0; i < 200; i++ {
			if _, err := e.SearchVectors("c", q, 5, 64); err != nil {
				t.Errorf("search: %v", err)
				return
			}
		}
	}()
	wg.Wait()
	if got := e.Collections()[0].Count; got != 400 {
		t.Fatalf("count = %d, want 400", got)
	}
}

// TestSecondaryIndex 验证等值索引的建立、更新与删除。
func TestSecondaryIndex(t *testing.T) {
	e := openEngine(t, t.TempDir())
	save := func(id, doc string) {
		t.Helper()
		if _, err := e.PutRecord("docs", id, json.RawMessage(doc)); err != nil {
			t.Fatal(err)
		}
	}
	save("a1", `{"tag":"rag","n":3,"ok":true}`)
	save("a2", `{"tag":"rag","n":4}`)
	save("a3", `{"tag":"web","nested":{"tag":"rag"}}`)

	got, err := e.QueryByField("docs", "tag", "rag", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("tag=rag 命中 %d 条，期望 2（嵌套对象不应建索引）", len(got))
	}
	if got, _ := e.QueryByField("docs", "n", "3", 10); len(got) != 1 || got[0].ID != "a1" {
		t.Fatalf("n=3 = %+v", got)
	}
	if got, _ := e.QueryByField("docs", "ok", "true", 10); len(got) != 1 {
		t.Fatalf("ok=true = %+v", got)
	}

	// 改值：旧索引必须失效
	save("a1", `{"tag":"web","n":3}`)
	if got, _ := e.QueryByField("docs", "tag", "rag", 10); len(got) != 1 || got[0].ID != "a2" {
		t.Fatalf("更新后 tag=rag = %+v", got)
	}
	// 删除记录：索引一并清掉
	if _, err := e.DeleteRecord("docs", "a2"); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.QueryByField("docs", "tag", "rag", 10); len(got) != 0 {
		t.Fatalf("删除后 tag=rag 仍有 %d 条", len(got))
	}
	// 重建索引后结果一致
	if n, err := e.ReindexTable("docs"); err != nil || n != 2 {
		t.Fatalf("reindex = %d, %v", n, err)
	}
	if got, _ := e.QueryByField("docs", "tag", "web", 10); len(got) != 2 {
		t.Fatalf("重建后 tag=web = %+v", got)
	}
}
