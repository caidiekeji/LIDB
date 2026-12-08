package sqlcore

// 语法树。保持最小：只有这个子集真正支持的东西才有节点。
type (
	// Stmt 是任何一条语句：DDL / DML / SELECT / 事务控制。
	Stmt interface{ stmt() }

	CreateTableStmt struct {
		Name    string
		IfNotEx map[string]ColDef // 按列名索引，保持声明顺序用 Cols
		Cols    []ColDef
		Primary string
	}
	DropTableStmt struct {
		Name     string
		IfExists bool
	}
	CreateIndexStmt struct {
		Name  string
		Table string
		Cols  []string
	}
	InsertStmt struct {
		Table string
		Cols  []string // 为空表示按表结构全部列
		Rows  [][]Expr
	}
	UpdateStmt struct {
		Table string
		Sets  []Assign
		Where Expr
	}
	DeleteStmt struct {
		Table string
		Where Expr
	}
	SelectStmt struct {
		Distinct bool
		Items    []SelectItem
		Table    string
		FromSub  *SelectStmt // 派生表：FROM (SELECT ...) x，此时 Table/Alias 存别名
		Alias    string      // 基表别名
		Joins    []Join      // 左深连接链，按书写顺序
		Where    Expr
		GroupBy  []string
		Having   Expr // 分组后的过滤，表达式里可含聚合
		OrderBy  []OrderKey
		Limit    int // -1 表示未指定
		Offset   int
	}

	// Join 是一条连接子句。目前只支持等值连接：ON 必须是若干「列 = 列」用 AND 串起来。
	Join struct {
		Table string
		Alias string
		Left  bool // LEFT [OUTER] JOIN
		On    Expr
	}
	BeginStmt    struct{}
	CommitStmt   struct{}
	RollbackStmt struct{}

	// 下面几条不改变数据：SET/SHOW/DISCARD 这类客户端初始化语句一律返回成功，
	// 报「不支持」只会让调用方在上手第一步就卡住。
	SetStmt  struct{ Text string } // SET / RESET，整条原文留着，日志里好查
	ShowStmt struct{ Name string }
	// DescribeStmt 对应 DESCRIBE t / DESC t / SHOW COLUMNS FROM t：看表结构。
	DescribeStmt struct{ Table string }
	NoopStmt     struct{ Tag string }
	// AnalyzeStmt 采集统计信息（行数、各列 distinct 数），供 EXPLAIN 估算和连接策略使用。
	AnalyzeStmt struct{ Table string } // 空表示所有表
	// ExplainStmt 只输出执行计划，不执行内层语句。
	ExplainStmt struct{ Inner Stmt }
)

type ColDef struct {
	Name    string
	Type    string // 归一化后的类型名：int / float / text / bool / json
	NotNull bool
	Unique  bool
	Check   string // 列级 CHECK 的原文（表达式序列化后落盘，写入时重新解析求值）
	Ref     string // 外键：引用的 "表.列"，空表示没有外键
}

type Assign struct {
	Col  string
	Expr Expr
}

type SelectItem struct {
	Expr  Expr
	Alias string
	Star  bool // SELECT *
}

type OrderKey struct {
	Col  string
	Desc bool
}

func (*CreateTableStmt) stmt() {}
func (*DropTableStmt) stmt()   {}
func (*CreateIndexStmt) stmt() {}
func (*InsertStmt) stmt()      {}
func (*UpdateStmt) stmt()      {}
func (*DeleteStmt) stmt()      {}
func (*SelectStmt) stmt()      {}
func (*BeginStmt) stmt()       {}
func (*CommitStmt) stmt()      {}
func (*RollbackStmt) stmt()    {}
func (*SetStmt) stmt()         {}
func (*ShowStmt) stmt()        {}
func (*DescribeStmt) stmt()    {}
func (*NoopStmt) stmt()        {}
func (*AnalyzeStmt) stmt()     {}
func (*ExplainStmt) stmt()     {}

// 表达式
type (
	Expr interface{ expr() }

	LitExpr   struct{ V Value }
	ParamExpr struct{ N int } // $n 用 1 起编号；? 由解析器按出现顺序编号
	ColExpr   struct {
		Name string // 列名本身，不含表限定
		Qual string // 表名或别名限定（t.col 里的 t），单表查询为空
	}
	UnaryExpr struct {
		Op string // "-" 或 "NOT"
		X  Expr
	}
	BinaryExpr struct {
		Op   string // = <> < <= > >= + - * / % AND OR LIKE
		L, R Expr
	}
	InExpr struct {
		X    Expr
		List []Expr
		Not  bool
	}
	BetweenExpr struct {
		X, Lo, Hi Expr
		Not       bool
	}
	IsNullExpr struct {
		X   Expr
		Not bool
	}
	FuncExpr struct {
		Name   string // count / sum / avg / min / max，或 Scalar 为真时的内置标量函数
		Arg    Expr   // COUNT(*) 时为 nil
		Star   bool
		Scalar bool // 标量函数（version/now/current_schema 等）
	}
	// SubqueryExpr 是表达式位置上的 (SELECT ...)，标量语义：取一行一列。
	SubqueryExpr struct{ Sel *SelectStmt }
	// ExistsExpr 是 EXISTS (SELECT ...)。
	ExistsExpr struct {
		Sel *SelectStmt
		Not bool
	}
	// WindowExpr 是 fn(...) OVER (PARTITION BY ... ORDER BY ...)。
	WindowExpr struct {
		Fn   *FuncExpr
		Spec *WindowSpec
	}
	WindowSpec struct {
		PartitionBy []string
		OrderBy     []OrderKey
	}
)

func (*LitExpr) expr()      {}
func (*ParamExpr) expr()    {}
func (*ColExpr) expr()      {}
func (*UnaryExpr) expr()    {}
func (*BinaryExpr) expr()   {}
func (*InExpr) expr()       {}
func (*BetweenExpr) expr()  {}
func (*IsNullExpr) expr()   {}
func (*FuncExpr) expr()     {}
func (*SubqueryExpr) expr() {}
func (*ExistsExpr) expr()   {}
func (*WindowExpr) expr()   {}

// AggName 判断函数名是否是聚合函数，解析阶段用它校验位置是否合法。
func AggName(name string) bool {
	switch name {
	case "count", "sum", "avg", "min", "max":
		return true
	}
	return false
}

// ScalarFuncs 是内置标量函数白名单。客户端（psql、ORM、监控探针）连接后会调这几个，
// 只实现真能如实回答的，其余一律报「不支持」，不返回编造的值。
var ScalarFuncs = map[string]bool{
	"version":           true,
	"now":               true,
	"current_schema":    true,
	"current_database":  true,
	"date":              true,
	"current_date":      true,
	"current_timestamp": true,
}

// WindowName 判断函数能否当窗口函数用。窗口聚合只支持这几个，
// 排序类窗口（ROW_NUMBER / RANK / DENSE_RANK）按 PARTITION BY + ORDER BY 编号。
func WindowName(name string) bool {
	switch name {
	case "row_number", "rank", "dense_rank", "count", "sum", "avg", "min", "max":
		return true
	}
	return false
}

// HasAgg 递归判断表达式里是否含聚合函数（标量函数不算）。
func HasAgg(e Expr) bool {
	switch x := e.(type) {
	case *FuncExpr:
		return !x.Scalar
	case *UnaryExpr:
		return HasAgg(x.X)
	case *BinaryExpr:
		return HasAgg(x.L) || HasAgg(x.R)
	case *InExpr:
		if HasAgg(x.X) {
			return true
		}
		for _, it := range x.List {
			if HasAgg(it) {
				return true
			}
		}
	case *BetweenExpr:
		return HasAgg(x.X) || HasAgg(x.Lo) || HasAgg(x.Hi)
	case *IsNullExpr:
		return HasAgg(x.X)
	}
	return false
}
