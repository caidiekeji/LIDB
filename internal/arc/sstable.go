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
	sstMagic = "ARCSST03"

	blockRaw   = byte(0)
	blockFlate = byte(1) // 历史文件的块，只读不写
	blockLZ    = byte(2)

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
	f     *os.File
	bw    *bufio.Writer
	buf   []byte
	off   int64
	count int
	index []indexEntry
	keys  []string
	last  internalKey
	prev  string // 当前块内上一条 key，用于前缀压缩

	zlz  []byte  // LZ 编码输出暂存，随 writer 复用
	lzt  []int32 // LZ 哈希表，随 writer 复用（每块清零）
	zraw int64   // 块压缩前的原始字节数，用于统计压缩率
	znam int64   // 实际写入磁盘的块字节数
}

func newSSTWriter(path string) (*sstWriter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	w := &sstWriter{f: f, bw: bufio.NewWriterSize(f, 64*1024),
		zlz: make([]byte, 0, sstBlockSize), lzt: make([]int32, lzTableSize)}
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
	// 块头参与 CRC：读侧先校验再解压，压缩数据被篡改时不会喂给 flate。
	block := make([]byte, 0, 1+binary.MaxVarintLen64+len(payload))
	block = append(block, flag)
	block = appendUvarint(block, uint64(len(raw)))
	block = append(block, payload...)

	var crc [4]byte
	binary.LittleEndian.PutUint32(crc[:], crc32.ChecksumIEEE(block))
	if _, err := w.bw.Write(block); err != nil {
		return err
	}
	if _, err := w.bw.Write(crc[:]); err != nil {
		return err
	}
	w.zraw += int64(len(raw))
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

func (w *sstWriter) finish() (int64, error) {
	if err := w.flushBlock(); err != nil {
		return 0, err
	}
	indexOff := w.off
	idx := encodeIndex(w.index)
	var crc [4]byte
	binary.LittleEndian.PutUint32(crc[:], crc32.ChecksumIEEE(idx))
	if _, err := w.bw.Write(idx); err != nil {
		return 0, err
	}
	if _, err := w.bw.Write(crc[:]); err != nil {
		return 0, err
	}
	w.off += int64(len(idx)) + 4

	bloomOff := w.off
	bl := newBloom(w.keys).encode()
	binary.LittleEndian.PutUint32(crc[:], crc32.ChecksumIEEE(bl))
	if _, err := w.bw.Write(bl); err != nil {
		return 0, err
	}
	if _, err := w.bw.Write(crc[:]); err != nil {
		return 0, err
	}
	w.off += int64(len(bl)) + 4

	footer := make([]byte, 48)
	copy(footer, sstMagic)
	vals := []uint64{uint64(indexOff), uint64(len(idx)), uint64(bloomOff), uint64(len(bl)), uint64(w.count)}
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
	return w.off + 48, w.f.Close()
}

// sstReader 以只读方式打开 SSTable，索引与布隆常驻内存，数据块按需 ReadAt。
type sstReader struct {
	f                 *os.File
	path              string
	num               uint64
	cache             *blockCache
	index             []indexEntry
	bloom             *bloom
	size              int64
	count             int
	smallest, largest string
	// refs 是引用计数：层里持有 1 份，读者在 d.mu 下 acquire，读完 release。
	// 压实删除文件时只做 unlink，最后一个引用释放才关闭句柄，避免读者读到已关闭 fd。
	refs atomic.Int32
}

func openSST(path string, cache *blockCache) (*sstReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if st.Size() < 48 {
		f.Close()
		return nil, fmt.Errorf("sst: file too small: %s", path)
	}
	footer := make([]byte, 48)
	if _, err := f.ReadAt(footer, st.Size()-48); err != nil {
		f.Close()
		return nil, err
	}
	if string(footer[:8]) != sstMagic {
		f.Close()
		return nil, fmt.Errorf("sst: bad magic: %s", path)
	}
	get := func(i int) uint64 { return binary.LittleEndian.Uint64(footer[8+i*8:]) }
	indexOff, indexLen, bloomOff, bloomLen, count := get(0), get(1), get(2), get(3), get(4)
	if int64(indexOff+indexLen+4) > st.Size() || int64(bloomOff+bloomLen+4) > st.Size() {
		f.Close()
		return nil, fmt.Errorf("sst: bad footer: %s", path)
	}

	idx := make([]byte, indexLen+4)
	if _, err := f.ReadAt(idx, int64(indexOff)); err != nil {
		f.Close()
		return nil, err
	}
	if crc32.ChecksumIEEE(idx[:indexLen]) != binary.LittleEndian.Uint32(idx[indexLen:]) {
		f.Close()
		return nil, fmt.Errorf("sst: index checksum mismatch")
	}
	entries, err := decodeIndex(idx[:indexLen])
	if err != nil {
		f.Close()
		return nil, err
	}
	bl := make([]byte, bloomLen+4)
	if _, err := f.ReadAt(bl, int64(bloomOff)); err != nil {
		f.Close()
		return nil, err
	}
	if crc32.ChecksumIEEE(bl[:bloomLen]) != binary.LittleEndian.Uint32(bl[bloomLen:]) {
		f.Close()
		return nil, fmt.Errorf("sst: bloom checksum mismatch")
	}
	r := &sstReader{f: f, path: path, num: numFromPath(path), cache: cache,
		index: entries, bloom: decodeBloom(bl[:bloomLen]), size: st.Size(), count: int(count)}
	r.refs.Store(1)
	return r, nil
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
	out, err := decodeBlock(buf[:e.size])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.path, err)
	}
	r.cache.put(key, out)
	return out, nil
}

// decodeBlock 还原一个数据块的原文；flag=0 直接切片，flag=1 走 flate 解压。
// 解压长度受块头 rawLen 约束，避免损坏数据被解成巨量内存。
func decodeBlock(stored []byte) ([]byte, error) {
	if len(stored) < 2 {
		return nil, fmt.Errorf("sst: block too short")
	}
	flag := stored[0]
	rawLen, n := binary.Uvarint(stored[1:])
	if n <= 0 {
		return nil, fmt.Errorf("sst: bad block header")
	}
	payload := stored[1+n:]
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
				return e.v, e.k.ts, e.del, true, nil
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
