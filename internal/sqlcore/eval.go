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
			return evalScalar(x.Name)
		}
		return NullVal(), fmt.Errorf("sql: aggregate %s() is not allowed here", x.Name)
	}
	return NullVal(), fmt.Errorf("sql: cannot evaluate expression")
}

// Version 是 version() 返回的字符串，启动时由 cmd 注入真实版本号。
var Version = "LIDB dev"

// evalScalar 计算内置标量函数。只覆盖 ScalarFuncs 白名单，值都是真的。
func evalScalar(name string) (Value, error) {
	switch name {
	case "version":
		return TextVal(Version), nil
	case "now":
		return TextVal(time.Now().UTC().Format("2006-01-02 15:04:05.999999+00")), nil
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
			vals := docValues(r.Doc)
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
			first = docValues(g.rows[0].Doc)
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
				v, err := evalAgg(it.Expr, g.rows)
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

// evalAgg 在分组内计算聚合。COUNT/SUM/AVG 对 NULL 的处理遵循 SQL 标准（忽略 NULL）。
func evalAgg(e Expr, rows []Row) (Value, error) {
	switch x := e.(type) {
	case *FuncExpr:
		switch x.Name {
		case "count":
			if x.Star {
				return IntVal(int64(len(rows))), nil
			}
			var n int64
			for _, r := range rows {
				v, err := eval(x.Arg, docValues(r.Doc), nil)
				if err != nil {
					return NullVal(), err
				}
				if !v.IsNull() {
					n++
				}
			}
			return IntVal(n), nil
		case "sum", "avg":
			var sum float64
			var n int64
			allInt := true
			for _, r := range rows {
				v, err := eval(x.Arg, docValues(r.Doc), nil)
				if err != nil {
					return NullVal(), err
				}
				if v.IsNull() {
					continue
				}
				f, ok := v.AsFloat()
				if !ok {
					return NullVal(), fmt.Errorf("sql: %s() needs numeric values", x.Name)
				}
				if v.K != KInt {
					allInt = false
				}
				sum += f
				n++
			}
			if n == 0 {
				return NullVal(), nil
			}
			if x.Name == "sum" {
				if allInt {
					return IntVal(int64(sum)), nil
				}
				return FloatVal(sum), nil
			}
			return FloatVal(sum / float64(n)), nil
		default: // min / max
			var best Value
			found := false
			for _, r := range rows {
				v, err := eval(x.Arg, docValues(r.Doc), nil)
				if err != nil {
					return NullVal(), err
				}
				if v.IsNull() {
					continue
				}
				if !found {
					best, found = v, true
					continue
				}
				c, inc := cmpValues(v, best)
				if inc {
					continue
				}
				if (x.Name == "min" && c < 0) || (x.Name == "max" && c > 0) {
					best = v
				}
			}
			if !found {
				return NullVal(), nil
			}
			return best, nil
		}
	}
	return NullVal(), fmt.Errorf("sql: aggregate expression is not supported")
}
