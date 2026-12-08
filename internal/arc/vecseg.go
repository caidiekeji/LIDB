package arc

import (
	"container/heap"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"sync"
	"unsafe"
)

// 段文件（不可变、只读 mmap）格式，见 vecSeg：
//
//	[0:8]    magic "ARCVSG01"
//	[8:12]   dim
//	[12:16]  M
//	[16:20]  层数上限 maxLvls
//	[20:24]  节点数 count
//	[24:28]  墓碑数
//	[28:32]  entry（-1 表示空）
//	[32:36]  maxLvl
//	[36:64]  保留
//	[64:...] 向量区：count*dim 个 float32
//	...      节点元数据区：每节点 2 字节（tomb、lvN）
//	...      邻接区：每节点定长 stride，level0 占 m0 个 int32，其余层各占 m 个；-1 为空位
//
// 为什么用定长邻接：段是只读的，随机访问必须 O(1)；变长邻接要额外的偏移表，
// 而偏移表本身又是一份内存。定长把「节点号 → 邻接位置」变成一次乘法。
const (
	vecSegMagic = "ARCVSG01" // 明文段
	vecSegEnc   = "ARCVSG02" // 加密段：[64 字节明文头][整段密文]
	// keyID 放在头的保留区（[40:48]），密钥不对时在 open 阶段就能报出来。
	vecSegKeyOff = 40
	vecSegHeader = 64
)

// vecSeg 是一个已封盘的只读段。向量与邻接都直接指向 mmap 出来的页，
// 常驻内存只有内核页缓存（可回收），Go 堆上不保留数据副本。
type vecSeg struct {
	path string
	f    *os.File
	data []byte

	dim, m, m0 int
	count      int
	maxLvls    int
	entry      int32
	maxLvl     int

	vecOff  int
	metaOff int
	adjOff  int
	stride  int

	encrypted bool
	tomb      *tombSet
}

func align4(n int) int { return (n + 3) &^ 3 }

// writeVecSeg 把内存里的 HNSW 落成一个段文件（先写 tmp 再 rename）。
func writeVecSeg(path string, h *HNSW, c *cipherBox) error {
	h.mu.RLock()
	defer h.mu.RUnlock()

	maxLvls := 1
	for i := range h.nodes {
		if n := len(h.nodes[i].levels); n > maxLvls {
			maxLvls = n
		}
	}
	count := len(h.nodes)
	stride := (h.m0 + (maxLvls-1)*h.m) * 4
	vecOff := vecSegHeader
	metaOff := align4(vecOff + count*h.dim*4)
	adjOff := align4(metaOff + count*2)
	total := adjOff + count*stride

	buf := make([]byte, total)
	copy(buf[0:8], vecSegMagic)
	binary.LittleEndian.PutUint32(buf[8:], uint32(h.dim))
	binary.LittleEndian.PutUint32(buf[12:], uint32(h.m))
	binary.LittleEndian.PutUint32(buf[16:], uint32(maxLvls))
	binary.LittleEndian.PutUint32(buf[20:], uint32(count))
	binary.LittleEndian.PutUint32(buf[24:], uint32(h.dead))
	binary.LittleEndian.PutUint32(buf[28:], uint32(h.entry))
	binary.LittleEndian.PutUint32(buf[32:], uint32(h.maxLvl))

	for i, f := range h.vectors {
		binary.LittleEndian.PutUint32(buf[vecOff+i*4:], math.Float32bits(f))
	}
	// 邻接区先全部填 -1，再按节点实际层数填真实邻居。
	for i := 0; i < count*stride/4; i++ {
		binary.LittleEndian.PutUint32(buf[adjOff+i*4:], math.MaxUint32)
	}
	for i := range h.nodes {
		nd := &h.nodes[i]
		p := metaOff + i*2
		if nd.tomb {
			buf[p] = 1
		}
		buf[p+1] = byte(len(nd.levels))
		base := adjOff + i*stride
		for l, nb := range nd.levels {
			slot := base
			if l > 0 {
				slot += h.m0 * 4
				slot += (l - 1) * h.m * 4
			}
			for k := 0; k < len(nb) && k < h.maxConn(l); k++ {
				binary.LittleEndian.PutUint32(buf[slot+k*4:], uint32(nb[k]))
			}
		}
	}
	out := buf
	if c != nil {
		// 头部留明文（dim/count/entry 只是结构信息），但要参与 AAD：
		// 改一个 count 就会让整段解密失败，不会解出「半段向量」。
		copy(buf[0:8], vecSegEnc)
		binary.LittleEndian.PutUint64(buf[vecSegKeyOff:], c.keyID)
		ct := c.seal(buf[vecSegHeader:], buf[:vecSegHeader])
		out = make([]byte, 0, vecSegHeader+len(ct))
		out = append(out, buf[:vecSegHeader]...)
		out = append(out, ct...)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func openVecSeg(path string, c *cipherBox) (*vecSeg, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if st.Size() < vecSegHeader {
		f.Close()
		return nil, fmt.Errorf("vecseg: %s 太短", path)
	}
	head := make([]byte, vecSegHeader)
	if _, err := f.ReadAt(head, 0); err != nil {
		f.Close()
		return nil, err
	}
	var data []byte
	encrypted := string(head[0:8]) == vecSegEnc
	switch {
	case string(head[0:8]) == vecSegMagic:
		if c != nil {
			f.Close()
			return nil, fmt.Errorf("%w: 向量段 %s 是明文", ErrEncryptionRequired, path)
		}
		data, err = mapFile(f, int(st.Size()))
		if err != nil {
			f.Close()
			return nil, err
		}
	case encrypted:
		// 加密段不能 mmap 直接读：数据区是密文，随机访问必须先有明文。
		// 解密到匿名内存（不落盘、不进 Go 堆），代价是这段数据常驻，
		// 换掉的是 mmap 的「页可回收」——这是一次明确的取舍，见 DECISIONS。
		if c == nil {
			f.Close()
			return nil, fmt.Errorf("%w: 向量段 %s 已加密", ErrWrongKey, path)
		}
		box, ok := c.pick(binary.LittleEndian.Uint64(head[vecSegKeyOff:]))
		if !ok {
			f.Close()
			return nil, fmt.Errorf("%w: 向量段 %s", ErrWrongKey, path)
		}
		ct := make([]byte, st.Size()-vecSegHeader)
		if _, err := f.ReadAt(ct, vecSegHeader); err != nil {
			f.Close()
			return nil, err
		}
		plain, derr := box.open(ct, head)
		if derr != nil {
			f.Close()
			return nil, fmt.Errorf("%s: %w", path, derr)
		}
		data, err = anonMap(vecSegHeader + len(plain))
		if err != nil {
			f.Close()
			return nil, err
		}
		copy(data, head)
		copy(data[vecSegHeader:], plain)
	default:
		f.Close()
		return nil, fmt.Errorf("vecseg: %s 魔数不对", path)
	}
	g := &vecSeg{path: path, f: f, data: data, encrypted: encrypted}
	g.dim = int(binary.LittleEndian.Uint32(data[8:]))
	g.m = int(binary.LittleEndian.Uint32(data[12:]))
	g.maxLvls = int(binary.LittleEndian.Uint32(data[16:]))
	g.count = int(binary.LittleEndian.Uint32(data[20:]))
	g.entry = int32(binary.LittleEndian.Uint32(data[28:]))
	g.maxLvl = int(int32(binary.LittleEndian.Uint32(data[32:])))
	g.m0 = 2 * g.m
	if g.m <= 0 || g.dim <= 0 || g.maxLvls <= 0 {
		g.close()
		return nil, fmt.Errorf("vecseg: %s 头部非法", path)
	}
	g.vecOff = vecSegHeader
	g.metaOff = align4(g.vecOff + g.count*g.dim*4)
	g.adjOff = align4(g.metaOff + g.count*2)
	g.stride = (g.m0 + (g.maxLvls-1)*g.m) * 4
	if len(data) < g.adjOff+g.count*g.stride {
		g.close()
		return nil, fmt.Errorf("vecseg: %s 长度不足（%d 字节）", path, st.Size())
	}
	g.tomb = newTombSet(g.count)
	return g, nil
}

// vector 返回节点 i 的向量视图（直接指向 mmap，不拷贝）。
func (g *vecSeg) vector(i int32) []float32 {
	off := g.vecOff + int(i)*g.dim*4
	return unsafe.Slice((*float32)(unsafe.Pointer(&g.data[off])), g.dim)
}

// neighbors 返回节点 i 在第 l 层的邻居（过滤空位）。
// 复用调用方的切片：束搜索每层调用非常频繁，不能每次分配。
func (g *vecSeg) neighbors(i int32, l int, dst []int32) []int32 {
	dst = dst[:0]
	if l >= g.maxLvls {
		return dst
	}
	slot := g.adjOff + int(i)*g.stride
	if l > 0 {
		slot += g.m0 * 4
		slot += (l - 1) * g.m * 4
	}
	n := g.m
	if l == 0 {
		n = g.m0
	}
	for k := 0; k < n; k++ {
		v := int32(binary.LittleEndian.Uint32(g.data[slot+k*4:]))
		if v < 0 || int(v) >= g.count {
			continue
		}
		dst = append(dst, v)
	}
	return dst
}

func (g *vecSeg) levelOf(i int32) int { return int(g.data[g.metaOff+int(i)*2+1]) - 1 }

func (g *vecSeg) greedy(q []float32, ep int32, l int, buf []int32) int32 {
	cur := ep
	curD := l2(q, g.vector(cur))
	for {
		moved := false
		buf = g.neighbors(cur, l, buf)
		for _, nb := range buf {
			if d := l2(q, g.vector(nb)); d < curD {
				cur, curD, moved = nb, d, true
			}
		}
		if !moved {
			return cur
		}
	}
}

func (g *vecSeg) searchLayer(q []float32, ep int32, ef, l int, cand *distHeap, res *distHeap) {
	visited := make(map[int32]struct{}, ef*4)
	buf := make([]int32, 0, g.m0)
	d := l2(q, g.vector(ep))
	visited[ep] = struct{}{}
	pushBoth(cand, res, ef, distItem{id: ep, d: d})
	for cand.Len() > 0 {
		c := popHeap(cand)
		if res.Len() >= ef && c.d > peekHeap(res).d {
			break
		}
		buf = g.neighbors(c.id, l, buf)
		for _, nb := range buf {
			if _, ok := visited[nb]; ok {
				continue
			}
			visited[nb] = struct{}{}
			dd := l2(q, g.vector(nb))
			if res.Len() < ef || dd < peekHeap(res).d {
				pushBoth(cand, res, ef, distItem{id: nb, d: dd})
			}
		}
	}
}

// search 在段内做一次 HNSW 检索，返回按距离升序的段内节点号。
func (g *vecSeg) search(q []float32, k, ef int) ([]int32, []float32) {
	if g.entry < 0 || g.count == 0 || ef <= 0 {
		return nil, nil
	}
	ep := g.entry
	buf := make([]int32, 0, g.m0)
	for l := g.maxLvl; l > 0; l-- {
		ep = g.greedy(q, ep, l, buf)
	}
	cand := &distHeap{less: func(a, b distItem) bool { return a.d < b.d }}
	res := &distHeap{less: func(a, b distItem) bool { return a.d > b.d }}
	g.searchLayer(q, ep, ef, 0, cand, res)
	items := res.items
	sortDistItems(items)
	outIDs := make([]int32, 0, k)
	outD := make([]float32, 0, k)
	for _, it := range items {
		if g.tomb.has(it.id) {
			continue
		}
		outIDs = append(outIDs, it.id)
		outD = append(outD, it.d)
		if len(outIDs) >= k {
			break
		}
	}
	return outIDs, outD
}

// close 解除映射并关闭文件。
func (g *vecSeg) close() error {
	if g.data != nil {
		_ = unmapFile(g.data)
		g.data = nil
	}
	if g.f != nil {
		return g.f.Close()
	}
	return nil
}

// ---------- 墓碑位图 ----------

// tombSet 是段内墓碑。段是只读 mmap，墓碑不能写回段文件，
// 所以放在内存位图里（每个节点 1 bit）+ 一个追加写的 .tomb 文件，重启时读回来。
type tombSet struct {
	mu   sync.RWMutex
	bits []uint64
	n    int
	file *os.File
}

func newTombSet(n int) *tombSet { return &tombSet{bits: make([]uint64, (n+63)/64), n: n} }

func (t *tombSet) has(i int32) bool {
	if i < 0 || int(i) >= t.n {
		return true // 越界按已删除处理，宁可少返回也不返回错的数据
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.bits[i>>6]&(1<<uint(i&63)) != 0
}

func (t *tombSet) mark(i int32) bool {
	if i < 0 || int(i) >= t.n {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	w := &t.bits[i>>6]
	bit := uint64(1) << uint(i&63)
	if *w&bit != 0 {
		return false
	}
	*w |= bit
	return true
}

func (t *tombSet) count() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	n := 0
	for _, w := range t.bits {
		for w != 0 {
			n += int(w & 1)
			w >>= 1
		}
	}
	return n
}

// openTombFile 追加打开墓碑文件并读回已有记录。
func (t *tombSet) openTombFile(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	t.file = f
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() == 0 {
		return nil
	}
	buf := make([]byte, st.Size())
	if _, err := f.ReadAt(buf, 0); err != nil {
		return err
	}
	for i := 0; i+4 <= len(buf); i += 4 {
		t.mark(int32(binary.LittleEndian.Uint32(buf[i:])))
	}
	return nil
}

func (t *tombSet) appendTomb(i int32) {
	if t.file == nil {
		return
	}
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], uint32(i))
	_, _ = t.file.Write(b[:])
}

func (t *tombSet) close() error {
	if t.file != nil {
		return t.file.Close()
	}
	return nil
}

// ---------- 堆操作小工具 ----------

// pushBoth 把同一个候选同时放进「待扩展堆」与「结果堆」，结果堆超过 ef 就弹掉最远的。
func pushBoth(cand, res *distHeap, ef int, it distItem) {
	heap.Push(cand, it)
	heap.Push(res, it)
	if res.Len() > ef {
		heap.Pop(res)
	}
}

func popHeap(h *distHeap) distItem  { return heap.Pop(h).(distItem) }
func peekHeap(h *distHeap) distItem { return h.items[0] }
