package shard

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/engine"
)

// seed 往分片库里写一套有代表性的数据：记录 + 字段索引 + 排序索引 + TTL + 向量。
func seedReshardData(t *testing.T, s *Shards, now *time.Time, tables int, perTable int) {
	t.Helper()
	for ti := 0; ti < tables; ti++ {
		table := fmt.Sprintf("t%d", ti)
		for i := 0; i < perTable; i++ {
			id := fmt.Sprintf("r%03d", i)
			ttl := int64(0)
			if i%5 == 0 {
				ttl = 600
			}
			doc := json.RawMessage(fmt.Sprintf(`{"tag":"g%d","n":%d,"body":"内容重复内容重复"}`, i%3, i))
			if _, err := s.PutRecordEx(table, id, doc, ttl, nil); err != nil {
				t.Fatalf("put %s/%s: %v", table, id, err)
			}
		}
	}
	if err := s.SetSortKeys("t0", []string{"n"}); err != nil {
		t.Fatal(err)
	}
	// 排序索引只对声明之后的写入生效；这里补一次重建，让 t0 全表都有排序键。
	if _, err := s.ReindexTable("t0"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateCollection("vecs", 8, "cosine", engine.Options{}); err != nil {
		t.Fatal(err)
	}
	rnd := rand.New(rand.NewSource(3))
	for i := 0; i < 24; i++ {
		v := make([]float32, 8)
		for j := range v {
			v[j] = float32(rnd.NormFloat64())
		}
		if _, err := s.UpsertVector("vecs", fmt.Sprintf("v%02d", i), v, json.RawMessage(`{"i":1}`)); err != nil {
			t.Fatal(err)
		}
	}
}

// check 校验迁移后数据一条不少、各类查询仍然可用。
func checkReshardData(t *testing.T, s *Shards, now *time.Time, tables, perTable int) {
	t.Helper()
	for ti := 0; ti < tables; ti++ {
		table := fmt.Sprintf("t%d", ti)
		for i := 0; i < perTable; i++ {
			id := fmt.Sprintf("r%03d", i)
			doc, _, err := s.GetRecord(table, id)
			if err != nil {
				t.Fatalf("%s/%s 迁移后读不到: %v", table, id, err)
			}
			var obj map[string]any
			if err := json.Unmarshal(doc, &obj); err != nil {
				t.Fatalf("%s/%s 内容坏了: %v", table, id, err)
			}
			if int(obj["n"].(float64)) != i {
				t.Fatalf("%s/%s 内容不对: %v", table, id, obj)
			}
		}
		// 字段索引：每个 tag 分组的条数要对
		page, err := s.QueryFieldPage(table, "tag", "g1", "", 1000)
		if err != nil {
			t.Fatalf("%s 字段查询失败: %v", table, err)
		}
		want := 0
		for i := 0; i < perTable; i++ {
			if i%3 == 1 {
				want++
			}
		}
		if len(page.Records) != want {
			t.Fatalf("%s 字段索引条目 %d，期望 %d", table, len(page.Records), want)
		}
	}
	// 排序索引：按 n 升序应严格递增
	page, err := s.QueryOrdered("t0", "n", "", 1000)
	if err != nil {
		t.Fatalf("排序查询失败: %v", err)
	}
	prev := -1.0
	for _, r := range page.Records {
		var obj map[string]any
		_ = json.Unmarshal(r.Doc, &obj)
		n := obj["n"].(float64)
		if n <= prev {
			t.Fatalf("排序不对: %v 在 %v 之后", n, prev)
		}
		prev = n
	}
	if len(page.Records) != perTable {
		t.Fatalf("排序结果 %d 条，期望 %d", len(page.Records), perTable)
	}
	// 向量：24 条都要能检索到（k 给足）
	hits, err := s.SearchVectors("vecs", make([]float32, 8), 50, 128)
	if err != nil {
		t.Fatalf("向量检索失败: %v", err)
	}
	if len(hits) != 24 {
		t.Fatalf("向量只剩 %d 条", len(hits))
	}
	// TTL：到期后读不到
	*now = now.Add(11 * time.Minute)
	if _, _, err := s.GetRecord("t0", "r000"); !errors.Is(err, arc.ErrNotFound) {
		t.Fatalf("TTL 没跟着迁移: %v", err)
	}
	*now = now.Add(-11 * time.Minute)
}

func TestReshardGrowsAndShrinks(t *testing.T) {
	for _, tc := range []struct{ from, to int }{{1, 4}, {4, 1}, {2, 3}} {
		t.Run(fmt.Sprintf("%dto%d", tc.from, tc.to), func(t *testing.T) {
			dir := t.TempDir()
			now := time.Unix(1_700_000_000, 0)
			eo := engine.Options{BlockCacheSize: 1 << 20, Now: func() time.Time { return now }}
			s, err := Open(Options{Dir: dir, Count: tc.from, Engine: eo})
			if err != nil {
				t.Fatal(err)
			}
			seedReshardData(t, s, &now, 2, 15)

			res, err := s.Reshard(tc.to)
			if err != nil {
				t.Fatalf("reshard: %v", err)
			}
			if res.OldShards != tc.from || res.NewShards != tc.to {
				t.Fatalf("结果摘要不对: %+v", res)
			}
			if res.Records != 30 || res.Vectors != 24 {
				t.Fatalf("搬迁计数不对: %+v", res)
			}
			if res.KeysWritten <= res.Records {
				t.Fatalf("索引键没一起搬: %+v", res)
			}
			if res.BackupDir == "" {
				t.Fatal("没有留备份目录")
			}
			if _, err := os.Stat(res.BackupDir); err != nil {
				t.Fatalf("备份目录不存在: %v", err)
			}
			if s.Len() != tc.to {
				t.Fatalf("迁移后分片数 %d", s.Len())
			}
			checkReshardData(t, s, &now, 2, 15)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}

			// 重启：清单里的 N 必须生效（Count=0 表示跟随清单）
			s2, err := Open(Options{Dir: dir, Engine: eo})
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			defer s2.Close()
			if s2.Len() != tc.to {
				t.Fatalf("重启后分片数 %d，期望 %d", s2.Len(), tc.to)
			}
			checkReshardData(t, s2, &now, 2, 15)
			// 显式传一个和清单不一致的 N 必须报错，而不是按错的 N 去读
			if _, err := Open(Options{Dir: dir, Count: tc.to + 1, Engine: eo}); err == nil {
				t.Fatal("分片数与清单不一致时应报错")
			}
		})
	}
}

// 目标分片数与当前一致：直接返回，不做任何搬迁。
func TestReshardNoopWhenSame(t *testing.T) {
	s, err := Open(Options{Dir: t.TempDir(), Count: 2, Engine: engine.Options{BlockCacheSize: 1 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.PutRecordEx("t", "a", json.RawMessage(`{"n":1}`), 0, nil); err != nil {
		t.Fatal(err)
	}
	res, err := s.Reshard(2)
	if err != nil {
		t.Fatal(err)
	}
	if res.KeysWritten != 0 || res.OldShards != 2 || res.NewShards != 2 {
		t.Fatalf("同 N 应空转: %+v", res)
	}
	if _, _, err := s.GetRecord("t", "a"); err != nil {
		t.Fatalf("空转把数据弄丢了: %v", err)
	}
}

// 非法 N 与清单损坏必须明确报错。
func TestReshardRejectsBadInput(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(Options{Dir: dir, Count: 1, Engine: engine.Options{BlockCacheSize: 1 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, n := range []int{0, -1, 1000} {
		if _, err := s.Reshard(n); err == nil {
			t.Fatalf("N=%d 应被拒绝", n)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, manifestName), []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Options{Dir: dir, Engine: engine.Options{BlockCacheSize: 1 << 20}}); err == nil {
		t.Fatal("坏清单应报错")
	}
}

// 路由规则自检：迁移时的路由必须和写入时一致，否则会出现「查得到记录、查不到索引」。
func TestRouteKeyMatchesRouting(t *testing.T) {
	const n = 4
	for _, table := range []string{"docs", "orders"} {
		for i := 0; i < 50; i++ {
			id := fmt.Sprintf("id-%02d", i)
			want := shardIndexFor(n, table, id)
			for _, key := range []string{
				"d|" + table + "|" + id,
				"v|" + table + "|" + id,
				"idx|" + table + "|tag|726167|" + id,
				"o|" + table + "|n|\x00\x01\x02|" + id,
				"x|" + table + "|" + id,
				"e|00000000655298ec|" + table + "|" + id,
			} {
				got := routeKey(key, n)
				if len(got) != 1 || got[0] != want {
					t.Fatalf("%s 应落分片 %d，实际 %v", key, want, got)
				}
			}
		}
	}
	// 元数据要落到每个分片
	for _, key := range []string{"#collections|vecs", "#sort|docs"} {
		if got := routeKey(key, 3); len(got) != 3 {
			t.Fatalf("%s 应复制到 3 个分片，实际 %v", key, got)
		}
	}
	// 内部键只落 0 号
	for _, key := range []string{"#auth|abc", "#idem|tok", "#tx|1-2", "#txidem|tok"} {
		if got := routeKey(key, 4); len(got) != 1 || got[0] != 0 {
			t.Fatalf("%s 应只落 0 号分片，实际 %v", key, got)
		}
	}
}
