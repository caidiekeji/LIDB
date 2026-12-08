package engine

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// 多主收敛：同一条记录/向量可能被两个节点各写一次，最终必须收敛到同一个值。
//
// 规则是 LWW（last-writer-wins），键为 (ts, origin)：
//   - ts 更大者胜；ts 相同则 origin 字典序更大者胜（确定性，不依赖到达顺序）；
//   - (ts, origin) 完全相同时，墓碑胜出——删除是「终止状态」，
//     让「先删后写」和「先写后删」都能收敛到删除，否则删除永远追不上。
//
// 水位存在 #merge|<key> = "<ts>|<origin>|d|l"，只由合并路径与集群模式下的本地写维护：
//   - 副本/对端应用变更时读它判断「这条是不是比本地新」；
//   - 本地写（集群模式下 NodeID 非空）在同一个事务里顺手写一条水位，ts 取本地时钟纳秒。
//     不写水位的话，本地写入的键永远是「无水位」，对端任何一条老变更都能把它覆盖掉。
//
// 边界（必须说清，否则会被当成强一致）：
//   - ts 是各节点自己的时钟，没有 HLC 校正：时钟大幅漂移时 LWW 会偏向快时钟那一侧；
//   - 水位不参与导出（#merge| 在 replica 的过滤清单里），它不是数据，是本地裁决记录；
//   - 合并是「按键」的，不是事务级的：两个键的原子性不跨节点传播。
const mergePrefix = "#merge|"

// MergeResult 描述一次合并裁决。
type MergeResult struct {
	Applied bool   `json:"applied"`
	Reason  string `json:"reason"`
	Ts      uint64 `json:"ts"`     // 裁决时本地水位
	Origin  string `json:"origin"` // 裁决时本地水位的来源节点
}

// mergeStamp 是水位的内容。
type mergeStamp struct {
	Ts     uint64
	Origin string
	Del    bool
}

func (m mergeStamp) encode() []byte {
	flag := "l"
	if m.Del {
		flag = "d"
	}
	return []byte(strconv.FormatUint(m.Ts, 10) + "|" + m.Origin + "|" + flag)
}

func parseMergeStamp(v []byte) (mergeStamp, bool) {
	s := string(v)
	parts := strings.SplitN(s, "|", 3)
	if len(parts) != 3 {
		return mergeStamp{}, false
	}
	ts, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return mergeStamp{}, false
	}
	return mergeStamp{Ts: ts, Origin: parts[1], Del: parts[2] == "d"}, true
}

// SetNodeID 在打开引擎后绑定节点身份（集群模式必须设，否则本地写不写水位、合并无法裁决）。
func (e *Engine) SetNodeID(id string) {
	e.nodeID = id
}

// NodeID 返回本节点身份。
func (e *Engine) NodeID() string { return e.nodeID }

// mergeKey 是某个数据键对应的水位键。
func mergeKey(k string) string { return mergePrefix + k }

// readStamp 读水位；不存在返回零值（Ts=0），表示「本地没有可比的历史」。
func (e *Engine) readStamp(k string) (mergeStamp, error) {
	v, err := e.InternalGet(mergeKey(k))
	if err != nil {
		if errors.Is(err, arc.ErrNotFound) {
			return mergeStamp{}, nil
		}
		return mergeStamp{}, err
	}
	st, ok := parseMergeStamp(v)
	if !ok {
		// 水位坏了就当没有：宁可让对端覆盖一次，也不能因此卡住整条变更流。
		return mergeStamp{}, nil
	}
	return st, nil
}

// stampLocalTx 在本地写事务里补一条水位。只在设置了 NodeID 时生效（集群模式）。
func (e *Engine) stampLocalTx(tx *arc.Tx, k string, del bool) {
	if e.nodeID == "" {
		return
	}
	tx.Put(mergeKey(k), mergeStamp{Ts: uint64(e.now().UnixNano()), Origin: e.nodeID, Del: del}.encode())
}

// stampLocal 是 stampLocalTx 的非事务版本（向量写入走 db.Put，没有跨键事务）。
func (e *Engine) stampLocal(k string, del bool) {
	if e.nodeID == "" {
		return
	}
	_, _ = e.InternalPut(mergeKey(k), mergeStamp{Ts: uint64(e.now().UnixNano()), Origin: e.nodeID, Del: del}.encode())
}

// MergeChange 把对端的一条变更按 LWW 应用进来。返回 Applied=false 时不是错误，
// 只表示「本地版本更新/相同」——调用方可以安全地重复推送同一条变更。
func (e *Engine) MergeChange(k string, val []byte, del bool, ts uint64, origin string) (MergeResult, error) {
	if ts == 0 {
		return MergeResult{}, fmt.Errorf("%w: merge ts must be > 0", ErrInvalid)
	}
	if !mergeable(k) {
		// 非数据键（#auth|、#idem|、索引键等）不参与合并裁决：索引是派生结构，
		// 由本地的写路径重建；把它们放进 LWW 只会制造互相覆盖。
		return MergeResult{}, fmt.Errorf("%w: key %q is not mergeable", ErrInvalid, k)
	}
	cur, err := e.readStamp(k)
	if err != nil {
		return MergeResult{}, err
	}
	if !wins(ts, origin, del, cur) {
		return MergeResult{Applied: false, Reason: "local_wins", Ts: cur.Ts, Origin: cur.Origin}, nil
	}
	applied, err := e.ApplyChange(k, val, del)
	if err != nil {
		return MergeResult{}, err
	}
	if !applied {
		// ApplyChange 认不出的前缀：不改数据，也不写水位，让对端知道「这条没落地」。
		return MergeResult{Applied: false, Reason: "unsupported_key", Ts: cur.Ts, Origin: cur.Origin}, nil
	}
	// 水位按「对端声明的 (ts, origin)」写，而不是按本地时钟：
	// 否则下一次同一条变更重推时会被自己的新时钟判成 stale，冲突裁决就不对称了。
	if _, err := e.InternalPut(mergeKey(k), mergeStamp{Ts: ts, Origin: origin, Del: del}.encode()); err != nil {
		return MergeResult{}, err
	}
	return MergeResult{Applied: true, Reason: "remote_wins", Ts: ts, Origin: origin}, nil
}

// wins 判断候选 (ts,origin,del) 是否应该覆盖当前水位。
func wins(ts uint64, origin string, del bool, cur mergeStamp) bool {
	if cur.Ts == 0 && cur.Origin == "" {
		return true // 本地没有水位：第一次见到就是它
	}
	if ts != cur.Ts {
		return ts > cur.Ts
	}
	if origin != cur.Origin {
		return origin > cur.Origin
	}
	// 同一作者同一时刻：墓碑优先，其余视为重复推送。
	return del && !cur.Del
}

// mergeable 判断某类键是否参与 LWW。只认「记录」与「向量」：它们是数据的真相，
// 索引与元数据都是派生的，靠本地写路径重建。
func mergeable(k string) bool {
	return strings.HasPrefix(k, recPrefix) || strings.HasPrefix(k, vecPrefix)
}
