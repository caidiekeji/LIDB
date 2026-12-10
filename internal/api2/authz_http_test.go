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

// 角色/GRANT 经过 HTTP 时必须真的生效，而不是只在 sqlcore 内部成立：
//   - 普通 write Key 不能建角色（它是「一把钥匙」，不是库的主人）；
//   - 带角色的 Key 只有角色给的权限，且 REVOKE 立刻生效（不能吃缓存）。
func TestRolesOverHTTP(t *testing.T) {
	eng, err := engine.Open(engine.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	defer eng.Close()
	admin, err := eng.IssueKey("adm", engine.ScopeAdmin)
	if err != nil {
		t.Fatal(err)
	}
	wkey, err := eng.IssueKeyEx(engine.KeySpec{Name: "writer", Scope: engine.ScopeWrite, Tables: []string{"t1"}, AllowDDL: true})
	if err != nil {
		t.Fatal(err)
	}

	db := sqlcore.New(sqlcore.EngineStore{S: eng})
	srv := httptest.NewServer(New(eng).WithSQL(db).Routes())
	defer srv.Close()

	do := func(query, tok string) (int, string) {
		body, _ := json.Marshal(map[string]any{"sql": query})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v2/sql", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if code, body := do(`CREATE TABLE t1 (id text primary key, n int)`, admin); code != 200 {
		t.Fatalf("建表失败 %d: %s", code, body)
	}
	if code, body := do(`INSERT INTO t1 (id,n) VALUES ('a',1)`, admin); code != 200 {
		t.Fatalf("插入失败 %d: %s", code, body)
	}
	// write Key 不是 admin：建角色必须 403。
	if code, body := do(`CREATE ROLE r1`, wkey); code != http.StatusForbidden {
		t.Fatalf("非 admin 建角色应 403，实际 %d: %s", code, body)
	}
	if code, body := do(`CREATE ROLE r1`, admin); code != 200 {
		t.Fatalf("admin 建角色失败 %d: %s", code, body)
	}
	if code, body := do(`GRANT SELECT ON t1 TO r1`, admin); code != 200 {
		t.Fatalf("GRANT 失败 %d: %s", code, body)
	}
	rkey, err := eng.IssueKeyEx(engine.KeySpec{Name: "reader", Scope: engine.ScopeWrite, Tables: []string{"t1"}, Roles: []string{"r1"}})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := do(`SELECT id FROM t1`, rkey); code != 200 {
		t.Fatalf("角色给的 SELECT 应该能用 %d: %s", code, body)
	}
	if code, body := do(`INSERT INTO t1 (id,n) VALUES ('b',2)`, rkey); code != http.StatusForbidden {
		t.Fatalf("角色没给的 INSERT 应 403，实际 %d: %s", code, body)
	}
	// REVOKE 之后立刻不能读：会话池不能把旧权限缓住。
	if code, body := do(`REVOKE SELECT ON t1 FROM r1`, admin); code != 200 {
		t.Fatalf("REVOKE 失败 %d: %s", code, body)
	}
	if code, body := do(`SELECT id FROM t1`, rkey); code != http.StatusForbidden {
		t.Fatalf("REVOKE 后应 403，实际 %d: %s", code, body)
	}
}
