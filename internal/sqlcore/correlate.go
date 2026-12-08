package sqlcore

// 关联子查询（内层引用了外层列）。
//
// 语义与做法：内层引用的外层列在每一行上都不同，所以只能逐行求值——这与 PG/MySQL 的
// nested-loop 语义一致，不是近似。实现上把关联子查询包成一个闭包节点（ClosureExpr）：
//   - 求值时先判断内层引用的列里哪些属于外层（内层 FROM 里找不到）；
//   - 把这些外层列替换成当前行的常量，得到一条「立刻可执行」的内层语句，走正常执行器；
//   - 结果按外层键值缓存：外层键重复时不再重算（主从表这种常见形态直接受益）。
//
// 代价如实说明：外层每有一个不同的键值，内层就执行一次；这是嵌套循环的固有代价，
// 想要更快就改写成显式 JOIN（EXPLAIN 会把关联子查询标成 correlated 提醒这一点）。
//
// 边界：关联子查询里再套一层「引用中间层」的子查询会报错（不静默算错）；
// 关联的 UNION 子查询会把每一段用同一份外层值绑定后再合并。

import (
	"fmt"
	"strings"
)

// stmtIsCorrelated 只做语法级判断：出现了内层 FROM 里没有的表限定名就认为有关联。
// 用于 EXPLAIN 打标，不参与执行决策（执行用 correlatedRefs 做完整判断）。
func stmtIsCorrelated(sel *SelectStmt) bool {
	scope := map[string]bool{}
	add := func(n string) {
		if n != "" {
			scope[strings.ToLower(n)] = true
		}
	}
	add(sel.Table)
	add(sel.Alias)
	for _, jn := range sel.Joins {
		add(jn.Table)
		add(jn.Alias)
	}
	found := false
	check := func(list []*ColExpr) {
		for _, c := range list {
			if c.Qual != "" && !scope[strings.ToLower(c.Qual)] {
				found = true
			}
		}
	}
	for _, it := range sel.Items {
		if !it.Star {
			check(walkCols(it.Expr))
		}
	}
	check(walkCols(sel.Where))
	check(walkCols(sel.Having))
	for _, jn := range sel.Joins {
		check(walkCols(jn.On))
	}
	return found
}

// innerScope 描述内层语句自己能解析哪些列。
type innerScope struct {
	quals map[string]bool // 内层表名/别名
	owns  map[string]bool // 内层所有表的列名（小写）
	err   error
}

func (s *Session) innerScopeOf(sel *SelectStmt) *innerScope {
	sc := &innerScope{quals: map[string]bool{}, owns: map[string]bool{}}
	add := func(name, alias string) {
		if alias != "" {
			sc.quals[strings.ToLower(alias)] = true
		}
		if name == "" {
			return
		}
		sc.quals[strings.ToLower(name)] = true
		schema, err := s.loadSchema(name)
		if err != nil {
			if sc.err == nil {
				sc.err = err
			}
			return
		}
		for _, c := range schema.Columns {
			sc.owns[strings.ToLower(c.Name)] = true
		}
		sc.owns["id"] = true
	}
	if sel.FromSub != nil {
		if alias := strings.ToLower(sel.Alias); alias != "" {
			sc.quals[alias] = true
			if sub, ok := sel.FromSub.(*SelectStmt); ok {
				if r, err := s.peekSelectColumns(sub); err == nil {
					for _, c := range r {
						sc.owns[strings.ToLower(c)] = true
					}
				}
			}
		}
	} else {
		add(sel.Table, sel.Alias)
	}
	// 内层 JOIN 的表
	for _, jn := range sel.Joins {
		add(jn.Table, jn.Alias)
	}
	// 内层子查询里的列不能给外层解析用，这里不需要处理
	return sc
}

// peekSelectColumns 取一条 SELECT 的输出列名（用于派生表列解析）。
func (s *Session) peekSelectColumns(sel *SelectStmt) ([]string, error) {
	if sel.Table == "" {
		out := make([]string, 0, len(sel.Items))
		for _, it := range sel.Items {
			if it.Alias != "" {
				out = append(out, it.Alias)
			} else if c, ok := it.Expr.(*ColExpr); ok {
				out = append(out, c.Name)
			} else {
				out = append(out, "?column?")
			}
		}
		return out, nil
	}
	sc, err := s.loadSchema(sel.Table)
	if err != nil {
		return nil, err
	}
	return selectColumns(sc, sel.Items), nil
}

// correlatedRefs 找出内层无法解析、只能来自外层的列引用。
func (s *Session) correlatedRefs(sel *SelectStmt) []*ColExpr {
	sc := s.innerScopeOf(sel)
	var out []*ColExpr
	seen := map[string]bool{}
	consider := func(list []*ColExpr) {
		for _, c := range list {
			key := strings.ToLower(c.Qual) + "." + strings.ToLower(c.Name)
			if seen[key] {
				continue
			}
			if c.Qual != "" {
				if sc.quals[strings.ToLower(c.Qual)] {
					continue // 内层自己的表
				}
			} else if sc.owns[strings.ToLower(c.Name)] {
				continue // 内层表里有这一列
			}
			seen[key] = true
			out = append(out, c)
		}
	}
	for _, it := range sel.Items {
		if !it.Star {
			consider(walkCols(it.Expr))
		}
	}
	consider(walkCols(sel.Where))
	consider(walkCols(sel.Having))
	for _, jn := range sel.Joins {
		consider(walkCols(jn.On))
	}
	for _, g := range sel.GroupBy {
		q, c := splitQual(g)
		consider([]*ColExpr{{Name: c, Qual: q}})
	}
	for _, o := range sel.OrderBy {
		q, c := splitQual(o.Col)
		consider([]*ColExpr{{Name: c, Qual: q}})
	}
	return out
}

// bindSubquery 把关联子查询在内层语句上的外层引用替换成当前行的常量。
func (s *Session) bindSubquery(st Stmt, outer map[string]Value) (Stmt, error) {
	switch x := st.(type) {
	case *SelectStmt:
		refs := s.correlatedRefs(x)
		if len(refs) == 0 {
			return x, nil
		}
		vals := make(map[string]Value, len(refs))
		for _, c := range refs {
			v, ok := lookupOuter(outer, c)
			if !ok {
				return nil, fmt.Errorf("sql: column %q does not exist in the outer query", colLabel(c))
			}
			if c.Qual != "" {
				vals[strings.ToLower(c.Qual)+"."+strings.ToLower(c.Name)] = v
			} else {
				// 只有外层引用本身没写限定名时，才允许用裸列名去替换；
				// 否则内层同名的自有列会被外层值顶掉（x.dept_id = e.dept_id 两边一起变常量）。
				vals["."+strings.ToLower(c.Name)] = v
			}
		}
		return substOuterSelect(x, vals), nil
	case *UnionStmt:
		// 每一段都用同一份外层常量绑定：关联的是「外层这一行」，不是某一小段。
		cp := *x
		parts := make([]Stmt, len(x.Parts))
		for i, part := range x.Parts {
			bound, err := s.bindSubquery(part, outer)
			if err != nil {
				return nil, err
			}
			parts[i] = bound
		}
		cp.Parts = parts
		return &cp, nil
	}
	return st, nil
}

func colLabel(c *ColExpr) string {
	if c.Qual != "" {
		return c.Qual + "." + c.Name
	}
	return c.Name
}

func lookupOuter(row map[string]Value, c *ColExpr) (Value, bool) {
	if row == nil {
		return NullVal(), false
	}
	if c.Qual != "" {
		if v, ok := row[strings.ToLower(c.Qual)+"."+strings.ToLower(c.Name)]; ok {
			return v, true
		}
	}
	v, ok := row[strings.ToLower(c.Name)]
	return v, ok
}

// substOuterSelect 复制一份内层语句，把外层列换成字面量。
func substOuterSelect(sel *SelectStmt, vals map[string]Value) *SelectStmt {
	cp := *sel
	sub := func(e Expr) Expr { return substOuterExpr(e, vals) }
	items := make([]SelectItem, len(sel.Items))
	for i, it := range sel.Items {
		n := it
		if !it.Star {
			n.Expr = sub(it.Expr)
		}
		items[i] = n
	}
	cp.Items = items
	cp.Where = sub(sel.Where)
	cp.Having = sub(sel.Having)
	if len(sel.Joins) > 0 {
		joins := make([]Join, len(sel.Joins))
		for i, jn := range sel.Joins {
			n := jn
			n.On = sub(jn.On)
			joins[i] = n
		}
		cp.Joins = joins
	}
	return &cp
}

func substOuterExpr(e Expr, vals map[string]Value) Expr {
	switch x := e.(type) {
	case nil:
		return nil
	case *ColExpr:
		if x.Qual != "" {
			if v, ok := vals[strings.ToLower(x.Qual)+"."+strings.ToLower(x.Name)]; ok {
				return &LitExpr{V: v}
			}
			return x
		}
		if v, ok := vals["."+strings.ToLower(x.Name)]; ok {
			return &LitExpr{V: v}
		}
		return x
	case *UnaryExpr:
		return &UnaryExpr{Op: x.Op, X: substOuterExpr(x.X, vals)}
	case *BinaryExpr:
		return &BinaryExpr{Op: x.Op, L: substOuterExpr(x.L, vals), R: substOuterExpr(x.R, vals)}
	case *InExpr:
		list := make([]Expr, len(x.List))
		for i, it := range x.List {
			list[i] = substOuterExpr(it, vals)
		}
		return &InExpr{X: substOuterExpr(x.X, vals), List: list, Not: x.Not}
	case *BetweenExpr:
		return &BetweenExpr{X: substOuterExpr(x.X, vals), Lo: substOuterExpr(x.Lo, vals), Hi: substOuterExpr(x.Hi, vals), Not: x.Not}
	case *IsNullExpr:
		return &IsNullExpr{X: substOuterExpr(x.X, vals), Not: x.Not}
	case *FuncExpr:
		args := make([]Expr, len(x.Args))
		for i, a := range x.Args {
			args[i] = substOuterExpr(a, vals)
		}
		n := *x
		n.Args = args
		if len(args) > 0 {
			n.Arg = args[0]
		}
		return &n
	}
	return e
}

// correlatedClosure 把关联子查询包成求值闭包。
// outer 列清单带在 ClosureExpr.Outer 上，让谓词下推/合法性检查能看到它依赖哪些表。
func (s *Session) correlatedClosure(sel Stmt, refs []*ColExpr, args []Value, kind string, text string, run func(Stmt, []Value) (Value, error)) *ClosureExpr {
	cache := map[string]Value{}
	ce := &ClosureExpr{Text: text}
	ce.Outer = refs
	ce.Fn = func(row map[string]Value) (Value, error) {
		bound, err := s.bindSubquery(sel, row)
		if err != nil {
			return NullVal(), err
		}
		key := outerKey(row, refs)
		if v, ok := cache[key]; ok {
			return v, nil
		}
		v, err := run(bound, args)
		if err != nil {
			// 载荷里带 kind 只是为了让错误信息更像人话
			return NullVal(), fmt.Errorf("%s: %v", kind, err)
		}
		cache[key] = v
		return v, nil
	}
	return ce
}

// outerKey 用外层键值拼缓存键。
func outerKey(row map[string]Value, refs []*ColExpr) string {
	var b strings.Builder
	for _, c := range refs {
		v, _ := lookupOuter(row, c)
		b.Write(v.JSON())
		b.WriteByte(0x1f)
	}
	return b.String()
}

// stmtCorrelatedRefs 判断一条内层语句（可能是 UNION）是否关联，返回去重后的外层列。
func (s *Session) stmtCorrelatedRefs(st Stmt) []*ColExpr {
	switch x := st.(type) {
	case *SelectStmt:
		return s.correlatedRefs(x)
	case *UnionStmt:
		var out []*ColExpr
		seen := map[string]bool{}
		for _, part := range x.Parts {
			for _, c := range s.stmtCorrelatedRefs(part) {
				key := strings.ToLower(c.Qual) + "." + strings.ToLower(c.Name)
				if seen[key] {
					continue
				}
				seen[key] = true
				out = append(out, c)
			}
		}
		return out
	}
	return nil
}
