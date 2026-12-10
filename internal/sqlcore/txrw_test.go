package sqlcore

import "testing"

// 事务里必须能读到自己尚未提交的写（read-your-writes）。此前有两条路绕过了写缓冲：
// COUNT(*) 的快路径直接问引擎，二级索引扫描只看索引，MATCH 只看倒排——
// 于是「BEGIN; INSERT 2 行; SELECT COUNT(*)」回 0 行，与 COMMIT 后的结果自相矛盾。
func TestTxReadsOwnWrites(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()
	for _, q := range []string{
		`CREATE TABLE rw (id TEXT PRIMARY KEY, cat TEXT, body TEXT)`,
		`CREATE INDEX idx_rw_cat ON rw (cat)`,
		`CREATE FULLTEXT INDEX ON rw (body)`,
		`INSERT INTO rw (id,cat,body) VALUES ('old','red','旧 手机 充电器')`,
	} {
		if _, err := s.Exec(q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	if _, err := s.Exec(`BEGIN`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(`INSERT INTO rw (id,cat,body) VALUES ('x1','red','手机 快充'),('x2','blue','耳机')`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(`DELETE FROM rw WHERE id='old'`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(`UPDATE rw SET body='平板 大屏' WHERE id='x2'`, nil); err != nil {
		t.Fatal(err)
	}

	// 1) COUNT(*) 快路径要能看到缓冲里的写
	res, err := s.Exec(`SELECT count(*) FROM rw`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rows[0][0].I != 2 {
		t.Fatalf("事务内 count(*) 应为 2（旧行删、2 行新插），得到 %v", res.Rows)
	}

	// 2) 二级索引等值查询要能看到缓冲里的写
	res, err = s.Exec(`SELECT id FROM rw WHERE cat='red'`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0].S != "x1" {
		t.Fatalf("事务内 cat='red' 应只返回 x1，得到 %v", res.Rows)
	}

	// 3) MATCH 要看得到新文档，也要剔掉删除行与改词行
	res, err = s.Exec(`SELECT id FROM rw WHERE MATCH(body) AGAINST('手机')`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0].S != "x1" {
		t.Fatalf("事务内 MATCH('手机') 应只返回 x1（old 已删、x2 已改词），得到 %v", res.Rows)
	}
	res, err = s.Exec(`SELECT id FROM rw WHERE MATCH(body) AGAINST('平板')`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0].S != "x2" {
		t.Fatalf("事务内改词后的新文档应能被搜到，得到 %v", res.Rows)
	}

	// 回滚后一切照旧：缓冲里的写不能泄漏到读视图
	if _, err := s.Exec(`ROLLBACK`, nil); err != nil {
		t.Fatal(err)
	}
	res, err = s.Exec(`SELECT count(*) FROM rw`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rows[0][0].I != 1 {
		t.Fatalf("回滚后 count(*) 应为 1，得到 %v", res.Rows)
	}
	res, err = s.Exec(`SELECT id FROM rw WHERE MATCH(body) AGAINST('平板')`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("回滚后改词不该留下痕迹，得到 %v", res.Rows)
	}
}
