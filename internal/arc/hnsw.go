package arc

import (
	"container/heap"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sync"
)

// HNSW 是自研的分层可导航小世界图向量索引。
//
// 结构与 Malkov & Yashunin 论文一致：多层图 + 贪心下降；第 0 层邻居上限 m0=2M，
// 上层为 M；节点层级按指数衰减随机生成。入图时用 efConstruction 束搜索取候选，
// 再用启发式选邻（候选 c 只有在"已选邻居中不存在比 c 更接近查询点"的邻居时才保留），
// 避免同方向冗余边。删除用墓碑标记，墓碑超过三分之一时整图重建（HNSW 无原生删除）。
//
// 并发模型：读多写少假设下用 RWMutex，搜索持读锁并发执行，插入/重建持写锁。
type HNSW struct {
	mu    sync.RWMutex
	dim   int
	m     int
	m0    int
	efCon int

	vectors []float32 // 连续存储，第 i 个节点在 [i*dim, (i+1)*dim)
	nodes   []hnswNode
	entry   int32
	maxLvl  int
	dead    int
	rnd     *rand.Rand
}

type hnswNode struct {
	levels [][]int32 // levels[0] 为第 0 层邻居，容量 m0；其余容量 m
	tomb   bool
}

// HNSWOptions 控制建图与查询精度。
type HNSWOptions struct {
	Dim            int
	M              int // 每层邻居上限，默认 16
	EfConstruction int // 建图束宽，默认 200
	Seed           int64
}

func NewHNSW(o HNSWOptions) (*HNSW, error) {
	if o.Dim <= 0 {
		return nil, fmt.Errorf("hnsw: dim must be positive")
	}
	if o.M <= 0 {
		o.M = 16
	}
	if o.EfConstruction <= 0 {
		o.EfConstruction = 200
	}
	return &HNSW{
		dim: o.Dim, m: o.M, m0: 2 * o.M, efCon: o.EfConstruction,
		entry: -1, maxLvl: -1, rnd: rand.New(rand.NewSource(o.Seed)),
	}, nil
}

func (h *HNSW) Len() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.nodes) - h.dead
}

func (h *HNSW) Dim() int { return h.dim }

func l2(a, b []float32) float32 {
	var s float32
	for i := range a {
		d := a[i] - b[i]
		s += d * d
	}
	return s
}

func (h *HNSW) vec(id int32) []float32 {
	off := int(id) * h.dim
	return h.vectors[off : off+h.dim]
}

func (h *HNSW) randLevel() int {
	// 层级服从 P(level = l) = exp(-l/mL)，mL = 1/ln(M)
	u := h.rnd.Float64()
	if u <= 0 {
		u = 1e-12
	}
	lvl := int(-math.Log(u) * (1.0 / math.Log(float64(h.m))))
	if lvl > 32 {
		lvl = 32
	}
	return lvl
}

// Insert 插入一条向量，返回内部节点号。向量会被复制。
func (h *HNSW) Insert(vec []float32) (int32, error) {
	if len(vec) != h.dim {
		return 0, fmt.Errorf("hnsw: vector dim %d != %d", len(vec), h.dim)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.insertLocked(vec), nil
}

func (h *HNSW) insertLocked(vec []float32) int32 {
	id := int32(len(h.nodes))
	cp := make([]float32, h.dim)
	copy(cp, vec)
	h.vectors = append(h.vectors, cp...)

	lvl := h.randLevel()
	nd := hnswNode{levels: make([][]int32, lvl+1)}
	for i := range nd.levels {
		capn := h.m
		if i == 0 {
			capn = h.m0
		}
		nd.levels[i] = make([]int32, 0, capn)
	}
	h.nodes = append(h.nodes, nd)

	if h.entry < 0 {
		h.entry, h.maxLvl = id, lvl
		return id
	}

	ep := h.entry
	// 上层只做贪心下降，不建边。
	for l := h.maxLvl; l > lvl; l-- {
		ep = h.greedy(cp, ep, l)
	}
	// 从 min(maxLvl, lvl) 到第 0 层：束搜索取候选、启发式选邻、双向连边、超限裁剪。
	for l := minInt(h.maxLvl, lvl); l >= 0; l-- {
		cands := h.searchLayer(cp, []int32{ep}, h.efCon, l)
		neighbors := h.selectNeighbors(cp, cands, h.maxConn(l))
		h.nodes[id].levels[l] = append(h.nodes[id].levels[l], neighbors...)
		for _, nb := range neighbors {
			h.connectLocked(nb, id, l)
		}
		if len(cands) > 0 {
			ep = cands[0].id
		}
	}
	if lvl > h.maxLvl {
		h.maxLvl, h.entry = lvl, id
	}
	return id
}

func (h *HNSW) maxConn(l int) int {
	if l == 0 {
		return h.m0
	}
	return h.m
}

// connectLocked 在 src 的第 l 层加一条到 dst 的边；超限则按启发式裁剪。
func (h *HNSW) connectLocked(src, dst int32, l int) {
	adj := h.nodes[src].levels[l]
	for _, x := range adj {
		if x == dst {
			return
		}
	}
	adj = append(adj, dst)
	if len(adj) > h.maxConn(l) {
		cands := make([]distItem, len(adj))
		base := h.vec(src)
		for i, x := range adj {
			cands[i] = distItem{id: x, d: l2(base, h.vec(x))}
		}
		keep := h.selectNeighbors(base, cands, h.maxConn(l))
		adj = append(adj[:0], keep...)
	}
	h.nodes[src].levels[l] = adj
}

// greedy 在第 l 层从 ep 出发走到最近点。
func (h *HNSW) greedy(q []float32, ep int32, l int) int32 {
	cur := ep
	curD := l2(q, h.vec(cur))
	for {
		moved := false
		for _, nb := range h.nodes[cur].levels[l] {
			d := l2(q, h.vec(nb))
			if d < curD {
				cur, curD, moved = nb, d, true
			}
		}
		if !moved {
			return cur
		}
	}
}

// searchLayer 在 l 层做束搜索，返回按距离升序的候选（至多 ef 个）。
func (h *HNSW) searchLayer(q []float32, eps []int32, ef int, l int) []distItem {
	visited := make(map[int32]struct{}, ef*4)
	cand := &distHeap{less: func(a, b distItem) bool { return a.d < b.d }}
	res := &distHeap{less: func(a, b distItem) bool { return a.d > b.d }} // 堆顶为最远
	for _, ep := range eps {
		d := l2(q, h.vec(ep))
		visited[ep] = struct{}{}
		heap.Push(cand, distItem{id: ep, d: d})
		heap.Push(res, distItem{id: ep, d: d})
		if res.Len() > ef {
			heap.Pop(res)
		}
	}
	for cand.Len() > 0 {
		c := heap.Pop(cand).(distItem)
		if res.Len() >= ef && c.d > res.items[0].d {
			break
		}
		for _, nb := range h.nodes[c.id].levels[l] {
			if _, seen := visited[nb]; seen {
				continue
			}
			visited[nb] = struct{}{}
			d := l2(q, h.vec(nb))
			if res.Len() < ef || d < res.items[0].d {
				heap.Push(cand, distItem{id: nb, d: d})
				heap.Push(res, distItem{id: nb, d: d})
				if res.Len() > ef {
					heap.Pop(res)
				}
			}
		}
	}
	out := make([]distItem, res.Len())
	copy(out, res.items)
	sortDistItems(out) // 堆只保证堆序，取回后必须显式排序
	return out
}

// selectNeighbors 是 HNSW 论文的启发式选邻：保留方向互补的邻居，最多 m 个。
func (h *HNSW) selectNeighbors(q []float32, cands []distItem, m int) []int32 {
	sortDistItems(cands)
	out := make([]int32, 0, m)
	for _, c := range cands {
		if len(out) >= m {
			break
		}
		if h.nodes[c.id].tomb {
			continue // 墓碑节点不再被选为新邻居
		}
		good := true
		for _, s := range out {
			if l2(h.vec(c.id), h.vec(s)) < c.d {
				good = false
				break
			}
		}
		if good {
			out = append(out, c.id)
		}
	}
	// 候选不足以填满时按距离补位，避免图过度稀疏。
	if len(out) < m {
		have := make(map[int32]struct{}, len(out))
		for _, x := range out {
			have[x] = struct{}{}
		}
		for _, c := range cands {
			if len(out) >= m {
				break
			}
			if _, ok := have[c.id]; ok {
				continue
			}
			if h.nodes[c.id].tomb {
				continue
			}
			out = append(out, c.id)
			have[c.id] = struct{}{}
		}
	}
	return out
}

// Search 返回距离最近的 k 个节点（已过滤墓碑），按距离升序。
func (h *HNSW) Search(q []float32, k int, efSearch int) ([]int32, []float32, error) {
	if len(q) != h.dim {
		return nil, nil, fmt.Errorf("hnsw: query dim %d != %d", len(q), h.dim)
	}
	if k <= 0 {
		return nil, nil, nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.entry < 0 {
		return nil, nil, nil
	}
	if efSearch < k {
		efSearch = k
	}
	ep := h.entry
	for l := h.maxLvl; l > 0; l-- {
		ep = h.greedy(q, ep, l)
	}
	cands := h.searchLayer(q, []int32{ep}, efSearch, 0)

	ids := make([]int32, 0, k)
	ds := make([]float32, 0, k)
	for _, c := range cands {
		if h.nodes[c.id].tomb {
			continue
		}
		ids = append(ids, c.id)
		ds = append(ds, c.d)
		if len(ids) >= k {
			break
		}
	}
	return ids, ds, nil
}

// Delete 用墓碑标记节点；墓碑占比超过三分之一时重建整图。
func (h *HNSW) Delete(id int32) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if id < 0 || int(id) >= len(h.nodes) {
		return fmt.Errorf("hnsw: node %d out of range", id)
	}
	if h.nodes[id].tomb {
		return nil
	}
	h.nodes[id].tomb = true
	h.dead++
	if h.dead*3 > len(h.nodes) {
		return h.rebuildLocked()
	}
	return nil
}

// rebuildLocked 用存活节点重建邻接图，节点 id 保持稳定（墓碑槽位保留，
// 空间回收需上层的 id 重映射，由 Compact 负责）。
func (h *HNSW) rebuildLocked() error {
	live := make([]int32, 0, len(h.nodes)-h.dead)
	for i := range h.nodes {
		if h.nodes[i].tomb {
			continue
		}
		live = append(live, int32(i))
		for l := range h.nodes[i].levels {
			h.nodes[i].levels[l] = h.nodes[i].levels[l][:0]
		}
	}
	h.entry, h.maxLvl = -1, -1
	for _, id := range live {
		h.linkExistingLocked(id)
	}
	h.dead = len(h.nodes) - len(live)
	return nil
}

// linkExistingLocked 把已在图中的节点重新接入图（重建时使用）。
func (h *HNSW) linkExistingLocked(id int32) {
	vec := h.vec(id)
	lvl := len(h.nodes[id].levels) - 1
	if h.entry < 0 {
		h.entry, h.maxLvl = id, lvl
		return
	}
	ep := h.entry
	for l := h.maxLvl; l > lvl; l-- {
		ep = h.greedy(vec, ep, l)
	}
	for l := minInt(h.maxLvl, lvl); l >= 0; l-- {
		cands := h.searchLayer(vec, []int32{ep}, h.efCon, l)
		neighbors := h.selectNeighbors(vec, cands, h.maxConn(l))
		h.nodes[id].levels[l] = append(h.nodes[id].levels[l][:0], neighbors...)
		for _, nb := range neighbors {
			h.connectLocked(nb, id, l)
		}
		if len(cands) > 0 {
			ep = cands[0].id
		}
	}
	if lvl > h.maxLvl {
		h.maxLvl, h.entry = lvl, id
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

type distItem struct {
	id int32
	d  float32
}

func sortDistItems(s []distItem) {
	// 规模小（ef ≤ 数百），插入排序足够且无额外分配。
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j].d < s[j-1].d; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// distHeap 是按 less 决定堆顶的二叉堆（less 为 true 表示 a 更优先）。
type distHeap struct {
	items []distItem
	less  func(a, b distItem) bool
}

func (d *distHeap) Len() int           { return len(d.items) }
func (d *distHeap) Less(i, j int) bool { return d.less(d.items[i], d.items[j]) }
func (d *distHeap) Swap(i, j int)      { d.items[i], d.items[j] = d.items[j], d.items[i] }
func (d *distHeap) Push(x interface{}) { d.items = append(d.items, x.(distItem)) }
func (d *distHeap) Pop() interface{} {
	n := len(d.items)
	it := d.items[n-1]
	d.items = d.items[:n-1]
	return it
}

const hnswMagic = "ARCHNSW1"

// SaveTo 把图结构与原始向量写入单文件（先写 tmp 再 rename，避免半截文件）。
func (h *HNSW) SaveTo(path string) error {
	h.mu.RLock()
	buf := make([]byte, 0, 64+len(h.vectors)*4+len(h.nodes)*32)
	buf = append(buf, hnswMagic...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(h.dim))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(h.m))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(h.efCon))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(h.entry+1))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(h.maxLvl+1))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(h.nodes)))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(h.dead))
	for _, f := range h.vectors {
		buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(f))
	}
	for i := range h.nodes {
		nd := &h.nodes[i]
		var tomb byte
		if nd.tomb {
			tomb = 1
		}
		buf = append(buf, tomb, byte(len(nd.levels)))
		for _, lv := range nd.levels {
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(lv)))
			for _, x := range lv {
				buf = binary.LittleEndian.AppendUint32(buf, uint32(x))
			}
		}
	}
	h.mu.RUnlock()

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadFrom 读取 SaveTo 写出的索引文件。
func LoadFrom(path string) (*HNSW, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) < 8 || string(data[:8]) != hnswMagic {
		return nil, fmt.Errorf("hnsw: bad magic in %s", path)
	}
	pos := 8
	u32 := func() (uint32, bool) {
		if pos+4 > len(data) {
			return 0, false
		}
		v := binary.LittleEndian.Uint32(data[pos:])
		pos += 4
		return v, true
	}
	dim, ok1 := u32()
	m, ok2 := u32()
	efCon, ok3 := u32()
	entry, ok4 := u32()
	maxLvl, ok5 := u32()
	count, ok6 := u32()
	dead, ok7 := u32()
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7) || dim == 0 {
		return nil, fmt.Errorf("hnsw: truncated header in %s", path)
	}
	if pos+int(count*dim)*4 > len(data) {
		return nil, fmt.Errorf("hnsw: truncated vectors in %s", path)
	}
	h := &HNSW{
		dim: int(dim), m: int(m), m0: 2 * int(m), efCon: int(efCon),
		entry: int32(entry) - 1, maxLvl: int(maxLvl) - 1, dead: int(dead),
		rnd: rand.New(rand.NewSource(1)), // 载入后只在重建时用到，种子固定保证可复现
	}
	vecs := make([]float32, int(count)*int(dim))
	for i := range vecs {
		v, ok := u32()
		if !ok {
			return nil, fmt.Errorf("hnsw: truncated vectors in %s", path)
		}
		vecs[i] = math.Float32frombits(v)
	}
	h.vectors = vecs
	h.nodes = make([]hnswNode, count)
	for i := 0; i < int(count); i++ {
		if pos+2 > len(data) {
			return nil, fmt.Errorf("hnsw: truncated nodes in %s", path)
		}
		tomb := data[pos] != 0
		lvN := int(data[pos+1])
		pos += 2
		nd := hnswNode{tomb: tomb, levels: make([][]int32, lvN)}
		for l := 0; l < lvN; l++ {
			n, ok := u32()
			if !ok || pos+int(n)*4 > len(data) {
				return nil, fmt.Errorf("hnsw: truncated adjacency in %s", path)
			}
			lv := make([]int32, n)
			for j := range lv {
				v, _ := u32()
				lv[j] = int32(v)
			}
			nd.levels[l] = lv
		}
		h.nodes[i] = nd
	}
	return h, nil
}
