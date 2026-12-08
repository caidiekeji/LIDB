package sqlcore

import (
	"strings"
	"testing"
)

// joinFixture 造一套最小但真实的关系：部门、员工、订单。
func joinFixture(t *testing.T) *Session {
	t.Helper()
	s := New(newMemStore()).Session()
	mustExec(t, s, `CREATE TABLE depts (id TEXT PRIMARY KEY, name TEXT, city TEXT)`)
	mustExec(t, s, `CREATE TABLE emps (id TEXT PRIMARY KEY, name TEXT, dept_id TEXT, salary INT)`)
	mustExec(t, s, `CREATE TABLE orders (id TEXT PRIMARY KEY, emp_id TEXT, amount INT, status TEXT)`)

	mustExec(t, s, `INSERT INTO depts (id,name,city) VALUES
		('d1','技术部','杭州'), ('d2','市场部','上海'), ('d3','空部门','北京')`)
	mustExec(t, s, `INSERT INTO emps (id,name,dept_id,salary) VALUES
		('e1','张三','d1',30000), ('e2','李四','d1',20000), ('e3','王五','d2',25000), ('e4','赵六','',18000)`)
	mustExec(t, s, `INSERT INTO orders (id,emp_id,amount,status) VALUES
		('o1','e1',100,'paid'), ('o2','e1',200,'paid'), ('o3','e2',300,'refund'), ('o4','e3',400,'paid')`)
	return s
}

func TestInnerJoinBasic(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT e.name, d.name FROM emps e JOIN depts d ON e.dept_id = d.id ORDER BY e.name`)
	checkRows(t, r, "张三|技术部", "李四|技术部", "王五|市场部")
	if strings.Join(r.Columns, ",") != "name,name" {
		t.Fatalf("columns = %v", r.Columns)
	}
}

func TestJoinWithoutAlias(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT emps.name, depts.city FROM emps JOIN depts ON emps.dept_id = depts.id WHERE depts.id = 'd1' ORDER BY emps.name`)
	checkRows(t, r, "张三|杭州", "李四|杭州")
}

func TestLeftJoinKeepsUnmatched(t *testing.T) {
	s := joinFixture(t)
	// 赵六没有部门（dept_id 为空串），LEFT JOIN 应保留右表为 NULL
	r := mustExec(t, s, `SELECT e.name, d.name FROM emps e LEFT JOIN depts d ON e.dept_id = d.id ORDER BY e.name`)
	checkRows(t, r, "张三|技术部", "李四|技术部", "王五|市场部", "赵六|NULL")

	// 反过来：没有员工的部门在 LEFT JOIN 里也要保留
	r2 := mustExec(t, s, `SELECT d.name, e.name FROM depts d LEFT JOIN emps e ON e.dept_id = d.id ORDER BY d.id, e.name`)
	checkRows(t, r2, "技术部|张三", "技术部|李四", "市场部|王五", "空部门|NULL")
}

func TestJoinWithWhereOnJoinedTable(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT e.name, o.amount FROM emps e JOIN orders o ON e.id = o.emp_id WHERE o.status = 'paid' AND o.amount > 150 ORDER BY o.amount`)
	checkRows(t, r, "张三|200", "王五|400")
}

func TestJoinAggregate(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT d.name, COUNT(*) AS n, SUM(o.amount) AS total FROM emps e JOIN depts d ON e.dept_id = d.id JOIN orders o ON o.emp_id = e.id GROUP BY d.name ORDER BY total DESC`)
	checkRows(t, r, "技术部|3|600", "市场部|1|400")
	if strings.Join(r.Columns, ",") != "name,n,total" {
		t.Fatalf("columns = %v", r.Columns)
	}
}

func TestJoinThreeTables(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT d.city, e.name, o.id FROM depts d JOIN emps e ON e.dept_id = d.id JOIN orders o ON o.emp_id = e.id WHERE d.city = '杭州' ORDER BY o.id`)
	checkRows(t, r, "杭州|张三|o1", "杭州|张三|o2", "杭州|李四|o3")
}

func TestJoinStarExpandsAllTables(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT * FROM emps e JOIN depts d ON e.dept_id = d.id WHERE e.id = 'e1'`)
	// emps 4 列 + depts 3 列
	if len(r.Columns) != 7 {
		t.Fatalf("columns = %v", r.Columns)
	}
	checkRows(t, r, "e1|张三|d1|30000|d1|技术部|杭州")
}

func TestJoinAmbiguousColumn(t *testing.T) {
	s := joinFixture(t)
	err := execErr(t, s, `SELECT name FROM emps e JOIN depts d ON e.dept_id = d.id`)
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("err = %v, want ambiguous", err)
	}
}

func TestJoinUnknownQualifier(t *testing.T) {
	s := joinFixture(t)
	err := execErr(t, s, `SELECT x.name FROM emps e JOIN depts d ON e.dept_id = d.id`)
	if err == nil || !strings.Contains(err.Error(), "missing FROM-clause entry") {
		t.Fatalf("err = %v", err)
	}
}

func TestJoinRejectsNonEquiOn(t *testing.T) {
	s := joinFixture(t)
	err := execErr(t, s, `SELECT e.name FROM emps e JOIN depts d ON e.salary > 1000`)
	if err == nil || !strings.Contains(err.Error(), "equality") {
		t.Fatalf("err = %v", err)
	}
}

func TestJoinRightFullCross(t *testing.T) {
	s := joinFixture(t)
	// RIGHT JOIN：保留右表（部门），没有员工的部门也要出现
	r := mustExec(t, s, `SELECT d.name, e.name FROM emps e RIGHT JOIN depts d ON e.dept_id = d.id ORDER BY d.id, e.name`)
	checkRows(t, r, "技术部|张三", "技术部|李四", "市场部|王五", "空部门|NULL")

	// FULL JOIN：两侧的孤儿行都保留
	r2 := mustExec(t, s, `SELECT e.name, d.name FROM emps e FULL JOIN depts d ON e.dept_id = d.id ORDER BY e.name`)
	checkRows(t, r2, "张三|技术部", "李四|技术部", "王五|市场部", "赵六|NULL", "NULL|空部门")

	// CROSS JOIN：笛卡尔积 4×3=12 行
	r3 := mustExec(t, s, `SELECT COUNT(*) FROM emps e CROSS JOIN depts d`)
	checkRows(t, r3, "12")
}

func TestJoinEmptyRightSide(t *testing.T) {
	s := joinFixture(t)
	mustExec(t, s, `CREATE TABLE empty (id TEXT PRIMARY KEY, v INT)`)
	r := mustExec(t, s, `SELECT e.name, x.v FROM emps e LEFT JOIN empty x ON e.id = x.id ORDER BY e.name`)
	checkRows(t, r, "张三|NULL", "李四|NULL", "王五|NULL", "赵六|NULL")
	r2 := mustExec(t, s, `SELECT e.name FROM emps e JOIN empty x ON e.id = x.id`)
	if len(r2.Rows) != 0 {
		t.Fatalf("inner join on empty = %v", r2.Rows)
	}
}

func TestJoinGroupByMissingColumn(t *testing.T) {
	s := joinFixture(t)
	err := execErr(t, s, `SELECT d.city, e.name, COUNT(*) AS n FROM emps e JOIN depts d ON e.dept_id = d.id GROUP BY d.city`)
	if err == nil || !strings.Contains(err.Error(), "must appear in GROUP BY") {
		t.Fatalf("err = %v", err)
	}
}

func TestJoinLimitOffset(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT e.id FROM emps e JOIN depts d ON e.dept_id = d.id ORDER BY e.id LIMIT 2 OFFSET 1`)
	checkRows(t, r, "e2", "e3")
}

func TestSingleTableQualifierStillWorks(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT emps.name FROM emps WHERE emps.id = 'e1'`)
	checkRows(t, r, "张三")
	if err := execErr(t, s, `SELECT depts.name FROM emps`); err == nil {
		t.Fatal("expected missing FROM-clause entry")
	}
}
