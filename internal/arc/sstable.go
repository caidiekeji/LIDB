package arc

import (
	"bufio"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sync/atomic"
)

const (
	sstBlockSize = 4096
	// ARCSST03：在 ARCSST02 的块内键前缀压缩之上，给每个数据块加一层通用压缩。
	// 块布局：[flag 1B][rawLen uvarint][payload]，flag=0 原文、flag=1 flate（仅读兼容）、
	// flag=2 自研 LZ 编码（见 lz.go，新写入一律用它）。
	// ARCSST05：明文（0.17.0 起，索引/布隆块前多了 1 字节 flag）；ARCSST04：整文件加密
	//（数据块/索引/布隆都是 GCM 密文，footer 里记了 keyID，密钥不对时在 open 阶段就报错，
	// 而不是等到查询时才炸）。ARCSST03 是 0.16.x 及更早的明文格式，只能读、不再写：
	// 老文件的索引块没有 flag 字节，硬按新格式解析会把内容首字节当成 flag（实测报
	// "unknown meta flag 160"）。
	sstMagic     = "ARCSST05"
	sstMagicOld  = "ARCSST03"
	sstMagicEnc  = "ARCSST04"
	sstFooterLen = 48
	sstFooterEnc = 56 // 多了 8 字节 keyID

	blockRaw   = byte(0)
	blockFlate = byte(1) // 历史文件的块，只读不写
	blockLZ    = byte(2)
	blockAES   = byte(3) // 加密块：payload = [nonce][ct+tag]

	// index/bloom 也有一个 flag 字节：0 明文、1 加密。索引里全是 key（表名+文档 id），
	// 只加密数据块而让索引裸着，等于把「有哪些 id」白送出去。
	metaRaw = byte(0)
	metaAES = byte(1)

	// 压缩收益不到 10% 就不存压缩块：4KB 小块 + 随机内容时 flate 会略微变大。
	compressMinGain = 9
)

type indexEntry struct {
	last internalKey
	off  int64
	size int64
}

// sstWriter 把已排序的内部键写成 SSTable：数据块 + 索引块 + 布隆块 + 页脚。
// 块内条目编码：uvarint sharedLen | uvarint suffixLen | suffix | uvarint ts |
// flag(0=del,1=put) | [uvarint valLen | val]。sharedLen 是与同块上一条 key 的公共前缀长度，
// key 往往共享很长的表名/文档 id 前缀，前缀压缩能显著减小块体积（LevelDB/RocksDB 同款做法）。
type sstWriter struct {
	f      *os.File
	bw     *bufio.Writer
	c      *cipherBox // 非空时输出加密块
	legacy bool       // 仅测试用：产出 ARCSST03 老格式（meta 块不带 flag）
	fileID uint64     // 作为 AAD 的一部分，防止密文在文件之间搬运
	buf    []byte
	off    int64
	count  int
	index  []indexEntry
	keys   []string
	last   internalKey
	prev   string // 当前块内上一条 key，用于前缀压缩

	zlz  []byte  // LZ 编码输出暂存，随 writer 复用
	lzt  []int32 // LZ 哈希表，随 writer 复用（每块清零）
	zraw int64   // 块压缩前的原始字节数，用于统计压缩率
	znam int64   // 实际写入磁盘的块字节数
}

func newSSTWriter(path string, c *cipherBox) (*sstWriter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	w := &sstWriter{f: f, bw: bufio.NewWriterSize(f, 64*1024), c: c,
		fileID: numFromPath(path),
		zlz:    make([]byte, 0, sstBlockSize), lzt: make([]int32, lzTableSize)}
	return w, nil
}

func appendUvarint(buf []byte, v uint64) []byte {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	return append(buf, tmp[:n]...)
}

func (w *sstWriter) add(k internalKey, val []byte, del bool) error {
	if len(w.keys) == 0 || w.keys[len(w.keys)-1] != k.user {
		w.keys = append(w.keys, k.user)
	}
	shared := commonPrefixLen(w.prev, k.user)
	w.buf = appendUvarint(w.buf, uint64(shared))
	w.buf = appendUvarint(w.buf, uint64(len(k.user)-shared))
	w.buf = append(w.buf, k.user[shared:]...)
	w.prev = k.user
	w.buf = appendUvarint(w.buf, k.ts)
	if del {
		w.buf = append(w.buf, 0)
	} else {
		w.buf = append(w.buf, 1)
		w.buf = appendUvarint(w.buf, uint64(len(val)))
		w.buf = append(w.buf, val...)
	}
	w.last = k
	w.count++
	if len(w.buf) >= sstBlockSize {
		return w.flushBlock()
	}
	return nil
}

func (w *sstWriter) flushBlock() error {
	if len(w.buf) == 0 {
		return nil
	}
	raw := w.buf
	flag := blockRaw
	payload := raw
	w.zlz = lzEncode(w.zlz[:0], raw, w.lzt)
	if len(w.zlz) < len(raw)*compressMinGain/10 {
		flag = blockLZ
		payload = w.zlz
	}
	if w.c != nil {
		// 内层先按「flag + payload」，再整体加密：压缩方式也是信息，
		// 让外层 flag 只有 blockAES 一种，攻击者连「这块压没压缩」都看不出来。
		inner := make([]byte, 0, 1+len(payload))
		inner = append(inner, flag)
		inner = append(inner, payload...)
		aad := encAAD(w.fileID, w.off)
		enc := w.c.seal(inner, aad)
		flag = blockAES
		buf := make([]byte, 0, 1+binary.MaxVarintLen64+len(enc))
		buf = append(buf, flag)
		buf = appendUvarint(buf, uint64(len(raw)))
		buf = append(buf, enc...)
		payload = nil
		return w.writeBlock(buf, len(raw))
	}
	// 块头参与 CRC：读侧先校验再解压，压缩数据被篡改时不会喂给 flate。
	block := make([]byte, 0, 1+binary.MaxVarintLen64+len(payload))
	block = append(block, flag)
	block = appendUvarint(block, uint64(len(raw)))
	block = append(block, payload...)
	return w.writeBlock(block, len(raw))
}

// writeBlock 落盘一个块（块体 + CRC），更新索引与偏移。
func (w *sstWriter) writeBlock(block []byte, rawLen int) error {

	var crc [4]byte
	binary.LittleEndian.PutUint32(crc[:], crc32.ChecksumIEEE(block))
	if _, err := w.bw.Write(block); err != nil {
		return err
	}
	if _, err := w.bw.Write(crc[:]); err != nil {
		return err
	}
	w.zraw += int64(rawLen)
	w.znam += int64(len(block))
	w.index = append(w.index, indexEntry{last: w.last, off: w.off, size: int64(len(block))})
	w.off += int64(len(block)) + 4
	w.buf = w.buf[:0]
	w.prev = "" // 新块的共享前缀从零开始
	return nil
}

func encodeIndex(entries []indexEntry) []byte {
	buf := make([]byte, 0, 48*len(entries))
	buf = appendUvarint(buf, uint64(len(entries)))
	for _, e := range entries {
		buf = appendUvarint(buf, uint64(len(e.last.user)))
		buf = append(buf, e.last.user...)
		buf = appendUvarint(buf, e.last.ts)
		buf = appendUvarint(buf, uint64(e.off))
		buf = appendUvarint(buf, uint64(e.size))
	}
	return buf
}

func decodeIndex(data []byte) ([]indexEntry, error) {
	cnt, n := binary.Uvarint(data)
	if n <= 0 {
		return nil, fmt.Errorf("sst: bad index")
	}
	data = data[n:]
	out := make([]indexEntry, 0, cnt)
	for i := uint64(0); i < cnt; i++ {
		kl, n := binary.Uvarint(data)
		if n <= 0 || uint64(len(data)) < uint64(n)+kl {
			return nil, fmt.Errorf("sst: bad index entry")
		}
		data = data[n:]
		user := string(data[:kl])
		data = data[kl:]
		ts, n := binary.Uvarint(data)
		if n <= 0 {
			return nil, fmt.Errorf("sst: bad index ts")
		}
		data = data[n:]
		off, n := binary.Uvarint(data)
		if n <= 0 {
			return nil, fmt.Errorf("sst: bad index off")
		}
		data = data[n:]
		size, n := binary.Uvarint(data)
		if n <= 0 {
			return nil, fmt.Errorf("sst: bad index size")
		}
		data = data[n:]
		out = append(out, indexEntry{last: internalKey{user: user, ts: ts}, off: int64(off), size: int64(size)})
	}
	return out, nil
}

// writeMeta 写索引块或布隆块：加密时前面加 1 字节 flag，密文以当前位置为 AAD。
func (w *sstWriter) writeMeta(plain []byte) (off int64, stored int, err error) {
	off = w.off
	var body []byte
	switch {
	case w.c != nil:
		body = append([]byte{metaAES}, w.c.seal(plain, encAAD(w.fileID, off))...)
	case w.legacy:
		body = plain
	default:
		body = append([]byte{metaRaw}, plain...)
	}
	var crc [4]byte
	binary.LittleEndian.PutUint32(crc[:], crc32.ChecksumIEEE(body))
	if _, err := w.bw.Write(body); err != nil {
		return 0, 0, err
	}
	if _, err := w.bw.Write(crc[:]); err != nil {
		return 0, 0, err
	}
	w.off += int64(len(body)) + 4
	return off, len(body), nil
}

func (w *sstWriter) finish() (int64, error) {
	if err := w.flushBlock(); err != nil {
		return 0, err
	}
	idx := encodeIndex(w.index)
	indexOff, indexLen, err := w.writeMeta(idx)
	if err != nil {
		return 0, err
	}
	bl := newBloom(w.keys).encode()
	bloomOff, bloomLen, err := w.writeMeta(bl)
	if err != nil {
		return 0, err
	}

	magic := sstMagic
	footerLen := sstFooterLen
	switch {
	case w.c != nil:
		magic, footerLen = sstMagicEnc, sstFooterEnc
	case w.legacy:
		magic = sstMagicOld
	}
	footer := make([]byte, footerLen)
	copy(footer, magic)
	vals := []uint64{uint64(indexOff), uint64(indexLen), uint64(bloomOff), uint64(bloomLen), uint64(w.count)}
	if w.c != nil {
		vals = append(vals, w.c.keyID)
	}
	for i, v := range vals {
		binary.LittleEndian.PutUint64(footer[8+i*8:], v)
	}
	if _, err := w.bw.Write(footer); err != nil {
		return 0, err
	}
	if err := w.bw.Flush(); err != nil {
		return 0, err
	}
	if err := w.f.Sync(); err != nil {
		return 0, err
	}
	return w.off + int64(footerLen), w.f.Close()
}

// sstReader 以只读方式打开 SSTable，索引与布隆常驻内存，数据块按需 ReadAt。
type sstReader struct {
	f                 *os.File
	path              string
	num               uint64
	cache             *blockCache
	c                 *cipherBox
	encrypted         bool
	index             []indexEntry
	bloom             *bloom
	size              int64
	count             int
	smallest, largest string
	// refs 是引用计数：层里持有 1 份，读者在 d.mu 下 acquire，读完 release。
	// 压实删除文件时只做 unlink，最后一个引用释放才关闭句柄，避免读者读到已关闭 fd。
	refs atomic.Int32
}

func openSST(path string, cache *blockCache, c *cipherBox) (*sstReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if st.Size() < sstFooterLen {
		f.Close()
		return nil, fmt.Errorf("sst: file too small: %s", path)
	}
	id := numFromPath(path)
	// 两种 footer 长度不同，先按较长的读，用 magic 判定实际是哪种。
	// （只读 48 字节去认 magic 会认错：加密 footer 的前 8 字节是 indexOff。）
	probe := make([]byte, sstFooterEnc)
	n := int64(sstFooterLen)
	if st.Size() >= sstFooterEnc {
		n = sstFooterEnc
	}
	probe = probe[:n]
	if _, err := f.ReadAt(probe, st.Size()-n); err != nil {
		f.Close()
		return nil, err
	}
	var footer []byte
	encrypted, legacy := false, false
	switch {
	case n == sstFooterEnc && string(probe[:8]) == sstMagicEnc:
		encrypted, footer = true, probe
	case n == sstFooterEnc && string(probe[n-sstFooterLen:][:8]) == sstMagic:
		footer = probe[n-sstFooterLen:]
	case string(probe[:8]) == sstMagic:
		footer = probe
	case n == sstFooterEnc && string(probe[n-sstFooterLen:][:8]) == sstMagicOld:
		// 0.16.x 的明文文件，但文件比 56 字节长（几乎总是），magic 在最后 48 字节里。
		legacy, footer = true, probe[n-sstFooterLen:]
	case string(probe[:8]) == sstMagicOld:
		// 0.16.x 的明文文件：索引/布隆块无 flag 字节。
		legacy, footer = true, probe
	default:
		f.Close()
		return nil, fmt.Errorf("sst: bad magic: %s", path)
	}
	// 加密文件必须有密钥；密钥不对在打开时就报出来，别等着查询时报「数据损坏」。
	if encrypted {
		if c == nil {
			f.Close()
			return nil, fmt.Errorf("%w: %s is encrypted", ErrWrongKey, path)
		}
		keyID := binary.LittleEndian.Uint64(footer[48:56])
		box, ok := c.pick(keyID)
		if !ok {
			f.Close()
			return nil, fmt.Errorf("%w: %s keyID=%016x current=%016x", ErrWrongKey, path, keyID, c.keyID)
		}
		// 这份文件用哪把钥解密，后面读它的块就都用这把（轮换期间新旧钥并存）。
		c = box
	} else if c != nil {
		// 加密模式下遇到明文文件：直接拒绝，由 `lidb -encrypt` 迁移。
		// 静默接受明文会让「开启了加密」变成一句谎话。
		f.Close()
		return nil, fmt.Errorf("%w: %s", ErrEncryptionRequired, path)
	}
	get := func(i int) uint64 { return binary.LittleEndian.Uint64(footer[8+i*8:]) }
	indexOff, indexLen, bloomOff, bloomLen, count := get(0), get(1), get(2), get(3), get(4)
	if int64(indexOff+indexLen+4) > st.Size() || int64(bloomOff+bloomLen+4) > st.Size() {
		f.Close()
		return nil, fmt.Errorf("sst: bad footer: %s", path)
	}

	idx, err := readMeta(f, int64(indexOff), int(indexLen), id, c, legacy)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: index: %w", path, err)
	}
	entries, err := decodeIndex(idx)
	if err != nil {
		f.Close()
		return nil, err
	}
	bl, err := readMeta(f, int64(bloomOff), int(bloomLen), id, c, legacy)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: bloom: %w", path, err)
	}
	r := &sstReader{f: f, path: path, num: id, cache: cache, c: c,
		index: entries, bloom: decodeBloom(bl), size: st.Size(), count: int(count), encrypted: encrypted}
	r.refs.Store(1)
	return r, nil
}

// readMeta 读一个索引块/布隆块（含 1 字节 flag 与 4 字节 CRC），必要时解密。
// legacy=true 表示 ARCSST03 老文件：块里没有 flag 字节，整块就是内容。
func readMeta(f *os.File, off int64, stored int, fileID uint64, c *cipherBox, legacy bool) ([]byte, error) {
	buf := make([]byte, stored+4)
	if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
		return nil, err
	}
	if crc32.ChecksumIEEE(buf[:stored]) != binary.LittleEndian.Uint32(buf[stored:]) {
		return nil, fmt.Errorf("meta checksum mismatch")
	}
	if legacy {
		if c != nil {
			return nil, fmt.Errorf("%w: legacy plaintext meta block", ErrEncryptionRequired)
		}
		return buf[:stored], nil
	}
	if stored < 1 {
		return nil, fmt.Errorf("meta too short")
	}
	flag, body := buf[0], buf[1:stored]
	switch flag {
	case metaRaw:
		return body, nil
	case metaAES:
		if c == nil {
			return nil, fmt.Errorf("%w: encrypted meta block", ErrWrongKey)
		}
		return c.open(body, encAAD(fileID, off))
	default:
		return nil, fmt.Errorf("unknown meta flag %d", flag)
	}
}

// acquire 由读者在持有 d.mu 读锁时调用，保证不会与层内摘除并发。
func (r *sstReader) acquire() { r.refs.Add(1) }

// release 释放一次引用；引用归零时关闭句柄。
func (r *sstReader) release() {
	if r.refs.Add(-1) == 0 {
		_ = r.f.Close()
	}
}

func (r *sstReader) readBlock(e indexEntry) ([]byte, error) {
	key := blockKey{num: r.num, off: e.off}
	if b, ok := r.cache.get(key); ok {
		return b, nil
	}
	buf := make([]byte, e.size+4)
	if _, err := r.f.ReadAt(buf, e.off); err != nil && err != io.EOF {
		return nil, err
	}
	if crc32.ChecksumIEEE(buf[:e.size]) != binary.LittleEndian.Uint32(buf[e.size:]) {
		return nil, fmt.Errorf("sst: block checksum mismatch in %s", r.path)
	}
	out, err := decodeBlock(buf[:e.size], r.c, r.num, e.off)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.path, err)
	}
	r.cache.put(key, out)
	return out, nil
}

// decodeBlock 还原一个数据块的原文；flag=0 直接切片，flag=1 走 flate 解压。
// 解压长度受块头 rawLen 约束，避免损坏数据被解成巨量内存。
func decodeBlock(stored []byte, c *cipherBox, fileID uint64, off int64) ([]byte, error) {
	if len(stored) < 2 {
		return nil, fmt.Errorf("sst: block too short")
	}
	flag := stored[0]
	rawLen, n := binary.Uvarint(stored[1:])
	if n <= 0 {
		return nil, fmt.Errorf("sst: bad block header")
	}
	payload := stored[1+n:]
	if flag == blockAES {
		if c == nil {
			return nil, fmt.Errorf("%w: encrypted block", ErrWrongKey)
		}
		plain, err := c.open(payload, encAAD(fileID, off))
		if err != nil {
			return nil, err
		}
		// 解开后按内层 flag 继续解压：加密包着压缩，顺序不能反。
		if len(plain) < 1 {
			return nil, fmt.Errorf("sst: empty encrypted payload")
		}
		inner := plain[0]
		rest := plain[1:]
		switch inner {
		case blockRaw:
			if uint64(len(rest)) != rawLen {
				return nil, fmt.Errorf("sst: raw block length mismatch")
			}
			return rest, nil
		case blockLZ:
			if rawLen > lzMaxBlock {
				return nil, fmt.Errorf("sst: block too large: %d", rawLen)
			}
			out, err := lzDecode(rest, int(rawLen))
			if err != nil {
				return nil, fmt.Errorf("sst: %w", err)
			}
			return out, nil
		default:
			return nil, fmt.Errorf("sst: unknown inner flag %d", inner)
		}
	}
	switch flag {
	case blockRaw:
		if uint64(len(payload)) != rawLen {
			return nil, fmt.Errorf("sst: raw block length mismatch")
		}
		return payload, nil
	case blockLZ:
		if rawLen > lzMaxBlock {
			return nil, fmt.Errorf("sst: block too large: %d", rawLen)
		}
		out, err := lzDecode(payload, int(rawLen))
		if err != nil {
			return nil, fmt.Errorf("sst: %w", err)
		}
		return out, nil
	case blockFlate:
		if rawLen > 64<<20 {
			return nil, fmt.Errorf("sst: block too large: %d", rawLen)
		}
		out := make([]byte, rawLen)
		zr := flate.NewReader(bytes.NewReader(payload))
		if _, err := io.ReadFull(zr, out); err != nil {
			zr.Close()
			return nil, fmt.Errorf("sst: inflate: %w", err)
		}
		zr.Close()
		return out, nil
	default:
		return nil, fmt.Errorf("sst: unknown block flag %d", flag)
	}
}

func commonPrefixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// blockDecoder 顺序解码一个数据块，并维护上一条 key 以还原前缀压缩。
type blockDecoder struct {
	buf  []byte
	prev string
}

// next 取下一个条目；ok=false 表示块已读完。
func (d *blockDecoder) next() (iterEntry, bool, error) {
	if len(d.buf) == 0 {
		return iterEntry{}, false, nil
	}
	shared, n := binary.Uvarint(d.buf)
	if n <= 0 {
		return iterEntry{}, false, fmt.Errorf("sst: corrupt shared prefix")
	}
	d.buf = d.buf[n:]
	suffix, n := binary.Uvarint(d.buf)
	if n <= 0 || uint64(len(d.buf)) < uint64(n)+suffix {
		return iterEntry{}, false, fmt.Errorf("sst: corrupt key suffix")
	}
	d.buf = d.buf[n:]
	if int(shared) > len(d.prev) {
		return iterEntry{}, false, fmt.Errorf("sst: shared prefix exceeds previous key")
	}
	user := d.prev[:shared] + string(d.buf[:suffix])
	d.buf = d.buf[suffix:]
	d.prev = user

	ts, n := binary.Uvarint(d.buf)
	if n <= 0 {
		return iterEntry{}, false, fmt.Errorf("sst: corrupt ts")
	}
	d.buf = d.buf[n:]
	if len(d.buf) < 1 {
		return iterEntry{}, false, fmt.Errorf("sst: corrupt flag")
	}
	flag := d.buf[0]
	d.buf = d.buf[1:]
	var v []byte
	if flag == 1 {
		vl, n := binary.Uvarint(d.buf)
		if n <= 0 || uint64(len(d.buf)) < uint64(n)+vl {
			return iterEntry{}, false, fmt.Errorf("sst: corrupt value")
		}
		d.buf = d.buf[n:]
		v = d.buf[:vl]
		d.buf = d.buf[vl:]
	}
	return iterEntry{k: internalKey{user: user, ts: ts}, v: v, del: flag == 0}, true, nil
}

// get 在文件内查找 user 在 ts 快照下可见的最新版本。
func (r *sstReader) get(user string, ts uint64) (val []byte, del, ok bool, err error) {
	v, _, del, ok, err := r.getV(user, ts)
	return v, del, ok, err
}

// getV 额外返回命中的版本号。
func (r *sstReader) getV(user string, ts uint64) (val []byte, ets uint64, del, ok bool, err error) {
	if !r.bloom.mayContain(user) {
		return nil, 0, false, false, nil
	}
	target := internalKey{user: user, ts: ts}
	lo, hi := 0, len(r.index)
	for lo < hi {
		mid := (lo + hi) / 2
		if cmpKey(r.index[mid].last, target) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= len(r.index) {
		return nil, 0, false, false, nil
	}
	block, err := r.readBlock(r.index[lo])
	if err != nil {
		return nil, 0, false, false, err
	}
	dec := &blockDecoder{buf: block}
	for {
		e, ok, err := dec.next()
		if err != nil {
			return nil, 0, false, false, err
		}
		if !ok {
			return nil, 0, false, false, nil
		}
		if cmpKey(e.k, target) >= 0 {
			if e.k.user == user {
				// 必须拷贝：e.v 指向 block cache 里的解压块，直接返回后
				// 调用方写这个切片就会改掉缓存内容，后续所有读到同一块的请求
				// 都会拿到被改过的数据。这是真实的正确性问题，不是 UAF。
				return append([]byte(nil), e.v...), e.k.ts, e.del, true, nil
			}
			return nil, 0, false, false, nil
		}
	}
}

// iterate 按内部键顺序遍历整个文件。
func (r *sstReader) iterate(fn func(k internalKey, val []byte, del bool) bool) error {
	for _, e := range r.index {
		block, err := r.readBlock(e)
		if err != nil {
			return err
		}
		dec := &blockDecoder{buf: block}
		for {
			ent, ok, err := dec.next()
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if !fn(ent.k, ent.v, ent.del) {
				return nil
			}
		}
	}
	return nil
}
