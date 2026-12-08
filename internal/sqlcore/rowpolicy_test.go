package sqlcore

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/policy"
)

// openPolicyDB 建一个带策略的内存库：docs 是被保护的表，acl/allowed 是策略子查询要读的表。
func openPolicyDB(t *testing.T, expr string) *Session {
	t.Helper()
	base := newMemStore()
	setup := New(base).Session()
	for _, q := range []string{
		"CREATE TABLE docs (id TEXT PRIMARY KEY, dept INT, owner TEXT, amount INT, budget INT, status TEXT)",
		"CREATE TABLE acl (id TEXT PRIMARY KEY, uid TEXT, dept INT)",
		"CREATE TABLE allowed (id TEXT PRIMARY KEY, dept INT)",
		"INSERT INTO docs (id, dept, owner, amount, budget, status) VALUES ('d1', 3, 'me', 100, 500, 'PAID')",
		"INSERT INTO docs (id, dept, owner, amount, budget, status) VALUES ('d2', 3, 'you', 900, 500, 'draft')",
		"INSERT INTO docs (id, dept, owner, amount, budget, status) VALUES ('d3', 4, 'me', 100, 500, 'paid')",
		"INSERT INTO docs (id, dept, owner, amount, budget, status) VALUES ('d4', 5, 'x', 100, 50, 'paid')",
		"INSERT INTO acl (id, uid, dept) VALUES ('a1', 'd1', 3)",
		"INSERT INTO acl (id, uid, dept) VALUES ('a2', 'd3', 4)",
		"INSERT INTO allowed (id, dept) VALUES ('x1', 3)",
	} {
		if _, err := setup.Exec(q, nil); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
	}
	pol := policy.Policy{Rows: []policy.RowRule{{Table: "docs", Expr: expr}}}
	ps := NewPolicyStore(base, pol)
	return New(ps).Session()
}

func idsOf(t *testing.T, s *Session, sql string) []string {
	t.Helper()
	res, err := s.Exec(sql, nil)
	if err != nil {
		t.Fatalf("%q: %v", sql, err)
	}
	var out []string
	// 结果列：第一列就是 id（查询都写 SELECT id）
	for _, r := range res.Rows {
		if len(r) > 0 {
			out = append(out, r[0].Text())
		}
	}
	return out
}

func TestRowPolicyExpr(t *testing.T) {
	cases := []struct {
		expr string
		sql  string
		want []string
	}{
		// 跨列 OR
		{"dept = 3 OR owner = 'me'", "SELECT id FROM docs", []string{"d1", "d2", "d3"}},
		// 列与列比较（amount <= budget）：d2 超标被挡，d4 也超标
		{"amount <= budget", "SELECT id FROM docs", []string{"d1", "d3"}},
		// 函数：lower() 把状态归一
		{"lower(status) = 'paid'", "SELECT id FROM docs", []string{"d1", "d3", "d4"}},
		// 函数 + 算术
		{"amount * 2 <= budget", "SELECT id FROM docs", []string{"d1", "d3"}},
		// 取单行也要过策略：d2 不属于自己 → 404 语义（ErrNotFound）
		{"dept = 3 OR owner = 'me'", "SELECT id FROM docs WHERE id = 'd1'", []string{"d1"}},
		// 不关联子查询：只允许 allowed 里列出的部门
		{"dept IN (SELECT dept FROM allowed)", "SELECT id FROM docs", []string{"d1", "d2"}},
		// 关联子查询：EXISTS 依赖当前行（docs.id = acl.uid）
		{"EXISTS (SELECT 1 FROM acl WHERE acl.uid = docs.id)", "SELECT id FROM docs", []string{"d1", "d3"}},
	}
	for _, c := range cases {
		s := openPolicyDB(t, c.expr)
		got := idsOf(t, s, c.sql)
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Fatalf("expr %q: got %v, want %v", c.expr, got, c.want)
		}
	}
}

func TestRowPolicyExprScopedGet(t *testing.T) {
	s := openPolicyDB(t, "dept = 3")
	// d3 不在策略内：按「不存在」返回，不泄漏它存在
	if _, err := s.Exec("SELECT id FROM docs WHERE id = 'd3'", nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	res, err := s.Exec("SELECT id FROM docs WHERE id = 'd3'", nil)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("row outside policy leaked: %v", res.Rows)
	}
}

func TestRowPolicyExprWrite(t *testing.T) {
	s := openPolicyDB(t, "dept = 3 AND amount <= budget")
	// 允许：dept=3 且 amount<=budget
	if _, err := s.Exec("INSERT INTO docs (id, dept, owner, amount, budget, status) VALUES ('n1', 3, 'me', 10, 20, 'ok')", nil); err != nil {
		t.Fatalf("insert inside policy: %v", err)
	}
	// 拒绝：dept=9
	if _, err := s.Exec("INSERT INTO docs (id, dept, owner, amount, budget, status) VALUES ('n2', 9, 'me', 10, 20, 'ok')", nil); err == nil {
		t.Fatal("insert outside policy must fail")
	} else if !strings.Contains(err.Error(), "outside your key policy") {
		t.Fatalf("wrong error: %v", err)
	}
	// 拒绝：amount 超预算（跨列条件也要在写路径生效）
	if _, err := s.Exec("INSERT INTO docs (id, dept, owner, amount, budget, status) VALUES ('n3', 3, 'me', 999, 20, 'ok')", nil); err == nil {
		t.Fatal("cross-column violation on write must fail")
	}
	// 拒绝：把允许的行改成不允许（UPDATE 后行会跑出策略）
	if _, err := s.Exec("UPDATE docs SET dept = 9 WHERE id = 'd1'", nil); err == nil {
		t.Fatal("update moving row out of policy must fail")
	}
}

func TestCheckPolicyExpr(t *testing.T) {
	ok := []string{
		"dept = 3",
		"dept = 3 OR owner = 'me'",
		"lower(status) = 'paid'",
		"amount BETWEEN 1 AND 100",
		"note IS NULL",
		"NOT (dept = 3)",
		"id IN (SELECT id FROM allowed)",
		"owner LIKE 'a%'",
	}
	for _, e := range ok {
		if _, err := CheckPolicyExpr(e); err != nil {
			t.Fatalf("%q should be accepted: %v", e, err)
		}
	}
	bad := []string{
		"",             // 空
		"1",            // 不是布尔条件
		"amount",       // 不是布尔条件
		"$1 = 1",       // 占位符
		"count(*) > 0", // 聚合
		"dept = ",      // 语法错
		"dept = 3 AND", // 语法错
	}
	for _, e := range bad {
		if _, err := CheckPolicyExpr(e); err == nil {
			t.Fatalf("%q should be rejected", e)
		}
	}
}

func TestExprTables(t *testing.T) {
	got, err := ExprTables("dept IN (SELECT dept FROM allowed) AND EXISTS (SELECT 1 FROM acl WHERE acl.uid = id)")
	if err != nil {
		t.Fatalf("ExprTables: %v", err)
	}
	if strings.Join(got, ",") != "allowed,acl" {
		t.Fatalf("got %v", got)
	}
	if got, err := ExprTables("dept = 3"); err != nil || len(got) != 0 {
		t.Fatalf("plain expression: %v %v", got, err)
	}
}

// TestScalarFuncs 校验新增标量函数的实际取值（它们是策略表达式的语义基础）。
func TestScalarFuncs(t *testing.T) {
	s := New(newMemStore()).Session()
	cases := []struct {
		sql  string
		want string
	}{
		{"SELECT lower('AbC')", "abc"},
		{"SELECT upper('AbC')", "ABC"},
		{"SELECT length('中文ab')", "4"},
		{"SELECT trim('  x  ')", "x"},
		{"SELECT abs(-5)", "5"},
		{"SELECT round(3.14159, 2)", "3.14"},
		{"SELECT concat('a', NULL, 'b')", "ab"},
		{"SELECT coalesce(NULL, NULL, 'v')", "v"},
		{"SELECT nullif('a', 'a')", ""},
		{"SELECT substr('abcdef', 2, 3)", "bcd"},
		{"SELECT substr('abcdef', -2)", "ef"},
		{"SELECT replace('a-b-c', '-', '+')", "a+b+c"},
		{"SELECT left('abcdef', 3)", "abc"},
		{"SELECT right('abcdef', 3)", "def"},
	}
	for _, c := range cases {
		res, err := s.Exec(c.sql, nil)
		if err != nil {
			t.Fatalf("%q: %v", c.sql, err)
		}
		if len(res.Rows) != 1 || len(res.Rows[0]) != 1 {
			t.Fatalf("%q: unexpected shape %v", c.sql, res.Rows)
		}
		if got := res.Rows[0][0].Text(); got != c.want {
			t.Fatalf("%q = %q, want %q", c.sql, got, c.want)
		}
	}
	// NULL 传播：除 coalesce/concat 外任一参数为 NULL 结果为 NULL
	res, err := s.Exec("SELECT upper(NULL)", nil)
	if err != nil {
		t.Fatalf("upper(NULL): %v", err)
	}
	if !res.Rows[0][0].IsNull() {
		t.Fatalf("upper(NULL) should be NULL, got %q", res.Rows[0][0].Text())
	}
}

// TestRowPolicyExprFailClosed 编译不出来就一律不允许，而不是放过。
func TestRowPolicyExprFailClosed(t *testing.T) {
	base := newMemStore()
	setup := New(base).Session()
	if _, err := setup.Exec("CREATE TABLE docs (id TEXT PRIMARY KEY, dept INT)", nil); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := setup.Exec("INSERT INTO docs (id, dept) VALUES ('d1', 3)", nil); err != nil {
		t.Fatalf("insert: %v", err)
	}
	pol := policy.Policy{Rows: []policy.RowRule{{Table: "docs", Expr: "no_such_function(x) = 1"}}}
	s := New(NewPolicyStore(base, pol)).Session()
	res, err := s.Exec("SELECT id FROM docs", nil)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("uncompilable policy must deny all rows, got %v", res.Rows)
	}
}

// TestPolicyStoreNoExprRegression 没有表达式规则的策略行为不变（0.18 的路径不退化）。
func TestPolicyStoreNoExprRegression(t *testing.T) {
	base := newMemStore()
	setup := New(base).Session()
	doc := json.RawMessage(`{"id":"d1","dept":3}`)
	_ = doc
	for _, q := range []string{
		"CREATE TABLE docs (id TEXT PRIMARY KEY, dept INT, owner TEXT)",
		"INSERT INTO docs (id, dept, owner) VALUES ('d1', 3, 'me')",
		"INSERT INTO docs (id, dept, owner) VALUES ('d2', 4, 'you')",
	} {
		if _, err := setup.Exec(q, nil); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
	}
	pol := policy.Policy{Rows: []policy.RowRule{{Table: "docs", Column: "dept", Op: "=", Value: "3"}}}
	s := New(NewPolicyStore(base, pol)).Session()
	if got := idsOf(t, s, "SELECT id FROM docs"); strings.Join(got, ",") != "d1" {
		t.Fatalf("single-column rule broken: %v", got)
	}
}
