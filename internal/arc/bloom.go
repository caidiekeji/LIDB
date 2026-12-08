package arc

import "hash/fnv"

// bloom 是 SSTable 的布隆过滤器：10 bit/key、7 个探测位，误判率约 1%。
// 只可能误报存在，不会漏报，因此可用于跳过不含目标键的文件。
type bloom struct {
	bits []uint64
	k    int
}

const bloomBitsPerKey = 10

func bloomAddKey(h1, h2 uint64, nbits uint64) uint64 {
	return (h1 + h2) % nbits
}

func newBloom(keys []string) *bloom {
	nbits := uint64(len(keys)*bloomBitsPerKey + 64)
	nbits = (nbits + 63) / 64 * 64 // 与 len(bits)*64 对齐，避免建表与查询取模基数不一致
	if nbits < 64 {
		nbits = 64
	}
	b := &bloom{bits: make([]uint64, (nbits+63)/64), k: 7}
	for _, key := range keys {
		h1, h2 := bloomHash(key)
		for i := 0; i < b.k; i++ {
			pos := bloomAddKey(h1, uint64(i)*h2+uint64(i), nbits)
			b.bits[pos/64] |= 1 << (pos % 64)
		}
	}
	return b
}

func (b *bloom) mayContain(key string) bool {
	if b == nil || len(b.bits) == 0 {
		return true
	}
	nbits := uint64(len(b.bits) * 64)
	h1, h2 := bloomHash(key)
	for i := 0; i < b.k; i++ {
		pos := bloomAddKey(h1, uint64(i)*h2+uint64(i), nbits)
		if b.bits[pos/64]&(1<<(pos%64)) == 0 {
			return false
		}
	}
	return true
}

func bloomHash(key string) (uint64, uint64) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	h1 := h.Sum64()
	h = fnv.New64a()
	_, _ = h.Write([]byte(key))
	_, _ = h.Write([]byte{0x9e, 0x37, 0x79, 0xb9})
	return h1, h.Sum64()
}

func (b *bloom) encode() []byte {
	out := make([]byte, 4+8*len(b.bits))
	out[0] = byte(b.k)
	n := uint32(len(b.bits))
	out[1], out[2], out[3] = byte(n>>16), byte(n>>8), byte(n)
	for i, w := range b.bits {
		off := 4 + i*8
		for j := 0; j < 8; j++ {
			out[off+j] = byte(w >> (56 - 8*j))
		}
	}
	return out
}

func decodeBloom(data []byte) *bloom {
	if len(data) < 4 {
		return nil
	}
	k := int(data[0])
	n := int(data[1])<<16 | int(data[2])<<8 | int(data[3])
	if 4+8*n > len(data) {
		return nil
	}
	bits := make([]uint64, n)
	for i := 0; i < n; i++ {
		off := 4 + i*8
		var w uint64
		for j := 0; j < 8; j++ {
			w = w<<8 | uint64(data[off+j])
		}
		bits[i] = w
	}
	return &bloom{bits: bits, k: k}
}
