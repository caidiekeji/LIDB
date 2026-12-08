package shard

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
)

func openTest(t *testing.T, dir string, n int) *Shards {
	t.Helper()
	s, err := Open(Options{Dir: dir, Count: n, Engine: engine.Options{BlockCacheSize: 1 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// 同一 (名字, id) 必须永远落在同一分片，否则点查会找不到刚写的记录。
func TestRoutingIsSticky(t *testing.T) {
	s := openTest(t, t.TempDir(), 8)
	defer s.Close()
	for i := 0; i < 200; i++ {
		id := fmt.Sprintf("doc-%03d", i)
		a := s.pick("docs", id)
		b := s.pick("docs", id)
		if a != b {
			t.Fatalf("%s 两次路由到不同分片", id)
		}
	}
	// 表名参与哈希：同一 id 在不同表里可以落到不同分片，但都必须稳定。
	for _, table := range []string{"a", "b", "c", "d"} {
		first := s.pick(table, "same-id")
		for i := 0; i < 10; i++ {
			if s.pick(table, "same-id") != first {
				t.Fatalf("表 %s 的路由不稳定", table)
			}
		}
	}
}

// 200 条记录应当分散到多个分片，否则分片没有意义。
func TestDataSpreadsAcrossShards(t *testing.T) {
	s := openTest(t, t.TempDir(), 4)
	defer s.Close()
	for i := 0; i < 200; i++ {
		id := fmt.Sprintf("doc-%03d", i)
		if _, err := s.PutRecord("docs", id, json.RawMessage(`{"n":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	used := 0
	for _, st := range s.ShardStats() {
		if st.SSTFiles > 0 || st.MemBytes > 0 {
			used++
		}
	}
	if used < 3 {
		t.Fatalf("200 条只落到 %d 个分片，哈希分布异常: %+v", used, s.ShardStats())
	}
}

// 写入后必须能读到；跨分片列表要按 id 归并并正确截断。
func TestRecordRoundTripAndMerge(t *testing.T) {
	s := openTest(t, t.TempDir(), 5)
	defer s.Close()
	const n = 300
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("r-%05d", i)
		doc := json.RawMessage(fmt.Sprintf(`{"i":%d,"tag":"t%d"}`, i, i%7))
		if _, err := s.PutRecord("rec", id, doc); err != nil {
			t.Fatal(err)
		}
	}
	for _, i := range []int{0, 7, 150, n - 1} {
		id := fmt.Sprintf("r-%05d", i)
		got, _, err := s.GetRecord("rec", id)
		if err != nil {
			t.Fatalf("读 %s 失败: %v", id, err)
		}
		var doc struct {
			I int `json:"i"`
		}
		if err := json.Unmarshal(got, &doc); err != nil || doc.I != i {
			t.Fatalf("%s 内容不对: %s", id, got)
		}
	}

	all, err := s.ListRecords("rec", "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != n {
		t.Fatalf("全量列表 %d 条，期望 %d", len(all), n)
	}
	for i := 1; i < len(all); i++ {
		if all[i-1].ID >= all[i].ID {
			t.Fatalf("归并后未按 id 升序: %s >= %s", all[i-1].ID, all[i].ID)
		}
	}
	limited, err := s.ListRecords("rec", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 10 || limited[0].ID != "r-00000" {
		t.Fatalf("limit 生效但取到 %d 条，首条 %s", len(limited), limited[0].ID)
	}
	prefixed, err := s.ListRecords("rec", "r-001", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(prefixed) != 100 {
		t.Fatalf("前缀筛选得到 %d 条，期望 100", len(prefixed))
	}

	// 字段查询跨分片归并
	q, err := s.QueryByField("rec", "tag", "t3", 1000)
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	for i := 0; i < n; i++ {
		if i%7 == 3 {
			want++
		}
	}
	if len(q) != want {
		t.Fatalf("字段查询 %d 条，期望 %d", len(q), want)
	}
}

// 删除必须只影响目标 id，且删除后列表里不再出现。
func TestDeleteIsRouted(t *testing.T) {
	s := openTest(t, t.TempDir(), 3)
	defer s.Close()
	for i := 0; i < 30; i++ {
		if _, err := s.PutRecord("d", fmt.Sprintf("k-%02d", i), json.RawMessage(`{"x":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DeleteRecord("d", "k-05"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GetRecord("d", "k-05"); err == nil {
		t.Fatal("删除后仍能读到")
	}
	if _, _, err := s.GetRecord("d", "k-06"); err != nil {
		t.Fatalf("删除影响了其他分片: %v", err)
	}
	all, err := s.ListRecords("d", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 29 {
		t.Fatalf("删除后剩余 %d 条，期望 29", len(all))
	}
	if _, err := s.DeleteRecord("d", "k-05"); err == nil {
		t.Fatal("重复删除不存在的记录应报错")
	}
}

// 向量：分片内的 top-k 合并后，必须与单库暴力检索的 top-k 一致。
func TestShardedVectorSearchMatchesBruteForce(t *testing.T) {
	s := openTest(t, t.TempDir(), 4)
	defer s.Close()
	const dim, n, k = 16, 400, 10
	if err := s.CreateCollection("chunks", dim, "cosine", engine.Options{}); err != nil {
		t.Fatal(err)
	}
	rnd := rand.New(rand.NewSource(5))
	vecs := make([][]float32, n)
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		v := make([]float32, dim)
		for j := range v {
			v[j] = float32(rnd.NormFloat64())
		}
		vecs[i] = v
		ids[i] = fmt.Sprintf("v-%03d", i)
		if _, err := s.UpsertVector("chunks", ids[i], v, json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	cols := s.Collections()
	if len(cols) != 1 || cols[0].Count != n {
		t.Fatalf("集合统计不对: %+v", cols)
	}

	for q := 0; q < 10; q++ {
		probe := make([]float32, dim)
		for j := range probe {
			probe[j] = float32(rnd.NormFloat64())
		}
		hits, err := s.SearchVectors("chunks", probe, k, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != k {
			t.Fatalf("返回 %d 条，期望 %d", len(hits), k)
		}
		for i := 1; i < len(hits); i++ {
			if hits[i-1].Distance > hits[i].Distance {
				t.Fatal("结果未按距离升序")
			}
		}
		want := bruteTopK(probe, vecs, ids, k)
		got := map[string]bool{}
		for _, h := range hits {
			got[h.ID] = true
		}
		// 与暴力 top-k 完全一致：分片只做合并，不允许丢结果。
		for _, id := range want {
			if !got[id] {
				t.Fatalf("查询 %d: 缺少真值结果 %s", q, id)
			}
		}
	}
}

// 集合没建在某个分片上时，检索必须报错而不是返回部分结果。
func TestMissingCollectionOnShardFails(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, 3)
	// 只在 0 号分片建集合，模拟「创建补齐失败」的半成品状态。
	if err := s.engines[0].CreateCollection("half", 4, "l2", engine.Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SearchVectors("half", []float32{1, 0, 0, 0}, 3, 0); err == nil {
		t.Fatal("分片缺集合时应报错，不能返回部分结果")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// 同名同参数重试即可补齐（单分片创建幂等）。
	s2 := openTest(t, dir, 3)
	defer s2.Close()
	if err := s2.CreateCollection("half", 4, "l2", engine.Options{}); err != nil {
		t.Fatalf("补齐失败: %v", err)
	}
	if _, err := s2.SearchVectors("half", []float32{1, 0, 0, 0}, 3, 0); err != nil {
		t.Fatalf("补齐后检索仍失败: %v", err)
	}
}

// 聚合统计：分片数、文件数、向量数都应汇总。
func TestStatsAggregate(t *testing.T) {
	s := openTest(t, t.TempDir(), 3)
	defer s.Close()
	if err := s.CreateCollection("c", 4, "cosine", engine.Options{}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		if _, err := s.UpsertVector("c", fmt.Sprintf("v-%02d", i), []float32{1, float32(i), 0, 0}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 30; i++ {
		if _, err := s.PutRecord("t", fmt.Sprintf("r-%02d", i), json.RawMessage(`{"a":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	st := s.Stats()
	if st.SSTFiles == 0 {
		t.Fatal("WaitIdle 后 SST 文件数应为正")
	}
	var vecs int
	for _, ss := range s.ShardStats() {
		vecs += ss.Vectors
	}
	if vecs != 30 {
		t.Fatalf("分片向量合计 %d，期望 30", vecs)
	}
	if len(s.ShardStats()) != 3 {
		t.Fatalf("分片明细 %d 条，期望 3", len(s.ShardStats()))
	}
	if st.LastTs == 0 {
		t.Fatal("聚合 ts 为 0")
	}
}

// 重启后分片目录与数据仍然对得上。
func TestReopenKeepsRouting(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, 4)
	for i := 0; i < 40; i++ {
		if _, err := s.PutRecord("t", fmt.Sprintf("k-%02d", i), json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2 := openTest(t, dir, 4)
	defer s2.Close()
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("k-%02d", i)
		if _, _, err := s2.GetRecord("t", id); err != nil {
			t.Fatalf("重启后读 %s 失败: %v", id, err)
		}
	}
	all, err := s2.ListRecords("t", "", 100)
	if err != nil || len(all) != 40 {
		t.Fatalf("重启后列表 %d 条 err=%v", len(all), err)
	}
}

func bruteTopK(q []float32, store [][]float32, ids []string, k int) []string {
	type pair struct {
		id  string
		cos float64
	}
	norm := func(v []float32) float64 {
		var s float64
		for _, x := range v {
			s += float64(x) * float64(x)
		}
		return math.Sqrt(s)
	}
	qn := norm(q)
	all := make([]pair, 0, len(store))
	for i, v := range store {
		var dot float64
		for j := range q {
			dot += float64(q[j]) * float64(v[j])
		}
		all = append(all, pair{id: ids[i], cos: dot / (qn * norm(v))})
	}
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].cos > all[j-1].cos; j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	out := make([]string, 0, k)
	for i := 0; i < k && i < len(all); i++ {
		out = append(out, all[i].id)
	}
	return out
}
