package sqlcore

import (
	"fmt"
	"strings"
	"testing"
)

// 建索引前写入的数据、建索引后写入的数据，都要能被搜到；更新与删除要同步。
func TestFulltextMatchBasics(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()
	for _, q := range []string{
		`CREATE TABLE items (id TEXT PRIMARY KEY, title TEXT, body TEXT)`,
		`INSERT INTO items (id,title,body) VALUES ('i1','华为手机壳','防摔保护套'),('i2','小米充电器','快充 65W'),('i3','苹果手机','原装')`,
	} {
		if _, err := s.Exec(q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// 建索引时把历史数据补进来
	if _, err := s.Exec(`CREATE FULLTEXT INDEX ON items (title)`, nil); err != nil {
		t.Fatal(err)
	}
	res, err := s.Exec(`SELECT id FROM items WHERE MATCH(title) AGAINST('手机')`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 2 {
		t.Fatalf("「手机」应该命中 2 条，得到 %d 条: %v", len(res.Rows), res.Rows)
	}
	// AND 语义：两个词都要在
	res, err = s.Exec(`SELECT id FROM items WHERE MATCH(title) AGAINST('华为 手机')`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0].S != "i1" {
		t.Fatalf("「华为 手机」应只命中 i1，得到 %v", res.Rows)
	}
	// 新写入要立刻可搜
	if _, err := s.Exec(`INSERT INTO items (id,title,body) VALUES ('i4','华为平板','大屏')`, nil); err != nil {
		t.Fatal(err)
	}
	if res, err = s.Exec(`SELECT id FROM items WHERE MATCH(title) AGAINST('平板')`, nil); err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 {
		t.Fatalf("新写入的行没进索引: %v", res.Rows)
	}
	// 更新：换标题之后旧词不再命中
	if _, err := s.Exec(`UPDATE items SET title = '小米平板' WHERE id = 'i4'`, nil); err != nil {
		t.Fatal(err)
	}
	if res, err = s.Exec(`SELECT id FROM items WHERE MATCH(title) AGAINST('华为')`, nil); err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0].S != "i1" {
		t.Fatalf("更新后旧词仍命中 i4: %v", res.Rows)
	}
	if res, err = s.Exec(`SELECT id FROM items WHERE MATCH(title) AGAINST('小米 平板')`, nil); err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0].S != "i4" {
		t.Fatalf("更新后新词没生效: %v", res.Rows)
	}
	// 删除后不再命中
	if _, err := s.Exec(`DELETE FROM items WHERE id = 'i2'`, nil); err != nil {
		t.Fatal(err)
	}
	if res, err = s.Exec(`SELECT id FROM items WHERE MATCH(title) AGAINST('充电器')`, nil); err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("删除后仍能搜到: %v", res.Rows)
	}
}

// 没建索引就 MATCH 必须报错，而不是静默返回空集（那会被当成「没有匹配」）。
func TestFulltextRequiresIndex(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()
	if _, err := s.Exec(`CREATE TABLE t (id TEXT PRIMARY KEY, body TEXT)`, nil); err != nil {
		t.Fatal(err)
	}
	_, err := s.Exec(`SELECT id FROM t WHERE MATCH(body) AGAINST('x')`, nil)
	if err == nil || !strings.Contains(err.Error(), "no fulltext index") {
		t.Fatalf("没索引却成功了: %v", err)
	}
}

// 倒排表里同一个词的主键要按序可翻页：用远超一页的数据验证分页没被漏掉。
func TestFulltextPagination(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()
	if _, err := s.Exec(`CREATE TABLE docs (id TEXT PRIMARY KEY, body TEXT)`, nil); err != nil {
		t.Fatal(err)
	}
	var vals []string
	for i := 0; i < 300; i++ {
		vals = append(vals, "('d"+itoa(i)+"','共同的词 附加"+fmt.Sprint(i)+"')")
	}
	if _, err := s.Exec(`INSERT INTO docs (id,body) VALUES `+strings.Join(vals, ","), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(`CREATE FULLTEXT INDEX ON docs (body)`, nil); err != nil {
		t.Fatal(err)
	}
	res, err := s.Exec(`SELECT id FROM docs WHERE MATCH(body) AGAINST('共同的词') ORDER BY id LIMIT 5`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 5 {
		t.Fatalf("分页后应拿到 5 条，得到 %d", len(res.Rows))
	}
}

// 切词：中文单字+双字、拉丁词、单字母不入索引。
func TestTokenize(t *testing.T) {
	got := tokenize("华为Mate60 手机壳!")
	want := []string{"华", "华为", "为", "手机", "机", "机壳", "壳", "mate60"}
	for _, w := range want {
		if !containsStr(got, w) {
			t.Fatalf("缺词 %q，得到 %v", w, got)
		}
	}
	if containsStr(got, "a") {
		t.Fatal("单字母不该进索引")
	}
}

// 事务里的写也要进全文索引：BEGIN…COMMIT 是电商下单最常见的写法，
// 这里漏了索引，用户会看到「提交成功但搜不到」。
func TestFulltextInsideTransaction(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()
	for _, q := range []string{
		`CREATE TABLE txdoc (id TEXT PRIMARY KEY, body TEXT)`,
		`INSERT INTO txdoc (id,body) VALUES ('t1','旧内容')`,
		`CREATE FULLTEXT INDEX ON txdoc (body)`,
	} {
		if _, err := s.Exec(q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := s.Exec(`BEGIN`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(`INSERT INTO txdoc (id,body) VALUES ('t2','事务里插的')`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(`UPDATE txdoc SET body = '事务里改的' WHERE id = 't1'`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(`COMMIT`, nil); err != nil {
		t.Fatal(err)
	}
	if res, err := s.Exec(`SELECT id FROM txdoc WHERE MATCH(body) AGAINST('事务里') ORDER BY id`, nil); err != nil {
		t.Fatal(err)
	} else if len(res.Rows) != 2 {
		t.Fatalf("事务写入的行应能搜到 2 条，得到 %v", res.Rows)
	}
	if res, err := s.Exec(`SELECT id FROM txdoc WHERE MATCH(body) AGAINST('旧内容')`, nil); err != nil {
		t.Fatal(err)
	} else if len(res.Rows) != 0 {
		t.Fatalf("更新前的词应已移除，得到 %v", res.Rows)
	}
	// 回滚的事务不能留下索引
	if _, err := s.Exec(`BEGIN`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(`INSERT INTO txdoc (id,body) VALUES ('t3','回滚掉的')`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(`ROLLBACK`, nil); err != nil {
		t.Fatal(err)
	}
	if res, err := s.Exec(`SELECT id FROM txdoc WHERE MATCH(body) AGAINST('回滚')`, nil); err != nil {
		t.Fatal(err)
	} else if len(res.Rows) != 0 {
		t.Fatalf("回滚的写不该出现在索引里，得到 %v", res.Rows)
	}
}
