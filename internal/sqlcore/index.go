package sqlcore

// 复合（多列）索引。
//
// 引擎的二级索引是「单字段等值」，所以复合索引在 SQL 层落地为**派生字段**：
// 建索引时在文档里写一个隐藏列 __ix_a_b = value(a) + 0x1f + value(b)，
// 引擎会像普通字段一样为它建索引，等值查询 WHERE a=? AND b=? 拼出同样的键去点查。
//
// 代价与边界（明确写在这，不靠猜）：
//   - 每建一个复合索引，文档里多一个隐藏字段（走 SQL 查询看不到它）；
//   - 只支持完整前缀匹配（a=? AND b=?）；只有 a=? 时退回单列索引/全表扫；
//   - 派生键超过引擎的索引值上限（128 字节）时，写入直接报错，绝不静默漏索引
//     ——漏索引会让等值查询少返回行，比报错危险得多。

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	compositePrefix  = "__ix_"
	compositeSep     = "\x1f"
	maxIndexValueLen = 128
)

// compositeField 是某个复合索引在文档里的隐藏字段名。
func compositeField(cols []string) string {
	return compositePrefix + strings.ToLower(strings.Join(cols, "_"))
}

// compositeValue 把一组列值拼成派生键。任一值为 NULL 时返回 ok=false：
// NULL 不参与等值匹配，这条记录不进复合索引。
func compositeValue(vals map[string]Value, cols []string) (string, bool) {
	parts := make([]string, len(cols))
	for i, c := range cols {
		v, ok := vals[c]
		if !ok || v.IsNull() {
			return "", false
		}
		parts[i] = v.Text()
	}
	return strings.Join(parts, compositeSep), true
}

// addCompositeFields 在写库前把复合索引派生字段塞进文档。
// 值太长直接报错：宁可写入失败，也不能让索引少一条记录。
func addCompositeFields(sc *Schema, vals map[string]Value, obj map[string]json.RawMessage) error {
	for _, group := range sc.Indexes {
		if len(group) < 2 {
			continue
		}
		key, ok := compositeValue(vals, group)
		if !ok {
			continue
		}
		if len(key) > maxIndexValueLen {
			return fmt.Errorf("sql: value of composite index (%s) is %d bytes, exceeds the %d-byte index limit",
				strings.Join(group, ","), len(key), maxIndexValueLen)
		}
		obj[compositeField(group)] = TextVal(key).JSON()
	}
	return nil
}

// indexPath 找一条 WHERE 能用的复合索引，返回隐藏字段名与要点的键值。
func (sc *Schema) indexPath(eq map[string]Value) (field, key string, ok bool) {
	best := -1
	for _, group := range sc.Indexes {
		if len(group) < 2 {
			continue
		}
		vals := make(map[string]Value, len(group))
		all := true
		for _, c := range group {
			v, has := eq[strings.ToLower(c)]
			if !has || v.IsNull() {
				all = false
				break
			}
			vals[c] = v
		}
		if !all {
			continue
		}
		k, fine := compositeValue(vals, group)
		if !fine || len(k) > maxIndexValueLen {
			continue
		}
		if len(group) > best {
			best = len(group)
			field, key, ok = compositeField(group), k, true
		}
	}
	return field, key, ok
}

// equalityMap 从 WHERE 的顶层 AND 里收集「列 = 常量」。
// 只认字面量和参数，函数/算术不参与——索引键必须能在执行前算出来。
func equalityMap(e Expr, args []Value) map[string]Value {
	out := map[string]Value{}
	for _, c := range splitConjuncts(e) {
		b, ok := c.(*BinaryExpr)
		if !ok || b.Op != "=" {
			continue
		}
		col, ok := b.L.(*ColExpr)
		if !ok {
			continue
		}
		v, err := constValue(b.R, args)
		if err != nil {
			continue
		}
		out[strings.ToLower(col.Name)] = v
	}
	return out
}

// constValue 只对「常量表达式」求值：字面量/参数，以及它们的一层标量运算。
func constValue(e Expr, args []Value) (Value, error) {
	switch x := e.(type) {
	case *LitExpr:
		return x.V, nil
	case *ParamExpr:
		if x.N <= 0 || x.N > len(args) {
			return NullVal(), fmt.Errorf("missing parameter")
		}
		return args[x.N-1], nil
	case *UnaryExpr:
		if _, err := constValue(x.X, args); err != nil {
			return NullVal(), err
		}
		return eval(x, nil, args)
	case *BinaryExpr:
		if _, err := constValue(x.L, args); err != nil {
			return NullVal(), err
		}
		if _, err := constValue(x.R, args); err != nil {
			return NullVal(), err
		}
		return eval(x, nil, args)
	}
	return NullVal(), fmt.Errorf("not a constant")
}

// compositeLookup 尝试用复合索引点查；命不中返回 ok=false，由调用方回落全表扫。
func (s *Session) compositeLookup(table string, sc *Schema, where Expr, args []Value) ([]Row, bool, error) {
	if where == nil || sc == nil || len(sc.Indexes) == 0 {
		return nil, false, nil
	}
	eq := equalityMap(where, args)
	if len(eq) < 2 {
		return nil, false, nil
	}
	field, key, ok := sc.indexPath(eq)
	if !ok {
		return nil, false, nil
	}
	rows, err := s.scanByField(table, field, TextVal(key))
	if err != nil {
		return nil, false, err // 索引不可用时老实回落，不让查询失败
	}
	filtered, err := filterRows(rows, where, args, sc)
	if err != nil {
		return nil, false, err
	}
	return filtered, true, nil
}

// checkUniqueExisting 确认某组列上存量数据没有重复值（建唯一索引/唯一约束时用）。
func (s *Session) checkUniqueExisting(sc *Schema, cols []string) error {
	rows, err := s.scanAll(sc.Table, nil, nil, false)
	if err != nil {
		return err
	}
	seen := make(map[string]string, len(rows))
	for _, r := range rows {
		vals := sc.typedVals(r.Doc)
		key, ok := compositeValue(vals, cols)
		if len(cols) == 1 {
			v, has := vals[cols[0]]
			if !has || v.IsNull() {
				continue
			}
			key, ok = v.Text(), true
		}
		if !ok {
			continue
		}
		if prev, dup := seen[key]; dup {
			return fmt.Errorf("sql: cannot create unique index on (%s): rows %q and %q have the same value",
				strings.Join(cols, ", "), prev, r.ID)
		}
		seen[key] = r.ID
	}
	return nil
}

// createCompositeIndex 落实一个多列索引：登记清单 + 重写历史行补派生字段。
func (s *Session) createCompositeIndex(x *CreateIndexStmt, sc *Schema) (*Result, error) {
	group := make([]string, len(x.Cols))
	for i, c := range x.Cols {
		def, ok := sc.colDef(c)
		if !ok {
			return nil, &ErrNoColumn{Name: c, Table: x.Table}
		}
		group[i] = def.Name
	}
	if len(compositeField(group)) > 64 {
		return nil, fmt.Errorf("sql: index name derived from (%s) is too long", strings.Join(group, ","))
	}
	for _, g := range sc.Indexes {
		if strings.EqualFold(strings.Join(g, ","), strings.Join(group, ",")) {
			return &Result{Tag: "CREATE INDEX"}, nil // 幂等：已存在就不重复建
		}
	}
	// 唯一复合索引要在登记前确认存量数据不冲突，否则这条约束从第一天就是假的
	if x.Unique {
		if err := s.checkUniqueExisting(sc, group); err != nil {
			return nil, err
		}
	}
	sc.Indexes = append(sc.Indexes, group)
	if x.Unique {
		sc.UniqueIdx = append(sc.UniqueIdx, group)
	}
	if err := s.saveSchema(sc); err != nil {
		return nil, err
	}

	// 历史行补派生字段：一次全表重写，代价与 Reindex 同级
	field := compositeField(group)
	rows, err := s.scanAll(x.Table, nil, nil, false)
	if err != nil {
		return nil, err
	}
	var n int64
	for _, r := range rows {
		vals := sc.typedVals(r.Doc)
		key, ok := compositeValue(vals, group)
		if !ok {
			continue
		}
		if len(key) > maxIndexValueLen {
			return nil, fmt.Errorf("sql: row %q has a %d-byte composite key, exceeds the %d-byte index limit; index not created",
				r.ID, len(key), maxIndexValueLen)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(r.Doc, &obj); err != nil {
			return nil, fmt.Errorf("sql: corrupt row %q: %v", r.ID, err)
		}
		obj[field] = TextVal(key).JSON()
		doc, err := json.Marshal(obj)
		if err != nil {
			return nil, err
		}
		if _, err := s.write(x.Table, r.ID, doc, int64(r.Ts)); err != nil {
			return nil, err
		}
		n++
	}
	return &Result{Tag: fmt.Sprintf("CREATE INDEX %d", n), Affected: n}, nil
}
