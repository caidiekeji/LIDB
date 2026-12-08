package sqlcore

// 外键：列级 REFERENCES 父表(列)，默认且唯一的行为是 RESTRICT。
//
// 实现方式与代价（如实写在代码里）：
//   - 子表写入：值非 NULL 时必须能在父表找到（父表列是主键时走主键点查，否则走二级索引，
//     都没有就全表扫）。这保证「插进去的子行一定有父行」。
//   - 父表删除：删之前反查所有子表，只要有一行还引用这条记录就拒绝（RESTRICT），
//     不做级联删除——级联删除在多表上不是一句 DELETE 能保证原子的。
//   - 父表修改被引用的键：同样反查子表，有引用就拒绝。
//
// 明确不做：多列外键、ON DELETE CASCADE / SET NULL、延迟约束（DEFERRABLE）。

import (
	"fmt"
	"strings"
)

// parseRef 拆出 "表.列"；只写了表名时列名默认为 id（与主键默认规则一致）。
func parseRef(ref string) (string, string) {
	if i := strings.IndexByte(ref, '.'); i > 0 {
		return ref[:i], ref[i+1:]
	}
	return ref, "id"
}

// parentExists 判断父表里是否存在该值。
func (s *Session) parentExists(parent, col string, v Value) (bool, error) {
	psc, err := s.loadSchema(parent)
	if err != nil {
		return false, fmt.Errorf("sql: foreign key references unknown table %q: %v", parent, err)
	}
	if _, ok := psc.colType(col); !ok {
		return false, fmt.Errorf("sql: foreign key references unknown column %q on %q", col, parent)
	}
	if strings.EqualFold(psc.Primary, col) {
		_, err := s.get(parent, v.Text())
		if err == ErrNotFound {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return true, nil
	}
	if psc.hasColumnIndex(col) {
		rows, err := s.scanByField(parent, col, v)
		if err == nil {
			for _, r := range rows {
				if strings.EqualFold(psc.typedVals(r.Doc)[col].Text(), v.Text()) {
					return true, nil
				}
			}
			return false, nil
		}
	}
	rows, err := s.scanAll(parent, nil, nil, false)
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		if strings.EqualFold(psc.typedVals(r.Doc)[col].Text(), v.Text()) {
			return true, nil
		}
	}
	return false, nil
}

// checkForeignKeys 校验一行里的所有外键列（NULL 不校验，与 SQL 标准一致）。
func (s *Session) checkForeignKeys(sc *Schema, vals map[string]Value) error {
	for _, c := range sc.Columns {
		if c.Ref == "" || c.Name == sc.Primary {
			continue
		}
		v, ok := vals[c.Name]
		if !ok || v.IsNull() {
			continue
		}
		parent, pcol := parseRef(c.Ref)
		found, err := s.parentExists(parent, pcol, v)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("sql: insert or update on table %q violates foreign key %q: key (%s)=%s is not present in table %q",
				sc.Table, fkName(sc.Table, c), c.Name, v.Text(), parent)
		}
	}
	return nil
}

// childRefs 列出所有以 parent.col 为父键的 (子表, 子列)。
func (s *Session) childRefs(parent, pcol string) ([]colRefPair, error) {
	names, err := s.userTables()
	if err != nil {
		return nil, err
	}
	var out []colRefPair
	for _, n := range names {
		if strings.EqualFold(n, parent) {
			continue
		}
		sc, err := s.loadSchema(n)
		if err != nil {
			continue
		}
		for _, c := range sc.Columns {
			if c.Ref == "" {
				continue
			}
			t, col := parseRef(c.Ref)
			if strings.EqualFold(t, parent) && strings.EqualFold(col, pcol) {
				out = append(out, colRefPair{table: n, col: c.Name})
			}
		}
	}
	return out, nil
}

type colRefPair struct {
	table string
	col   string
}

// checkNoChildren 在删除/改父键前反查子表：有引用就报错（RESTRICT）。
func (s *Session) checkNoChildren(parent, pcol string, v Value, selfTable, selfID string) error {
	refs, err := s.childRefs(parent, pcol)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		csc, err := s.loadSchema(ref.table)
		if err != nil {
			continue
		}
		rows, err := s.scanAll(ref.table, nil, nil, false)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if strings.EqualFold(ref.table, selfTable) && r.ID == selfID {
				continue
			}
			cv := csc.typedVals(r.Doc)[ref.col]
			if cv.IsNull() {
				continue
			}
			if strings.EqualFold(cv.Text(), v.Text()) {
				return fmt.Errorf("sql: cannot delete or update %q key %s=%s: table %q still references it (foreign key RESTRICT)",
					parent, pcol, v.Text(), ref.table)
			}
		}
	}
	return nil
}

func fkName(table string, c ColDef) string {
	return table + "_" + c.Name + "_fkey"
}

// referencedColumns 返回这张表里被外键引用的列集合（删除/更新前只需看这些列）。
func (s *Session) referencedColumns(table string) (map[string]bool, error) {
	names, err := s.userTables()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, n := range names {
		if strings.EqualFold(n, table) {
			continue
		}
		sc, err := s.loadSchema(n)
		if err != nil {
			continue
		}
		for _, c := range sc.Columns {
			if c.Ref == "" {
				continue
			}
			t, col := parseRef(c.Ref)
			if strings.EqualFold(t, table) {
				out[strings.ToLower(col)] = true
			}
		}
	}
	return out, nil
}

// validateForeignTargets 建表时确认外键指向的表和列真实存在，避免建出一张「写了也没人管」的表。
func (s *Session) validateForeignTargets(sc *Schema) error {
	for _, c := range sc.Columns {
		if c.Ref == "" {
			continue
		}
		parent, pcol := parseRef(c.Ref)
		psc, err := s.loadSchema(parent)
		if err != nil {
			return fmt.Errorf("sql: foreign key %q references unknown table %q", fkName(sc.Table, c), parent)
		}
		if _, ok := psc.colType(pcol); !ok {
			return fmt.Errorf("sql: foreign key %q references unknown column %q on %q", fkName(sc.Table, c), pcol, parent)
		}
		if !strings.EqualFold(psc.Primary, pcol) && !psc.hasColumnIndex(pcol) {
			return fmt.Errorf("sql: foreign key %q must reference a primary key or uniquely indexed column (add UNIQUE to %q.%q first)",
				fkName(sc.Table, c), parent, pcol)
		}
	}
	return nil
}

// checkDeleteParents 删行前确认没有任何子表引用这行的被引用列。
func (s *Session) checkDeleteParents(sc *Schema, r Row, refCols map[string]bool) error {
	if len(refCols) == 0 {
		return nil
	}
	vals := sc.typedVals(r.Doc)
	for _, c := range sc.Columns {
		if !refCols[strings.ToLower(c.Name)] {
			continue
		}
		v := vals[c.Name]
		if c.Name == sc.Primary {
			v = TextVal(r.ID)
		}
		if v.IsNull() {
			continue
		}
		if err := s.checkNoChildren(sc.Table, c.Name, v, sc.Table, r.ID); err != nil {
			return err
		}
	}
	return nil
}

// checkReferencedChange 更新被外键引用的键时，旧值仍然被子表引用就拒绝。
func (s *Session) checkReferencedChange(sc *Schema, r Row, newVals map[string]Value) error {
	refCols, err := s.referencedColumns(sc.Table)
	if err != nil {
		return err
	}
	if len(refCols) == 0 {
		return nil
	}
	old := sc.typedVals(r.Doc)
	for _, c := range sc.Columns {
		if !refCols[strings.ToLower(c.Name)] {
			continue
		}
		if strings.EqualFold(sc.Primary, c.Name) {
			continue // 主键变更在写入路径上已经按「换一条记录」处理
		}
		ov, nv := old[c.Name], newVals[c.Name]
		if ov.Text() == nv.Text() {
			continue
		}
		if ov.IsNull() {
			continue
		}
		if err := s.checkNoChildren(sc.Table, c.Name, ov, sc.Table, r.ID); err != nil {
			return err
		}
	}
	return nil
}
