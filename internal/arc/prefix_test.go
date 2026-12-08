package arc

import (
	"fmt"
	"os"
	"testing"
)

func TestPrefixCompressionRatio(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/p.sst"
	w, err := newSSTWriter(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	val := make([]byte, 100)
	for i := range val {
		val[i] = 'v'
	}
	var raw int
	const n = 5000
	for i := 0; i < n; i++ {
		k := internalKey{user: fmt.Sprintf("d|docs|doc-%06d", i), ts: uint64(i + 1)}
		raw += len(k.user) + len(val) + 12 // key + value + 约 12 字节必要开销
		if err := w.add(k, val, false); err != nil {
			t.Fatal(err)
		}
	}
	size, err := w.finish()
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	ratio := float64(st.Size()) * 100 / float64(raw)
	t.Logf("条目 %d，原始估算 %d 字节，实际文件 %d 字节，压缩到 %.1f%%", n, raw, st.Size(), ratio)
	if ratio > 95 {
		t.Fatalf("前缀压缩几乎没生效：%.1f%%", ratio)
	}
	if size != st.Size() {
		t.Fatalf("size mismatch")
	}
}
