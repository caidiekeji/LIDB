package sqlcore

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// 库（database）层。
//
// 为什么用「表名前缀」而不是给每张表做一层物理目录：引擎的键布局是 d|<表名>|<主键>，
// 表名本身就是一个可以直接带前缀的命名空间，且 | 是唯一分隔符、表名不允许 . 。
// 于是「shop 库的 orders 表」在存储里就叫 shop.orders——引擎、复制、分片、审计
// 一行都不用改，删库也只是把这个前缀下的表删掉。
//
// 默认库 DefaultDB 的表名不带前缀，所以 0.26.0 之前建的库（当时的唯一库）
// 原地就是默认库，不需要迁移任何数据。

// DefaultDB 是默认库名：裸表名（不带 db.）都属于它，等同于 0.26.0 之前的单库。
const DefaultDB = "main"

// dbCatalogTable 存库清单。表本身在默认库下，名字不带前缀。
// 为什么不从 __lidb_schema 里的表名反推：空库（建了还没建表）反推不出来，
// 而「建了库、界面里却看不到」是最容易招人骂的一种不一致。
const dbCatalogTable = "__lidb_databases"

// dbRecord 是 __lidb_databases 的一行。
type dbRecord struct {
	Name      string `json:"name"`
	CreatedAt string `json:"created_at,omitempty"`
	Owner     string `json:"owner,omitempty"`
}

// QualifyTable 把裸表名补成「库.表」。db 为空或默认库时原样返回。
func QualifyTable(db, name string) string {
	if db == "" || db == DefaultDB || name == "" {
		return name
	}
	if strings.Contains(name, ".") {
		return name // 已经带库限定
	}
	return db + "." + name
}

// SplitTable 拆「库.表」。没有点时库为 DefaultDB。
func SplitTable(full string) (db, table string) {
	if i := strings.Index(full, "."); i > 0 {
		return full[:i], full[i+1:]
	}
	return DefaultDB, full
}

// validDBName 校验库名：字母数字与 _ - .，长度 ≤64；库名里不允许点（点是库表分隔符）。
func validDBName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// dbExists 报告库是否存在。默认库永远存在（它就是「没有前缀」这件事本身）。
func (s *Session) dbExists(name string) bool {
	if name == "" || name == DefaultDB {
		return true
	}
	_, err := s.db.store.Get(dbCatalogTable, name)
	return err == nil
}

// listDatabases 回答 SHOW DATABASES：先列登记过的库，再补上「有表但没登记」的库
// （老库升级上来、或者手工把表写进了某个前缀），最后统计每库的表数。
func (s *Session) listDatabases() (*Result, error) {
	type info struct {
		name   string
		tables int
	}
	seen := map[string]*info{}
	get := func(name string) *info {
		if v, ok := seen[name]; ok {
			return v
		}
		v := &info{name: name}
		seen[name] = v
		return v
	}
	get(DefaultDB) // 默认库永远出现在列表里

	after := ""
	for {
		rows, more, err := s.db.store.ScanPage(dbCatalogTable, after, pageSize)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			get(r.ID)
		}
		if !more || len(rows) == 0 {
			break
		}
		after = rows[len(rows)-1].ID
	}

	tables, err := s.userTables()
	if err != nil {
		return nil, err
	}
	for _, t := range tables {
		db, _ := SplitTable(t)
		get(db).tables++
	}

	out := make([]*info, 0, len(seen))
	for _, v := range seen {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].name == DefaultDB {
			return true
		}
		if out[j].name == DefaultDB {
			return false
		}
		return out[i].name < out[j].name
	})

	res := &Result{Columns: []string{"database", "tables", "default"}}
	for _, v := range out {
		res.Rows = append(res.Rows, []Value{
			TextVal(v.name), IntVal(int64(v.tables)), TextVal(map[bool]string{true: "yes", false: "no"}[v.name == DefaultDB]),
		})
	}
	res.Tag = fmt.Sprintf("SHOW %d", len(res.Rows))
	return res, nil
}

// tablesOf 列出某个库下的表（不含系统表），返回时把前缀去掉，只给库内表名。
func (s *Session) tablesOf(db string) ([]string, error) {
	all, err := s.userTables()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(all))
	for _, t := range all {
		d, name := SplitTable(t)
		if d == db {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// createDatabase 登记一个库。库是逻辑对象：这里只写一行元数据，不创建任何文件。
func (s *Session) createDatabase(st *CreateDBStmt) (*Result, error) {
	name := strings.TrimSpace(st.Name)
	if !validDBName(name) {
		return nil, fmt.Errorf("sql: invalid database name %q (letters, digits, _ and - only, max 64)", name)
	}
	if name == DefaultDB {
		if st.IfNotEx {
			return &Result{Tag: "CREATE DATABASE"}, nil
		}
		return nil, fmt.Errorf("sql: database %q already exists", name)
	}
	if s.dbExists(name) {
		if st.IfNotEx {
			return &Result{Tag: "CREATE DATABASE"}, nil
		}
		return nil, fmt.Errorf("sql: database %q already exists", name)
	}
	rec, err := json.Marshal(dbRecord{Name: name, CreatedAt: time.Now().Format("2006-01-02 15:04:05")})
	if err != nil {
		return nil, err
	}
	if _, err := s.db.store.Put(dbCatalogTable, name, rec, -1); err != nil {
		return nil, err
	}
	return &Result{Tag: "CREATE DATABASE"}, nil
}

// dropDatabase 删库：把该前缀下的表整表删掉，再删库记录。
// 默认库不能删——它就是「所有没前缀的表」，删了等于删全库。
func (s *Session) dropDatabase(st *DropDBStmt) (*Result, error) {
	name := strings.TrimSpace(st.Name)
	if name == "" {
		return nil, fmt.Errorf("sql: database name is required")
	}
	if name == DefaultDB {
		return nil, fmt.Errorf("sql: database %q is the default database and cannot be dropped", name)
	}
	if !s.dbExists(name) {
		if st.IfExists {
			return &Result{Tag: "DROP DATABASE"}, nil
		}
		return nil, fmt.Errorf("sql: database %q does not exist", name)
	}
	tables, err := s.tablesOf(name)
	if err != nil {
		return nil, err
	}
	for _, t := range tables {
		if _, err := s.execStmt(&DropTableStmt{Name: QualifyTable(name, t), IfExists: true}, nil); err != nil {
			return nil, fmt.Errorf("drop %s.%s: %w", name, t, err)
		}
	}
	if _, err := s.db.store.Del(dbCatalogTable, name, -1); err != nil && err != ErrNotFound {
		return nil, err
	}
	if s.dbname == name {
		s.dbname = ""
	}
	return &Result{Tag: "DROP DATABASE"}, nil
}

// useDatabase 切当前库。HTTP 是无状态的，所以「切库」只在这一条连接/这一批语句里有效；
// 控制台把选中的库随每次请求传上来，效果等同于保持会话。
func (s *Session) useDatabase(st *UseDBStmt) (*Result, error) {
	name := strings.TrimSpace(st.Name)
	if !s.dbExists(name) {
		return nil, fmt.Errorf("sql: database %q does not exist", name)
	}
	if name == DefaultDB {
		s.dbname = ""
	} else {
		s.dbname = name
	}
	return &Result{Tag: "USE"}, nil
}

// showTables 回答 SHOW TABLES [FROM db]。
func (s *Session) showTables(st *ShowTablesStmt) (*Result, error) {
	db := st.DB
	if db == "" {
		db = s.dbname
	}
	if db == "" {
		db = DefaultDB
	}
	if !s.dbExists(db) {
		return nil, fmt.Errorf("sql: database %q does not exist", db)
	}
	names, err := s.tablesOf(db)
	if err != nil {
		return nil, err
	}
	rows := make([][]Value, 0, len(names))
	for _, n := range names {
		rows = append(rows, []Value{TextVal(n)})
	}
	return &Result{Columns: []string{"table"}, Rows: rows, Tag: fmt.Sprintf("SHOW %d", len(rows))}, nil
}
