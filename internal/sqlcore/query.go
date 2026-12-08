package sqlcore

// runQuery 执行一个「查询型」语句：单条 SELECT、UNION，或带 WITH 前缀的查询。
// 子查询、派生表、CTE 全走这一个入口，保证任何位置上的 UNION/CTE 行为一致。

import (
	"fmt"
	"strings"
)

func (s *Session) runQuery(st Stmt, args []Value) (*Result, error) {
	switch x := st.(type) {
	case *SelectStmt:
		return s.selectRows(x, args)
	case *UnionStmt:
		return s.execUnion(x, args)
	case *WithStmt:
		return s.execWith(x, args)
	}
	return nil, fmt.Errorf("sql: only SELECT is allowed here, got %T", st)
}

// execUnion 执行 UNION [ALL] 链：逐段跑，列数必须一致。
// UNION（去重）按整行值去重，UNION ALL 原样拼接；只要链里出现过一次 UNION（非 ALL），
// 整条链的结果就要去重——这是 SQL 标准对集合运算的定义。
func (s *Session) execUnion(u *UnionStmt, args []Value) (*Result, error) {
	var acc *Result
	needDedupe := false
	for i, part := range u.Parts {
		res, err := s.runQuery(part, args)
		if err != nil {
			return nil, err
		}
		if acc == nil {
			acc = &Result{Columns: res.Columns}
		} else if len(res.Columns) != len(acc.Columns) {
			return nil, fmt.Errorf("sql: each UNION query must have the same number of columns (%d vs %d)",
				len(acc.Columns), len(res.Columns))
		}
		if i > 0 && !u.All[i-1] {
			needDedupe = true
		}
		acc.Rows = append(acc.Rows, res.Rows...)
	}
	if acc == nil {
		return nil, fmt.Errorf("sql: UNION without SELECT")
	}
	if needDedupe {
		acc.Rows = dedupeRows(acc.Rows)
	}
	if len(u.OrderBy) > 0 {
		idx := make([]int, len(u.OrderBy))
		for i, o := range u.OrderBy {
			idx[i] = -1
			// 允许写序号：ORDER BY 2
			if n, ok := parseOrdinal(o.Col); ok && n >= 1 && n <= len(acc.Columns) {
				idx[i] = n - 1
				continue
			}
			for ci, c := range acc.Columns {
				if strings.EqualFold(c, o.Col) {
					idx[i] = ci
					break
				}
			}
			if idx[i] < 0 {
				return nil, fmt.Errorf("sql: ORDER BY %q must name an output column of the union", o.Col)
			}
		}
		sortValueRows(acc.Rows, idx, u.OrderBy)
	}
	acc.Rows = sliceValueRows(acc.Rows, u.Offset, u.Limit)
	acc.Tag = fmt.Sprintf("SELECT %d", len(acc.Rows))
	acc.Affected = int64(len(acc.Rows))
	return acc, nil
}

func rowKey(row []Value) string {
	var b strings.Builder
	for _, v := range row {
		b.Write(v.JSON())
		b.WriteByte(0x1f)
	}
	return b.String()
}

// parseOrdinal 识别 ORDER BY 里的纯数字序号（1 起）。
func parseOrdinal(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int(r-'0')
		if n > 1000 {
			return 0, false
		}
	}
	return n, true
}

func sliceValueRows(rows [][]Value, offset, limit int) [][]Value {
	if offset > 0 {
		if offset >= len(rows) {
			return nil
		}
		rows = rows[offset:]
	}
	if limit >= 0 && limit < len(rows) {
		rows = rows[:limit]
	}
	return rows
}
