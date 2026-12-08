package engine

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// 二级索引一致性校验：`reindex` 是「推倒重来」，这里补的是「先看差在哪、要不要修」。
//
// 为什么需要它：记录与索引键在同一次 Update 里提交，正常情况下不可能不一致；
// 但不正常的情况真实存在——手工灌数据、从备份恢复了一半、写完索引键后被强杀（WAL 已落、
// 记录未落这一侧不会发生，但人工 DELETE 内部键会）、旧版本升级前的脏键。没有校验工具时，
// 这些残留只能表现为「查询结果少一条」，比报错更难查。
//
// 校验不修改数据（fix=false 时）；fix=true 时按差异重放一次事务把索引键补齐/删净。
// 判断依据是记录本身，所以修复永远是「让索引向记录看齐」——不猜哪边是对的。
const (
	issueMissingField  = "missing_field_index"  // 记录里有这个字段值，索引里没有
	issueDanglingField = "dangling_field_index" // 索引里指向的字段值已不存在
	issueMissingSort   = "missing_sort_index"
	issueDanglingSort  = "dangling_sort_index"
	issueMissingTTL    = "missing_ttl_key"  // 有到期索引，没有 TTL 元数据
	issueDanglingTTL   = "dangling_ttl_key" // TTL 元数据指向不存在的记录
	issueMissingExp    = "missing_exp_key"  // 有 TTL 元数据，没有到期索引
	issueDanglingExp   = "dangling_exp_key" // 到期索引与 TTL 元数据/s 记录不一致

	// defaultVerifyIssues 是默认最多收集的差异条数：报告要能一眼看完，全量差异靠 fix 解决。
	defaultVerifyIssues = 200
	maxVerifyIssues     = 10000
)

// IndexIssue 是一条索引差异。
type IndexIssue struct {
	Kind   string `json:"kind"`
	Key    string `json:"key"`
	ID     string `json:"id,omitempty"`
	Field  string `json:"field,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// VerifyReport 是一次校验的结果。
type VerifyReport struct {
	Table      string       `json:"table"`
	Records    int          `json:"records"`
	FieldKeys  int          `json:"field_index_keys"`
	SortKeys   int          `json:"sort_index_keys"`
	TTLKeys    int          `json:"ttl_keys"`
	ExpKeys    int          `json:"exp_index_keys"`
	Missing    int          `json:"missing"`
	Dangling   int          `json:"dangling"`
	Fixed      int          `json:"fixed"`
	FixErrors  []string     `json:"fix_errors,omitempty"`
	Issues     []IndexIssue `json:"issues"`
	Truncated  bool         `json:"truncated"`
	Consistent bool         `json:"consistent"`
}

type verifyFix struct {
	key string
	val []byte
	del bool
}

// VerifyIndex 校验一张表的字段索引、排序索引与 TTL 键是否与记录一致。
// fix=true 时把差异修掉（索引向记录看齐），fixed 是实际写入的键数。
func (e *Engine) VerifyIndex(table string, fix bool, maxIssues int) (VerifyReport, error) {
	if !validName(table) {
		return VerifyReport{}, fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	if maxIssues <= 0 {
		maxIssues = defaultVerifyIssues
	}
	if maxIssues > maxVerifyIssues {
		maxIssues = maxVerifyIssues
	}
	rep := VerifyReport{Table: table, Issues: make([]IndexIssue, 0, 16)}

	// 1. 记录：校验的基准。包含已过期但还没被清理的记录——它们的索引键仍然应该在。
	recs := make(map[string]json.RawMessage, 256)
	kv, err := e.scanAll(recPrefix+table+"|", prefixEnd(recPrefix+table+"|"))
	if err != nil {
		return rep, err
	}
	for _, p := range kv {
		id := strings.TrimPrefix(p.Key, recPrefix+table+"|")
		if !strings.Contains(id, "|") { // 别把别的表的键算进来（前缀本身已带 |，这里是双重保险）
			recs[id] = json.RawMessage(p.Value)
		}
	}
	rep.Records = len(recs)

	e.sortMu.RLock()
	fields := append([]string(nil), e.sortKeys[table]...)
	e.sortMu.RUnlock()

	// 2. 期望集合。
	wantField := make(map[string]struct{}, len(recs)*4)
	wantSort := make(map[string]struct{}, len(recs)*len(fields))
	for id, doc := range recs {
		for _, k := range indexKeys(table, id, scalarFields(doc)) {
			wantField[k] = struct{}{}
		}
		for _, f := range fields {
			if enc, ok := sortValueOf(doc, f); ok {
				wantSort[sortKey(table, f, enc, id)] = struct{}{}
			}
		}
	}

	var fixes []verifyFix
	add := func(iss IndexIssue, fx *verifyFix) {
		rep.Issues = append(rep.Issues, iss)
		switch howKind(iss.Kind) {
		case "missing":
			rep.Missing++
		case "dangling":
			rep.Dangling++
		}
		if len(rep.Issues) > maxIssues {
			rep.Truncated = true
			rep.Issues = rep.Issues[:maxIssues]
		}
		if fix && fx != nil {
			fixes = append(fixes, *fx)
		}
	}

	// 3. 字段索引：双向比对。
	fieldActual, err := e.scanAll(idxPrefix+table+"|", prefixEnd(idxPrefix+table+"|"))
	if err != nil {
		return rep, err
	}
	rep.FieldKeys = len(fieldActual)
	for _, p := range fieldActual {
		if _, ok := wantField[p.Key]; ok {
			delete(wantField, p.Key)
			continue
		}
		add(IndexIssue{Kind: issueDanglingField, Key: p.Key, ID: keyTail(p.Key), Field: fieldOfIdxKey(p.Key)},
			&verifyFix{key: p.Key, del: true})
	}
	for k := range wantField {
		add(IndexIssue{Kind: issueMissingField, Key: k, ID: keyTail(k), Field: fieldOfIdxKey(k)},
			&verifyFix{key: k})
	}

	// 4. 排序索引：双向比对。
	sortActual, err := e.scanAll(sortPrefix+table+"|", prefixEnd(sortPrefix+table+"|"))
	if err != nil {
		return rep, err
	}
	rep.SortKeys = len(sortActual)
	for _, p := range sortActual {
		if _, ok := wantSort[p.Key]; ok {
			delete(wantSort, p.Key)
			continue
		}
		add(IndexIssue{Kind: issueDanglingSort, Key: p.Key, ID: keyTail(p.Key), Field: fieldOfSortKey(p.Key)},
			&verifyFix{key: p.Key, del: true})
	}
	for k := range wantSort {
		add(IndexIssue{Kind: issueMissingSort, Key: k, ID: keyTail(k), Field: fieldOfSortKey(k)},
			&verifyFix{key: k})
	}

	// 5. TTL：x| 是真值来源，e| 必须与它一一对应，且指向存在的记录。
	ttlKV, err := e.scanAll(ttlPrefix+table+"|", prefixEnd(ttlPrefix+table+"|"))
	if err != nil {
		return rep, err
	}
	rep.TTLKeys = len(ttlKV)
	deadlines := make(map[string]int64, len(ttlKV))
	for _, p := range ttlKV {
		id := strings.TrimPrefix(p.Key, ttlPrefix+table+"|")
		if len(p.Value) != 8 {
			add(IndexIssue{Kind: issueDanglingTTL, Key: p.Key, ID: id, Detail: "TTL 值不是 8 字节"},
				&verifyFix{key: p.Key, del: true})
			continue
		}
		if _, ok := recs[id]; !ok {
			add(IndexIssue{Kind: issueDanglingTTL, Key: p.Key, ID: id, Detail: "记录不存在"},
				&verifyFix{key: p.Key, del: true})
			continue
		}
		deadlines[id] = int64(binary.BigEndian.Uint64(p.Value))
	}
	// 到期索引是全局前缀，按表过滤。
	expKV, err := e.scanAll(expPrefix, prefixEnd(expPrefix))
	if err != nil {
		return rep, err
	}
	seenExp := make(map[string]struct{}, len(deadlines))
	for _, p := range expKV {
		deadline, tbl, id, ok := parseExpKey(p.Key)
		if !ok || tbl != table {
			continue
		}
		rep.ExpKeys++
		want, hasTTL := deadlines[id]
		if !hasTTL || want != deadline {
			add(IndexIssue{Kind: issueDanglingExp, Key: p.Key, ID: id,
				Detail: fmt.Sprintf("deadline=%d 与 TTL 元数据不一致", deadline)},
				&verifyFix{key: p.Key, del: true})
			continue
		}
		seenExp[id] = struct{}{}
	}
	for id, deadline := range deadlines {
		if _, ok := seenExp[id]; ok {
			continue
		}
		k := expKey(deadline, table, id)
		add(IndexIssue{Kind: issueMissingExp, Key: k, ID: id,
			Detail: fmt.Sprintf("deadline=%d 没有到期索引", deadline)},
			&verifyFix{key: k})
	}

	rep.Consistent = rep.Missing == 0 && rep.Dangling == 0 && len(rep.FixErrors) == 0

	// 6. 修复：所有差异放进一个 Update，要么全成要么全不落。
	if fix && len(fixes) > 0 {
		// 同一个键可能被两边都判到（先删后补）：后者胜出，避免自相矛盾。
		merged := make(map[string]verifyFix, len(fixes))
		order := make([]string, 0, len(fixes))
		for _, f := range fixes {
			if _, ok := merged[f.key]; !ok {
				order = append(order, f.key)
			}
			merged[f.key] = f
		}
		var errs []string
		_, err := e.db.Update(func(tx *arc.Tx) error {
			for _, k := range order {
				f := merged[k]
				if f.del {
					tx.Delete(f.key)
				} else {
					tx.Put(f.key, nil)
				}
			}
			return nil
		})
		if err != nil {
			errs = append(errs, err.Error())
		} else {
			rep.Fixed = len(order)
		}
		rep.FixErrors = errs
		if len(errs) == 0 {
			rep.Consistent = true
		}
	}
	return rep, nil
}

// scanAll 扫完一个前缀，limit=0 表示不限（管理操作，允许慢）。
func (e *Engine) scanAll(start, end string) ([]arc.KV, error) {
	return e.db.NewSnapshot().Scan(start, end, 0)
}

func howKind(kind string) string {
	if strings.HasPrefix(kind, "missing") {
		return "missing"
	}
	return "dangling"
}

// keyTail 取索引键末尾的 id（所有索引键都以 |<id> 结尾）。
func keyTail(k string) string {
	if i := strings.LastIndex(k, "|"); i >= 0 {
		return k[i+1:]
	}
	return ""
}

// fieldOfIdxKey 从 idx|<table>|<field>|<hex>|<id> 里取字段名。
func fieldOfIdxKey(k string) string {
	parts := strings.SplitN(k, "|", 4)
	if len(parts) < 3 {
		return ""
	}
	return parts[2]
}

// fieldOfSortKey 从 o|<table>|<field>|<enc>|<id> 里取字段名。
func fieldOfSortKey(k string) string { return fieldOfIdxKey(k) }

// parseExpKey 拆 e|<hex16 截止>|<table>|<id>。
func parseExpKey(k string) (deadline int64, table, id string, ok bool) {
	parts := strings.SplitN(strings.TrimPrefix(k, expPrefix), "|", 3)
	if len(parts) != 3 || len(parts[0]) != 16 {
		return 0, "", "", false
	}
	var b [8]byte
	if _, err := hex.Decode(b[:], []byte(parts[0])); err != nil {
		return 0, "", "", false
	}
	return int64(binary.BigEndian.Uint64(b[:])), parts[1], parts[2], true
}

// sortIssues 让报告顺序稳定，便于测试与人工比对。
func sortIssues(issues []IndexIssue) {
	sort.Slice(issues, func(i, j int) bool {
		if issues[i].Kind != issues[j].Kind {
			return issues[i].Kind < issues[j].Kind
		}
		return issues[i].Key < issues[j].Key
	})
}
