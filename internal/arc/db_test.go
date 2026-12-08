package arc

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
)

func openTest(t *testing.T, opts Options) *DB {
	t.Helper()
	if opts.Dir == "" {
		opts.Dir = t.TempDir()
	}
	db, err := Open(opts.Dir, opts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestPutGetDelete(t *testing.T) {
	db := openTest(t, Options{})

	if _, err := db.Put("user:1", []byte("alice")); err != nil {
		t.Fatalf("put: %v", err)
	}
	v, err := db.Get("user:1")
	if err != nil || string(v) != "alice" {
		t.Fatalf("get = %q, %v", v, err)
	}

	if _, err := db.Put("user:1", []byte("alice2")); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	v, err = db.Get("user:1")
	if err != nil || string(v) != "alice2" {
		t.Fatalf("get after overwrite = %q, %v", v, err)
	}

	if _, err := db.Delete("user:1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := db.Get("user:1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get deleted: want ErrNotFound, got %v", err)
	}
}

func TestSnapshotIsolation(t *testing.T) {
	db := openTest(t, Options{})
	if _, err := db.Put("k", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	snap := db.NewSnapshot()
	if _, err := db.Put("k", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Delete("k"); err != nil {
		t.Fatal(err)
	}
	v, err := snap.Get("k")
	if err != nil || string(v) != "v1" {
		t.Fatalf("snapshot read = %q, %v; want v1", v, err)
	}
	if _, err := db.Get("k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("latest should be deleted, got %v", err)
	}
}

func TestRecoveryFromWAL(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if _, err := db.Put(fmt.Sprintf("k%03d", i), []byte(strconv.Itoa(i))); err != nil {
			t.Fatal(err)
		}
	}
	// 不刷盘直接关闭：只能依赖 WAL 恢复。
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db2, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	for i := 0; i < 200; i++ {
		v, err := db2.Get(fmt.Sprintf("k%03d", i))
		if err != nil || string(v) != strconv.Itoa(i) {
			t.Fatalf("recovered k%03d = %q, %v", i, v, err)
		}
	}
}

func TestFlushCompactionAndScan(t *testing.T) {
	db := openTest(t, Options{MemtableSize: 1024, L0Trigger: 2, LevelSize: []int64{16 << 10, 64 << 10}})
	const n = 600
	for i := 0; i < n; i++ {
		if _, err := db.Put(fmt.Sprintf("doc:%04d", i), bytes.Repeat([]byte("x"), 64)); err != nil {
			t.Fatal(err)
		}
	}
	// 覆盖写 + 删除，检验压实后版本正确性。
	for i := 0; i < n; i += 2 {
		if _, err := db.Put(fmt.Sprintf("doc:%04d", i), []byte("updated")); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i < n; i += 3 {
		if _, err := db.Delete(fmt.Sprintf("doc:%04d", i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < n; i++ {
		v, err := db.Get(fmt.Sprintf("doc:%04d", i))
		switch {
		case i%3 == 1: // 删除集合：i ≡ 1 (mod 3)
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("doc:%04d should be deleted, got %v", i, err)
			}
		case i%2 == 0:
			if err != nil || string(v) != "updated" {
				t.Fatalf("doc:%04d = %q, %v", i, v, err)
			}
		default:
			if err != nil || len(v) != 64 {
				t.Fatalf("doc:%04d len=%d err=%v", i, len(v), err)
			}
		}
	}

	rows, err := db.NewSnapshot().Scan("doc:", "doc:", 0)
	if err != nil || len(rows) != 0 {
		t.Fatalf("empty range scan: %d rows, %v", len(rows), err)
	}
	rows, err = db.NewSnapshot().Scan("doc:0000", "doc:0100", 0)
	if err != nil {
		t.Fatal(err)
	}
	last := ""
	for _, kv := range rows {
		if kv.Key <= last {
			t.Fatalf("scan not sorted: %s after %s", kv.Key, last)
		}
		last = kv.Key
	}
	if len(rows) == 0 || len(rows) > 100 {
		t.Fatalf("range scan size = %d", len(rows))
	}
	st := db.Stats()
	if st.SSTFiles == 0 {
		t.Fatalf("expected sst files after compaction, got %+v", st)
	}
}

func TestConcurrentReadersWriters(t *testing.T) {
	db := openTest(t, Options{MemtableSize: 8 << 10, SyncWrites: false})
	var wg sync.WaitGroup
	keys := 50
	writers := 4
	perWriter := 200

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				k := fmt.Sprintf("w%d:%04d", id, i%keys)
				if _, err := db.Put(k, []byte(strconv.Itoa(i))); err != nil {
					t.Errorf("put: %v", err)
					return
				}
			}
		}(w)
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				snap := db.NewSnapshot()
				rows, err := snap.Scan("w", "x", 100)
				if err != nil {
					t.Errorf("scan: %v", err)
					return
				}
				_ = rows
			}
		}()
	}
	wg.Wait()

	for w := 0; w < writers; w++ {
		for i := 0; i < keys; i++ {
			if _, err := db.Get(fmt.Sprintf("w%d:%04d", w, i)); err != nil {
				t.Fatalf("final read w%d:%04d: %v", w, i, err)
			}
		}
	}
}

// TestReopenAfterCompaction 验证崩溃恢复：SST 已刷盘并压实后重开，数据与删除标记都要正确。
func TestReopenAfterCompaction(t *testing.T) {
	dir := t.TempDir()
	opts := Options{
		Dir:          dir,
		MemtableSize: 2048,
		L0Trigger:    2,
		LevelSize:    []int64{16 << 10, 64 << 10, 256 << 10},
	}
	db, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	const n = 800
	for i := 0; i < n; i++ {
		if _, err := db.Put(fmt.Sprintf("k%05d", i), bytes.Repeat([]byte("v"), 80)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < n; i += 5 {
		if _, err := db.Delete(fmt.Sprintf("k%05d", i)); err != nil {
			t.Fatal(err)
		}
	}
	st := db.Stats()
	if st.SSTFiles == 0 {
		t.Fatalf("expected flushed sstables, got %+v", st)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db2, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	for i := 0; i < n; i++ {
		_, err := db2.Get(fmt.Sprintf("k%05d", i))
		if i%5 == 0 {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("k%05d should stay deleted after reopen, got %v", i, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("k%05d lost after reopen: %v", i, err)
		}
	}
	kv, err := db2.NewSnapshot().Scan("k00000", "k00100", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(kv) != 80 {
		t.Fatalf("scan after reopen: want 80 visible keys in [k00000,k00100), got %d", len(kv))
	}
}

// TestCompactionChurn 在持续压实下并发读写，配合 -race 检验读者生命周期与索引一致性。
func TestCompactionChurn(t *testing.T) {
	db := openTest(t, Options{
		MemtableSize: 2048,
		L0Trigger:    2,
		LevelSize:    []int64{16 << 10, 64 << 10, 256 << 10},
	})
	const writers, readers, perWriter = 4, 3, 300
	var wgW, wgR sync.WaitGroup
	stop := make(chan struct{})

	for w := 0; w < writers; w++ {
		wgW.Add(1)
		go func(w int) {
			defer wgW.Done()
			key := fmt.Sprintf("w%d", w)
			for i := 0; i < perWriter; i++ {
				if _, err := db.Put(key, []byte(strconv.Itoa(i))); err != nil {
					t.Errorf("put: %v", err)
					return
				}
			}
		}(w)
	}
	for r := 0; r < readers; r++ {
		wgR.Add(1)
		go func() {
			defer wgR.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := db.Get("w0"); err != nil && !errors.Is(err, ErrNotFound) {
					t.Errorf("get: %v", err)
					return
				}
				if _, err := db.NewSnapshot().Scan("w0", "w9", 0); err != nil {
					t.Errorf("scan: %v", err)
					return
				}
			}
		}()
	}

	wgW.Wait()
	close(stop)
	wgR.Wait()

	for w := 0; w < writers; w++ {
		v, err := db.Get(fmt.Sprintf("w%d", w))
		if err != nil || string(v) != strconv.Itoa(perWriter-1) {
			t.Fatalf("w%d = %q, %v", w, v, err)
		}
	}
}

// TestRecoverySurvivesSecondRestart 守住一个真实出现过的丢数据缺陷：
// 回放 WAL 后未落盘就删掉旧 WAL，导致「重启一次正常、再重启一次数据消失」。
func TestRecoverySurvivesSecondRestart(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Dir: dir}
	for round := 0; round < 3; round++ {
		db, err := Open(dir, opts)
		if err != nil {
			t.Fatalf("round %d open: %v", round, err)
		}
		v, err := db.Get("persist:key")
		if round == 0 {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("fresh db should be empty, got %v", err)
			}
			if _, err := db.Put("persist:key", []byte("v1")); err != nil {
				t.Fatal(err)
			}
		} else if err != nil || string(v) != "v1" {
			t.Fatalf("round %d lost data: %q, %v", round, v, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
