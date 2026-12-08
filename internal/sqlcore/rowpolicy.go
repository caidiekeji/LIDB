package sqlcore

// 行策略表达式：`dept_id = 3 OR owner = 'me'`、`amount <= 10000`、
// `id IN (SELECT order_id FROM payments WHERE amount > 0)`。
//
// 为什么求值放在 sqlcore：policy 包只存字符串（它不能 import sqlcore，会成环），
// 而表达式的正确语义只有执行器自己有——同一个 `eval`，同一套函数白名单，同一套
// 类型比较。另写一个「策略求值器」等于把 SQL 语义实现两遍，两边一旦不一致，
// 过滤出来的行集与用户看到的 SQL 结果就对不上。
//
// 子查询：编译时交给 Session.rewriteSubqueries。不关联的直接物化成行集
// （BoundInExpr，编译那一刻的快照）；关联的变成 ClosureExpr，逐行求值时执行——
// 与 SQL 里写同一句话的行为一致。递归深度有上限，策略引用策略表不会无限套下去。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// maxPolicyDepth 限制策略判定重入层数：表达式里的子查询读表时又会走策略，
// 策略再带子查询就会套下去。超过上限按拒绝处理（fail-closed）。
const maxPolicyDepth = 8

// rowExpr 是一条已编译（或待编译）的表达式规则。
type rowExpr struct {
	src string
	ex  Expr // 编译结果；nil 表示还没编（或编失败，看 err）
	err error
}

// docRow 把一行 JSON 转成执行器的行上下文（列名小写）。
//
// 缺列不补：eval 对 map 缺失键返回 Value{}，其 K 是 KNull，即 NULL 语义，
// 正好对上「策略里写了不存在的列 → 该行判不出来 → 拒绝」。
func docRow(doc json.RawMessage) (map[string]Value, bool) {
	if len(bytes.TrimSpace(doc)) == 0 {
		return map[string]Value{}, true
	}
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, false
	}
	row := make(map[string]Value, len(m))
	for k, v := range m {
		row[strings.ToLower(k)] = anyToValue(v)
	}
	return row, true
}

func anyToValue(v any) Value {
	switch x := v.(type) {
	case nil:
		return NullVal()
	case string:
		return TextVal(x)
	case bool:
		return BoolVal(x)
	case json.Number:
		s := x.String()
		if !strings.ContainsAny(s, ".eE") {
			var n int64
			if _, err := fmt.Sscan(s, &n); err == nil {
				return IntVal(n)
			}
		}
		if d, err := ParseDec(s); err == nil {
			return d
		}
		return TextVal(s)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return NullVal()
		}
		return JSONVal(string(b))
	}
}

// setCompiler 注入表达式编译器（由 DB.Session 提供，编译器需要一个 Session 才能跑子查询）。
func (s *PolicyStore) setCompiler(f func(string) (Expr, error)) {
	if s.exprs != nil {
		return
	}
	s.compile = f
	s.exprs = map[string]map[string]*rowExpr{}
}

// allowRow 是策略存储层唯一的行判定入口：单列规则按比较求值，表达式规则交给执行器。
func (s *PolicyStore) allowRow(table string, doc json.RawMessage) bool {
	rs := s.P.RowsFor(table)
	if len(rs) == 0 && len(s.P.RowExprsFor(table)) == 0 {
		return true
	}
	if s.depth >= maxPolicyDepth {
		// 策略套策略太深：宁可全拒，也不放开一个看不透的递归。
		return false
	}
	s.depth++
	defer func() { s.depth-- }()

	for _, r := range rs {
		if r.Expr == "" {
			got, ok := docTextOf(doc, r.Column)
			if !r.AllowsValue(got, ok) {
				return false
			}
			continue
		}
		if !s.evalRowExpr(table, r.Expr, doc) {
			return false
		}
	}
	return true
}

// evalRowExpr 编译（一次）并求值一条表达式规则。编译失败一律判 false。
func (s *PolicyStore) evalRowExpr(table, src string, doc json.RawMessage) bool {
	re := s.exprFor(table, src)
	if re.err != nil {
		return false
	}
	row, ok := docRow(doc)
	if !ok {
		return false
	}
	val, known, err := evalBool(re.ex, row, nil)
	if err != nil || !known {
		// UNKNOWN（NULL 参与的比较）不能当「通过」：那等于让 NULL 列绕过策略。
		return false
	}
	return val
}

func (s *PolicyStore) exprFor(table, src string) *rowExpr {
	if s.exprs == nil {
		s.exprs = map[string]map[string]*rowExpr{}
	}
	m := s.exprs[table]
	if m == nil {
		m = map[string]*rowExpr{}
		s.exprs[table] = m
	}
	if re, ok := m[src]; ok {
		return re
	}
	re := &rowExpr{src: src}
	if s.compile == nil {
		re.err = fmt.Errorf("row policy expression %q has no compiler bound (session not ready)", src)
	} else if ex, err := s.compile(src); err != nil {
		re.err = err
	} else {
		re.ex = ex
	}
	m[src] = re
	return re
}

// compilePolicyExpr 把策略表达式编译成「给定一行即可求值」的形式。
// 子查询在这一步落地：不关联的物化成行集，关联的变成闭包，逐行执行。
func (s *Session) compilePolicyExpr(src string) (Expr, error) {
	e, err := CheckPolicyExpr(src)
	if err != nil {
		return nil, err
	}
	return s.rewriteSubqueries(e, nil)
}

// CheckPolicyExpr 校验一条策略表达式能否作为「行是否可见」的判定式。
//
// 比「能解析」严一点，拦的是两类会在夜里出事的东西：
//   - 顶层不是布尔语义（`expr: "1"`、`expr: "amount"`）：evalBool 会把非空文本/非零数
//     当真，一句 `expr:"1"` 就成了「谁都能看」；
//   - 占位符（$1 / ?）：策略是存下来的，执行时没有参数可绑，留着只会变成运行期报错。
func CheckPolicyExpr(src string) (Expr, error) {
	src = strings.TrimSpace(src)
	if src == "" {
		return nil, fmt.Errorf("row policy expression is empty")
	}
	e, err := ParseExpr(src)
	if err != nil {
		return nil, err
	}
	if p := firstParam(e); p != nil {
		return nil, fmt.Errorf("row policy expression may not use placeholders ($%d)", p.N)
	}
	if !isBoolExpr(e) {
		return nil, fmt.Errorf("row policy expression must be a boolean condition (comparison, AND/OR/NOT, IN, BETWEEN, IS NULL, LIKE, EXISTS)")
	}
	if bad, ok := hasAggregate(e); ok {
		return nil, fmt.Errorf("row policy expression may not call aggregate %s(): it judges one row at a time", bad)
	}
	return e, nil
}

// ExprTables 收集表达式里子查询引用到的表（小写）。签发带表白名单的 Key 时用它
// 确认「策略里的子查询没有读到授权范围之外的库表」。
func ExprTables(src string) ([]string, error) {
	e, err := ParseExpr(src)
	if err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	var walkExpr func(Expr)
	var walkStmt func(Stmt)
	add := func(t string) {
		t = strings.ToLower(t)
		if t == "" || seen[t] {
			return
		}
		seen[t] = true
		out = append(out, t)
	}
	walkStmt = func(st Stmt) {
		switch x := st.(type) {
		case *WithStmt:
			if x == nil {
				return
			}
			for _, c := range x.CTEs {
				walkStmt(c.Sel)
			}
			walkStmt(x.Body)
		case *SelectStmt:
			if x == nil {
				return
			}
			add(x.Table)
			if x.FromSub != nil {
				walkStmt(x.FromSub)
			}
			for _, j := range x.Joins {
				add(j.Table)
				if j.Sub != nil {
					walkStmt(j.Sub)
				}
				if j.On != nil {
					walkExpr(j.On)
				}
			}
			walkExpr(x.Where)
			walkExpr(x.Having)
		case *UnionStmt:
			if x == nil {
				return
			}
			for _, p := range x.Parts {
				walkStmt(p)
			}
		}
	}
	walkExpr = func(e Expr) {
		switch x := e.(type) {
		case *SubqueryExpr:
			walkStmt(x.Sel)
		case *ExistsExpr:
			walkStmt(x.Sel)
		case *UnaryExpr:
			walkExpr(x.X)
		case *BinaryExpr:
			walkExpr(x.L)
			walkExpr(x.R)
		case *InExpr:
			walkExpr(x.X)
			for _, it := range x.List {
				walkExpr(it)
			}
		case *BetweenExpr:
			walkExpr(x.X)
			walkExpr(x.Lo)
			walkExpr(x.Hi)
		case *IsNullExpr:
			walkExpr(x.X)
		case *FuncExpr:
			if x.Arg != nil {
				walkExpr(x.Arg)
			}
			for _, a := range x.Args {
				walkExpr(a)
			}
		}
	}
	walkExpr(e)
	return out, nil
}

// ExprColumns 收集表达式里引用到的列名（小写，去重）。签发时用它拦住
// 「行策略引用本表被隐藏/掩码的列」——那等于用策略当探针，靠行数反推隐藏值。
func ExprColumns(src string) ([]string, error) {
	e, err := ParseExpr(src)
	if err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	var walk func(Expr)
	walk = func(e Expr) {
		switch x := e.(type) {
		case *ColExpr:
			if x == nil || x.Name == "" {
				return
			}
			n := strings.ToLower(x.Name)
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		case *UnaryExpr:
			walk(x.X)
		case *BinaryExpr:
			walk(x.L)
			walk(x.R)
		case *InExpr:
			walk(x.X)
			for _, it := range x.List {
				walk(it)
			}
		case *BetweenExpr:
			walk(x.X)
			walk(x.Lo)
			walk(x.Hi)
		case *IsNullExpr:
			walk(x.X)
		case *FuncExpr:
			if x.Arg != nil {
				walk(x.Arg)
			}
			for _, a := range x.Args {
				walk(a)
			}
		}
	}
	walk(e)
	return out, nil
}

// isBoolExpr 判断节点是否是「布尔条件」形态。只认有明确定义的比较/逻辑节点，
// 不做类型推导——猜错方向会静默放行。
func isBoolExpr(e Expr) bool {
	switch x := e.(type) {
	case *BinaryExpr:
		switch strings.ToLower(x.Op) {
		case "=", "==", "<>", "!=", "<", "<=", ">", ">=", "and", "or", "like", "notlike":
			return true
		}
	case *UnaryExpr:
		return strings.EqualFold(x.Op, "not") && isBoolExpr(x.X)
	case *InExpr:
		return true
	case *BoundInExpr:
		return true
	case *BetweenExpr:
		return true
	case *IsNullExpr:
		return true
	case *ExistsExpr:
		return true
	}
	return false
}

func firstParam(e Expr) *ParamExpr {
	var found *ParamExpr
	var walk func(Expr)
	walk = func(e Expr) {
		if found != nil || e == nil {
			return
		}
		switch x := e.(type) {
		case *ParamExpr:
			found = x
		case *UnaryExpr:
			walk(x.X)
		case *BinaryExpr:
			walk(x.L)
			walk(x.R)
		case *InExpr:
			walk(x.X)
			for _, it := range x.List {
				walk(it)
			}
		case *BetweenExpr:
			walk(x.X)
			walk(x.Lo)
			walk(x.Hi)
		case *IsNullExpr:
			walk(x.X)
		case *FuncExpr:
			if x.Arg != nil {
				walk(x.Arg)
			}
			for _, a := range x.Args {
				walk(a)
			}
		}
	}
	walk(e)
	return found
}

// hasAggregate 找出表达式里误用的聚合函数（count/sum/avg/min/max）。
func hasAggregate(e Expr) (string, bool) {
	var found string
	var walk func(Expr)
	walk = func(e Expr) {
		if found != "" || e == nil {
			return
		}
		switch x := e.(type) {
		case *FuncExpr:
			if !x.Scalar {
				switch strings.ToLower(x.Name) {
				case "count", "sum", "avg", "min", "max", "group_concat", "string_agg":
					found = x.Name
					return
				}
			}
			if x.Arg != nil {
				walk(x.Arg)
			}
			for _, a := range x.Args {
				walk(a)
			}
		case *BinaryExpr:
			walk(x.L)
			walk(x.R)
		case *UnaryExpr:
			walk(x.X)
		case *InExpr:
			walk(x.X)
			for _, it := range x.List {
				walk(it)
			}
		case *BetweenExpr:
			walk(x.X)
			walk(x.Lo)
			walk(x.Hi)
		case *IsNullExpr:
			walk(x.X)
		}
	}
	walk(e)
	return found, found != ""
}

// docTextOf 取 doc 里某列（不分大小写）的文本值，供单列比较规则使用。
// 与 policy.docField 同一口径：字符串原样、数字按字面量、布尔用 true/false。
func docTextOf(doc json.RawMessage, col string) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return "", false
	}
	lk := strings.ToLower(col)
	var v any
	found := false
	for k, val := range m {
		if strings.ToLower(k) == lk {
			v, found = val, true
			break
		}
	}
	if !found || v == nil {
		return "", false
	}
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	case bool:
		if x {
			return "true", true
		}
		return "false", true
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return "", false
		}
		return string(b), true
	}
}
