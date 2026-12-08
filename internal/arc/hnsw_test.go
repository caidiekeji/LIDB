package arc

import (
	"fmt"
	"math"
	"math/rand"
	"testing"
)

func randVec(r *rand.Rand, dim int) []float32 {
	v := make([]float32, dim)
	for i := range v {
		v[i] = float32(r.NormFloat64())
	}
	return v
}

func bruteKNN(base [][]float32, q []float32, k int) []int32 {
	type pair struct {
		id int32
		d  float32
	}
	ps := make([]pair, len(base))
	for i, v := range base {
		ps[i] = pair{id: int32(i), d: l2(q, v)}
	}
	for i := 1; i < len(ps); i++ {
		for j := i; j > 0 && ps[j].d < ps[j-1].d; j-- {
			ps[j], ps[j-1] = ps[j-1], ps[j]
		}
	}
	out := make([]int32, 0, k)
	for i := 0; i < k && i < len(ps); i++ {
		out = append(out, ps[i].id)
	}
	return out
}

// TestHNSWRecall 用暴力检索做基准，检验召回率与排序正确性。
func TestHNSWRecall(t *testing.T) {
	r := rand.New(rand.NewSource(42))
	const dim, n = 32, 2000
	base := make([][]float32, n)
	for i := range base {
		base[i] = randVec(r, dim)
	}
	h, err := NewHNSW(HNSWOptions{Dim: dim, M: 16, EfConstruction: 200, Seed: 7})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range base {
		if _, err := h.Insert(v); err != nil {
			t.Fatal(err)
		}
	}
	if h.Len() != n {
		t.Fatalf("len = %d, want %d", h.Len(), n)
	}

	const queries, k = 100, 10
	var hit, total int
	for qi := 0; qi < queries; qi++ {
		q := randVec(r, dim)
		ids, ds, err := h.Search(q, k, 64)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != k {
			t.Fatalf("got %d results, want %d", len(ids), k)
		}
		for i := 1; i < len(ds); i++ {
			if ds[i] < ds[i-1] {
				t.Fatalf("results not sorted by distance")
			}
		}
		want := bruteKNN(base, q, k)
		wantSet := make(map[int32]bool, k)
		for _, id := range want {
			wantSet[id] = true
		}
		for _, id := range ids {
			if wantSet[id] {
				hit++
			}
		}
		total += k
	}
	recall := float64(hit) / float64(total)
	t.Logf("recall@%d = %.4f (n=%d, dim=%d)", k, recall, n, dim)
	if recall < 0.9 {
		t.Fatalf("recall too low: %.4f", recall)
	}
}

// TestHNSWDeleteRebuild 验证墓碑过滤与超阈值重建后的检索一致性。
func TestHNSWDeleteRebuild(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	const dim, n = 16, 600
	base := make([][]float32, n)
	h, _ := NewHNSW(HNSWOptions{Dim: dim, M: 12, EfConstruction: 100, Seed: 3})
	for i := range base {
		base[i] = randVec(r, dim)
		if _, err := h.Insert(base[i]); err != nil {
			t.Fatal(err)
		}
	}
	// 删掉一半节点，触发重建。
	for i := 0; i < n; i += 2 {
		if err := h.Delete(int32(i)); err != nil {
			t.Fatal(err)
		}
	}
	if h.Len() != n/2 {
		t.Fatalf("len after delete = %d, want %d", h.Len(), n/2)
	}
	for qi := 0; qi < 20; qi++ {
		ids, _, err := h.Search(base[1], 5, 64)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if id%2 == 0 {
				t.Fatalf("deleted node %d returned", id)
			}
		}
	}
}

// TestHNSWSaveLoad 验证索引落盘与重载后的检索结果一致。
func TestHNSWSaveLoad(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	const dim, n = 24, 500
	base := make([][]float32, n)
	h, _ := NewHNSW(HNSWOptions{Dim: dim, M: 12, EfConstruction: 100, Seed: 9})
	for i := range base {
		base[i] = randVec(r, dim)
		if _, err := h.Insert(base[i]); err != nil {
			t.Fatal(err)
		}
	}
	q := randVec(r, dim)
	ids1, _, err := h.Search(q, 8, 64)
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/index.hnsw"
	if err := h.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	h2, err := LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if h2.Len() != n {
		t.Fatalf("loaded len = %d, want %d", h2.Len(), n)
	}
	ids2, ds2, err := h2.Search(q, 8, 64)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids1) != len(ids2) {
		t.Fatalf("result size mismatch: %d vs %d", len(ids1), len(ids2))
	}
	for i := range ids1 {
		if ids1[i] != ids2[i] {
			t.Fatalf("result[%d] mismatch: %d vs %d", i, ids1[i], ids2[i])
		}
	}
	// 距离值必须与原始数据吻合，防止向量写入错位。
	for i, id := range ids2 {
		if math.Abs(float64(ds2[i]-l2(q, base[id]))) > 1e-4 {
			t.Fatalf("distance mismatch for node %d", id)
		}
	}
	_ = fmt.Sprintf("ok")
}
