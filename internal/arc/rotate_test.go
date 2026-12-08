package arc

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// 在线轮换：旧钥写的数据，带着新旧两把钥启动后轮换一次，
// 之后只用新钥必须能打开并读到同样的数据；旧钥必须已经解不开新文件。
func TestRotateKeyOnline(t *testing.T) {
	dir := t.TempDir()
	oldKey := testKey(t, 1)
	newKey := testKey(t, 2)

	// 1) 用旧钥建库并写数据，刷成 SST。
	d, err := Open(dir, Options{EncryptionKey: oldKey, MemtableSize: 1 << 10})
	if err != nil {
		t.Fatal(err)
	}
	const n = 500
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("d|docs|doc-%04d", i)
		if _, err := d.Put(id, []byte(fmt.Sprintf(`{"n":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// 2) 新 + 旧两把钥打开，轮换。
	opts := Options{EncryptionKey: newKey, EncryptionOldKeys: [][]byte{oldKey}, MemtableSize: 1 << 10}
	d, err = Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := d.Rotate()
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if rep.Files == 0 || !rep.WALRolled {
		t.Fatalf("rotate report looks empty: %+v", rep)
	}
	// 轮换中写入的数据也必须是新钥（否则只给新钥时读不到）
	if _, err := d.Put("d|docs|doc-after", []byte(`{"n":-1}`)); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// 3) 只给新钥（不带旧钥）：必须能打开、数据完整、轮换期间写的也在。
	d, err = Open(dir, Options{EncryptionKey: newKey, MemtableSize: 1 << 10})
	if err != nil {
		t.Fatalf("open with new key only: %v", err)
	}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("d|docs|doc-%04d", i)
		if _, err := d.Get(id); err != nil {
			t.Fatalf("get %s after rotate: %v", id, err)
		}
	}
	if _, err := d.Get("d|docs|doc-after"); err != nil {
		t.Fatalf("row written during rotate is lost: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// 4) 只用旧钥：必须打不开（旧钥解不了新文件），且不能静默读到半截。
	if d, err := Open(dir, Options{EncryptionKey: oldKey}); err == nil {
		d.Close()
		t.Fatal("old key still opens the rotated directory")
	}

	// 5) 轮换后目录里不该再有旧 keyID 的 SST/WAL 残留。
	assertNoKeyID(t, dir, keyIDOf(t, oldKey))
}

// 重复轮换是幂等的：没有旧钥时什么都不做，不会重写一遍。
func TestRotateNoOldKey(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t, 3)
	d, err := Open(dir, Options{EncryptionKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	rep, err := d.Rotate()
	if err != nil {
		t.Fatal(err)
	}
	if !rep.NoOldKey || rep.Files != 0 {
		t.Fatalf("rotate without old key should be a no-op: %+v", rep)
	}
}

func keyIDOf(t *testing.T, key []byte) uint64 {
	t.Helper()
	b, err := newCipherBox(key)
	if err != nil {
		t.Fatal(err)
	}
	return b.keyID
}

// assertNoKeyID 扫描目录里所有文件，确认没有哪个加密文件还带着旧 keyID。
func assertNoKeyID(t *testing.T, dir string, oldID uint64) {
	t.Helper()
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil || len(b) < 64 {
			return nil
		}
		for _, off := range []int{8, vecSegKeyOff} {
			if len(b) >= off+8 && keyIDAt(b, off) == oldID {
				t.Fatalf("%s still carries the old keyID at +%d", path, off)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func keyIDAt(b []byte, off int) uint64 {
	var v uint64
	for i := 0; i < 8; i++ {
		v |= uint64(b[off+i]) << (8 * i)
	}
	return v
}
