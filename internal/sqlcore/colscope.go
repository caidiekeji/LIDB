package sqlcore

// 按表归属解析列引用（列级权限用）。
//
// 0.18 的做法是「语句里出现被禁列名就拒」：安全，但 JOIN 时同名列会误伤
// ——`orders JOIN customers ... ` 里 `id` 属于两张表，禁了 customers.id 却把
// orders.id 的查询一起挡了。误伤可见，但用户只会觉得「这功能不好用」。
//
// 这里做真正的名字解析：进 SELECT 时建作用域（表名 + 别名），列引用先按限定名
// 找表，裸列名则看当前作用域里「声明了这一列的表」有几张——
//   - 恰好一张：归属确定，可以按表精确判定；
//   - 多张：歧义（SQL 本身会报 ambiguous column），交给上层保守处理；
//   - 一张都没有 / 没有 schema：未知，同样保守处理。
// 派生表与 CTE 的列不是基表列（可能被重命名、被计算），一律记「未知」——
// 猜它是哪张基表只会给出一个看起来精确、实际错误的答案。

import (
	"sort"
	"strings"
)

// ColumnHit 是一次列引用及其归属。
type ColumnHit struct {
	Name  string // 列名，小写
	Table string // 归属表（小写）；未知时为空
	Exact bool   // 归属是否确定
}

// ColumnResolver 给出某张表的列名（小写）与是否存在。
type ColumnResolver func(table string) ([]string, bool)

// ColumnRefsScoped 解析语句里每个列引用归属哪张表。
//
// 同一列名可能出现在多处（SELECT、WHERE、子查询），每个作用域各判一次：
// 只要有一处归属到「被禁的那张表」，这次访问就该被拒。
func ColumnRefsScoped(sql string, resolve ColumnResolver) ([]ColumnHit, error) {
	st, err := Parse(sql)
	if err != nil {
		return nil, err
	}
	w := &scopeWalker{
		resolve: resolve,
		seen:    map[string]bool{},
		cols:    map[string][]string{},
	}
	w.stmt(st, &scope{})
	out := w.hits
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Table < out[j].Table
	})
	return out, nil
}

// tableRef 是作用域里的一张表：别名（为空表示用表名）与真表名。
// derived=true 表示它来自派生表/CTE/UNION，列归属不可知。
type tableRef struct {
	alias   string
	table   string
	derived bool
}

type scope struct {
	parent *scope
	refs   []tableRef
}

func (s *scope) lookup(qual string) (tableRef, bool) {
	for c := s; c != nil; c = c.parent {
		for _, r := range c.refs {
			if r.alias == qual || (r.alias == "" && r.table == qual) {
				return r, true
			}
		}
	}
	return tableRef{}, false
}

func (s *scope) visible() []*scope {
	var out []*scope
	for c := s; c != nil; c = c.parent {
		out = append(out, c)
	}
	return out
}

type scopeWalker struct {
	resolve ColumnResolver
	seen    map[string]bool // 去重键：name|table|exact
	cols    map[string][]string
	hits    []ColumnHit
}

func (w *scopeWalker) addHit(h ColumnHit) {
	key := h.Name + "|" + h.Table
	if h.Exact {
		key += "|exact"
	}
	if w.seen[key] {
		return
	}
	w.seen[key] = true
	w.hits = append(w.hits, h)
}

func (w *scopeWalker) columnsOf(table string) []string {
	if w.cols == nil {
		w.cols = map[string][]string{}
	}
	if c, ok := w.cols[table]; ok {
		return c
	}
	var out []string
	if w.resolve != nil {
		if got, ok := w.resolve(table); ok {
			out = got
		}
	}
	w.cols[table] = out
	return out
}

// addCol 解析一个列引用。
func (w *scopeWalker) addCol(sc *scope, name, qual string) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return
	}
	if qual != "" {
		qual = strings.ToLower(strings.TrimSpace(qual))
		if r, ok := sc.lookup(qual); ok {
			if r.derived {
				w.addHit(ColumnHit{Name: name})
				return
			}
			w.addHit(ColumnHit{Name: name, Table: r.table, Exact: true})
			return
		}
		// 限定名查不到（拼错/表不在作用域）：按未知处理，不要假装精确。
		w.addHit(ColumnHit{Name: name})
		return
	}
	// 裸列名：在当前作用域（含外层）里找声明了这一列的表。
	var owners []tableRef
	derivedOnly := false
	unknownTable := false
	for _, c := range sc.visible() {
		for _, r := range c.refs {
			if r.derived {
				derivedOnly = true
				continue
			}
			cols := w.columnsOf(r.table)
			if len(cols) == 0 {
				unknownTable = true
				continue
			}
			if containsStr(cols, name) {
				owners = append(owners, r)
			}
		}
	}
	switch {
	case len(owners) == 1 && !derivedOnly:
		w.addHit(ColumnHit{Name: name, Table: owners[0].table, Exact: true})
	case len(owners) == 1 && derivedOnly:
		// 基表能定，但旁边还有个派生表可能也带这一列：不冒这个险。
		w.addHit(ColumnHit{Name: name})
	case len(owners) > 1:
		w.addHit(ColumnHit{Name: name}) // 歧义
	default:
		if unknownTable || derivedOnly {
			w.addHit(ColumnHit{Name: name})
			return
		}
		// 作用域里一张表都没有（如 SELECT 1）——列名无从归属，但它也确实不来自任何表。
		w.addHit(ColumnHit{Name: name})
	}
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// scopeFor 根据 SELECT 的表与 JOIN 建作用域。派生表/UNION 记为 derived。
func (w *scopeWalker) scopeFor(x *SelectStmt, parent *scope) *scope {
	sc := &scope{parent: parent}
	add := func(alias, table string, derived bool) {
		if table == "" && alias == "" {
			return
		}
		sc.refs = append(sc.refs, tableRef{
			alias: strings.ToLower(alias), table: strings.ToLower(table), derived: derived,
		})
	}
	if x.Table != "" {
		add(x.Alias, x.Table, false)
	}
	if x.FromSub != nil {
		add(x.Alias, "", true)
	}
	for _, j := range x.Joins {
		add(j.Alias, j.Table, j.Table == "" || j.Sub != nil)
	}
	return sc
}

func (w *scopeWalker) stmt(s Stmt, sc *scope) {
	switch x := s.(type) {
	case *SelectStmt:
		if x == nil {
			return
		}
		inner := w.scopeFor(x, sc)
		for _, it := range x.Items {
			w.expr(it.Expr, inner)
		}
		if x.FromSub != nil {
			w.stmt(x.FromSub, sc)
		}
		for _, j := range x.Joins {
			if j.Sub != nil {
				w.stmt(j.Sub, sc)
			}
			w.expr(j.On, inner)
		}
		w.expr(x.Where, inner)
		for _, g := range x.GroupBy {
			q, n := splitQual(g)
			w.addCol(inner, n, q)
		}
		w.expr(x.Having, inner)
		for _, o := range x.OrderBy {
			q, n := splitQual(o.Col)
			w.addCol(inner, n, q)
		}
		for _, win := range x.Windows {
			w.window(win, inner)
		}
	case *UnionStmt:
		for _, p := range x.Parts {
			w.stmt(p, sc)
		}
		for _, o := range x.OrderBy {
			// UNION 的结果列来自各分支的输出，归属不可知
			w.addHit(ColumnHit{Name: strings.ToLower(o.Col)})
		}
	case *WithStmt:
		for _, cte := range x.CTEs {
			w.stmt(cte.Sel, sc)
		}
		w.stmt(x.Body, sc)
	case *InsertStmt:
		tbl := strings.ToLower(x.Table)
		for _, col := range x.Cols {
			w.addHit(ColumnHit{Name: strings.ToLower(col), Table: tbl, Exact: true})
		}
		// VALUES 里的表达式没有行上下文（不能引用列），也按目标表归属最稳妥
		for _, row := range x.Rows {
			for _, e := range row {
				w.expr(e, sc)
			}
		}
		if x.Sel != nil {
			w.stmt(x.Sel, sc)
		}
	case *UpdateStmt:
		inner := &scope{parent: sc, refs: []tableRef{{table: strings.ToLower(x.Table)}}}
		for _, a := range x.Sets {
			w.addHit(ColumnHit{Name: strings.ToLower(a.Col), Table: inner.refs[0].table, Exact: true})
			w.expr(a.Expr, inner)
		}
		w.expr(x.Where, inner)
	case *DeleteStmt:
		inner := &scope{parent: sc, refs: []tableRef{{table: strings.ToLower(x.Table)}}}
		w.expr(x.Where, inner)
	case *ExplainStmt:
		w.stmt(x.Inner, sc)
	}
}

func (w *scopeWalker) window(spec *WindowSpec, sc *scope) {
	if spec == nil {
		return
	}
	for _, p := range spec.PartitionBy {
		q, n := splitQual(p)
		w.addCol(sc, n, q)
	}
	for _, o := range spec.OrderBy {
		q, n := splitQual(o.Col)
		w.addCol(sc, n, q)
	}
}

func (w *scopeWalker) expr(e Expr, sc *scope) {
	switch x := e.(type) {
	case nil:
		return
	case *ColExpr:
		if x != nil {
			w.addCol(sc, x.Name, x.Qual)
		}
	case *UnaryExpr:
		w.expr(x.X, sc)
	case *BinaryExpr:
		w.expr(x.L, sc)
		w.expr(x.R, sc)
	case *InExpr:
		w.expr(x.X, sc)
		for _, it := range x.List {
			w.expr(it, sc)
		}
	case *BoundInExpr:
		w.expr(x.X, sc)
	case *BetweenExpr:
		w.expr(x.X, sc)
		w.expr(x.Lo, sc)
		w.expr(x.Hi, sc)
	case *IsNullExpr:
		w.expr(x.X, sc)
	case *FuncExpr:
		if x.Arg != nil {
			w.expr(x.Arg, sc)
		}
		for _, a := range x.Args {
			w.expr(a, sc)
		}
	case *WindowExpr:
		if x.Fn != nil {
			w.expr(x.Fn, sc)
		}
		w.window(x.Spec, sc)
	case *SubqueryExpr:
		w.stmt(x.Sel, sc)
	case *ExistsExpr:
		w.stmt(x.Sel, sc)
	case *ClosureExpr:
		for _, o := range x.Outer {
			if o != nil {
				w.addCol(sc, o.Name, o.Qual)
			}
		}
	}
}
