package sqlcore

// 执行计划：EXPLAIN 打印的每一行都来自执行器真正会用的那条路径
// （扫描方式、连接算法、谓词下推到哪一步），不是事后编出来的说明文字。
// 估算行数来自 ANALYZE 的统计；没有统计就显示 est=?，不编数字。

import (
	"fmt"
	"strings"
)

func indentLines(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = "  " + l
	}
	return out
}

// exprString 是把表达式还原成 SQL 文本的小打印器，只覆盖本子集支持的节点。
func exprString(e Expr) string {
	switch x := e.(type) {
	case nil:
		return ""
	case *LitExpr:
		if x.V.IsNull() {
			return "NULL"
		}
		if x.V.K == KText {
			return "'" + strings.ReplaceAll(x.V.S, "'", "''") + "'"
		}
		return x.V.Text()
	case *ParamExpr:
		return fmt.Sprintf("$%d", x.N)
	case *ColExpr:
		if x.Qual != "" {
			return x.Qual + "." + x.Name
		}
		return x.Name
	case *UnaryExpr:
		return x.Op + " " + exprString(x.X)
	case *BinaryExpr:
		return exprString(x.L) + " " + strings.ToUpper(x.Op) + " " + exprString(x.R)
	case *InExpr:
		parts := make([]string, len(x.List))
		for i, it := range x.List {
			parts[i] = exprString(it)
		}
		op := "IN"
		if x.Not {
			op = "NOT IN"
		}
		return exprString(x.X) + " " + op + " (" + strings.Join(parts, ", ") + ")"
	case *BetweenExpr:
		op := "BETWEEN"
		if x.Not {
			op = "NOT BETWEEN"
		}
		return exprString(x.X) + " " + op + " " + exprString(x.Lo) + " AND " + exprString(x.Hi)
	case *IsNullExpr:
		if x.Not {
			return exprString(x.X) + " IS NOT NULL"
		}
		return exprString(x.X) + " IS NULL"
	case *FuncExpr:
		if x.Star {
			return x.Name + "(*)"
		}
		return x.Name + "(" + exprString(x.Arg) + ")"
	}
	return "?"
}

// chooseJoinMethod 决定第 right 张表的连接方式，执行器和 EXPLAIN 共用同一个判断。
func (c *joinCtx) chooseJoinMethod(right int, rightCols []string) string {
	if len(rightCols) == 0 {
		return "hash"
	}
	col := rightCols[0]
	if _, ok := c.tables[right].sc.colType(col); !ok {
		return "hash"
	}
	if strings.EqualFold(c.tables[right].sc.Primary, col) {
		return "pk"
	}
	if c.tables[right].sc.hasColumnIndex(col) {
		return "index"
	}
	return "hash"
}

// scanLine 描述一张表的读取方式：主键点查 / 二级索引等值 / 全表扫。
func (c *joinCtx) scanLine(idx int, pred Expr, args []Value) string {
	t := c.tables[idx]
	label := t.name
	if t.alias != "" && !strings.EqualFold(t.alias, t.name) {
		label += " AS " + t.alias
	}
	if pred != nil {
		if field, _, ok := t.sc.indexPath(equalityMap(pred, args)); ok {
			return fmt.Sprintf("IndexScan %s USING %s (复合索引等值)", label, field)
		}
		if _, ok := pkEquality(pred, t.sc, args); ok {
			return fmt.Sprintf("IndexScan %s ON %s = ... (est=1)", label, t.sc.Primary)
		}
		if field, _, ok := fieldEquality(pred, args); ok && t.sc.hasColumnIndex(field) {
			return fmt.Sprintf("IndexScan %s USING %s (est=%s)", label, strings.ToLower(field), estText(t.sc.estimateEq(field)))
		}
	}
	return fmt.Sprintf("SeqScan %s (est=%s)", label, estText(t.sc.estimateRows()))
}

func estText(n int64) string {
	if n < 0 {
		return "?"
	}
	return fmt.Sprintf("%d", n)
}

// buildJoinPlan 自底向上拼出连接树，返回最外层在前的行。
func (c *joinCtx) buildJoinPlan(x *SelectStmt, conjuncts []Expr, stages []int, args []Value) ([]string, error) {
	var basePred []Expr
	for i, cd := range conjuncts {
		if stages[i] == 0 {
			basePred = append(basePred, cd)
		}
	}
	tree := []string{c.scanLine(0, andAll(basePred), args)}
	if len(basePred) > 0 {
		tree = append(tree, "Filter "+exprString(andAll(basePred)))
	}
	for i, jn := range x.Joins {
		right := i + 1
		rightCols, _, err := c.joinConds(jn.On, right)
		if err != nil {
			return nil, err
		}
		method := c.chooseJoinMethod(right, rightCols)
		kind := "INNER"
		if jn.Left {
			kind = "LEFT"
		}
		on := exprString(jn.On)
		var head string
		switch method {
		case "pk":
			head = fmt.Sprintf("IndexJoin (%s) ON %s — 按 %s 主键探测 (est=1/行)", kind, on, c.tables[right].key)
		case "index":
			head = fmt.Sprintf("IndexJoin (%s) ON %s — 走 %s 的二级索引 (est=%s/行)",
				kind, on, c.tables[right].key, estText(c.tables[right].sc.estimateEq(rightCols[0])))
		default:
			head = fmt.Sprintf("HashJoin (%s) ON %s — 右表建哈希 (est=%s)",
				kind, on, estText(c.tables[right].sc.estimateRows()))
		}
		var rightPred []Expr
		for j, cd := range conjuncts {
			if stages[j] == right {
				rightPred = append(rightPred, cd)
			}
		}
		var rightLabel []string
		switch method {
		case "pk":
			rightLabel = []string{fmt.Sprintf("IndexScan %s ON %s (逐行点查)", c.tables[right].key, rightCols[0])}
		case "index":
			rightLabel = []string{fmt.Sprintf("IndexScan %s USING %s (逐行等值)", c.tables[right].key, strings.ToLower(rightCols[0]))}
		default:
			rightLabel = []string{c.scanLine(right, andAll(rightPred), args)}
		}
		sub := []string{head}
		sub = append(sub, indentLines(tree)...)
		sub = append(sub, indentLines(rightLabel)...)
		if len(rightPred) > 0 {
			sub = append(sub, indentLines([]string{"Filter " + exprString(andAll(rightPred))})...)
		}
		tree = sub
	}
	return tree, nil
}

// explain 输出执行计划。对 SELECT 走真实计划；其它语句如实说明不产生计划。
func (s *Session) explain(x *ExplainStmt, args []Value) (*Result, error) {
	sel, ok := x.Inner.(*SelectStmt)
	if !ok {
		return &Result{
			Columns: []string{"QUERY PLAN"},
			Rows:    valueRows([]string{fmt.Sprintf("statement %T does not produce a query plan", x.Inner)}),
			Tag:     "EXPLAIN",
		}, nil
	}
	if sel.Table == "" {
		return &Result{Columns: []string{"QUERY PLAN"}, Rows: valueRows([]string{"Result (no FROM)"}), Tag: "EXPLAIN"}, nil
	}

	ctx, err := s.loadJoinCtx(sel, args)
	if err != nil {
		return nil, err
	}
	for _, it := range sel.Items {
		for _, col := range walkCols(it.Expr) {
			if _, _, err := ctx.resolve(col); err != nil {
				return nil, err
			}
		}
	}
	conjuncts := splitConjuncts(sel.Where)
	stages := make([]int, len(conjuncts))
	for i, c := range conjuncts {
		st, err := ctx.stageOf(c)
		if err != nil {
			return nil, err
		}
		stages[i] = st
	}
	head, err := ctx.buildJoinPlan(sel, conjuncts, stages, args)
	if err != nil {
		return nil, err
	}

	if len(sel.GroupBy) > 0 || hasAggInList(sel.Items) {
		label := "Aggregate"
		if len(sel.GroupBy) > 0 {
			label = "HashAggregate (group by " + strings.Join(sel.GroupBy, ", ") + ")"
		}
		head = append([]string{label}, indentLines(head)...)
	}
	if sel.Distinct {
		head = append([]string{"Distinct"}, indentLines(head)...)
	}
	if len(sel.OrderBy) > 0 {
		parts := make([]string, len(sel.OrderBy))
		for i, o := range sel.OrderBy {
			dir := "ASC"
			if o.Desc {
				dir = "DESC"
			}
			parts[i] = o.Col + " " + dir
		}
		head = append([]string{"Sort (" + strings.Join(parts, ", ") + ")"}, indentLines(head)...)
	}
	if sel.Limit >= 0 || sel.Offset > 0 {
		lim := "Limit"
		if sel.Limit >= 0 {
			lim = fmt.Sprintf("Limit %d", sel.Limit)
		}
		if sel.Offset > 0 {
			lim = fmt.Sprintf("%s Offset %d", lim, sel.Offset)
		}
		head = append([]string{lim}, indentLines(head)...)
	}
	return &Result{Columns: []string{"QUERY PLAN"}, Rows: valueRows(head), Tag: "EXPLAIN"}, nil
}

func valueRows(lines []string) [][]Value {
	rows := make([][]Value, 0, len(lines))
	for _, l := range lines {
		rows = append(rows, []Value{TextVal(l)})
	}
	return rows
}
