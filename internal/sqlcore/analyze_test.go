package sqlcore

import "testing"

func TestAnalyzeTables(t *testing.T) {
	cases := []struct {
		sql, kind string
		ddl       bool
		tabs      []string
	}{
		{"SELECT * FROM orders", "select", false, []string{"orders"}},
		{"SELECT * FROM orders o JOIN customers c ON o.cid=c.id", "select", false, []string{"customers", "orders"}},
		{"DELETE FROM t WHERE id IN (SELECT id FROM b)", "delete", false, []string{"b", "t"}},
		{"WITH x AS (SELECT * FROM secret) SELECT * FROM x", "select", false, []string{"secret"}},
		{"INSERT INTO a SELECT * FROM b", "insert", false, []string{"a", "b"}},
		{"DROP TABLE orders", "ddl", true, []string{"orders"}},
		{"UPDATE a SET n=(SELECT COUNT(*) FROM b)", "update", false, []string{"a", "b"}},
		{"SELECT (SELECT MAX(x) FROM c) FROM a UNION SELECT 1 FROM d", "select", false, []string{"a", "c", "d"}},
		{"SELECT * FROM (SELECT * FROM e) z", "select", false, []string{"e"}},
		{"CREATE INDEX i ON f(x)", "ddl", true, []string{"f"}},
	}
	for _, c := range cases {
		in, err := Analyze(c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		if in.Kind != c.kind || in.NeedsDDL != c.ddl {
			t.Errorf("%s: kind=%s ddl=%v", c.sql, in.Kind, in.NeedsDDL)
		}
		if len(in.Tables) != len(c.tabs) {
			t.Errorf("%s: tables=%v want %v", c.sql, in.Tables, c.tabs)
			continue
		}
		for i := range c.tabs {
			if in.Tables[i] != c.tabs[i] {
				t.Errorf("%s: tables=%v want %v", c.sql, in.Tables, c.tabs)
			}
		}
	}
}
