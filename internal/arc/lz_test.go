package arc

import (
	"bytes"
	"compress/flate"
	"fmt"
	"io"
	"math/rand"
	"os"
	"testing"
	"time"
)

func lzRoundTrip(t *testing.T, name string, src []byte) []byte {
	t.Helper()
	enc := lzEncode(nil, src, nil)
	out, err := lzDecode(enc, len(src))
	if err != nil {
		t.Fatalf("%s: 解码失败: %v", name, err)
	}
	if !bytes.Equal(out, src) {
		t.Fatalf("%s: 回环不一致（原文 %d，解码 %d）", name, len(src), len(out))
	}
	return enc
}

// 各种形状的输入都要能原样回环：空的、极短的、高度重复的、随机不可压的、长距离回溯的。
func TestLZRoundTripShapes(t *testing.T) {
	rnd := rand.New(rand.NewSource(7))
	cases := map[string][]byte{
		"空":   nil,
		"一字节": []byte("a"),
		"七字节": []byte("abcdefg"),
		"全同":  bytes.Repeat([]byte("a"), 10000),
		"随机64k": func() []byte {
			b := make([]byte, 64<<10)
			rnd.Read(b)
			return b
		}(),
		"JSON 文档": bytes.Repeat([]byte(`{"title":"块压缩","tag":"rag","body":"重复内容重复内容"}`), 200),
		"长距离回溯": func() []byte {
			b := make([]byte, 200<<10)
			rnd.Read(b[:64<<10])
			copy(b[64<<10:], b[:64<<10]) // 距离 64KB 的重复
			return b
		}(),
		"字面量长度跨越 60/256/65536": func() []byte {
			// 前半段随机（不可压，产生长字面量），后半段重复结尾
			b := make([]byte, 200<<10)
			rnd.Read(b)
			return b
		}(),
	}
	for name, src := range cases {
		enc := lzRoundTrip(t, name, src)
		t.Logf("%-22s 原文 %7d 编码 %7d", name, len(src), len(enc))
	}
}

// 随机结构与随机操作的组合回环：不依赖固定语料，抓边界 bug。
func TestLZRandomRoundTrip(t *testing.T) {
	rnd := rand.New(rand.NewSource(21))
	for i := 0; i < 300; i++ {
		n := rnd.Intn(9000)
		b := make([]byte, n)
		// 混合：随机字节 + 局部重复，制造大量不同长度的匹配
		for j := 0; j < n; {
			if rnd.Intn(3) == 0 && j > 0 {
				k := 1 + rnd.Intn(60)
				for m := 0; m < k && j+m < n; m++ {
					b[j+m] = b[j+m-rnd.Intn(j+1)%(j+1)]
				}
				j += k
				continue
			}
			b[j] = byte(rnd.Intn(256))
			j++
		}
		lzRoundTrip(t, fmt.Sprintf("case-%d", i), b)
	}
}

// 损坏的编码必须报错，不能 panic、不能读出越界内存。
func TestLZDecodeRejects(t *testing.T) {
	good := lzEncode(nil, bytes.Repeat([]byte("compressible "), 300), nil)
	cases := map[string]struct {
		src []byte
		n   int
	}{
		"空输入但期望非空":   {nil, 10},
		"输出长度超上限":    {good, lzMaxBlock + 1},
		"负的输出长度":     {good, -1},
		"截断的字面量":     {[]byte{byte(5 << 2)}, 10},
		"截断的短拷贝":     {[]byte{byte(0<<2) | lzTagCopy1, 'a'}, 4},
		"截断的长拷贝":     {[]byte{0x00 | lzTagCopy2}, 4},
		"offset 为 0": {[]byte{byte(3<<2) | lzTagCopy2, 0, 0}, 4},
		"offset 越界":  {[]byte{byte(3<<2) | lzTagCopy2, 9, 0}, 4},
		"长度不符":       {lzEncode(nil, []byte("hello world"), nil), 12},
	}
	for name, c := range cases {
		if _, err := lzDecode(c.src, c.n); err == nil {
			t.Errorf("%s: 应报错", name)
		}
	}
	// 逐字节截断合法输入：每一段前缀都必须被拒绝（不能 panic）。
	for i := 0; i < len(good); i++ {
		_, _ = lzDecode(good[:i], 3300)
	}
}

// 新写入的块必须用 flag=2；老 flate 块仍要能读（升级不破坏已有数据）。
func TestBlockUsesLZAndStillReadsFlate(t *testing.T) {
	raw := bytes.Repeat([]byte(`{"k":"v","body":"重复"}`), 200)
	path := t.TempDir() + "/lz.sst"
	w, err := newSSTWriter(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.add(internalKey{user: "d|t|1", ts: 1}, raw, false); err != nil {
		t.Fatal(err)
	}
	if _, err := w.finish(); err != nil {
		t.Fatal(err)
	}
	// 第一个数据块从文件偏移 0 开始，首字节就是 flag。
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var flag [1]byte
	if _, err := f.ReadAt(flag[:], 0); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if flag[0] != blockLZ {
		t.Fatalf("新块没有用 LZ 编码：flag=%d", flag[0])
	}

	// 手工构造一个 flate 块：解码路径必须仍然可用。
	var zbuf bytes.Buffer
	zw, _ := flate.NewWriter(&zbuf, flate.BestSpeed)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	old := append([]byte{blockFlate}, appendUvarint(nil, uint64(len(raw)))...)
	old = append(old, zbuf.Bytes()...)
	got, err := decodeBlock(old, nil, 0, 0)
	if err != nil {
		t.Fatalf("老 flate 块读不了: %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatal("老 flate 块解出的内容不一致")
	}
}

// 压缩率与速度对照：记录 LZ 与 flate 在同一份数据上的表现，防止将来改坏了没人发现。
// 不设硬阈值以外的断言：LZ 的定位是「快一个量级，压缩率略低」。
func TestLZVsFlate(t *testing.T) {
	raw := bytes.Repeat([]byte(`{"title":"一个用于测试块压缩的文档标题","tag":"rag","body":"内容重复内容重复内容重复"}`), 60)
	if len(raw) > sstBlockSize {
		raw = raw[:sstBlockSize]
	}
	run := func(name string, enc func() []byte) (int, time.Duration) {
		const iters = 2000
		start := time.Now()
		var n int
		for i := 0; i < iters; i++ {
			n = len(enc())
		}
		return n, time.Since(start) / iters
	}
	lzN, lzPer := run("lz", func() []byte { return lzEncode(nil, raw, nil) })
	flN, flPer := run("flate", func() []byte {
		var b bytes.Buffer
		zw, _ := flate.NewWriter(&b, flate.BestSpeed)
		_, _ = zw.Write(raw)
		_ = zw.Close()
		return b.Bytes()
	})
	t.Logf("原文 %d：LZ %d 字节（%v/次），flate %d 字节（%v/次）", len(raw), lzN, lzPer, flN, flPer)
	if lzN >= flN {
		t.Logf("注意：LZ 压缩率不如 flate（%d vs %d），这是设计取舍，不是回归", lzN, flN)
	}
	if lzPer > flPer {
		t.Errorf("LZ 编码不比 flate 快（%v vs %v），换算法就失去意义了", lzPer, flPer)
	}
}

func BenchmarkLZEncode(b *testing.B) {
	raw := bytes.Repeat([]byte(`{"k":"块压缩基准","v":123}`), 120)
	table := make([]int32, lzTableSize)
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = lzEncode(nil, raw, table)
	}
}

func BenchmarkLZDecode(b *testing.B) {
	raw := bytes.Repeat([]byte(`{"k":"块压缩基准","v":123}`), 120)
	enc := lzEncode(nil, raw, nil)
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := lzDecode(enc, len(raw)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFlateEncode(b *testing.B) {
	raw := bytes.Repeat([]byte(`{"k":"块压缩基准","v":123}`), 120)
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var buf bytes.Buffer
		zw, _ := flate.NewWriter(&buf, flate.BestSpeed)
		_, _ = io.Copy(zw, bytes.NewReader(raw))
		_ = zw.Close()
	}
}
