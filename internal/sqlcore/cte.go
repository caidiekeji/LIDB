package sqlcore

// 公共表表达式（WITH）。
//
// 实现方式：CTE 在语句开始时**物化**成一张会话内的内存表（结果行编码成和落库文档
// 一样的 JSON），之后 FROM / JOIN / 子查询里引用这个名字就和引用一张真表一样走
// 同一套执行器。这样做的两点好处是实打实的：
//   - 一条 CTE 被引用两次只算一次（与 PG 的默认 MATERIALIZED 行为一致）；
//   - 不需要在语法树上做名字替换，`FROM cte` 出现在派生表、JOIN、子查询里都成立。
//
// 边界：不支持 RECURSIVE（写了直接报错，不静默当成普通 CTE）；CTE 只读，
// 往 CTE 里 INSERT/UPDATE/DELETE 会报错；CTE 与真实表同名时按 SQL 标准遮蔽真表。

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
func (s *Session) execWith(x *WithStmt, args []Value) (*Result, error) {
	if x.Recursive {
		return nil, fmt.Errorf("sql: WITH RECURSIVE is not supported")
	}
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
	return s.runQuery(x.Body, args)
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
