package sqlcore

import (
	"encoding/json"
	"strings"
	"testing"
)

// SHOW TABLES 只列用户表：系统表（新名与更名前的老名）都不能露出来。
func TestShowTablesHidesSystemTables(t *testing.T) {
	s := setup(t)
	mustExec(t, s, `CREATE TABLE orders (id TEXT PRIMARY KEY, amount INT)`)
	r := mustExec(t, s, `SHOW TABLES`)
	var names []string
	for _, row := range r.Rows {
		names = append(names, row[0].S)
	}
	if strings.Join(names, ",") != "orders,users" {
		t.Fatalf("tables = %v", names)
	}
	if strings.Join(r.Columns, ",") != "table" {
		t.Fatalf("columns = %v", r.Columns)
	}
}

// DESCRIBE 报列名、类型、主键与索引；三种写法必须等价。
func TestDescribeTable(t *testing.T) {
	s := setup(t)
	mustExec(t, s, `CREATE TABLE orders (id TEXT PRIMARY KEY, amount INT, note TEXT)`)
	mustExec(t, s, `CREATE INDEX amount_idx ON orders (amount)`)

	for _, sql := range []string{"DESCRIBE orders", "DESC orders", "SHOW COLUMNS FROM orders"} {
		r := mustExec(t, s, sql)
		if strings.Join(r.Columns, ",") != "column,type,key,index,constraints" {
			t.Fatalf("%s: columns = %v", sql, r.Columns)
		}
		if len(r.Rows) != 3 {
			t.Fatalf("%s: rows = %d", sql, len(r.Rows))
		}
		if r.Rows[0][0].S != "id" || r.Rows[0][2].S != "PRI" {
			t.Fatalf("%s: id row = %+v", sql, r.Rows[0])
		}
		if r.Rows[1][0].S != "amount" || r.Rows[1][1].S != "int" || r.Rows[1][3].S != "amount" {
			t.Fatalf("%s: amount row = %+v", sql, r.Rows[1])
		}
		if r.Rows[2][2].S != "" || r.Rows[2][3].S != "" {
			t.Fatalf("%s: note row = %+v", sql, r.Rows[2])
		}
	}
	if err := execErr(t, s, `DESCRIBE no_such`); err == nil {
		t.Fatal("DESCRIBE on missing table should fail")
	} else if _, ok := err.(*ErrNoTable); !ok {
		t.Fatalf("want ErrNoTable, got %T %v", err, err)
	}
}

// MigrateLegacy 把老系统表整表搬过来；老表已在的（新表已有同名）不覆盖。
func TestMigrateLegacy(t *testing.T) {
	base := setup(t)
	mustExec(t, base, `CREATE TABLE orders (id TEXT PRIMARY KEY, amount INT)`)
	db := base.db

	// 造一个「更名前」的库：把新系统表整张搬到老名下，再删掉新名。
	var moved [][2]string
	after := ""
	for {
		rows, more, err := db.store.ScanPage(catalogTable, after, pageSize)
		if err != nil {
			t.Fatalf("scan: %v", err)
		}
		for _, r := range rows {
			if r.ID == "users" || r.ID == "orders" {
				moved = append(moved, [2]string{r.ID, string(r.Doc)})
			}
		}
		if !more || len(rows) == 0 {
			break
		}
		after = rows[len(rows)-1].ID
	}
	if len(moved) != 2 {
		t.Fatalf("prepared %d rows, want 2", len(moved))
	}
	for _, kv := range moved {
		if _, err := db.store.Put(legacyCatalogTable, kv[0], json.RawMessage(kv[1]), -1); err != nil {
			t.Fatalf("put legacy: %v", err)
		}
		if _, err := db.store.Del(catalogTable, kv[0], -1); err != nil {
			t.Fatalf("del new: %v", err)
		}
	}
	// 此时 SHOW TABLES 是空的（老表名不算用户表），但 DESCRIBE 靠读兜底仍能看到结构
	if r := mustExec(t, base, `SHOW TABLES`); len(r.Rows) != 0 {
		t.Fatalf("before migrate tables = %v", r.Rows)
	}

	n, total, err := MigrateLegacy(db.store)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if total != 2 || n != 2 {
		t.Fatalf("migrated %d/%d, want 2/2", n, total)
	}
	if r := mustExec(t, base, `SHOW TABLES`); len(r.Rows) != 2 {
		t.Fatalf("after migrate tables = %v", r.Rows)
	}
	// 再跑一次是幂等的：全部已存在，搬 0 条
	n2, total2, err := MigrateLegacy(db.store)
	if err != nil || n2 != 0 || total2 != 2 {
		t.Fatalf("second run: %d/%d err=%v", n2, total2, err)
	}
}
