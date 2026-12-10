package sqlcore

import (
	"encoding/json"
	"sort"
	"strings"
)

// StmtInfo 是一条语句的鉴权画像：它是什么语句、会碰哪些表、要不要 DDL 权限。
//
// 为什么不用关键字匹配：`WITH t AS (SELECT ...) DELETE ...`、`SELECT * FROM a
// WHERE id IN (SELECT id FROM b)` 这种写法里，真正被读写的表藏在子树里，
// 只看开头一个词就会被绕过。这里按语法树收集，子查询、派生表、JOIN、CTE
// 展开后的表都算进来；CTE 自己的名字不算表（它只是查询内的别名）。
type StmtInfo struct {
	Kind      string   // select / insert / update / delete / ddl / other
	Tables    []string // 去重、升序、已小写
	NeedsDDL  bool     // 建表/删表/改表/建索引
	AllTables bool     // ANALYZE 不带表名等「全库范围」的语句
}

// Analyze 解析一条语句并给出鉴权画像。解析失败返回错误，调用方应当拒绝执行。
func Analyze(sql string) (StmtInfo, error) {
	st, err := Parse(sql)
	if err != nil {
		return StmtInfo{}, err
	}
	info := StmtInfo{}
	tabs := map[string]bool{}
	ctes := map[string]bool{}
	collectCteNames(st, ctes)
	collectTables(st, ctes, tabs, &info)
	for name := range ctes {
		delete(tabs, name)
	}
	for t := range tabs {
		info.Tables = append(info.Tables, t)
	}
	sort.Strings(info.Tables)
	if info.Kind == "" {
		info.Kind = "other"
	}
	return info, nil
}

func collectCteNames(st Stmt, out map[string]bool) {
	switch x := st.(type) {
	case *WithStmt:
		for _, c := range x.CTEs {
			out[strings.ToLower(c.Name)] = true
			collectCteNames(c.Sel, out)
		}
		collectCteNames(x.Body, out)
	case *UnionStmt:
		for _, p := range x.Parts {
			collectCteNames(p, out)
		}
	case *SelectStmt:
		if x.FromSub != nil {
			collectCteNames(x.FromSub, out)
		}
		for _, j := range x.Joins {
			if j.Sub != nil {
				collectCteNames(j.Sub, out)
			}
		}
	case *InsertStmt:
		if x.Sel != nil {
			collectCteNames(x.Sel, out)
		}
	case *ExplainStmt:
		if x.Inner != nil {
			collectCteNames(x.Inner, out)
		}
	}
}

func collectTables(st Stmt, ctes map[string]bool, out map[string]bool, info *StmtInfo) {
	add := func(name string) {
		n := strings.ToLower(strings.TrimSpace(name))
		if n == "" || ctes[n] {
			return
		}
		out[n] = true
	}
	switch x := st.(type) {
	case *CreateTableStmt:
		info.Kind, info.NeedsDDL = "ddl", true
		add(x.Name)
	case *DropTableStmt:
		info.Kind, info.NeedsDDL = "ddl", true
		add(x.Name)
	case *CreateIndexStmt:
		info.Kind, info.NeedsDDL = "ddl", true
		add(x.Table)
	case *AlterStmt:
		info.Kind, info.NeedsDDL = "ddl", true
		add(x.Table)
	case *InsertStmt:
		if info.Kind == "" {
			info.Kind = "insert"
		}
		add(x.Table)
		if x.Sel != nil {
			collectTables(x.Sel, ctes, out, info)
		}
		for _, row := range x.Rows {
			for _, e := range row {
				collectExprTables(e, ctes, out, info)
			}
		}
	case *UpdateStmt:
		if info.Kind == "" {
			info.Kind = "update"
		}
		add(x.Table)
		collectExprTables(x.Where, ctes, out, info)
		for _, a := range x.Sets {
			collectExprTables(a.Expr, ctes, out, info)
		}
	case *DeleteStmt:
		if info.Kind == "" {
			info.Kind = "delete"
		}
		add(x.Table)
		collectExprTables(x.Where, ctes, out, info)
	case *SelectStmt:
		if info.Kind == "" {
			info.Kind = "select"
		}
		// 派生表时 Table 存的是别名（见 parser.parseFrom），真正读的表在 FromSub 里。
		if x.FromSub != nil {
			collectTables(x.FromSub, ctes, out, info)
		} else {
			add(x.Table)
		}
		for _, j := range x.Joins {
			add(j.Table)
			if j.Sub != nil {
				collectTables(j.Sub, ctes, out, info)
			}
			collectExprTables(j.On, ctes, out, info)
		}
		for _, it := range x.Items {
			collectExprTables(it.Expr, ctes, out, info)
		}
		collectExprTables(x.Where, ctes, out, info)
		collectExprTables(x.Having, ctes, out, info)
	case *UnionStmt:
		if info.Kind == "" {
			info.Kind = "select"
		}
		for _, p := range x.Parts {
			collectTables(p, ctes, out, info)
		}
	case *WithStmt:
		// 主体先收集：Kind 由主体决定。CTE 里的 SELECT 如果先跑，会把
		// `WITH x AS (SELECT 1) DELETE ...` 判成 select，只读账户就绕过去了。
		collectTables(x.Body, ctes, out, info)
		for _, c := range x.CTEs {
			sub := StmtInfo{}
			collectTables(c.Sel, ctes, out, &sub)
			if sub.NeedsDDL {
				info.NeedsDDL = true
			}
			if sub.AllTables {
				info.AllTables = true
			}
		}
	case *ExplainStmt:
		if info.Kind == "" {
			info.Kind = "select"
		}
		if x.Inner != nil {
			collectTables(x.Inner, ctes, out, info)
		}
	case *DescribeStmt:
		if info.Kind == "" {
			info.Kind = "select"
		}
		add(x.Table)
	case *AnalyzeStmt:
		if info.Kind == "" {
			info.Kind = "write"
		}
		if strings.TrimSpace(x.Table) == "" {
			// 不带表名 = 采集全库统计：受限 Key 不能做全库操作。
			info.AllTables = true
		} else {
			add(x.Table)
		}
	}
}

func collectExprTables(e Expr, ctes map[string]bool, out map[string]bool, info *StmtInfo) {
	switch x := e.(type) {
	case nil:
		return
	case *SubqueryExpr:
		collectTables(x.Sel, ctes, out, info)
	case *ExistsExpr:
		collectTables(x.Sel, ctes, out, info)
	case *UnaryExpr:
		collectExprTables(x.X, ctes, out, info)
	case *BinaryExpr:
		collectExprTables(x.L, ctes, out, info)
		collectExprTables(x.R, ctes, out, info)
	case *InExpr:
		collectExprTables(x.X, ctes, out, info)
		for _, it := range x.List {
			collectExprTables(it, ctes, out, info)
		}
	case *BoundInExpr:
		collectExprTables(x.X, ctes, out, info)
	case *BetweenExpr:
		collectExprTables(x.X, ctes, out, info)
		collectExprTables(x.Lo, ctes, out, info)
		collectExprTables(x.Hi, ctes, out, info)
	case *IsNullExpr:
		collectExprTables(x.X, ctes, out, info)
	case *FuncExpr:
		collectExprTables(x.Arg, ctes, out, info)
	case *WindowExpr:
		collectExprTables(x.Fn.Arg, ctes, out, info)
	}
}

// CascadeClosure 返回「删除/更新这些表的数据时，可能被连带改到的子表」（含入参自身）。
//
// 为什么鉴权必须看它：外键上的 ON DELETE CASCADE / SET NULL 会在删父行时
// 悄悄改子表。只校验语句点名的表，等于让「只有 orders 权限」的 Key
// 通过删一行订单把 order_items 清空 —— 表级白名单就成了摆设。
//
// 方向只取「父 → 子」：插入/更新子表时读父表做存在性校验是约束实现的一部分，
// 不返回数据，因此不计为越权访问（否则最小权限写 Key 基本不可用）。
func (d *DB) CascadeClosure(tables []string) ([]string, error) {
	if len(tables) == 0 {
		return nil, nil
	}
	children := map[string][]string{}
	after := ""
	for {
		rows, more, err := d.store.ScanPage(catalogTable, after, pageSize)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			var sc Schema
			if json.Unmarshal(r.Doc, &sc) != nil {
				continue
			}
			for _, fk := range sc.allFKs() {
				parent := strings.ToLower(strings.TrimSpace(fk.RefTable))
				if parent == "" {
					continue
				}
				children[parent] = append(children[parent], strings.ToLower(sc.Table))
			}
			after = r.ID
		}
		if !more {
			break
		}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(tables))
	queue := append([]string(nil), tables...)
	for len(queue) > 0 {
		t := strings.ToLower(strings.TrimSpace(queue[0]))
		queue = queue[1:]
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
		for _, c := range children[t] {
			if !seen[c] {
				queue = append(queue, c)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}
