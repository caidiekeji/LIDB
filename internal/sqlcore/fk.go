package sqlcore

// 外键：列级 REFERENCES 与表级 FOREIGN KEY (a, b) REFERENCES t(x, y)，删除动作支持
// RESTRICT（默认）/ CASCADE / SET NULL。
//
// 实现方式与代价（如实写在代码里）：
//   - 子表写入：值非 NULL 时必须能在父表找到。父键是主键时点查，是单列索引时走索引，
//     是复合索引时用复合索引派生字段点查；都没有就全表扫（慢但正确）。
//   - 父表删除/改键：按动作处理——
//       RESTRICT  有子行引用就拒绝；
//       CASCADE   递归删掉子行（改键时改成新键）；
//       SET NULL  把子行的外键列置空。
//     级联沿外键图向下传播，层数上限 32 层，用来在环上停下并报错，不会无限递归。
//   - 复合外键的匹配是「所有列同时相等」，任一侧任一列为 NULL 时按 SQL 标准跳过检查。
//
// 明确不做：DEFERRABLE（延迟约束）。检查在语句执行时立即生效。

import (
	"errors"
	"fmt"
	"strings"
)

// parseRef 拆出 "表.列"；只写了表名时列名默认为 id（与主键默认规则一致）。
// parseRef 把 "<表>[.<列>]" 拆成表名与列名。
// 表名可能是库限定形式（lcj.categories），所以按**最后一个**点切：列名永远在末尾。
func parseRef(ref string) (string, string) {
	if i := strings.LastIndexByte(ref, '.'); i > 0 {
		return ref[:i], ref[i+1:]
	}
	return ref, "id"
}

// allFKs 把列级 REFERENCES 与表级 FOREIGN KEY 统一成一份外键清单。
// 列级外键没有独立名字，按「表_列_fkey」生成，与 PG 的默认命名一致。
func (sc *Schema) allFKs() []FKDef {
	var out []FKDef
	for _, c := range sc.Columns {
		if c.Ref == "" || strings.EqualFold(c.Name, sc.Primary) {
			continue
		}
		t, pcol := parseRef(c.Ref)
		out = append(out, FKDef{
			Name:     fkName(sc.Table, c),
			Cols:     []string{c.Name},
			RefTable: t,
			RefCols:  []string{pcol},
			OnDelete: c.OnDelete,
			Deferred: c.Deferred,
		})
	}
	out = append(out, sc.FKs...)
	return out
}

// fkOf 找覆盖某一列的外键（列的删除/改名要给外键让路）。
func fkOf(sc *Schema, col string) *FKDef {
	for i := range sc.FKs {
		if containsFold(sc.FKs[i].Cols, col) {
			return &sc.FKs[i]
		}
	}
	for _, c := range sc.Columns {
		if strings.EqualFold(c.Name, col) && c.Ref != "" {
			t, pc := parseRef(c.Ref)
			return &FKDef{Name: fkName(sc.Table, c), Cols: []string{c.Name}, RefTable: t, RefCols: []string{pc}, OnDelete: c.OnDelete}
		}
	}
	return nil
}

func fkName(table string, c ColDef) string {
	return table + "_" + c.Name + "_fkey"
}

// parentKeyValues 取一行的外键列值；任一列缺失/为空返回 ok=false（跳过检查）。
func parentKeyValues(vals map[string]Value, cols []string, id string, sc *Schema) ([]Value, bool) {
	out := make([]Value, len(cols))
	for i, c := range cols {
		v, ok := vals[c]
		if !ok {
			if strings.EqualFold(c, sc.Primary) && id != "" {
				v, ok = TextVal(id), true
			}
		}
		if !ok || v.IsNull() {
			return nil, false
		}
		out[i] = v
	}
	return out, true
}

// parentExists 判断父表里是否存在 (cols) = (vals) 的行。
func (s *Session) parentExists(parent string, cols []string, vals []Value) (bool, error) {
	psc, err := s.loadSchema(parent)
	if err != nil {
		return false, fmt.Errorf("sql: foreign key references unknown table %q: %v", parent, err)
	}
	for _, c := range cols {
		if _, ok := psc.colType(c); !ok {
			return false, fmt.Errorf("sql: foreign key references unknown column %q on %q", c, parent)
		}
	}
	if len(cols) == 1 && strings.EqualFold(psc.Primary, cols[0]) {
		_, err := s.get(parent, vals[0].Text())
		if err == ErrNotFound {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return true, nil
	}
	// 等值集合：单列走普通索引，多列走复合索引
	eq := make(map[string]Value, len(cols))
	for i, c := range cols {
		eq[strings.ToLower(c)] = vals[i]
	}
	if field, key, ok := psc.indexPath(eq); ok {
		rows, err := s.scanByField(parent, field, TextVal(key))
		if err == nil {
			if len(rows) > 0 {
				return true, nil
			}
			return false, nil
		}
	} else if len(cols) == 1 && psc.hasColumnIndex(cols[0]) {
		rows, err := s.scanByField(parent, cols[0], vals[0])
		if err == nil {
			return len(rows) > 0, nil
		}
	}
	rows, err := s.scanAll(parent, nil, nil, false)
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		pv := psc.typedVals(r.Doc)
		same := true
		for i, c := range cols {
			if strings.EqualFold(psc.Primary, c) {
				if r.ID != vals[i].Text() {
					same = false
					break
				}
				continue
			}
			if pv[c].Text() != vals[i].Text() {
				same = false
				break
			}
		}
		if same {
			return true, nil
		}
	}
	return false, nil
}

// checkForeignKeys 校验一行里的所有外键（NULL 不校验，与 SQL 标准一致）。
func (s *Session) checkForeignKeys(sc *Schema, vals map[string]Value) error {
	return s.checkFK(sc, vals, false)
}

// checkFK 检查一行的外键。deferred 约束在事务里跳过立即检查，改由 COMMIT 统一验；
// force=true 是 COMMIT 时的兜底检查，不再看 Deferred 标记。
func (s *Session) checkFK(sc *Schema, vals map[string]Value, force bool) error {
	for _, fk := range sc.allFKs() {
		if len(fk.Cols) == 1 && strings.EqualFold(fk.Cols[0], sc.Primary) {
			continue
		}
		if fk.Deferred && !force {
			if s.tx != nil {
				s.tx.deferFK(sc.Table)
				continue
			}
			// 不在事务里，延迟没有意义：立即检查（PG 在自动提交下同样如此）
		}
		key, ok := parentKeyValues(vals, fk.Cols, "", sc)
		if !ok {
			continue
		}
		found, err := s.parentExists(fk.RefTable, fk.RefCols, key)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("sql: insert or update on table %q violates foreign key %q: (%s)=(%s) is not present in table %q",
				sc.Table, fk.Name, strings.Join(fk.Cols, ","), joinValueText(key), fk.RefTable)
		}
	}
	return nil
}

// sameValues 比较两个键值序列（NULL 视为相等）。
func sameValues(a, b []Value) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].IsNull() && b[i].IsNull() {
			continue
		}
		if a[i].JSON() == nil || b[i].JSON() == nil {
			return false
		}
		if string(a[i].JSON()) != string(b[i].JSON()) {
			return false
		}
	}
	return true
}

func joinValueText(vals []Value) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = v.Text()
	}
	return strings.Join(parts, ",")
}

// childFK 描述「某张子表上的某个外键」。
type childFK struct {
	table string
	sc    *Schema
	fk    FKDef
}

// fksReferencing 列出所有指向 parent 的外键。pcol 为 "*" 表示任意被引用列。
func (s *Session) fksReferencing(parent, pcol string) ([]childFK, error) {
	names, err := s.userTables()
	if err != nil {
		return nil, err
	}
	var out []childFK
	for _, n := range names {
		sc, err := s.loadSchema(n)
		if err != nil {
			continue
		}
		for _, fk := range sc.allFKs() {
			if !strings.EqualFold(fk.RefTable, parent) {
				continue
			}
			if pcol != "*" && !containsFold(fk.RefCols, pcol) {
				continue
			}
			out = append(out, childFK{table: n, sc: sc, fk: fk})
		}
	}
	return out, nil
}

// childRows 找出某个外键下、指向给定父键值的所有子行。
func (s *Session) childRows(cf childFK, key []Value) ([]Row, error) {
	eq := make(map[string]Value, len(cf.fk.Cols))
	for i, c := range cf.fk.Cols {
		eq[strings.ToLower(c)] = key[i]
	}
	if len(cf.fk.Cols) == 1 {
		col := cf.fk.Cols[0]
		if cf.sc.hasColumnIndex(col) {
			if rows, err := s.scanByField(cf.table, col, key[0]); err == nil {
				return rows, nil
			}
		}
	}
	if field, kv, ok := cf.sc.indexPath(eq); ok {
		if rows, err := s.scanByField(cf.table, field, TextVal(kv)); err == nil {
			return rows, nil
		}
	}
	rows, err := s.scanAll(cf.table, nil, nil, false)
	if err != nil {
		return nil, err
	}
	out := rows[:0]
	for _, r := range rows {
		vals := cf.sc.typedVals(r.Doc)
		match := true
		for i, c := range cf.fk.Cols {
			if vals[c].Text() != key[i].Text() {
				match = false
				break
			}
		}
		if match {
			out = append(out, r)
		}
	}
	return out, nil
}

// maxCascadeDepth 是级联传播的层数上限：数据里有环时在这里停下并报错，而不是栈溢出。
const maxCascadeDepth = 32

// deleteWithActions 删一行，并按各子表外键的删除动作处理引用它的行。
func (s *Session) deleteWithActions(sc *Schema, r Row, depth int) (int, error) {
	if depth > maxCascadeDepth {
		return 0, fmt.Errorf("sql: delete cascade exceeded %d levels (possible cycle in foreign keys)", maxCascadeDepth)
	}
	vals := sc.typedVals(r.Doc)
	if _, ok := vals["id"]; !ok {
		vals["id"] = TextVal(r.ID)
	}
	// 被本表或其它表引用到的每个键都要处理
	fks, err := s.childFKsFor(sc)
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, cf := range fks {
		// 父键值：按外键引用的列从本行取
		key := make([]Value, len(cf.fk.RefCols))
		ok := true
		for i, rc := range cf.fk.RefCols {
			v, has := vals[rc]
			if !has && strings.EqualFold(rc, sc.Primary) {
				v, has = TextVal(r.ID), true
			}
			if !has || v.IsNull() {
				ok = false
				break
			}
			key[i] = v
		}
		if !ok {
			continue
		}
		children, err := s.childRows(cf, key)
		if err != nil {
			return deleted, err
		}
		// 子表就是本表时，跳过即将删除的这一行自身
		selfRef := strings.EqualFold(cf.table, sc.Table)
		for _, ch := range children {
			if selfRef && ch.ID == r.ID {
				continue
			}
			switch cf.fk.OnDelete {
			case "cascade":
				n, err := s.deleteWithActions(cf.sc, ch, depth+1)
				if err != nil {
					return deleted, err
				}
				deleted += n
			case "set_null":
				if err := s.nullOutChild(cf, ch); err != nil {
					return deleted, err
				}
			case "set_default":
				if err := s.defaultOutChild(cf, ch, sc.Table, key); err != nil {
					return deleted, err
				}
			default:
				return deleted, fmt.Errorf("sql: cannot delete from %q: table %q still references key (%s)=(%s) (foreign key %s RESTRICT)",
					sc.Table, cf.table, strings.Join(cf.fk.RefCols, ","), joinValueText(key), cf.fk.Name)
			}
		}
	}
	expect, err := s.casTs(sc.Table, r)
	if err != nil {
		return deleted, err
	}
	if _, err := s.write(sc.Table, r.ID, nil, expect); err != nil {
		if errors.Is(err, ErrNotFound) {
			return deleted, nil // 已被级联删掉
		}
		if errors.Is(err, ErrConflict) {
			return deleted, fmt.Errorf("sql: concurrent delete on %q, retry the statement", r.ID)
		}
		return deleted, err
	}
	return deleted + 1, nil
}

// childFKsFor 列出所有指向这张表（任意列）的外键，包括表自己引用自己。
func (s *Session) childFKsFor(sc *Schema) ([]childFK, error) {
	names, err := s.userTables()
	if err != nil {
		return nil, err
	}
	var out []childFK
	if !containsFold(names, sc.Table) {
		names = append(names, sc.Table)
	}
	for _, n := range names {
		csc := sc
		if !strings.EqualFold(n, sc.Table) {
			csc, err = s.loadSchema(n)
			if err != nil {
				continue
			}
		}
		for _, fk := range csc.allFKs() {
			if strings.EqualFold(fk.RefTable, sc.Table) {
				out = append(out, childFK{table: n, sc: csc, fk: fk})
			}
		}
	}
	return out, nil
}

// nullOutChild 把子行的外键列置空（ON DELETE SET NULL）。
func (s *Session) nullOutChild(cf childFK, row Row) error {
	vals := cf.sc.typedVals(row.Doc)
	for _, c := range cf.fk.Cols {
		vals[c] = NullVal()
	}
	// 外键列同时是 NOT NULL 列时无法置空：如实报错
	for _, c := range cf.sc.Columns {
		if !c.NotNull {
			continue
		}
		if containsFold(cf.fk.Cols, c.Name) && vals[c.Name].IsNull() {
			return fmt.Errorf("sql: cannot SET NULL on %q.%q: the column is NOT NULL", cf.table, c.Name)
		}
	}
	id, doc, err := s.buildRow(cf.sc, vals)
	if err != nil {
		return err
	}
	_, err = s.write(cf.table, id, doc, -1)
	return err
}

// defaultOutChild 把子行的外键列置变成默认值（ON DELETE SET DEFAULT）。
// 没声明 DEFAULT 的列按 SQL 标准置 NULL；置完之后外键必须仍能对上父行，
// 否则直接报错——不能写出一条挂空的外键引用。
func (s *Session) defaultOutChild(cf childFK, row Row, parentTable string, deletedKey []Value) error {
	vals := cf.sc.typedVals(row.Doc)
	for _, c := range cf.fk.Cols {
		def := ""
		for _, cd := range cf.sc.Columns {
			if strings.EqualFold(cd.Name, c) {
				def = cd.Default
				break
			}
		}
		if def == "" {
			vals[c] = NullVal()
			continue
		}
		de, err := ParseExpr(def)
		if err != nil {
			return fmt.Errorf("sql: bad DEFAULT on %q.%q: %v", cf.table, c, err)
		}
		v, err := eval(de, vals, nil)
		if err != nil {
			return fmt.Errorf("sql: evaluating DEFAULT on %q.%q: %v", cf.table, c, err)
		}
		cv, err := Coerce(v, mustType(cf.sc, c))
		if err != nil {
			return fmt.Errorf("sql: DEFAULT on %q.%q: %v", cf.table, c, err)
		}
		vals[c] = cv
	}
	// NOT NULL 列不许被置成 NULL
	for _, c := range cf.sc.Columns {
		if c.NotNull && containsFold(cf.fk.Cols, c.Name) && vals[c.Name].IsNull() {
			return fmt.Errorf("sql: cannot SET DEFAULT on %q.%q: the column is NOT NULL and has no DEFAULT", cf.table, c.Name)
		}
	}
	// 置完之后仍要落在父表上：父行正要被删，所以默认值指向它必须当场拦住。
	// 注意键取自子表的列（fk.Cols），不是父表的列名（RefCols）。
	key := make([]Value, len(cf.fk.Cols))
	for i, cc := range cf.fk.Cols {
		key[i] = vals[cc]
	}
	if strings.EqualFold(cf.fk.RefTable, parentTable) && sameValues(key, deletedKey) {
		return fmt.Errorf("sql: SET DEFAULT on %q points back at the row being deleted (%s)=(%s); give the column a default that references another parent",
			cf.table, strings.Join(cf.fk.Cols, ","), joinValueText(key))
	}
	ok, err := s.parentExists(cf.fk.RefTable, cf.fk.RefCols, key)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("sql: SET DEFAULT on %q left key (%s)=(%s) with no matching row in %q",
			cf.table, strings.Join(cf.fk.Cols, ","), joinValueText(key), cf.fk.RefTable)
	}
	id, doc, err := s.buildRow(cf.sc, vals)
	if err != nil {
		return err
	}
	_, err = s.write(cf.table, id, doc, -1)
	return err
}

type colRefPair struct {
	table string
	col   string
}

// childRefs 列出所有以 parent.col 为父键的 (子表, 子列)。col 为 "*" 表示任意列。
func (s *Session) childRefs(parent, pcol string) ([]colRefPair, error) {
	fks, err := s.fksReferencing(parent, pcol)
	if err != nil {
		return nil, err
	}
	var out []colRefPair
	for _, cf := range fks {
		for _, c := range cf.fk.Cols {
			out = append(out, colRefPair{table: cf.table, col: c})
		}
	}
	return out, nil
}

// referencedColumns 返回这张表里被外键引用的列集合；列不存在时返回空集（表示可随意删）。
func (s *Session) referencedColumns(table string) (map[string]bool, error) {
	fks, err := s.fksReferencing(table, "*")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, cf := range fks {
		for _, c := range cf.fk.RefCols {
			out[strings.ToLower(c)] = true
		}
	}
	return out, nil
}

// validateForeignTargets 建表时确认外键指向的表和列真实存在，避免建出一张「写了也没人管」的表。
func (s *Session) validateForeignTargets(sc *Schema) error {
	for _, fk := range sc.allFKs() {
		if len(fk.Cols) != len(fk.RefCols) {
			return fmt.Errorf("sql: foreign key %q has %d columns but references %d", fk.Name, len(fk.Cols), len(fk.RefCols))
		}
		for _, c := range fk.Cols {
			if _, ok := sc.colType(c); !ok {
				return fmt.Errorf("sql: foreign key %q uses unknown column %q", fk.Name, c)
			}
		}
		psc, err := s.loadSchema(fk.RefTable)
		if err != nil {
			return fmt.Errorf("sql: foreign key %q references unknown table %q", fk.Name, fk.RefTable)
		}
		for _, c := range fk.RefCols {
			if _, ok := psc.colType(c); !ok {
				return fmt.Errorf("sql: foreign key %q references unknown column %q on %q", fk.Name, c, fk.RefTable)
			}
		}
		if !psc.uniqueOn(fk.RefCols) {
			return fmt.Errorf("sql: foreign key %q must reference a primary key or a uniquely indexed column set (%s) on %q",
				fk.Name, strings.Join(fk.RefCols, ", "), fk.RefTable)
		}
		switch fk.OnDelete {
		case "", "restrict", "cascade", "set_null", "set_default":
		default:
			return fmt.Errorf("sql: foreign key %q has unsupported ON DELETE action %q", fk.Name, fk.OnDelete)
		}
	}
	return nil
}

// uniqueOn 判断一组列是否被主键或唯一索引完整覆盖。
func (sc *Schema) uniqueOn(cols []string) bool {
	if len(cols) == 1 && strings.EqualFold(sc.Primary, cols[0]) {
		return true
	}
	for _, idx := range append(append([][]string{}, sc.UniqueIdx...), sc.Indexes...) {
		if len(idx) != len(cols) {
			continue
		}
		same := true
		for i := range cols {
			if !strings.EqualFold(idx[i], cols[i]) {
				same = false
				break
			}
		}
		if same {
			return true
		}
	}
	return false
}

// propagateUpdate 改父键时同步子表：CASCADE 改成新键，SET NULL 置空，RESTRICT 拒绝。
func (s *Session) propagateUpdate(sc *Schema, r Row, newVals map[string]Value, depth int) error {
	if depth > maxCascadeDepth {
		return fmt.Errorf("sql: update cascade exceeded %d levels (possible cycle in foreign keys)", maxCascadeDepth)
	}
	fks, err := s.childFKsFor(sc)
	if err != nil {
		return err
	}
	old := sc.typedVals(r.Doc)
	if _, ok := old["id"]; !ok {
		old["id"] = TextVal(r.ID)
	}
	for _, cf := range fks {
		oldKey := make([]Value, len(cf.fk.RefCols))
		newKey := make([]Value, len(cf.fk.RefCols))
		changed, ok := false, true
		for i, rc := range cf.fk.RefCols {
			ov, has := old[rc]
			nv, has2 := newVals[rc]
			if !has && strings.EqualFold(rc, sc.Primary) {
				ov, has = TextVal(r.ID), true
			}
			if !has2 && strings.EqualFold(rc, sc.Primary) {
				nv, has2 = newVals[rc], true
			}
			if !has || !has2 || ov.IsNull() {
				ok = false
				break
			}
			oldKey[i], newKey[i] = ov, nv
			if ov.Text() != nv.Text() {
				changed = true
			}
		}
		if !ok || !changed {
			continue
		}
		children, err := s.childRows(cf, oldKey)
		if err != nil {
			return err
		}
		selfRef := strings.EqualFold(cf.table, sc.Table)
		for _, ch := range children {
			if selfRef && ch.ID == r.ID {
				continue
			}
			switch cf.fk.OnDelete {
			case "cascade":
				vals := cf.sc.typedVals(ch.Doc)
				if _, ok := vals["id"]; !ok {
					vals["id"] = TextVal(ch.ID)
				}
				for i, c := range cf.fk.Cols {
					vals[c] = newKey[i]
				}
				if err := s.checkForeignKeys(cf.sc, vals); err != nil {
					return err
				}
				if err := s.propagateUpdate(cf.sc, ch, vals, depth+1); err != nil {
					return err
				}
				id, doc, err := s.buildRow(cf.sc, vals)
				if err != nil {
					return err
				}
				if _, err := s.write(cf.table, id, doc, -1); err != nil {
					return err
				}
			case "set_null":
				if err := s.nullOutChild(cf, ch); err != nil {
					return err
				}
			default:
				return fmt.Errorf("sql: cannot update %q key (%s): table %q still references it (foreign key %s RESTRICT)",
					sc.Table, strings.Join(cf.fk.RefCols, ","), cf.table, cf.fk.Name)
			}
		}
	}
	return nil
}
