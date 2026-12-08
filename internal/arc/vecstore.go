package arc

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// VecStore 是「段式」向量索引：数据按段封盘（只读 mmap），内存里只保留一个可写的活跃段。
//
// 为什么不再用一个大 HNSW：向量索引的常驻内存 = 向量 + 邻接，随集合规模线性增长，
// 64 维、M=16 时每条约 450 字节，一千万条就是 4.5GB。分片只是把上限乘 N，不是解法。
// 段式之后常驻内存只跟「活跃段 + 热点页」有关，历史段靠内核页缓存，内存紧张时可回收。
//
// 语义与单个 HNSW 保持一致（外部只需要一个 Search）：
//   - 写入进活跃段；活跃段到达 SegSize 就封盘，后续只读；
//   - 删除在段内打墓碑（段文件不可改），墓碑会追加到 .tomb 文件，重启后读回；
//   - 检索对每个段各做一次束搜索，再按距离归并出全局 top-k——
//     代价是 S 个段就要做 S 次 ef 规模的搜索，段越多单次查询越慢，所以段不能切太小；
//   - 墓碑会一直留着直到 Compact：Compact 重新建图（内存峰值是「活数据量」，这是一次显式的管理操作）。
type VecStore struct {
	mu  sync.RWMutex
	opt VecStoreOptions

	active    *HNSW
	activeIDs []int32 // 活跃段的段内号 -> 全局号

	segs       []*vecSeg
	segGlobals [][]int32 // 每个段的段内号 -> 全局号

	byID map[string]int32 // 记录 id -> 全局号
	ids  []string         // 全局号 -> 记录 id（已删除为空串）
	loc  []segRef         // 全局号 -> (段号, 段内号)；段号 -1 表示活跃段

	crypt   *cipherBox
	nextSeg int
	dirty   bool
	closed  bool
}

type segRef struct{ seg, node int32 }

// VecStoreOptions 是段式索引的参数。
type VecStoreOptions struct {
	Dir            string // 段文件目录
	Dim            int
	M              int
	EfConstruction int
	// SegSize 是活跃段封盘阈值。太小 → 段多、查询慢；太大 → 活跃段常驻内存高。
	SegSize int
	Seed    int64
	// EncryptionKey 与 arc.Options.EncryptionKey 同一把密钥：段文件整体加密。
	// 加密后段数据解密到匿名内存，不再是「页可回收的文件映射」。
	EncryptionKey []byte
	// EncryptionOldKeys 是只读旧钥：轮换期间旧段还是旧钥写的，必须能读。
	EncryptionOldKeys [][]byte
}

const defaultSegSize = 20000

// OpenVecStore 打开（或创建）一个段式向量索引。
// ids.json 里记录「全局号 -> id」的映射；它与段文件对不上时**不用**这份映射，
// 交给调用方按记录重建（宁可多花一次扫描，也不能把 id 映射错位）。
func OpenVecStore(opt VecStoreOptions) (*VecStore, error) {
	if opt.Dim <= 0 {
		return nil, fmt.Errorf("vecstore: dim must be positive")
	}
	if opt.SegSize <= 0 {
		opt.SegSize = defaultSegSize
	}
	if err := os.MkdirAll(opt.Dir, 0o755); err != nil {
		return nil, err
	}
	var crypt *cipherBox
	if len(opt.EncryptionKey) > 0 {
		c, err := newCipherBox(opt.EncryptionKey)
		if err != nil {
			return nil, err
		}
		if len(opt.EncryptionOldKeys) > 0 {
			if err := c.withOldKeys(opt.EncryptionOldKeys); err != nil {
				return nil, err
			}
		}
		crypt = c
	}
	v := &VecStore{opt: opt, byID: map[string]int32{}, crypt: crypt}
	v.active = v.newActiveLocked()

	files, err := filepath.Glob(filepath.Join(opt.Dir, "seg-*.vseg"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	for _, path := range files {
		g, err := openVecSeg(path, crypt)
		if err != nil {
			v.Close()
			return nil, err
		}
		if g.dim != opt.Dim {
			g.close()
			v.Close()
			return nil, fmt.Errorf("vecstore: %s 维度 %d 与集合 %d 不一致", path, g.dim, opt.Dim)
		}
		if err := g.tomb.openTombFile(strings.TrimSuffix(path, ".vseg") + ".tomb"); err != nil {
			g.close()
			v.Close()
			return nil, err
		}
		idx := len(v.segs)
		v.segs = append(v.segs, g)
		globals := make([]int32, g.count)
		for i := range globals {
			globals[i] = int32(len(v.loc))
			v.loc = append(v.loc, segRef{seg: int32(idx), node: int32(i)})
			v.ids = append(v.ids, "")
		}
		v.segGlobals = append(v.segGlobals, globals)
		if n := segIndexFromName(path); n >= v.nextSeg {
			v.nextSeg = n + 1
		}
	}

	// ids.json 是「段内全局号 → 业务 id」的唯一映射。它缺失或长度对不上时，
	// 段里的向量就再也没有 id 可用：这不能再「尽力复用」，必须整份丢弃——
	// 否则残留的段会一直参与检索（结果被空 id 过滤掉，纯浪费），而且每次崩溃重启都会多留几段，
	// 段数无限增长、检索越跑越慢（Windows 上 sc stop 强杀后重启就会走到这条路）。
	// 数据不会丢：向量记录本身在 LSM 里，引擎随后按记录重建索引（见 engine.restoreCollection）。
	usable := false
	if raw, err := os.ReadFile(filepath.Join(opt.Dir, "ids.json")); err == nil {
		var saved []string
		if json.Unmarshal(raw, &saved) == nil && len(saved) == len(v.ids) {
			copy(v.ids, saved)
			for i, id := range v.ids {
				if id != "" {
					v.byID[id] = int32(i)
				}
			}
			usable = true
		}
	}
	if !usable && len(v.segs) > 0 {
		for _, g := range v.segs {
			path := g.path
			_ = g.tomb.close()
			_ = g.close()
			_ = os.Remove(path)
			_ = os.Remove(strings.TrimSuffix(path, ".vseg") + ".tomb")
		}
		v.segs = nil
		v.segGlobals = nil
		v.loc = nil
		v.ids = nil
		v.byID = map[string]int32{}
		v.nextSeg = 0
	}
	return v, nil
}

func segIndexFromName(path string) int {
	base := filepath.Base(path)
	base = strings.TrimPrefix(base, "seg-")
	base = strings.TrimSuffix(base, ".vseg")
	n, err := strconv.Atoi(base)
	if err != nil {
		return 0
	}
	return n
}

func (v *VecStore) newActiveLocked() *HNSW {
	h, _ := NewHNSW(HNSWOptions{Dim: v.opt.Dim, M: v.opt.M, EfConstruction: v.opt.EfConstruction, Seed: v.opt.Seed})
	return h
}

// Dim 返回向量维度。
func (v *VecStore) Dim() int { return v.opt.Dim }

// Count 返回存活向量数。
func (v *VecStore) Count() int {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return len(v.byID)
}

// Segments 返回已封盘的段数（诊断用）。
func (v *VecStore) Segments() int {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return len(v.segs)
}

// ActiveCount 返回活跃段里的条目数（诊断用：这是段式索引真正的堆内占用来源）。
func (v *VecStore) ActiveCount() int {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return len(v.activeIDs)
}

// Has 判断 id 是否在索引里。
func (v *VecStore) Has(id string) bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	_, ok := v.byID[id]
	return ok
}

// Upsert 写入或替换一条向量；替换时旧节点打墓碑（HNSW 不支持原地改）。
func (v *VecStore) Upsert(id string, vec []float32) error {
	if len(vec) != v.opt.Dim {
		return fmt.Errorf("vecstore: vector dim %d != %d", len(vec), v.opt.Dim)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return fmt.Errorf("vecstore: closed")
	}
	if gid, ok := v.byID[id]; ok {
		v.deleteLocked(gid)
	}
	nid, err := v.active.Insert(vec)
	if err != nil {
		return err
	}
	gid := len(v.ids)
	v.ids = append(v.ids, id)
	v.loc = append(v.loc, segRef{seg: -1, node: nid})
	v.activeIDs = append(v.activeIDs, int32(gid))
	v.byID[id] = int32(gid)
	v.dirty = true
	if len(v.activeIDs) >= v.opt.SegSize {
		return v.sealLocked()
	}
	return nil
}

// Delete 删除一条向量；不存在返回 false。
func (v *VecStore) Delete(id string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	gid, ok := v.byID[id]
	if !ok {
		return false
	}
	v.deleteLocked(gid)
	v.dirty = true
	return true
}

func (v *VecStore) deleteLocked(gid int32) {
	id := v.ids[gid]
	delete(v.byID, id)
	v.ids[gid] = ""
	ref := v.loc[gid]
	if ref.seg < 0 {
		_ = v.active.Delete(ref.node)
		return
	}
	g := v.segs[ref.seg]
	if g.tomb.mark(ref.node) {
		g.tomb.appendTomb(ref.node)
	}
}

// Search 返回最近的 k 条记录 id 与距离（升序）。ef<=0 时取 k*4（下限 64）。
func (v *VecStore) Search(q []float32, k, ef int) ([]string, []float32, error) {
	if len(q) != v.opt.Dim {
		return nil, nil, fmt.Errorf("vecstore: query dim %d != %d", len(q), v.opt.Dim)
	}
	if k <= 0 {
		return nil, nil, nil
	}
	if ef < k {
		ef = k
	}
	v.mu.RLock()
	defer v.mu.RUnlock()

	type hit struct {
		gid int32
		d   float32
	}
	all := make([]hit, 0, k*(len(v.segs)+1))
	for si, g := range v.segs {
		ids, ds := g.search(q, k, ef)
		globals := v.segGlobals[si]
		for i, id := range ids {
			all = append(all, hit{gid: globals[id], d: ds[i]})
		}
	}
	if len(v.activeIDs) > 0 {
		ids, ds, err := v.active.Search(q, k, ef)
		if err != nil {
			return nil, nil, err
		}
		for i, id := range ids {
			if int(id) < len(v.activeIDs) {
				all = append(all, hit{gid: v.activeIDs[id], d: ds[i]})
			}
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].d < all[j].d })
	outIDs := make([]string, 0, k)
	outD := make([]float32, 0, k)
	seen := make(map[int32]struct{}, k*2)
	for _, h := range all {
		if _, dup := seen[h.gid]; dup {
			continue
		}
		seen[h.gid] = struct{}{}
		if h.gid < 0 || int(h.gid) >= len(v.ids) {
			continue
		}
		id := v.ids[h.gid]
		if id == "" {
			continue // 墓碑（已被替换或删除）
		}
		outIDs = append(outIDs, id)
		outD = append(outD, h.d)
		if len(outIDs) >= k {
			break
		}
	}
	return outIDs, outD, nil
}

// sealLocked 把活跃段写成段文件并清空活跃段；id 映射不变（全局号顺序保持）。
func (v *VecStore) sealLocked() error {
	if len(v.activeIDs) == 0 {
		return nil
	}
	name := fmt.Sprintf("seg-%06d.vseg", v.nextSeg)
	path := filepath.Join(v.opt.Dir, name)
	if err := writeVecSeg(path, v.active, v.crypt); err != nil {
		return err
	}
	g, err := openVecSeg(path, v.crypt)
	if err != nil {
		return err
	}
	if err := g.tomb.openTombFile(strings.TrimSuffix(path, ".vseg") + ".tomb"); err != nil {
		g.close()
		return err
	}
	v.nextSeg++
	idx := len(v.segs)
	globals := append([]int32(nil), v.activeIDs...)
	for i, gid := range globals {
		v.loc[gid] = segRef{seg: int32(idx), node: int32(i)}
	}
	v.segs = append(v.segs, g)
	v.segGlobals = append(v.segGlobals, globals)
	v.active = v.newActiveLocked()
	v.activeIDs = nil
	v.dirty = true
	return nil
}

// Persist 把活跃段与 id 映射落盘（Close 时调用，也可显式调）。
func (v *VecStore) Persist() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.persistLocked()
}

func (v *VecStore) persistLocked() error {
	if err := v.sealLocked(); err != nil { // 活跃段封盘后顺序仍是「段 → 活跃」
		return err
	}
	if !v.dirty {
		return nil
	}
	raw, err := json.Marshal(v.ids)
	if err != nil {
		return err
	}
	tmp := filepath.Join(v.opt.Dir, "ids.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(v.opt.Dir, "ids.json")); err != nil {
		return err
	}
	v.dirty = false
	return nil
}

// Compact 重建索引：只保留活数据，扔掉墓碑与碎片。
//
// 代价说清楚：重建需要把活向量读进来建图，内存峰值是「活数据量」，所以它是显式管理操作，
// 不做自动触发——自动触发会在一个随机的写入请求里吃掉几个 GB。
func (v *VecStore) Compact() (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	live := 0
	for _, id := range v.ids {
		if id != "" {
			live++
		}
	}
	newIdx := v.newActiveLocked()
	newIDs := make([]string, 0, live)
	newByID := make(map[string]int32, live)
	for gid, id := range v.ids {
		if id == "" {
			continue
		}
		vec := v.vectorOfLocked(int32(gid))
		if _, err := newIdx.Insert(vec); err != nil {
			return 0, err
		}
		newByID[id] = int32(len(newIDs))
		newIDs = append(newIDs, id)
	}
	// 旧段全部作废：先解除映射再删文件（mmap 期间删除文件在 unix 上是可以的，但先解映射更干净）。
	for _, g := range v.segs {
		path := g.path
		_ = g.tomb.close()
		_ = g.close()
		_ = os.Remove(path)
		_ = os.Remove(strings.TrimSuffix(path, ".vseg") + ".tomb")
	}
	v.segs = nil
	v.segGlobals = nil
	v.nextSeg = 0
	v.active = newIdx
	v.activeIDs = make([]int32, len(newIDs))
	v.loc = make([]segRef, len(newIDs))
	for i := range newIDs {
		v.activeIDs[i] = int32(i)
		v.loc[i] = segRef{seg: -1, node: int32(i)}
	}
	v.ids = newIDs
	v.byID = newByID
	v.dirty = true
	if len(newIDs) >= v.opt.SegSize {
		if err := v.sealLocked(); err != nil {
			return 0, err
		}
	}
	return len(newIDs), nil
}

func (v *VecStore) vectorOfLocked(gid int32) []float32 {
	ref := v.loc[gid]
	if ref.seg < 0 {
		return v.active.vec(ref.node)
	}
	return v.segs[ref.seg].vector(ref.node)
}

// Stats 返回段式索引的形态摘要。
type VecStoreStats struct {
	Segments int   `json:"segments"`
	Active   int   `json:"active"`
	Live     int   `json:"live"`
	Debt     int   `json:"tombstones"`
	SegBytes int64 `json:"segment_bytes"`
}

// Stats 汇总段数、活跃条目、墓碑数与段文件体积。
func (v *VecStore) Stats() VecStoreStats {
	v.mu.RLock()
	defer v.mu.RUnlock()
	st := VecStoreStats{Segments: len(v.segs), Active: len(v.activeIDs), Live: len(v.byID)}
	for _, g := range v.segs {
		st.SegBytes += int64(len(g.data))
	}
	for _, g := range v.segs {
		st.Debt += g.tomb.count()
	}
	st.Debt += v.active.Len() - len(v.activeIDs) // 活跃段里的墓碑
	if st.Debt < 0 {
		st.Debt = 0
	}
	return st
}

// Close 落盘并释放映射。
func (v *VecStore) Close() error {
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return nil
	}
	err := v.persistLocked()
	v.closed = true
	segs := v.segs
	v.segs = nil
	v.mu.Unlock()
	for _, g := range segs {
		_ = g.tomb.close()
		_ = g.close()
	}
	return err
}

// IDs 返回当前所有存活 id（顺序与全局号一致）。引擎用它做「索引 vs 记录」的对齐。
func (v *VecStore) IDs() []string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	out := make([]string, 0, len(v.byID))
	for _, id := range v.ids {
		if id != "" {
			out = append(out, id)
		}
	}
	return out
}
