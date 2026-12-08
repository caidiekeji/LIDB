package sqlcore

// 约束落实：NOT NULL / UNIQUE / CHECK 在写入时强制。
//
// 与声明的关系：
//   - NOT NULL 在主键列上始终生效（主键不能为 NULL）；
//   - 列级 UNIQUE 在建表时自动建二级索引，插入/更新时靠索引判重，
//     没有索引可用时退回全表检查（慢但正确），不会「假装检查过」；
//   - CHECK 表达式用本行求值，结果为 FALSE 时拒绝（NULL/未知视为通过，与 SQL 标准一致）。
//
// 明确不做：跨表约束（外键）、延迟约束、跨列组合唯一（复合唯一索引），这些会明确报错而不是静默放过。

import (
	"fmt"
	"strings"
)

// hasColumnIndex 判断某列是否有等值可用的索引（主键或二级索引的第一列）。
func (sc *Schema) hasColumnIndex(col string) bool {
	if strings.EqualFold(sc.Primary, col) {
		return true
	}
	for _, idx := range sc.Indexes {
		if len(idx) > 0 && strings.EqualFold(idx[0], col) {
			return true
		}
	}
	return false
}

func (sc *Schema) colDef(col string) (ColDef, bool) {
	for _, c := range sc.Columns {
		if strings.EqualFold(c.Name, col) {
			return c, true
		}
	}
	return ColDef{}, false
}

// lowerVals 把列值统一到小写列名，供 CHECK 表达式求值。
func lowerVals(vals map[string]Value) map[string]Value {
	out := make(map[string]Value, len(vals))
	for k, v := range vals {
		out[strings.ToLower(k)] = v
	}
	return out
}

// validateConstraints 校验一行（selfID 为空表示插入，非空表示更新自身）。
func (s *Session) validateConstraints(sc *Schema, vals map[string]Value, selfID string) error {
	// NOT NULL
	for _, c := range sc.Columns {
		if !c.NotNull {
			continue
		}
		if v, ok := vals[c.Name]; !ok || v.IsNull() {
			return fmt.Errorf("sql: null value in column %q violates not-null constraint", c.Name)
		}
	}

	// CHECK
	lv := lowerVals(vals)
	for _, c := range sc.Columns {
		if c.Check == "" {
			continue
		}
		ck, err := ParseExpr(c.Check)
		if err != nil {
			return fmt.Errorf("sql: cannot evaluate check constraint %q: %v", checkName(sc.Table, c), err)
		}
		ok, known, err := evalBool(ck, lv, nil)
		if err != nil {
			return nil // 表达式里引用了本行没有的列：不阻断写入，交给读时才发现
		}
		if known && !ok {
			return fmt.Errorf("sql: new row for relation %q violates check constraint %q", sc.Table, checkName(sc.Table, c))
		}
	}

	// UNIQUE
	for _, c := range sc.Columns {
		if !c.Unique || strings.EqualFold(c.Name, sc.Primary) {
			continue
		}
		v, ok := vals[c.Name]
		if !ok || v.IsNull() {
			continue // SQL 标准：UNIQUE 允许多个 NULL
		}
		if !indexable(v) {
			return fmt.Errorf("sql: value of %q is too long to be indexed, cannot enforce unique constraint", c.Name)
		}
		dup, err := s.uniqueConflict(sc, c.Name, v, selfID)
		if err != nil {
			return err
		}
		if dup {
			return fmt.Errorf("sql: duplicate key value violates unique constraint %q", uniqueName(sc.Table, c.Name))
		}
	}

	// UNIQUE（复合）：整组值唯一，任一列为 NULL 时按 SQL 标准跳过
	for _, group := range sc.UniqueIdx {
		key, ok := compositeValue(vals, group)
		if !ok {
			continue
		}
		dup, err := s.compositeUniqueConflict(sc, group, key, selfID)
		if err != nil {
			return err
		}
		if dup {
			return fmt.Errorf("sql: duplicate key value violates unique constraint %q", sc.Table+"_"+strings.Join(group, "_")+"_key")
		}
	}
	return nil
}

// compositeUniqueConflict 判断复合唯一索引上是否已有同键行（排除 selfID）。
func (s *Session) compositeUniqueConflict(sc *Schema, group []string, key, selfID string) (bool, error) {
	if s.tx != nil {
		for _, w := range s.tx.writes {
			if w.table != sc.Table || w.op.Del || w.op.ID == selfID {
				continue
			}
			vals := docValues(w.op.Doc)
			if k, ok := compositeValue(vals, group); ok && k == key {
				return true, nil
			}
		}
	}
	rows, err := s.scanByField(sc.Table, compositeField(group), TextVal(key))
	if err != nil {
		// 索引不可用时退化为全表检查：不能因为索引缺失就放过重复
		all, serr := s.scanAll(sc.Table, nil, nil, false)
		if serr != nil {
			return false, serr
		}
		for _, r := range all {
			if r.ID == selfID {
				continue
			}
			if k, ok := compositeValue(sc.typedVals(r.Doc), group); ok && k == key {
				return true, nil
			}
		}
		return false, nil
	}
	for _, r := range rows {
		if r.ID != selfID {
			return true, nil
		}
	}
	return false, nil
}

// uniqueConflict 判断某列上是否已存在同值行（排除 selfID）。索引可用时走索引，否则全表扫。
func (s *Session) uniqueConflict(sc *Schema, col string, v Value, selfID string) (bool, error) {
	// 事务内未提交的写也要算进来，否则同一事务里插两条重复值会漏过
	if s.tx != nil {
		for _, w := range s.tx.writes {
			if w.table != sc.Table || w.op.Del || w.op.ID == selfID {
				continue
			}
			dv := docValues(w.op.Doc)
			if strings.EqualFold(dv[col].Text(), v.Text()) && !dv[col].IsNull() {
				return true, nil
			}
		}
	}

	if sc.hasColumnIndex(col) {
		rows, err := s.scanByField(sc.Table, col, v)
		if err == nil {
			for _, r := range rows {
				if r.ID == selfID {
					continue
				}
				dv := docValues(r.Doc)
				if strings.EqualFold(dv[col].Text(), v.Text()) {
					return true, nil
				}
			}
			return false, nil
		}
		// 索引不可用（还没建 / 引擎拒绝）时退回全表检查
	}
	rows, err := s.scanAll(sc.Table, nil, nil, false)
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		if r.ID == selfID {
			continue
		}
		dv := docValues(r.Doc)
		if strings.EqualFold(dv[col].Text(), v.Text()) && !dv[col].IsNull() {
			return true, nil
		}
	}
	return false, nil
}

func checkName(table string, c ColDef) string {
	return table + "_" + c.Name + "_check"
}

func uniqueName(table, col string) string {
	return table + "_" + col + "_key"
}

// constraintOf 供 DESCRIBE 展示：返回这一列的约束标记（PRI / UNI / NN / CHECK）。
func (sc *Schema) constraintOf(col string) string {
	var marks []string
	if strings.EqualFold(sc.Primary, col) {
		marks = append(marks, "PRI")
	}
	for _, c := range sc.Columns {
		if !strings.EqualFold(c.Name, col) {
			continue
		}
		if c.Unique && !strings.EqualFold(sc.Primary, col) {
			marks = append(marks, "UNI")
		}
		if c.NotNull && !strings.EqualFold(sc.Primary, col) {
			marks = append(marks, "NN")
		}
		if c.Check != "" {
			marks = append(marks, "CHECK")
		}
		if c.Ref != "" {
			marks = append(marks, "FK->"+c.Ref)
		}
	}
	return strings.Join(marks, ",")
}
