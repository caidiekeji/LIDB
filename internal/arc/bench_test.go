package arc

import (
	"fmt"
	"math/rand"
	"testing"
)

func benchDB(b *testing.B, opts Options) *DB {
	b.Helper()
	opts.Dir = b.TempDir()
	db, err := Open(opts.Dir, opts)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	return db
}

// BenchmarkPutParallel 测写入吞吐：写路径由 writeMu 串行化，这里同时给出并发下的真实数字。
func BenchmarkPutParallel(b *testing.B) {
	db := benchDB(b, Options{})
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			key := fmt.Sprintf("k%08d", i)
			if _, err := db.Put(key, []byte("value-0123456789")); err != nil {
				b.Fatal(err)
			}
			i++
		}
	})
}

// BenchmarkGetParallel 测点读吞吐：纯内存表命中路径。
func BenchmarkGetParallel(b *testing.B) {
	db := benchDB(b, Options{MemtableSize: 1 << 30})
	for i := 0; i < 10000; i++ {
		if _, err := db.Put(fmt.Sprintf("k%08d", i), []byte("value-0123456789")); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		r := rand.New(rand.NewSource(1))
		for pb.Next() {
			key := fmt.Sprintf("k%08d", r.Intn(10000))
			if _, err := db.Get(key); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkGetSST 测冷读：数据全在 SSTable，命中布隆过滤器 + 索引二分 + 块内扫描。
func BenchmarkGetSST(b *testing.B) {
	db := benchDB(b, Options{MemtableSize: 1024, L0Trigger: 1 << 20, LevelSize: []int64{1 << 30}})
	for i := 0; i < 10000; i++ {
		if _, err := db.Put(fmt.Sprintf("k%08d", i), []byte("value-0123456789")); err != nil {
			b.Fatal(err)
		}
	}
	if db.Stats().SSTFiles == 0 {
		b.Fatal("no sstables")
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		r := rand.New(rand.NewSource(2))
		for pb.Next() {
			key := fmt.Sprintf("k%08d", r.Intn(10000))
			if _, err := db.Get(key); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkScanRange 测范围扫描：流式归并，不再把全部条目物化。
func BenchmarkScanRange(b *testing.B) {
	db := benchDB(b, Options{MemtableSize: 4096, L0Trigger: 2, LevelSize: []int64{64 << 10, 256 << 10}})
	for i := 0; i < 20000; i++ {
		if _, err := db.Put(fmt.Sprintf("k%08d", i), []byte("value-0123456789")); err != nil {
			b.Fatal(err)
		}
	}
	start, end := fmt.Sprintf("k%08d", 10000), fmt.Sprintf("k%08d", 11000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		kv, err := db.NewSnapshot().Scan(start, end, 0)
		if err != nil {
			b.Fatal(err)
		}
		if len(kv) != 1000 {
			b.Fatalf("got %d keys", len(kv))
		}
	}
}

// BenchmarkGetCompacted 测正常压实配置下的冷读：文件数受控，布隆过滤只探少数文件。
func BenchmarkGetCompacted(b *testing.B) {
	db := benchDB(b, Options{MemtableSize: 4096, L0Trigger: 4,
		LevelSize: []int64{256 << 10, 1 << 20, 4 << 20}, BlockCacheSize: 32 << 20})
	for i := 0; i < 20000; i++ {
		if _, err := db.Put(fmt.Sprintf("k%08d", i), []byte("value-0123456789")); err != nil {
			b.Fatal(err)
		}
	}
	st := db.Stats()
	b.Logf("levels=%v compactions=%d", st.LevelFiles, st.Compactions)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		r := rand.New(rand.NewSource(3))
		for pb.Next() {
			key := fmt.Sprintf("k%08d", r.Intn(20000))
			if _, err := db.Get(key); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkPutSync 测同步写（每次提交要求落盘）下的并发写吞吐。
func BenchmarkPutSync(b *testing.B) {
	db := benchDB(b, Options{SyncWrites: true, MemtableSize: 1 << 20})
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if _, err := db.Put(fmt.Sprintf("k%08d-%d", i, rand.Intn(1000)), []byte("value")); err != nil {
				b.Fatal(err)
			}
			i++
		}
	})
	b.StopTimer()
	_, syncs := db.wal.stats()
	b.Logf("提交 %d 次，fsync %d 次，合并比 %.1fx", b.N, syncs, float64(b.N)/float64(syncs+1))
}
