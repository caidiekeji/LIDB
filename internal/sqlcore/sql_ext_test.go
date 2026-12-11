package sqlcore

import (
	"strings"
	"testing"
)

func newExtDB(t *testing.T) *Session {
	t.Helper()
	db := New(newMemStore())
	s := db.Session()
	mustExec(t, s, "CREATE TABLE t (id TEXT PRIMARY KEY, name TEXT, n INT)")
	mustExec(t, s, "CREATE TABLE u (id TEXT PRIMARY KEY, name TEXT)")
	mustExec(t, s, "INSERT INTO t (id, name, n) VALUES ('a','a_b',1),('b','axb',2),('c','a%b',3),('d','zzz',4)")
	return s
}

func one(t *testing.T, s *Session, sql string, args ...Value) Value {
	t.Helper()
	r := mustExec(t, s, sql, args...)
	if len(r.Rows) != 1 || len(r.Rows[0]) != 1 {
		t.Fatalf("%s: want 1x1, got %d rows", sql, len(r.Rows))
	}
	return r.Rows[0][0]
}

func TestCaseExpr(t *testing.T) {
	s := newExtDB(t)

	if got := one(t, s, "SELECT CASE WHEN 1=1 THEN 'yes' ELSE 'no' END"); got.Text() != "yes" {
		t.Fatalf("simple case: %v", got)
	}
	// 简易 CASE x WHEN v
	if got := one(t, s, "SELECT CASE 2 WHEN 1 THEN 'one' WHEN 2 THEN 'two' ELSE 'other' END"); got.Text() != "two" {
		t.Fatalf("switched case: %v", got)
	}
	// 没有 ELSE 且无命中 -> NULL
	if got := one(t, s, "SELECT CASE WHEN 1=2 THEN 'x' END"); !got.IsNull() {
		t.Fatalf("no else should be NULL, got %v", got)
	}
	// 没走到的分支不求值：ELSE 1/0 不能报错
	if got := one(t, s, "SELECT CASE WHEN 1=1 THEN 'ok' ELSE 1/0 END"); got.Text() != "ok" {
		t.Fatalf("dead branch must not be evaluated, got %v", got)
	}
	// 按列做分支 + 列名
	r := mustExec(t, s, "SELECT id, CASE WHEN n > 2 THEN 'big' ELSE 'small' END FROM t ORDER BY id")
	if r.Columns[1] != "case" {
		t.Fatalf("case column name = %q", r.Columns[1])
	}
	want := []string{"small", "small", "big", "big"}
	for i, w := range want {
		if got := r.Rows[i][1].Text(); got != w {
			t.Fatalf("row %d: got %q want %q", i, got, w)
		}
	}
	// 聚合里套 CASE
	if got := one(t, s, "SELECT SUM(CASE WHEN n > 2 THEN 1 ELSE 0 END) FROM t"); got.I != 2 {
		t.Fatalf("sum(case) = %v", got)
	}
	// 分组内套 CASE（GROUP BY 本身只接受列名，见 SQL 支持矩阵）
	r = mustExec(t, s, "SELECT COUNT(CASE WHEN n > 2 THEN 1 END) AS big, COUNT(*) FROM t")
	if r.Rows[0][0].I != 2 || r.Rows[0][1].I != 4 {
		t.Fatalf("count(case): %v", r.Rows)
	}
	// EXPLAIN 不该漏出内部函数名
	if got := exprStringTime(t, s); strings.Contains(got, "__case") {
		t.Fatalf("explain leaked __case: %s", got)
	}
}

func exprStringTime(t *testing.T, s *Session) string {
	t.Helper()
	r := mustExec(t, s, "EXPLAIN SELECT CASE WHEN n > 1 THEN 1 ELSE 0 END FROM t")
	var b strings.Builder
	for _, row := range r.Rows {
		for _, c := range row {
			b.WriteString(c.Text())
			b.WriteString("\n")
		}
	}
	return b.String()
}

func TestLikeEscape(t *testing.T) {
	s := newExtDB(t)

	count := func(sql string, args ...Value) int64 {
		t.Helper()
		return one(t, s, sql, args...).I
	}
	// 不写 ESCAPE：_ 是通配，a_b 与 axb 都命中；a%b 里的 % 也是通配
	// _ 匹配任意单字符：a_b / axb / a%b 三行都命中
	if got := count("SELECT COUNT(*) FROM t WHERE name LIKE 'a_b'"); got != 3 {
		t.Fatalf("no escape: %d", got)
	}
	// ESCAPE '\'：\_ 只匹配下划线本身
	if got := count(`SELECT COUNT(*) FROM t WHERE name LIKE 'a\_b' ESCAPE '\'`); got != 1 {
		t.Fatalf("escaped underscore: %d", got)
	}
	// 转义 % 本身
	if got := count(`SELECT COUNT(*) FROM t WHERE name LIKE 'a\%b' ESCAPE '\'`); got != 1 {
		t.Fatalf("escaped percent: %d", got)
	}
	// NOT LIKE ... ESCAPE
	if got := count(`SELECT COUNT(*) FROM t WHERE name NOT LIKE 'a\_b' ESCAPE '\'`); got != 3 {
		t.Fatalf("not like escaped: %d", got)
	}
	// 参数化模式 + ESCAPE
	if got := count(`SELECT COUNT(*) FROM t WHERE name LIKE $1 ESCAPE '\'`, TextVal(`a\_b`)); got != 1 {
		t.Fatalf("param pattern with escape: %d", got)
	}
	// ESCAPE 必须是单字符
	if _, err := s.Exec(`SELECT COUNT(*) FROM t WHERE name LIKE 'a' ESCAPE 'xx'`, nil); err == nil {
		t.Fatal("multi-char ESCAPE should fail")
	}
}

func TestLimitOffsetParams(t *testing.T) {
	s := newExtDB(t)

	r := mustExec(t, s, "SELECT id FROM t ORDER BY id LIMIT $1 OFFSET $2", IntVal(2), IntVal(1))
	if len(r.Rows) != 2 || r.Rows[0][0].Text() != "b" || r.Rows[1][0].Text() != "c" {
		t.Fatalf("limit param: %v", r.Rows)
	}
	// ? 占位符也认
	r = mustExec(t, s, "SELECT id FROM t ORDER BY id LIMIT ?", IntVal(1))
	if len(r.Rows) != 1 {
		t.Fatalf("? limit: %d rows", len(r.Rows))
	}
	// 负数 / NULL / 非整数一律报错，而不是悄悄当成 0
	for _, bad := range []Value{IntVal(-1), NullVal(), TextVal("3")} {
		if _, err := s.Exec("SELECT id FROM t LIMIT $1", []Value{bad}); err == nil {
			t.Fatalf("limit %v should fail", bad)
		}
	}
	// 参数个数不够
	if _, err := s.Exec("SELECT id FROM t LIMIT $2", []Value{IntVal(1)}); err == nil {
		t.Fatal("missing param should fail")
	}
}

func TestUpsert(t *testing.T) {
	s := newExtDB(t)

	// DO NOTHING：命中冲突不计入 affected
	r := mustExec(t, s, "INSERT INTO u (id, name) VALUES ('k','v1') ON CONFLICT DO NOTHING")
	if r.Affected != 1 {
		t.Fatalf("first insert affected=%d", r.Affected)
	}
	r = mustExec(t, s, "INSERT INTO u (id, name) VALUES ('k','v2') ON CONFLICT DO NOTHING")
	if r.Affected != 0 {
		t.Fatalf("do nothing affected=%d", r.Affected)
	}
	if got := one(t, s, "SELECT name FROM u WHERE id='k'"); got.Text() != "v1" {
		t.Fatalf("do nothing changed row: %v", got)
	}

	// DO UPDATE：SET 里的列引用指向旧行
	r = mustExec(t, s, "INSERT INTO u (id, name) VALUES ('k','v2') ON CONFLICT (id) DO UPDATE SET name = 'v3'")
	if r.Affected != 1 || len(r.Rows) != 0 {
		t.Fatalf("do update result: %+v", r)
	}
	if got := one(t, s, "SELECT name FROM u WHERE id='k'"); got.Text() != "v3" {
		t.Fatalf("do update: %v", got)
	}
	// SET 引用旧行自身
	mustExec(t, s, "INSERT INTO u (id, name) VALUES ('k','x') ON CONFLICT DO UPDATE SET name = name || '!'")
	if got := one(t, s, "SELECT name FROM u WHERE id='k'"); got.Text() != "v3!" {
		t.Fatalf("set from old row: %v", got)
	}
	// 带 WHERE 的 DO UPDATE：条件不成立就跳过
	r = mustExec(t, s, "INSERT INTO u (id, name) VALUES ('k','ignored') ON CONFLICT DO UPDATE SET name='no' WHERE 1=0")
	if r.Affected != 0 {
		t.Fatalf("do update where false: affected=%d", r.Affected)
	}
	// 一条语句里多行：新行插入、老行更新
	r = mustExec(t, s, "INSERT INTO u (id, name) VALUES ('k','a'),('n','b') ON CONFLICT DO UPDATE SET name='upd'")
	if r.Affected != 2 {
		t.Fatalf("multi-row upsert affected=%d", r.Affected)
	}
	if got := one(t, s, "SELECT COUNT(*) FROM u"); got.I != 2 {
		t.Fatalf("row count = %d", got.I)
	}
	// 冲突目标写不是主键的列：明确报错，不猜
	if _, err := s.Exec("INSERT INTO u (id, name) VALUES ('k','v') ON CONFLICT (name) DO NOTHING", nil); err == nil {
		t.Fatal("non-pk conflict target should fail")
	}
	// 普通 INSERT 撞主键仍然要报错
	if _, err := s.Exec("INSERT INTO u (id, name) VALUES ('k','v')", nil); err == nil {
		t.Fatal("plain duplicate insert should fail")
	}
}

func TestGroupConcat(t *testing.T) {
	s := newExtDB(t)

	if got := one(t, s, "SELECT GROUP_CONCAT(name) FROM t WHERE n > 10"); !got.IsNull() {
		t.Fatalf("empty group_concat should be NULL, got %v", got)
	}
	got := one(t, s, "SELECT GROUP_CONCAT(id) FROM t").Text()
	if got != "a,b,c,d" {
		t.Fatalf("group_concat = %q", got)
	}
	if got := one(t, s, "SELECT GROUP_CONCAT(id, '-') FROM t").Text(); got != "a-b-c-d" {
		t.Fatalf("group_concat sep = %q", got)
	}
	if got := one(t, s, "SELECT GROUP_CONCAT(DISTINCT name) FROM t WHERE n <= 3").Text(); got != "a_b,axb,a%b" {
		t.Fatalf("group_concat distinct = %q", got)
	}
	// 按列分组后每组各自拼接
	mustExec(t, s, "INSERT INTO t (id, name, n) VALUES ('f','same',1)")
	r := mustExec(t, s, "SELECT n, GROUP_CONCAT(id) FROM t GROUP BY n ORDER BY n")
	if len(r.Rows) != 4 || r.Rows[0][1].Text() != "a,f" || r.Rows[3][1].Text() != "d" {
		t.Fatalf("grouped group_concat: %v", r.Rows)
	}
	// NULL 值不参与拼接
	mustExec(t, s, "INSERT INTO t (id, name, n) VALUES ('e', NULL, 9)")
	if got := one(t, s, "SELECT GROUP_CONCAT(name) FROM t WHERE id='e'"); !got.IsNull() {
		t.Fatalf("null-only group_concat = %v", got)
	}
}
