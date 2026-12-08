package sqlcore

import "testing"

func winFixture(t *testing.T) *Session {
	t.Helper()
	s := joinFixture(t)
	return s
}

func TestWindowRowNumber(t *testing.T) {
	s := winFixture(t)
	r := mustExec(t, s, `SELECT name, salary, ROW_NUMBER() OVER (PARTITION BY dept_id ORDER BY salary DESC) AS rn FROM emps ORDER BY name`)
	checkRows(t, r, "张三|30000|1", "李四|20000|2", "王五|25000|1", "赵六|18000|1")
}

func TestWindowRankAndSum(t *testing.T) {
	s := winFixture(t)
	r := mustExec(t, s, `SELECT name, SUM(salary) OVER (PARTITION BY dept_id ORDER BY salary) AS cum FROM emps WHERE dept_id = 'd1' ORDER BY salary`)
	checkRows(t, r, "李四|20000", "张三|50000")
	r2 := mustExec(t, s, `SELECT name, COUNT(*) OVER (PARTITION BY dept_id) AS c FROM emps WHERE dept_id <> '' ORDER BY name`)
	checkRows(t, r2, "张三|2", "李四|2", "王五|1")
}

func TestWindowRejectsAggMix(t *testing.T) {
	s := winFixture(t)
	if err := execErr(t, s, `SELECT dept_id, ROW_NUMBER() OVER (ORDER BY salary) FROM emps GROUP BY dept_id`); err == nil {
		t.Fatal("expected error mixing window with GROUP BY")
	}
}

func TestSubqueryIn(t *testing.T) {
	s := winFixture(t)
	r := mustExec(t, s, `SELECT name FROM emps WHERE dept_id IN (SELECT id FROM depts WHERE city = '杭州') ORDER BY name`)
	checkRows(t, r, "张三", "李四")
	r2 := mustExec(t, s, `SELECT name FROM emps WHERE dept_id NOT IN (SELECT id FROM depts WHERE city = '杭州') AND dept_id <> '' ORDER BY name`)
	checkRows(t, r2, "王五")
	r3 := mustExec(t, s, `SELECT name FROM emps WHERE EXISTS (SELECT id FROM orders WHERE amount > 350) AND salary > 24000 ORDER BY name`)
	checkRows(t, r3, "张三", "王五")
}

func TestScalarSubquery(t *testing.T) {
	s := winFixture(t)
	r := mustExec(t, s, `SELECT name FROM emps WHERE salary > (SELECT AVG(salary) FROM emps) ORDER BY name`)
	checkRows(t, r, "张三", "王五")
	r2 := mustExec(t, s, `SELECT (SELECT COUNT(*) FROM orders) AS n`)
	checkRows(t, r2, "4")
}

func TestCorrelatedSubquery(t *testing.T) {
	s := winFixture(t)
	// 有订单的员工
	r := mustExec(t, s, `SELECT e.name FROM emps e WHERE EXISTS (SELECT id FROM orders o WHERE o.emp_id = e.id) ORDER BY e.name`)
	checkRows(t, r, "张三", "李四", "王五")

	// 没有订单的员工
	r2 := mustExec(t, s, `SELECT e.name FROM emps e WHERE NOT EXISTS (SELECT id FROM orders o WHERE o.emp_id = e.id)`)
	checkRows(t, r2, "赵六")

	// 关联标量子查询：每个员工自己的订单总额
	r3 := mustExec(t, s, `SELECT e.name, (SELECT SUM(o.amount) FROM orders o WHERE o.emp_id = e.id) AS total FROM emps e ORDER BY e.name`)
	checkRows(t, r3, "张三|300", "李四|300", "王五|400", "赵六|NULL")

	// 关联 IN：金额大于该员工平均订单额的订单数
	r4 := mustExec(t, s, `SELECT e.name FROM emps e WHERE (SELECT COUNT(*) FROM orders o WHERE o.emp_id = e.id) >= 2`)
	checkRows(t, r4, "张三")
}

func TestDerivedTable(t *testing.T) {
	s := winFixture(t)
	r := mustExec(t, s, `SELECT t.dept_id, t.n FROM (SELECT dept_id, COUNT(*) AS n FROM emps GROUP BY dept_id) t WHERE t.n > 1 ORDER BY t.dept_id`)
	checkRows(t, r, "d1|2")
	r2 := mustExec(t, s, `SELECT d.name, t.n FROM (SELECT dept_id, COUNT(*) AS n FROM emps GROUP BY dept_id) t JOIN depts d ON t.dept_id = d.id ORDER BY d.name`)
	checkRows(t, r2, "市场部|1", "技术部|2")
}

func TestCompositeIndexLookup(t *testing.T) {
	s := New(newMemStore()).Session()
	mustExec(t, s, `CREATE TABLE ev (id TEXT PRIMARY KEY, tenant TEXT, user_id TEXT, kind TEXT, at TEXT)`)
	mustExec(t, s, `INSERT INTO ev (id,tenant,user_id,kind,at) VALUES
		('e1','t1','u1','view','2026-01-01'), ('e2','t1','u2','pay','2026-01-02'),
		('e3','t2','u1','pay','2026-01-03')`)
	mustExec(t, s, `CREATE INDEX ev_tenant_user ON ev (tenant, user_id)`)
	r := mustExec(t, s, `SELECT id FROM ev WHERE tenant = 't1' AND user_id = 'u1'`)
	checkRows(t, r, "e1")

	// 索引建成之后新写入的行也要能命中（派生字段在写入时生成）
	mustExec(t, s, `INSERT INTO ev (id,tenant,user_id,kind,at) VALUES ('e4','t1','u1','pay','2026-02-01')`)
	r = mustExec(t, s, `SELECT id FROM ev WHERE tenant = 't1' AND user_id = 'u1' ORDER BY id`)
	checkRows(t, r, "e1", "e4")

	// 更新列值后旧键必须失效、新键必须生效
	mustExec(t, s, `UPDATE ev SET user_id = 'u9' WHERE id = 'e4'`)
	r = mustExec(t, s, `SELECT id FROM ev WHERE tenant = 't1' AND user_id = 'u1'`)
	checkRows(t, r, "e1")
	r = mustExec(t, s, `SELECT id FROM ev WHERE tenant = 't1' AND user_id = 'u9'`)
	checkRows(t, r, "e4")

	// 只给前缀（tenant=?）时不能靠复合索引，仍要返回全部分区的行
	r = mustExec(t, s, `SELECT id FROM ev WHERE tenant = 't1' ORDER BY id`)
	checkRows(t, r, "e1", "e2", "e4")
}

func TestCompositeIndexBackfillsExistingRows(t *testing.T) {
	s := New(newMemStore()).Session()
	mustExec(t, s, `CREATE TABLE p (id TEXT PRIMARY KEY, a TEXT, b TEXT)`)
	mustExec(t, s, `INSERT INTO p (id,a,b) VALUES ('p1','x','y'), ('p2','x','z')`)
	mustExec(t, s, `CREATE INDEX p_ab ON p (a, b)`)
	r := mustExec(t, s, `SELECT id FROM p WHERE a = 'x' AND b = 'z'`)
	checkRows(t, r, "p2")
}

func TestHaving(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT dept_id, COUNT(*) AS n FROM emps GROUP BY dept_id HAVING COUNT(*) > 1`)
	checkRows(t, r, "d1|2")
	r = mustExec(t, s, `SELECT dept_id, SUM(salary) AS total FROM emps GROUP BY dept_id HAVING SUM(salary) >= 20000 ORDER BY dept_id`)
	checkRows(t, r, "d1|50000", "d2|25000")
	// 连接上的 HAVING
	r = mustExec(t, s, `SELECT d.name, COUNT(*) AS n FROM emps e JOIN depts d ON e.dept_id = d.id GROUP BY d.name HAVING COUNT(*) > 1`)
	checkRows(t, r, "技术部|2")
}

// 内外层同名列：绑定外层列时不能把内层同名列一起换成常量。
func TestCorrelatedSubquerySameColumnName(t *testing.T) {
	s := winFixture(t)
	r := mustExec(t, s, `SELECT e.name, (SELECT COUNT(*) FROM emps x WHERE x.dept_id = e.dept_id) AS peers FROM emps e ORDER BY e.name`)
	names := map[string]string{}
	for _, row := range r.Rows {
		names[row[0].Text()] = row[1].Text()
	}
	if names["张三"] != "2" || names["赵六"] != "1" {
		t.Fatalf("peers = %v, want 张三=2 赵六=1", names)
	}
	// 内层不带限定名的自有列也不能被外层值顶掉
	r2 := mustExec(t, s, `SELECT e.name, (SELECT COUNT(*) FROM orders WHERE emp_id = e.id) AS n FROM emps e ORDER BY e.name`)
	for _, row := range r2.Rows {
		if row[0].Text() == "赵六" && row[1].Text() != "0" {
			t.Fatalf("赵六 orders = %v, want 0", row[1])
		}
	}
}
