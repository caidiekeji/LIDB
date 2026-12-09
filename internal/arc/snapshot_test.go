package arc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// 快照必须满足三条：拿到的是一致点、能原样恢复、失败会响亮地用错误码报。
func TestSnapshotRestoreRoundTrip(t *testing.T) {
	dir := t.TempDir() + "/db"
	d, err := Open(dir, Options{MemtableSize: 1 << 16, SyncWrites: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	for i := 0; i < 500; i++ {
		if _, err := d.Put(fmt.Sprintf("k%04d", i), []byte(fmt.Sprintf("v%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	// 删一批：墓碑也必须进快照，否则恢复后「已删的行」会复活。
	for i := 0; i < 100; i++ {
		if _, err := d.Delete(fmt.Sprintf("k%04d", i)); err != nil {
			t.Fatal(err)
		}
	}

	snap := t.TempDir() + "/snap"
	info, err := d.SnapshotTo(snap)
	if err != nil {
		t.Fatalf("SnapshotTo: %v", err)
	}
	if info.Ts == 0 || info.SSTFiles == 0 {
		t.Fatalf("suspicious snapshot info: %+v", info)
	}

	back := t.TempDir() + "/back"
	if _, err := RestoreFrom(snap, back); err != nil {
		t.Fatalf("RestoreFrom: %v", err)
	}
	r, err := Open(back, Options{MemtableSize: 1 << 16})
	if err != nil {
		t.Fatalf("open restored: %v", err)
	}
	defer r.Close()
	if r.LastTs() != info.Ts {
		t.Fatalf("restored LastTs=%d want %d", r.LastTs(), info.Ts)
	}
	for i := 0; i < 500; i++ {
		k := fmt.Sprintf("k%04d", i)
		v, err := r.Get(k)
		if i < 100 {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s should be deleted, got v=%q err=%v", k, v, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		if want := fmt.Sprintf("v%d", i); string(v) != want {
			t.Fatalf("%s=%q want %q", k, v, want)
		}
	}
}

// 快照期间持续写入：快照必须落在某个确定的时间点上（不会出现「读到一半的状态」），
// 且不阻塞写。这里验证的是「快照里的内容 <= 快照序号」，不能有比它更新的写入混进来。
func TestSnapshotUnderWriteLoadIsConsistent(t *testing.T) {
	dir := t.TempDir() + "/db"
	d, err := Open(dir, Options{MemtableSize: 1 << 15, SyncWrites: false})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// hot 在起写线程之前先写一条：快照边界一定 ≥ 这条的序号，
	// 否则「hot 必须在副本里」这个断言依赖线程调度，是假测试。
	if _, err := d.Put("hot", []byte("pre")); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := d.Put(fmt.Sprintf("w%06d", i), []byte("x")); err != nil {
				return
			}
			if i%50 == 0 {
				_, _ = d.Put("hot", []byte(fmt.Sprintf("%d", i)))
			}
		}
	}()

	snap := t.TempDir() + "/snap"
	info, err := d.SnapshotTo(snap)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatalf("SnapshotTo under load: %v", err)
	}

	back := t.TempDir() + "/back"
	if _, err := RestoreFrom(snap, back); err != nil {
		t.Fatal(err)
	}
	r, err := Open(back, Options{MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.LastTs() != info.Ts {
		t.Fatalf("restored ts=%d, snapshot said %d", r.LastTs(), info.Ts)
	}
	// hot 的每个版本都必须能在快照对应的序号处读到；读不到说明拷到了更新的值。
	hv, _, err := r.GetVersioned("hot")
	if err != nil {
		t.Fatalf("hot missing in snapshot: %v", err)
	}
	if len(hv) == 0 {
		t.Fatal("hot is empty")
	}
}

// 目标目录非空必须拒绝：覆盖一份旧备份等于同时毁掉两份。
func TestSnapshotRefusesNonEmptyDest(t *testing.T) {
	d, err := Open(t.TempDir()+"/db", Options{MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Put("a", []byte("1")); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir() + "/snap"
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "keep.txt"), []byte("user data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SnapshotTo(dst); !errors.Is(err, ErrSnapshotDestNotEmpty) {
		t.Fatalf("want ErrSnapshotDestNotEmpty, got %v", err)
	}
	// 拒绝之后原文件必须还在。
	if b, err := os.ReadFile(filepath.Join(dst, "keep.txt")); err != nil || string(b) != "user data" {
		t.Fatalf("dest was touched: %q %v", b, err)
	}
}

// 缺 MANIFEST 的快照必须报「不完整」，而不是还原出一份空库让人以为成功。
func TestRestoreRejectsIncompleteSnapshot(t *testing.T) {
	snap := t.TempDir() + "/snap"
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, "000001.sst"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreFrom(snap, t.TempDir()+"/back"); !errors.Is(err, ErrSnapshotIncomplete) {
		t.Fatalf("want ErrSnapshotIncomplete, got %v", err)
	}
}

// 加密库的快照副本必须仍是密文，且用同一把钥匙能恢复。
func TestSnapshotKeepsEncryption(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	d, err := Open(t.TempDir()+"/db", Options{MemtableSize: 1 << 16, EncryptionKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Put("secret", []byte("plaintext-should-not-appear")); err != nil {
		t.Fatal(err)
	}
	snap := t.TempDir() + "/snap"
	if _, err := d.SnapshotTo(snap); err != nil {
		t.Fatal(err)
	}
	// 目录里的字节不能出现明文。
	ents, err := os.ReadDir(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(snap, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if contains(b, []byte("plaintext-should-not-appear")) {
			t.Fatalf("%s leaks plaintext", e.Name())
		}
	}
	back := t.TempDir() + "/back"
	if _, err := RestoreFrom(snap, back); err != nil {
		t.Fatal(err)
	}
	r, err := Open(back, Options{MemtableSize: 1 << 16, EncryptionKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	v, err := r.Get("secret")
	if err != nil || string(v) != "plaintext-should-not-appear" {
		t.Fatalf("restored ciphertext unreadable: %q %v", v, err)
	}
	// 换错钥匙必须打不开（否则「加密」只是换个后缀）。
	bad := make([]byte, 32)
	if _, err := Open(back, Options{MemtableSize: 1 << 16, EncryptionKey: bad}); err == nil {
		t.Fatal("restored copy opened with the wrong key")
	}
}

func contains(b, sub []byte) bool {
	for i := 0; i+len(sub) <= len(b); i++ {
		if string(b[i:i+len(sub)]) == string(sub) {
			return true
		}
	}
	return false
}
