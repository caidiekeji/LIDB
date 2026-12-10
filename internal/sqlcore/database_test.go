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
