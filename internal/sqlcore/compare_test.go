package sqlcore

import "testing"

// 类型混比必须「不猜」：数字型文本按数值比，非数字文本返回 UNKNOWN。
// 这条规则同时是表达式行策略的求值语义，回归时不能只测 SELECT。
func TestCompareMixedTextAndNumber(t *testing.T) {
	s := New(newMemStore()).Session()
	cases := []struct {
		sql  string
		want string // "t"/"f"/"null"
	}{
		{"SELECT '5' >= 1000 AS a", "f"},
		{"SELECT '10' > 9 AS a", "t"},
		{"SELECT 10 > '9' AS a", "t"},
		{"SELECT 9 = '9' AS a", "t"},
		{"SELECT 'abc' < 1 AS a", "null"},
		{"SELECT '05' = 5 AS a", "t"},
		{"SELECT '1e3' > 999 AS a", "t"},
		{"SELECT '10' > '9' AS a", "f"}, // 两边都是文本：保持字典序，不隐式转数字
	}
	for _, c := range cases {
		res := mustExec(t, s, c.sql)
		got := "null"
		if v := res.Rows[0][0]; !v.IsNull() {
			if v.K == KBool {
				if v.B {
					got = "t"
				} else {
					got = "f"
				}
			}
		}
		if got != c.want {
			t.Fatalf("%s: got %s want %s", c.sql, got, c.want)
		}
	}
}

// CTE 包裹不能改变语句性质：Kind 必须由主体决定。
func TestAnalyzeWithBodyKind(t *testing.T) {
	cases := []struct{ sql, kind string }{
		{"WITH x AS (SELECT 1 AS v) DELETE FROM t WHERE id = 'a'", "delete"},
		{"WITH x AS (SELECT 1 AS v) UPDATE t SET n = 1 WHERE id = 'a'", "update"},
		{"WITH x AS (SELECT 1 AS v) INSERT INTO t (id) SELECT 'a'", "insert"},
		{"WITH x AS (SELECT 1 AS v) SELECT * FROM t", "select"},
		{"/*c*/ DELETE FROM t WHERE id = 'a'", "delete"},
	}
	for _, c := range cases {
		info, err := Analyze(c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		if info.Kind != c.kind {
			t.Fatalf("%s: kind = %q want %q", c.sql, info.Kind, c.kind)
		}
		if len(info.Tables) != 1 || info.Tables[0] != "t" {
			t.Fatalf("%s: tables = %v", c.sql, info.Tables)
		}
	}
}
