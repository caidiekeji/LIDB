package engine

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/caidiekeji/LIDB/internal/arc"
	"sort"
	"strings"
)

// 二级索引布局：idx|<table>|<field>|<hex(value)>|<id> → 空值。
// 值做 hex 编码，避免用户数据里的分隔符破坏键结构；只支持等值查询，
// 因此不需要保持值本身的可读顺序。
const idxPrefix = "idx|"

// maxIndexedFields / maxIndexValueLen 限制自动建索引的范围，
// 避免大文档把索引键空间撑爆。
const (
	maxIndexedFields  = 32
	maxIndexValueLen  = 128
	maxIndexTextBytes = 256
)

func idxKey(table, field, value, id string) string {
	return idxPrefix + table + "|" + field + "|" + hex.EncodeToString([]byte(value)) + "|" + id
}

func idxFieldPrefix(table, field string) string {
	return idxPrefix + table + "|" + field + "|"
}

func idxValuePrefix(table, field, value string) string {
	return idxFieldPrefix(table, field) + hex.EncodeToString([]byte(value)) + "|"
}

// scalarFields 取出文档顶层的标量字段（字符串/数字/布尔），用于建索引。
func scalarFields(doc json.RawMessage) map[string]string {
	out := make(map[string]string, 8)
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(doc, &obj); err != nil {
		return out
	}
	for k, raw := range obj {
		if len(out) >= maxIndexedFields {
			break
		}
		if !validName(k) {
			continue
		}
		v := strings.TrimSpace(string(raw))
		if v == "" {
			continue
		}
		switch v[0] {
		case '"': // 字符串
			var s string
			if json.Unmarshal(raw, &s) != nil {
				continue
			}
			if len(s) == 0 || len(s) > maxIndexValueLen {
				continue
			}
			out[k] = s
		case 't', 'f': // 布尔
			var b bool
			if json.Unmarshal(raw, &b) != nil {
				continue
			}
			out[k] = fmt.Sprintf("%t", b)
		default: // 数字（含负号与小数）
			var n json.Number
			if json.Unmarshal(raw, &n) != nil {
				continue
			}
			if len(n.String()) > maxIndexValueLen {
				continue
			}
			out[k] = n.String()
		}
	}
	return out
}

// indexKeys 返回一条文档对应的全部索引键。
func indexKeys(table, id string, fields map[string]string) []string {
	keys := make([]string, 0, len(fields))
	for f, v := range fields {
		keys = append(keys, idxKey(table, f, v, id))
	}
	sort.Strings(keys)
	return keys
}

func (e *Engine) QueryByField(table, field, value string, limit int) ([]Record, error) {
	p, err := e.QueryFieldPage(table, field, value, "", limit)
	if err != nil {
		return nil, err
	}
	return p.Records, nil
}

// QueryFieldPage 按字段等值查询并支持游标翻页（after = 上一页最后一条 id）。
func (e *Engine) QueryFieldPage(table, field, value, after string, limit int) (Page, error) {
	if !validName(table) || !validName(field) {
		return Page{}, fmt.Errorf("%w: bad table or field", ErrInvalid)
	}
	limit = clampLimit(limit)
	prefix := idxValuePrefix(table, field, value)
	start := prefix
	if after != "" {
		start = idAfter(prefix + after)
	}
	return e.scanIndexPage(table, prefix, start, limit)
}

// QueryOrdered 按声明的排序字段升序翻页。字段必须先用 SetSortKeys 声明并 ReindexTable 重建，
// 否则索引里没有数据——这里直接报错，不静默返回空列表。
func (e *Engine) QueryOrdered(table, field, after string, limit int) (Page, error) {
	if !validName(table) || !validName(field) {
		return Page{}, fmt.Errorf("%w: bad table or field", ErrInvalid)
	}
	declared, err := e.SortKeys(table)
	if err != nil {
		return Page{}, err
	}
	ok := false
	for _, f := range declared {
		if f == field {
			ok = true
			break
		}
	}
	if !ok {
		return Page{}, fmt.Errorf("%w: %q is not a declared sort field of %q (POST /v2/tables/{table}/sort-keys)", ErrInvalid, field, table)
	}
	limit = clampLimit(limit)
	if after == "" {
		return e.QueryOrderedKey(table, field, nil, "", limit)
	}
	doc, _, err := e.db.GetVersioned(recKey(table, after))
	if err != nil {
		return Page{}, fmt.Errorf("%w: cursor record %q not found, restart from the first page", ErrInvalid, after)
	}
	enc, ok := sortValueOf(doc, field)
	if !ok {
		return Page{}, fmt.Errorf("%w: cursor record %q has no sort value for %q", ErrInvalid, after, field)
	}
	return e.QueryOrderedKey(table, field, enc, after, limit)
}

// QueryOrderedKey 用「已编码的排序值 + 游标 id」定位，避免为了一个游标再查一次记录。
// 分片层必须用它：游标记录只落在某一个分片上，让每个分片各自去查会报 not found。
func (e *Engine) QueryOrderedKey(table, field string, enc []byte, afterID string, limit int) (Page, error) {
	if !validName(table) || !validName(field) {
		return Page{}, fmt.Errorf("%w: bad table or field", ErrInvalid)
	}
	limit = clampLimit(limit)
	prefix := sortPrefix + table + "|" + field + "|"
	start := prefix
	if len(enc) > 0 {
		start = idAfter(sortKey(table, field, enc, afterID))
	}
	return e.scanIndexPage(table, prefix, start, limit)
}

// scanIndexPage 扫一段索引键（idx| 或 o|），把命中的记录读出来。
// 索引可能残留（记录已删/已过期），所以「扫到 limit+1 条有效记录」才算这一页装满。
func (e *Engine) scanIndexPage(table, prefix, start string, limit int) (Page, error) {
	return e.scanIndexPageAt(table, prefix, start, limit, e.db.NewSnapshot())
}

// QueryFieldPageAt 在指定提交序号上做字段等值翻页。
func (e *Engine) QueryFieldPageAt(table, field, value, after string, limit int, ts uint64) (Page, error) {
	if !validName(table) || !validName(field) {
		return Page{}, fmt.Errorf("%w: bad table or field", ErrInvalid)
	}
	limit = clampLimit(limit)
	prefix := idxValuePrefix(table, field, value)
	start := prefix
	if after != "" {
		start = idAfter(prefix + after)
	}
	return e.scanIndexPageAt(table, prefix, start, limit, e.db.NewSnapshotAt(ts))
}

func (e *Engine) scanIndexPageAt(table, prefix, start string, limit int, snap *arc.Snapshot) (Page, error) {
	end := prefixEnd(prefix)
	cursor := start
	out := make([]Record, 0, limit)
	for {
		need := limit - len(out) + 1
		if need < 16 {
			need = 16
		}
		kv, err := snap.Scan(cursor, end, need)
		if err != nil {
			return Page{}, err
		}
		if len(kv) == 0 {
			break
		}
		for _, p := range kv {
			id := p.Key[strings.LastIndex(p.Key, "|")+1:]
			doc, ts, err := e.GetRecordAt(table, id, snap.Ts())
			if err != nil {
				continue // 残留索引项：记录已删或已过期
			}
			if len(out) == limit {
				return Page{Records: out, More: true}, nil
			}
			out = append(out, Record{ID: id, Doc: doc, Ts: ts})
		}
		cursor = idAfter(kv[len(kv)-1].Key)
		if len(kv) < need {
			break
		}
	}
	return Page{Records: out}, nil
}

// ReindexTable 重建一张表的二级索引，用于历史数据或索引规则变更后的修复。
func (e *Engine) ReindexTable(table string) (int, error) {
	if !validName(table) {
		return 0, fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	// 分页读全表：重建是管理操作，允许慢，但不能因为表大就拒绝执行（那等于功能缺失）。
	// 只累积「目标索引键」，不累积整表文档——后者会让 100 万行的表重建时吃掉几个 GB。
	e.sortMu.RLock()
	fields := append([]string(nil), e.sortKeys[table]...)
	e.sortMu.RUnlock()

	want := make(map[string]struct{}, 1<<12)
	n := 0
	after := ""
	for {
		// 页大小同时受条数与字节双重约束：本函数只保留索引键，但页本身是正文。
		page, err := e.listPageBudget(table, after, 1000, 2<<20)
		if err != nil {
			return 0, err
		}
		for _, r := range page.Records {
			n++
			if exp, err := e.expired(table, r.ID); err != nil {
				return 0, err
			} else if exp {
				continue
			}
			for _, k := range indexKeys(table, r.ID, scalarFields(r.Doc)) {
				want[k] = struct{}{}
			}
			for _, f := range fields {
				if enc, ok := sortValueOf(r.Doc, f); ok {
					want[sortKey(table, f, enc, r.ID)] = struct{}{}
				}
			}
		}
		if !page.More || len(page.Records) == 0 {
			break
		}
		after = page.Records[len(page.Records)-1].ID
	}

	// 清空旧索引键：同一批里对同一个键既 put 又 delete 会互相覆盖（同 ts），所以只删「不再需要」的。
	var old []string
	for _, prefix := range []string{idxPrefix + table + "|", sortPrefix + table + "|"} {
		err := e.scanPrefixStream(prefix, 1000, func(key string, _ []byte) error {
			if _, ok := want[key]; !ok {
				old = append(old, key)
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	// 一次事务提交：索引重建要么整体生效、要么整体不生效，中间不会出现
	// 「新键已写、旧键还在」的重复窗口。键列表直接交给库层构造，不再过一层 map。
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	if _, err := e.db.WriteBatchNils(keys, old); err != nil {
		return 0, err
	}
	return n, nil
}

func (e *Engine) indexPrefix(table string) string { return idxPrefix + table + "|" }

// QueryOrderedDesc 按声明的排序字段降序翻页。before 是上一页最后一条的 id（降序游标：严格更小）。
func (e *Engine) QueryOrderedDesc(table, field, before string, limit int) (Page, error) {
	if !validName(table) || !validName(field) {
		return Page{}, fmt.Errorf("%w: bad table or field", ErrInvalid)
	}
	declared, err := e.SortKeys(table)
	if err != nil {
		return Page{}, err
	}
	ok := false
	for _, f := range declared {
		if f == field {
			ok = true
			break
		}
	}
	if !ok {
		return Page{}, fmt.Errorf("%w: %q is not a declared sort field of %q (POST /v2/tables/{table}/sort-keys)", ErrInvalid, field, table)
	}
	limit = clampLimit(limit)
	if before == "" {
		return e.QueryOrderedDescKey(table, field, nil, "", limit)
	}
	doc, _, err := e.db.GetVersioned(recKey(table, before))
	if err != nil {
		return Page{}, fmt.Errorf("%w: cursor record %q not found, restart from the first page", ErrInvalid, before)
	}
	enc, ok := sortValueOf(doc, field)
	if !ok {
		return Page{}, fmt.Errorf("%w: cursor record %q has no sort value for %q", ErrInvalid, before, field)
	}
	return e.QueryOrderedDescKey(table, field, enc, before, limit)
}

// QueryOrderedDescKey 用「已编码排序值 + 游标 id」定位降序游标；分片层必须用它。
func (e *Engine) QueryOrderedDescKey(table, field string, enc []byte, beforeID string, limit int) (Page, error) {
	if !validName(table) || !validName(field) {
		return Page{}, fmt.Errorf("%w: bad table or field", ErrInvalid)
	}
	limit = clampLimit(limit)
	prefix := sortPrefix + table + "|" + field + "|"
	before := ""
	if len(enc) > 0 {
		before = sortKey(table, field, enc, beforeID)
	}
	return e.scanBackPage(table, prefix, before, limit, "")
}

// ListPageDesc 按 id 降序翻页（「最近写入的 N 条」用得上，前提是 id 带时间前缀）。
func (e *Engine) ListPageDesc(table, idPrefix, before string, limit int) (Page, error) {
	if !validName(table) {
		return Page{}, fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	limit = clampLimit(limit)
	head := recPrefix + table + "|"
	b := ""
	if before != "" {
		b = head + before
	}
	return e.scanBackPage(table, head+idPrefix, b, limit, head)
}

// scanBackPage 逆序扫一段键（记录或排序索引），读记录并过滤已过期的。
// trimHead 非空表示键里前缀部分要去掉才是 id；为空表示 id 是最后一个 '|' 之后的部分。
func (e *Engine) scanBackPage(table, prefix, before string, limit int, trimHead string) (Page, error) {
	snap := e.db.NewSnapshot()
	out := make([]Record, 0, limit)
	cur := before
	for {
		need := limit - len(out) + 1
		if need < 16 {
			need = 16
		}
		kv, err := snap.ScanBack(prefix, cur, need)
		if err != nil {
			return Page{}, err
		}
		if len(kv) == 0 {
			break
		}
		for _, p := range kv {
			var id string
			if trimHead != "" {
				id = strings.TrimPrefix(p.Key, trimHead)
			} else {
				id = p.Key[strings.LastIndex(p.Key, "|")+1:]
			}
			doc, ts, err := e.GetRecord(table, id)
			if err != nil {
				continue // 残留索引项或已过期
			}
			if len(out) == limit {
				return Page{Records: out, More: true}, nil
			}
			out = append(out, Record{ID: id, Doc: doc, Ts: ts})
		}
		cur = kv[len(kv)-1].Key
		if len(kv) < need {
			break
		}
	}
	return Page{Records: out}, nil
}
