package arc

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// randVecs 生成可复现的随机单位向量。
func randVecs(n, dim int, seed int64) [][]float32 {
	rnd := rand.New(rand.NewSource(seed))
	out := make([][]float32, n)
	for i := range out {
		v := make([]float32, dim)
		var s float32
		for j := range v {
			v[j] = float32(rnd.NormFloat64())
			s += v[j] * v[j]
		}
		norm := float32(math.Sqrt(float64(s)))
		for j := range v {
			v[j] /= norm
		}
		out[i] = v
	}
	return out
}

func bruteTopK(vecs [][]float32, q []float32, k int) []int {
	idx := make([]int, len(vecs))
	for i := range idx {
		idx[i] = i
	}
	dist := make([]float32, len(vecs))
	for i, v := range vecs {
		dist[i] = l2(q, v)
	}
	for i := 0; i < len(idx); i++ {
		for j := i + 1; j < len(idx); j++ {
			if dist[idx[j]] < dist[idx[i]] {
				idx[i], idx[j] = idx[j], idx[i]
			}
		}
	}
	return idx[:k]
}

// 段式检索的正确性：召回率要接近暴力检索（HNSW 是近似的，但小规模下应基本一致）。
func TestVecStoreSearchRecall(t *testing.T) {
	dim := 16
	vecs := randVecs(300, dim, 5)
	v, err := OpenVecStore(VecStoreOptions{Dir: t.TempDir(), Dim: dim, M: 8, EfConstruction: 64, SegSize: 80})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	for i, vec := range vecs {
		if err := v.Upsert(fmt.Sprintf("id-%03d", i), vec); err != nil {
			t.Fatal(err)
		}
	}
	if v.Segments() != 3 {
		t.Fatalf("段数 %d，期望 3", v.Segments())
	}
	if v.Count() != 300 {
		t.Fatalf("Count=%d", v.Count())
	}
	ok := 0
	total := 0
	for qi := 0; qi < 30; qi++ {
		q := vecs[qi*7%len(vecs)]
		ids, _, err := v.Search(q, 5, 64)
		if err != nil {
			t.Fatal(err)
		}
		want := bruteTopK(vecs, q, 5)
		found := map[string]bool{}
		for _, id := range ids {
			found[id] = true
		}
		for _, w := range want {
			total++
			if found[fmt.Sprintf("id-%03d", w)] {
				ok++
			}
		}
		if len(ids) != 5 {
			t.Fatalf("返回 %d 条", len(ids))
		}
	}
	recall := float64(ok) / float64(total)
	t.Logf("跨段召回率 %.3f", recall)
	if recall < 0.9 {
		t.Fatalf("召回率过低：%.3f", recall)
	}
}

// 重启后能读回：段文件 + ids.json。
func TestVecStoreReopen(t *testing.T) {
	dir := t.TempDir()
	dim := 8
	vecs := randVecs(120, dim, 9)
	opt := VecStoreOptions{Dir: dir, Dim: dim, M: 8, EfConstruction: 64, SegSize: 50}
	v, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	for i, vec := range vecs {
		if err := v.Upsert(fmt.Sprintf("id-%03d", i), vec); err != nil {
			t.Fatal(err)
		}
	}
	if !v.Delete("id-003") {
		t.Fatal("删除失败")
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}

	v2, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	defer v2.Close()
	if v2.Count() != 119 {
		t.Fatalf("重启后 Count=%d", v2.Count())
	}
	if v2.Has("id-003") {
		t.Fatal("删除没有持久化")
	}
	ids, _, err := v2.Search(vecs[3], 3, 64)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 {
		t.Fatalf("重启后检索返回 %d 条", len(ids))
	}
	for _, id := range ids {
		if id == "id-003" {
			t.Fatal("已删除的向量仍出现在结果里")
		}
	}
	// 段内的 id 也要能搜到（不只是活跃段）
	if v2.Segments() == 0 {
		t.Fatal("重启后段丢了")
	}
}

// 墓碑：封盘段里删除的向量不能再出现，且墓碑要落盘。
func TestVecStoreDeleteInSealedSegment(t *testing.T) {
	dir := t.TempDir()
	dim := 4
	opt := VecStoreOptions{Dir: dir, Dim: dim, M: 8, EfConstruction: 32, SegSize: 20}
	v, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	vecs := randVecs(40, dim, 3)
	for i, vec := range vecs {
		if err := v.Upsert(fmt.Sprintf("v%02d", i), vec); err != nil {
			t.Fatal(err)
		}
	}
	if v.Segments() < 2 {
		t.Fatalf("段数 %d 不足以覆盖封盘删除", v.Segments())
	}
	// 删掉第一个段里的一条（前 20 条在 seg-000000）
	if !v.Delete("v00") {
		t.Fatal("删除失败")
	}
	for i := 0; i < 5; i++ {
		ids, _, err := v.Search(vecs[0], 5, 64)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if id == "v00" {
				t.Fatalf("第 %d 次检索仍返回已删除的 v00", i)
			}
		}
	}
	st := v.Stats()
	if st.Debt == 0 {
		t.Fatal("墓碑数没统计出来")
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	v2, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	defer v2.Close()
	if v2.Has("v00") {
		t.Fatal("墓碑没有从 .tomb 文件读回")
	}
	ids, _, err := v2.Search(vecs[0], 5, 64)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id == "v00" {
			t.Fatal("重启后仍返回已删除的 v00")
		}
	}
}

// Compact：重建后数据仍完整、段文件被清掉、墓碑清零。
func TestVecStoreCompact(t *testing.T) {
	dir := t.TempDir()
	dim := 8
	opt := VecStoreOptions{Dir: dir, Dim: dim, M: 8, EfConstruction: 64, SegSize: 30}
	v, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	vecs := randVecs(100, dim, 11)
	for i, vec := range vecs {
		if err := v.Upsert(fmt.Sprintf("c%03d", i), vec); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 30; i++ {
		v.Delete(fmt.Sprintf("c%03d", i))
	}
	before := v.Stats()
	live, err := v.Compact()
	if err != nil {
		t.Fatal(err)
	}
	if live != 70 || v.Count() != 70 {
		t.Fatalf("压缩后活数据 %d/%d", live, v.Count())
	}
	after := v.Stats()
	if after.Debt != 0 {
		t.Fatalf("压缩后仍有墓碑 %d", after.Debt)
	}
	if after.Segments >= before.Segments {
		t.Logf("压缩前后段数 %d → %d（活数据少于一段时允许不封盘）", before.Segments, after.Segments)
	}
	// 压缩后检索仍然正确
	ids, _, err := v.Search(vecs[70], 3, 64)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 || ids[0] != "c070" {
		t.Fatalf("压缩后最近的应是 c070，得到 %v", ids)
	}
	// 段文件应该只剩压缩后重新封盘的那些，旧文件不残留
	files, _ := filepath.Glob(filepath.Join(dir, "seg-*.vseg"))
	if len(files) != after.Segments {
		t.Fatalf("段文件 %d 个，但 Stats 说 %d 个", len(files), after.Segments)
	}
}

// ids.json 与段文件对不上时必须丢弃映射（宁可按记录重建，也不能错位）。
func TestVecStoreDropsMismatchedIDs(t *testing.T) {
	dir := t.TempDir()
	dim := 4
	opt := VecStoreOptions{Dir: dir, Dim: dim, M: 8, EfConstruction: 16, SegSize: 10}
	v, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		if err := v.Upsert(fmt.Sprintf("m%02d", i), randVecs(1, dim, int64(i))[0]); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	// 手工改坏 ids.json：长度对不上
	if err := os.WriteFile(filepath.Join(dir, "ids.json"), []byte(`["x","y"]`), 0o644); err != nil {
		t.Fatal(err)
	}
	v2, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	defer v2.Close()
	if v2.Count() != 0 {
		t.Fatalf("坏映射应当被丢弃，Count=%d", v2.Count())
	}
	// 段也要一起丢掉：没有 id 映射的段既不参与结果、又会让段数无限增长（崩溃重启路径），
	// 留着只有坏处。数据在 LSM 记录里，调用方按记录重建。
	if v2.Segments() != 0 {
		t.Fatalf("无映射的段应被丢弃，仍有 %d 段", v2.Segments())
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "seg-*.vseg")); len(left) != 0 {
		t.Fatalf("段文件应被删除，仍剩 %v", left)
	}
}

// 内存：段式索引在打开大量已封盘数据后，Go 堆不应随数据量线性增长。
func TestVecStoreHeapDoesNotHoldSegments(t *testing.T) {
	dir := t.TempDir()
	dim := 32
	const n = 2000
	opt := VecStoreOptions{Dir: dir, Dim: dim, M: 8, EfConstruction: 32, SegSize: 200}
	v, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	vecs := randVecs(n, dim, 17)
	for i, vec := range vecs {
		if err := v.Upsert(fmt.Sprintf("h%04d", i), vec); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	rawBytes := int64(n * dim * 4)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	v2, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	defer v2.Close()
	// 走一遍检索，把该碰的页都碰一遍
	for i := 0; i < 50; i++ {
		if _, _, err := v2.Search(vecs[i], 5, 64); err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	grew := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("段数据 %d 字节（%.1f MiB），打开并检索后 Go 堆增加 %d 字节", rawBytes, float64(rawBytes)/(1<<20), grew)
	// 允许的堆增长：远小于向量本体（mmap 页不在 Go 堆里）；留出搜索临时分配的余量。
	if grew > rawBytes/2 {
		t.Fatalf("堆增长 %d 字节，已达到向量体积 %d 的一半：段数据可能被读进了堆", grew, rawBytes)
	}
	if v2.Segments() != n/200 {
		t.Fatalf("段数 %d", v2.Segments())
	}
}

// 段式索引的号段映射必须自洽：段内号 → 全局号 → id 三层都要对得上。
func TestVecStoreIDMappingConsistent(t *testing.T) {
	opt := VecStoreOptions{Dir: t.TempDir(), Dim: 4, M: 8, EfConstruction: 16, SegSize: 5}
	v, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	for i := 0; i < 17; i++ {
		if err := v.Upsert(fmt.Sprintf("x%02d", i), randVecs(1, 4, int64(100+i))[0]); err != nil {
			t.Fatal(err)
		}
	}
	// 逐个 id 精确检索自己：最近的必须是自己
	for i := 0; i < 17; i++ {
		id := fmt.Sprintf("x%02d", i)
		vec := randVecs(1, 4, int64(100+i))[0]
		ids, _, err := v.Search(vec, 1, 32)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != 1 || ids[0] != id {
			t.Fatalf("%s 的最近邻是 %v", id, ids)
		}
	}
}

// ids.json 必须是整体可解析的数组，避免半个文件被当成映射用。
func TestVecStoreIDsFileIsArray(t *testing.T) {
	dir := t.TempDir()
	opt := VecStoreOptions{Dir: dir, Dim: 4, M: 8, SegSize: 4}
	v, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Upsert("a", []float32{1, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "ids.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		t.Fatalf("ids.json 不是数组: %v", err)
	}
	if len(ids) != 1 || ids[0] != "a" {
		t.Fatalf("ids.json 内容不对: %v", ids)
	}
}

// ids.json 丢失时不能「尽力复用」段：段里的向量没有 id 可用，留着只会让段数无限增长
// （崩溃/强杀重启的典型路径）。正确行为是丢弃全部段文件，让引擎按记录重建。
func TestVecStoreDropsSegmentsWithoutIDs(t *testing.T) {
	dir := t.TempDir()
	vs, err := OpenVecStore(VecStoreOptions{Dir: dir, Dim: 4, SegSize: 5, Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		if err := vs.Upsert(fmt.Sprintf("p%02d", i), []float32{float32(i), 0, 0, 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := vs.Close(); err != nil { // 封盘 + 写 ids.json
		t.Fatal(err)
	}
	segs, _ := filepath.Glob(filepath.Join(dir, "seg-*.vseg"))
	if len(segs) < 2 {
		t.Fatalf("期望多个段，实际 %d", len(segs))
	}
	// 模拟崩溃：ids.json 没落盘（或磁盘上那份是旧的）
	if err := os.Remove(filepath.Join(dir, "ids.json")); err != nil {
		t.Fatal(err)
	}

	vs2, err := OpenVecStore(VecStoreOptions{Dir: dir, Dim: 4, SegSize: 5, Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer vs2.Close()
	if n := vs2.Segments(); n != 0 {
		t.Fatalf("无映射的段应被丢弃，仍有 %d 段", n)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "seg-*.vseg"))
	if len(left) != 0 {
		t.Fatalf("段文件应被删除，仍剩 %v", left)
	}
	if vs2.Count() != 0 {
		t.Fatalf("重建前索引应为空，实际 %d 条", vs2.Count())
	}
	// 重建路径：调用方按记录重新 Upsert 之后检索必须正常
	for i := 0; i < 12; i++ {
		if err := vs2.Upsert(fmt.Sprintf("p%02d", i), []float32{float32(i), 0, 0, 1}); err != nil {
			t.Fatal(err)
		}
	}
	ids, _, err := vs2.Search([]float32{7, 0, 0, 1}, 1, 32)
	if err != nil || len(ids) != 1 || ids[0] != "p07" {
		t.Fatalf("重建后检索不对: %+v %v", ids, err)
	}
}

// 段和 ids.json 都完整时，重启必须复用段（不能每次都重建）。
func TestVecStoreReusesSegmentsWhenConsistent(t *testing.T) {
	dir := t.TempDir()
	vs, err := OpenVecStore(VecStoreOptions{Dir: dir, Dim: 4, SegSize: 5, Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		if err := vs.Upsert(fmt.Sprintf("q%02d", i), []float32{float32(i), 1, 0, 0}); err != nil {
			t.Fatal(err)
		}
	}
	if err := vs.Close(); err != nil {
		t.Fatal(err)
	}
	before, _ := filepath.Glob(filepath.Join(dir, "seg-*.vseg"))
	vs2, err := OpenVecStore(VecStoreOptions{Dir: dir, Dim: 4, SegSize: 5, Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer vs2.Close()
	if n, want := vs2.Segments(), len(before); n != want {
		t.Fatalf("段数 %d，期望复用 %d 段", n, want)
	}
	if vs2.Count() != 12 {
		t.Fatalf("复用后条目 %d，期望 12", vs2.Count())
	}
	ids, _, err := vs2.Search([]float32{11, 1, 0, 0}, 1, 32)
	if err != nil || len(ids) != 1 || ids[0] != "q11" {
		t.Fatalf("复用后检索不对: %+v %v", ids, err)
	}
}
