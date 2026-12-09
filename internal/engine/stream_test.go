package engine

import (
	"encoding/json"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// scanPrefixStream 是全量与流式的唯一替换点：它一旦漏读或重读，
// restoreCollection 就会把索引里的向量删掉、ReindexTable 就会把索引删成空白。
// 这里用「与全量 Scan 逐条比对」把分页推进逻辑钉死。
func TestScanPrefixStreamMatchesFullScan(t *testing.T) {
	e := openEngine(t, t.TempDir())
	const n = 3000
	for i := 0; i < n; i++ {
		k := fmt.Sprintf("z|col|%05d", i)
		if _, err := e.db.Put(k, []byte(fmt.Sprintf("v%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	prefix := "z|col|"
	full, err := e.db.NewSnapshot().Scan(prefix, prefixEnd(prefix), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(full) != n {
		t.Fatalf("全量扫描 %d 条，期望 %d", len(full), n)
	}
	for _, page := range []int{1, 2, 7, 512, 5000} {
		var got []string
		err := e.scanPrefixStream(prefix, page, func(key string, val []byte) error {
			got = append(got, key)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != n {
			t.Fatalf("page=%d 流式扫描 %d 条，期望 %d（漏读或重读）", page, len(got), n)
		}
		for i := range got {
			if got[i] != full[i].Key {
				t.Fatalf("page=%d 第 %d 条 = %q，期望 %q（顺序或边界错）", page, i, got[i], full[i].Key)
			}
		}
	}
}

// 向量集合重开时必须走流式重建，且答案与非流式完全一致：
// 记录在、索引缺的补上，记录没了、索引还在的删掉。
func TestRestoreCollectionStreaming(t *testing.T) {
	dir := t.TempDir()
	e, err := Open(Options{Dir: dir, MemtableSize: 4096, L0Trigger: 2, LevelSize: []int64{32 << 10, 128 << 10, 512 << 10}})
	if err != nil {
		t.Fatal(err)
	}
	const n = 1200
	dim := 8
	if err := e.CreateCollection("vec", dim, "l2", Options{}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		v := make([]float32, dim)
		for j := range v {
			v[j] = float32(i%17) + float32(j)
		}
		if _, err := e.UpsertVector("vec", fmt.Sprintf("k%05d", i), v, nil); err != nil {
			t.Fatal(err)
		}
	}
	// 删掉一部分：索引里留着孤儿项，重开时要被清掉。
	for i := 0; i < 100; i++ {
		if err := e.DeleteVector("vec", fmt.Sprintf("k%05d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e2, err := Open(Options{Dir: dir, MemtableSize: 4096, L0Trigger: 2, LevelSize: []int64{32 << 10, 128 << 10, 512 << 10}})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	var count int
	for _, info := range e2.Collections() {
		if info.Name == "vec" {
			count = info.Count
		}
	}
	if got, want := count, n-100; got != want {
		t.Fatalf("重开后向量条数 = %d，期望 %d", got, want)
	}
	hits, err := e2.SearchVectors("vec", make([]float32, dim), 5, 0)
	if err != nil || len(hits) == 0 {
		t.Fatalf("重开后检索失败: %v %v", hits, err)
	}
	for _, h := range hits {
		if h.ID >= "k000000" && h.ID <= "k000099" {
			t.Fatalf("已删除的向量 %s 被复活", h.ID)
		}
	}
}

// 重建索引原来会把整表文档攒进内存；改成流式以后，运行期间的堆峰值
// 不应再跟着「整表正文」走。函数返回后再量是量不出来的（局部变量早就成垃圾了），
// 所以在执行期间用独立 goroutine 采样峰值。
func TestReindexTableStreamingMemory(t *testing.T) {
	// 关掉块缓存（负数）：这条用例要量的是「应用层持有多少」，
	// 64MB 块缓存会把整表正文也留在堆里，量出来的就不是代码的问题。
	e, err := Open(Options{Dir: t.TempDir(), MemtableSize: 4 << 20, L0Trigger: 8,
		LevelSize: []int64{4 << 20, 16 << 20, 64 << 20}, BlockCacheSize: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })

	// 把 GC 调激进：默认 GOGC=100 时堆会先涨到存活量两倍才回收，
	// 量出来的峰值反映的是「分配速率」而不是「真正持有多少」，就没法证明流式。
	oldGC := debug.SetGCPercent(10)
	defer debug.SetGCPercent(oldGC)

	// 整表 32MB。行越大，按条数分页的一页越大：1000 行 × 32KB = 一页整表。
	// 用这个量级，「有没有字节预算」在峰值上差一个数量级，采样抖动盖不住。
	const n = 1000
	const rowBytes = 32 << 10
	blob := strings.Repeat("x", rowBytes)
	for i := 0; i < n; i++ {
		doc := fmt.Sprintf(`{"tag":"t%d","blob":%q}`, i%10, blob)
		if _, err := e.PutRecord("big", fmt.Sprintf("r%05d", i), json.RawMessage(doc)); err != nil {
			t.Fatal(err)
		}
	}

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)

	stop := make(chan struct{})
	done := make(chan uint64, 1)
	go func() {
		var peak uint64
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > peak {
				peak = m.HeapAlloc
			}
			select {
			case <-stop:
				done <- peak
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()

	got, err := e.ReindexTable("big")
	close(stop)
	peak := <-done
	if err != nil {
		t.Fatal(err)
	}
	if got != n {
		t.Fatalf("reindex 处理 %d 行，期望 %d", got, n)
	}

	// 整表正文 ≈ 24MB。峰值超过 12MB 就说明有超过半张表的内容被同时持有。
	if peak > base.HeapAlloc && peak-base.HeapAlloc > 12<<20 {
		t.Fatalf("重建期间堆峰值增长 %d 字节（整表正文 %d 字节）—— 仍在把整表读进内存",
			int64(peak)-int64(base.HeapAlloc), n*rowBytes)
	}
	if q, _ := e.QueryByField("big", "tag", "t3", 100); len(q) == 0 {
		t.Fatal("重建后索引查询为空")
	}
}

// 分页只按条数限流时，大正文表的单页内存与行大小成正比：1000 行 × 1MB 就是一页 1GB。
// 这条用例把「字节预算」钉死：预算 64KB、每行 8KB 时一页最多 8 行，且游标能连续推进到全表读完。
func TestListPageBudgetByBytes(t *testing.T) {
	e := openEngine(t, t.TempDir())
	const n = 40
	const rowBytes = 8192
	blob := strings.Repeat("y", rowBytes)
	for i := 0; i < n; i++ {
		doc := fmt.Sprintf(`{"blob":%q}`, blob)
		if _, err := e.PutRecord("wide", fmt.Sprintf("r%03d", i), json.RawMessage(doc)); err != nil {
			t.Fatal(err)
		}
	}

	const budget = 64 << 10
	after, seen, pages := "", 0, 0
	for {
		p, err := e.listPageBudget("wide", after, 1000, budget)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		bytes := 0
		for _, r := range p.Records {
			bytes += len(r.Doc)
			seen++
		}
		if len(p.Records) > budget/rowBytes+1 {
			t.Fatalf("页 %d 返回 %d 行 ≈ %d 字节，超出预算 %d", pages, len(p.Records), bytes, budget)
		}
		if pages > 200 {
			t.Fatal("翻页不收敛")
		}
		if !p.More || len(p.Records) == 0 {
			break
		}
		after = p.Records[len(p.Records)-1].ID
	}
	if seen != n {
		t.Fatalf("按预算翻页读到 %d 行，期望 %d（漏读或重读）", seen, n)
	}
	if pages < 4 {
		t.Fatalf("预算未生效：%d 行只用了 %d 页", n, pages)
	}
}
