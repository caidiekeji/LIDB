package sqlcore

import (
	"strings"
	"testing"
)

func constraintFixture(t *testing.T) *Session {
	t.Helper()
	s := New(newMemStore()).Session()
	mustExec(t, s, `CREATE TABLE users (
		id TEXT PRIMARY KEY,
		email TEXT UNIQUE,
		name TEXT NOT NULL,
		age INT CHECK (age >= 0)
	)`)
	return s
}

func TestNotNullEnforced(t *testing.T) {
	s := constraintFixture(t)
	mustExec(t, s, `INSERT INTO users (id,email,name,age) VALUES ('u1','a@x.com','张三',20)`)
	if err := execErr(t, s, `INSERT INTO users (id,email,name,age) VALUES ('u2','b@x.com',NULL,20)`); err == nil || !strings.Contains(err.Error(), "not-null") {
		t.Fatalf("NULL into NOT NULL column: err = %v", err)
	}
	// 省略该列同样要拦
	if err := execErr(t, s, `INSERT INTO users (id,email,age) VALUES ('u3','c@x.com',20)`); err == nil || !strings.Contains(err.Error(), "not-null") {
		t.Fatalf("missing NOT NULL column: err = %v", err)
	}
	if err := execErr(t, s, `UPDATE users SET name = NULL WHERE id = 'u1'`); err == nil || !strings.Contains(err.Error(), "not-null") {
		t.Fatalf("UPDATE to NULL: err = %v", err)
	}
}

func TestUniqueEnforced(t *testing.T) {
	s := constraintFixture(t)
	mustExec(t, s, `INSERT INTO users (id,email,name,age) VALUES ('u1','a@x.com','张三',20)`)
	if err := execErr(t, s, `INSERT INTO users (id,email,name,age) VALUES ('u2','a@x.com','李四',30)`); err == nil || !strings.Contains(err.Error(), "unique constraint") {
		t.Fatalf("duplicate email: err = %v", err)
	}
	// 只改 name 不碰 email 不应误报自己重复
	mustExec(t, s, `UPDATE users SET name = '张三丰' WHERE id = 'u1'`)
	// 改成别人的值要拦
	mustExec(t, s, `INSERT INTO users (id,email,name,age) VALUES ('u2','b@x.com','李四',30)`)
	if err := execErr(t, s, `UPDATE users SET email = 'a@x.com' WHERE id = 'u2'`); err == nil || !strings.Contains(err.Error(), "unique constraint") {
		t.Fatalf("UPDATE collides: err = %v", err)
	}
	// UNIQUE 允许多个 NULL
	mustExec(t, s, `INSERT INTO users (id,email,name,age) VALUES ('u3',NULL,'王五',40)`)
	mustExec(t, s, `INSERT INTO users (id,email,name,age) VALUES ('u4',NULL,'赵六',50)`)
}

func TestUniqueInSameTransaction(t *testing.T) {
	s := constraintFixture(t)
	mustExec(t, s, "BEGIN")
	mustExec(t, s, `INSERT INTO users (id,email,name,age) VALUES ('u1','a@x.com','张三',20)`)
	if err := execErr(t, s, `INSERT INTO users (id,email,name,age) VALUES ('u2','a@x.com','李四',30)`); err == nil || !strings.Contains(err.Error(), "unique constraint") {
		t.Fatalf("duplicate inside tx: err = %v", err)
	}
	mustExec(t, s, "ROLLBACK")
}

func TestCheckEnforced(t *testing.T) {
	s := constraintFixture(t)
	mustExec(t, s, `INSERT INTO users (id,email,name,age) VALUES ('u1','a@x.com','张三',0)`)
	if err := execErr(t, s, `INSERT INTO users (id,email,name,age) VALUES ('u2','b@x.com','李四',-1)`); err == nil || !strings.Contains(err.Error(), "check constraint") {
		t.Fatalf("negative age: err = %v", err)
	}
	if err := execErr(t, s, `UPDATE users SET age = -5 WHERE id = 'u1'`); err == nil || !strings.Contains(err.Error(), "check constraint") {
		t.Fatalf("UPDATE negative age: err = %v", err)
	}
}

func TestDescribeShowsConstraints(t *testing.T) {
	s := constraintFixture(t)
	r := mustExec(t, s, `DESCRIBE users`)
	var lines []string
	for i := range r.Rows {
		lines = append(lines, rowText(r, i))
	}
	joined := strings.Join(lines, ";")
	for _, want := range []string{"id|text|PRI||PRI", "email|text||email|UNI", "name|text|||NN", "age|int|||CHECK"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("DESCRIBE missing %q in %v", want, lines)
		}
	}
}

func TestAnalyzeAndExplain(t *testing.T) {
	s := joinFixture(t)
	mustExec(t, s, `ANALYZE`)
	sc, err := s.loadSchema("emps")
	if err != nil {
		t.Fatal(err)
	}
	if sc.RowCount != 4 {
		t.Fatalf("rowCount = %d, want 4", sc.RowCount)
	}
	if st := sc.Stats["dept_id"]; st.Distinct != 3 {
		t.Fatalf("dept_id distinct = %d, want 3 (d1,d2,'')", st.Distinct)
	}

	r := mustExec(t, s, `EXPLAIN SELECT e.name, d.name FROM emps e JOIN depts d ON e.dept_id = d.id WHERE d.city = '杭州'`)
	plan := planText(r)
	if !strings.Contains(plan, "IndexJoin") || !strings.Contains(plan, "按 d 主键探测") {
		t.Fatalf("plan should probe depts by primary key:\n%s", plan)
	}
	if !strings.Contains(plan, "est=4") {
		t.Fatalf("plan should carry analyzed row count for emps:\n%s", plan)
	}
	if !strings.Contains(plan, "Filter") {
		t.Fatalf("plan should show pushed-down filter:\n%s", plan)
	}

	// 没有统计信息时不编数字
	s2 := joinFixture(t)
	p2 := planText(mustExec(t, s2, `EXPLAIN SELECT name FROM emps`))
	if !strings.Contains(p2, "est=?") {
		t.Fatalf("without ANALYZE plan must show est=?, got:\n%s", p2)
	}
}

func planText(r *Result) string {
	var b strings.Builder
	for i := range r.Rows {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(r.Rows[i][0].Text())
	}
	return b.String()
}

func TestForeignKeyRestrict(t *testing.T) {
	s := New(newMemStore()).Session()
	mustExec(t, s, `CREATE TABLE dept (id TEXT PRIMARY KEY, name TEXT)`)
	mustExec(t, s, `CREATE TABLE emp (id TEXT PRIMARY KEY, name TEXT, dept_id TEXT REFERENCES dept(id))`)
	mustExec(t, s, `INSERT INTO dept (id,name) VALUES ('d1','技术部')`)
	mustExec(t, s, `INSERT INTO emp (id,name,dept_id) VALUES ('e1','张三','d1')`)

	// 子表插入不存在的父键要拦
	if err := execErr(t, s, `INSERT INTO emp (id,name,dept_id) VALUES ('e2','李四','d9')`); err == nil || !strings.Contains(err.Error(), "foreign key") {
		t.Fatalf("missing parent: err = %v", err)
	}
	// NULL 允许
	mustExec(t, s, `INSERT INTO emp (id,name,dept_id) VALUES ('e3','王五',NULL)`)
	// 父表删除被引用时要拦
	if err := execErr(t, s, `DELETE FROM dept WHERE id = 'd1'`); err == nil || !strings.Contains(err.Error(), "RESTRICT") {
		t.Fatalf("delete parent: err = %v", err)
	}
	// 子行删掉后父行可以删
	mustExec(t, s, `DELETE FROM emp WHERE id = 'e1'`)
	mustExec(t, s, `DELETE FROM dept WHERE id = 'd1'`)

	// 改子表外键列也要校验
	mustExec(t, s, `INSERT INTO dept (id,name) VALUES ('d2','市场部')`)
	mustExec(t, s, `INSERT INTO emp (id,name,dept_id) VALUES ('e4','赵六','d2')`)
	if err := execErr(t, s, `UPDATE emp SET dept_id = 'd7' WHERE id = 'e4'`); err == nil || !strings.Contains(err.Error(), "foreign key") {
		t.Fatalf("update to bad parent: err = %v", err)
	}
	// 建表时引用不存在的表要拦
	if err := execErr(t, s, `CREATE TABLE x (id TEXT PRIMARY KEY, y TEXT REFERENCES nope(id))`); err == nil || !strings.Contains(err.Error(), "unknown table") {
		t.Fatalf("bad ref table: err = %v", err)
	}
	// 引用非唯一列要拦
	mustExec(t, s, `CREATE TABLE t2 (id TEXT PRIMARY KEY, label TEXT)`)
	if err := execErr(t, s, `CREATE TABLE x2 (id TEXT PRIMARY KEY, l TEXT REFERENCES t2(label))`); err == nil || !strings.Contains(err.Error(), "uniquely indexed") {
		t.Fatalf("non unique ref: err = %v", err)
	}
}
