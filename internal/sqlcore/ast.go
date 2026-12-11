package sqlcore

import "sync"

// 语法树。保持最小：只有这个子集真正支持的东西才有节点。
type (
	// Stmt 是任何一条语句：DDL / DML / SELECT / 事务控制。
	Stmt interface{ stmt() }

	// 角色与授权（见 authz.go）。Privs 是权限词，已规范化为内部名。
	CreateRoleStmt struct {
		Name        string
		IfNotExists bool
	}
	DropRoleStmt struct {
		Name     string
		IfExists bool
	}
	GrantStmt struct {
		Privs    []string // 表级授权：SELECT/INSERT/...
		Table    string   // 表级授权的对象（"" 表示这是 GRANT roleA TO roleB）
		ToRole   string   // 表级授权：受益角色
		FromRole string   // 角色继承：被继承的角色
		ToMember string   // 角色继承：继承者
		Revoke   bool
	}
	ShowGrantsStmt struct {
		Role string
	}

	CreateTableStmt struct {
		Name        string
		IfNotExists bool              // CREATE TABLE IF NOT EXISTS：表在就静默成功，不报错也不改结构
		IfNotEx     map[string]ColDef // 按列名索引，保持声明顺序用 Cols
		Cols        []ColDef
		Primary     string
		FKs         []FKDef // 表级外键（支持多列）
	}
	DropTableStmt struct {
		Name     string
		IfExists bool
	}
	// CreateFulltextStmt 是 CREATE FULLTEXT INDEX [name] ON t (col)（Drop=true 时是 DROP）。
	CreateFulltextStmt struct {
		Table string
		Col   string
		Drop  bool
	}
	// MatchExpr 是 MATCH(col) AGAINST('词 ...')：执行前被改写成 __lidb_id IN (...)。
	MatchExpr struct {
		Col   string
		Query string
	}

	CreateIndexStmt struct {
		Name        string
		Table       string
		IfNotExists bool // CREATE INDEX IF NOT EXISTS：索引已在就静默成功
		Cols        []string
		Unique      bool // CREATE UNIQUE INDEX：写入时强制唯一
	}
	InsertStmt struct {
		Table string
		Cols  []string // 为空表示按表结构全部列
		Rows  [][]Expr
		Sel   Stmt // INSERT ... SELECT：非空时 Rows 由查询结果填充
		// OnConflict 是 INSERT ... ON CONFLICT [(cols)] DO NOTHING / DO UPDATE SET ...。
		// nil 表示没有这个子句（主键冲突照旧报错）。
		OnConflict *ConflictClause
	}

	// ConflictClause 描述 UPSERT 的冲突处理。
	// Cols 为冲突目标（必须是主键或唯一索引的列；为空=任意唯一冲突）。
	// Do 取值：nothing / update。Do=update 时 Sets 是「冲突那一行怎么改」的赋值表。
	ConflictClause struct {
		Cols []string
		Do   string
		Sets []Assign
		// Where 是 DO UPDATE ... WHERE 的过滤（nil 表示无条件更新）。
		Where Expr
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
		FromSub  Stmt   // 派生表：FROM (SELECT ...) x，此时 Table/Alias 存别名；也可能是 UNION
		Alias    string // 基表别名
		Joins    []Join // 左深连接链，按书写顺序
		Where    Expr
		GroupBy  []string
		Having   Expr // 分组后的过滤，表达式里可含聚合
		OrderBy  []OrderKey
		Limit    int // -1 表示未指定
		Offset   int
		// LimitParam/OffsetParam：LIMIT $1 / OFFSET $2 的参数序号（0 表示没写）。
		// 参数值在语句执行前解析成 Limit/Offset——这样执行期各条路径（提前截断、
		// 索引提示、分页切片）都不用改成「可能是参数」，只在入口补一次。
		LimitParam  int
		OffsetParam int
		// Windows 是 WINDOW 子句里定义的命名窗口：OVER w 按名字取这里的定义。
		Windows map[string]*WindowSpec
	}

	// Join 是一条连接子句。ON 必须是若干「列 = 列」用 AND 串起来（CROSS 没有 ON）。
	Join struct {
		Table string
		Alias string
		Left  bool // LEFT [OUTER] JOIN
		Right bool // RIGHT [OUTER] JOIN
		Full  bool // FULL [OUTER] JOIN
		Cross bool // CROSS JOIN：笛卡尔积，没有 ON
		Sub   Stmt // 连接的是派生表/UNION 时，这里存子查询
		On    Expr
	}

	// UnionStmt 是集合运算：SELECT ... UNION [ALL] SELECT ...，可继续链式书写。
	// Parts 至少两段；All[i] 表示 Parts[i] 与 Parts[i+1] 之间是不是 UNION ALL。
	UnionStmt struct {
		Parts       []Stmt
		All         []bool
		OrderBy     []OrderKey
		Limit       int
		Offset      int
		LimitParam  int
		OffsetParam int
	}

	// CTE 是 WITH 子句里的一条公共表表达式。
	CTE struct {
		Name string
		Cols []string // 可选的列名列表：WITH t(a, b) AS (...)
		Sel  Stmt
	}
	// WithStmt 是 WITH ... 前缀 + 主体语句（SELECT 或集合运算）。
	WithStmt struct {
		Recursive bool
		CTEs      []CTE
		Body      Stmt
	}

	// AlterStmt 是 ALTER TABLE：本子集只支持增删改列与改表名。
	// Action 取值：add_column / drop_column / rename_column / rename_table。
	AlterStmt struct {
		Table    string
		Action   string
		Col      ColDef
		OldName  string
		NewName  string
		IfExists bool
	}

	// SavepointStmt 对应 SAVEPOINT / RELEASE SAVEPOINT / ROLLBACK TO SAVEPOINT。
	// Kind 取值：save / release / rollback。
	SavepointStmt struct {
		Kind string
		Name string
	}
	BeginStmt struct{ Isolation string }
	// SetIsolationStmt 是 `SET TRANSACTION ISOLATION LEVEL ...`：只影响之后开始的事务。
	SetIsolationStmt struct{ Level string }
	CommitStmt       struct{}
	RollbackStmt     struct{}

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

	// 库（database）层：表名用 db.table 限定，裸表名落到会话当前库。
	// 库不是物理对象——它就是表名前缀，所以建库不搬数据、删库只删前缀下的表。
	CreateDBStmt struct {
		Name    string
		IfNotEx bool
	}
	DropDBStmt struct {
		Name     string
		IfExists bool
	}
	ShowDBsStmt struct{}
	UseDBStmt   struct{ Name string }
	// ShowTablesStmt 对应 SHOW TABLES [FROM db]：DB 为空表示会话当前库。
	ShowTablesStmt struct{ DB string }
)

type ColDef struct {
	Name     string
	Type     string // 归一化后的类型名：int / float / text / decimal / date / timestamp / bool / json
	NotNull  bool
	Unique   bool
	Check    string // 列级 CHECK 的原文（表达式序列化后落盘，写入时重新解析求值）
	Default  string // 列级 DEFAULT 的原文；INSERT 缺这一列时按它补值，ALTER ADD COLUMN 时回填存量行
	Ref      string // 列级外键：引用的 "表.列"，空表示没有外键
	OnDelete string // 列级外键的删除动作：restrict（默认）/ cascade / set_null / set_default
	Deferred bool   // 列级外键是否 DEFERRABLE INITIALLY DEFERRED
}

// FKDef 是表级外键（支持多列）。OnDelete 取值 restrict / cascade / set_null / set_default。
type FKDef struct {
	Name     string   `json:"name"`
	Cols     []string `json:"cols"`
	RefTable string   `json:"refTable"`
	RefCols  []string `json:"refCols"`
	OnDelete string   `json:"onDelete,omitempty"`
	Deferred bool     `json:"deferred,omitempty"`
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

func (*CreateTableStmt) stmt()    {}
func (*DropTableStmt) stmt()      {}
func (*CreateIndexStmt) stmt()    {}
func (*InsertStmt) stmt()         {}
func (*UpdateStmt) stmt()         {}
func (*DeleteStmt) stmt()         {}
func (*SelectStmt) stmt()         {}
func (*BeginStmt) stmt()          {}
func (*SetIsolationStmt) stmt()   {}
func (*CommitStmt) stmt()         {}
func (*RollbackStmt) stmt()       {}
func (*SetStmt) stmt()            {}
func (*ShowStmt) stmt()           {}
func (*DescribeStmt) stmt()       {}
func (*NoopStmt) stmt()           {}
func (*AnalyzeStmt) stmt()        {}
func (*ExplainStmt) stmt()        {}
func (*UnionStmt) stmt()          {}
func (*WithStmt) stmt()           {}
func (*AlterStmt) stmt()          {}
func (*SavepointStmt) stmt()      {}
func (*CreateDBStmt) stmt()       {}
func (*DropDBStmt) stmt()         {}
func (*ShowDBsStmt) stmt()        {}
func (*UseDBStmt) stmt()          {}
func (*ShowTablesStmt) stmt()     {}
func (*CreateRoleStmt) stmt()     {}
func (*DropRoleStmt) stmt()       {}
func (*GrantStmt) stmt()          {}
func (*ShowGrantsStmt) stmt()     {}
func (*CreateFulltextStmt) stmt() {}
func (*MatchExpr) expr()          {}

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
	// CastExpr 是 PG 的 x::type 写法。类型名保留原文，求值时再映射成内部类型，
	// 这样 DESCRIBE/EXPLAIN 能原样回显用户写的类型。
	CastExpr struct {
		X    Expr
		Type string
	}
	BinaryExpr struct {
		Op   string // = <> < <= > >= + - * / % AND OR LIKE
		L, R Expr
		// Escape 是 LIKE ... ESCAPE 'c' 里的转义符表达式（仅 like/notlike 有效，nil 表示不转义）。
		// SQL 标准不给默认转义符，所以这里也不默认反斜杠：有没有转义只看用户写没写 ESCAPE。
		Escape Expr
	}
	InExpr struct {
		X    Expr
		List []Expr
		Not  bool

		// 纯文本字面量列表的查找表（惰性建、只建一次）。
		// 全文检索会把 MATCH 改写成「主键 IN (最多 5 万个 id)」，
		// 逐行线性扫列表就是 5 万 × 行数 次比较——5 万行表上实测 31 秒。
		// 只在「列表全是文本字面量」时启用，此时与 cmpValues 的字符串比较等价。
		setOnce sync.Once
		set     map[string]struct{}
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
		Name     string // count / sum / avg / min / max / group_concat / lag / lead，或 Scalar 为真时的内置标量函数
		Arg      Expr   // 第一个参数；COUNT(*) 时为 nil
		Args     []Expr // 全部参数（LAG/LEAD 的 offset、default；GROUP_CONCAT 的分隔符也在这里）
		Star     bool
		Distinct bool // COUNT(DISTINCT x) / SUM(DISTINCT x) / GROUP_CONCAT(DISTINCT x)
		Scalar   bool // 标量函数（version/now/current_schema 等）
		// HasElse：CASE 表达式专用。CASE 在解析期被降成内部函数 __case（Args 是
		// 「条件, 结果, 条件, 结果, ...」两两成对），HasElse 表示 Args 末尾还挂一个 ELSE 分支。
		// 降成函数节点而不是新加 AST 类型，是因为这颗引擎里有二十多处按类型遍历表达式的
		// 代码（列解析、子查询检测、索引选择、危险语句判定）——加新类型要逐个补，
		// 漏一个的表现是「CASE 里的列解析不到」，而按函数节点走，那些遍历天然就能进去。
		HasElse bool
	}
	// SubqueryExpr 是表达式位置上的 (SELECT ...)，标量语义：取一行一列。
	SubqueryExpr struct{ Sel Stmt }
	// ExistsExpr 是 EXISTS (SELECT ...)。
	ExistsExpr struct {
		Sel Stmt
		Not bool
	}
	// BoundInExpr 是已经物化好的 IN (SELECT ...)：Rows 是子查询的结果集。
	// 用节点而不是「拼成一串字面量」的原因：子查询返回几万行时，拼 AST 会把内存打爆。
	BoundInExpr struct {
		X    Expr
		Rows [][]Value
		Not  bool
	}
	// ClosureExpr 是「关联子查询」的运行时载体：内层引用了外层列，只能逐行求值。
	// 解析/改写阶段把关联子查询包成它，eval 时按当前行调用 Fn 拿到值。
	// 之所以做成闭包而不是在执行器里特判，是为了让所有已经支持三值逻辑/IN/BETWEEN 的
	// 求值路径原样复用，不会出现「关联子查询在 HAVING 里就失效」这类漏洞。
	ClosureExpr struct {
		Fn    func(row map[string]Value) (Value, error)
		Text  string     // 原文，供 EXPLAIN 打印
		Outer []*ColExpr // 捕获的外层列：谓词下推与合法性检查必须能看到它们
	}
	// WindowExpr 是 fn(...) OVER (PARTITION BY ... ORDER BY ...)。
	WindowExpr struct {
		Fn   *FuncExpr
		Spec *WindowSpec
	}
	WindowSpec struct {
		Name        string // 命名窗口引用：OVER w
		PartitionBy []string
		OrderBy     []OrderKey
		Frame       *FrameSpec // nil 表示默认帧
	}

	// FrameSpec 是窗口帧定义：ROWS|RANGE BETWEEN start AND end。
	FrameSpec struct {
		Unit  string // rows / range
		Start FrameBound
		End   FrameBound
	}
	// FrameBound 是帧的一个端点。Kind 取值：
	// unbounded_preceding / preceding / current / following / unbounded_following。
	// 偏移量用 float64 存，RANGE 帧允许 1 这种整数，也允许 0.5 这类小数。
	FrameBound struct {
		Kind string
		N    float64
	}
)

func (*LitExpr) expr()      {}
func (*ParamExpr) expr()    {}
func (*ColExpr) expr()      {}
func (*UnaryExpr) expr()    {}
func (*CastExpr) expr()     {}
func (*BinaryExpr) expr()   {}
func (*InExpr) expr()       {}
func (*BetweenExpr) expr()  {}
func (*IsNullExpr) expr()   {}
func (*FuncExpr) expr()     {}
func (*SubqueryExpr) expr() {}
func (*ExistsExpr) expr()   {}
func (*WindowExpr) expr()   {}
func (*ClosureExpr) expr()  {}
func (*BoundInExpr) expr()  {}

// AggName 判断函数名是否是聚合函数，解析阶段用它校验位置是否合法。
func AggName(name string) bool {
	switch name {
	case "count", "sum", "avg", "min", "max", "group_concat":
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

	// 字符串 / 数值：行策略表达式（`lower(status) = 'paid'`）与日常查询都要用到，
	// 都是确定性的纯函数——同样的输入永远同样的结果，写进策略也不会「今天真明天假」。
	"lower":       true,
	"upper":       true,
	"length":      true,
	"char_length": true,
	"trim":        true,
	"ltrim":       true,
	"rtrim":       true,
	"abs":         true,
	"round":       true,
	"coalesce":    true,
	"nullif":      true,
	"concat":      true,
	"substr":      true,
	"substring":   true,
	"replace":     true,
	"left":        true,
	"right":       true,
}

// WindowName 判断函数能否当窗口函数用。窗口聚合只支持这几个，
// 排序类窗口（ROW_NUMBER / RANK / DENSE_RANK）按 PARTITION BY + ORDER BY 编号，
// LAG/LEAD 取分区内前/后第 N 行的值。
func WindowName(name string) bool {
	switch name {
	case "row_number", "rank", "dense_rank", "count", "sum", "avg", "min", "max", "lag", "lead":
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
