package sqlcore

// 执行计划：EXPLAIN 打印的每一行都来自执行器真正会用的那条路径
// （访问方式、连接算法、连接顺序、谓词下推到哪一步、估算代价），不是事后编出来的说明文字。
// 估算行数来自 ANALYZE 的统计；没有统计就显示 est=?，不编数字（代价仍会算，但标注为假设）。

import (
	"fmt"
	"math"
	"strconv"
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
		out := exprString(x.L) + " " + strings.ToUpper(x.Op) + " " + exprString(x.R)
		if x.Escape != nil {
			out += " ESCAPE " + exprString(x.Escape)
		}
		return out
	case *InExpr:
		parts := make([]string, len(x.List))
		for i, it := range x.List {
			parts[i] = exprString(it)
		}
		op := "IN"
		if x.Not {
			op = "NOT IN"
		}
		inner := strings.Join(parts, ", ")
		if len(x.List) == 1 {
			if sub, ok := x.List[0].(*SubqueryExpr); ok {
				inner = "SELECT ..." + subqueryHint(sub.Sel)
			}
		}
		return exprString(x.X) + " " + op + " (" + inner + ")"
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
		if x.Name == "__case" {
			// 内部函数名不该漏到用户面前（列名、EXPLAIN、错误信息都走这里）
			var b strings.Builder
			b.WriteString("CASE")
			n := len(x.Args)
			limit := n
			if x.HasElse {
				limit = n - 1
			}
			for i := 0; i+1 < limit; i += 2 {
				b.WriteString(" WHEN " + exprString(x.Args[i]) + " THEN " + exprString(x.Args[i+1]))
			}
			if x.HasElse {
				b.WriteString(" ELSE " + exprString(x.Args[n-1]))
			}
			b.WriteString(" END")
			return b.String()
		}
		args := make([]string, 0, len(x.Args))
		for _, a := range x.Args {
			args = append(args, exprString(a))
		}
		if x.Star {
			args = []string{"*"}
		}
		inner := strings.Join(args, ", ")
		if x.Distinct {
			inner = "DISTINCT " + inner
		}
		return x.Name + "(" + inner + ")"
	case *BoundInExpr:
		op := "IN"
		if x.Not {
			op = "NOT IN"
		}
		return exprString(x.X) + " " + op + fmt.Sprintf(" (%d rows)", len(x.Rows))
	case *SubqueryExpr:
		return "(SELECT ..." + subqueryHint(x.Sel) + ")"
	case *ExistsExpr:
		return "EXISTS (SELECT ..." + subqueryHint(x.Sel) + ")"
	case *ClosureExpr:
		return x.Text
	case *WindowExpr:
		spec := renderSpec(x.Spec)
		return exprString(x.Fn) + " OVER (" + spec + ")"
	}
	return "?"
}

// subqueryHint 给子查询一个简短说明：关联子查询要标出来，因为它逐行重算。
func subqueryHint(st Stmt) string {
	if sel, ok := st.(*SelectStmt); ok && stmtIsCorrelated(sel) {
		return " correlated"
	}
	return ""
}

// renderSpec 还原窗口定义文本，EXPLAIN 与错误信息共用。
func renderSpec(spec *WindowSpec) string {
	if spec == nil {
		return ""
	}
	var parts []string
	if spec.Name != "" {
		parts = append(parts, spec.Name)
	}
	if len(spec.PartitionBy) > 0 {
		parts = append(parts, "PARTITION BY "+strings.Join(spec.PartitionBy, ", "))
	}
	if len(spec.OrderBy) > 0 {
		keys := make([]string, len(spec.OrderBy))
		for i, o := range spec.OrderBy {
			if o.Desc {
				keys[i] = o.Col + " DESC"
			} else {
				keys[i] = o.Col
			}
		}
		parts = append(parts, "ORDER BY "+strings.Join(keys, ", "))
	}
	if spec.Frame != nil {
		parts = append(parts, strings.ToUpper(spec.Frame.Unit)+" BETWEEN "+
			frameBoundText(spec.Frame.Start)+" AND "+frameBoundText(spec.Frame.End))
	}
	return strings.Join(parts, " ")
}

func frameBoundText(b FrameBound) string {
	switch b.Kind {
	case "unbounded_preceding":
		return "UNBOUNDED PRECEDING"
	case "unbounded_following":
		return "UNBOUNDED FOLLOWING"
	case "current":
		return "CURRENT ROW"
	case "preceding":
		return fmt.Sprintf("%s PRECEDING", numText(b.N))
	case "following":
		return fmt.Sprintf("%s FOLLOWING", numText(b.N))
	}
	return "?"
}

// numText 把帧偏移量打印成人类可读的短文本（整数不带小数点）。
func numText(f float64) string {
	if f == math.Trunc(f) {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// scanLine 描述一张表的读取方式：主键点查 / 二级索引等值 / 复合索引 / 全表扫。
func (c *joinCtx) scanLine(idx int, pred Expr, args []Value) string {
	t := c.tables[idx]
	label := t.name
	if t.alias != "" && !strings.EqualFold(t.alias, t.name) {
		label += " AS " + t.alias
	}
	if t.rows != nil {
		return fmt.Sprintf("CTEScan %s (est=%s)", label, estText(int64(len(t.rows))))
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

// buildJoinPlan 把连接计划渲染成树状文本（最外层在前）。
func (c *joinCtx) buildJoinPlan(p *plan, x *SelectStmt, args []Value) []string {
	first := p.steps[0]
	tree := []string{c.scanLine(first.tab, andAll(first.preds), args)}
	if len(first.preds) > 0 {
		tree = append(tree, "Filter "+exprString(andAll(first.preds)))
	}
	for _, step := range p.steps[1:] {
		label := c.tables[step.tab].key
		var on []string
		for _, e := range step.edges {
			on = append(on, c.mkey(e.tab, e.col)+" = "+c.mkey(step.tab, e.ncol))
		}
		onText := strings.Join(on, " AND ")
		kindName := strings.ToUpper(step.kind)
		var head string
		switch step.method {
		case "pk":
			head = fmt.Sprintf("IndexJoin (%s) ON %s — 按 %s 主键探测", kindName, onText, label)
		case "index":
			head = fmt.Sprintf("IndexJoin (%s) ON %s — 走 %s 的二级索引", kindName, onText, label)
		case "cross":
			if step.kind == "cross" {
				head = fmt.Sprintf("NestedLoop (CROSS) — 与 %s 做笛卡尔积", label)
			} else {
				head = fmt.Sprintf("NestedLoop (%s) — 无等值条件", kindName)
			}
		default:
			head = fmt.Sprintf("HashJoin (%s) ON %s — %s 建哈希", kindName, onText, label)
		}
		head += fmt.Sprintf(" (est=%d cost=%.0f)", step.est, step.cost)
		var rightLabel []string
		switch step.method {
		case "pk":
			rightLabel = []string{fmt.Sprintf("IndexScan %s ON %s (逐行点查)", label, step.edges[0].ncol)}
		case "index":
			rightLabel = []string{fmt.Sprintf("IndexScan %s USING %s (逐行等值)", label, strings.ToLower(step.edges[0].ncol))}
		default:
			rightLabel = []string{c.scanLine(step.tab, nil, args)}
		}
		sub := []string{head}
		sub = append(sub, indentLines(tree)...)
		sub = append(sub, indentLines(rightLabel)...)
		if len(step.preds) > 0 {
			sub = append(sub, indentLines([]string{"Filter " + exprString(andAll(step.preds))})...)
		}
		tree = sub
	}
	return tree
}

// explain 输出执行计划。对 SELECT 走真实计划；其它语句如实说明不产生计划。
func (s *Session) explain(x *ExplainStmt, args []Value) (*Result, error) {
	var sel *SelectStmt
	var body Stmt
	switch inner := x.Inner.(type) {
	case *SelectStmt:
		sel, body = inner, inner
	case *UnionStmt:
		body = inner
	case *WithStmt:
		body = inner
	}
	if sel == nil {
		// UNION / WITH：逐段给出各自的计划，并说明集合运算本身
		return s.explainCompound(x, body, args)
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
			if strings.HasPrefix(col.Name, "__win") {
				continue
			}
			if _, _, err := ctx.resolve(col); err != nil {
				return nil, err
			}
		}
	}
	p, err := ctx.makePlan(sel, args)
	if err != nil {
		return nil, err
	}
	head := ctx.buildJoinPlan(p, sel, args)
	// 主键前缀下推要如实写进计划：执行器命中 pkPrefixList 时根本不排序、也不全表
	// 扫，若计划仍写 Sort + SeqScan，运维会据此误判"这张表缺索引"。
	pushed := false
	if len(p.steps) == 1 {
		tab := ctx.tables[p.steps[0].tab]
		if prefix, after, incl, isDesc, ok := s.pkPrefixPlan(sel, tab.sc, args); ok && !(isDesc && (after != "" || incl)) {
			pushed = true
			op := ">"
			if incl {
				op = ">="
			}
			line := fmt.Sprintf("RangeScan %s ON %s", tab.key, tab.sc.Primary)
			if prefix != "" {
				line = fmt.Sprintf("PrefixScan %s ON %s prefix=%q", tab.key, tab.sc.Primary, prefix)
				if after != "" {
					line += fmt.Sprintf(" AND %s %s %q", tab.sc.Primary, op, after)
				}
			} else if after != "" {
				line += fmt.Sprintf(" %s %q", op, after)
			} else {
				line += "（整表主键区间）"
			}
			if isDesc {
				line += " — 引擎按主键逆序取一页（无全表扫、无排序）"
			} else {
				line += " — 引擎按主键顺序取一页（无全表扫、无排序）"
			}
			head = []string{line}
		}
	}
	// 顺序重排要写在计划里：这是优化器真的做了决定的地方
	if len(p.steps) > 1 {
		names := make([]string, len(p.steps))
		for i, st := range p.steps {
			names[i] = ctx.tables[st.tab].key
		}
		note := fmt.Sprintf("JoinOrder (%s) cost=%.0f", strings.Join(names, " → "), p.cost)
		switch {
		case p.reordered:
			note += " — 已按代价重排（书写顺序不是最优）"
		case p.fixed:
			note += " — 保持书写顺序（含外连接，换序会改变语义）"
		default:
			note += " — 书写顺序已是最优"
		}
		head = append([]string{note}, indentLines(head)...)
	}
	// 窗口函数在谓词之后算，计划里如实标一层
	if wins := windowInList(sel.Items); len(wins) > 0 {
		specs := make([]string, len(wins))
		for i, w := range wins {
			specs[i] = exprString(w) + "  [" + resolveSpecName(w.Spec) + "]"
		}
		head = append([]string{"WindowAgg " + strings.Join(specs, ", ")}, indentLines(head)...)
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
	if len(sel.OrderBy) > 0 && !pushed {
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

// explainCompound 处理 UNION / WITH 的 EXPLAIN：把每一段都当成独立语句出计划。
func (s *Session) explainCompound(x *ExplainStmt, body Stmt, args []Value) (*Result, error) {
	var lines []string
	add := func(title string, inner Stmt) error {
		res, err := s.explain(&ExplainStmt{Inner: inner}, args)
		if err != nil {
			return err
		}
		lines = append(lines, title)
		for _, r := range res.Rows {
			lines = append(lines, "  "+r[0].Text())
		}
		return nil
	}
	switch b := body.(type) {
	case *WithStmt:
		lines = append(lines, "With (CTE 物化)")
		for _, c := range b.CTEs {
			if err := add("  CTE "+c.Name, c.Sel); err != nil {
				return nil, err
			}
		}
		if err := add("Body", b.Body); err != nil {
			return nil, err
		}
	case *UnionStmt:
		for i, part := range b.Parts {
			title := fmt.Sprintf("Part %d", i+1)
			if i > 0 {
				if b.All[i-1] {
					title = "UNION ALL"
				} else {
					title = "UNION (dedupe)"
				}
			}
			if err := add(title, part); err != nil {
				return nil, err
			}
		}
	default:
		lines = append(lines, fmt.Sprintf("statement %T does not produce a query plan", body))
	}
	return &Result{Columns: []string{"QUERY PLAN"}, Rows: valueRows(lines), Tag: "EXPLAIN"}, nil
}

func valueRows(lines []string) [][]Value {
	rows := make([][]Value, 0, len(lines))
	for _, l := range lines {
		rows = append(rows, []Value{TextVal(l)})
	}
	return rows
}
