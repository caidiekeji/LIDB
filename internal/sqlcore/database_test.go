package sqlcore

import (
	"strings"
	"testing"
)

// 库层的最小验收：建库、库内建表、跨库同名表互不干扰、SHOW、USE、删库。
// 这批用例盯的是「一个库下面有多张表」这件事本身，不是 SQL 的边角。
func TestDatabaseNamespace(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()

	// 默认库里的表不带前缀，0.26.0 之前的数据就是这个形态
	mustExec(t, s, `CREATE TABLE orders (id TEXT PRIMARY KEY, total INT)`)
	mustExec(t, s, `INSERT INTO orders (id, total) VALUES ('a', 1)`)

	if _, err := s.Exec(`CREATE DATABASE shop`, nil); err != nil {
		t.Fatalf("create database: %v", err)
	}
	// 库内建表：裸表名落到 USE 的库
	mustExec(t, s, `USE shop`)
	mustExec(t, s, `CREATE TABLE orders (id TEXT PRIMARY KEY, total INT)`)
	mustExec(t, s, `INSERT INTO orders (id, total) VALUES ('b', 2)`)

	// 同名表互不干扰
	checkRows(t, mustExec(t, s, `SELECT id FROM orders`), "b")
	mustExec(t, s, `USE main`)
	checkRows(t, mustExec(t, s, `SELECT id FROM orders`), "a")

	// 跨库限定名
	checkRows(t, mustExec(t, s, `SELECT id FROM shop.orders`), "b")
	checkRows(t, mustExec(t, s, `SELECT id FROM main.orders`), "a")

	// SHOW TABLES 只列当前库
	checkRows(t, mustExec(t, s, `SHOW TABLES`), "orders")
	mustExec(t, s, `USE shop`)
	checkRows(t, mustExec(t, s, `SHOW TABLES`), "orders")
	checkRows(t, mustExec(t, s, `SHOW TABLES FROM main`), "orders")

	// 库清单：默认库标 yes
	r := mustExec(t, s, `SHOW DATABASES`)
	if len(r.Rows) != 2 {
		t.Fatalf("want 2 databases, got %d: %v", len(r.Rows), r.Rows)
	}
	var seen []string
	for _, row := range r.Rows {
		seen = append(seen, row[0].Text()+"/"+row[1].Text()+"/"+row[2].Text())
	}
	if strings.Join(seen, ",") != "main/1/yes,shop/1/no" {
		t.Fatalf("databases = %v", seen)
	}

	// 空库也要出现（建了还没建表）
	mustExec(t, s, `CREATE DATABASE empty_db`)
	r = mustExec(t, s, `SHOW DATABASES`)
	found := false
	for _, row := range r.Rows {
		if row[0].Text() == "empty_db" && row[1].Text() == "0" {
			found = true
		}
	}
	if !found {
		t.Fatalf("empty database missing from SHOW DATABASES: %v", r.Rows)
	}

	// 重复建库报错，IF NOT EXISTS 不报
	if _, err := s.Exec(`CREATE DATABASE shop`, nil); err == nil {
		t.Fatal("duplicate CREATE DATABASE should fail")
	}
	mustExec(t, s, `CREATE DATABASE IF NOT EXISTS shop`)

	// INSERT ... SELECT 跨库
	mustExec(t, s, `INSERT INTO main.orders (id, total) SELECT id, total FROM shop.orders`)

	// 删库：表一起没了，库记录也没了
	mustExec(t, s, `DROP DATABASE shop`)
	r = mustExec(t, s, `SHOW DATABASES`)
	for _, row := range r.Rows {
		if row[0].Text() == "shop" {
			t.Fatalf("dropped database still listed")
		}
	}
	if _, err := s.Exec(`SELECT * FROM shop.orders`, nil); err == nil {
		t.Fatal("table of dropped database should be gone")
	}
	// 默认库不能删
	if _, err := s.Exec(`DROP DATABASE main`, nil); err == nil {
		t.Fatal("default database must not be droppable")
	}
}

// 库名非法要挡住：点号是库表分隔符，混进来会让「全名」拆不回来。
func TestDatabaseNameValidation(t *testing.T) {
	s := New(newMemStore()).Session()
	for _, bad := range []string{`CREATE DATABASE a.b`, `CREATE DATABASE shop-1;DROP TABLE x`, `CREATE DATABASE ""`} {
		if _, err := s.Exec(bad, nil); err == nil {
			t.Fatalf("%q should be rejected", bad)
		}
	}
	if _, err := s.Exec(`CREATE DATABASE shop_1`, nil); err != nil {
		t.Fatalf("valid name rejected: %v", err)
	}
}

// CTE 名不能被当成库表去加前缀：WITH t AS (...) SELECT * FROM t 里的 t 是查询内别名。
func TestCTENameNotQualified(t *testing.T) {
	s := New(newMemStore()).Session()
	mustExec(t, s, `CREATE DATABASE shop`)
	mustExec(t, s, `USE shop`)
	mustExec(t, s, `CREATE TABLE src (id TEXT PRIMARY KEY, n INT)`)
	mustExec(t, s, `INSERT INTO src (id, n) VALUES ('x', 7)`)
	checkRows(t, mustExec(t, s, `WITH t AS (SELECT n FROM src) SELECT n FROM t`), "7")
}

// 外键必须连本库的表（0.26.1 修复）。
// 修复前的症状：非默认库里 REFERENCES 用的是裸表名，查父表时落回默认库——
// 默认库有同名表就连到那张（静默连错），没有就直接报 unknown table，
// 表现为「同一个 DROP/CREATE 脚本，换个库就建不出带外键的表」。
func TestForeignKeyScopedToDatabase(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()

	// 默认库先放一张 customers，它就是那个「会被误连到的同名表」
	mustExec(t, s, `CREATE TABLE customers (id TEXT PRIMARY KEY, name TEXT)`)
	mustExec(t, s, `INSERT INTO customers (id, name) VALUES ('c-main', 'main 用户')`)

	if _, err := s.Exec(`CREATE DATABASE shop`, nil); err != nil {
		t.Fatalf("create database: %v", err)
	}
	mustExec(t, s, `USE shop`)

	// shop 里没有 customers：建外键必须失败，而不是悄悄连到 main.customers
	_, err := s.Exec(`CREATE TABLE orders (id TEXT PRIMARY KEY, customer_id TEXT REFERENCES customers(id))`, nil)
	if err == nil || !strings.Contains(err.Error(), "unknown table") {
		t.Fatalf("want unknown table error, got %v", err)
	}

	// shop 里建自己的 customers，外键就能建，且校验走本库
	mustExec(t, s, `CREATE TABLE customers (id TEXT PRIMARY KEY, name TEXT)`)
	mustExec(t, s, `INSERT INTO customers (id, name) VALUES ('c-shop', 'shop 用户')`)
	mustExec(t, s, `CREATE TABLE orders (id TEXT PRIMARY KEY, customer_id TEXT REFERENCES customers(id))`)
	mustExec(t, s, `INSERT INTO orders (id, customer_id) VALUES ('o1', 'c-shop')`)

	// main 里的 c-main 在 shop 不合法；shop 的 c-shop 在 main 也不合法 —— 两边不能串
	if _, err := s.Exec(`INSERT INTO orders (id, customer_id) VALUES ('o2', 'c-main')`, nil); err == nil {
		t.Fatalf("shop.orders accepted main.customers row: foreign key leaked across databases")
	}
	mustExec(t, s, `USE main`)
	if _, err := s.Exec(`INSERT INTO orders (id, customer_id) VALUES ('x', 'c-shop')`, nil); err == nil {
		// main 根本没有 orders 表时这条会因别的错误失败，先建一张再验
		mustExec(t, s, `CREATE TABLE orders (id TEXT PRIMARY KEY, customer_id TEXT REFERENCES customers(id))`)
		if _, err := s.Exec(`INSERT INTO orders (id, customer_id) VALUES ('x', 'c-shop')`, nil); err == nil {
			t.Fatalf("main.orders accepted shop.customers row: foreign key leaked across databases")
		}
	}

	// 显式库限定写法 lcj.categories 也认
	mustExec(t, s, `USE shop`)
	mustExec(t, s, `CREATE TABLE cat (id TEXT PRIMARY KEY)`)
	mustExec(t, s, `CREATE TABLE prod (id TEXT PRIMARY KEY, cat_id TEXT REFERENCES shop.cat(id))`)
	mustExec(t, s, `INSERT INTO cat (id) VALUES ('k1')`)
	mustExec(t, s, `INSERT INTO prod (id, cat_id) VALUES ('p1', 'k1')`)
	if _, err := s.Exec(`INSERT INTO prod (id, cat_id) VALUES ('p2', 'nope')`, nil); err == nil {
		t.Fatalf("qualified REFERENCES did not enforce the parent row")
	}
}

// Node 后端启动时准备表结构的必备语法（0.26.2）：
// CREATE TABLE IF NOT EXISTS 必须幂等——服务重启、多副本同时启动都不该炸。
func TestCreateIfNotExists(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()
	mustExec(t, s, `CREATE DATABASE IF NOT EXISTS app`)

	mustExec(t, s, `CREATE TABLE IF NOT EXISTS app.items (id TEXT PRIMARY KEY, title TEXT)`)
	// 第二次执行：静默成功，且不覆盖已有结构
	mustExec(t, s, `CREATE TABLE IF NOT EXISTS app.items (id TEXT PRIMARY KEY, title TEXT)`)
	mustExec(t, s, `INSERT INTO app.items (id, title) VALUES ('a', 'hi')`)
	checkRows(t, mustExec(t, s, `SELECT title FROM app.items`), "hi")

	// 不带 IF NOT EXISTS 时仍然按老规矩报重复
	if _, err := s.Exec(`CREATE TABLE app.items (id TEXT PRIMARY KEY)`, nil); err == nil {
		t.Fatalf("plain CREATE TABLE should fail on existing table")
	}

	mustExec(t, s, `CREATE INDEX IF NOT EXISTS idx_items_title ON app.items (title)`)
	mustExec(t, s, `CREATE INDEX IF NOT EXISTS idx_items_title ON app.items (title)`)
	checkRows(t, mustExec(t, s, `SELECT id FROM app.items WHERE title = 'hi'`), "a")
}
