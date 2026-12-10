package sqlcore

import (
	"strings"
	"testing"
)

// seedShop 建一张订单表并插两行，返回一个 admin 会话。
func seedShop(t *testing.T) (*DB, *Session) {
	t.Helper()
	db := New(newMemStore())
	db.SetIdentity(Identity{Name: "root", Admin: true})
	s := db.Session()
	for _, q := range []string{
		`CREATE TABLE orders (id TEXT PRIMARY KEY, owner TEXT, amount INT)`,
		`INSERT INTO orders (id, owner, amount) VALUES ('o1','alice',10),('o2','bob',20)`,
	} {
		if _, err := s.Exec(q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return db, s
}

// 授了 SELECT 就只能读；写要另外给。没给的表一律 42501。
func TestGrantTablePrivileges(t *testing.T) {
	db, admin := seedShop(t)
	for _, q := range []string{
		`CREATE ROLE reader`,
		`GRANT SELECT ON orders TO reader`,
	} {
		if _, err := admin.Exec(q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	rd := db.Session()
	rd.identity = Identity{Name: "app-reader", Roles: []string{"reader"}}

	if _, err := rd.Exec(`SELECT id FROM orders WHERE id = 'o1'`, nil); err != nil {
		t.Fatalf("读应该被允许: %v", err)
	}
	_, err := rd.Exec(`INSERT INTO orders (id,owner,amount) VALUES ('o3','c',1)`, nil)
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("没有 INSERT 权限却写成功了: %v", err)
	}
	if got := SQLState(err); got != "42501" {
		t.Fatalf("SQLSTATE 应该是 42501，得到 %s", got)
	}
	// 没授过的表也不能读
	if _, err := admin.Exec(`CREATE TABLE secret (id TEXT PRIMARY KEY)`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rd.Exec(`SELECT id FROM secret`, nil); err == nil {
		t.Fatal("没有授权的表读到了数据")
	}

	// REVOKE 之后读也不行
	if _, err := admin.Exec(`REVOKE SELECT ON orders FROM reader`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rd.Exec(`SELECT id FROM orders`, nil); err == nil {
		t.Fatal("REVOKE 之后还能读")
	}
}

// 角色继承：report 继承 reader，于是拿到 reader 的权限；环要拒绝。
func TestGrantRoleInheritanceAndCycle(t *testing.T) {
	db, admin := seedShop(t)
	for _, q := range []string{
		`CREATE ROLE reader`,
		`CREATE ROLE report`,
		`GRANT SELECT ON orders TO reader`,
		`GRANT reader TO report`,
	} {
		if _, err := admin.Exec(q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	rep := db.Session()
	rep.identity = Identity{Name: "svc-report", Roles: []string{"report"}}
	if _, err := rep.Exec(`SELECT amount FROM orders`, nil); err != nil {
		t.Fatalf("继承来的读权限失效: %v", err)
	}
	if _, err := admin.Exec(`GRANT report TO reader`, nil); err == nil {
		t.Fatal("环状授权应该被拒绝")
	}
	// 断掉继承后不再有权限
	if _, err := admin.Exec(`REVOKE reader FROM report`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rep.Exec(`SELECT amount FROM orders`, nil); err == nil {
		t.Fatal("REVOKE 继承之后还能读")
	}
}

// 非 admin 不许改权限：否则一把 write Key 能给自己 GRANT ALL。
func TestGrantRequiresAdmin(t *testing.T) {
	db, admin := seedShop(t)
	if _, err := admin.Exec(`CREATE ROLE writer`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(`GRANT ALL ON orders TO writer`, nil); err != nil {
		t.Fatal(err)
	}
	w := db.Session()
	w.identity = Identity{Name: "svc-writer", Roles: []string{"writer"}}
	// ALL 包含 DELETE，所以它能删；但它不能给自己加别的表
	if _, err := w.Exec(`GRANT ALL ON secret TO writer`, nil); err == nil {
		t.Fatal("非 admin 竟然能 GRANT")
	}
	if _, err := w.Exec(`CREATE ROLE evil`, nil); err == nil {
		t.Fatal("非 admin 竟然能建角色")
	}
}

// 通配授予（ON *）覆盖所有表，便于「只读账号」这种粗粒度场景。
func TestGrantWildcard(t *testing.T) {
	db, admin := seedShop(t)
	for _, q := range []string{
		`CREATE ROLE auditor`,
		`GRANT SELECT ON * TO auditor`,
		`CREATE TABLE payments (id TEXT PRIMARY KEY)`,
		`INSERT INTO payments (id) VALUES ('p1')`,
	} {
		if _, err := admin.Exec(q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	a := db.Session()
	a.identity = Identity{Name: "audit", Roles: []string{"auditor"}}
	if _, err := a.Exec(`SELECT id FROM payments`, nil); err != nil {
		t.Fatalf("通配 SELECT 没生效: %v", err)
	}
	if _, err := a.Exec(`DELETE FROM payments WHERE id='p1'`, nil); err == nil {
		t.Fatal("通配只给了 SELECT，却能删")
	}
}

// 没设身份（CLI/单机脚本）时保持旧行为：不做表级判定。
func TestNoIdentityKeepsLegacyBehavior(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()
	if _, err := s.Exec(`CREATE TABLE t (id TEXT PRIMARY KEY)`, nil); err != nil {
		t.Fatalf("无身份时建表被拦: %v", err)
	}
	if _, err := s.Exec(`INSERT INTO t (id) VALUES ('a')`, nil); err != nil {
		t.Fatalf("无身份时写入被拦: %v", err)
	}
}
