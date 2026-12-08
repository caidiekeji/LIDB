package arc

import (
	"fmt"
	"os"
	"testing"
)

// 0.16.x 的 ARCSST03 老文件（索引/布隆块没有 flag 字节）必须仍能读：
// 生产库从 0.16.0 升到 0.17.0 时就是这批文件，按新格式解析会报
// "index: unknown meta flag N"，整个库打不开。
func TestLegacySSTRead(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/old.sst"
	w, err := newSSTWriter(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	w.legacy = true
	want := map[string]string{}
	for i := 0; i < 900; i++ { // 跨多个数据块
		key := fmt.Sprintf("d|docs|doc-%05d", i)
		val := fmt.Sprintf(`{"n":%d,"body":"内容内容内容内容"}`, i)
		want[key] = val
		if err := w.add(internalKey{user: key, ts: uint64(i + 1)}, []byte(val), false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.finish(); err != nil {
		t.Fatal(err)
	}
	if got := sstMagicOf(t, path); got != sstMagicOld {
		t.Fatalf("测试文件 magic = %q, want %q", got, sstMagicOld)
	}

	r, err := openSST(path, newBlockCache(1<<20), nil)
	if err != nil {
		t.Fatalf("open legacy sst: %v", err)
	}
	defer r.release()
	if r.count != len(want) {
		t.Fatalf("count = %d, want %d", r.count, len(want))
	}
	for key, val := range want {
		v, del, ok, err := r.get(key, 1<<62)
		if err != nil || !ok || del || string(v) != val {
			t.Fatalf("get %s = %q del=%v ok=%v err=%v, want %q", key, v, del, ok, err, val)
		}
	}
	// 老文件带加密密钥打开：必须明确拒绝（要迁移），不能静默当明文读。
	box, err := newCipherBox(testKey(t, 3))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openSST(path, nil, box); err == nil {
		t.Fatal("encrypted mode accepted a plaintext legacy sst")
	}
	// 新写的文件必须是 ARCSST05。
	np := dir + "/new.sst"
	w2, err := newSSTWriter(np, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w2.add(internalKey{user: "a", ts: 1}, []byte("1"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := w2.finish(); err != nil {
		t.Fatal(err)
	}
	if got := sstMagicOf(t, np); got != sstMagic {
		t.Fatalf("new sst magic = %q, want %q", got, sstMagic)
	}
}

// sstMagicOf 取文件 footer 开头的 magic（明文 footer 48 字节）。
func sstMagicOf(t *testing.T, path string) string {
	t.Helper()
	return string(readTail(t, path, sstFooterLen)[:8])
}

func readTail(t *testing.T, path string, n int) []byte {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, n)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.ReadAt(buf, st.Size()-int64(n)); err != nil {
		t.Fatal(err)
	}
	return buf
}
