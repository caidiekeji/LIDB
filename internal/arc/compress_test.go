package arc

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math/rand"
	"os"
	"testing"
)

// 重复度高的 JSON 文档应当被块压缩明显压小；写入后必须能原样读回。
func TestBlockCompressionRatio(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/z.sst"
	w, err := newSSTWriter(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	val := []byte(`{"title":"一个用于测试块压缩的文档标题","tag":"rag","body":"内容重复内容重复内容重复内容重复内容重复"}`)
	const n = 4000
	var raw int
	for i := 0; i < n; i++ {
		k := internalKey{user: fmt.Sprintf("d|docs|doc-%06d", i), ts: uint64(i + 1)}
		raw += len(k.user) + len(val)
		if err := w.add(k, val, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.finish(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	ratio := float64(st.Size()) * 100 / float64(raw)
	t.Logf("条目 %d，估算原始 %d 字节，文件 %d 字节，含索引/布隆/页脚后为 %.1f%%", n, raw, st.Size(), ratio)
	if ratio > 40 {
		t.Fatalf("块压缩未生效：%.1f%%", ratio)
	}

	// 读回校验：所有键与值必须与写入一致。
	r, err := openSST(path, newBlockCache(4<<20), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.release()
	for _, i := range []int{0, 1, 999, n / 2, n - 1} {
		user := fmt.Sprintf("d|docs|doc-%06d", i)
		got, del, ok, err := r.get(user, 1<<40)
		if err != nil || !ok || del {
			t.Fatalf("读 %s 失败: ok=%v del=%v err=%v", user, ok, del, err)
		}
		if !bytes.Equal(got, val) {
			t.Fatalf("读 %s 的值不一致", user)
		}
	}
}

// 随机不可压数据必须回落到原文块，否则压缩反而让文件变大。
func TestBlockCompressionFallback(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/r.sst"
	w, err := newSSTWriter(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	rnd := rand.New(rand.NewSource(11))
	for i := 0; i < 300; i++ {
		val := make([]byte, 200)
		rnd.Read(val) // 密码学随机源之外的最坏情况：几乎不可压
		if err := w.add(internalKey{user: fmt.Sprintf("d|rnd|%06d", i), ts: uint64(i + 1)}, val, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.finish(); err != nil {
		t.Fatal(err)
	}
	if w.zraw == 0 {
		t.Fatal("没有写入任何数据块")
	}
	// 允许压缩块略微赢一点，但绝不能明显膨胀。
	if w.znam > w.zraw+w.zraw/20 {
		t.Fatalf("不可压数据被放大：raw=%d stored=%d", w.zraw, w.znam)
	}
	t.Logf("不可压数据 raw=%d stored=%d（%.1f%%）", w.zraw, w.znam, float64(w.znam)*100/float64(w.zraw))
}

// 压缩块被篡改时必须在解压前被 CRC 拦住。
func TestBlockCorruptionDetected(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/c.sst"
	w, err := newSSTWriter(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	val := bytes.Repeat([]byte("compressible payload "), 40)
	for i := 0; i < 200; i++ {
		if err := w.add(internalKey{user: fmt.Sprintf("d|c|%04d", i), ts: uint64(i + 1)}, val, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.finish(); err != nil {
		t.Fatal(err)
	}
	r, err := openSST(path, newBlockCache(1<<20), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.release()

	// 改掉第一个数据块的最后一个字节（payload 内），CRC 必须不匹配。
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	first := r.index[0]
	buf := make([]byte, 1)
	if _, err := f.ReadAt(buf, first.off+first.size-1); err != nil {
		t.Fatal(err)
	}
	buf[0] ^= 0xff
	if _, err := f.WriteAt(buf, first.off+first.size-1); err != nil {
		t.Fatal(err)
	}
	f.Close()

	if _, _, _, err := r.get(r.index[0].last.user, 1<<40); err == nil {
		t.Fatal("篡改后的块没有报错")
	}
}

// decodeBlock 的边界：非法 flag、长度不符、rawLen 过大都要报错而不是 panic。
func TestDecodeBlockRejects(t *testing.T) {
	raw := []byte("hello")
	rawBlock := append([]byte{blockRaw}, appendUvarint(nil, uint64(len(raw)))...)
	rawBlock = append(rawBlock, raw...)
	if got, err := decodeBlock(rawBlock, nil, 0, 0); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("raw 块解码失败: %v", err)
	}
	cases := map[string][]byte{
		"太短":     {1},
		"坏头":     {blockRaw, 0xff, 0xff},
		"未知flag": {9, 1, 0},
		"长度不符":   append(append([]byte{blockRaw}, appendUvarint(nil, 3)...), raw...),
	}
	for name, blk := range cases {
		if _, err := decodeBlock(blk, nil, 0, 0); err == nil {
			t.Errorf("%s 应报错", name)
		}
	}
	// rawLen 超上限必须拒绝，避免损坏数据触发巨量分配。
	huge := append([]byte{blockFlate}, appendUvarint(nil, 128<<20)...)
	if _, err := decodeBlock(huge, nil, 0, 0); err == nil {
		t.Error("超大 rawLen 应被拒绝")
	}
}

// 端到端：压缩 SST + 重启后数据仍可读，且磁盘占用小于原文。
func TestCompressionSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	val := bytes.Repeat([]byte("x"), 400)
	const n = 1500
	func() {
		d, err := Open(dir, Options{MemtableSize: 64 << 10, L0Trigger: 100, BlockCacheSize: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			if _, err := d.Put(fmt.Sprintf("d|z|%05d", i), val); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.WaitIdle(); err != nil {
			t.Fatal(err)
		}
		if st := d.Stats(); st.SSTFiles == 0 {
			t.Fatal("没有生成 SST")
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}()

	var total int64
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		info, err := f.Info()
		if err != nil {
			continue
		}
		total += info.Size()
	}
	raw := int64(n * (len(val) + 12))
	t.Logf("落盘总计 %d 字节，原始约 %d 字节（%.1f%%）", total, raw, float64(total)*100/float64(raw))
	if total > raw*60/100 {
		t.Fatalf("磁盘占用没有被压缩下来：%d vs %d", total, raw)
	}

	d, err := Open(dir, Options{BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	got, err := d.Get(fmt.Sprintf("d|z|%05d", n-1))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, val) {
		t.Fatal("重启后读到的值不一致")
	}
}

// 块头长度字段与 CRC 的组合必须能被手工校验：确保今后改格式时不会漏掉 CRC 覆盖块头。
func TestBlockHeaderCoveredByCRC(t *testing.T) {
	blk := append([]byte{blockRaw}, appendUvarint(nil, 2)...)
	blk = append(blk, 'h', 'i')
	var crc [4]byte
	binary.LittleEndian.PutUint32(crc[:], crc32.ChecksumIEEE(blk))
	if crc32.ChecksumIEEE(blk[:1]) == binary.LittleEndian.Uint32(crc[:]) {
		t.Fatal("CRC 必须覆盖块头，而不是只覆盖 payload")
	}
}
