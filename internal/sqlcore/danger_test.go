package sqlcore

import "testing"

func TestInspectDanger(t *testing.T) {
	cases := []struct {
		sql  string
		kind string
		tbl  string
	}{
		{"DROP TABLE orders", DangerDropTable, "orders"},
		{"DROP TABLE IF EXISTS Orders", DangerDropTable, "orders"},
		{"DELETE FROM orders", DangerDeleteAll, "orders"},
		{"DELETE FROM orders WHERE id='a'", "", ""},
		{"UPDATE orders SET status='x'", DangerUpdateAll, "orders"},
		{"UPDATE orders SET status='x' WHERE id='a'", "", ""},
		{"ALTER TABLE orders DROP COLUMN note", DangerDropColumn, "orders"},
		{"ALTER TABLE orders ADD COLUMN note TEXT", "", ""},
		{"WITH x AS (SELECT 1) DELETE FROM orders", DangerDeleteAll, "orders"},
		{"SELECT * FROM orders", "", ""},
		{"INSERT INTO orders (id) VALUES ('a')", "", ""},
	}
	for _, c := range cases {
		d, err := InspectDanger(c.sql)
		if err != nil {
			t.Fatalf("%q: %v", c.sql, err)
		}
		if d.Kind != c.kind || d.Table != c.tbl {
			t.Fatalf("%q = %+v, want kind=%q table=%q", c.sql, d, c.kind, c.tbl)
		}
	}
}

func TestMatchTable(t *testing.T) {
	pats := []string{"sqlcheck_*", "tmp", "Temp_*"}
	for _, c := range []struct {
		t    string
		want bool
	}{
		{"sqlcheck_post", true},
		{"SQLCHECK_X", true},
		{"tmp", true},
		{"temp_a", true},
		{"orders", false},
		{"sqlcheck", false}, // 前缀匹配但少了下划线后的部分？"sqlcheck_" 前缀不含，故 false
	} {
		if got := MatchTable(pats, c.t); got != c.want {
			t.Fatalf("MatchTable(%q) = %v, want %v", c.t, got, c.want)
		}
	}
	if MatchTable(nil, "orders") {
		t.Fatal("empty whitelist must match nothing")
	}
}
