package sqlcore

import (
	"strings"
	"testing"
)

// ---------- CTE ----------

func TestCTEBasic(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `WITH d AS (SELECT dept_id, COUNT(*) AS n FROM emps GROUP BY dept_id)
		SELECT dept_id, n FROM d WHERE n > 1 ORDER BY dept_id`)
	checkRows(t, r, "d1|2")
}

func TestCTEChainAndJoin(t *testing.T) {
	s := joinFixture(t)
	// 第二条 CTE 引用第一条；主体里再把 CTE 当表 JOIN
	r := mustExec(t, s, `WITH big AS (SELECT dept_id, COUNT(*) AS n FROM emps GROUP BY dept_id),
		sel AS (SELECT dept_id FROM big WHERE n >= 2)
		SELECT d.name, e.name FROM depts d JOIN emps e ON e.dept_id = d.id
		JOIN sel ON sel.dept_id = d.id ORDER BY e.name`)
	checkRows(t, r, "技术部|张三", "技术部|李四")

	// 列名列表
	r2 := mustExec(t, s, `WITH x(a, b) AS (SELECT id, name FROM depts) SELECT a FROM x ORDER BY a`)
	checkRows(t, r2, "d1", "d2", "d3")
}

func TestCTEReusedTwice(t *testing.T) {
	s := joinFixture(t)
	// 同一条 CTE 被引用两次（自连接）：物化一次、用两次
	r := mustExec(t, s, `WITH e AS (SELECT id, dept_id FROM emps)
		SELECT COUNT(*) FROM e a JOIN e b ON a.dept_id = b.dept_id`)
	checkRows(t, r, "6")
}

func TestCTERejectsWriteToCTE(t *testing.T) {
	s := joinFixture(t)
	// CTE 是查询里的临时结果，不能当表改
	if err := execErr(t, s, `WITH t AS (SELECT id FROM depts) DELETE FROM t`); !strings.Contains(err.Error(), "CTE") {
		t.Fatalf("err = %v", err)
	}
	// 自引用但没写 RECURSIVE -> 明确提示
	if err := execErr(t, s, `WITH t AS (SELECT 1 UNION ALL SELECT 1 FROM t) SELECT * FROM t`); !strings.Contains(err.Error(), "RECURSIVE") {
		t.Fatalf("err = %v", err)
	}
}

func TestRecursiveCTE(t *testing.T) {
	s := joinFixture(t)
	// 计数到 5
	r := mustExec(t, s, `WITH RECURSIVE t(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM t WHERE n < 5)
		SELECT n FROM t ORDER BY n`)
	checkRows(t, r, "1", "2", "3", "4", "5")

	// UNION（去重）能终止环：沿 parent_id 往上爬，遇到重复即停
	mustExec(t, s, `CREATE TABLE chain (id TEXT PRIMARY KEY, up TEXT)`)
	mustExec(t, s, `INSERT INTO chain (id,up) VALUES ('a','b'), ('b','c'), ('c','a')`)
	r2 := mustExec(t, s, `WITH RECURSIVE walk(id) AS (SELECT 'a' UNION SELECT c.up FROM chain c JOIN walk w ON c.id = w.id)
		SELECT id FROM walk ORDER BY id`)
	checkRows(t, r2, "a", "b", "c")

	// 递归 CTE 参与 JOIN
	r3 := mustExec(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3)
		SELECT n.i, d.id FROM n CROSS JOIN depts d WHERE d.id = 'd1' ORDER BY n.i`)
	checkRows(t, r3, "1|d1", "2|d1", "3|d1")

	// 对递归 CTE 做 COUNT(*) 必须走物化结果，不能被「引擎计数快路径」截胡
	r4 := mustExec(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 10) SELECT COUNT(*) FROM n`)
	checkRows(t, r4, "10")

	// 递归次数上限：写死的死循环必须报错而不是卡住
	err := execErr(t, s, `WITH RECURSIVE inf(n) AS (SELECT 1 UNION ALL SELECT n FROM inf) SELECT COUNT(*) FROM inf`)
	if !strings.Contains(err.Error(), "recursive") {
		t.Fatalf("err = %v", err)
	}
}

// 字符串连接 `||`
func TestStringConcat(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT 'a' || 'b' AS c, name || '/' || id AS combo FROM depts WHERE id = 'd1'`)
	checkRows(t, r, "ab|技术部/d1")
	// NULL 参与连接结果为 NULL
	checkRows(t, mustExec(t, s, `SELECT 'x' || NULL AS c`), "NULL")
}

// WITH 主体可以是 DML，CTE 在它的子查询里可见
func TestWithDMLBody(t *testing.T) {
	s := joinFixture(t)
	mustExec(t, s, `WITH big AS (SELECT dept_id FROM emps GROUP BY dept_id HAVING COUNT(*) >= 2)
		DELETE FROM emps WHERE dept_id IN (SELECT dept_id FROM big)`)
	r := mustExec(t, s, `SELECT id FROM emps ORDER BY id`)
	checkRows(t, r, "e3", "e4")

	mustExec(t, s, `WITH d AS (SELECT 'd9' AS id) INSERT INTO depts (id, name) SELECT id, '新部门' FROM d`)
	r2 := mustExec(t, s, `SELECT name FROM depts WHERE id = 'd9'`)
	checkRows(t, r2, "新部门")
}

// ---------- UNION ----------

func TestUnionAllAndDistinct(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT dept_id FROM emps WHERE dept_id = 'd1'
		UNION SELECT dept_id FROM emps WHERE salary > 24000 ORDER BY 1`)
	checkRows(t, r, "d1", "d2")

	r2 := mustExec(t, s, `SELECT dept_id FROM emps UNION ALL SELECT dept_id FROM emps ORDER BY 1`)
	checkRows(t, r2, "", "", "d1", "d1", "d1", "d1", "d2", "d2")

	r3 := mustExec(t, s, `SELECT id FROM depts UNION SELECT id FROM orders ORDER BY id`)
	if len(r3.Rows) != 7 {
		t.Fatalf("want 7 distinct ids, got %d", len(r3.Rows))
	}
}

func TestUnionInSubqueryAndDerived(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT name FROM emps WHERE id IN (SELECT id FROM emps WHERE salary > 24000
		UNION SELECT emp_id FROM orders WHERE amount = 400) ORDER BY name`)
	checkRows(t, r, "张三", "王五")

	r2 := mustExec(t, s, `SELECT COUNT(*) FROM (SELECT id FROM depts UNION ALL SELECT id FROM orders) u`)
	checkRows(t, r2, "7")
}

func TestUnionColumnCountMismatch(t *testing.T) {
	s := joinFixture(t)
	err := execErr(t, s, `SELECT id FROM depts UNION SELECT id, name FROM depts`)
	if !strings.Contains(err.Error(), "same number of columns") {
		t.Fatalf("err = %v", err)
	}
}

// ---------- COUNT(DISTINCT) ----------

func TestCountDistinct(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT COUNT(DISTINCT dept_id) FROM emps`)
	checkRows(t, r, "3") // d1, d2, '' 三个不同的非 NULL 值
	r2 := mustExec(t, s, `SELECT COUNT(DISTINCT status), COUNT(status) FROM orders`)
	checkRows(t, r2, "2|4")
	r3 := mustExec(t, s, `SELECT dept_id, COUNT(DISTINCT salary) AS n FROM emps GROUP BY dept_id ORDER BY dept_id`)
	checkRows(t, r3, "|1", "d1|2", "d2|1")
}

// ---------- LAG / LEAD / 命名窗口 / 帧 ----------

func TestLagLead(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT name, LAG(salary) OVER (PARTITION BY dept_id ORDER BY salary) AS prev,
		LEAD(salary, 1, 0) OVER (PARTITION BY dept_id ORDER BY salary) AS next FROM emps
		WHERE dept_id = 'd1' ORDER BY salary`)
	checkRows(t, r, "李四|NULL|30000", "张三|20000|0")
}

func TestNamedWindow(t *testing.T) {
	s := joinFixture(t)
	r := mustExec(t, s, `SELECT name, ROW_NUMBER() OVER w AS rn, SUM(salary) OVER w AS cum FROM emps
		WHERE dept_id = 'd1' WINDOW w AS (PARTITION BY dept_id ORDER BY salary) ORDER BY salary`)
	checkRows(t, r, "李四|1|20000", "张三|2|50000")
}

func TestWindowFrames(t *testing.T) {
	s := joinFixture(t)
	// ROWS 1 PRECEDING → CURRENT ROW：滑动窗口
	r := mustExec(t, s, `SELECT salary, SUM(salary) OVER (ORDER BY salary ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) AS s
		FROM emps WHERE dept_id = 'd1' ORDER BY salary`)
	checkRows(t, r, "20000|20000", "30000|50000")

	// 整个分区
	r2 := mustExec(t, s, `SELECT salary, SUM(salary) OVER (ORDER BY salary ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) AS s
		FROM emps WHERE dept_id = 'd1' ORDER BY salary`)
	checkRows(t, r2, "20000|50000", "30000|50000")

	// 当前行到下一行
	r3 := mustExec(t, s, `SELECT salary, SUM(salary) OVER (ORDER BY salary ROWS BETWEEN CURRENT ROW AND 1 FOLLOWING) AS s
		FROM emps WHERE dept_id = 'd1' ORDER BY salary`)
	checkRows(t, r3, "20000|50000", "30000|30000")

	// 空帧：1 PRECEDING AND 1 PRECEDING 在首行为空 → COUNT 为 0
	r4 := mustExec(t, s, `SELECT salary, COUNT(*) OVER (ORDER BY salary ROWS BETWEEN 1 PRECEDING AND 1 PRECEDING) AS c
		FROM emps WHERE dept_id = 'd1' ORDER BY salary`)
	checkRows(t, r4, "20000|0", "30000|1")

	// RANGE 带偏移（值域帧）：窗口内是「排序键落在 [当前值-k, 当前值] 的行」
	r5 := mustExec(t, s, `SELECT salary, SUM(salary) OVER (ORDER BY salary RANGE BETWEEN 5 PRECEDING AND CURRENT ROW) AS s
		FROM emps WHERE dept_id = 'd1' ORDER BY salary`)
	checkRows(t, r5, "20000|20000", "30000|30000")

	r6 := mustExec(t, s, `SELECT salary, SUM(salary) OVER (ORDER BY salary RANGE BETWEEN 10000 PRECEDING AND CURRENT ROW) AS s
		FROM emps WHERE dept_id = 'd1' ORDER BY salary`)
	checkRows(t, r6, "20000|20000", "30000|50000")

	// 降序：PRECEDING 是「值更大」的那一侧
	r7 := mustExec(t, s, `SELECT salary, SUM(salary) OVER (ORDER BY salary DESC RANGE BETWEEN 10000 PRECEDING AND CURRENT ROW) AS s
		FROM emps WHERE dept_id = 'd1' ORDER BY salary DESC`)
	checkRows(t, r7, "30000|30000", "20000|50000")

	// 双侧偏移 + 并列行整组进出
	mustExec(t, s, `INSERT INTO emps (id,name,dept_id,salary) VALUES ('e6','周八','d1',25000)`)
	r8 := mustExec(t, s, `SELECT salary, COUNT(*) OVER (ORDER BY salary RANGE BETWEEN 5000 PRECEDING AND 5000 FOLLOWING) AS c
		FROM emps WHERE dept_id = 'd1' ORDER BY salary`)
	checkRows(t, r8, "20000|2", "25000|3", "30000|2")
	mustExec(t, s, `DELETE FROM emps WHERE id = 'e6'`)

	// 多列排序键 + RANGE 偏移：没有可定义的值域，明确报错
	if err := execErr(t, s, `SELECT SUM(salary) OVER (ORDER BY salary, id RANGE BETWEEN 5 PRECEDING AND CURRENT ROW) FROM emps`); !strings.Contains(err.Error(), "single numeric") {
		t.Fatalf("err = %v", err)
	}
	// 文本键 + RANGE 偏移：没有加减语义，明确报错
	if err := execErr(t, s, `SELECT COUNT(*) OVER (ORDER BY name RANGE BETWEEN 1 PRECEDING AND CURRENT ROW) FROM emps`); !strings.Contains(err.Error(), "numeric") {
		t.Fatalf("err = %v", err)
	}
}

func TestWindowRangePeers(t *testing.T) {
	s := joinFixture(t)
	mustExec(t, s, `INSERT INTO emps (id,name,dept_id,salary) VALUES ('e5','孙七','d1',20000)`)
	// RANGE + CURRENT ROW：并列行共享同一帧（20000 有两个行）
	r := mustExec(t, s, `SELECT salary, COUNT(*) OVER (ORDER BY salary RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS c
		FROM emps WHERE dept_id = 'd1' ORDER BY salary, id`)
	checkRows(t, r, "20000|2", "20000|2", "30000|3")
}

// ---------- ALTER TABLE ----------

func TestAlterTableColumns(t *testing.T) {
	s := joinFixture(t)
	mustExec(t, s, `ALTER TABLE emps ADD COLUMN level INT`)
	r := mustExec(t, s, `SELECT level FROM emps WHERE id = 'e1'`)
	checkRows(t, r, "NULL")

	mustExec(t, s, `UPDATE emps SET level = 3 WHERE id = 'e1'`)
	checkRows(t, mustExec(t, s, `SELECT level FROM emps WHERE id = 'e1'`), "3")

	mustExec(t, s, `ALTER TABLE emps RENAME COLUMN level TO lvl`)
	checkRows(t, mustExec(t, s, `SELECT lvl FROM emps WHERE id = 'e1'`), "3")

	mustExec(t, s, `ALTER TABLE emps DROP COLUMN lvl`)
	if err := execErr(t, s, `SELECT lvl FROM emps`); !strings.Contains(err.Error(), "lvl") {
		t.Fatalf("err = %v", err)
	}
	// 行还在
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM emps`), "4")
}

func TestAlterTableRenameTable(t *testing.T) {
	s := joinFixture(t)
	mustExec(t, s, `ALTER TABLE orders RENAME TO bills`)
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM bills`), "4")
	if err := execErr(t, s, `SELECT COUNT(*) FROM orders`); err == nil {
		t.Fatal("old table name must stop working")
	}
}

func TestAlterTableGuards(t *testing.T) {
	s := joinFixture(t)
	// 删主键列
	if err := execErr(t, s, `ALTER TABLE emps DROP COLUMN id`); !strings.Contains(err.Error(), "primary key") {
		t.Fatalf("err = %v", err)
	}
	// 非空表加 NOT NULL 列
	if err := execErr(t, s, `ALTER TABLE emps ADD COLUMN must TEXT NOT NULL`); !strings.Contains(err.Error(), "NOT NULL") {
		t.Fatalf("err = %v", err)
	}
}

// ---------- 保存点 ----------

func TestSavepoint(t *testing.T) {
	s := joinFixture(t)
	mustExec(t, s, `BEGIN`)
	mustExec(t, s, `INSERT INTO depts (id,name) VALUES ('d9','临时部')`)
	mustExec(t, s, `SAVEPOINT sp1`)
	mustExec(t, s, `INSERT INTO depts (id,name) VALUES ('d10','临时二部')`)
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM depts`), "5")

	mustExec(t, s, `ROLLBACK TO SAVEPOINT sp1`)
	checkRows(t, mustExec(t, s, `SELECT id FROM depts ORDER BY id`), "d1", "d2", "d3", "d9")

	mustExec(t, s, `RELEASE SAVEPOINT sp1`)
	mustExec(t, s, `COMMIT`)
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM depts`), "4")
}

func TestSavepointOutsideTx(t *testing.T) {
	s := joinFixture(t)
	if err := execErr(t, s, `SAVEPOINT x`); !strings.Contains(err.Error(), "transaction") {
		t.Fatalf("err = %v", err)
	}
}

// ---------- 多列外键 / 级联 ----------

func fkFixture(t *testing.T) *Session {
	t.Helper()
	s := New(newMemStore()).Session()
	mustExec(t, s, `CREATE TABLE accounts (id TEXT PRIMARY KEY, tenant TEXT NOT NULL)`)
	mustExec(t, s, `CREATE UNIQUE INDEX accounts_tenant_id ON accounts (tenant, id)`)
	mustExec(t, s, `CREATE TABLE posts (
		id TEXT PRIMARY KEY,
		tenant TEXT NOT NULL,
		account_id TEXT NOT NULL,
		title TEXT,
		CONSTRAINT posts_acc_fk FOREIGN KEY (tenant, account_id) REFERENCES accounts (tenant, id) ON DELETE CASCADE)`)
	mustExec(t, s, `CREATE TABLE logs (id TEXT PRIMARY KEY, tenant TEXT, account_id TEXT,
		FOREIGN KEY (tenant, account_id) REFERENCES accounts (tenant, id) ON DELETE SET NULL)`)
	mustExec(t, s, `INSERT INTO accounts (id,tenant) VALUES ('a1','t1'), ('a2','t2')`)
	mustExec(t, s, `INSERT INTO posts (id,tenant,account_id,title) VALUES ('p1','t1','a1','x'), ('p2','t1','a1','y')`)
	mustExec(t, s, `INSERT INTO logs (id,tenant,account_id) VALUES ('l1','t1','a1')`)
	return s
}

func TestMultiColumnForeignKey(t *testing.T) {
	s := fkFixture(t)
	// 合法插入
	mustExec(t, s, `INSERT INTO posts (id,tenant,account_id,title) VALUES ('p3','t2','a2','z')`)
	// 组合不匹配：t2 + a1 在父表里不存在
	err := execErr(t, s, `INSERT INTO posts (id,tenant,account_id,title) VALUES ('p4','t2','a1','bad')`)
	if !strings.Contains(err.Error(), "foreign key") {
		t.Fatalf("err = %v", err)
	}
}

func TestForeignKeyCascadeDelete(t *testing.T) {
	s := fkFixture(t)
	mustExec(t, s, `DELETE FROM accounts WHERE id = 'a1'`)
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM posts`), "0")
	// SET NULL：logs 的外键列被置空，行还在
	checkRows(t, mustExec(t, s, `SELECT id, tenant, account_id FROM logs`), "l1|NULL|NULL")
}

func TestForeignKeyRestrictStillBlocks(t *testing.T) {
	s := joinFixture(t)
	mustExec(t, s, `CREATE TABLE tasks (id TEXT PRIMARY KEY, dept_id TEXT REFERENCES depts(id))`)
	mustExec(t, s, `INSERT INTO tasks (id,dept_id) VALUES ('t1','d1')`)
	err := execErr(t, s, `DELETE FROM depts WHERE id = 'd1'`)
	if !strings.Contains(err.Error(), "RESTRICT") {
		t.Fatalf("err = %v", err)
	}
}

// ---------- 优化器 ----------

func TestOptimizerReordersJoins(t *testing.T) {
	s := joinFixture(t)
	// 书写顺序是「大表先连小表」，最优应把过滤后的 orders 提前
	plan := mustExec(t, s, `EXPLAIN SELECT e.name FROM emps e JOIN depts d ON e.dept_id = d.id JOIN orders o ON o.emp_id = e.id WHERE o.amount = 400`)
	var text []string
	for _, row := range plan.Rows {
		text = append(text, row[0].Text())
	}
	joined := strings.Join(text, "\n")
	if !strings.Contains(joined, "JoinOrder") {
		t.Fatalf("plan lacks JoinOrder:\n%s", joined)
	}
	if !strings.Contains(joined, "cost=") {
		t.Fatalf("plan lacks cost:\n%s", joined)
	}
	// 结果仍必须是正确的
	r := mustExec(t, s, `SELECT e.name FROM emps e JOIN depts d ON e.dept_id = d.id JOIN orders o ON o.emp_id = e.id WHERE o.amount = 400`)
	checkRows(t, r, "王五")
}

func TestOptimizerKeepsOuterJoinOrder(t *testing.T) {
	s := joinFixture(t)
	plan := mustExec(t, s, `EXPLAIN SELECT e.name FROM depts d LEFT JOIN emps e ON e.dept_id = d.id`)
	var text []string
	for _, row := range plan.Rows {
		text = append(text, row[0].Text())
	}
	joined := strings.Join(text, "\n")
	if !strings.Contains(joined, "保持书写顺序") {
		t.Fatalf("outer join order must be fixed:\n%s", joined)
	}
}

func TestJoinReorderKeepsResults(t *testing.T) {
	s := joinFixture(t)
	// 四表：不同书写顺序必须得到同一结果
	q := func(order string) []string {
		var sql string
		switch order {
		case "a":
			sql = `SELECT COUNT(*) FROM emps e JOIN depts d ON e.dept_id = d.id JOIN orders o ON o.emp_id = e.id`
		case "b":
			sql = `SELECT COUNT(*) FROM orders o JOIN emps e ON o.emp_id = e.id JOIN depts d ON e.dept_id = d.id`
		}
		r := mustExec(t, s, sql)
		return []string{rowText(r, 0)}
	}
	if a, b := q("a"), q("b"); a[0] != b[0] {
		t.Fatalf("join order changed the result: %v vs %v", a, b)
	}
}

// ---------- DEFAULT ----------

func TestColumnDefault(t *testing.T) {
	s := joinFixture(t)
	mustExec(t, s, `CREATE TABLE dflt (id TEXT PRIMARY KEY, n INT DEFAULT 7, tag TEXT DEFAULT 'x')`)
	// 不写这两列 -> 用 DEFAULT
	mustExec(t, s, `INSERT INTO dflt (id) VALUES ('a')`)
	// 显式写 NULL -> 保持 NULL，DEFAULT 不覆盖；没写的列照旧用 DEFAULT
	mustExec(t, s, `INSERT INTO dflt (id, n) VALUES ('b', NULL)`)
	r := mustExec(t, s, `SELECT id, n, tag FROM dflt ORDER BY id`)
	checkRows(t, r, "a|7|x", "b|NULL|x")
}

func TestAlterAddColumnWithDefaultBackfills(t *testing.T) {
	s := joinFixture(t)
	mustExec(t, s, `ALTER TABLE emps ADD COLUMN level INT DEFAULT 3 NOT NULL`)
	r := mustExec(t, s, `SELECT name, level FROM emps ORDER BY name`)
	for _, row := range r.Rows {
		if row[1].Text() != "3" {
			t.Fatalf("%v level = %v, want 3", row[0], row[1])
		}
	}
	// 新插入的行也走 DEFAULT
	mustExec(t, s, `INSERT INTO emps (id, dept_id, name, salary) VALUES ('e9','d1','钱七',1)`)
	r2 := mustExec(t, s, `SELECT level FROM emps WHERE id = 'e9'`)
	if r2.Rows[0][0].Text() != "3" {
		t.Fatalf("new row level = %v", r2.Rows[0][0])
	}
}

// WHERE 里的 IS NULL 不能下推到外连接的基础扫描里（否则会挑不出补空行）。
func TestOuterJoinWhereNullNotPushedDown(t *testing.T) {
	s := joinFixture(t)
	// fixture 里 d3 没有员工（赵六的 dept_id 是空串），它必须被挑出来
	r := mustExec(t, s, `SELECT p.id FROM depts p FULL JOIN emps e ON e.dept_id = p.id WHERE e.id IS NULL ORDER BY p.id`)
	checkRows(t, r, "d3")

	r2 := mustExec(t, s, `SELECT p.id FROM depts p LEFT JOIN emps e ON e.dept_id = p.id WHERE e.id IS NULL ORDER BY p.id`)
	checkRows(t, r2, "d3")

	// 再造一个没有员工的部门，两次查询都要同时挑出 d3 和 d9
	mustExec(t, s, `INSERT INTO depts (id, name) VALUES ('d9','空部门')`)
	r3 := mustExec(t, s, `SELECT p.id FROM depts p LEFT JOIN emps e ON e.dept_id = p.id WHERE e.id IS NULL ORDER BY p.id`)
	checkRows(t, r3, "d3", "d9")
	r4 := mustExec(t, s, `SELECT p.id FROM depts p FULL JOIN emps e ON e.dept_id = p.id WHERE e.id IS NULL ORDER BY p.id`)
	checkRows(t, r4, "d3", "d9")
	// 内连接里的 IS NULL 照旧可用（下推是安全的）
	r5 := mustExec(t, s, `SELECT p.id FROM depts p JOIN emps e ON e.dept_id = p.id WHERE e.id IS NULL`)
	checkRows(t, r5)
}

// ---------- 关联 UNION 子查询 ----------

func TestCorrelatedUnionSubquery(t *testing.T) {
	s := joinFixture(t)
	// 两段都按外层这一行绑定；UNION 的 ORDER BY + LIMIT 取最大的一段
	r := mustExec(t, s, `SELECT d.id, (SELECT COUNT(*) FROM emps e WHERE e.dept_id = d.id
		UNION ALL SELECT 0 ORDER BY 1 DESC LIMIT 1) AS c FROM depts d ORDER BY d.id`)
	checkRows(t, r, "d1|2", "d2|1", "d3|0")
}

// ---------- ON DELETE SET DEFAULT ----------

func TestForeignKeySetDefault(t *testing.T) {
	s := New(newMemStore()).Session()
	mustExec(t, s, `CREATE TABLE acc (id TEXT PRIMARY KEY, tenant TEXT NOT NULL)`)
	mustExec(t, s, `CREATE UNIQUE INDEX acc_t ON acc (tenant, id)`)
	mustExec(t, s, `INSERT INTO acc (id,tenant) VALUES ('a1','t1'), ('a9','t1')`)
	mustExec(t, s, `CREATE TABLE post (id TEXT PRIMARY KEY, tenant TEXT NOT NULL DEFAULT 't1',
		acc TEXT NOT NULL DEFAULT 'a9',
		CONSTRAINT post_fk FOREIGN KEY (tenant, acc) REFERENCES acc (tenant, id) ON DELETE SET DEFAULT)`)
	mustExec(t, s, `INSERT INTO post (id,tenant,acc) VALUES ('p1','t1','a1')`)
	mustExec(t, s, `DELETE FROM acc WHERE id = 'a1'`)
	r := mustExec(t, s, `SELECT id, acc FROM post`)
	checkRows(t, r, "p1|a9")

	// 默认值指回被删的那一行 -> 当场报错，不留悬空引用
	mustExec(t, s, `CREATE TABLE post2 (id TEXT PRIMARY KEY, tenant TEXT NOT NULL DEFAULT 't1',
		acc TEXT NOT NULL DEFAULT 'a1',
		FOREIGN KEY (tenant, acc) REFERENCES acc (tenant, id) ON DELETE SET DEFAULT)`)
	mustExec(t, s, `INSERT INTO post2 (id,tenant,acc) VALUES ('q1','t1','a9')`)
	err := execErr(t, s, `DELETE FROM acc WHERE id = 'a9'`)
	if !strings.Contains(err.Error(), "SET DEFAULT") {
		t.Fatalf("err = %v", err)
	}
}

// ---------- DEFERRABLE INITIALLY DEFERRED ----------

func TestForeignKeyDeferrable(t *testing.T) {
	s := joinFixture(t)
	mustExec(t, s, `CREATE TABLE pdef (id TEXT PRIMARY KEY)`)
	mustExec(t, s, `CREATE TABLE cdef (
		id TEXT PRIMARY KEY,
		pid TEXT,
		FOREIGN KEY (pid) REFERENCES pdef (id) DEFERRABLE INITIALLY DEFERRED
	)`)
	// 先插子行、后插父行：延迟到 COMMIT 才检查，顺序反了也能过
	qs := func(sql string) (*Result, error) { return s.Exec(sql, nil) }
	if _, err := qs(`BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := qs(`INSERT INTO cdef (id, pid) VALUES ('c1', 'p1')`); err != nil {
		t.Fatalf("deferred insert should not fail immediately: %v", err)
	}
	if _, err := qs(`INSERT INTO pdef (id) VALUES ('p1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := qs(`COMMIT`); err != nil {
		t.Fatalf("commit should pass: %v", err)
	}
	checkRows(t, mustExec(t, s, `SELECT id FROM cdef`), "c1")

	// 留下悬空引用：COMMIT 必须报错，并且整笔回滚
	if _, err := qs(`BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := qs(`INSERT INTO cdef (id, pid) VALUES ('c2', 'missing')`); err != nil {
		t.Fatalf("deferred insert should not fail immediately: %v", err)
	}
	_, err := qs(`COMMIT`)
	if err == nil || !strings.Contains(err.Error(), "COMMIT") {
		t.Fatalf("commit should fail on dangling fk, got %v", err)
	}
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM cdef`), "1")

	// NOT DEFERRABLE：当场报错
	mustExec(t, s, `CREATE TABLE cnow (id TEXT PRIMARY KEY, pid TEXT REFERENCES pdef (id))`)
	err = execErr(t, s, `INSERT INTO cnow (id, pid) VALUES ('x', 'nope')`)
	if !strings.Contains(err.Error(), "foreign key") {
		t.Fatalf("err = %v", err)
	}
	// 自动提交下写了 DEFERRABLE 也没得延迟，同样当场报错（与 PG 一致）
	mustExec(t, s, `CREATE TABLE cauto (id TEXT PRIMARY KEY, pid TEXT REFERENCES pdef (id) DEFERRABLE INITIALLY DEFERRED)`)
	err = execErr(t, s, `INSERT INTO cauto (id, pid) VALUES ('y', 'nope')`)
	if !strings.Contains(err.Error(), "foreign key") {
		t.Fatalf("err = %v", err)
	}
}
