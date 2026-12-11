package sqlcore

import (
	"fmt"
	"sort"
	"strings"
)

// listTables 回答 SHOW TABLES：只列当前库的用户表，系统表（当前名与旧名）都不出现。
func (s *Session) listTables() (*Result, error) {
	names, err := s.tablesOf(s.CurrentDB())
	if err != nil {
		return nil, err
	}
	rows := make([][]Value, 0, len(names))
	for _, n := range names {
		rows = append(rows, []Value{TextVal(n)})
	}
	return &Result{Columns: []string{"table"}, Rows: rows, Tag: fmt.Sprintf("SHOW %d", len(rows))}, nil
}

// userTables 扫系统表拿表名。系统表本身也在这张表里，过滤掉。
func (s *Session) userTables() ([]string, error) {
	var out []string
	after := ""
	for {
		rows, more, err := s.db.store.ScanPage(catalogTable, after, pageSize)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if isReservedTable(r.ID) {
				continue
			}
			out = append(out, r.ID)
		}
		if !more || len(rows) == 0 {
			break
		}
		after = rows[len(rows)-1].ID
	}
	sort.Strings(out)
	return out, nil
}

// IsReservedTable 暴露给上层（KV 侧）判断系统表：这些表一律不许走 KV 写。
func IsReservedTable(name string) bool { return isReservedTable(name) }

// isReservedTable 判断是不是系统表：当前名和更名前的老名都算。
func isReservedTable(name string) bool {
	lower := strings.ToLower(name)
	return lower == catalogTable || lower == legacyCatalogTable || lower == dbCatalogTable
}

// describeTable 回答 DESCRIBE t：列名、类型、是否主键、是否有索引。
func (s *Session) describeTable(table string) (*Result, error) {
	sc, err := s.loadSchema(table)
	if err != nil {
		return nil, err
	}
	indexed := map[string]string{}
	for _, idx := range sc.Indexes {
		for _, c := range idx {
			indexed[c] = strings.Join(idx, ",")
		}
	}
	cols := []string{"column", "type", "key", "index", "constraints"}
	rows := make([][]Value, 0, len(sc.Columns))
	for _, c := range sc.Columns {
		key := ""
		if c.Name == sc.Primary {
			key = "PRI"
		}
		idx := ""
		if v, ok := indexed[c.Name]; ok {
			idx = v
		}
		rows = append(rows, []Value{TextVal(c.Name), TextVal(c.Type), TextVal(key), TextVal(idx), TextVal(sc.constraintOf(c.Name))})
	}
	return &Result{Columns: cols, Rows: rows, Tag: fmt.Sprintf("DESCRIBE %d", len(rows))}, nil
}

// MigrateLegacy 把更名前系统表 __arcdb_schema 的记录搬到 __lidb_schema。
//
// 平时读路径也会兜底（读到老表就写回新表），但那只发生在「恰好被访问到」的表上；
// 这个函数一次性搬全，供 lidb -migrate 使用，跑完可以确认表数量对得上。
func MigrateLegacy(store Store) (moved int, total int, err error) {
	after := ""
	for {
		rows, more, err := store.ScanPage(legacyCatalogTable, after, pageSize)
		if err != nil {
			return moved, total, err
		}
		for _, r := range rows {
			total++
			if _, e := store.Get(catalogTable, r.ID); e == nil {
				continue // 新表已有，不覆盖（可能是更晚的 DDL）
			}
			if _, e := store.Put(catalogTable, r.ID, r.Doc, -1); e != nil {
				return moved, total, fmt.Errorf("move %q: %w", r.ID, e)
			}
			moved++
		}
		if !more || len(rows) == 0 {
			break
		}
		after = rows[len(rows)-1].ID
	}
	return moved, total, nil
}
