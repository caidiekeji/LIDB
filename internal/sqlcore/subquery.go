package sqlcore

// 子查询分两类：
//   - 非关联：主查询开始前算一次，结果物化成值（标量）或值集合（IN/EXISTS），
//     再参与外层过滤/投影。这是最省的算法。
//   - 关联（内层引用外层列）：包成闭包，外层每行按当前值重新绑定再执行；
//     关联识别/绑定/按外层键缓存见 correlate.go。
//
// 两条路都不静默算错：关联子查询嵌到中间层、UNION 里的关联子查询都明确报错。

import (
	"fmt"
	"strings"
)

// scalarSubquery 执行标量子查询：必须一行一列；零行给 NULL，多行报错。
func (s *Session) scalarSubquery(sel Stmt, args []Value) (Value, error) {
	res, err := s.runSubquery(sel, args)
	if err != nil {
		return NullVal(), err
	}
	if len(res.Columns) != 1 {
		return NullVal(), fmt.Errorf("sql: scalar subquery must return exactly one column, got %d", len(res.Columns))
	}
	switch len(res.Rows) {
	case 0:
		return NullVal(), nil
	case 1:
		if len(res.Rows[0]) == 0 {
			return NullVal(), nil
		}
		return res.Rows[0][0], nil
	}
	return NullVal(), fmt.Errorf("sql: scalar subquery returned %d rows, expected at most 1", len(res.Rows))
}

// runSubquery 执行子查询。执行失败时把「看起来像引用了外层列」的错误翻译成明确结论。
func (s *Session) runSubquery(sel Stmt, args []Value) (*Result, error) {
	res, err := s.runQuery(sel, args)
	if err != nil {
		if _, ok := err.(*ErrNoColumn); ok {
			return nil, fmt.Errorf("sql: correlated subqueries are not supported (%v); rewrite it as an explicit join", err)
		}
		return nil, err
	}
	return res, nil
}

// rewriteSubqueries 把表达式里的子查询换成值/集合：非关联的一次算完，
// 关联的（内层引用了外层列）包成闭包，逐行按当前行求值。
func (s *Session) rewriteSubqueries(e Expr, args []Value) (Expr, error) {
	if e == nil {
		return nil, nil
	}
	switch x := e.(type) {
	case *SubqueryExpr:
		if refs := s.stmtCorrelatedRefs(x.Sel); len(refs) > 0 {
			return s.correlatedClosure(x.Sel, refs, args, "scalar subquery", "(correlated subquery)", func(st Stmt, a []Value) (Value, error) {
				return s.scalarSubquery(st, a)
			}), nil
		}
		v, err := s.scalarSubquery(x.Sel, args)
		if err != nil {
			return nil, err
		}
		return &LitExpr{V: v}, nil
	case *ExistsExpr:
		if refs := s.stmtCorrelatedRefs(x.Sel); len(refs) > 0 {
			not := x.Not
			return s.correlatedClosure(x.Sel, refs, args, "EXISTS subquery", "(correlated EXISTS)", func(st Stmt, a []Value) (Value, error) {
				res, err := s.runSubquery(st, a)
				if err != nil {
					return NullVal(), err
				}
				found := len(res.Rows) > 0
				if not {
					found = !found
				}
				return BoolVal(found), nil
			}), nil
		}
		res, err := s.runSubquery(x.Sel, args)
		if err != nil {
			return nil, err
		}
		found := len(res.Rows) > 0
		if x.Not {
			found = !found
		}
		return &LitExpr{V: BoolVal(found)}, nil
	case *InExpr:
		if len(x.List) == 1 {
			if sub, ok := x.List[0].(*SubqueryExpr); ok {
				if refs := s.stmtCorrelatedRefs(sub.Sel); len(refs) > 0 {
					lhs, err := s.rewriteSubqueries(x.X, args)
					if err != nil {
						return nil, err
					}
					not := x.Not
					return s.correlatedClosure(sub.Sel, refs, args, "IN subquery", "(correlated IN)", func(st Stmt, a []Value) (Value, error) {
						res, err := s.runSubquery(st, a)
						if err != nil {
							return NullVal(), err
						}
						return s.inSubqueryValue(lhs, res, not, nil)
					}), nil
				}
				res, err := s.runSubquery(sub.Sel, args)
				if err != nil {
					return nil, err
				}
				if len(res.Rows) == 0 {
					// 空集合：IN 恒不成立，NOT IN 恒成立
					return &LitExpr{V: BoolVal(x.Not)}, nil
				}
				l, err := s.rewriteSubqueries(x.X, args)
				if err != nil {
					return nil, err
				}
				return &BoundInExpr{X: l, Rows: res.Rows, Not: x.Not}, nil
			}
		}
		l, err := s.rewriteSubqueries(x.X, args)
		if err != nil {
			return nil, err
		}
		list := make([]Expr, len(x.List))
		for i, it := range x.List {
			if list[i], err = s.rewriteSubqueries(it, args); err != nil {
				return nil, err
			}
		}
		return &InExpr{X: l, List: list, Not: x.Not}, nil
	case *UnaryExpr:
		v, err := s.rewriteSubqueries(x.X, args)
		if err != nil {
			return nil, err
		}
		return &UnaryExpr{Op: x.Op, X: v}, nil
	case *BinaryExpr:
		l, err := s.rewriteSubqueries(x.L, args)
		if err != nil {
			return nil, err
		}
		r, err := s.rewriteSubqueries(x.R, args)
		if err != nil {
			return nil, err
		}
		return &BinaryExpr{Op: x.Op, L: l, R: r}, nil
	case *BetweenExpr:
		v, err := s.rewriteSubqueries(x.X, args)
		if err != nil {
			return nil, err
		}
		lo, err := s.rewriteSubqueries(x.Lo, args)
		if err != nil {
			return nil, err
		}
		hi, err := s.rewriteSubqueries(x.Hi, args)
		if err != nil {
			return nil, err
		}
		return &BetweenExpr{X: v, Lo: lo, Hi: hi, Not: x.Not}, nil
	case *IsNullExpr:
		v, err := s.rewriteSubqueries(x.X, args)
		if err != nil {
			return nil, err
		}
		return &IsNullExpr{X: v, Not: x.Not}, nil
	case *FuncExpr:
		args2 := make([]Expr, len(x.Args))
		for i, a := range x.Args {
			v, err := s.rewriteSubqueries(a, args)
			if err != nil {
				return nil, err
			}
			args2[i] = v
		}
		n := *x
		n.Args = args2
		if len(args2) > 0 {
			n.Arg = args2[0]
		} else if x.Arg != nil {
			a, err := s.rewriteSubqueries(x.Arg, args)
			if err != nil {
				return nil, err
			}
			n.Arg = a
		}
		return &n, nil
	case *WindowExpr:
		a, err := s.rewriteSubqueries(x.Fn.Arg, args)
		if err != nil {
			return nil, err
		}
		fn := *x.Fn
		fn.Arg = a
		return &WindowExpr{Fn: &fn, Spec: x.Spec}, nil
	}
	return e, nil
}

// inSubqueryValue 用物化好的子查询结果做 IN 判断，按三值逻辑处理 NULL。
func (s *Session) inSubqueryValue(lhs Expr, res *Result, not bool, row map[string]Value) (Value, error) {
	if len(res.Columns) != 1 {
		return NullVal(), fmt.Errorf("sql: subquery of IN must return exactly one column, got %d", len(res.Columns))
	}
	v, err := eval(lhs, row, nil)
	if err != nil {
		return NullVal(), err
	}
	if v.IsNull() {
		return NullVal(), nil
	}
	sawNull := false
	for _, r := range res.Rows {
		if len(r) == 0 {
			continue
		}
		rv := r[0]
		if rv.IsNull() {
			sawNull = true
			continue
		}
		if c, inc := cmpValues(v, rv); !inc && c == 0 {
			return BoolVal(!not), nil
		}
	}
	if sawNull {
		return NullVal(), nil
	}
	return BoolVal(not), nil
}

// prepareSelect 复制一份 SELECT 并把子查询就地求值，避免改动语法树本体。
func (s *Session) prepareSelect(x *SelectStmt, args []Value) (*SelectStmt, error) {
	cp := *x
	w, err := s.rewriteSubqueries(x.Where, args)
	if err != nil {
		return nil, err
	}
	cp.Where = w
	items := make([]SelectItem, len(x.Items))
	for i, it := range x.Items {
		n := it
		if !it.Star {
			if n.Expr, err = s.rewriteSubqueries(it.Expr, args); err != nil {
				return nil, err
			}
		}
		items[i] = n
	}
	cp.Items = items
	return &cp, nil
}

// hasSubquery 判断表达式里是否有子查询节点（EXPLAIN / 校验用）。
// ClosureExpr 也算：它是关联子查询的运行时载体，来源就是子查询。
func hasSubquery(e Expr) bool {
	switch x := e.(type) {
	case *SubqueryExpr, *ExistsExpr, *ClosureExpr:
		return true
	case *BoundInExpr:
		return hasSubquery(x.X)
	case *UnaryExpr:
		return hasSubquery(x.X)
	case *BinaryExpr:
		return hasSubquery(x.L) || hasSubquery(x.R)
	case *InExpr:
		if hasSubquery(x.X) {
			return true
		}
		for _, it := range x.List {
			if hasSubquery(it) {
				return true
			}
		}
	case *BetweenExpr:
		return hasSubquery(x.X) || hasSubquery(x.Lo) || hasSubquery(x.Hi)
	case *IsNullExpr:
		return hasSubquery(x.X)
	case *FuncExpr:
		return hasSubquery(x.Arg)
	case *WindowExpr:
		return hasSubquery(x.Fn.Arg)
	}
	return false
}

// windowNames 汇总 SELECT 列表里的窗口函数，供执行阶段批量求值。
func windowInList(items []SelectItem) []*WindowExpr {
	var out []*WindowExpr
	for _, it := range items {
		if it.Star {
			continue
		}
		out = append(out, collectWindows(it.Expr)...)
	}
	return out
}

func collectWindows(e Expr) []*WindowExpr {
	switch x := e.(type) {
	case *WindowExpr:
		return []*WindowExpr{x}
	case *UnaryExpr:
		return collectWindows(x.X)
	case *BinaryExpr:
		return append(collectWindows(x.L), collectWindows(x.R)...)
	}
	return nil
}

// anyItemHasSubquery 判断投影列表里是否有子查询。
func anyItemHasSubquery(items []SelectItem) bool {
	for _, it := range items {
		if !it.Star && hasSubquery(it.Expr) {
			return true
		}
	}
	return false
}

// splitQual 把 "t.col" 拆成 (t, col)，没有限定返回空表名。
func splitQual(name string) (string, string) {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[:i], name[i+1:]
	}
	return "", name
}
