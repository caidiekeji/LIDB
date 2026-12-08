package engine

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// 段式向量索引在引擎层的行为：多段写入、跨段检索、删除、压缩、重启。
func TestVectorSegmentsInEngine(t *testing.T) {
	dir := t.TempDir()
	// SegSize 给得很小，强制写满多段。
	e, err := Open(Options{Dir: dir, MemtableSize: 1 << 16, VecSegSize: 25})
	if err != nil {
		t.Fatal(err)
	}
	rnd := rand.New(rand.NewSource(4))
	const dim = 8
	vecs := make([][]float32, 120)
	for i := range vecs {
		v := make([]float32, dim)
		var s float32
		for j := range v {
			v[j] = float32(rnd.NormFloat64())
			s += v[j] * v[j]
		}
		n := float32(math.Sqrt(float64(s)))
		for j := range v {
			v[j] /= n
		}
		vecs[i] = v
	}
	if err := e.CreateCollection("c", dim, "cosine", Options{VecSegSize: 25}); err != nil {
		t.Fatal(err)
	}
	for i, v := range vecs {
		if _, err := e.UpsertVector("c", fmt.Sprintf("v%03d", i), v, json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	cols := e.Collections()
	if len(cols) != 1 || cols[0].Count != 120 {
		t.Fatalf("集合计数不对: %+v", cols)
	}
	if cols[0].Segments < 3 {
		t.Fatalf("段数 %d，期望至少 3（SegSize=25）", cols[0].Segments)
	}
	// 跨段检索：查询第 100 条自己的向量，最近的必须是自己
	hits, err := e.SearchVectors("c", vecs[100], 3, 64)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 3 || hits[0].ID != "v100" {
		t.Fatalf("跨段检索结果不对: %+v", hits)
	}
	// 删除一个封盘段里的向量
	if err := e.DeleteVector("c", "v010"); err != nil {
		t.Fatal(err)
	}
	hits, err = e.SearchVectors("c", vecs[10], 5, 64)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.ID == "v010" {
			t.Fatal("已删除的向量仍被检索到")
		}
	}
	// 压缩：墓碑清零，活数据 119
	n, err := e.CompactVectors("c")
	if err != nil {
		t.Fatal(err)
	}
	if n != 119 {
		t.Fatalf("压缩后活条目 %d", n)
	}
	st, err := e.VectorStats("c")
	if err != nil {
		t.Fatal(err)
	}
	if st.Debt != 0 || st.Live != 119 {
		t.Fatalf("压缩后统计不对: %+v", st)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	// 重启：段与 id 映射都要恢复，检索仍然正确
	e2, err := Open(Options{Dir: dir, MemtableSize: 1 << 16, VecSegSize: 25})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	hits, err = e2.SearchVectors("c", vecs[100], 2, 64)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ID != "v100" {
		t.Fatalf("重启后检索结果不对: %+v", hits)
	}
	if err := e2.DeleteVector("c", "v010"); err == nil {
		t.Fatal("重启后已删除的向量不应再存在")
	}
}

// 记录与索引的对齐：索引被人为删掉（目录丢失）时必须按记录重建，而不是报错或返回空。
func TestVectorIndexRebuildFromRecords(t *testing.T) {
	dir := t.TempDir()
	e, err := Open(Options{Dir: dir, MemtableSize: 1 << 16, VecSegSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.CreateCollection("c", 4, "l2", Options{}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		v := []float32{float32(i), 0, 0, 1}
		if _, err := e.UpsertVector("c", fmt.Sprintf("r%02d", i), v, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	// 删掉整个向量索引目录
	if err := os.RemoveAll(filepath.Join(dir, indexSubdir, "c.vec")); err != nil {
		t.Fatal(err)
	}
	e2, err := Open(Options{Dir: dir, MemtableSize: 1 << 16, VecSegSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	cols := e2.Collections()
	if len(cols) != 1 || cols[0].Count != 12 {
		t.Fatalf("重建后计数不对: %+v", cols)
	}
	hits, err := e2.SearchVectors("c", []float32{7, 0, 0, 1}, 1, 32)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "r07" {
		t.Fatalf("重建后检索不对: %+v", hits)
	}
}

// 编译期确认段式统计类型对外可用（api2 与 shard 都引用它）。
var _ = arc.VecStoreStats{}

// 崩溃重启不能让段无限累积：ids.json 落后（强杀时的典型状态）→ 丢弃段并按记录重建，
// 再正常重启两次，段数必须稳定。Windows 上 `sc stop` 是强杀，这条路径会被反复走到。
func TestVectorSegmentsDoNotAccumulateAfterCrash(t *testing.T) {
	dir := t.TempDir()
	segDir := filepath.Join(dir, indexSubdir, "c.vec")
	open := func() *Engine {
		e, err := Open(Options{Dir: dir, MemtableSize: 1 << 16, VecSegSize: 5})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	countSegs := func() int {
		f, _ := filepath.Glob(filepath.Join(segDir, "seg-*.vseg"))
		return len(f)
	}

	e := open()
	if err := e.CreateCollection("c", 4, "cosine", Options{}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		if _, err := e.UpsertVector("c", fmt.Sprintf("v%02d", i), []float32{float32(i), 1, 0, 0}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	base := countSegs()
	if base < 2 {
		t.Fatalf("应先有多个段，实际 %d", base)
	}

	// 模拟强杀：磁盘上的 ids.json 落后于段内容（这里直接清空）
	if err := os.WriteFile(filepath.Join(segDir, "ids.json"), []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 第一次重启：段被丢弃，按记录重建
	e2 := open()
	st, err := e2.VectorStats("c")
	if err != nil {
		t.Fatal(err)
	}
	if st.Live != 12 {
		t.Fatalf("重建后活条目 %d，期望 12", st.Live)
	}
	if st.Segments > base {
		t.Fatalf("重建后段数 %d 超过了原段数 %d（旧段没清掉）", st.Segments, base)
	}
	if err := e2.Close(); err != nil {
		t.Fatal(err)
	}
	afterRepair := countSegs()

	// 第二次、第三次重启：这次 ids.json 是新的，必须复用段、段数不再增长
	for i := 0; i < 2; i++ {
		e3 := open()
		st, err := e3.VectorStats("c")
		if err != nil {
			t.Fatal(err)
		}
		if st.Live != 12 {
			t.Fatalf("第 %d 次重启后活条目 %d", i+2, st.Live)
		}
		if err := e3.Close(); err != nil {
			t.Fatal(err)
		}
		if now := countSegs(); now != afterRepair {
			t.Fatalf("第 %d 次重启后段文件从 %d 变成 %d（说明在反复重建/累积）", i+2, afterRepair, now)
		}
	}
}
