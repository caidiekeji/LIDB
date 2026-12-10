package sqlcore

// 危险操作识别。
//
// 目的不是「禁止删数据」，而是把「一句就能抹掉一整张表」的操作从「顺手就做了」
// 变成「必须显式确认」：无 WHERE 的 UPDATE / DELETE、DROP TABLE、ALTER DROP COLUMN。
// 这些操作的共同点是不可逆且无差别——错了没有「只影响一行」这种缓冲。
//
// 判定的粒度分三档（Level）：
//   - whole：无 WHERE，或 WHERE 是**恒真常量**（`1=1`、`'a'<>'b'`、`true`、`NOT false`、
//     `x OR 1=1`）。这类语句一定扫全表，默认就要确认。
//   - wide：有 WHERE，但条件不限定主键（`status='paid'`、`created_at < now()`）。
//     它可能只影响几行，也可能影响全表——由 `-guard-strict` 决定是否也要求确认。
//   - 空：条件把主键钉死了（`id='x'`、`id IN ('a','b')`）。最多动那几行，放行。
//
// 恒真判定只认「能静态证明」的：常量折叠 + 排除列引用/子查询/易变函数（now/random）。
// `id IS NOT NULL`（主键非空，语义上恒真）、`x = x`（NULL 时是 UNKNOWN）这类**不判**——
// 猜错方向要么漏拦要么天天误报，两种都会让人关掉守卫。

import (
	"strings"
)

// 危险类型。
const (
	DangerDropTable  = "drop-table"
	DangerDeleteAll  = "delete-all"
	DangerUpdateAll  = "update-all"
	DangerDropColumn = "drop-column"
	DangerDropDB     = "drop-database"
)

// 危险级别。
const (
	LevelWhole = "whole" // 一定影响整表
	LevelWide  = "wide"  // 可能影响整表（条件不限定主键）
)

// Danger 描述一条语句为什么危险。
type Danger struct {
	Kind   string
	Table  string
	Level  string // LevelWhole / LevelWide / 空
	Reason string // 给人看的判定依据，会进审计与 403 文案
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
	case *DropDBStmt:
		// 删库会连带删掉它下面所有表，比 DROP TABLE 更狠：同样要显式确认，确认值是库名。
		if x != nil {
			return Danger{Kind: DangerDropDB, Table: strings.ToLower(x.Name), Level: LevelWhole,
				Reason: "DROP DATABASE removes every table in it"}, nil
		}
	case *DropTableStmt:
		if x != nil {
			return Danger{Kind: DangerDropTable, Table: strings.ToLower(x.Name), Level: LevelWhole,
				Reason: "DROP TABLE removes the table and all its rows"}, nil
		}
	case *DeleteStmt:
		if x != nil {
			return judgeWrite(DangerDeleteAll, x.Table, x.Where, "delete"), nil
		}
	case *UpdateStmt:
		if x != nil {
			return judgeWrite(DangerUpdateAll, x.Table, x.Where, "update"), nil
		}
	case *AlterStmt:
		if x != nil && x.Action == "drop_column" {
			return Danger{Kind: DangerDropColumn, Table: strings.ToLower(x.Table), Level: LevelWhole,
				Reason: "ALTER TABLE ... DROP COLUMN removes the column and its values"}, nil
		}
	}
	return Danger{}, nil
}

// judgeWrite 判定一条 UPDATE/DELETE 的级别。
func judgeWrite(kind, table string, where Expr, verb string) Danger {
	d := Danger{Kind: kind, Table: strings.ToLower(table)}
	if where == nil {
		d.Level = LevelWhole
		d.Reason = verb + " without WHERE touches every row"
		return d
	}
	if alwaysTrue(where) {
		d.Level = LevelWhole
		d.Reason = verb + " with a WHERE that is always true (constant-folded) touches every row"
		return d
	}
	if pinnedByID(where) {
		// 主键等值：最多动那一行，不算危险。
		return Danger{}
	}
	d.Level = LevelWide
	d.Reason = verb + " with a WHERE that does not pin the primary key may touch many rows"
	return d
}

// pinnedByID 判断 WHERE 是否把主键钉死：`id = <const>`、`id IN (<consts>)`，
// 或者 AND 链里任意一侧钉死（`id='x' AND status='y'` 仍只可能命中一行）。
// OR 不算：`id='x' OR 1=1` 两侧合起来就会扫全表。
func pinnedByID(e Expr) bool {
	switch x := e.(type) {
	case *BinaryExpr:
		op := strings.ToLower(x.Op)
		if op == "and" {
			return pinnedByID(x.L) || pinnedByID(x.R)
		}
		if op == "=" || op == "==" {
			return isIDCol(x.L) && constOnly(x.R) || isIDCol(x.R) && constOnly(x.L)
		}
		return false
	case *InExpr:
		if x.Not {
			return false
		}
		if !isIDCol(x.X) || len(x.List) == 0 {
			return false
		}
		for _, it := range x.List {
			if !constOnly(it) {
				return false
			}
		}
		return true
	}
	return false
}

func isIDCol(e Expr) bool {
	ce, ok := e.(*ColExpr)
	return ok && ce != nil && strings.EqualFold(ce.Name, "id")
}

// constOnly 判断表达式是否只由字面量/参数组成（无列、无子查询、无易变函数）。
func constOnly(e Expr) bool { return !hasColumn(e) && !hasSubquery(e) && !hasVolatile(e) }

// alwaysTrue 判断 WHERE 是否恒真：整条是常量真，或者 OR 的某一侧已经是常量真
// （`id='a' OR 1=1` 里 1=1 就足以让整条成立）。AND 不能这么放宽——一侧恒真只是把
// 另一侧留下来，含列的那侧照样限制行数。
func alwaysTrue(e Expr) bool {
	if isConstTrue(e) {
		return true
	}
	if b, ok := e.(*BinaryExpr); ok && strings.EqualFold(b.Op, "or") {
		return alwaysTrue(b.L) || alwaysTrue(b.R)
	}
	return false
}

// isConstTrue 判断 WHERE 是否恒真：无列/无子查询/无易变函数，且常量折叠结果为 true。
func isConstTrue(e Expr) bool {
	if e == nil || hasColumn(e) || hasSubquery(e) || hasVolatile(e) {
		return false
	}
	v, err := eval(e, nil, nil)
	if err != nil {
		return false
	}
	t, known := v.Truth()
	return known && t
}

// hasColumn 递归判断表达式是否引用列。
func hasColumn(e Expr) bool {
	switch x := e.(type) {
	case nil:
		return false
	case *LitExpr:
		return false // 字面量没有列
	case *ParamExpr:
		return false
	case *ColExpr:
		return x != nil
	case *UnaryExpr:
		return hasColumn(x.X)
	case *BinaryExpr:
		return hasColumn(x.L) || hasColumn(x.R)
	case *InExpr:
		if hasColumn(x.X) {
			return true
		}
		for _, it := range x.List {
			if hasColumn(it) {
				return true
			}
		}
		return false
	case *BoundInExpr:
		return hasColumn(x.X)
	case *BetweenExpr:
		return hasColumn(x.X) || hasColumn(x.Lo) || hasColumn(x.Hi)
	case *IsNullExpr:
		return hasColumn(x.X)
	case *FuncExpr:
		if hasColumn(x.Arg) {
			return true
		}
		for _, a := range x.Args {
			if hasColumn(a) {
				return true
			}
		}
		return false
	case *WindowExpr:
		return hasColumn(x.Fn)
	case *SubqueryExpr, *ExistsExpr, *ClosureExpr:
		return true // 保守：子查询/关联闭包一律当作「可能引用列」
	}
	return true // 未知节点按「引用了列」处理：不能证明常量就不判恒真
}

// hasVolatile 判断表达式里是否用了结果随时间/进程变化的东西。
// 这类表达式即使不含列也不是常量（now() 每秒都不同），不能拿来做恒真判定。
func hasVolatile(e Expr) bool {
	switch x := e.(type) {
	case nil:
		return false
	case *ParamExpr:
		return true // 参数在判定时还未知，不能当常量
	case *UnaryExpr:
		return hasVolatile(x.X)
	case *BinaryExpr:
		return hasVolatile(x.L) || hasVolatile(x.R)
	case *InExpr:
		if hasVolatile(x.X) {
			return true
		}
		for _, it := range x.List {
			if hasVolatile(it) {
				return true
			}
		}
		return false
	case *BoundInExpr:
		return hasVolatile(x.X)
	case *BetweenExpr:
		return hasVolatile(x.X) || hasVolatile(x.Lo) || hasVolatile(x.Hi)
	case *IsNullExpr:
		return hasVolatile(x.X)
	case *FuncExpr:
		switch strings.ToLower(x.Name) {
		case "now", "current_date", "current_timestamp", "current_time", "random", "version",
			"current_schema", "current_database", "date":
			return true
		}
		if hasVolatile(x.Arg) {
			return true
		}
		for _, a := range x.Args {
			if hasVolatile(a) {
				return true
			}
		}
		return false
	case *WindowExpr:
		return true // 窗口函数依赖整表数据，不是常量
	}
	return false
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
