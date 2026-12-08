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

// TestDangerLevel 覆盖「恒真 WHERE」与「条件不限定主键」两档判定。
func TestDangerLevel(t *testing.T) {
	cases := []struct {
		sql   string
		kind  string
		level string
	}{
		// 恒真常量：必须与「无 WHERE」同档（whole）
		{"DELETE FROM orders WHERE 1=1", DangerDeleteAll, LevelWhole},
		{"DELETE FROM orders WHERE 2>1", DangerDeleteAll, LevelWhole},
		{"DELETE FROM orders WHERE 'a'<>'b'", DangerDeleteAll, LevelWhole},
		{"DELETE FROM orders WHERE true", DangerDeleteAll, LevelWhole},
		{"DELETE FROM orders WHERE NOT false", DangerDeleteAll, LevelWhole},
		{"DELETE FROM orders WHERE 1=1 AND 1=1", DangerDeleteAll, LevelWhole},
		{"DELETE FROM orders WHERE id='a' OR 1=1", DangerDeleteAll, LevelWhole},
		{"DELETE FROM orders WHERE (1=1)", DangerDeleteAll, LevelWhole},
		{"DELETE FROM orders WHERE 1=1 OR id='a'", DangerDeleteAll, LevelWhole},
		{"UPDATE orders SET status='x' WHERE 1=1", DangerUpdateAll, LevelWhole},
		{"UPDATE orders SET status='x' WHERE 'x'='x'", DangerUpdateAll, LevelWhole},

		// 主键钉死：放行
		{"DELETE FROM orders WHERE id='a'", "", ""},
		{"DELETE FROM orders WHERE orders.id='a'", "", ""},
		{"DELETE FROM orders WHERE 'a'=id", "", ""},
		{"DELETE FROM orders WHERE id IN ('a','b')", "", ""},
		{"DELETE FROM orders WHERE id='a' AND status='paid'", "", ""},
		{"UPDATE orders SET status='x' WHERE id='a'", "", ""},

		// 有 WHERE 但不限定主键：wide（默认放行，strict 拦）
		{"DELETE FROM orders WHERE status='cancelled'", DangerDeleteAll, LevelWide},
		{"DELETE FROM orders WHERE id IS NOT NULL", DangerDeleteAll, LevelWide}, // 说不准恒真，就不冒充恒真
		{"DELETE FROM orders WHERE id IN ('a', id)", DangerDeleteAll, LevelWide},
		{"DELETE FROM orders WHERE NOT id='a'", DangerDeleteAll, LevelWide},
		{"DELETE FROM orders WHERE id='a' OR id='b'", DangerDeleteAll, LevelWide},
		{"UPDATE orders SET status='x' WHERE created_at < now()", DangerUpdateAll, LevelWide},
		{"UPDATE orders SET status='x' WHERE id IN (SELECT order_id FROM payments)", DangerUpdateAll, LevelWide},

		// 易变函数不能当恒真：now()='2020-01-01' 恒假，now()>=now() 也不是常量
		{"DELETE FROM orders WHERE now() >= now()", DangerDeleteAll, LevelWide},
		{"DELETE FROM orders WHERE created_at = created_at", DangerDeleteAll, LevelWide},

		// 非写语句不受影响
		{"SELECT * FROM orders WHERE 1=1", "", ""},
	}
	for _, c := range cases {
		d, err := InspectDanger(c.sql)
		if err != nil {
			t.Fatalf("%q: %v", c.sql, err)
		}
		if d.Kind != c.kind || d.Level != c.level {
			t.Fatalf("%q = {kind:%q level:%q reason:%q}, want kind=%q level=%q",
				c.sql, d.Kind, d.Level, d.Reason, c.kind, c.level)
		}
		if d.Kind != "" && d.Reason == "" {
			t.Fatalf("%q: danger without reason", c.sql)
		}
	}
}
