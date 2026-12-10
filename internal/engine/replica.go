package engine

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// 增量导出与副本应用：把「每键最新版本」的变更流交给只读副本，副本按自身引擎的写路径重放，
// 这样副本的记录、字段索引、HNSW 都由同一套代码维护，不需要第二套索引逻辑。
//
// 语义边界：
//   - 变更按 user key 升序，游标用 after（上一批最后一条 key）+ since（上一批最大 ts）双游标；
//   - 墓碑也会导出，副本据此删除，否则删除永远传播不过去；
//   - 鉴权键 #auth| 不复制：副本是只读节点，不应该持有可写的 admin 凭据；
//   - 派生索引不复制：idx|（字段索引）、o|（排序索引）由写路径自己重建，重放只会制造重复；
//   - TTL 元数据 x| 要复制（它是权威状态，不是派生）：副本收到后调 ApplyTTL 重建 x| 与 e| 两个键；
//   - e|（到期索引）是 x| 的派生索引，由 ApplyTTL 重建，不走变更流；
//   - 幂等键 #idem| 不复制：它是单个集群内的重试去重表，跨集群没有意义。

// ExportResult 是一批导出的结果。Changes 已过滤掉内部键（#auth|、idx|），
// 但 RawCount/After/MaxTs 描述的是过滤前的原始批次——副本靠它们判断「这一批是否装满」，
// 否则一批全是被过滤的键时会误判成「已到末尾」而提前停下。
type ExportResult struct {
	Changes  []Change `json:"changes"`
	RawCount int      `json:"raw_count"`
	After    string   `json:"after"`
	MaxTs    uint64   `json:"max_ts"`
}

// Change 是导出的单条变更。
type Change struct {
	Key   string `json:"key"`
	Ts    uint64 `json:"ts"`
	Del   bool   `json:"del"`
	Value []byte `json:"value,omitempty"` // 原始字节（文档 JSON 或向量编码），HTTP 层做 base64
}

// Export 导出一批变更，最多 limit 条（limit<=0 取 500，上限 5000）。
// 第二个返回值是本批原始变更（过滤前）里的最大 ts：副本靠它推进 checkpoint，
// 否则「本批全是被跳过的 #auth|/idx| 键」时副本会停在原地反复重扫。
func (e *Engine) Export(since uint64, after string, limit int) (ExportResult, error) {
	if limit <= 0 {
		limit = 500
	}
	if limit > 5000 {
		limit = 5000
	}
	raw, err := e.db.NewSnapshot().Changes(since, after, limit)
	if err != nil {
		return ExportResult{}, err
	}
	// 登记「有消费者正在这个位置读」：回收会以它为下限，避免刚同步到一半就被甩开。
	e.db.NoteChangesCursor("export:"+e.nodeID, since)
	res := ExportResult{RawCount: len(raw), Changes: make([]Change, 0, len(raw))}
	if n := len(raw); n > 0 {
		res.After = raw[n-1].Key
	}
	out := res.Changes
	for _, c := range raw {
		if c.Ts > res.MaxTs {
			res.MaxTs = c.Ts
		}
		// 白名单而不是黑名单：内部键空间今后还会长（会话、锁、审计、凭据…），
		// 黑名单每加一个键就得回来改一次，漏一次就是把凭据原文推给副本和任意 Key。
		if !exportableKey(c.Key) {
			continue
		}
		out = append(out, Change{Key: c.Key, Ts: c.Ts, Del: c.Del, Value: c.Value})
	}
	res.Changes = out
	return res, nil
}

// exportableKey 判定某个键是否属于「可复制的数据」。只放行明确的数据前缀：
// 记录 d|、向量 v|、集合元数据 #collections|、TTL x|。
// 派生索引（idx| 字段索引、o| 排序索引、e| 到期索引）不导出：副本的写路径会自己重建，
// 重放它们只会制造重复条目。
// 其它一律不导出——#usr| 里有 salt/hash、#sess| 是会话、#audit|/#auditmeta| 是审计链、
// #lock|/#idem|/#merge| 是本地状态、idx|/e| 是派生索引、#auth| 是可写凭据。
func exportableKey(key string) bool {
	switch {
	case strings.HasPrefix(key, recPrefix), strings.HasPrefix(key, vecPrefix),
		strings.HasPrefix(key, colPrefix), strings.HasPrefix(key, ttlPrefix):
		return true
	}
	return false
}

// ApplyChange 把一条变更重放到本库。未知前缀直接忽略并返回 false，
// 便于将来键空间扩展时旧副本不会因为不认识新键而整批失败。
func (e *Engine) ApplyChange(key string, val []byte, del bool) (bool, error) {
	switch {
	case strings.HasPrefix(key, recPrefix):
		table, id, ok := splitKey(key, recPrefix)
		if !ok {
			return false, fmt.Errorf("%w: bad record key %q", ErrInvalid, key)
		}
		if del {
			if _, err := e.mutateG(table, []Op{{ID: id, Del: true}}, nil, "", 0, false, false); err != nil && !errors.Is(err, arc.ErrNotFound) {
				return false, err
			}
			return true, nil
		}
		if _, err := e.mutateG(table, []Op{{ID: id, Doc: json.RawMessage(val)}}, nil, "", 0, false, false); err != nil {
			return false, err
		}
		return true, nil

	case strings.HasPrefix(key, colPrefix):
		if del {
			// 没有删集合的接口：副本保留空集合，检索返回空结果，语义上等价于「无数据」。
			return false, nil
		}
		name := strings.TrimPrefix(key, colPrefix)
		var meta struct {
			Dim    int    `json:"dim"`
			Metric string `json:"metric"`
		}
		if err := json.Unmarshal(val, &meta); err != nil {
			return false, fmt.Errorf("%w: bad collection meta: %v", ErrInvalid, err)
		}
		if err := e.CreateCollection(name, meta.Dim, meta.Metric, Options{}); err != nil {
			return false, err
		}
		return true, nil

	case strings.HasPrefix(key, ttlPrefix):
		table, id, ok := splitKey(key, ttlPrefix)
		if !ok {
			return false, fmt.Errorf("%w: bad ttl key %q", ErrInvalid, key)
		}
		var deadline int64
		if !del && len(val) == 8 {
			deadline = int64(binary.BigEndian.Uint64(val))
		}
		if err := e.ApplyTTL(table, id, deadline); err != nil {
			return false, err
		}
		return true, nil

	case strings.HasPrefix(key, sortMeta):
		if del {
			return false, nil
		}
		var meta struct {
			Fields []string `json:"fields"`
		}
		if err := json.Unmarshal(val, &meta); err != nil {
			return false, fmt.Errorf("%w: bad sort meta: %v", ErrInvalid, err)
		}
		return true, e.SetSortKeys(strings.TrimPrefix(key, sortMeta), meta.Fields)

	case strings.HasPrefix(key, vecPrefix):
		coll, id, ok := splitKey(key, vecPrefix)
		if !ok {
			return false, fmt.Errorf("%w: bad vector key %q", ErrInvalid, key)
		}
		if del {
			if err := e.DeleteVector(coll, id); err != nil && !errors.Is(err, arc.ErrNotFound) {
				return false, err
			}
			return true, nil
		}
		vec, meta, err := decodeVector(val)
		if err != nil {
			return false, err
		}
		if _, err := e.UpsertVector(coll, id, vec, meta); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// splitKey 把 "prefix|name|id" 拆成 (name, id)；id 里允许出现 '|'，所以只按第一个分隔符切。
func splitKey(key, prefix string) (string, string, bool) {
	rest := strings.TrimPrefix(key, prefix)
	i := strings.IndexByte(rest, '|')
	if i <= 0 || i == len(rest)-1 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}
