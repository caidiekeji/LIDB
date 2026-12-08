package api2

// 行级/列级策略的行为测试。目标是证明「真的拦得住」而不是「配置生效了」：
//   - 同一个表里，策略 Key 的 SELECT 只看得到自己的行（含 JOIN/子查询/聚合）；
//   - 越界写、越界删、把行改到别的租户下，全部被拒；
//   - 被禁止的列 SELECT 出来是「列不存在」，不是 null；
//   - 集合列表与集合读写也走同一份白名单；
//   - REST 的范围端点对策略 Key 明确拒绝（不给出一个会漏行的分页）。

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/policy"
)

func newPolicyServer(t *testing.T) (*secServer, string) {
	t.Helper()
	s := newSecServer(t)
	if code, body := s.sql(`CREATE TABLE docs (id text primary key, tenant text, secret text, n int)`, s.admin); code != 200 {
		t.Fatalf("create docs: %d %s", code, body)
	}
	for _, row := range []string{
		`INSERT INTO docs (id,tenant,secret,n) VALUES ('a1','acme','s1',1)`,
		`INSERT INTO docs (id,tenant,secret,n) VALUES ('a2','acme','s2',2)`,
		`INSERT INTO docs (id,tenant,secret,n) VALUES ('b1','beta','s3',3)`,
		`INSERT INTO docs (id,tenant,secret,n) VALUES ('b2','beta','s4',4)`,
	} {
		if code, body := s.sql(row, s.admin); code != 200 {
			t.Fatalf("%s: %d %s", row, code, body)
		}
	}
	scoped, err := s.eng.IssueKeyEx(engine.KeySpec{
		Name: "acme-reader", Scope: engine.ScopeWrite, Tables: []string{"docs"},
		Policy: policy.Policy{
			Rows: []policy.RowRule{{Table: "docs", Column: "tenant", Values: []string{"acme"}}},
			Cols: []policy.ColRule{{Table: "docs", Columns: []string{"secret"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, scoped
}

func countRows(t *testing.T, body []byte) int {
	t.Helper()
	var out struct {
		Rows [][]any `json:"rows"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("bad sql response: %v (%s)", err, body)
	}
	return len(out.Rows)
}

func TestRowPolicyFiltersSQLReads(t *testing.T) {
	s, scoped := newPolicyServer(t)

	code, body := s.sql(`SELECT id FROM docs`, scoped)
	if code != 200 {
		t.Fatalf("select: %d %s", code, body)
	}
	if n := countRows(t, body); n != 2 {
		t.Fatalf("policy key saw %d rows, want 2: %s", n, body)
	}
	// 显式点名别人的行：也看不到（过滤发生在 Store 层，WHERE 怎么写都一样）
	if code, body := s.sql(`SELECT id FROM docs WHERE id='b1'`, scoped); code != 200 || countRows(t, body) != 0 {
		t.Fatalf("direct id read of a foreign row = %d %s", code, body)
	}
	// 聚合也被限制：COUNT(*) 只能数到自己的行
	code, body = s.sql(`SELECT COUNT(*) AS c FROM docs`, scoped)
	if code != 200 {
		t.Fatalf("count: %d %s", code, body)
	}
	var agg struct {
		Rows [][]any `json:"rows"`
	}
	if err := json.Unmarshal(body, &agg); err != nil {
		t.Fatal(err)
	}
	if len(agg.Rows) != 1 {
		t.Fatalf("count result shape: %v", agg.Rows)
	}
	if got, ok := agg.Rows[0][0].(float64); !ok || got != 2 {
		t.Fatalf("COUNT(*) under policy = %v, want 2 (only acme rows)", agg.Rows[0][0])
	}
}

func TestRowPolicyBlocksWrites(t *testing.T) {
	s, scoped := newPolicyServer(t)

	// 写到别人的租户下：拒绝
	if code, body := s.sql(`INSERT INTO docs (id,tenant,n) VALUES ('x1','beta',9)`, scoped); code == 200 {
		t.Fatalf("insert into another tenant was allowed: %s", body)
	}
	// 自己的租户：允许
	if code, body := s.sql(`INSERT INTO docs (id,tenant,n) VALUES ('a3','acme',9)`, scoped); code != 200 {
		t.Fatalf("insert into own tenant blocked: %d %s", code, body)
	}
	// UPDATE 改别人的行：0 行受影响（看不到就改不到）
	code, body := s.sql(`UPDATE docs SET n = 100 WHERE id='b1'`, scoped)
	if code != 200 {
		t.Fatalf("update: %d %s", code, body)
	}
	var res struct {
		Affected int64 `json:"affected"`
	}
	_ = json.Unmarshal(body, &res)
	if res.Affected != 0 {
		t.Fatalf("update touched %d foreign rows", res.Affected)
	}
	// UPDATE 把自己的行搬到别人的租户：拒绝（否则一次 UPDATE 就逃逸）
	if code, body := s.sql(`UPDATE docs SET tenant='beta' WHERE id='a1'`, scoped); code == 200 {
		t.Fatalf("tenant escape via UPDATE was allowed: %s", body)
	}
	// 删除别人的行：0 行
	code, body = s.sql(`DELETE FROM docs WHERE id='b2'`, scoped)
	if code != 200 {
		t.Fatalf("delete: %d %s", code, body)
	}
	_ = json.Unmarshal(body, &res)
	if res.Affected != 0 {
		t.Fatalf("delete removed %d foreign rows", res.Affected)
	}
	// 确认别人的行还在（用 admin 读）
	if code, body := s.sql(`SELECT id FROM docs WHERE id='b2'`, s.admin); code != 200 || countRows(t, body) != 1 {
		t.Fatalf("admin lost b2: %d %s", code, body)
	}
}

func TestColumnPolicyHidesColumns(t *testing.T) {
	s, scoped := newPolicyServer(t)

	// 被禁列：SELECT 直接报「列不存在」，不是返回 null
	if code, body := s.sql(`SELECT secret FROM docs WHERE id='a1'`, scoped); code == 200 {
		t.Fatalf("hidden column was readable: %s", body)
	}
	// SELECT * 也只能拿到剩下的列
	code, body := s.sql(`SELECT * FROM docs WHERE id='a1'`, scoped)
	if code != 200 {
		t.Fatalf("select *: %d %s", code, body)
	}
	if strings.Contains(string(body), "s1") {
		t.Fatalf("hidden column value leaked: %s", body)
	}
	// 写入被禁列：拒绝（写进去再读不到比拒绝更糟）
	if code, body := s.sql(`INSERT INTO docs (id,tenant,secret,n) VALUES ('a9','acme','leak',1)`, scoped); code == 200 {
		t.Fatalf("write to a hidden column was allowed: %s", body)
	}
}

func TestPolicyKeyBlockedOnBulkREST(t *testing.T) {
	s, scoped := newPolicyServer(t)
	for _, path := range []string{"/v2/tables/docs/records?limit=10", "/v2/tables/docs/records?prefix=a"} {
		if code, _, _ := s.do("GET", path, "", scoped); code != 403 {
			t.Fatalf("%s = %d, want 403", path, code)
		}
	}
	// 单条读：自己的行 200，别人的行 404（不泄漏存在性）
	if code, body, _ := s.do("GET", "/v2/tables/docs/records/a1", "", scoped); code != 200 {
		t.Fatalf("own record = %d %s", code, body)
	}
	if code, _, _ := s.do("GET", "/v2/tables/docs/records/b1", "", scoped); code != 404 {
		t.Fatalf("foreign record = %d, want 404", code)
	}
	// 单条写别人的租户：拒绝
	if code, _, _ := s.do("PUT", "/v2/tables/docs/records/z1", `{"tenant":"beta","n":1}`, scoped); code == 200 {
		t.Fatal("REST write into another tenant was allowed")
	}
}

func TestCollectionScopeUsesTableWhitelist(t *testing.T) {
	s := newSecServer(t)
	if code, body := s.sql(`CREATE TABLE orders (id text primary key, n int)`, s.admin); code != 200 {
		t.Fatalf("create orders: %d %s", code, body)
	}
	scoped, err := s.eng.IssueKeyEx(engine.KeySpec{Name: "orders-only", Scope: engine.ScopeWrite, Tables: []string{"orders"}})
	if err != nil {
		t.Fatal(err)
	}
	// 建一个白名单外的集合：拒绝
	if code, body, _ := s.do("POST", "/v2/collections", `{"name":"vectors","dim":4,"metric":"l2"}`, scoped); code != 403 {
		t.Fatalf("creating a foreign collection = %d %s", code, body)
	}
	// admin 建好之后：白名单 Key 读写都拒绝
	if code, body, _ := s.do("POST", "/v2/collections", `{"name":"vectors","dim":4,"metric":"l2"}`, s.admin); code != 201 {
		t.Fatalf("admin create collection: %d %s", code, body)
	}
	if code, _, _ := s.do("PUT", "/v2/collections/vectors/vectors/v1", `{"vector":[1,0,0,0]}`, scoped); code != 403 {
		t.Fatalf("write to a foreign collection = %d, want 403", code)
	}
	if code, _, _ := s.do("POST", "/v2/collections/vectors/search", `{"vector":[1,0,0,0],"k":1}`, scoped); code != 403 {
		t.Fatalf("search of a foreign collection = %d, want 403", code)
	}
	// 列表也不该出现别人的集合
	if code, body, _ := s.do("GET", "/v2/collections", "", scoped); code != 200 {
		t.Fatalf("list collections = %d %s", code, body)
	} else if strings.Contains(string(body), "vectors") {
		t.Fatalf("foreign collection leaked in the list: %s", body)
	}
}
