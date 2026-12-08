package sqlcore

// 收集一条语句里引用到的列名。
//
// 存在的理由只有一个：列级权限。「这一列存不存在」是 schema 概念，Store 层拿不到，
// 所以在执行前把语句引用的列全扫出来，和 Key 的禁止列表求交。
//
// 为什么是「扫全部列名」而不是「按表归属精确判断」：JOIN 之后同名列可能来自不同表，
// 精确归属要做完整的名字解析（别名、派生表、CTE 的列重命名）。这里选择保守一点：
// 只要语句里出现了禁止列名，就拒绝，并把列名说出来——误伤是可见的（换个别名或改列名即可），
// 漏判则是静默越权。两者代价不对等。

import (
	"strings"
)

// ColumnRefs 返回语句里引用到的列名（小写、去重、稳定排序）。
func ColumnRefs(sql string) ([]string, error) {
	st, err := Parse(sql)
	if err != nil {
		return nil, err
	}
	c := &colWalker{seen: map[string]bool{}}
	c.stmt(st)
	out := make([]string, 0, len(c.seen))
	for k := range c.seen {
		out = append(out, k)
	}
	sortStrings(out)
	return out, nil
}

type colWalker struct{ seen map[string]bool }

func (c *colWalker) add(name string) {
	if name == "" {
		return
	}
	c.seen[strings.ToLower(name)] = true
}

func (c *colWalker) stmt(s Stmt) {
	switch x := s.(type) {
	case *SelectStmt:
		if x == nil {
			return
		}
		for _, it := range x.Items {
			c.expr(it.Expr)
		}
		if x.FromSub != nil {
			c.stmt(x.FromSub)
		}
		for _, j := range x.Joins {
			if j.Sub != nil {
				c.stmt(j.Sub)
			}
			c.expr(j.On)
		}
		c.expr(x.Where)
		for _, g := range x.GroupBy {
			c.add(g)
		}
		c.expr(x.Having)
		for _, o := range x.OrderBy {
			c.add(o.Col)
		}
		for _, w := range x.Windows {
			c.window(w)
		}
	case *UnionStmt:
		for _, p := range x.Parts {
			c.stmt(p)
		}
		for _, o := range x.OrderBy {
			c.add(o.Col)
		}
	case *WithStmt:
		for _, cte := range x.CTEs {
			c.stmt(cte.Sel)
		}
		c.stmt(x.Body)
	case *InsertStmt:
		for _, col := range x.Cols {
			c.add(col)
		}
		for _, row := range x.Rows {
			for _, e := range row {
				c.expr(e)
			}
		}
		if x.Sel != nil {
			c.stmt(x.Sel)
		}
	case *UpdateStmt:
		for _, a := range x.Sets {
			c.add(a.Col)
			c.expr(a.Expr)
		}
		c.expr(x.Where)
	case *DeleteStmt:
		c.expr(x.Where)
	case *ExplainStmt:
		c.stmt(x.Inner)
	}
}

func (c *colWalker) window(w *WindowSpec) {
	if w == nil {
		return
	}
	for _, p := range w.PartitionBy {
		c.add(p)
	}
	for _, o := range w.OrderBy {
		c.add(o.Col)
	}
}

func (c *colWalker) expr(e Expr) {
	switch x := e.(type) {
	case nil:
		return
	case *ColExpr:
		if x != nil {
			c.add(x.Name)
		}
	case *UnaryExpr:
		c.expr(x.X)
	case *BinaryExpr:
		c.expr(x.L)
		c.expr(x.R)
	case *InExpr:
		c.expr(x.X)
		for _, it := range x.List {
			c.expr(it)
		}
	case *BoundInExpr:
		c.expr(x.X)
	case *BetweenExpr:
		c.expr(x.X)
		c.expr(x.Lo)
		c.expr(x.Hi)
	case *IsNullExpr:
		c.expr(x.X)
	case *FuncExpr:
		for _, a := range x.Args {
			c.expr(a)
		}
		if x.Arg != nil && len(x.Args) == 0 {
			c.expr(x.Arg)
		}
	case *WindowExpr:
		if x.Fn != nil {
			c.expr(x.Fn)
		}
		c.window(x.Spec)
	case *SubqueryExpr:
		c.stmt(x.Sel)
	case *ExistsExpr:
		c.stmt(x.Sel)
	case *ClosureExpr:
		for _, o := range x.Outer {
			if o != nil {
				c.add(o.Name)
			}
		}
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// MaskedMisuse 检查被掩码的列有没有出现在「掩码之后语义就不对」的位置。
//
// 允许的唯一位置是 SELECT 的裸列投影：值由 Store 换成掩码，语义清楚。
// 其余位置（WHERE / JOIN ON / GROUP BY / ORDER BY / HAVING / 窗口 / 聚合参数 /
// 任何表达式里）都会拿掩码值参与计算：SUM(card_no) 算出个假数字、ORDER BY card_no
// 把原值的顺序泄漏出去、WHERE card_no LIKE '6222%' 变成对掩码串的匹配——
// 这些都不会报错，只会给出看起来正常的错误答案。宁可直接拒绝。
func MaskedMisuse(sql string, masked map[string]bool) (string, error) {
	if len(masked) == 0 {
		return "", nil
	}
	st, err := Parse(sql)
	if err != nil {
		return "", err
	}
	w := &maskWalker{masked: masked}
	w.stmt(st)
	return w.bad, nil
}

type maskWalker struct {
	masked map[string]bool
	bad    string
}

func (w *maskWalker) hit(name string) {
	if w.bad == "" && name != "" && w.masked[strings.ToLower(name)] {
		w.bad = name
	}
}

func (w *maskWalker) stmt(s Stmt) {
	switch x := s.(type) {
	case *SelectStmt:
		if x == nil {
			return
		}
		for _, it := range x.Items {
			// 裸列投影允许；其余表达式按严格模式走。
			if ce, ok := it.Expr.(*ColExpr); ok && ce != nil {
				continue
			}
			w.expr(it.Expr)
		}
		if x.FromSub != nil {
			w.stmt(x.FromSub)
		}
		for _, j := range x.Joins {
			if j.Sub != nil {
				w.stmt(j.Sub)
			}
			w.expr(j.On)
		}
		w.expr(x.Where)
		for _, g := range x.GroupBy {
			w.hit(g)
		}
		w.expr(x.Having)
		for _, o := range x.OrderBy {
			w.hit(o.Col)
		}
		for _, win := range x.Windows {
			if win == nil {
				continue
			}
			for _, p := range win.PartitionBy {
				w.hit(p)
			}
			for _, o := range win.OrderBy {
				w.hit(o.Col)
			}
		}
	case *UnionStmt:
		for _, p := range x.Parts {
			w.stmt(p)
		}
		for _, o := range x.OrderBy {
			w.hit(o.Col)
		}
	case *WithStmt:
		for _, cte := range x.CTEs {
			w.stmt(cte.Sel)
		}
		w.stmt(x.Body)
	case *InsertStmt:
		for _, col := range x.Cols {
			w.hit(col)
		}
		for _, row := range x.Rows {
			for _, e := range row {
				w.expr(e)
			}
		}
		if x.Sel != nil {
			w.stmt(x.Sel)
		}
	case *UpdateStmt:
		for _, a := range x.Sets {
			w.hit(a.Col)
			w.expr(a.Expr)
		}
		w.expr(x.Where)
	case *DeleteStmt:
		w.expr(x.Where)
	case *ExplainStmt:
		w.stmt(x.Inner)
	}
}

func (w *maskWalker) expr(e Expr) {
	switch x := e.(type) {
	case nil:
		return
	case *ColExpr:
		if x != nil {
			w.hit(x.Name)
		}
	case *UnaryExpr:
		w.expr(x.X)
	case *BinaryExpr:
		w.expr(x.L)
		w.expr(x.R)
	case *InExpr:
		w.expr(x.X)
		for _, it := range x.List {
			w.expr(it)
		}
	case *BoundInExpr:
		w.expr(x.X)
	case *BetweenExpr:
		w.expr(x.X)
		w.expr(x.Lo)
		w.expr(x.Hi)
	case *IsNullExpr:
		w.expr(x.X)
	case *FuncExpr:
		w.expr(x.Arg)
		for _, a := range x.Args {
			w.expr(a)
		}
	case *WindowExpr:
		if x.Fn != nil {
			w.expr(x.Fn)
		}
		if x.Spec != nil {
			for _, p := range x.Spec.PartitionBy {
				w.hit(p)
			}
			for _, o := range x.Spec.OrderBy {
				w.hit(o.Col)
			}
		}
	case *SubqueryExpr:
		w.stmt(x.Sel)
	case *ExistsExpr:
		w.stmt(x.Sel)
	case *ClosureExpr:
		for _, o := range x.Outer {
			if o != nil {
				w.hit(o.Name)
			}
		}
	}
}
