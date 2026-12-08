package sqlcore

// 公共表表达式（WITH）。
//
// 实现方式：CTE 在语句开始时**物化**成一张会话内的内存表（结果行编码成和落库文档
// 一样的 JSON），之后 FROM / JOIN / 子查询里引用这个名字就和引用一张真表一样走
// 同一套执行器。这样做的两点好处是实打实的：
//   - 一条 CTE 被引用两次只算一次（与 PG 的默认 MATERIALIZED 行为一致）；
//   - 不需要在语法树上做名字替换，`FROM cte` 出现在派生表、JOIN、子查询里都成立。
//
// 递归（WITH RECURSIVE）：`base UNION [ALL] 递归段` 按「工作表现在 + 迭代求值」执行，
// 每轮把上一轮的新行当作表内容喂给递归段，直到没有新行为止（有迭代上限与总行数上限）。
//
// 边界：CTE 只读，往 CTE 里 INSERT/UPDATE/DELETE 会报错；CTE 与真实表同名时按 SQL 标准遮蔽真表；
// 主体可以是 SELECT，也可以是 INSERT/UPDATE/DELETE（CTE 在它们的子查询里可见）。

import (
	"encoding/json"
	"fmt"
	"strings"
)

// cteTable 是一张物化后的 CTE：结构 + 行（行用文档形式存，下游按列类型读回）。
type cteTable struct {
	sc   *Schema
	rows []Row
}

// execWith 依次物化每个 CTE，然后执行主体语句。
const (
	maxRecursiveRounds = 1000 // 迭代轮次上限，防死循环
)

func (s *Session) execWith(x *WithStmt, args []Value) (*Result, error) {
	saved := s.ctes
	s.ctes = make(map[string]*cteTable, len(saved)+len(x.CTEs))
	for k, v := range saved {
		s.ctes[k] = v
	}
	defer func() { s.ctes = saved }()

	for _, c := range x.CTEs {
		if err := checkTableName(c.Name); err != nil {
			return nil, fmt.Errorf("sql: bad CTE name %q", c.Name)
		}
		if stmtRefsTable(c.Sel, c.Name) {
			if !x.Recursive {
				return nil, fmt.Errorf("sql: CTE %q references itself; declare it with WITH RECURSIVE", c.Name)
			}
			if err := s.execRecursiveCTE(c, args); err != nil {
				return nil, err
			}
			continue
		}
		res, err := s.runQuery(c.Sel, args)
		if err != nil {
			return nil, err
		}
		names := res.Columns
		if len(c.Cols) > 0 {
			if len(c.Cols) != len(res.Columns) {
				return nil, fmt.Errorf("sql: CTE %q declares %d columns but its query returns %d",
					c.Name, len(c.Cols), len(res.Columns))
			}
			names = c.Cols
		}
		t, err := materialize(names, res.Rows)
		if err != nil {
			return nil, err
		}
		t.sc.Table = c.Name
		s.ctes[strings.ToLower(c.Name)] = t
	}
	switch b := x.Body.(type) {
	case *SelectStmt, *UnionStmt, *WithStmt:
		return s.runQuery(b, args)
	}
	// DML 主体：CTE 仍在 s.ctes 里可见（子查询、EXISTS 都能用）
	return s.execStmt(x.Body, args)
}

// stmtRefsTable 判断一条语句（可能是 UNION / 嵌套 SELECT）是否引用了某张表名。
func stmtRefsTable(st Stmt, name string) bool {
	switch x := st.(type) {
	case *SelectStmt:
		if strings.EqualFold(x.Table, name) {
			return true
		}
		for _, jn := range x.Joins {
			if strings.EqualFold(jn.Table, name) {
				return true
			}
		}
		if x.FromSub != nil && stmtRefsTable(x.FromSub, name) {
			return true
		}
		if exprRefsTable(x.Where, name) || exprRefsTable(x.Having, name) {
			return true
		}
		for _, it := range x.Items {
			if !it.Star && exprRefsTable(it.Expr, name) {
				return true
			}
		}
		return false
	case *UnionStmt:
		for _, part := range x.Parts {
			if stmtRefsTable(part, name) {
				return true
			}
		}
		return false
	case *WithStmt:
		return stmtRefsTable(x.Body, name)
	}
	return false
}

// exprRefsTable 判断表达式里的子查询是否引用了某张表名。
func exprRefsTable(e Expr, name string) bool {
	switch x := e.(type) {
	case nil:
		return false
	case *SubqueryExpr:
		return stmtRefsTable(x.Sel, name)
	case *ExistsExpr:
		return stmtRefsTable(x.Sel, name)
	case *ClosureExpr:
		return false
	case *InExpr:
		for _, it := range x.List {
			if exprRefsTable(it, name) {
				return true
			}
		}
		return exprRefsTable(x.X, name)
	case *UnaryExpr:
		return exprRefsTable(x.X, name)
	case *BinaryExpr:
		return exprRefsTable(x.L, name) || exprRefsTable(x.R, name)
	case *BetweenExpr:
		return exprRefsTable(x.X, name) || exprRefsTable(x.Lo, name) || exprRefsTable(x.Hi, name)
	case *IsNullExpr:
		return exprRefsTable(x.X, name)
	case *FuncExpr:
		for _, a := range x.Args {
			if exprRefsTable(a, name) {
				return true
			}
		}
		return exprRefsTable(x.Arg, name)
	case *WindowExpr:
		return exprRefsTable(x.Fn, name)
	}
	return false
}

// execRecursiveCTE 迭代求值 `base UNION [ALL] 递归段`。
func (s *Session) execRecursiveCTE(c CTE, args []Value) error {
	u, ok := c.Sel.(*UnionStmt)
	if !ok || len(u.Parts) < 2 || u.OrderBy != nil || u.Limit >= 0 || u.Offset > 0 {
		return fmt.Errorf("sql: recursive CTE %q must be `base UNION [ALL] recursive` (ORDER BY / LIMIT go outside the CTE)", c.Name)
	}
	res, err := s.runQuery(u.Parts[0], args)
	if err != nil {
		return err
	}
	ncols := len(res.Columns)
	if len(c.Cols) > 0 && len(c.Cols) != ncols {
		return fmt.Errorf("sql: CTE %q declares %d columns but its query returns %d", c.Name, len(c.Cols), ncols)
	}
	names := res.Columns
	if len(c.Cols) > 0 {
		names = c.Cols
	}
	// 判定整条链是否去重：出现一次非 ALL 就整体去重（与 UNION 的语义一致）
	dedupe := false
	for _, all := range u.All {
		if !all {
			dedupe = true
		}
	}
	all := make([][]Value, 0, len(res.Rows))
	seen := map[string]bool{}
	addRows := func(rows [][]Value) [][]Value {
		var fresh [][]Value
		for _, r := range rows {
			if len(r) != ncols {
				continue
			}
			k := rowsKey(r)
			if dedupe && seen[k] {
				continue
			}
			seen[k] = true
			all = append(all, r)
			fresh = append(fresh, r)
		}
		return fresh
	}
	working := addRows(res.Rows)

	for round := 0; len(working) > 0; round++ {
		if round >= maxRecursiveRounds {
			return fmt.Errorf("sql: recursive CTE %q exceeded %d iterations", c.Name, maxRecursiveRounds)
		}
		if len(all) > maxScanRows {
			return fmt.Errorf("sql: recursive CTE %q produced more than %d rows", c.Name, maxScanRows)
		}
		// 把「上一轮的新行」当作这张 CTE 的内容喂给递归段
		wt, err := materialize(names, working)
		if err != nil {
			return err
		}
		wt.sc.Table = c.Name
		s.ctes[strings.ToLower(c.Name)] = wt

		var next [][]Value
		for _, part := range u.Parts[1:] {
			pr, err := s.runQuery(part, args)
			if err != nil {
				return err
			}
			if len(pr.Columns) != ncols {
				return fmt.Errorf("sql: recursive CTE %q: each part must return %d columns, got %d", c.Name, ncols, len(pr.Columns))
			}
			next = append(next, pr.Rows...)
		}
		working = addRows(next)
	}
	final, err := materialize(names, all)
	if err != nil {
		return err
	}
	final.sc.Table = c.Name
	s.ctes[strings.ToLower(c.Name)] = final
	return nil
}

// rowsKey 给一行值拼去重键。
func rowsKey(r []Value) string {
	var b strings.Builder
	for _, v := range r {
		b.Write(v.JSON())
		b.WriteByte(0x1f)
	}
	return b.String()
}

// materialize 把结果集变成一张可被扫描的内存表。
// 列类型按结果值推断；没有主键（Primary 留空），所以连接只可能走哈希，
// 不会出现「拿 CTE 当主键表点查」这种错。
func materialize(names []string, rows [][]Value) (*cteTable, error) {
	sc := &Schema{Columns: make([]ColDef, len(names))}
	types := make([]string, len(names))
	out := make([]Row, 0, len(rows))
	for ri, r := range rows {
		obj := make(map[string]json.RawMessage, len(names))
		for i, n := range names {
			v := NullVal()
			if i < len(r) {
				v = r[i]
			}
			obj[strings.ToLower(n)] = v.JSON()
			t := kindType(v)
			if t != "" && types[i] == "" {
				types[i] = t
			}
		}
		doc, err := json.Marshal(obj)
		if err != nil {
			return nil, err
		}
		out = append(out, Row{ID: fmt.Sprintf("c%08d", ri), Doc: doc})
	}
	for i, n := range names {
		t := types[i]
		if t == "" {
			t = "text"
		}
		sc.Columns[i] = ColDef{Name: n, Type: t}
	}
	return &cteTable{sc: sc, rows: out}, nil
}

// cteScan 在物化 CTE 上做过滤扫描：与 scanAll 语义一致（WHERE 在此求值）。
func (s *Session) cteScan(t *cteTable, where Expr, args []Value) ([]Row, error) {
	if len(t.rows) > maxScanRows {
		return nil, fmt.Errorf("sql: CTE %q has %d rows, exceeds the %d-row statement limit",
			t.sc.Table, len(t.rows), maxScanRows)
	}
	if where == nil {
		return t.rows, nil
	}
	out := make([]Row, 0, len(t.rows))
	for _, r := range t.rows {
		ok, known, err := evalBool(where, t.sc.typedVals(r.Doc), args)
		if err != nil {
			return nil, err
		}
		if known && ok {
			out = append(out, r)
		}
	}
	return out, nil
}

// kindType 把值的种类映射成列类型，用于物化表的类型推断。
func kindType(v Value) string {
	switch v.K {
	case KInt:
		return "int"
	case KFloat:
		return "float"
	case KDec:
		return "decimal"
	case KBool:
		return "bool"
	case KJSON:
		return "json"
	case KText:
		return "text"
	}
	return ""
}

// cte 查这个名字是否是本语句里的 CTE（大小写不敏感）。
func (s *Session) cte(name string) *cteTable {
	if s.ctes == nil {
		return nil
	}
	return s.ctes[strings.ToLower(name)]
}

// noWriteCTE 拦住对 CTE 的写操作：CTE 是查询里的临时结果，不是一张能改的表。
func (s *Session) noWriteCTE(table string) error {
	if s.cte(table) != nil {
		return fmt.Errorf("sql: %q is a CTE in this statement and cannot be modified", table)
	}
	return nil
}
