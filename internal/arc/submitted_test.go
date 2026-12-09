package arc

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// 复制端点报的 head 必须覆盖「已经进 WAL 的每一条记录」。
//
// 写路径是「w.append → submitted.Store → applyOps 推进 man.LastTs」，
// 所以 WALSince 能看到 ts=X 的瞬间，man.LastTs 可能还是 X-1。
// 这个窗口就是线上事故的根因：从库已经 apply 到 199599，主库 head 报 199598，
// 复制端点的 after>head 判定把从库当成「被写脏的旧主库」直接踢掉。
//
// 这里用大 value（4KB × 100 键/批）把 applyOps 的拷贝窗口拉长，让观测线程
// 能稳定落在窗口里；断言 SubmittedTs() 永不落后于 WAL 里可见的最大 ts。
func TestSubmittedTsCoversWAL(t *testing.T) {
	db := openTest(t, Options{MemtableSize: 1 << 22})
	val := make([]byte, 4096)
	if _, err := db.Put("seed", []byte("x")); err != nil {
		t.Fatal(err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	var lastSeen atomic.Uint64
	var behind atomic.Uint64

	wg.Add(1)
	go func() { // 观测线程：只认 WAL 里真实存在的记录
		defer wg.Done()
		var after uint64
		for !stop.Load() {
			recs, err := db.WALSince(after, 256)
			if err != nil {
				t.Errorf("WALSince: %v", err)
				return
			}
			if len(recs) == 0 {
				continue
			}
			last := recs[len(recs)-1].Ts
			after = last
			lastSeen.Store(last)
			if got := db.SubmittedTs(); got < last {
				behind.Add(1)
				t.Errorf("SubmittedTs()=%d is behind a record already visible in WAL (ts=%d)", got, last)
				return
			}
		}
	}()

	puts := make(map[string][]byte, 100)
	for batch := 0; batch < 40; batch++ {
		for i := 0; i < 100; i++ {
			puts[fmt.Sprintf("k%03d-%03d", batch, i)] = val
		}
		if _, err := db.WriteBatch(puts, nil); err != nil {
			t.Fatalf("WriteBatch: %v", err)
		}
	}
	stop.Store(true)
	wg.Wait()

	if behind.Load() != 0 {
		t.Fatalf("%d observation(s) saw SubmittedTs behind the WAL", behind.Load())
	}
	if lastSeen.Load() == 0 {
		t.Fatal("observer never saw a WAL record; test setup is broken")
	}
	// 安静下来之后两个水位必须收敛到同一个值。
	if err := db.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	if s, l := db.SubmittedTs(), db.LastTs(); s != l {
		t.Fatalf("idle: SubmittedTs=%d LastTs=%d, want equal", s, l)
	}
}
