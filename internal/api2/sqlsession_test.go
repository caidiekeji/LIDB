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

// 事务必须真的跨请求：带 session 时 SAVEPOINT 要能回滚，不带 session 时
// BEGIN 必须明确报错（不能返回 BEGIN 却什么都没开）。
func TestSQLSessionTxOverHTTP(t *testing.T) {
	eng, err := engine.Open(engine.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	defer eng.Close()
	key, err := eng.IssueKey("test", engine.ScopeAdmin)
	if err != nil {
		t.Fatalf("issue key: %v", err)
	}
	db := sqlcore.New(sqlcore.EngineStore{S: eng})
	srv := httptest.NewServer(New(eng).WithSQL(db).Routes())
	defer srv.Close()

	do := func(query, session string) (int, string) {
		payload := map[string]any{"sql": query}
		if session != "" {
			payload["session"] = session
		}
		body, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v2/sql", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do request: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if code, body := do(`CREATE TABLE s1 (id text primary key, n int)`, ""); code != 200 {
		t.Fatalf("建表: %d %s", code, body)
	}
	// 不带 session：BEGIN 拒绝
	if code, body := do(`BEGIN`, ""); code == 200 {
		t.Fatalf("无 session 的 BEGIN 应该报错，实际返回 %s", body)
	}
	// 带 session：开启事务、插入、SAVEPOINT、再插入、回滚到保存点、提交
	if code, body := do(`BEGIN`, "sess-a"); code != 200 {
		t.Fatalf("BEGIN: %d %s", code, body)
	}
	if code, body := do(`INSERT INTO s1 (id,n) VALUES ('a',1)`, "sess-a"); code != 200 {
		t.Fatalf("insert a: %d %s", code, body)
	}
	if code, body := do(`SAVEPOINT sp1`, "sess-a"); code != 200 {
		t.Fatalf("savepoint: %d %s", code, body)
	}
	if code, body := do(`INSERT INTO s1 (id,n) VALUES ('b',2)`, "sess-a"); code != 200 {
		t.Fatalf("insert b: %d %s", code, body)
	}
	if code, body := do(`ROLLBACK TO SAVEPOINT sp1`, "sess-a"); code != 200 {
		t.Fatalf("rollback to: %d %s", code, body)
	}
	if code, body := do(`COMMIT`, "sess-a"); code != 200 {
		t.Fatalf("commit: %d %s", code, body)
	}
	// b 应该被保存点回滚掉，a 已提交
	_, body := do(`SELECT COUNT(*) AS c FROM s1`, "")
	if !strings.Contains(body, `"c"`) || !strings.Contains(body, "[[1]]") {
		t.Fatalf("提交后应只剩 1 行: %s", body)
	}
	// 另一个 session 看不到未提交内容
	if code, body := do(`BEGIN`, "sess-b"); code != 200 {
		t.Fatalf("BEGIN b: %d %s", code, body)
	}
	if code, body := do(`INSERT INTO s1 (id,n) VALUES ('c',3)`, "sess-b"); code != 200 {
		t.Fatalf("insert c: %d %s", code, body)
	}
	if _, body := do(`ROLLBACK`, "sess-b"); !strings.Contains(body, "ROLLBACK") {
		t.Fatalf("rollback b: %s", body)
	}
	_, body = do(`SELECT COUNT(*) AS c FROM s1`, "")
	if !strings.Contains(body, "[[1]]") {
		t.Fatalf("回滚后应仍是 1 行: %s", body)
	}
}
