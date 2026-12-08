package arc

import (
	"encoding/binary"
	"fmt"
)

// 自研块压缩：LZ77 + 单遍哈希表，tag 格式与 snappy 同族（低 2 位区分字面量与三类回溯拷贝）。
//
// 为什么换掉 flate：压实是 CPU 敏感路径，flate 的 Huffman 编解码占了压实时间的大头；
// 块只有 4KB，熵编码带来的压缩率优势在整文件层面只有几个百分点，但代价是数倍的 CPU。
// 这里编码只有一次哈希查表 + 扩展匹配，解码是一个 memcpy 循环，实测编码快一个量级。
//
// 格式（全部小端）：
//
//	tag&3==0 字面量：len-1 放在 tag>>2；len-1>=60 时 tag>>2 为 60..63，表示长度字段占 1..4 字节
//	tag&3==1 短拷贝：len = 4 + ((tag>>2)&7)，offset = ((tag>>5)<<8) | 下一字节（offset<2048）
//	tag&3==2 两字节 offset：len = 1 + (tag>>2)，offset 为 2 字节（<65536）
//	tag&3==3 四字节 offset：len = 1 + (tag>>2)
const (
	lzTagLiteral = 0x00
	lzTagCopy1   = 0x01
	lzTagCopy2   = 0x02
	lzTagCopy4   = 0x03

	lzTableBits = 14
	lzTableSize = 1 << lzTableBits

	// 解码时单块上限，与 decodeBlock 的 rawLen 上限保持一致。
	lzMaxBlock = 64 << 20
)

func lzHash(u uint32) uint32 { return (u * 0x1e35a7bd) >> (32 - lzTableBits) }

// lzEncode 把 src 编码进 dst 的尾部并返回新的切片；table 是调用方复用的哈希表（长度需为 lzTableSize），
// 传 nil 时临时分配。dst 与 src 不能重叠。
func lzEncode(dst, src []byte, table []int32) []byte {
	if len(src) < 8 {
		return lzAppendLiteral(dst, src)
	}
	if len(table) != lzTableSize {
		table = make([]int32, lzTableSize)
	}
	for i := range table {
		table[i] = 0
	}
	s, nextEmit := 1, 0
	for s+4 <= len(src) {
		u := binary.LittleEndian.Uint32(src[s:])
		h := lzHash(u)
		cand := int(table[h]) - 1
		table[h] = int32(s + 1)
		if cand >= 0 && cand < s && binary.LittleEndian.Uint32(src[cand:]) == u {
			dst = lzAppendLiteral(dst, src[nextEmit:s])
			n := 4
			for s+n < len(src) && src[cand+n] == src[s+n] {
				n++
			}
			dst = lzAppendCopy(dst, s-cand, n)
			s += n
			nextEmit = s
			if s+4 > len(src) {
				break
			}
			// 把匹配末尾附近的位置也写进表：不更新的话，重复段之后紧接的新内容永远找不到锚点。
			for p := s - 2; p < s; p++ {
				if p >= 0 && p+4 <= len(src) {
					table[lzHash(binary.LittleEndian.Uint32(src[p:]))] = int32(p + 1)
				}
			}
			continue
		}
		s++
	}
	return lzAppendLiteral(dst, src[nextEmit:])
}

func lzAppendLiteral(dst, lit []byte) []byte {
	n := len(lit)
	if n == 0 {
		return dst
	}
	x := uint32(n - 1)
	switch {
	case x < 60:
		dst = append(dst, byte(x)<<2|lzTagLiteral)
	case x < 1<<8:
		dst = append(dst, 60<<2|lzTagLiteral, byte(x))
	case x < 1<<16:
		dst = append(dst, 61<<2|lzTagLiteral, byte(x), byte(x>>8))
	case x < 1<<24:
		dst = append(dst, 62<<2|lzTagLiteral, byte(x), byte(x>>8), byte(x>>16))
	default:
		dst = append(dst, 63<<2|lzTagLiteral, byte(x), byte(x>>8), byte(x>>16), byte(x>>24))
	}
	return append(dst, lit...)
}

func lzAppendCopy(dst []byte, offset, n int) []byte {
	// 与 snappy 一致：长拷贝切成多段 64 字节，避免单次长度字段过宽；
	// 收尾留出的 60 字节保证最后一段仍能用最短的 tag。
	for n >= 68 {
		dst = lzAppendCopyPiece(dst, offset, 64)
		n -= 64
	}
	if n > 64 {
		dst = lzAppendCopyPiece(dst, offset, 60)
		n -= 60
	}
	return lzAppendCopyPiece(dst, offset, n)
}

func lzAppendCopyPiece(dst []byte, offset, n int) []byte {
	switch {
	case n >= 4 && n <= 11 && offset < 2048:
		tag := byte(lzTagCopy1) | byte((n-4)<<2) | byte((offset>>8)<<5)
		return append(dst, tag, byte(offset))
	case offset < 1<<16:
		tag := byte(lzTagCopy2) | byte((n-1)<<2)
		return append(dst, tag, byte(offset), byte(offset>>8))
	default:
		tag := byte(lzTagCopy4) | byte((n-1)<<2)
		return append(dst, tag, byte(offset), byte(offset>>8), byte(offset>>16), byte(offset>>24))
	}
}

// lzDecode 把块解码成恰好 dstLen 字节。所有长度与 offset 都做边界校验：
// 损坏的块必须返回错误，不能让压实或读路径 panic。
func lzDecode(src []byte, dstLen int) ([]byte, error) {
	if dstLen < 0 || dstLen > lzMaxBlock {
		return nil, fmt.Errorf("lz: bad output length %d", dstLen)
	}
	dst := make([]byte, dstLen)
	d := 0
	for i := 0; i < len(src); {
		tag := src[i]
		switch tag & 3 {
		case lzTagLiteral:
			x := int(tag >> 2)
			i++
			if x >= 60 {
				nb := x - 59
				if i+nb > len(src) {
					return nil, fmt.Errorf("lz: truncated literal length")
				}
				x = 0
				for b := 0; b < nb; b++ {
					x |= int(src[i+b]) << (8 * b)
				}
				i += nb
			}
			n := x + 1
			if i+n > len(src) || d+n > dstLen {
				return nil, fmt.Errorf("lz: literal overflows")
			}
			copy(dst[d:], src[i:i+n])
			i += n
			d += n
		case lzTagCopy1:
			if i+2 > len(src) {
				return nil, fmt.Errorf("lz: truncated copy1")
			}
			n := 4 + int((tag>>2)&7)
			off := int(tag>>5)<<8 | int(src[i+1])
			i += 2
			var err error
			if d, err = lzCopy(dst, d, off, n); err != nil {
				return nil, err
			}
		case lzTagCopy2:
			if i+3 > len(src) {
				return nil, fmt.Errorf("lz: truncated copy2")
			}
			n := 1 + int(tag>>2)
			off := int(src[i+1]) | int(src[i+2])<<8
			i += 3
			var err error
			if d, err = lzCopy(dst, d, off, n); err != nil {
				return nil, err
			}
		default: // lzTagCopy4
			if i+5 > len(src) {
				return nil, fmt.Errorf("lz: truncated copy4")
			}
			n := 1 + int(tag>>2)
			off := int(binary.LittleEndian.Uint32(src[i+1:]))
			i += 5
			var err error
			if d, err = lzCopy(dst, d, off, n); err != nil {
				return nil, err
			}
		}
	}
	if d != dstLen {
		return nil, fmt.Errorf("lz: length mismatch: got %d want %d", d, dstLen)
	}
	return dst, nil
}

// lzCopy 执行一次回溯拷贝。offset < n 时源区间与目标区间重叠，必须逐字节前向复制：
// copy() 是 memmove 语义，重叠时会读到还没被覆盖的旧值，LZ 的重复模式就丢了。
func lzCopy(dst []byte, d, offset, n int) (int, error) {
	if offset <= 0 || offset > d {
		return 0, fmt.Errorf("lz: bad offset %d at %d", offset, d)
	}
	if d+n > len(dst) {
		return 0, fmt.Errorf("lz: copy overflows")
	}
	if offset >= n {
		copy(dst[d:d+n], dst[d-offset:d-offset+n])
		return d + n, nil
	}
	for k := 0; k < n; k++ {
		dst[d+k] = dst[d-offset+k]
	}
	return d + n, nil
}
