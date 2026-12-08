package arc

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestBlockCache 验证块缓存命中后数据仍然正确，且缓存淘汰不会导致读到错块。
func TestBlockCache(t *testing.T) {
	db := openTest(t, Options{
		MemtableSize:   1024,
		L0Trigger:      1 << 20,
		LevelSize:      []int64{1 << 30},
		BlockCacheSize: 8 << 10, // 只能放两个块，必然会淘汰
	})
	val := bytes.Repeat([]byte("x"), 300)
	const n = 400
	for i := 0; i < n; i++ {
		if _, err := db.Put(fmt.Sprintf("k%04d", i), val); err != nil {
			t.Fatal(err)
		}
	}
	if db.Stats().SSTFiles == 0 {
		t.Fatal("expected sstables")
	}
	for round := 0; round < 2; round++ {
		for i := 0; i < n; i++ {
			v, err := db.Get(fmt.Sprintf("k%04d", i))
			if err != nil || len(v) != len(val) {
				t.Fatalf("round %d k%04d len=%d err=%v", round, i, len(v), err)
			}
		}
	}
	st := db.Stats()
	if st.CacheHits == 0 {
		t.Fatalf("cache never hit: %+v", st)
	}
	if st.CacheBytes > 8<<10 {
		t.Fatalf("cache exceeded limit: %d", st.CacheBytes)
	}
	t.Logf("cache hits=%d misses=%d bytes=%d", st.CacheHits, st.CacheMisses, st.CacheBytes)
}

// TestScanMergesVersions 遍历多层、多个版本与墓碑混合的扫描路径。
func TestScanMergesVersions(t *testing.T) {
	db := openTest(t, Options{
		MemtableSize:   512,
		L0Trigger:      2,
		LevelSize:      []int64{8 << 10, 32 << 10, 64 << 10},
		BlockCacheSize: 16 << 10,
	})
	const n = 300
	for i := 0; i < n; i++ {
		if _, err := db.Put(fmt.Sprintf("k%03d", i), []byte("v1")); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < n; i += 3 {
		if _, err := db.Put(fmt.Sprintf("k%03d", i), []byte("v2")); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < n; i += 10 {
		if _, err := db.Delete(fmt.Sprintf("k%03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	kv, err := db.NewSnapshot().Scan("", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	for i := 0; i < n; i++ {
		if i%10 != 0 {
			want++
		}
	}
	if len(kv) != want {
		t.Fatalf("scan returned %d keys, want %d", len(kv), want)
	}
	for _, p := range kv {
		var idx int
		if _, err := fmt.Sscanf(p.Key, "k%03d", &idx); err != nil {
			t.Fatalf("bad key %q", p.Key)
		}
		if idx%10 == 0 {
			t.Fatalf("deleted key %s leaked into scan", p.Key)
		}
		expect := "v1"
		if idx%3 == 0 {
			expect = "v2"
		}
		if string(p.Value) != expect {
			t.Fatalf("%s = %q, want %s", p.Key, p.Value, expect)
		}
	}
	// 范围 + limit 组合
	kv, err = db.NewSnapshot().Scan("k010", "k020", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(kv) != 3 || kv[0].Key != "k011" || kv[2].Key != "k013" {
		t.Fatalf("range scan = %+v", kv)
	}
}

// TestIncrementalCompactionInvariants 检验「每次只搬一个文件」的压实不会破坏
// L1+ 的键区间不重叠不变量，也不会丢数据。
func TestIncrementalCompactionInvariants(t *testing.T) {
	db := openTest(t, Options{
		MemtableSize:   1024,
		L0Trigger:      2,
		LevelSize:      []int64{8 << 10, 24 << 10, 64 << 10},
		BlockCacheSize: 32 << 10,
	})
	val := bytes.Repeat([]byte("v"), 40)
	const n = 3000
	for i := 0; i < n; i++ {
		if _, err := db.Put(fmt.Sprintf("key%05d", i), val); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < n; i += 7 {
		if _, err := db.Delete(fmt.Sprintf("key%05d", i)); err != nil {
			t.Fatal(err)
		}
	}

	// 必须在锁内深拷贝：只复制 slice 头会在后台压实原地改写底层数组时读到半成品状态。
	db.mu.RLock()
	levels := make([][]*sstReader, len(db.levels))
	for i := range db.levels {
		levels[i] = append([]*sstReader(nil), db.levels[i]...)
	}
	db.mu.RUnlock()

	if db.Stats().Compactions == 0 {
		t.Fatal("expected compactions to run")
	}
	for lvl := 1; lvl < len(levels); lvl++ {
		for i := 1; i < len(levels[lvl]); i++ {
			if levels[lvl][i-1].largest >= levels[lvl][i].smallest {
				t.Fatalf("level %d files overlap: %s..%s vs %s..%s", lvl,
					levels[lvl][i-1].smallest, levels[lvl][i-1].largest,
					levels[lvl][i].smallest, levels[lvl][i].largest)
			}
		}
	}
	for i := 0; i < n; i++ {
		_, err := db.Get(fmt.Sprintf("key%05d", i))
		if i%7 == 0 {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("key%05d should be deleted, got %v", i, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("key%05d lost after compaction: %v", i, err)
		}
	}
	st := db.Stats()
	t.Logf("levels=%v compactions=%d compact_ms=%d cache_hit=%d miss=%d",
		st.LevelFiles, st.Compactions, st.CompactMs, st.CacheHits, st.CacheMisses)
}

// TestGroupCommit 验证并发提交共用 fsync：同步写模式下，实际 fsync 次数应远少于提交次数。
func TestGroupCommit(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, Options{Dir: dir, SyncWrites: true})
	if err != nil {
		t.Fatal(err)
	}
	const workers, perWorker = 8, 50
	db.wal.syncLatency = 200 * time.Microsecond // 模拟慢盘，让合批窗口可见
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				if _, err := db.Put(fmt.Sprintf("w%d:%03d", w, i), []byte("v")); err != nil {
					t.Errorf("put: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	total := workers * perWorker
	_, syncs := db.wal.stats()
	if syncs > int64(total)/2 {
		t.Fatalf("组提交没生效：%d 次提交触发 %d 次 fsync", total, syncs)
	}
	t.Logf("提交 %d 次，实际 fsync %d 次，合并比 %.1fx", total, syncs, float64(total)/float64(syncs))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// 同步写模式下返回即代表已落盘，重开必须全部可读。
	db2, err := Open(dir, Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	for w := 0; w < workers; w++ {
		for i := 0; i < perWorker; i++ {
			if _, err := db2.Get(fmt.Sprintf("w%d:%03d", w, i)); err != nil {
				t.Fatalf("w%d:%03d lost after reopen: %v", w, i, err)
			}
		}
	}
}

// TestWaitIdleFlushes 验证后台维护与显式检查点的语义：写入返回后不一定已刷盘，
// 但 WaitIdle 之后必须已经落到 SSTable。
func TestWaitIdleFlushes(t *testing.T) {
	db := openTest(t, Options{MemtableSize: 1 << 20, L0Trigger: 4})
	for i := 0; i < 100; i++ {
		if _, err := db.Put(fmt.Sprintf("k%03d", i), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	if got := db.Stats().SSTFiles; got == 0 {
		t.Fatalf("WaitIdle 之后仍没有 SSTable")
	}
	for i := 0; i < 100; i++ {
		if _, err := db.Get(fmt.Sprintf("k%03d", i)); err != nil {
			t.Fatalf("k%03d: %v", i, err)
		}
	}
}
