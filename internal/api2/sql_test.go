package api2

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// /v2/sql：自家通道要能建表、写、查，并且 read 范围的 key 只能读。
func TestSQLOverHTTP(t *testing.T) {
	eng, err := engine.Open(engine.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	defer eng.Close()
	key, err := eng.IssueKey("test", engine.ScopeAdmin)
	if err != nil {
		t.Fatalf("issue key: %v", err)
	}
	readKey, err := eng.IssueKey("ro", engine.ScopeRead)
	if err != nil {
		t.Fatalf("issue key: %v", err)
	}

	db := sqlcore.New(sqlcore.EngineStore{S: eng})
	srv := httptest.NewServer(New(eng).WithSQL(db).Routes())
	defer srv.Close()

	do := func(query, tok string) (int, []byte) {
		body, _ := json.Marshal(map[string]any{"sql": query})
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v2/sql", strings.NewReader(string(body)))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do request: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	if code, body := do(`CREATE TABLE t1 (id text primary key, n int)`, key); code != 200 {
		t.Fatalf("建表失败 %d: %s", code, body)
	}
	if code, body := do(`INSERT INTO t1 (id,n) VALUES ('a',1),('b',2)`, key); code != 200 {
		t.Fatalf("插入失败 %d: %s", code, body)
	}
	code, body := do(`SELECT COUNT(*) AS c, SUM(n) AS s FROM t1`, key)
	if code != 200 {
		t.Fatalf("查询失败 %d: %s", code, body)
	}
	var out struct {
		Columns  []string `json:"columns"`
		Rows     [][]any  `json:"rows"`
		Affected int64    `json:"affected"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("解析响应: %v (%s)", err, body)
	}
	if len(out.Rows) != 1 || len(out.Rows[0]) != 2 {
		t.Fatalf("结果形状不对: %s", body)
	}
	if out.Rows[0][0].(float64) != 2 || out.Rows[0][1].(float64) != 3 {
		t.Fatalf("聚合结果不对: %s", body)
	}
	if out.Affected != 0 {
		t.Fatalf("查询的 affected 应该是 0，得到 %d", out.Affected)
	}
	if code, _ := do(`INSERT INTO t1 (id,n) VALUES ('c',3)`, readKey); code != 403 {
		t.Fatalf("只读 key 写入了，状态码 %d", code)
	}
	if code, _ := do(`SELECT id FROM t1`, readKey); code != 200 {
		t.Fatalf("只读 key 读不了，状态码 %d", code)
	}
	if code, body := do(`SELECT nope FROM t1`, key); code != 400 {
		t.Fatalf("未知列应报 400，得到 %d: %s", code, body)
	}
}
