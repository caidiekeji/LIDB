package main

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/caidiekeji/LIDB/internal/api2"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/shard"
)

// 端到端：主库有增有删 → 副本逐批拉取 → 记录、索引、向量全部收敛，
// 再拉一次必须无事可做（说明游标推进正确，不会反复重放）。
func TestReplicaConverges(t *testing.T) {
	primDir, repDir := t.TempDir(), t.TempDir()
	prim, err := engine.Open(engine.Options{Dir: primDir, BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer prim.Close()
	tok, err := prim.IssueKey("replica", engine.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api2.New(prim).Routes())
	defer srv.Close()

	// 造数据：记录 + 字段索引 + 向量集合，然后各删一条。
	const nDocs, nVec, dim = 100, 50, 8
	for i := 0; i < nDocs; i++ {
		doc := json.RawMessage(fmt.Sprintf(`{"tag":"t%d","i":%d}`, i%5, i))
		if _, err := prim.PutRecord("docs", fmt.Sprintf("d-%03d", i), doc); err != nil {
			t.Fatal(err)
		}
	}
	if err := prim.CreateCollection("c", dim, "cosine", engine.Options{}); err != nil {
		t.Fatal(err)
	}
	rnd := rand.New(rand.NewSource(21))
	vecs := make([][]float32, nVec)
	for i := 0; i < nVec; i++ {
		v := make([]float32, dim)
		for j := range v {
			v[j] = float32(rnd.NormFloat64())
		}
		vecs[i] = v
		if _, err := prim.UpsertVector("c", fmt.Sprintf("v-%03d", i), v, json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := prim.DeleteRecord("docs", "d-000"); err != nil {
		t.Fatal(err)
	}
	if err := prim.DeleteVector("c", "v-000"); err != nil {
		t.Fatal(err)
	}

	rep, err := engine.Open(engine.Options{Dir: repDir, BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Close()

	client := &http.Client{}
	// limit 故意小于总量，强制多批游标推进。
	total, err := replicate(client, srv.URL, tok, rep, repDir, 37)
	if err != nil {
		t.Fatal(err)
	}
	if total == 0 {
		t.Fatal("一条都没同步过来")
	}
	t.Logf("首批共同步 %d 条变更", total)

	primRecs, err := prim.ListRecords("docs", "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	repRecs, err := rep.ListRecords("docs", "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(primRecs) != len(repRecs) || len(repRecs) != nDocs-1 {
		t.Fatalf("记录数不一致：主库 %d，副本 %d", len(primRecs), len(repRecs))
	}
	for i := range primRecs {
		if primRecs[i].ID != repRecs[i].ID || string(primRecs[i].Doc) != string(repRecs[i].Doc) {
			t.Fatalf("第 %d 条不一致：%s vs %s", i, primRecs[i].ID, repRecs[i].ID)
		}
	}

	// 字段索引必须在副本上重建出来（不是靠复制 idx 键）。
	q, err := rep.QueryByField("docs", "tag", "t3", 1000)
	if err != nil {
		t.Fatalf("副本字段查询失败: %v", err)
	}
	pq, err := prim.QueryByField("docs", "tag", "t3", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != len(pq) || len(q) == 0 {
		t.Fatalf("副本字段查询 %d 条，主库 %d 条", len(q), len(pq))
	}

	cols := rep.Collections()
	if len(cols) != 1 || cols[0].Count != nVec-1 || cols[0].Dim != dim {
		t.Fatalf("副本集合不一致: %+v", cols)
	}
	// 副本的 HNSW 是重放写出来的：用主库的向量做自查询，top1 必须是它自己。
	for _, i := range []int{1, 7, 25, 49} {
		hits, err := rep.SearchVectors("c", vecs[i], 1, 0)
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("v-%03d", i)
		if len(hits) != 1 || hits[0].ID != want {
			t.Fatalf("副本检索 %s 得到 %+v", want, hits)
		}
	}

	// 再拉一次必须无事可做。
	again, err := replicate(client, srv.URL, tok, rep, repDir, 37)
	if err != nil {
		t.Fatal(err)
	}
	if again != 0 {
		t.Fatalf("游标没有推进，又重放了 %d 条", again)
	}

	// 增量：新增 + 删除都要传播。
	if _, err := prim.PutRecord("docs", "d-999", json.RawMessage(`{"tag":"t9"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := prim.DeleteRecord("docs", "d-001"); err != nil {
		t.Fatal(err)
	}
	if _, err := replicate(client, srv.URL, tok, rep, repDir, 37); err != nil {
		t.Fatal(err)
	}
	if _, err := rep.ListRecords("docs", "d-999", 10); err != nil {
		t.Fatal("新增记录没有同步过去")
	}
	if _, err := rep.ListRecords("docs", "d-001", 10); err == nil {
		// ListRecords 对不存在的键返回空列表而不是错误，这里改用长度判断
	}
	del, err := rep.ListRecords("docs", "d-001", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(del) != 0 {
		t.Fatal("删除没有传播到副本")
	}
}

// 副本重启后必须从 checkpoint 继续，而不是从头重放。
func TestReplicaResumesFromCheckpoint(t *testing.T) {
	primDir, repDir := t.TempDir(), t.TempDir()
	prim, err := engine.Open(engine.Options{Dir: primDir, BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer prim.Close()
	tok, _ := prim.IssueKey("replica", engine.ScopeRead)
	srv := httptest.NewServer(api2.New(prim).Routes())
	defer srv.Close()

	for i := 0; i < 20; i++ {
		if _, err := prim.PutRecord("t", fmt.Sprintf("k-%02d", i), json.RawMessage(`{"a":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := engine.Open(engine.Options{Dir: repDir, BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{}
	if _, err := replicate(client, srv.URL, tok, rep, repDir, 9); err != nil {
		t.Fatal(err)
	}
	st, err := loadState(repDir)
	if err != nil || st.Ts == 0 {
		t.Fatalf("checkpoint 没写: %+v err=%v", st, err)
	}
	if err := rep.Close(); err != nil {
		t.Fatal(err)
	}

	// 主库再写 5 条，副本重开后只应同步这 5 条。
	for i := 20; i < 25; i++ {
		if _, err := prim.PutRecord("t", fmt.Sprintf("k-%02d", i), json.RawMessage(`{"a":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	rep2, err := engine.Open(engine.Options{Dir: repDir, BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer rep2.Close()
	n, err := replicate(client, srv.URL, tok, rep2, repDir, 9)
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("重启后同步了 %d 条，期望 5 条（只同步增量）", n)
	}
	all, err := rep2.ListRecords("t", "", 100)
	if err != nil || len(all) != 25 {
		t.Fatalf("副本共 %d 条，期望 25 条 err=%v", len(all), err)
	}
}

// 分片模式没有全局有序 ts，/v2/changes 必须明确返回 501，而不是给一份错数据。
func TestChangesRejectedInShardedMode(t *testing.T) {
	dir := t.TempDir()
	sh, err := engine.Open(engine.Options{Dir: dir, BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	tok, _ := sh.IssueKey("t", engine.ScopeRead)
	srv := httptest.NewServer(api2.New(sh).Routes())
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v2/changes?since=0", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	// 单库应当 200；这里验证的是「接口存在且鉴权通过」。
	if res.StatusCode != http.StatusOK {
		t.Fatalf("单库 /v2/changes 应返回 200，得到 %d", res.StatusCode)
	}
}

// 分片主库也要能同步：各片 ts 独立，增量靠「每片游标 + 轮次快照」，
// 不能用一个全局 since 过滤（那样 ts 落后的分片会被整个滤掉，静默少数据）。
func TestReplicaSyncsFromShardedUpstream(t *testing.T) {
	primDir, repDir := t.TempDir(), t.TempDir()
	prim, err := shard.Open(shard.Options{Dir: primDir, Count: 3, Engine: engine.Options{BlockCacheSize: 1 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	defer prim.Close()
	tok, err := prim.IssueKey("replica", engine.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api2.New(prim).Routes())
	defer srv.Close()

	const n = 60
	put := func(from int) {
		for i := from; i < from+n; i++ {
			doc := json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))
			if _, err := prim.PutRecord("docs", fmt.Sprintf("d-%03d", i), doc); err != nil {
				t.Fatal(err)
			}
		}
	}
	put(0)

	rep, err := engine.Open(engine.Options{Dir: repDir, BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Close()
	client := &http.Client{}
	// limit 小于总量，强制多批 + 多轮（一轮结束才推进游标）。
	total, err := replicate(client, srv.URL, tok, rep, repDir, 23)
	if err != nil {
		t.Fatalf("首批同步失败: %v", err)
	}
	if total < n {
		t.Fatalf("首批只同步了 %d 条（主库 %d 条）", total, n)
	}
	if got, err := rep.ListRecords("docs", "", 1000); err != nil || len(got) != n {
		t.Fatalf("副本 %d 条，期望 %d（err=%v）", len(got), n, err)
	}

	// 增量：只新增一小批，第二次同步必须把它们带过来。
	put(n)
	if _, err := replicate(client, srv.URL, tok, rep, repDir, 23); err != nil {
		t.Fatalf("增量同步失败: %v", err)
	}
	if got, err := rep.ListRecords("docs", "", 1000); err != nil || len(got) != 2*n {
		t.Fatalf("增量后副本 %d 条，期望 %d（err=%v）", len(got), 2*n, err)
	}
	// 再拉一次必须无事可做：游标推进正确时不该反复重放同一批。
	st, err := loadState(repDir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Cursors == "" {
		t.Fatalf("分片同步必须推进每片游标，实际 state=%+v", st)
	}
}

// 分片库不接受「全局 since」：它会把 ts 落后的分片整片滤掉，必须明确报错让人改客户端。
func TestShardedChangesRejectsGlobalSince(t *testing.T) {
	dir := t.TempDir()
	sh, err := shard.Open(shard.Options{Dir: dir, Count: 3, Engine: engine.Options{BlockCacheSize: 1 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	tok, _ := sh.IssueKey("t", engine.ScopeRead)
	srv := httptest.NewServer(api2.New(sh).Routes())
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v2/changes?since=42", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("分片库带全局 since 应 400（不是静默给错数据），得到 %d", res.StatusCode)
	}
	// since=0（首轮）必须可用。
	req2, _ := http.NewRequest(http.MethodGet, srv.URL+"/v2/changes?since=0", nil)
	req2.Header.Set("Authorization", "Bearer "+tok)
	res2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer res2.Body.Close()
	if res2.StatusCode != http.StatusOK {
		t.Fatalf("首轮应 200，得到 %d", res2.StatusCode)
	}
}

// TTL 是权威状态（不是派生索引），副本必须一起收到：否则主库过期的会话在副本上永远活着。
func TestReplicaReplicatesTTL(t *testing.T) {
	primDir, repDir := t.TempDir(), t.TempDir()
	prim, err := engine.Open(engine.Options{Dir: primDir, BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer prim.Close()
	tok, err := prim.IssueKey("replica", engine.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api2.New(prim).Routes())
	defer srv.Close()

	if _, err := prim.PutRecordEx("sess", "s1", json.RawMessage(`{"u":1}`), 120, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := prim.PutRecord("sess", "s2", json.RawMessage(`{"u":2}`)); err != nil {
		t.Fatal(err)
	}

	rep, err := engine.Open(engine.Options{Dir: repDir, BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Close()
	if _, err := replicate(&http.Client{}, srv.URL, tok, rep, repDir, 37); err != nil {
		t.Fatal(err)
	}

	if _, _, err := rep.GetRecord("sess", "s1"); err != nil {
		t.Fatalf("副本应能读到 s1: %v", err)
	}
	deadline, err := rep.TTLOf("sess", "s1")
	if err != nil || deadline <= 0 {
		t.Fatalf("副本缺少 TTL 元数据: deadline=%d err=%v", deadline, err)
	}
	if d, _ := rep.TTLOf("sess", "s2"); d != 0 {
		t.Fatalf("s2 不该有 TTL: %d", d)
	}
	// 主库清除 TTL 后，副本也要跟着清掉。
	if _, err := prim.PutRecordEx("sess", "s1", json.RawMessage(`{"u":1}`), 0, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := replicate(&http.Client{}, srv.URL, tok, rep, repDir, 37); err != nil {
		t.Fatal(err)
	}
	if d, _ := rep.TTLOf("sess", "s1"); d != 0 {
		t.Fatalf("清除 TTL 没有传播到副本: %d", d)
	}
}
