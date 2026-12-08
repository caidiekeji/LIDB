package sqlcore

// ALTER TABLE：处理「线上表结构演进」这件最日常的事。
//
// 支持：ADD [COLUMN] / DROP [COLUMN] / RENAME COLUMN ... TO ... / RENAME TO。
//   - ADD COLUMN 一般只改元数据（文档是 JSON，缺字段读出来就是 NULL）；
//     但如果声明了 DEFAULT，会把默认值补写进存量行，老行不会读到 NULL；
//   - DROP COLUMN 会把该列从每一行里真正删掉（否则旧值会一直占空间）；
//   - RENAME COLUMN / RENAME TO 要改每一行的字段名或记录前缀，都是实打实的重写。
//
// 明确拒绝（并说明原因，不静默降级）：
//   - 删主键列、删参与索引的列、删被外键引用（父/子两侧）的列；
//   - 有 CHECK 约束引用该列时改名（约束以文本落盘，改名字要重写表达式，做不到就不装作做到了）；
//   - 表非空时新增 NOT NULL 列（没有 DEFAULT 支撑，补不出合法值）。

import (
	"encoding/json"
	"fmt"
	"strings"
)

func (s *Session) alterTable(x *AlterStmt) (*Result, error) {
	if err := s.noWriteCTE(x.Table); err != nil {
		return nil, err
	}
	sc, err := s.loadSchema(x.Table)
	if err != nil {
		return nil, err
	}
	switch x.Action {
	case "add_column":
		return s.alterAddColumn(sc, x)
	case "drop_column":
		return s.alterDropColumn(sc, x)
	case "rename_column":
		return s.alterRenameColumn(sc, x)
	case "rename_table":
		return s.alterRenameTable(sc, x)
	}
	return nil, fmt.Errorf("sql: unsupported ALTER TABLE action %q", x.Action)
}

// rewriteRows 遍历全表，用 fn 就地改一行；fn 返回 nil 表示这一行不变。
func (s *Session) rewriteRows(table string, fn func(vals map[string]Value) (map[string]Value, error)) (int, error) {
	rows, err := s.scanAll(table, nil, nil, false)
	if err != nil {
		return 0, err
	}
	sc, err := s.loadSchema(table)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range rows {
		vals := sc.typedVals(r.Doc)
		nv, err := fn(vals)
		if err != nil {
			return n, err
		}
		if nv == nil {
			continue
		}
		obj := make(map[string]json.RawMessage, len(nv))
		for k, v := range nv {
			obj[strings.ToLower(k)] = v.JSON()
		}
		doc, err := json.Marshal(obj)
		if err != nil {
			return n, err
		}
		expect, err := s.freshTs(table, r.ID)
		if err != nil {
			return n, err
		}
		if _, err := s.write(table, r.ID, doc, expect); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func (s *Session) alterAddColumn(sc *Schema, x *AlterStmt) (*Result, error) {
	col := x.Col
	if err := checkTableName(col.Name); err != nil {
		return nil, fmt.Errorf("sql: bad column %q", col.Name)
	}
	if _, ok := sc.colDef(col.Name); ok {
		return nil, fmt.Errorf("sql: column %q already exists on %q", col.Name, sc.Table)
	}
	if strings.EqualFold(col.Name, "id") {
		return nil, fmt.Errorf("sql: column name \"id\" is reserved (it mirrors the primary key)")
	}
	if col.Ref != "" {
		return nil, fmt.Errorf("sql: ADD COLUMN with a foreign key is not supported; add the column, then recreate the table with the constraint")
	}
	rows, err := s.scanAll(sc.Table, nil, nil, false)
	if err != nil {
		return nil, err
	}
	if col.NotNull && len(rows) > 0 && col.Default == "" {
		return nil, fmt.Errorf("sql: cannot add NOT NULL column %q to a non-empty table without DEFAULT", col.Name)
	}
	// 先验证 CHECK 在「新列为 NULL」的存量行上是否成立，避免加完才发现数据不合法
	if col.Check != "" {
		ck, err := ParseExpr(col.Check)
		if err != nil {
			return nil, fmt.Errorf("sql: bad CHECK on new column %q: %v", col.Name, err)
		}
		for _, r := range rows {
			t, known, err := evalBool(ck, sc.typedVals(r.Doc), nil)
			if err != nil {
				return nil, err
			}
			if known && !t {
				return nil, fmt.Errorf("sql: existing row %q violates CHECK on new column %q", r.ID, col.Name)
			}
		}
	}
	sc.Columns = append(sc.Columns, col)
	// 有 DEFAULT 就把存量行补上：不加这一步，老行读出来是 NULL，
	// 和「加了列并声明默认值」的直觉不一致（PG 11+ 也是这么补的）。
	if col.Default != "" && len(rows) > 0 {
		def, err := ParseExpr(col.Default)
		if err != nil {
			return nil, fmt.Errorf("sql: bad DEFAULT on new column %q: %v", col.Name, err)
		}
		if _, err := s.backfillRows(sc.Table, col.Name, def); err != nil {
			return nil, err
		}
	}
	if col.Unique {
		if err := s.db.store.SetSortKeys(sc.Table, []string{col.Name}); err != nil {
			return nil, err
		}
		if _, err := s.db.store.Reindex(sc.Table); err != nil {
			return nil, err
		}
		sc.Indexes = append(sc.Indexes, []string{col.Name})
	}
	if err := s.saveSchema(sc); err != nil {
		return nil, err
	}
	return &Result{Tag: "ALTER TABLE"}, nil
}

// backfillRows 把一个新列的默认值写进所有存量行。
// 直接改文档 JSON（新增字段），不经过 Schema.typedVals——此时新列还没落盘。
func (s *Session) backfillRows(table, name string, def Expr) (int, error) {
	rows, err := s.scanAll(table, nil, nil, false)
	if err != nil {
		return 0, err
	}
	sc, err := s.loadSchema(table)
	if err != nil {
		return 0, err
	}
	key := strings.ToLower(name)
	n := 0
	for _, r := range rows {
		v, err := eval(def, sc.typedVals(r.Doc), nil)
		if err != nil {
			return n, err
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(r.Doc, &obj); err != nil {
			return n, err
		}
		if obj == nil {
			obj = map[string]json.RawMessage{}
		}
		obj[key] = v.JSON()
		doc, err := json.Marshal(obj)
		if err != nil {
			return n, err
		}
		expect, err := s.freshTs(table, r.ID)
		if err != nil {
			return n, err
		}
		if _, err := s.write(table, r.ID, doc, expect); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func (s *Session) alterDropColumn(sc *Schema, x *AlterStmt) (*Result, error) {
	col, ok := sc.colDef(x.OldName)
	if !ok {
		if x.IfExists {
			return &Result{Tag: "ALTER TABLE"}, nil
		}
		return nil, &ErrNoColumn{Name: x.OldName, Table: sc.Table}
	}
	if strings.EqualFold(sc.Primary, col.Name) || strings.EqualFold(col.Name, "id") {
		return nil, fmt.Errorf("sql: cannot drop primary key column %q", col.Name)
	}
	for _, idx := range sc.Indexes {
		if containsFold(idx, col.Name) {
			return nil, fmt.Errorf("sql: cannot drop column %q: it is used by index (%s)", col.Name, strings.Join(idx, ", "))
		}
	}
	for _, c := range sc.Columns {
		if c.Check != "" && strings.Contains(strings.ToLower(c.Check), strings.ToLower(col.Name)) {
			return nil, fmt.Errorf("sql: cannot drop column %q: CHECK on column %q references it", col.Name, c.Name)
		}
	}
	// 子表引用本列（本表是父表）
	refs, err := s.childRefs(sc.Table, col.Name)
	if err != nil {
		return nil, err
	}
	if len(refs) > 0 {
		return nil, fmt.Errorf("sql: cannot drop column %q: table %q references it", col.Name, refs[0].table)
	}
	// 本列是外键（本表是子表）
	if col.Ref != "" || fkOf(sc, col.Name) != nil {
		return nil, fmt.Errorf("sql: cannot drop column %q: it carries a foreign key", col.Name)
	}

	lower := strings.ToLower(col.Name)
	n, err := s.rewriteRows(sc.Table, func(vals map[string]Value) (map[string]Value, error) {
		if _, ok := vals[lower]; !ok {
			return nil, nil
		}
		delete(vals, lower)
		return vals, nil
	})
	if err != nil {
		return nil, err
	}
	cols := make([]ColDef, 0, len(sc.Columns)-1)
	for _, c := range sc.Columns {
		if c.Name == col.Name {
			continue
		}
		cols = append(cols, c)
	}
	sc.Columns = cols
	if sc.Stats != nil {
		delete(sc.Stats, lower)
	}
	if err := s.saveSchema(sc); err != nil {
		return nil, err
	}
	return &Result{Tag: "ALTER TABLE", Affected: int64(n)}, nil
}

func (s *Session) alterRenameColumn(sc *Schema, x *AlterStmt) (*Result, error) {
	col, ok := sc.colDef(x.OldName)
	if !ok {
		return nil, &ErrNoColumn{Name: x.OldName, Table: sc.Table}
	}
	if err := checkTableName(x.NewName); err != nil {
		return nil, fmt.Errorf("sql: bad column %q", x.NewName)
	}
	if _, exists := sc.colDef(x.NewName); exists {
		return nil, fmt.Errorf("sql: column %q already exists on %q", x.NewName, sc.Table)
	}
	if strings.EqualFold(col.Name, sc.Primary) && !strings.EqualFold(col.Name, "id") {
		// 主键列改名要改主键声明与所有子表引用，风险大于收益，明确拒绝
		return nil, fmt.Errorf("sql: renaming the primary key column is not supported")
	}
	for _, c := range sc.Columns {
		if c.Check != "" && strings.Contains(strings.ToLower(c.Check), strings.ToLower(col.Name)) {
			return nil, fmt.Errorf("sql: cannot rename %q: CHECK on column %q references it by name", col.Name, c.Name)
		}
	}
	refs, err := s.childRefs(sc.Table, col.Name)
	if err != nil {
		return nil, err
	}
	if len(refs) > 0 {
		return nil, fmt.Errorf("sql: cannot rename %q: table %q references it", col.Name, refs[0].table)
	}
	oldLower, newLower := strings.ToLower(col.Name), strings.ToLower(x.NewName)
	n, err := s.rewriteRows(sc.Table, func(vals map[string]Value) (map[string]Value, error) {
		v, ok := vals[oldLower]
		if !ok {
			return nil, nil
		}
		delete(vals, oldLower)
		vals[newLower] = v
		return vals, nil
	})
	if err != nil {
		return nil, err
	}
	for i := range sc.Columns {
		if sc.Columns[i].Name == col.Name {
			sc.Columns[i].Name = x.NewName
		}
	}
	for i := range sc.Indexes {
		for j := range sc.Indexes[i] {
			if strings.EqualFold(sc.Indexes[i][j], col.Name) {
				sc.Indexes[i][j] = x.NewName
			}
		}
	}
	if sc.Stats != nil {
		if st, ok := sc.Stats[oldLower]; ok {
			delete(sc.Stats, oldLower)
			sc.Stats[newLower] = st
		}
	}
	if err := s.saveSchema(sc); err != nil {
		return nil, err
	}
	return &Result{Tag: "ALTER TABLE", Affected: int64(n)}, nil
}

func (s *Session) alterRenameTable(sc *Schema, x *AlterStmt) (*Result, error) {
	if err := checkTableName(x.NewName); err != nil {
		return nil, fmt.Errorf("sql: bad table name %q", x.NewName)
	}
	if strings.EqualFold(sc.Table, x.NewName) {
		return &Result{Tag: "ALTER TABLE"}, nil
	}
	if _, err := s.loadSchema(x.NewName); err == nil {
		return nil, fmt.Errorf("sql: table %q already exists", x.NewName)
	}
	// 子表还在往旧名字引用，先挡住
	refs, err := s.childRefs(sc.Table, "*")
	if err != nil {
		return nil, err
	}
	if len(refs) > 0 {
		return nil, fmt.Errorf("sql: cannot rename %q: table %q has a foreign key to it", sc.Table, refs[0].table)
	}
	rows, err := s.scanAll(sc.Table, nil, nil, false)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if _, err := s.write(x.NewName, r.ID, r.Doc, 0); err != nil {
			return nil, err
		}
	}
	old := sc.Table
	sc.Table = x.NewName
	if err := s.saveSchema(sc); err != nil {
		return nil, err
	}
	if _, err := s.db.store.DeleteAll(old); err != nil {
		return nil, err
	}
	if _, err := s.db.store.Del(catalogTable, old, -1); err != nil && err != ErrNotFound {
		return nil, err
	}
	return &Result{Tag: "ALTER TABLE", Affected: int64(len(rows))}, nil
}
