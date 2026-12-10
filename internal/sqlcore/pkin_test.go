package sqlcore

import (
	"testing"
)

// 主键 IN 列表要走点查：结果必须与全表扫完全一致（顺序、去重、AND 组合、事务内可见）。
func TestPrimaryKeyInLookup(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()
	for _, q := range []string{
		`CREATE TABLE t (id TEXT PRIMARY KEY, n INT)`,
		`INSERT INTO t (id,n) VALUES ('a',1),('b',2),('c',3),('d',4)`,
	} {
		if _, err := s.Exec(q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	cases := []struct {
		sql  string
		want []string
	}{
		{`SELECT id FROM t WHERE id IN ('c','a')`, []string{"a", "c"}},                  // 升序，与全表扫一致
		{`SELECT id FROM t WHERE id IN ('a','a','c')`, []string{"a", "c"}},              // 重复不产生重复行
		{`SELECT id FROM t WHERE id IN ('a','zz')`, []string{"a"}},                      // 不存在的 id 跳过
		{`SELECT id FROM t WHERE id IN ('a','b','c') AND n >= 3`, []string{"c"}},        // 组合条件仍全量过滤
		{`SELECT id FROM t WHERE id IN ('a','b') OR id = 'd'`, []string{"a", "b", "d"}}, // OR 不吃这条快路径
		{`SELECT id FROM t WHERE id NOT IN ('a')`, []string{"b", "c", "d"}},             // NOT IN 不吃
		{`SELECT id FROM t WHERE n IN (2,4)`, []string{"b", "d"}},                       // 非主键列 IN 走原路径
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

	// 事务里未提交的新增/删除，通过 IN 点查也要看到（与全表扫的 overlay 等价）
	if _, err := s.Exec(`BEGIN`, nil); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO t (id,n) VALUES ('e',5)`,
		`DELETE FROM t WHERE id = 'a'`,
	} {
		if _, err := s.Exec(q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	res, err := s.Exec(`SELECT id FROM t WHERE id IN ('a','b','e')`, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(res.Rows))
	for _, r := range res.Rows {
		got = append(got, r[0].Text())
	}
	if len(got) != 2 || got[0] != "b" || got[1] != "e" {
		t.Fatalf("事务内 IN 点查应看到 b,e（a 已删、e 未提交可见），得到 %v", got)
	}
	if _, err := s.Exec(`ROLLBACK`, nil); err != nil {
		t.Fatal(err)
	}
}
