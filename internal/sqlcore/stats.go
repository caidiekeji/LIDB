package sqlcore

// 统计信息：ANALYZE 扫表，把行数和各列 distinct 数写进系统表。
// 这些数字只用于「估算」——EXPLAIN 展示、连接策略选择，
// 不会拿它代替真实扫描，所以估算偏了只影响计划展示，不会算错数。

import (
	"fmt"
	"strings"
)

// 单列基数采样上限：防止一列全不重复时统计把内存吃满。
const maxStatCardinality = 20000

func (s *Session) analyze(x *AnalyzeStmt) (*Result, error) {
	var tables []string
	if x.Table != "" {
		if _, err := s.loadSchema(x.Table); err != nil {
			return nil, err
		}
		tables = []string{x.Table}
	} else {
		names, err := s.userTables()
		if err != nil {
			return nil, err
		}
		tables = names
	}

	var total int64
	for _, name := range tables {
		sc, err := s.loadSchema(name)
		if err != nil {
			return nil, err
		}
		rows, err := s.scanAll(name, nil, nil, false)
		if err != nil {
			return nil, err
		}
		sc.RowCount = int64(len(rows))
		sc.Stats = make(map[string]ColStat, len(sc.Columns))
		for _, c := range sc.Columns {
			seen := map[string]struct{}{}
			nulls := 0
			for _, r := range rows {
				v := docValues(r.Doc)[c.Name]
				if v.IsNull() {
					nulls++
					continue
				}
				if len(seen) < maxStatCardinality {
					seen[string(v.JSON())] = struct{}{}
				}
			}
			sc.Stats[strings.ToLower(c.Name)] = ColStat{Distinct: len(seen), Nulls: nulls}
		}
		if err := s.saveSchema(sc); err != nil {
			return nil, err
		}
		total += int64(len(rows))
	}
	return &Result{
		Columns:  []string{"table", "rows", "analyzed"},
		Tag:      fmt.Sprintf("ANALYZE %d", len(tables)),
		Affected: int64(len(tables)),
	}, nil
}

// estimateRows 返回某张表的估算行数；没有统计信息时返回 -1（表示未知，不编造数字）。
func (sc *Schema) estimateRows() int64 {
	if sc == nil || sc.Stats == nil {
		return -1
	}
	return sc.RowCount
}

// estimateEq 估算「某列 = 常量」能命中多少行：主键 1 行，其余按 distinct 折算。
func (sc *Schema) estimateEq(col string) int64 {
	if sc == nil {
		return -1
	}
	if strings.EqualFold(sc.Primary, col) {
		return 1
	}
	if sc.RowCount <= 0 || sc.Stats == nil {
		return -1
	}
	st, ok := sc.Stats[strings.ToLower(col)]
	if !ok || st.Distinct <= 0 {
		return -1
	}
	n := sc.RowCount / int64(st.Distinct)
	if n < 1 {
		n = 1
	}
	return n
}
