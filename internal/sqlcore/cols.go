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
