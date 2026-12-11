package sqlcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ErrNotFound 由 Store 返回，表示记录不存在（与「引擎出错」区分开）。
var ErrNotFound = errors.New("sqlcore: not found")

// ErrNoTable / ErrNoColumn 是「对象不存在」的带类型错误：协议层据此分别映射
// PG 的 42P01 / 42703 与 MySQL 的 1146 / 1054，不能只看错误文本。
type ErrNoTable struct{ Name string }

func (e *ErrNoTable) Error() string { return fmt.Sprintf("sql: table %q does not exist", e.Name) }

type ErrNoColumn struct{ Name, Table string }

func (e *ErrNoColumn) Error() string {
	return fmt.Sprintf("sql: column %q does not exist on %q", e.Name, e.Table)
}

// Row 是 Store 返回的一行：主键、文档正文、当前版本号。
type Row struct {
	ID  string
	Doc json.RawMessage
	Ts  uint64
}

// Store 是执行器依赖的最小存储面。真实实现见 engineStore（包内），
// 测试用内存实现，避免单测依赖磁盘引擎。
type Store interface {
	Get(table, id string) (Row, error)
	Put(table, id string, doc json.RawMessage, expectTs int64) (uint64, error)
	Del(table, id string, expectTs int64) (uint64, error)
	// ScanPage 按 id 升序翻页；after 为空表示从头。
	ScanPage(table, after string, limit int) (rows []Row, more bool, err error)
	// ByField 走二级索引的等值查询。
	ByField(table, field string, val Value, after string, limit int) (rows []Row, more bool, err error)
	SetSortKeys(table string, fields []string) error
	Reindex(table string) (int, error)
	DeleteAll(table string) (int, error)
	// Batch 原子执行一批写；任一条的前置版本不满足则整批不生效并返回 ErrConflict。
	Batch(table string, ops []WriteOp) (int, error)
}

// maxScanRows 是单条查询允许扫描/收集的行数上限，防止一个大表把内存打满。
const maxScanRows = 200000

// pageSize 是向 Store 翻页时每页的条数。
const pageSize = 512

// catalogTable 存表结构（列、主键、索引声明）。用保留名，用户不能建这个表。
const catalogTable = "__lidb_schema"

// legacyCatalogTable 是更名前的系统表（ARCDB 时期）。旧库升级上来时表结构还在里面，
// 读的时候按原名兜底一次，避免「文件都在、表却一个都看不见」。
const legacyCatalogTable = "__arcdb_schema"

// Schema 是 CREATE TABLE 落盘的元数据。
type Schema struct {
	Table   string     `json:"table"`
	Columns []ColDef   `json:"columns"`
	Primary string     `json:"primary"`
	Indexes [][]string `json:"indexes,omitempty"`
	FKs     []FKDef    `json:"fks,omitempty"`
	// UniqueIdx 记录「唯一」的复合索引列组。复合索引靠派生字段实现，
	// 引擎层不知道它是不是唯一的，所以唯一性由 SQL 层在写入时强制。
	UniqueIdx [][]string         `json:"uniqueIdx,omitempty"`
	RowCount  int64              `json:"rowCount,omitempty"`
	Stats     map[string]ColStat `json:"stats,omitempty"`
}

// ColStat 是 ANALYZE 采到的列级统计，供 EXPLAIN 估算行数、判断索引选择性。
type ColStat struct {
	Distinct int `json:"distinct"`
	Nulls    int `json:"nulls"`
}

// colType 返回列类型；未声明的列按 json 处理（宽松读，严格写）。
// id 永远是可用列：它既可以由 CREATE TABLE 显式声明，也可以是隐式主键。
func (s *Schema) colType(name string) (string, bool) {
	if strings.EqualFold(name, "id") {
		// id 既是隐式主键列，也可能被显式声明成 INT 之类。显式声明过就用声明的类型：
		// 以前这里无条件回 text，导致 INT 主键写入时被 Coerce 成字符串，
		// psycopg2 / node-postgres 这类真驱动拿到的 id 就永远是字符串。
		for _, c := range s.Columns {
			if strings.EqualFold(c.Name, name) {
				return c.Type, true
			}
		}
		return "text", true
	}
	for _, c := range s.Columns {
		if c.Name == name {
			return c.Type, true
		}
	}
	return "", false
}

// DB 是 SQL 入口：一个 DB 对应一个引擎（或分片集合）。
type DB struct {
	store    Store
	identity Identity
}

// New 构造一个 SQL 入口。store 为空会 panic——调用方必须给。
func New(store Store) *DB {
	if store == nil {
		panic("sqlcore: nil store")
	}
	return &DB{store: store}
}

// Result 是一条语句的执行结果。
type Result struct {
	Columns  []string
	Rows     [][]Value
	Tag      string // 形如 SELECT 3 / INSERT 0 1
	Affected int64
}

// Session 承载一个客户端连接的会话状态（当前事务）。
// 没有事务时每条语句各自原子；有事务时写入先缓冲，COMMIT 时一次性提交。
type Session struct {
	db *DB
	tx *txState
	// isolation 是会话默认隔离级别；readTs 非 0 表示本次事务读了「定格快照」
	// （可重复读 / 可串行化），此时所有读都走这个提交序号。
	isolation string
	readTs    uint64
	// ctes 是当前语句里物化好的 CTE（WITH 生效期间非空）。查询时优先于真实表。
	ctes map[string]*cteTable
	// dbname 是会话当前库；空串等同 DefaultDB（表名不带前缀）。USE 与 HTTP 的 db 参数都落在这里。
	dbname string
	// identity 是这条会话的身份（Key 名 + 角色 + 是否 admin），权限判定用。
	identity Identity
	// stop 是当前语句的取消探针（ExecContext 设置，语句结束清空）。
	// 只在读路径的循环里轮询：写路径一旦开始提交就不能原地中断，
	// 否则会留下半截修改——要可中断的批量写，用 BEGIN/COMMIT 包起来。
	stop func() error
}

// SetDB 设置会话当前库（控制台与连接池用来把「选中的库」带进会话）。
func (s *Session) SetDB(name string) {
	if name == DefaultDB {
		name = ""
	}
	s.dbname = name
}

// CurrentDB 返回会话当前库名（默认库返回 "main"）。
func (s *Session) CurrentDB() string {
	if s.dbname == "" {
		return DefaultDB
	}
	return s.dbname
}

func (d *DB) Session() *Session {
	s := &Session{db: d, identity: d.identity}
	// 策略表达式要执行器才能编译（函数、子查询）。编译器绑定到本会话：
	// 子查询因此跑在同一个事务快照、同一份策略之下，不会越权也不会读到别的时间点。
	if ps, ok := d.store.(*PolicyStore); ok {
		ps.setCompiler(s.compilePolicyExpr)
	}
	return s
}

// InTx 报告当前是否在事务里。
func (s *Session) InTx() bool { return s.tx != nil }

// TxStatus 返回 PG 的 ReadyForQuery 需要的状态位：I 空闲 / T 事务中 / E 失败事务。
func (s *Session) TxStatus() byte {
	if s.tx == nil {
		return 'I'
	}
	if s.tx.failed {
		return 'E'
	}
	return 'T'
}

// Abort 把当前事务标记为出错：后续语句一律拒绝、COMMIT 报错、只能 ROLLBACK。
// 用于「语句在进入执行器之前就被拒」的路径（API 层的策略/守卫拒绝）——
// 同一条越权语句走 SQL 层报错时事务会失败，走 API 层拒绝时也必须失败，
// 否则调用方在两种拒绝下拿到的事务状态不同：前者整笔回滚，后者会把已缓冲的写照常提交。
func (s *Session) Abort() {
	if s.tx != nil {
		s.tx.failed = true
	}
}

// ExecContext 是 Exec 的可取消版本。ctx 结束后，读路径的扫描循环会返回 ctx.Err()
// （context.Canceled / DeadlineExceeded），并且不再消费更多行。
//
// 边界说明：取消只在读路径（扫描、连接、过滤、表达式求值）生效；UPDATE/DELETE/INSERT
// 的写循环不轮询取消——写到一半停下会留下部分提交，那比「取消没生效」更危险。
// 写语句的扫描阶段（匹配行）仍然可以被取消，因为那时还没有任何写入。
func (s *Session) ExecContext(ctx context.Context, sql string, args []Value) (*Result, error) {
	if ctx == nil {
		return s.Exec(sql, args)
	}
	s.stop = func() error { return ctx.Err() }
	defer func() { s.stop = nil }()
	return s.Exec(sql, args)
}

// stopErr 在读路径的循环里调用：返回非 nil 表示该语句已被取消。
func (s *Session) stopErr() error {
	if s.stop == nil {
		return nil
	}
	if err := s.stop(); err != nil {
		return err
	}
	return nil
}

// Exec 执行一条 SQL，参数按 $1..$n 或 ? 顺序绑定。
func (s *Session) Exec(sql string, args []Value) (*Result, error) {
	if s.tx != nil && s.tx.failed {
		// 与 PG 一致：事务一旦出错，后续语句一律拒绝，直到 ROLLBACK
		if up := strings.ToUpper(strings.TrimSpace(sql)); !strings.HasPrefix(up, "ROLLBACK") && !strings.HasPrefix(up, "COMMIT") {
			return nil, fmt.Errorf("sql: current transaction is aborted, run ROLLBACK")
		}
	}
	st, err := ParseDB(sql, s.dbname)
	if err != nil {
		if s.tx != nil {
			s.tx.failed = true
		}
		return nil, err
	}
	res, err := s.execStmt(st, args)
	if err != nil {
		if s.tx != nil && !isTxControl(st) {
			s.tx.failed = true
		}
		return nil, err
	}
	return res, nil
}

// noDDLInTx 记录事务内发生的 DDL。行为与 MySQL 的「隐式提交」一致：
// DDL 立即生效、不会随 ROLLBACK 撤销。这是有意的取舍——在 LSM 上把建表/删表也做成
// 可回滚的代价过大，与其做出「能回滚」的假象，不如按 MySQL 的语义来，并在文档里写明。
func (s *Session) noDDLInTx(op string) error {
	if s.tx != nil {
		s.tx.ddlDone = append(s.tx.ddlDone, op)
	}
	return nil
}

func isTxControl(st Stmt) bool {
	switch st.(type) {
	case *BeginStmt, *CommitStmt, *RollbackStmt, *SavepointStmt:
		return true
	}
	return false
}

func (s *Session) execStmt(st Stmt, args []Value) (*Result, error) {
	// LIMIT/OFFSET 允许写参数（分页接口不该把用户输入拼进 SQL）。在分发之前统一换算成
	// 整数，后面所有执行路径（提前截断、索引提示、切片）都不用知道「这可能是参数」。
	if err := resolveLimitParams(st, args); err != nil {
		return nil, err
	}
	// 表级权限在分发之前判：拦在「语句开始执行」这一步，不给半执行留窗口。
	if err := s.authorize(st); err != nil {
		return nil, err
	}
	// 全文检索谓词在执行前一次性解析成主键集合：执行期不碰索引，代价可预期。
	switch x := st.(type) {
	case *SelectStmt:
		if x.Where != nil && len(collectMatches(x.Where)) > 0 {
			if len(x.Joins) > 0 || x.FromSub != nil {
				return nil, fmt.Errorf("sql: MATCH is only supported on a single table (join/subquery not supported yet)")
			}
			w, err := s.rewriteMatches(x.Where, x.Table)
			if err != nil {
				return nil, err
			}
			x.Where = w
		}
	case *UpdateStmt:
		if collectMatches(x.Where) != nil {
			w, err := s.rewriteMatches(x.Where, x.Table)
			if err != nil {
				return nil, err
			}
			x.Where = w
		}
	case *DeleteStmt:
		if collectMatches(x.Where) != nil {
			w, err := s.rewriteMatches(x.Where, x.Table)
			if err != nil {
				return nil, err
			}
			x.Where = w
		}
	}
	switch x := st.(type) {
	case *CreateDBStmt:
		return s.createDatabase(x)
	case *DropDBStmt:
		return s.dropDatabase(x)
	case *ShowDBsStmt:
		return s.listDatabases()
	case *UseDBStmt:
		return s.useDatabase(x)
	case *ShowTablesStmt:
		return s.showTables(x)
	case *CreateFulltextStmt:
		if x.Drop {
			return s.dropFulltext(x)
		}
		return s.createFulltext(x)
	case *CreateRoleStmt:
		return s.createRole(x)
	case *DropRoleStmt:
		return s.dropRole(x)
	case *GrantStmt:
		return s.grantPrivs(x)
	case *ShowGrantsStmt:
		return s.listGrants(x.Role)
	case *BeginStmt:
		if s.tx != nil {
			// 与 PG 一致：已经在事务里再发 BEGIN 只给警告，不报错（客户端会自己包 BEGIN）
			return &Result{Tag: "BEGIN"}, nil
		}
		if err := s.beginTx(x.Isolation); err != nil {
			return nil, err
		}
		return &Result{Tag: "BEGIN"}, nil
	case *SetIsolationStmt:
		level, err := normalizeIsolation(x.Level)
		if err != nil {
			return nil, err
		}
		if s.tx != nil {
			return nil, fmt.Errorf("sql: SET TRANSACTION must be issued before the first statement of a transaction")
		}
		s.isolation = level
		return &Result{Tag: "SET"}, nil
	case *CommitStmt:
		if s.tx == nil {
			return &Result{Tag: "COMMIT"}, nil // PG 里 COMMIT 无事务也只回 warning
		}
		s.readTs = 0
		if s.tx.failed {
			s.tx = nil
			return nil, fmt.Errorf("sql: transaction is aborted, run ROLLBACK")
		}
		err := s.commit()
		s.tx = nil
		if err != nil {
			return nil, err
		}
		return &Result{Tag: "COMMIT"}, nil
	case *RollbackStmt:
		s.tx = nil
		s.readTs = 0
		return &Result{Tag: "ROLLBACK"}, nil
	case *CreateTableStmt:
		if err := s.noDDLInTx("CREATE TABLE"); err != nil {
			return nil, err
		}
		return s.createTable(x)
	case *DropTableStmt:
		if err := s.noDDLInTx("DROP TABLE"); err != nil {
			return nil, err
		}
		return s.dropTable(x)
	case *CreateIndexStmt:
		if err := s.noDDLInTx("CREATE INDEX"); err != nil {
			return nil, err
		}
		return s.createIndex(x)
	case *InsertStmt:
		return s.insert(x, args)
	case *UpdateStmt:
		return s.update(x, args)
	case *DeleteStmt:
		return s.delete(x, args)
	case *SelectStmt:
		return s.selectRows(x, args)
	case *UnionStmt:
		return s.execUnion(x, args)
	case *WithStmt:
		return s.execWith(x, args)
	case *AlterStmt:
		if err := s.noDDLInTx("ALTER TABLE"); err != nil {
			return nil, err
		}
		return s.alterTable(x)
	case *SavepointStmt:
		return s.doSavepoint(x)
	case *SetStmt:
		return &Result{Tag: "SET"}, nil
	case *ShowStmt:
		if strings.EqualFold(x.Name, "tables") {
			return s.listTables()
		}
		return &Result{Columns: []string{strings.ToLower(x.Name)}, Rows: [][]Value{{showValue(x.Name)}}, Tag: "SHOW"}, nil
	case *DescribeStmt:
		return s.describeTable(x.Table)
	case *AnalyzeStmt:
		return s.analyze(x)
	case *ExplainStmt:
		return s.explain(x, args)
	case *NoopStmt:
		return &Result{Tag: x.Tag}, nil
	}
	return nil, fmt.Errorf("sql: unsupported statement")
}

// showValue 回答客户端常问的几个会话参数。答不上来的返回空值，
// 不编造一个看起来像 PM 的字符串。
func showValue(name string) Value {
	switch strings.ToLower(name) {
	case "server_version":
		return TextVal("15.0 (lidb)")
	case "server_encoding", "client_encoding":
		return TextVal("UTF8")
	case "standard_conforming_strings", "integer_datetimes":
		return TextVal("on")
	case "timezone", "time zone":
		return TextVal("UTC")
	case "search_path":
		return TextVal("public")
	case "transaction_isolation":
		return TextVal("read committed")
	}
	return NullVal()
}

// ---------- schema ----------

func (s *Session) loadSchema(table string) (*Schema, error) {
	if t := s.cte(table); t != nil {
		return t.sc, nil
	}
	row, err := s.db.store.Get(catalogTable, table)
	if err == ErrNotFound {
		// 兼容更名前的系统表：读到就顺手按新名字写回，下次不必再回退
		row, err = s.db.store.Get(legacyCatalogTable, table)
		if err == nil {
			_, _ = s.db.store.Put(catalogTable, table, row.Doc, -1)
		}
	}
	if err == ErrNotFound {
		return nil, &ErrNoTable{Name: table}
	}
	if err != nil {
		return nil, err
	}
	var sc Schema
	if err := json.Unmarshal(row.Doc, &sc); err != nil {
		return nil, fmt.Errorf("sql: corrupt schema for %q: %v", table, err)
	}
	return &sc, nil
}

// Columns 是 DB 级的列名查询：给「不属于某个具体会话」的调用方用（列级权限校验）。
// 只读 catalog，不碰事务状态，所以每次开一个临时会话即可。
func (d *DB) Columns(table string) ([]string, bool) { return d.Session().Columns(table) }

// Columns 返回一张表的列名（小写，按声明顺序）。第二个返回值表示表是否存在。
// 给上层（列级权限）做「这一列属于哪张表」的解析用——没有 schema 就只能回退保守判定。
func (s *Session) Columns(table string) ([]string, bool) {
	sc, err := s.loadSchema(strings.ToLower(strings.TrimSpace(table)))
	if err != nil || sc == nil {
		return nil, false
	}
	out := make([]string, 0, len(sc.Columns))
	for _, c := range sc.Columns {
		out = append(out, strings.ToLower(c.Name))
	}
	return out, true
}

func (s *Session) saveSchema(sc *Schema) error {
	b, err := json.Marshal(sc)
	if err != nil {
		return err
	}
	_, err = s.db.store.Put(catalogTable, sc.Table, b, -1)
	return err
}

func (s *Session) createTable(x *CreateTableStmt) (*Result, error) {
	if err := checkQualifiedName(x.Name); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, c := range x.Cols {
		if err := checkTableName(c.Name); err != nil {
			return nil, fmt.Errorf("sql: bad column %q", c.Name)
		}
		if seen[c.Name] {
			return nil, fmt.Errorf("sql: duplicate column %q", c.Name)
		}
		seen[c.Name] = true
	}
	if !seen[x.Primary] {
		return nil, fmt.Errorf("sql: primary key %q is not a declared column", x.Primary)
	}
	_, err := s.db.store.Get(catalogTable, x.Name)
	if err == nil {
		if x.IfNotExists {
			// 幂等：结构一点不动，只回一个空结果，方便服务启动时反复执行
			return &Result{Tag: "CREATE TABLE"}, nil
		}
		return nil, fmt.Errorf("sql: table %q already exists", x.Name)
	}
	if err != ErrNotFound {
		return nil, err
	}
	sc := &Schema{Table: x.Name, Columns: x.Cols, Primary: x.Primary, FKs: x.FKs}
	// 列级 UNIQUE 靠二级索引落实：不建索引就没法在不全表扫的情况下判重。
	for _, c := range x.Cols {
		if !c.Unique || strings.EqualFold(c.Name, sc.Primary) {
			continue
		}
		if err := s.db.store.SetSortKeys(x.Name, []string{c.Name}); err != nil {
			return nil, err
		}
		if _, err := s.db.store.Reindex(x.Name); err != nil {
			return nil, err
		}
		sc.Indexes = append(sc.Indexes, []string{c.Name})
	}
	if err := s.validateForeignTargets(sc); err != nil {
		return nil, err
	}
	if err := s.saveSchema(sc); err != nil {
		return nil, err
	}
	return &Result{Tag: "CREATE TABLE"}, nil
}

func (s *Session) dropTable(x *DropTableStmt) (*Result, error) {
	_, err := s.db.store.Get(catalogTable, x.Name)
	if err == ErrNotFound {
		if x.IfExists {
			return &Result{Tag: "DROP TABLE"}, nil
		}
		return nil, &ErrNoTable{Name: x.Name}
	}
	if err != nil {
		return nil, err
	}
	n, err := s.db.store.DeleteAll(x.Name)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.store.Del(catalogTable, x.Name, -1); err != nil && err != ErrNotFound {
		return nil, err
	}
	return &Result{Tag: "DROP TABLE", Affected: int64(n)}, nil
}

func (s *Session) createIndex(x *CreateIndexStmt) (*Result, error) {
	sc, err := s.loadSchema(x.Table)
	if err != nil {
		return nil, err
	}
	for _, c := range x.Cols {
		if _, ok := sc.colType(c); !ok {
			return nil, &ErrNoColumn{Name: c, Table: x.Table}
		}
	}
	// 多列（复合）索引：文档里加派生字段，靠引擎的单字段索引点查
	if len(x.Cols) > 1 {
		return s.createCompositeIndex(x, sc)
	}
	if err := s.db.store.SetSortKeys(x.Table, x.Cols); err != nil {
		return nil, err
	}
	n, err := s.db.store.Reindex(x.Table)
	if err != nil {
		return nil, err
	}
	sc.Indexes = append(sc.Indexes, x.Cols)
	if x.Unique {
		// 单列 UNIQUE：把列标记成唯一，写入时由 validateConstraints 强制
		for i := range sc.Columns {
			if strings.EqualFold(sc.Columns[i].Name, x.Cols[0]) {
				sc.Columns[i].Unique = true
			}
		}
		if err := s.checkUniqueExisting(sc, x.Cols); err != nil {
			return nil, err
		}
	}
	if err := s.saveSchema(sc); err != nil {
		return nil, err
	}
	return &Result{Tag: fmt.Sprintf("CREATE INDEX %d", n), Affected: int64(n)}, nil
}

// checkQualifiedName 校验「库.表」全名：库与表各自按表名规则验，点只作分隔符。
// 表名本身不再允许点——否则 db.table.column 这类三段落名字拆不回来。
func checkQualifiedName(n string) error {
	db, tbl := SplitTable(n)
	if db != DefaultDB {
		if err := checkTableName(db); err != nil {
			return fmt.Errorf("sql: bad database name %q", db)
		}
	}
	return checkTableName(tbl)
}

func checkTableName(n string) error {
	if n == "" || len(n) > 64 {
		return fmt.Errorf("sql: invalid name %q", n)
	}
	lower := strings.ToLower(n)
	if strings.HasPrefix(lower, "__lidb") || strings.HasPrefix(lower, "__arcdb") {
		return fmt.Errorf("sql: name %q is reserved", n)
	}
	for _, r := range n {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '$':
			continue
		}
		return fmt.Errorf("sql: invalid character %q in name %q", r, n)
	}
	return nil
}

// ---------- DML ----------

func (s *Session) insert(x *InsertStmt, args []Value) (*Result, error) {
	if err := s.noWriteCTE(x.Table); err != nil {
		return nil, err
	}
	sc, err := s.loadSchema(x.Table)
	if err != nil {
		return nil, err
	}
	// INSERT ... SELECT：先把查询跑完，结果转成常量行，再走下面同一条插入路径
	if x.Sel != nil {
		res, err := s.runQuery(x.Sel, args)
		if err != nil {
			return nil, err
		}
		for _, r := range res.Rows {
			ex := make([]Expr, len(r))
			for i, v := range r {
				ex[i] = &LitExpr{V: v}
			}
			x.Rows = append(x.Rows, ex)
		}
	}
	cols := x.Cols
	if len(cols) == 0 {
		for _, c := range sc.Columns {
			cols = append(cols, c.Name)
		}
	}
	for _, c := range cols {
		if _, ok := sc.colType(c); !ok {
			return nil, &ErrNoColumn{Name: c, Table: x.Table}
		}
	}
	if x.OnConflict != nil {
		return s.insertUpsert(x, sc, cols, args)
	}

	// 事务内保持逐行写入：同一语句里后面的行必须能看到前面的行（自引用插入、
	// 以及「同一事务里重复插同一条要当场报错」都依赖 overlay 里已有的写）。
	if s.tx != nil {
		var affected int64
		for _, exprs := range x.Rows {
			id, doc, err := s.buildInsertRow(x, sc, cols, exprs, args)
			if err != nil {
				return nil, err
			}
			if _, err := s.write(x.Table, id, doc, 0); err != nil {
				if errors.Is(err, ErrConflict) {
					return nil, fmt.Errorf("sql: duplicate key value violates unique constraint %q", sc.Primary)
				}
				return nil, err
			}
			affected++
		}
		return &Result{Tag: fmt.Sprintf("INSERT 0 %d", affected), Affected: affected}, nil
	}

	// 全部行先算好、校验完，再一次批量提交。
	//
	// 为什么不是逐行 s.write：非事务下每行都是一次独立提交，半同步时每行等一次
	// 「提交→从库应用→确认」往返，实测一条 100 行的 INSERT 只有 20 行/秒（异步
	// 1212 行/秒）。合成一批后一次提交、一次 ack，回到千行/秒量级。
	// 顺带把语义改对了：一条 INSERT 要么整条生效、要么整条不生效，不会写一半。
	ops := make([]WriteOp, 0, len(x.Rows))
	seen := make(map[string]struct{}, len(x.Rows))
	for _, exprs := range x.Rows {
		id, doc, err := s.buildInsertRow(x, sc, cols, exprs, args)
		if err != nil {
			return nil, err
		}
		// 同一批里两行同主键：引擎的批内冲突检查看不到（它们还没落盘），必须自己拦。
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("sql: duplicate key value violates unique constraint %q", sc.Primary)
		}
		seen[id] = struct{}{}
		ops = append(ops, WriteOp{ID: id, Doc: doc, ExpectTs: 0}) // 0 = 必须不存在
	}
	if len(ops) == 1 {
		if _, err := s.write(x.Table, ops[0].ID, ops[0].Doc, 0); err != nil {
			if errors.Is(err, ErrConflict) {
				return nil, fmt.Errorf("sql: duplicate key value violates unique constraint %q", sc.Primary)
			}
			return nil, err
		}
		return &Result{Tag: "INSERT 0 1", Affected: 1}, nil
	}
	return s.insertBatch(x.Table, sc, ops)
}

// insertUpsert 执行 INSERT ... ON CONFLICT DO NOTHING / DO UPDATE。
//
// 语义与 PG 对齐（本引擎能表达的部分）：
//   - DO NOTHING：命中冲突就跳过，不计入 affected；
//   - DO UPDATE：在「已存在那一行」的基础上按 SET 改，SET 里的列引用指向旧行；
//     冲突目标只支持主键（多列唯一索引冲突要按索引反查，暂不支持，直接报错而不是猜）。
//
// 一行一个写操作（不做批提交）：UPSERT 的每一行都依赖「刚写入的行读得到」，
// 同一语句里接连两行撞同一个主键时，第二行必须看到第一行的结果。
func (s *Session) insertUpsert(x *InsertStmt, sc *Schema, cols []string, args []Value) (*Result, error) {
	cc := x.OnConflict
	if len(cc.Cols) > 0 {
		if len(cc.Cols) != 1 || !strings.EqualFold(cc.Cols[0], sc.Primary) {
			return nil, fmt.Errorf("sql: ON CONFLICT target must be the primary key %q (conflict on other unique indexes is not supported yet)", sc.Primary)
		}
	}
	for _, a := range cc.Sets {
		if _, ok := sc.colType(a.Col); !ok {
			return nil, &ErrNoColumn{Name: a.Col, Table: x.Table}
		}
	}
	var written, skipped int64
	for _, exprs := range x.Rows {
		vals, err := s.insertValues(sc, cols, exprs, args)
		if err != nil {
			return nil, err
		}
		id, doc, err := s.buildRow(sc, vals)
		if err != nil {
			return nil, err
		}
		existing, gerr := s.get(x.Table, id)
		switch {
		case errors.Is(gerr, ErrNotFound):
			if err := s.validateConstraints(sc, vals, ""); err != nil {
				return nil, err
			}
			if err := s.checkForeignKeys(sc, vals); err != nil {
				return nil, err
			}
			if _, err := s.write(x.Table, id, doc, 0); err != nil {
				return nil, err
			}
			written++
		case gerr != nil:
			return nil, gerr
		default: // 已存在
			if cc.Do == "nothing" {
				skipped++
				continue
			}
			cur := sc.typedVals(existing.Doc)
			for _, a := range cc.Sets {
				v, err := eval(a.Expr, cur, args)
				if err != nil {
					return nil, err
				}
				cv, err := Coerce(v, mustType(sc, a.Col))
				if err != nil {
					return nil, fmt.Errorf("sql: column %q: %v", a.Col, err)
				}
				cur[a.Col] = cv
			}
			if cc.Where != nil {
				t, known, err := evalBool(cc.Where, cur, args)
				if err != nil {
					return nil, err
				}
				if !known || !t {
					skipped++
					continue
				}
			}
			if err := s.validateConstraints(sc, cur, id); err != nil {
				return nil, err
			}
			if err := s.checkForeignKeys(sc, cur); err != nil {
				return nil, err
			}
			if err := s.applyDefaults(sc, cur, args); err != nil {
				return nil, err
			}
			_, newDoc, err := s.buildRow(sc, cur)
			if err != nil {
				return nil, err
			}
			if _, err := s.write(x.Table, id, newDoc, int64(existing.Ts)); err != nil {
				return nil, err
			}
			written++
		}
	}
	return &Result{Tag: fmt.Sprintf("INSERT 0 %d", written), Affected: written}, nil
}

// paramInt 把一个参数取成非负整数（LIMIT/OFFSET 用）。
func paramInt(args []Value, n int, what string) (int, error) {
	if n <= 0 || n > len(args) {
		return 0, fmt.Errorf("sql: missing value for parameter $%d (%s)", n, what)
	}
	v := args[n-1]
	if v.IsNull() {
		return 0, fmt.Errorf("sql: %s must not be NULL", what)
	}
	if v.K != KInt || v.I < 0 {
		return 0, fmt.Errorf("sql: %s must be a non-negative integer, got %s", what, v.Text())
	}
	return int(v.I), nil
}

// resolveLimitParams 把语句树里 LIMIT $n / OFFSET $n 解析成具体整数。
func resolveLimitParams(st Stmt, args []Value) error {
	switch x := st.(type) {
	case *SelectStmt:
		if x.LimitParam > 0 {
			n, err := paramInt(args, x.LimitParam, "LIMIT")
			if err != nil {
				return err
			}
			x.Limit, x.LimitParam = n, 0
		}
		if x.OffsetParam > 0 {
			n, err := paramInt(args, x.OffsetParam, "OFFSET")
			if err != nil {
				return err
			}
			x.Offset, x.OffsetParam = n, 0
		}
		if x.FromSub != nil {
			if err := resolveLimitParams(x.FromSub, args); err != nil {
				return err
			}
		}
		for _, j := range x.Joins {
			if j.Sub != nil {
				if err := resolveLimitParams(j.Sub, args); err != nil {
					return err
				}
			}
		}
	case *UnionStmt:
		for _, part := range x.Parts {
			if err := resolveLimitParams(part, args); err != nil {
				return err
			}
		}
		if x.LimitParam > 0 {
			n, err := paramInt(args, x.LimitParam, "LIMIT")
			if err != nil {
				return err
			}
			x.Limit, x.LimitParam = n, 0
		}
		if x.OffsetParam > 0 {
			n, err := paramInt(args, x.OffsetParam, "OFFSET")
			if err != nil {
				return err
			}
			x.Offset, x.OffsetParam = n, 0
		}
	case *WithStmt:
		for _, c := range x.CTEs {
			if err := resolveLimitParams(c.Sel, args); err != nil {
				return err
			}
		}
		if x.Body != nil {
			return resolveLimitParams(x.Body, args)
		}
	case *ExplainStmt:
		return resolveLimitParams(x.Inner, args)
	case *InsertStmt:
		if x.Sel != nil {
			return resolveLimitParams(x.Sel, args)
		}
	}
	return nil
}

// insertChunk 是引擎单批的上限（engine.MaxBatchOps）。超过就分批发，并在错误里
// 如实报告「已经提交了多少行」——分批之间不原子，不能让调用方以为整条语句回滚了。
const insertChunk = 1000

// insertBatch 一次提交多行；单条语句超过 insertChunk 时按批切分。
func (s *Session) insertBatch(table string, sc *Schema, ops []WriteOp) (*Result, error) {
	var affected int64
	for i := 0; i < len(ops); i += insertChunk {
		end := i + insertChunk
		if end > len(ops) {
			end = len(ops)
		}
		n, err := s.db.store.Batch(table, ops[i:end])
		if err != nil {
			if errors.Is(err, ErrConflict) {
				return nil, fmt.Errorf("sql: duplicate key value violates unique constraint %q"+
					" (this statement is split into batches of %d rows; %d row(s) before the failing batch are already committed)",
					sc.Primary, insertChunk, affected)
			}
			return nil, err
		}
		affected += int64(n)
	}
	if cols, err := s.ftsColumns(table); err == nil && len(cols) > 0 {
		for _, op := range ops {
			if op.Del || op.Doc == nil {
				continue
			}
			if err := s.ftsSync(table, sc, op.ID, nil, op.Doc); err != nil {
				return &Result{Tag: fmt.Sprintf("INSERT 0 %d", affected), Affected: affected},
					fmt.Errorf("sql: rows written but fulltext index update failed (%v); rerun CREATE FULLTEXT INDEX to repair", err)
			}
		}
	}
	return &Result{Tag: fmt.Sprintf("INSERT 0 %d", affected), Affected: affected}, nil
}

// buildInsertRow 把一行 VALUES 变成 (主键, 文档)，并跑完那条行要过的所有校验：
// 列值/DEFAULT、类型、NOT NULL/UNIQUE/CHECK、外键、以及「主键是否已存在」。
// insertValues 把一条 VALUES 行算成「列 -> 值」，补 DEFAULT，但不落盘也不查重。
// INSERT 与 UPSERT 共用这一段：两者的区别只在「主键已存在时怎么办」。
func (s *Session) insertValues(sc *Schema, cols []string, exprs []Expr, args []Value) (map[string]Value, error) {
	if len(exprs) != len(cols) {
		return nil, fmt.Errorf("sql: INSERT has %d columns but %d values", len(cols), len(exprs))
	}
	vals := make(map[string]Value, len(cols))
	for i, e := range exprs {
		v, err := eval(e, nil, args)
		if err != nil {
			return nil, err
		}
		cv, err := Coerce(v, mustType(sc, cols[i]))
		if err != nil {
			return nil, fmt.Errorf("sql: column %q: %v", cols[i], err)
		}
		vals[cols[i]] = cv
	}
	// 没写的列如果有 DEFAULT，就按默认值补上（不是留 NULL）
	if err := s.applyDefaults(sc, vals, args); err != nil {
		return nil, err
	}
	return vals, nil
}

func (s *Session) buildInsertRow(x *InsertStmt, sc *Schema, cols []string, exprs []Expr, args []Value) (string, json.RawMessage, error) {
	vals, err := s.insertValues(sc, cols, exprs, args)
	if err != nil {
		return "", nil, err
	}
	id, doc, err := s.buildRow(sc, vals)
	if err != nil {
		return "", nil, err
	}
	if err := s.validateConstraints(sc, vals, ""); err != nil {
		return "", nil, err
	}
	if err := s.checkForeignKeys(sc, vals); err != nil {
		return "", nil, err
	}
	// 先在会话视图里查一次：事务内重复插入同一条也必须当场报错，
	// 不能等到 COMMIT 靠引擎的前置条件才发现。
	if _, err := s.get(x.Table, id); err == nil {
		return "", nil, fmt.Errorf("sql: duplicate key value violates unique constraint %q", sc.Primary)
	} else if !errors.Is(err, ErrNotFound) {
		return "", nil, err
	}
	return id, doc, nil
}

// applyDefaults 给 INSERT 里没出现的列补 DEFAULT 值；显式写入的列（哪怕写 NULL）不动。
func (s *Session) applyDefaults(sc *Schema, vals map[string]Value, args []Value) error {
	for _, cd := range sc.Columns {
		if cd.Default == "" {
			continue
		}
		if _, ok := vals[cd.Name]; ok {
			continue
		}
		de, err := ParseExpr(cd.Default)
		if err != nil {
			return fmt.Errorf("sql: bad DEFAULT on column %q: %v", cd.Name, err)
		}
		v, err := eval(de, nil, args)
		if err != nil {
			return fmt.Errorf("sql: evaluating DEFAULT on column %q: %v", cd.Name, err)
		}
		cv, err := Coerce(v, cd.Type)
		if err != nil {
			return fmt.Errorf("sql: DEFAULT on column %q: %v", cd.Name, err)
		}
		vals[cd.Name] = cv
	}
	return nil
}

func mustType(sc *Schema, col string) string {
	t, ok := sc.colType(col)
	if !ok {
		return "json"
	}
	return t
}

// buildRow 把列值拼成文档，并算出主键字符串。主键列同时保留在文档里，方便 SELECT 回来。
func (s *Session) buildRow(sc *Schema, vals map[string]Value) (string, json.RawMessage, error) {
	obj := make(map[string]json.RawMessage, len(vals))
	for k, v := range vals {
		obj[k] = v.JSON()
	}
	pk := vals[sc.Primary]
	if pk.IsNull() {
		return "", nil, fmt.Errorf("sql: primary key %q must not be null", sc.Primary)
	}
	if err := addCompositeFields(sc, vals, obj); err != nil {
		return "", nil, err
	}
	id := pk.Text()
	// 主键列本身不叫 id 时，冗余补一列便于按主键取回；主键列就叫 id 时保留它的真实
	// 类型（int 别退化成字符串），否则 SELECT id 出来的值客户端按字符串处理，
	// 真驱动（psycopg2 之类）拿到的就不是 int。fk.go / join.go / window.go 里同样
	// 是「缺失才注入」，这里以前漏了这个判断。
	if _, ok := obj["id"]; !ok {
		obj["id"] = TextVal(id).JSON()
	}
	doc, err := json.Marshal(obj)
	if err != nil {
		return "", nil, err
	}
	return id, doc, nil
}

// withRowID 把主键塞进行值表：全文检索改写后要按 __lidb_id 过滤，
// 而这层过滤发生在「已经有行」之后，所以 id 必须在求值环境里可见。
// rowIDCol 是求值环境里「行 ID」这个伪列的名字。引擎的翻页接口返回 Row.ID，
// SQL 层的列里并没有 id 之外的叫法，所以 SELECT 侧按它过滤。
const rowIDCol = "__lidb_id"

func withRowID(vals map[string]Value, id string) map[string]Value {
	if vals == nil {
		vals = map[string]Value{}
	}
	vals[rowIDCol] = TextVal(id)
	return vals
}

func (s *Session) update(x *UpdateStmt, args []Value) (*Result, error) {
	if err := s.noWriteCTE(x.Table); err != nil {
		return nil, err
	}
	sc, err := s.loadSchema(x.Table)
	if err != nil {
		return nil, err
	}
	if x.Where == nil {
		return nil, fmt.Errorf("sql: UPDATE without WHERE is refused; add a condition or use DROP TABLE")
	}
	// UPDATE/DELETE 的 WHERE 里也可能带子查询，跟 SELECT 走同一套改写
	if hasSubquery(x.Where) {
		w, err := s.rewriteSubqueries(x.Where, args)
		if err != nil {
			return nil, err
		}
		x.Where = w
	}
	for _, a := range x.Sets {
		if _, ok := sc.colType(a.Col); !ok {
			return nil, &ErrNoColumn{Name: a.Col, Table: x.Table}
		}
	}
	rows, err := s.match(x.Table, sc, x.Where, args, 0)
	if err != nil {
		return nil, err
	}
	var affected int64
	for _, r := range rows {
		vals := sc.typedVals(r.Doc)
		for _, a := range x.Sets {
			v, err := eval(a.Expr, vals, args)
			if err != nil {
				return nil, err
			}
			cv, err := Coerce(v, mustType(sc, a.Col))
			if err != nil {
				return nil, fmt.Errorf("sql: column %q: %v", a.Col, err)
			}
			vals[a.Col] = cv
		}
		if err := s.validateConstraints(sc, vals, r.ID); err != nil {
			return nil, err
		}
		if err := s.checkForeignKeys(sc, vals); err != nil {
			return nil, err
		}
		// 改到被引用的键：按外键动作同步子表（RESTRICT 拒绝 / CASCADE 跟随 / SET NULL 置空）
		if err := s.propagateUpdate(sc, r, vals, 0); err != nil {
			return nil, err
		}
		// 没写的列如果有 DEFAULT，就按默认值补上（不是留 NULL）
		if err := s.applyDefaults(sc, vals, args); err != nil {
			return nil, err
		}
		id, doc, err := s.buildRow(sc, vals)
		if err != nil {
			return nil, err
		}
		expect, err := s.casTs(x.Table, r)
		if err != nil {
			return nil, err
		}
		if id != r.ID {
			// 改主键 = 换一条记录：先写新的，再删旧的，避免中途丢数据
			if _, err := s.write(x.Table, id, doc, 0); err != nil {
				return nil, err
			}
			if _, err := s.write(x.Table, r.ID, nil, expect); err != nil {
				return nil, err
			}
		} else if _, err := s.write(x.Table, r.ID, doc, expect); err != nil {
			if errors.Is(err, ErrConflict) {
				return nil, fmt.Errorf("sql: concurrent update on %q, retry the statement", r.ID)
			}
			return nil, err
		}
		affected++
	}
	return &Result{Tag: fmt.Sprintf("UPDATE %d", affected), Affected: affected}, nil
}

func (s *Session) delete(x *DeleteStmt, args []Value) (*Result, error) {
	if err := s.noWriteCTE(x.Table); err != nil {
		return nil, err
	}
	sc, err := s.loadSchema(x.Table)
	if err != nil {
		return nil, err
	}
	if x.Where == nil {
		return nil, fmt.Errorf("sql: DELETE without WHERE is refused; use DROP TABLE to remove all rows")
	}
	if hasSubquery(x.Where) {
		w, err := s.rewriteSubqueries(x.Where, args)
		if err != nil {
			return nil, err
		}
		x.Where = w
	}
	rows, err := s.match(x.Table, sc, x.Where, args, 0)
	if err != nil {
		return nil, err
	}
	var affected int64
	for _, r := range rows {
		n, err := s.deleteWithActions(sc, r, 0)
		if err != nil {
			return nil, err
		}
		affected += int64(n)
	}
	return &Result{Tag: fmt.Sprintf("DELETE %d", affected), Affected: affected}, nil
}

// ---------- SELECT ----------

func (s *Session) selectRows(x *SelectStmt, args []Value) (*Result, error) {
	// 子查询先物化成值（或关联闭包），再走正常路径；EXPLAIN 不会走到这里，不受影响。
	if hasSubquery(x.Where) || anyItemHasSubquery(x.Items) {
		prepared, err := s.prepareSelect(x, args)
		if err != nil {
			return nil, err
		}
		x = prepared
	}
	if x.Table == "" {
		// 无 FROM：一行空行，只允许常量、标量函数与标量子查询
		return selectConstants(x.Items, args)
	}
	// 有 JOIN 或派生表走连接执行器（索引探测/哈希连接 + 分阶段谓词下推）
	if len(x.Joins) > 0 || x.FromSub != nil {
		return s.selectJoin(x, args)
	}
	if err := checkSingleTableQuals(x); err != nil {
		return nil, err
	}
	sc, err := s.loadSchema(x.Table)
	if err != nil {
		return nil, err
	}
	// 列名解析：SELECT 里出现的列必须存在（聚合参数除外由 eval 处理）
	for _, it := range x.Items {
		if it.Star {
			continue
		}
		for _, c := range exprCols(it.Expr) {
			if _, ok := sc.colType(c); !ok {
				return nil, &ErrNoColumn{Name: c, Table: x.Table}
			}
		}
	}
	// GROUP BY / ORDER BY 里允许写 t.col：单表查询里把它规范化成裸列名，
	// 但要确认限定名确实是这张表（写成别的表名必须报错，不能悄悄当成裸列）。
	normQual := func(name string) (string, error) {
		qual, col := splitQual(name)
		if qual != "" && !strings.EqualFold(qual, x.Table) && !(x.Alias != "" && strings.EqualFold(qual, x.Alias)) {
			return "", fmt.Errorf("sql: missing FROM-clause entry for table %q", qual)
		}
		return col, nil
	}
	for i, g := range x.GroupBy {
		col, err := normQual(g)
		if err != nil {
			return nil, err
		}
		if _, ok := sc.colType(col); !ok {
			return nil, &ErrNoColumn{Name: col, Table: x.Table}
		}
		x.GroupBy[i] = col
	}
	needAll := x.GroupBy != nil || hasAggInList(x.Items) || x.Distinct
	for i := range x.OrderBy {
		o := &x.OrderBy[i]
		col, err := normQual(o.Col)
		if err != nil {
			return nil, err
		}
		if _, ok := sc.colType(col); ok {
			o.Col = col
			continue
		}
		// 聚合查询里 ORDER BY 可以引用 SELECT 的别名（ORDER BY n DESC）
		if needAll && aliasExists(x.Items, o.Col) {
			continue
		}
		if aliasExists(x.Items, col) {
			o.Col = col
			continue
		}
		return nil, &ErrNoColumn{Name: col, Table: x.Table}
	}
	// COUNT(*) 快路径：没有条件、没有分组时直接让引擎数行，不拉文档
	if n, ok, err := s.fastCount(x); ok {
		if err != nil {
			return nil, err
		}
		name := "count"
		if x.Items[0].Alias != "" {
			name = x.Items[0].Alias
		}
		return &Result{Columns: []string{name}, Rows: [][]Value{{IntVal(n)}}, Tag: "SELECT 1", Affected: 1}, nil
	}

	// 主键前缀/下界列表：这是「最新 N 条」「某用户下的 N 条」这类列表页的形态。
	// 引擎的 ListPage 本来就支持 idPrefix（REST 游标列表在用），SQL 层此前没接上，
	// 于是 `WHERE id LIKE 'p:%' ORDER BY id LIMIT 20` 退化成全表扫 + 排序（12 万行 419ms）。
	// 命中时直接按前缀取 limit 条，复杂度 O(log n + N)；不命中就走原路径，语义不变。
	var rows []Row
	fastList := false
	if !needAll {
		if r, ok, err := s.pkPrefixList(x, sc, args); ok {
			if err != nil {
				return nil, err
			}
			rows, fastList = r, true
		}
	}
	if !fastList {
		// LIMIT 早停：没有聚合/分组/去重、没有 ORDER BY、没有窗口函数时，只要凑够
		// OFFSET+LIMIT 行就能停。全文检索命中 1.3 万条、只要前 20 行时，
		// 「取够就停」把 1.3 万次主键点查降到 20 次。
		hint := 0
		if !needAll && len(x.OrderBy) == 0 && x.Limit > 0 && len(windowInList(x.Items)) == 0 {
			hint = x.Offset + x.Limit
		}
		var err error
		rows, err = s.match(x.Table, sc, x.Where, args, hint)
		if err != nil {
			return nil, err
		}
	}

	// 窗口函数：在 WHERE 之后、ORDER BY / LIMIT 之前作用在整个结果集上
	if wins := windowInList(x.Items); len(wins) > 0 {
		if needAll {
			return nil, fmt.Errorf("sql: window functions cannot be combined with GROUP BY or aggregate functions")
		}
		return s.selectRowsWindowed(sc, x, rows, wins, args)
	}

	// 聚合 / GROUP BY
	if needAll {
		return aggregateResult(sc, x, rows)
	}

	// ORDER BY：单键且无 WHERE 过滤时直接走排序索引，避免全表排序
	if !fastList {
		sortRowsTyped(rows, x.OrderBy, sc)

		// OFFSET / LIMIT
		rows = sliceRows(rows, x.Offset, x.Limit)
	}

	res := &Result{Columns: selectColumns(sc, x.Items)}
	for _, r := range rows {
		vals := sc.typedVals(r.Doc)
		out := make([]Value, 0, len(x.Items))
		for _, it := range x.Items {
			if it.Star {
				for _, c := range res.Columns {
					out = append(out, vals[c])
				}
				continue
			}
			v, err := eval(it.Expr, vals, args)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		res.Rows = append(res.Rows, out)
	}
	res.Tag = fmt.Sprintf("SELECT %d", len(res.Rows))
	res.Affected = int64(len(res.Rows))
	return res, nil
}

// fastCount 识别「SELECT COUNT(*) FROM t」这种最朴素的全表计数，
// 交给引擎的计数快路径（不解析 JSON、无 TTL 时跳过逐行过期检查）。
func (s *Session) fastCount(x *SelectStmt) (int64, bool, error) {
	if s.readTs != 0 {
		return 0, false, nil // 定格快照下不能用「数最新」的快路径
	}
	if s.tx != nil {
		// 事务里未提交的写在缓冲里，引擎的 Count 数不到它们：直接数会返回
		// 「插入 2 行、count 还是 0」。退回扫描路径，由 overlay 叠加事务写。
		return 0, false, nil
	}
	if s.cte(x.Table) != nil {
		return 0, false, nil // CTE 不是物理表，数不到引擎里
	}
	if x.Table == "" || x.FromSub != nil || len(x.Joins) > 0 || x.Where != nil ||
		len(x.GroupBy) > 0 || x.Having != nil || x.Distinct || len(x.Items) != 1 || x.Items[0].Star {
		return 0, false, nil
	}
	fe, ok := x.Items[0].Expr.(*FuncExpr)
	if !ok || fe.Name != "count" {
		return 0, false, nil
	}
	if fe.Star {
		c, ok := s.db.store.(Counter)
		if !ok {
			return 0, false, nil
		}
		n, err := c.Count(x.Table)
		return n, true, err
	}
	// COUNT(列) / COUNT(DISTINCT 列)：只看这一列的原始字节，不解码整行
	if fe.Arg == nil || fe.Star {
		return 0, false, nil
	}
	col, ok := fe.Arg.(*ColExpr)
	if !ok || col.Qual != "" {
		return 0, false, nil
	}
	fc, ok := s.db.store.(FieldCounter)
	if !ok {
		return 0, false, nil
	}
	n, err := fc.CountField(x.Table, col.Name, fe.Distinct)
	if err != nil {
		return 0, false, nil // 快路径不适用时安静回落全表扫
	}
	return n, true, nil
}

func aliasExists(items []SelectItem, name string) bool {
	for _, it := range items {
		if it.Alias != "" && strings.EqualFold(it.Alias, name) {
			return true
		}
	}
	return false
}

// selectConstants 处理没有 FROM 的 SELECT。
func selectConstants(items []SelectItem, args []Value) (*Result, error) {
	res := &Result{}
	for _, it := range items {
		if it.Star {
			return nil, fmt.Errorf("sql: SELECT * requires a FROM clause")
		}
		if HasAgg(it.Expr) {
			return nil, fmt.Errorf("sql: aggregate function requires a FROM clause")
		}
		switch e := it.Expr.(type) {
		case *ColExpr:
			return nil, fmt.Errorf("sql: column %q requires a FROM clause", e.Name)
		}
		if it.Alias != "" {
			res.Columns = append(res.Columns, it.Alias)
		} else if c, ok := it.Expr.(*ColExpr); ok {
			res.Columns = append(res.Columns, c.Name)
		} else if f, ok := it.Expr.(*FuncExpr); ok {
			res.Columns = append(res.Columns, f.Name)
		} else {
			res.Columns = append(res.Columns, "?column?")
		}
	}
	row := make([]Value, 0, len(items))
	for _, it := range items {
		v, err := eval(it.Expr, map[string]Value{}, args)
		if err != nil {
			return nil, err
		}
		row = append(row, v)
	}
	res.Rows = [][]Value{row}
	res.Tag = "SELECT 1"
	res.Affected = 1
	return res, nil
}

func hasAggInList(items []SelectItem) bool {
	for _, it := range items {
		if it.Star {
			continue
		}
		if HasAgg(it.Expr) {
			return true
		}
	}
	return false
}

func selectColumns(sc *Schema, items []SelectItem) []string {
	var out []string
	for _, it := range items {
		if it.Star {
			for _, c := range sc.Columns {
				out = append(out, c.Name)
			}
			return out
		}
		if it.Alias != "" {
			out = append(out, it.Alias)
			continue
		}
		switch e := it.Expr.(type) {
		case *ColExpr:
			out = append(out, e.Name)
		case *FuncExpr:
			if e.Name == "__case" {
				out = append(out, "case")
				continue
			}
			out = append(out, e.Name)
		default:
			if it.Alias != "" {
				out = append(out, it.Alias)
			} else {
				out = append(out, "?column?")
			}
		}
	}
	return out
}

// casTs 取「这次写要声称基于哪一版」，用作写入的前置条件。
//
// 必须是「算值所依据的那一版」（扫描时读到的 r.Ts），不能是「写之前重读的最新版」：
// 后者会把「读值 → 算值 → 写回」这段窗口里别人已提交的更新认成自己的前置条件，
// 于是覆盖掉那次更新——两个并发 `UPDATE t SET n = n - 1` 各读 1000，都写 999，
// 其中一个扣除被静默吃掉（丢失更新）。r.Ts 为 0（行来自不带版本号的路径）时才退回重读。
func (s *Session) casTs(table string, r Row) (int64, error) {
	if r.Ts != 0 {
		return int64(r.Ts), nil
	}
	return s.freshTs(table, r.ID)
}

// freshTs 取一行的当前版本号，用作写入的前置条件。
// 扫描出来的行不带版本号（引擎的翻页接口不返回 ts），所以写之前必须现读一次：
// 这正是 read committed 的语义——语句执行时看到的最新的值。
func (s *Session) freshTs(table, id string) (int64, error) {
	row, err := s.get(table, id)
	if err == ErrNotFound {
		return 0, nil // 不存在 → 前置条件是「必须不存在」
	}
	if err != nil {
		return 0, err
	}
	return int64(row.Ts), nil
}

// match 找出满足 WHERE 的行。pointOnly=true 表示调用方只要「能提前截断」的结果（无排序、无聚合），
// 这时遇到 LIMIT 就能停，减少扫描；否则必须扫完。
func (s *Session) match(table string, sc *Schema, where Expr, args []Value, limitHint int) ([]Row, error) {
	if t := s.cte(table); t != nil {
		return s.cteScan(t, where, args)
	}
	if where != nil {
		if rows, ok, err := s.compositeLookup(table, sc, where, args); ok {
			return rows, err
		}
		if ids, ok := pkInDeep(where, sc, args); ok {
			return s.rowsByPKs(table, sc, where, args, ids, limitHint)
		}
		if id, ok := pkEqualityDeep(where, sc, args); ok {
			r, err := s.get(table, id)
			if err == ErrNotFound {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			vals := withRowID(sc.typedVals(r.Doc), r.ID)
			t, known, err := evalBool(where, vals, args)
			if err != nil {
				return nil, err
			}
			if known && t {
				return []Row{r}, nil
			}
			return nil, nil
		}
		if field, val, ok := fieldEquality(where, args); ok && indexable(val) {
			if rows, err := s.scanByField(table, field, val); err == nil {
				return filterRows(rows, where, args, sc)
			}
			// 索引不可用时退回全表扫，不把「索引缺失」当错误
		}
	}
	rows, err := s.scanAll(table, where, args, limitHint)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// snapStore 返回带「按快照读」能力的 store；不支持时 ok=false。
func (s *Session) snapStore() (interface {
	GetAt(table, id string, ts uint64) (Row, error)
	ScanPageAt(table, after string, limit int, ts uint64) ([]Row, bool, error)
	ByFieldAt(table, field string, val Value, after string, limit int, ts uint64) ([]Row, bool, error)
}, bool) {
	ss, ok := s.db.store.(interface {
		GetAt(table, id string, ts uint64) (Row, error)
		ScanPageAt(table, after string, limit int, ts uint64) ([]Row, bool, error)
		ByFieldAt(table, field string, val Value, after string, limit int, ts uint64) ([]Row, bool, error)
	})
	return ss, ok
}

// scanPage 按当前读视图翻页：可重复读时读定格快照，否则读最新。
func (s *Session) scanPage(table, after string, limit int) ([]Row, bool, error) {
	if err := s.stopErr(); err != nil {
		return nil, false, err
	}
	if s.readTs != 0 {
		if ss, ok := s.snapStore(); ok {
			return ss.ScanPageAt(table, after, limit, s.readTs)
		}
	}
	return s.db.store.ScanPage(table, after, limit)
}

func (s *Session) scanFieldPage(table, field string, val Value, after string, limit int) ([]Row, bool, error) {
	if err := s.stopErr(); err != nil {
		return nil, false, err
	}
	if s.readTs != 0 {
		if ss, ok := s.snapStore(); ok {
			return ss.ByFieldAt(table, field, val, after, limit, s.readTs)
		}
	}
	return s.db.store.ByField(table, field, val, after, limit)
}

func (s *Session) scanAll(table string, where Expr, args []Value, limitHint int) ([]Row, error) {
	if t := s.cte(table); t != nil {
		return s.cteScan(t, where, args)
	}
	sc, _ := s.loadSchema(table)
	var out []Row
	cursor := ""
	for {
		page, more, err := s.scanPage(table, cursor, pageSize)
		if err != nil {
			return nil, err
		}
		rows := s.overlay(table, page)
		for _, r := range rows {
			if where != nil {
				t, known, err := evalBool(where, withRowID(sc.typedVals(r.Doc), r.ID), args)
				if err != nil {
					return nil, err
				}
				if !known || !t {
					continue
				}
			}
			out = append(out, r)
			if limitHint > 0 && len(out) >= limitHint {
				return out, nil
			}
		}
		if len(out) > maxScanRows {
			return nil, fmt.Errorf("sql: scan exceeds %d rows, add a WHERE or LIMIT", maxScanRows)
		}
		// 游标取「引擎页」的末行，不取叠加后的末行：事务删掉页内最后一行时，
		// 叠加后的末行会退到更小的 ID，下一页就会把已读过的区间再走一遍。
		if !more || len(page) == 0 {
			return out, nil
		}
		cursor = page[len(page)-1].ID
	}
}

// indexable 判断这个值是否能被引擎的二级索引命中：空串和超长字符串不入索引，
// 这种情况必须退回全表扫，否则会把「索引里没有」误当成「没有匹配行」。
func indexable(v Value) bool {
	if v.K == KText {
		return len(v.S) > 0 && len(v.S) <= 128
	}
	return true
}

func (s *Session) scanByField(table, field string, val Value) ([]Row, error) {
	var out []Row
	cursor := ""
	for {
		rows, more, err := s.scanFieldPage(table, field, val, cursor, pageSize)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
		if len(out) > maxScanRows {
			return nil, fmt.Errorf("sql: index scan exceeds %d rows", maxScanRows)
		}
		if !more || len(rows) == 0 {
			break
		}
		cursor = rows[len(rows)-1].ID
	}
	// 事务未提交的写不在二级索引里。叠加进来，由调用方的 filterRows 用原 WHERE
	// 再筛一遍——索引只是候选集，判定条件仍在 WHERE 上，叠加不会放宽语义。
	return s.overlay(table, out), nil
}

func filterRows(rows []Row, where Expr, args []Value, sc *Schema) ([]Row, error) {
	if where == nil {
		return rows, nil
	}
	out := rows[:0]
	for _, r := range rows {
		t, known, err := evalBool(where, sc.typedVals(r.Doc), args)
		if err != nil {
			return nil, err
		}
		if known && t {
			out = append(out, r)
		}
	}
	return out, nil
}

// pkEquality 识别 WHERE 里「主键 = 常量」这一种形态（只认顶层 AND 的某一项）。
func pkEquality(where Expr, sc *Schema, args []Value) (string, bool) {
	b, ok := where.(*BinaryExpr)
	if !ok || b.Op != "=" {
		return "", false
	}
	col, ok := b.L.(*ColExpr)
	if !ok || !strings.EqualFold(col.Name, sc.Primary) {
		return "", false
	}
	if hasCol(b.R) {
		return "", false
	}
	v, err := eval(b.R, nil, args)
	if err != nil || v.IsNull() {
		return "", false
	}
	return v.Text(), true
}

// pkEqualityDeep 在 AND 组合里找主键等值条件。
//
// 为什么要有它：`WHERE id = ? AND stock > 0`、`WHERE id = ? AND version = ?` 是
// 「按主键改一行」最常见的写法。只认顶层 `id = 常量` 会让这类语句退化成全表扫，
// 一次更新从微秒级掉到毫秒级，而且扫到的行越多冲突越频繁。
// 取到主键后仍然用完整 WHERE 过滤那一行，语义不受影响。
func pkEqualityDeep(where Expr, sc *Schema, args []Value) (string, bool) {
	if id, ok := pkEquality(where, sc, args); ok {
		return id, true
	}
	if b, ok := where.(*BinaryExpr); ok && b.Op == "and" {
		if id, ok := pkEqualityDeep(b.L, sc, args); ok {
			return id, true
		}
		if id, ok := pkEqualityDeep(b.R, sc, args); ok {
			return id, true
		}
	}
	return "", false
}

// pkInDeep 在 AND 组合里找「主键 IN (字面量列表)」，交给主键点查。
//
// 为什么要有它：全文检索把 MATCH 改写成「主键 IN (命中的 id)」。没有这条路径时，
// 一次命中 1.3 万行的检索要全表扫 5 万行（每行解 JSON + 走整棵 WHERE），
// 单条 757ms、32 并发 p50 14.6s。命中集合本身就是主键集合，逐个点查才是它该走的路。
// 取到候选行后仍然用完整 WHERE 过滤，语义与全表扫一致。
func pkInDeep(where Expr, sc *Schema, args []Value) ([]string, bool) {
	if ids, ok := pkIn(where, sc, args); ok {
		return ids, true
	}
	if b, ok := where.(*BinaryExpr); ok && b.Op == "and" {
		if ids, ok := pkInDeep(b.L, sc, args); ok {
			return ids, true
		}
		return pkInDeep(b.R, sc, args)
	}
	return nil, false
}

// pkIn 识别「主键 IN (纯字面量列表)」。列表里出现列引用（关联子查询）/参数出错/NULL/
// 超长列表 都不认，退回原路径——宁可慢，也不能把「取不到」当成「没有」。
func pkIn(where Expr, sc *Schema, args []Value) ([]string, bool) {
	in, ok := where.(*InExpr)
	if !ok || in.Not || len(in.List) == 0 || len(in.List) > maxScanRows {
		return nil, false
	}
	col, ok := in.X.(*ColExpr)
	// __lidb_id 是求值环境里的行 ID 伪列（见 withRowID）：全文检索把 MATCH
	// 改写成 __lidb_id IN (...)，它指的就是主键，能走点查。
	if !ok || sc.Primary == "" ||
		!(strings.EqualFold(col.Name, sc.Primary) || col.Name == rowIDCol) {
		return nil, false
	}
	ids := make([]string, 0, len(in.List))
	for _, e := range in.List {
		if hasCol(e) {
			return nil, false
		}
		v, err := eval(e, nil, args)
		if err != nil || v.IsNull() {
			return nil, false
		}
		ids = append(ids, v.Text())
	}
	return ids, true
}

// rowsByPKs 按主键集合取行。先去重排序，让返回顺序与全表扫一致（主键升序），
// 免得上层依赖顺序的地方（分页游标、回归用例）悄悄变样。
func (s *Session) rowsByPKs(table string, sc *Schema, where Expr, args []Value, ids []string, limitHint int) ([]Row, error) {
	sorted := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	out := make([]Row, 0, len(sorted))
	for _, id := range sorted {
		if err := s.stopErr(); err != nil {
			return nil, err
		}
		r, err := s.get(table, id)
		if err == ErrNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		if where != nil {
			t, known, err := evalBool(where, withRowID(sc.typedVals(r.Doc), r.ID), args)
			if err != nil {
				return nil, err
			}
			if !known || !t {
				continue
			}
		}
		out = append(out, r)
		if limitHint > 0 && len(out) >= limitHint {
			break
		}
	}
	return out, nil
}

// fieldEquality 识别 WHERE 里「某列 = 常量」，交给二级索引。
func fieldEquality(where Expr, args []Value) (field string, val Value, ok bool) {
	b, isBin := where.(*BinaryExpr)
	if !isBin || b.Op != "=" {
		return "", Value{}, false
	}
	col, isCol := b.L.(*ColExpr)
	if !isCol || hasCol(b.R) {
		return "", Value{}, false
	}
	v, err := eval(b.R, nil, args)
	if err != nil || v.IsNull() || v.K == KJSON {
		return "", Value{}, false
	}
	return col.Name, v, true
}

func hasCol(e Expr) bool { return len(exprCols(e)) > 0 }

// exprCols 收集表达式里引用的列名。
func exprCols(e Expr) []string {
	var out []string
	var walk func(Expr)
	walk = func(x Expr) {
		switch v := x.(type) {
		case *ColExpr:
			out = append(out, v.Name)
		case *UnaryExpr:
			walk(v.X)
		case *BinaryExpr:
			walk(v.L)
			walk(v.R)
		case *InExpr:
			walk(v.X)
			for _, it := range v.List {
				walk(it)
			}
		case *BetweenExpr:
			walk(v.X)
			walk(v.Lo)
			walk(v.Hi)
		case *IsNullExpr:
			walk(v.X)
		case *BoundInExpr:
			walk(v.X)
		case *FuncExpr:
			if v.Arg != nil {
				walk(v.Arg)
			}
		}
	}
	walk(e)
	return out
}

func sortRows(rows []Row, keys []OrderKey) {
	sortRowsTyped(rows, keys, nil)
}

// sortRowsTyped 按 ORDER BY 键排序。
//
// 比较器里不能解整行 JSON：sort.SliceStable 要做 O(n log n) 次比较，若每次比较都调用
// typedVals(doc) 把整行反序列化，成本是「比较次数 × 2 次解码」。实测 12 万行
// `ORDER BY id DESC LIMIT 20` 要 6.05 秒（同一张表 count(*) 只要 99ms），而
// 「最新 N 条」是论坛、笔记、订单列表的默认形态——这个量级直接等于不可用。
//
// 改成先把每行的排序键值解一次，比较阶段只读数组；语义一字未改（同一套 NULL 规则、
// 同一个 cmpValues、仍然 SliceStable 保证稳定）。键值与行必须绑在一起排序：
// 只排序行会让下标错位，所以用 entry 包一层再回写。
func sortRowsTyped(rows []Row, keys []OrderKey, sc *Schema) {
	if len(keys) == 0 || len(rows) < 2 {
		return
	}
	type entry struct {
		idx int
		key []Value
	}
	entries := make([]entry, len(rows))
	for i := range rows {
		entries[i] = entry{idx: i, key: sortKeyVals(rows[i].Doc, keys, sc)}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		vi, vj := entries[i].key, entries[j].key
		for k, ord := range keys {
			a, b := vi[k], vj[k]
			// NULL 恒排最后，与 PG 的默认顺序不同；这条差异写进文档，不静默改变语义。
			if a.IsNull() != b.IsNull() {
				return b.IsNull()
			}
			if a.IsNull() {
				continue
			}
			c, incomparable := cmpValues(a, b)
			if incomparable || c == 0 {
				continue
			}
			if ord.Desc {
				return c > 0
			}
			return c < 0
		}
		return false
	})
	out := make([]Row, len(rows))
	for i, e := range entries {
		out[i] = rows[e.idx]
	}
	copy(rows, out)
}

// sortKeyVals 只解出排序需要的那几列。
//
// 为什么不再用 typedVals：它把整行解成 map 并对每个字段调 fromJSON，而行里通常
// 有十来个业务字段，排序键只有一个。只对需要的列做 fromJSON 能省掉大部分转换
// （实测 12 万行从 633ms 降到 313ms，同一张表 count(*) 是 108ms）。
// decimal 仍按列的声明类型还原，否则排序会和 WHERE 里的比较用两套规则。
func sortKeyVals(doc json.RawMessage, keys []OrderKey, sc *Schema) []Value {
	kv := make([]Value, len(keys))
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(doc, &obj); err != nil {
		return kv
	}
	for i := range keys {
		if raw, ok := obj[keys[i].Col]; ok {
			kv[i] = fromJSON(raw)
		}
	}
	for i := range keys {
		if kv[i].K != KText {
			continue
		}
		typ, ok := "", false
		if sc != nil {
			typ, ok = sc.colType(keys[i].Col)
		}
		if ok && typ == "decimal" {
			if d, err := ParseDec(kv[i].S); err == nil {
				kv[i] = d
			}
		}
	}
	return kv
}

func sliceRows(rows []Row, offset, limit int) []Row {
	if offset >= len(rows) {
		return nil
	}
	rows = rows[offset:]
	if limit >= 0 && limit < len(rows) {
		rows = rows[:limit]
	}
	return rows
}

// docValues 把文档解析成列名到值的映射。id 列始终可用。
// typedVals 按列类型还原文档值：decimal 以定点串落盘，读回时必须还原成 KDec，
// 否则加减会退回 float64，出现 0.1+0.2 之类的末位误差。
func (sc *Schema) typedVals(doc json.RawMessage) map[string]Value {
	vals := docValues(doc)
	if sc != nil {
		sc.coerceVals(vals)
	}
	return vals
}

// coerceVals 就地按列类型还原值：decimal 以定点串落盘，读回必须还原成 KDec；
// int 列历史上有过按文本落盘的数据（id 列被无条件当 text 那段），读回也一并纠正，
// 这样新旧数据在查询里类型一致，不会出现「同一列一半是 1 一半是 "1"」。
func (sc *Schema) coerceVals(vals map[string]Value) {
	if sc == nil {
		return
	}
	for _, c := range sc.Columns {
		v, ok := vals[c.Name]
		if !ok || v.K != KText {
			continue
		}
		switch c.Type {
		case "decimal":
			if d, err := ParseDec(v.S); err == nil {
				vals[c.Name] = d
			}
		case "int":
			s := strings.TrimSpace(v.S)
			if s == "" {
				continue
			}
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				vals[c.Name] = IntVal(n)
			}
		case "float":
			s := strings.TrimSpace(v.S)
			if s == "" {
				continue
			}
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				vals[c.Name] = FloatVal(f)
			}
		}
	}
}

func docValues(doc json.RawMessage) map[string]Value {
	out := make(map[string]Value, 12)
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(doc, &obj); err != nil {
		return out
	}
	for k, raw := range obj {
		out[k] = fromJSON(raw)
	}
	return out
}

// Store 暴露底层存储，供 -migrate 这类需要直接搬记录的维护命令使用。
func (d *DB) Store() Store { return d.store }

// checkSingleTableQuals 保证单表查询里出现的 t.col 只指向这张表本身，
// 避免把 employees.name 写成 departments.name 这类错误静默通过。
func checkSingleTableQuals(x *SelectStmt) error {
	allowed := []string{x.Table, x.Alias}
	check := func(e Expr) error {
		for _, col := range walkCols(e) {
			if col.Qual == "" {
				continue
			}
			ok := false
			for _, a := range allowed {
				if a != "" && strings.EqualFold(a, col.Qual) {
					ok = true
					break
				}
			}
			if !ok {
				return fmt.Errorf("sql: missing FROM-clause entry for table %q", col.Qual)
			}
		}
		return nil
	}
	for _, it := range x.Items {
		if err := check(it.Expr); err != nil {
			return err
		}
	}
	if err := check(x.Where); err != nil {
		return err
	}
	return nil
}

// pkPrefixCond 从 WHERE 里认出「主键以某个前缀开头」或「主键不早于某个值」。
//
// 只接受「WHERE 全部由主键条件组成」这一种形状：fast path 取到 limit 条后不再
// 对其余列做过滤，混进别的列条件就会多给行。宁可退回全表扫（慢但正确），
// 也不能为了快而改变结果集。
func pkPrefixCond(where Expr, sc *Schema, args []Value) (prefix, bound string, inclusive, ok bool) {
	if where == nil {
		return "", "", false, false
	}
	var like, gt bool
	var walk func(Expr) bool
	walk = func(e Expr) bool {
		b, isBin := e.(*BinaryExpr)
		if !isBin {
			return false
		}
		if b.Op == "and" {
			return walk(b.L) && walk(b.R)
		}
		col, isCol := b.L.(*ColExpr)
		if !isCol || !strings.EqualFold(col.Name, sc.Primary) || hasCol(b.R) {
			return false
		}
		v, err := eval(b.R, nil, args)
		if err != nil || v.IsNull() || v.K != KText {
			return false
		}
		switch b.Op {
		case "like":
			// 只认「固定前缀 + 结尾 %」：中间或开头带通配符的无法变成前缀扫描。
			p := v.S
			if !strings.HasSuffix(p, "%") || strings.ContainsAny(strings.TrimSuffix(p, "%"), "%_") {
				return false
			}
			if like { // 两个 LIKE 没法合成一个前缀
				return false
			}
			like, prefix = true, strings.TrimSuffix(p, "%")
		case ">=":
			// 含下界走引擎的 ListPageFrom(inclusive=true)：它按 recKey 直接定位到
			// 「id 等于该值」的那一条，不需要「严格大于」的近似。
			if gt {
				return false
			}
			gt, inclusive = true, true
			bound = v.S
		case ">":
			if gt {
				return false
			}
			gt = true
			bound = v.S
		case "<", "<=":
			// 上界（含或不含）引擎的区间取页没有对应口子：只能退回全表扫。
			// 需要「按时间倒序取最近 N 条」时用主键降序扫描，不要用 created_at <= ? 硬筛。
			return false
		default:
			// = 已由 pkEquality 处理；<、<=、!= 有上界或排除语义，
			// 引擎的 ListPage 只有下界，带上界的查询退回原路径。
			return false
		}
		return true
	}
	if !walk(where) {
		return "", "", false, false
	}
	if !like && !gt {
		return "", "", false, false
	}
	// 前缀与严格下界同时出现时，下界必须落在前缀区间内；否则真实结果为空而前缀扫描
	// 会返回别的行——这种形状不猜，退回原路径。
	if like && gt && bound != "" && !strings.HasPrefix(bound, prefix) {
		return "", "", false, false
	}
	return prefix, bound, inclusive, true
}

// pkPrefixPlan 判定这条 SELECT 能否下推成引擎的主键有序区间扫描，并给出区间参数。
// 执行器（pkPrefixList）和 EXPLAIN 共用这一处判定：计划里说走的路径，必须就是执行
// 真正走的那条，否则运维按 EXPLAIN 做判断会被骗。
func (s *Session) pkPrefixPlan(x *SelectStmt, sc *Schema, args []Value) (prefix, cursor string, inclusive, desc, ok bool) {
	// needAll（聚合 / GROUP BY / DISTINCT）要先拿到全部行，前缀页拿不全。
	if x.GroupBy != nil || hasAggInList(x.Items) || x.Distinct {
		return "", "", false, false, false
	}
	if s.tx != nil || s.readTs != 0 {
		return "", "", false, false, false
	}
	if x.Limit <= 0 || len(x.OrderBy) > 1 {
		return "", "", false, false, false
	}
	if len(x.OrderBy) == 1 {
		o := x.OrderBy[0]
		if !strings.EqualFold(o.Col, sc.Primary) {
			return "", "", false, false, false
		}
		desc = o.Desc
	}
	// 底层能力也纳入判定：否则 EXPLAIN 说走逆序扫描、执行却因 store 不支持而退回
	// 全表排序，计划与执行再次脱节。
	if x.Where == nil {
		// 没有 WHERE 的「按主键顺序取一页」是最常见的列表形态（最新 N 条 / 前 N 条），
		// 整个表就是一个区间，等价性显然。
		prefix, cursor, inclusive, ok = "", "", false, true
	} else {
		prefix, cursor, inclusive, ok = pkPrefixCond(x.Where, sc, args)
	}
	if !ok {
		return "", "", false, false, false
	}
	if desc {
		// 降序只能表达上界，含下界或无界的降序一律退回原路径。
		if cursor != "" || inclusive {
			return "", "", false, false, false
		}
		ds, has := s.db.store.(DescPageStore)
		if !has || !ds.DescPageOK() {
			return "", "", false, false, false
		}
	} else if inclusive {
		if _, has := s.db.store.(interface {
			ScanPagePrefixFrom(table, prefix, start string, inclusive bool, limit int) ([]Row, bool, error)
		}); !has {
			return "", "", false, false, false
		}
	} else {
		if _, has := s.db.store.(interface {
			ScanPagePrefix(table, prefix, after string, limit int) ([]Row, bool, error)
		}); !has {
			return "", "", false, false, false
		}
	}
	return prefix, cursor, inclusive, desc, true
}

// pkPrefixList 走主键前缀/下界直接取一页（升序正扫，降序反扫）。
//
// 触发条件全部是「能证明等价」的：
//   - 单表、非聚合（needAll 已在调用处排除）；
//   - 不在事务里、不在快照读里（事务内的写只在 overlay 里，前缀扫描看不到它）；
//   - WHERE 全部是主键条件；
//   - 有 LIMIT（没有 limit 就要全量，前缀扫描没有优势）；
//   - 降序只在「纯前缀」时下推：`id > 'x' ORDER BY id DESC` 需要「小于上界且大于
//     下界」的双向区间，引擎的逆序扫描只能表达上界，所以退回原路径（慢但正确）。
func (s *Session) pkPrefixList(x *SelectStmt, sc *Schema, args []Value) ([]Row, bool, error) {
	prefix, after, inclusive, desc, ok := s.pkPrefixPlan(x, sc, args)
	if !ok {
		return nil, false, nil
	}
	need := x.Offset + x.Limit
	if need <= 0 {
		return nil, false, nil
	}
	if desc {
		if after != "" {
			return nil, false, nil
		}
		pl, ok := s.db.store.(DescPageStore)
		if !ok {
			return nil, false, nil
		}
		var out []Row
		cursor := ""
		for len(out) < need {
			batch := need - len(out)
			if batch > pageSize {
				batch = pageSize
			}
			rows, more, err := pl.ScanPagePrefixDesc(x.Table, prefix, cursor, batch)
			if err != nil {
				return nil, true, err
			}
			out = append(out, rows...)
			if !more || len(rows) == 0 {
				break
			}
			cursor = rows[len(rows)-1].ID
		}
		if x.Offset >= len(out) {
			return nil, true, nil
		}
		return out[x.Offset:], true, nil
	}
	pl, ok := s.db.store.(interface {
		ScanPagePrefix(table, prefix, after string, limit int) ([]Row, bool, error)
	})
	if !ok {
		return nil, false, nil
	}
	if inclusive {
		pl, ok := s.db.store.(interface {
			ScanPagePrefixFrom(table, prefix, start string, inclusive bool, limit int) ([]Row, bool, error)
		})
		if !ok {
			return nil, false, nil
		}
		var out []Row
		cursor, incl := after, true
		for len(out) < need {
			batch := need - len(out)
			if batch > pageSize {
				batch = pageSize
			}
			rows, more, err := pl.ScanPagePrefixFrom(x.Table, prefix, cursor, incl, batch)
			if err != nil {
				return nil, true, err
			}
			out = append(out, rows...)
			incl = false // 后续页严格大于游标
			if !more || len(rows) == 0 {
				break
			}
			cursor = rows[len(rows)-1].ID
		}
		if x.Offset >= len(out) {
			return nil, true, nil
		}
		return out[x.Offset:], true, nil
	}
	var out []Row
	cursor := after
	for len(out) < need {
		batch := need - len(out)
		if batch > pageSize {
			batch = pageSize
		}
		rows, more, err := pl.ScanPagePrefix(x.Table, prefix, cursor, batch)
		if err != nil {
			return nil, true, err
		}
		out = append(out, rows...)
		if !more || len(rows) == 0 {
			break
		}
		cursor = rows[len(rows)-1].ID
	}
	if x.Offset >= len(out) {
		return nil, true, nil
	}
	return out[x.Offset:], true, nil
}
