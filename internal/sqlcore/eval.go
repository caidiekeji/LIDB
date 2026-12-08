package sqlcore

import (
	"fmt"
	"strings"
	"time"
)

// eval 计算标量表达式。row 为 nil 表示常量表达式（只有参数和字面量）。
func eval(e Expr, row map[string]Value, args []Value) (Value, error) {
	switch x := e.(type) {
	case *LitExpr:
		return x.V, nil
	case *ParamExpr:
		if x.N <= 0 || x.N > len(args) {
			return NullVal(), fmt.Errorf("sql: missing value for parameter $%d", x.N)
		}
		return args[x.N-1], nil
	case *ColExpr:
		if row == nil {
			return NullVal(), fmt.Errorf("sql: column %q cannot be used here", x.Name)
		}
		// JOIN 的合并视图里有「限定名」键（e.name）；单表查询里只有裸列名，
		// 所以限定名查不到时回落到裸列名（限定名合法性在解析阶段已经校验过）。
		if x.Qual != "" {
			if v, ok := row[strings.ToLower(x.Qual)+"."+strings.ToLower(x.Name)]; ok {
				return v, nil
			}
		}
		return row[strings.ToLower(x.Name)], nil
	case *UnaryExpr:
		v, err := eval(x.X, row, args)
		if err != nil {
			return NullVal(), err
		}
		if x.Op == "not" {
			t, known, err := evalBool(x.X, row, args)
			if err != nil {
				return NullVal(), err
			}
			if !known {
				return NullVal(), nil
			}
			return BoolVal(!t), nil
		}
		if v.IsNull() {
			return NullVal(), nil
		}
		f, ok := v.AsFloat()
		if !ok {
			return NullVal(), fmt.Errorf("sql: cannot negate %q", v.Text())
		}
		if v.K == KInt {
			return IntVal(-v.I), nil
		}
		return FloatVal(-f), nil
	case *BinaryExpr:
		switch x.Op {
		case "and", "or":
			lt, lk, err := evalBool(x.L, row, args)
			if err != nil {
				return NullVal(), err
			}
			rt, rk, err := evalBool(x.R, row, args)
			if err != nil {
				return NullVal(), err
			}
			if x.Op == "and" {
				if lk && !lt || rk && !rt {
					return BoolVal(false), nil
				}
				if !lk || !rk {
					return NullVal(), nil
				}
				return BoolVal(true), nil
			}
			if lk && lt || rk && rt {
				return BoolVal(true), nil
			}
			if !lk || !rk {
				return NullVal(), nil
			}
			return BoolVal(false), nil
		}
		l, err := eval(x.L, row, args)
		if err != nil {
			return NullVal(), err
		}
		r, err := eval(x.R, row, args)
		if err != nil {
			return NullVal(), err
		}
		switch x.Op {
		case "=", "<>", "<", "<=", ">", ">=":
			if l.IsNull() || r.IsNull() {
				return NullVal(), nil
			}
			c, incomparable := cmpValues(l, r)
			if incomparable {
				return NullVal(), nil
			}
			switch x.Op {
			case "=":
				return BoolVal(c == 0), nil
			case "<>":
				return BoolVal(c != 0), nil
			case "<":
				return BoolVal(c < 0), nil
			case "<=":
				return BoolVal(c <= 0), nil
			case ">":
				return BoolVal(c > 0), nil
			default:
				return BoolVal(c >= 0), nil
			}
		case "like", "notlike":
			if l.IsNull() || r.IsNull() {
				return NullVal(), nil
			}
			m := likeMatch(l.Text(), r.Text())
			if x.Op == "notlike" {
				m = !m
			}
			return BoolVal(m), nil
		case "||":
			// 字符串连接：任一侧为 NULL 结果是 NULL（与 PG / SQL 标准一致）
			if l.IsNull() || r.IsNull() {
				return NullVal(), nil
			}
			return TextVal(l.Text() + r.Text()), nil
		case "+", "-", "*", "/", "%":
			return arith(x.Op, l, r)
		}
	case *InExpr:
		v, err := eval(x.X, row, args)
		if err != nil {
			return NullVal(), err
		}
		if v.IsNull() {
			return NullVal(), nil
		}
		var sawNull bool
		for _, it := range x.List {
			iv, err := eval(it, row, args)
			if err != nil {
				return NullVal(), err
			}
			if iv.IsNull() {
				sawNull = true
				continue
			}
			if c, incomparable := cmpValues(v, iv); !incomparable && c == 0 {
				return BoolVal(!x.Not), nil
			}
		}
		if sawNull {
			return NullVal(), nil
		}
		return BoolVal(x.Not), nil
	case *BoundInExpr:
		v, err := eval(x.X, row, args)
		if err != nil {
			return NullVal(), err
		}
		if v.IsNull() {
			return NullVal(), nil
		}
		sawNull := false
		for _, r := range x.Rows {
			if len(r) == 0 {
				continue
			}
			rv := r[0]
			if rv.IsNull() {
				sawNull = true
				continue
			}
			if c, inc := cmpValues(v, rv); !inc && c == 0 {
				return BoolVal(!x.Not), nil
			}
		}
		if sawNull {
			return NullVal(), nil
		}
		return BoolVal(x.Not), nil
	case *BetweenExpr:
		v, err := eval(x.X, row, args)
		if err != nil {
			return NullVal(), err
		}
		lo, err := eval(x.Lo, row, args)
		if err != nil {
			return NullVal(), err
		}
		hi, err := eval(x.Hi, row, args)
		if err != nil {
			return NullVal(), err
		}
		if v.IsNull() || lo.IsNull() || hi.IsNull() {
			return NullVal(), nil
		}
		c1, ic1 := cmpValues(v, lo)
		c2, ic2 := cmpValues(v, hi)
		if ic1 || ic2 {
			return NullVal(), nil
		}
		in := c1 >= 0 && c2 <= 0
		if x.Not {
			in = !in
		}
		return BoolVal(in), nil
	case *IsNullExpr:
		v, err := eval(x.X, row, args)
		if err != nil {
			return NullVal(), err
		}
		is := v.IsNull()
		if x.Not {
			is = !is
		}
		return BoolVal(is), nil
	case *FuncExpr:
		if x.Scalar {
			return evalScalar(x.Name, x.Arg, row, args)
		}
		return NullVal(), fmt.Errorf("sql: aggregate %s() is not allowed here", x.Name)
	case *ClosureExpr:
		if x.Fn == nil {
			return NullVal(), nil
		}
		return x.Fn(row)
	}
	return NullVal(), fmt.Errorf("sql: cannot evaluate expression")
}

// Version 是 version() 返回的字符串，启动时由 cmd 注入真实版本号。
var Version = "LIDB dev"

// evalScalar 计算内置标量函数。只覆盖 ScalarFuncs 白名单，值都是真的。
func evalScalar(name string, arg Expr, row map[string]Value, args []Value) (Value, error) {
	switch name {
	case "version":
		return TextVal(Version), nil
	case "now":
		return TextVal(time.Now().UTC().Format("2006-01-02 15:04:05.999999+00")), nil
	case "current_date":
		return TextVal(time.Now().Format("2006-01-02")), nil
	case "current_timestamp":
		return TextVal(time.Now().Format("2006-01-02 15:04:05")), nil
	case "date":
		// date(x)：把文本/时间戳规范成 YYYY-MM-DD
		if arg == nil {
			return TextVal(time.Now().Format("2006-01-02")), nil
		}
		v, err := eval(arg, row, args)
		if err != nil {
			return NullVal(), err
		}
		if v.IsNull() {
			return NullVal(), nil
		}
		sv, err := normalizeDate(v, false)
		if err != nil {
			return NullVal(), err
		}
		return TextVal(sv), nil
	case "current_schema":
		return TextVal("public"), nil
	case "current_database":
		return TextVal("lidb"), nil
	}
	return NullVal(), fmt.Errorf("sql: unsupported function %s()", name)
}

// evalBool 按三值逻辑求布尔值：known=false 表示 UNKNOWN（NULL 参与的结果）。
func evalBool(e Expr, row map[string]Value, args []Value) (val bool, known bool, err error) {
	v, err := eval(e, row, args)
	if err != nil {
		return false, false, err
	}
	t, k := v.Truth()
	return t, k, nil
}

func arith(op string, l, r Value) (Value, error) {
	if l.IsNull() || r.IsNull() {
		return NullVal(), nil
	}
	lf, ok1 := l.AsFloat()
	rf, ok2 := r.AsFloat()
	if !ok1 || !ok2 {
		return NullVal(), fmt.Errorf("sql: cannot apply %q to non-numbers", op)
	}
	// 定点运算保持精确：整数/定点/十进制文本都换算到 1e6 标度后计算
	if l.K == KDec || r.K == KDec {
		if ai, aok := decOf(l); aok {
			if bi, bok := decOf(r); bok && absInt(ai) < 1<<40 && absInt(bi) < 1<<40 {
				switch op {
				case "+":
					return DecVal(ai + bi), nil
				case "-":
					return DecVal(ai - bi), nil
				case "*":
					return DecVal(roundDiv(ai*bi, decScale)), nil
				case "/":
					if bi == 0 {
						return NullVal(), fmt.Errorf("sql: division by zero")
					}
					return DecVal(roundDiv(ai*decScale, bi)), nil
				case "%":
					if bi == 0 {
						return NullVal(), fmt.Errorf("sql: division by zero")
					}
					return DecVal(ai % bi), nil
				}
			}
		}
	}
	if l.K == KInt && r.K == KInt && op != "/" {
		switch op {
		case "+":
			return IntVal(l.I + r.I), nil
		case "-":
			return IntVal(l.I - r.I), nil
		case "*":
			return IntVal(l.I * r.I), nil
		case "%":
			if r.I == 0 {
				return NullVal(), fmt.Errorf("sql: division by zero")
			}
			return IntVal(l.I % r.I), nil
		}
	}
	switch op {
	case "/":
		if rf == 0 {
			return NullVal(), fmt.Errorf("sql: division by zero")
		}
		// 整数相除按 PG 的语义取整
		if l.K == KInt && r.K == KInt {
			return IntVal(l.I / r.I), nil
		}
		return FloatVal(lf / rf), nil
	case "+":
		return FloatVal(lf + rf), nil
	case "-":
		return FloatVal(lf - rf), nil
	case "*":
		return FloatVal(lf * rf), nil
	default: // %
		if rf == 0 {
			return NullVal(), fmt.Errorf("sql: division by zero")
		}
		return FloatVal(float64(int64(lf) % int64(rf))), nil
	}
}

func absInt(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

// roundDiv 是「四舍五入、远离零」的整数除法，用于定点乘除的标度还原。
func roundDiv(a, b int64) int64 {
	if b == 0 {
		return 0
	}
	neg := (a < 0) != (b < 0)
	ua, ub := absInt(a), absInt(b)
	q := ua / ub
	if (ua%ub)*2 >= ub {
		q++
	}
	if neg {
		return -q
	}
	return q
}

// likeMatch 实现 LIKE：% 任意长，_ 单字符。大小写敏感，与 MySQL 默认相反、与 PG 一致。
func likeMatch(s, pat string) bool {
	// 双指针回溯，避免把 pattern 转正则（正则元字符会带来转义问题）
	si, pi, star, mark := 0, 0, -1, 0
	for si < len(s) {
		if pi < len(pat) && (pat[pi] == '_' || pat[pi] == s[si]) {
			si++
			pi++
			continue
		}
		if pi < len(pat) && pat[pi] == '%' {
			star = pi
			mark = si
			pi++
			continue
		}
		if star >= 0 {
			pi = star + 1
			mark++
			si = mark
			continue
		}
		return false
	}
	for pi < len(pat) && pat[pi] == '%' {
		pi++
	}
	return pi == len(pat)
}

// aggregateResult 处理聚合与 GROUP BY。数据量受 maxScanRows 限制，内存里做分组。
func aggregateResult(sc *Schema, x *SelectStmt, rows []Row) (*Result, error) {
	cols := selectColumns(sc, x.Items)
	res := &Result{Columns: cols}

	// 每个分组的行集合
	type group struct {
		key  string
		rows []Row
	}
	var groups []*group
	index := map[string]*group{}
	if len(x.GroupBy) == 0 {
		groups = []*group{{rows: rows}}
	} else {
		for _, r := range rows {
			vals := sc.typedVals(r.Doc)
			var kb strings.Builder
			for _, c := range x.GroupBy {
				kb.Write(vals[c].JSON())
				kb.WriteByte(0x1f)
			}
			k := kb.String()
			g, ok := index[k]
			if !ok {
				g = &group{key: k}
				index[k] = g
				groups = append(groups, g)
			}
			g.rows = append(g.rows, r)
		}
		// 空表 + GROUP BY 不应产生任何行
		if len(rows) == 0 {
			groups = nil
		}
	}

	for _, g := range groups {
		var first map[string]Value
		if len(g.rows) > 0 {
			first = sc.typedVals(g.rows[0].Doc)
		}
		if x.Having != nil {
			ok, known, err := evalGroupBool(x.Having, g.rows, sc, first, nil)
			if err != nil {
				return nil, err
			}
			if !known || !ok {
				continue
			}
		}
		out := make([]Value, 0, len(x.Items))
		for _, it := range x.Items {
			if it.Star {
				for _, c := range sc.Columns {
					out = append(out, first[c.Name])
				}
				continue
			}
			if HasAgg(it.Expr) {
				v, err := evalAgg(it.Expr, g.rows, sc)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
				continue
			}
			// 非聚合列必须出现在 GROUP BY 里，否则语义不确定
			names := exprCols(it.Expr)
			if len(x.GroupBy) > 0 {
				for _, n := range names {
					if !containsFold(x.GroupBy, n) {
						return nil, fmt.Errorf("sql: column %q must appear in GROUP BY or be used in an aggregate", n)
					}
				}
			}
			v, err := eval(it.Expr, first, nil)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		res.Rows = append(res.Rows, out)
	}

	// ORDER BY：允许用别名或 GROUP BY 列
	if len(x.OrderBy) > 0 {
		idx := make([]int, len(x.OrderBy))
		for i, o := range x.OrderBy {
			idx[i] = -1
			for ci, c := range cols {
				if strings.EqualFold(c, o.Col) {
					idx[i] = ci
					break
				}
			}
			if idx[i] < 0 {
				return nil, fmt.Errorf("sql: ORDER BY %q must match a selected column when using GROUP BY", o.Col)
			}
		}
		sortValueRows(res.Rows, idx, x.OrderBy)
	}
	if x.Distinct {
		res.Rows = dedupeRows(res.Rows)
	}

	// 聚合结果的 LIMIT/OFFSET
	if x.Offset > 0 && x.Offset < len(res.Rows) {
		res.Rows = res.Rows[x.Offset:]
	} else if x.Offset >= len(res.Rows) {
		res.Rows = nil
	}
	if x.Limit >= 0 && x.Limit < len(res.Rows) {
		res.Rows = res.Rows[:x.Limit]
	}
	res.Tag = fmt.Sprintf("SELECT %d", len(res.Rows))
	res.Affected = int64(len(res.Rows))
	return res, nil
}

func sortValueRows(rows [][]Value, idx []int, keys []OrderKey) {
	// 复用 sortRows 的比较逻辑做不到（这里已经是投影后的值），单独实现
	sortSlice(rows, func(a, b []Value) bool {
		for i, ci := range idx {
			av, bv := a[ci], b[ci]
			if av.IsNull() != bv.IsNull() {
				return bv.IsNull()
			}
			if av.IsNull() {
				continue
			}
			c, inc := cmpValues(av, bv)
			if inc || c == 0 {
				continue
			}
			if keys[i].Desc {
				return c > 0
			}
			return c < 0
		}
		return false
	})
}

func dedupeRows(rows [][]Value) [][]Value {
	seen := map[string]struct{}{}
	out := rows[:0]
	for _, r := range rows {
		var b strings.Builder
		for _, v := range r {
			b.Write(v.JSON())
			b.WriteByte(0x1f)
		}
		k := b.String()
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, r)
	}
	return out
}

func containsFold(list []string, s string) bool {
	for _, it := range list {
		if strings.EqualFold(it, s) {
			return true
		}
	}
	return false
}

// evalGroupExpr 在分组内求值表达式：聚合函数按组分算，普通列取分组首行。
// HAVING 用它，所以支持二元运算/比较/IN/BETWEEN/IS NULL 的组合。
func evalGroupExpr(e Expr, rows []Row, sc *Schema, first map[string]Value, args []Value) (Value, error) {
	switch x := e.(type) {
	case *FuncExpr:
		if !x.Scalar {
			return evalAgg(x, rows, sc)
		}
		return evalScalar(x.Name, x.Arg, first, args)
	case *UnaryExpr:
		if x.Op == "not" {
			t, known, err := evalGroupBool(x, rows, sc, first, args)
			if err != nil {
				return NullVal(), err
			}
			if !known {
				return NullVal(), nil
			}
			return BoolVal(!t), nil
		}
		v, err := evalGroupExpr(x.X, rows, sc, first, args)
		if err != nil || v.IsNull() {
			return v, err
		}
		f, ok := v.AsFloat()
		if !ok {
			return NullVal(), fmt.Errorf("sql: cannot negate %q", v.Text())
		}
		if v.K == KInt {
			return IntVal(-v.I), nil
		}
		return FloatVal(-f), nil
	case *BinaryExpr:
		switch x.Op {
		case "and", "or":
			return eval(x, first, args) // 交给下面按组合成的行求值
		}
		l, err := evalGroupExpr(x.L, rows, sc, first, args)
		if err != nil {
			return NullVal(), err
		}
		r, err := evalGroupExpr(x.R, rows, sc, first, args)
		if err != nil {
			return NullVal(), err
		}
		if isAggTree(x) {
			return eval(&BinaryExpr{Op: x.Op, L: &LitExpr{V: l}, R: &LitExpr{V: r}}, nil, nil)
		}
		return eval(&BinaryExpr{Op: x.Op, L: &LitExpr{V: l}, R: &LitExpr{V: r}}, nil, nil)
	case *InExpr:
		l, err := evalGroupExpr(x.X, rows, sc, first, args)
		if err != nil {
			return NullVal(), err
		}
		list := make([]Expr, 0, len(x.List))
		for _, it := range x.List {
			v, err := evalGroupExpr(it, rows, sc, first, args)
			if err != nil {
				return NullVal(), err
			}
			list = append(list, &LitExpr{V: v})
		}
		return eval(&InExpr{X: &LitExpr{V: l}, List: list, Not: x.Not}, nil, nil)
	case *BetweenExpr:
		v, err := evalGroupExpr(x.X, rows, sc, first, args)
		if err != nil {
			return NullVal(), err
		}
		lo, err := evalGroupExpr(x.Lo, rows, sc, first, args)
		if err != nil {
			return NullVal(), err
		}
		hi, err := evalGroupExpr(x.Hi, rows, sc, first, args)
		if err != nil {
			return NullVal(), err
		}
		return eval(&BetweenExpr{X: &LitExpr{V: v}, Lo: &LitExpr{V: lo}, Hi: &LitExpr{V: hi}, Not: x.Not}, nil, nil)
	case *IsNullExpr:
		v, err := evalGroupExpr(x.X, rows, sc, first, args)
		if err != nil {
			return NullVal(), err
		}
		return eval(&IsNullExpr{X: &LitExpr{V: v}, Not: x.Not}, nil, nil)
	}
	return eval(e, first, args)
}

// isAggTree 判断表达式里是否含聚合（含 AND/OR 组合的情况）。
func isAggTree(e Expr) bool { return HasAgg(e) }

func evalGroupBool(e Expr, rows []Row, sc *Schema, first map[string]Value, args []Value) (bool, bool, error) {
	v, err := evalGroupExpr(e, rows, sc, first, args)
	if err != nil {
		return false, false, err
	}
	t, known := v.Truth()
	return t, known, nil
}

// evalAgg 在分组内计算聚合。COUNT/SUM/AVG 对 NULL 的处理遵循 SQL 标准（忽略 NULL），
// 带 DISTINCT 时先按值去重再聚合。
func evalAgg(e Expr, rows []Row, sc *Schema) (Value, error) {
	switch x := e.(type) {
	case *FuncExpr:
		if x.Name == "count" && x.Star {
			return IntVal(int64(len(rows))), nil
		}
		vals := make([]Value, 0, len(rows))
		for _, r := range rows {
			v, err := eval(x.Arg, sc.typedVals(r.Doc), nil)
			if err != nil {
				return NullVal(), err
			}
			if v.IsNull() {
				continue
			}
			vals = append(vals, v)
		}
		if x.Distinct {
			vals = dedupeValues(vals)
		}
		return aggregateValues(x.Name, vals, len(rows), x.Star)
	}
	return NullVal(), fmt.Errorf("sql: aggregate expression is not supported")
}

// dedupeValues 按值的 JSON 表示去重，保留首次出现的顺序（DISTINCT 用）。
func dedupeValues(vals []Value) []Value {
	seen := make(map[string]struct{}, len(vals))
	out := vals[:0]
	for _, v := range vals {
		k := string(v.JSON())
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, v)
	}
	return out
}

// aggregateValues 把一组非 NULL 值汇总成一个结果。total 是分组原始行数（COUNT(*) 用）。
// 数值类型按「全整数→整数、含定点且无浮点→定点、否则浮点」处理，保证金额不丢精度。
func aggregateValues(name string, vals []Value, total int, star bool) (Value, error) {
	switch name {
	case "count":
		if star {
			return IntVal(int64(total)), nil
		}
		return IntVal(int64(len(vals))), nil
	case "sum", "avg":
		if len(vals) == 0 {
			return NullVal(), nil
		}
		var sumF float64
		var sumI int64
		var decSum int64
		intOnly, allDec := true, true
		for _, v := range vals {
			f, ok := v.AsFloat()
			if !ok {
				return NullVal(), fmt.Errorf("sql: %s() needs numeric values", name)
			}
			sumF += f
			if v.K == KInt {
				sumI += v.I
			} else {
				intOnly = false
			}
			if v.K != KFloat {
				if d, ok := decOf(v); ok {
					decSum += d
				} else {
					allDec = false
				}
			} else {
				allDec = false
			}
		}
		if allDec && !intOnly {
			if name == "avg" {
				return DecVal(roundDiv(decSum, int64(len(vals)))), nil
			}
			return DecVal(decSum), nil
		}
		if name == "avg" {
			return FloatVal(sumF / float64(len(vals))), nil
		}
		if intOnly {
			return IntVal(sumI), nil
		}
		return FloatVal(sumF), nil
	case "min", "max":
		if len(vals) == 0 {
			return NullVal(), nil
		}
		best := vals[0]
		for _, v := range vals[1:] {
			c, inc := cmpValues(v, best)
			if inc {
				continue
			}
			if name == "min" && c < 0 || name == "max" && c > 0 {
				best = v
			}
		}
		return best, nil
	}
	return NullVal(), fmt.Errorf("sql: aggregate %s() is not supported", name)
}
