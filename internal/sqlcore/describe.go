package sqlcore

import (
	"fmt"
	"strings"
)

// ColInfo 描述结果集的一列。Type 是逻辑类型名，协议层据此选 OID。
type ColInfo struct {
	Name string
	Type string // int / float / bool / text / json
}

// Describe 在不执行语句的前提下给出结果集形状，供 PG 的 RowDescription /
// MySQL 的列定义使用。只有 SELECT 有列；其它语句返回 nil（NoData / 0 列）。
func (s *Session) Describe(sql string) ([]ColInfo, error) {
	st, err := Parse(sql)
	if err != nil {
		return nil, err
	}
	sel, ok := st.(*SelectStmt)
	if !ok {
		return nil, nil
	}
	if len(sel.Joins) > 0 || sel.FromSub != nil {
		// 多表 / 子查询：列可能来自不同表，按单表推断会给出错误的类型，索性不给
		return nil, nil
	}
	var sc *Schema
	if sel.Table != "" {
		loaded, err := s.loadSchema(sel.Table)
		if err != nil {
			return nil, err
		}
		sc = loaded
	} else {
		sc = &Schema{}
	}
	var out []ColInfo
	for _, it := range sel.Items {
		if it.Star {
			for _, c := range sc.Columns {
				out = append(out, ColInfo{Name: c.Name, Type: c.Type})
			}
			continue
		}
		name := it.Alias
		typ := "text"
		switch e := it.Expr.(type) {
		case *ColExpr:
			if name == "" {
				name = e.Name
			}
			if t, ok := sc.colType(e.Name); ok {
				typ = t
			}
		case *FuncExpr:
			if name == "" {
				name = e.Name
			}
			switch e.Name {
			case "count":
				typ = "int"
			case "sum":
				typ = "float"
				if e.Arg != nil {
					if c, ok := e.Arg.(*ColExpr); ok {
						if t, ok := sc.colType(c.Name); ok && t == "int" {
							typ = "int"
						}
					}
				}
			case "avg":
				typ = "float"
			case "min", "max":
				if c, ok := e.Arg.(*ColExpr); ok {
					if t, ok := sc.colType(c.Name); ok {
						typ = t
					}
				}
			}
		case *LitExpr:
			switch e.V.K {
			case KInt:
				typ = "int"
			case KFloat:
				typ = "float"
			case KBool:
				typ = "bool"
			case KJSON:
				typ = "json"
			}
		default:
			// 算术表达式：数值运算结果按 float 报，避免客户端把 1.5 当整数解析
			typ = "float"
		}
		if name == "" {
			name = "?column?"
		}
		out = append(out, ColInfo{Name: name, Type: typ})
	}
	return out, nil
}

// ParamCount 返回语句需要的参数个数（$n 的最大值或 ? 的个数）。
func ParamCount(sql string) (int, error) {
	st, err := Parse(sql)
	if err != nil {
		return 0, err
	}
	max := 0
	var walk func(Expr)
	walk = func(e Expr) {
		switch x := e.(type) {
		case *ParamExpr:
			if x.N > max {
				max = x.N
			}
		case *CastExpr:
			// $1::int 这种：不拆开就会数出 0 个参数，客户端带上参数时报
			// "got 1 parameters but the statement requires 0"
			walk(x.X)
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
		}
	}
	var walkItems func(items []SelectItem)
	walkItems = func(items []SelectItem) {
		for _, it := range items {
			if it.Expr != nil {
				walk(it.Expr)
			}
		}
	}
	switch s := st.(type) {
	case *InsertStmt:
		for _, row := range s.Rows {
			for _, e := range row {
				walk(e)
			}
		}
	case *UpdateStmt:
		for _, a := range s.Sets {
			walk(a.Expr)
		}
		walk(s.Where)
	case *DeleteStmt:
		walk(s.Where)
	case *SelectStmt:
		walkItems(s.Items)
		walk(s.Where)
		walkItems(nil)
	}
	if max == 0 {
		// ? 占位符没有显式编号，解析时会从 1 开始累计，这里用另一条路数一遍
		n := strings.Count(sql, "?")
		if n > 0 {
			return n, nil
		}
	}
	return max, nil
}

// StatementKind 返回语句的大类，协议层用它决定返回什么元信息。
func StatementKind(sql string) (string, error) {
	st, err := Parse(sql)
	if err != nil {
		return "", err
	}
	switch st.(type) {
	case *SelectStmt:
		return "select", nil
	case *InsertStmt:
		return "insert", nil
	case *UpdateStmt:
		return "update", nil
	case *DeleteStmt:
		return "delete", nil
	case *SetStmt:
		return "set", nil
	}
	return fmt.Sprintf("%T", st), nil
}
