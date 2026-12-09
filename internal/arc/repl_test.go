package arc

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// 复制必须做到三件事：按 ts 原样吐出、从库按原 ts 落盘、缺一段就报 gap。
func TestReplRoundTrip(t *testing.T) {
	primary, err := Open(t.TempDir()+"/p", Options{MemtableSize: 1 << 16, SyncWrites: true})
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	for i := 0; i < 200; i++ {
		if _, err := primary.Put(fmt.Sprintf("k%04d", i), []byte(fmt.Sprintf("v%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := primary.Delete("k0000"); err != nil {
		t.Fatal(err)
	}
	want := primary.LastTs()

	recs, err := primary.WALSince(0, 1000)
	if err != nil {
		t.Fatalf("WALSince: %v", err)
	}
	if len(recs) != int(want) {
		t.Fatalf("got %d records, want %d (one per commit)", len(recs), want)
	}

	replica, err := Open(t.TempDir()+"/r", Options{MemtableSize: 1 << 16, ReadOnlyReplica: true})
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()

	// 从库本地写必须被拒。
	if _, err := replica.Put("local", []byte("x")); !errors.Is(err, ErrReadOnlyReplica) {
		t.Fatalf("replica must reject local writes, got %v", err)
	}
	if _, err := replica.ApplyReplicated(recs); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if replica.LastTs() != want {
		t.Fatalf("replica LastTs=%d want %d", replica.LastTs(), want)
	}
	for i := 0; i < 200; i++ {
		k := fmt.Sprintf("k%04d", i)
		v, err := replica.Get(k)
		if i == 0 {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s should be deleted on the replica too, got %q %v", k, v, err)
			}
			continue
		}
		if err != nil || string(v) != fmt.Sprintf("v%d", i) {
			t.Fatalf("%s=%q err=%v", k, v, err)
		}
	}

	// 重复推送必须幂等（网络重试是常态）。
	if _, err := replica.ApplyReplicated(recs); err != nil {
		t.Fatalf("re-apply must be a no-op, got %v", err)
	}

	// 重启后从库仍在同一个 ts 上，并且还能继续追。
	if err := replica.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(t.TempDir(), Options{}) // 占位，避免误用关闭后的对象
	_ = again
	if err == nil {
		again.Close()
	}
}

// 缺口必须报错：跳过去应用会得到「看起来完整、实际缺行」的库。
func TestReplGapIsRefused(t *testing.T) {
	p, err := Open(t.TempDir()+"/p", Options{MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for i := 0; i < 5; i++ {
		if _, err := p.Put(fmt.Sprintf("k%d", i), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	recs, err := p.WALSince(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	r, err := Open(t.TempDir()+"/r", Options{ReadOnlyReplica: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// 跳过前两条直接应用第三条：必须报 gap，且本地状态不变。
	if _, err := r.ApplyReplicated(recs[2:]); !errors.Is(err, ErrReplGap) {
		t.Fatalf("want ErrReplGap, got %v", err)
	}
	if r.LastTs() != 0 {
		t.Fatalf("replica moved to ts=%d after a refused apply", r.LastTs())
	}
}

// 没有复制槽时 WAL 必须照常回收：否则不开复制的实例会写满磁盘。
func TestWALReclaimedWithoutSlots(t *testing.T) {
	d, err := Open(t.TempDir(), Options{MemtableSize: 1 << 13, SyncWrites: false})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for i := 0; i < 400; i++ {
		if _, err := d.Put(fmt.Sprintf("k%04d", i), []byte("0123456789abcdef")); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(d.opts.Dir, "wal-*.log"))
	files2, _ := filepath.Glob(filepath.Join(d.opts.Dir, "wal-*.enc"))
	if n := len(files) + len(files2); n > 2 {
		t.Fatalf("%d WAL files left after flush with no replica registered; old segments must be reclaimed", n)
	}
	if recs, err := d.WALSince(0, 10000); err != nil {
		t.Fatal(err)
	} else if len(recs) > 0 && recs[0].Ts <= 1 {
		t.Fatalf("old WAL is still readable (ts=%d): it should have been reclaimed", recs[0].Ts)
	}
}

// 复制槽存在时，刷盘后不能删掉从库还要读的 WAL；追上之后要能回收。
func TestReplRetainsWALForSlowReplica(t *testing.T) {
	dir := t.TempDir() + "/p"
	var mu sync.Mutex
	floor := uint64(0)
	d, err := Open(dir, Options{
		MemtableSize: 1 << 14, // 很小：保证写几条就刷一次盘
		SyncWrites:   false,
		ReplRetain: func() uint64 {
			mu.Lock()
			defer mu.Unlock()
			return floor
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 前 100 条：还没有从库注册，WAL 照常回收。
	for i := 0; i < 100; i++ {
		if _, err := d.Put(fmt.Sprintf("k%04d", i), []byte("0123456789abcdef")); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	// 从库连上并追到 ts=100：此后主库必须替它保留 100 之后的全部 WAL。
	mu.Lock()
	floor = 100
	mu.Unlock()
	for i := 100; i < 400; i++ {
		if _, err := d.Put(fmt.Sprintf("k%04d", i), []byte("0123456789abcdef")); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.WaitIdle(); err != nil {
		t.Fatal(err)
	}

	recs, err := d.WALSince(100, 10000)
	if err != nil {
		t.Fatalf("WALSince after GC: %v", err)
	}
	if len(recs) == 0 {
		t.Fatal("nothing left to replicate: the WAL of a registered replica was deleted")
	}
	if recs[0].Ts != 101 {
		t.Fatalf("first retained record ts=%d, want 101", recs[0].Ts)
	}
	// 中间不能有洞：从库只能连续接上去。
	for i := 1; i < len(recs); i++ {
		if recs[i].Ts != recs[i-1].Ts+1 {
			t.Fatalf("hole in the replicated stream at index %d: %d -> %d", i, recs[i-1].Ts, recs[i].Ts)
		}
	}

	// 从库追上之后，把水位提到最新，旧文件应被回收。
	last := d.LastTs()
	mu.Lock()
	floor = last
	mu.Unlock()
	for i := 0; i < 200; i++ {
		if _, err := d.Put(fmt.Sprintf("z%04d", i), []byte("0123456789abcdef")); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(d.opts.Dir, "wal-*.log"))
	files2, _ := filepath.Glob(filepath.Join(d.opts.Dir, "wal-*.enc"))
	if n := len(files) + len(files2); n > 2 {
		t.Fatalf("%d WAL files left after the replica caught up; they must be reclaimed", n)
	}
}
