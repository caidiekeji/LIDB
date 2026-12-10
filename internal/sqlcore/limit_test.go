package sqlcore

import "testing"

// LIMIT 早停只在「无聚合/分组/去重、无 ORDER BY、无窗口」时启用。
// 它把全文检索的 1.3 万次主键点查降成 20 次，但绝不能改变语义。
func TestLimitEarlyStopSemantics(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()
	for _, q := range []string{
		`CREATE TABLE t (id TEXT PRIMARY KEY, v INT)`,
		`INSERT INTO t (id,v) VALUES ('a',1),('b',2),('c',2),('d',3),('e',3)`,
	} {
		if _, err := s.Exec(q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	cases := []struct {
		sql  string
		want []string
	}{
		{`SELECT id FROM t LIMIT 2`, []string{"a", "b"}},
		{`SELECT id FROM t LIMIT 2 OFFSET 2`, []string{"c", "d"}},
		{`SELECT id FROM t ORDER BY id DESC LIMIT 2`, []string{"e", "d"}},
		{`SELECT count(*) FROM t`, []string{"5"}},
		{`SELECT DISTINCT v FROM t LIMIT 1`, []string{"1"}},
		{`SELECT id FROM t WHERE v >= 2 LIMIT 2`, []string{"b", "c"}},
		{`SELECT id FROM t WHERE v >= 2 LIMIT 10`, []string{"b", "c", "d", "e"}},
	}
	for _, c := range cases {
		res, err := s.Exec(c.sql, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		got := make([]string, 0, len(res.Rows))
		for _, r := range res.Rows {
			got = append(got, r[0].Text())
		}
		if len(got) != len(c.want) {
			t.Fatalf("%s: 想要 %v，得到 %v", c.sql, c.want, got)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%s: 想要 %v，得到 %v", c.sql, c.want, got)
			}
		}
	}
}
