package sqlcore

// 危险操作识别。
//
// 目的不是「禁止删数据」，而是把「一句就能抹掉一整张表」的操作从「顺手就做了」
// 变成「必须显式确认」：无 WHERE 的 UPDATE / DELETE、DROP TABLE、ALTER DROP COLUMN。
// 这些操作的共同点是不可逆且无差别——错了没有「只影响一行」这种缓冲。
//
// 只做语法层面的判定，不猜语义：`DELETE FROM t WHERE 1=1` 与 `WHERE id IS NOT NULL`
// 这类恒真条件识别不出来，它们仍会被当成「有条件的删除」放行。这是已知边界，
// 写进 USAGE；真正兜底的是审计（谁在什么时候删了什么）与备份。

import "strings"

// 危险类型。
const (
	DangerDropTable  = "drop-table"
	DangerDeleteAll  = "delete-all"
	DangerUpdateAll  = "update-all"
	DangerDropColumn = "drop-column"
)

// Danger 描述一条语句为什么危险。
type Danger struct {
	Kind  string
	Table string
}

func (d Danger) Empty() bool { return d.Kind == "" }

// InspectDanger 解析语句并判断是否属于需要确认的操作。
func InspectDanger(sql string) (Danger, error) {
	st, err := Parse(sql)
	if err != nil {
		return Danger{}, err
	}
	// CTE 里的写语句也算：WITH x AS (DELETE ...) 的语义与直接写一样。
	if w, ok := st.(*WithStmt); ok && w != nil {
		st = w.Body
	}
	switch x := st.(type) {
	case *DropTableStmt:
		if x != nil {
			return Danger{Kind: DangerDropTable, Table: strings.ToLower(x.Name)}, nil
		}
	case *DeleteStmt:
		if x != nil && x.Where == nil {
			return Danger{Kind: DangerDeleteAll, Table: strings.ToLower(x.Table)}, nil
		}
	case *UpdateStmt:
		if x != nil && x.Where == nil {
			return Danger{Kind: DangerUpdateAll, Table: strings.ToLower(x.Table)}, nil
		}
	case *AlterStmt:
		if x != nil && x.Action == "drop_column" {
			return Danger{Kind: DangerDropColumn, Table: strings.ToLower(x.Table)}, nil
		}
	}
	return Danger{}, nil
}

// MatchTable 判断表名是否命中通配白名单（只支持后缀 *，够用且不会有正则回溯问题）。
func MatchTable(patterns []string, table string) bool {
	t := strings.ToLower(strings.TrimSpace(table))
	for _, p := range patterns {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		if strings.HasSuffix(p, "*") {
			if strings.HasPrefix(t, strings.TrimSuffix(p, "*")) {
				return true
			}
			continue
		}
		if p == t {
			return true
		}
	}
	return false
}
