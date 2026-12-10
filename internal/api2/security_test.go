package api2

// 安全加固的行为测试。每一条都对应「之前实测能打通、加固后必须被挡住」的攻击路径，
// 而不是「200 了就算过」：
//   - 有表白名单的 Key 不能读白名单外的表（REST 与 SQL 两条路都要挡）；
//   - 表白名单不能被子查询/CTE 绕过；
//   - write Key 默认不能 DDL，admin 或 allow_ddl 才可以；
//   - Key 能列指纹、能按指纹吊销，吊销后立刻失效；
//   - 拒绝动作写进审计；
//   - /v2/metrics 默认要 Key；
//   - 安全响应头存在。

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

type secServer struct {
	t     *testing.T
	base  string
	eng   *engine.Engine
	admin string
	app   *App
}

func newSecServer(t *testing.T) *secServer {
	t.Helper()
	eng, err := engine.Open(engine.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	admin, err := eng.IssueKey("root", engine.ScopeAdmin)
	if err != nil {
		t.Fatalf("issue admin key: %v", err)
	}
	db := sqlcore.New(sqlcore.EngineStore{S: eng})
	app := New(eng).WithSQL(db)
	srv := httptest.NewServer(app.Routes())
	t.Cleanup(srv.Close)
	return &secServer{t: t, base: srv.URL, eng: eng, admin: admin, app: app}
}

func (s *secServer) do(method, path, body, key string) (int, []byte, http.Header) {
	s.t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, s.base+path, rdr)
	if err != nil {
		s.t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

func (s *secServer) sql(query, key string) (int, []byte) {
	s.t.Helper()
	body, _ := json.Marshal(map[string]any{"sql": query})
	code, resp, _ := s.do("POST", "/v2/sql", string(body), key)
	return code, resp
}

func TestTableScopedKeyIsLimitedOnREST(t *testing.T) {
	s := newSecServer(t)
	if code, body := s.sql(`CREATE TABLE orders (id text primary key, n int)`, s.admin); code != 200 {
		t.Fatalf("create orders: %d %s", code, body)
	}
	if code, body := s.sql(`CREATE TABLE secrets (id text primary key, n int)`, s.admin); code != 200 {
		t.Fatalf("create secrets: %d %s", code, body)
	}
	scoped, err := s.eng.IssueKeyEx(engine.KeySpec{Name: "orders-only", Scope: engine.ScopeWrite, Tables: []string{"orders"}})
	if err != nil {
		t.Fatal(err)
	}
	// 白名单内：可以写
	if code, body := s.sql(`INSERT INTO orders (id,n) VALUES ('o1',1)`, scoped); code != 200 {
		t.Fatalf("scoped key blocked on its own table: %d %s", code, body)
	}
	// 白名单外：REST 读单条记录要被挡
	if code, _, _ := s.do("GET", "/v2/tables/secrets/records/x", "", scoped); code != 403 {
		t.Fatalf("REST read of a foreign table = %d, want 403", code)
	}
	// 白名单外：SQL 读要被挡
	if code, body := s.sql(`SELECT * FROM secrets`, scoped); code != 403 {
		t.Fatalf("SQL read of a foreign table = %d (%s), want 403", code, body)
	}
	// 子查询里夹带：也要挡（只看开头关键字就会漏这条路）
	if code, body := s.sql(`SELECT * FROM orders WHERE id IN (SELECT id FROM secrets)`, scoped); code != 403 {
		t.Fatalf("subquery bypass = %d (%s), want 403", code, body)
	}
	// CTE 里夹带
	if code, body := s.sql(`WITH x AS (SELECT * FROM secrets) SELECT * FROM orders`, scoped); code != 403 {
		t.Fatalf("CTE bypass = %d (%s), want 403", code, body)
	}
	// DELETE ... FROM 其它表
	if code, body := s.sql(`DELETE FROM secrets`, scoped); code != 403 {
		t.Fatalf("delete on foreign table = %d (%s), want 403", code, body)
	}
}

func TestWriteKeyCannotDDLByDefault(t *testing.T) {
	s := newSecServer(t)
	write, err := s.eng.IssueKey("app", engine.ScopeWrite)
	if err != nil {
		t.Fatal(err)
	}
	// 之前这里返回 200：一把 write Key 能建能删表，等于能毁掉整个库。
	if code, body := s.sql(`CREATE TABLE tmp_ddl (id text primary key)`, write); code != 403 {
		t.Fatalf("write key created a table: %d %s", code, body)
	}
	if code, body := s.sql(`DROP TABLE orders`, write); code != 403 {
		t.Fatalf("write key dropped a table: %d %s", code, body)
	}
	// 显式 allow_ddl 的 write Key 可以（有人确实需要「建表但别给我 admin」）
	ddlKey, err := s.eng.IssueKeyEx(engine.KeySpec{Name: "migrator", Scope: engine.ScopeWrite, AllowDDL: true})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := s.sql(`CREATE TABLE mig (id text primary key)`, ddlKey); code != 200 {
		t.Fatalf("allow_ddl key could not create: %d %s", code, body)
	}
	// admin 当然可以
	if code, body := s.sql(`DROP TABLE mig`, s.admin); code != 200 {
		t.Fatalf("admin could not drop: %d %s", code, body)
	}
}

func TestKeyListAndRevoke(t *testing.T) {
	s := newSecServer(t)
	tok, err := s.eng.IssueKey("leaky", engine.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	code, body, _ := s.do("GET", "/v2/keys", "", s.admin)
	if code != 200 {
		t.Fatalf("list keys: %d %s", code, body)
	}
	var out struct {
		Count int `json:"count"`
		Keys  []struct {
			Fingerprint string   `json:"fingerprint"`
			Name        string   `json:"name"`
			Tables      []string `json:"tables"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("bad json: %v (%s)", err, body)
	}
	if out.Count < 2 || len(out.Keys) != out.Count {
		t.Fatalf("expected both keys listed, got count=%d len=%d", out.Count, len(out.Keys))
	}
	if strings.Contains(string(body), tok) {
		t.Fatal("list leaked a plaintext token")
	}
	want := engine.KeyFingerprint(engine.TokenHash(tok))
	var fp string
	for _, k := range out.Keys {
		if k.Name == "leaky" {
			fp = k.Fingerprint
		}
	}
	if fp != want {
		t.Fatalf("fingerprint mismatch: got %q want %q", fp, want)
	}
	// 吊销前能用
	if code, _, _ := s.do("GET", "/v2/stats", "", tok); code != 200 {
		t.Fatalf("read key could not read stats: %d", code)
	}
	if code, body, _ := s.do("DELETE", "/v2/keys/"+fp, "", s.admin); code != 200 {
		t.Fatalf("revoke: %d %s", code, body)
	}
	// 吊销后立刻 401
	if code, _, _ := s.do("GET", "/v2/stats", "", tok); code != 401 {
		t.Fatalf("revoked key still works: %d", code)
	}
	// 重复吊销 → 404，而不是假装成功
	if code, _, _ := s.do("DELETE", "/v2/keys/"+fp, "", s.admin); code != 404 {
		t.Fatalf("second revoke = %d, want 404", code)
	}
}

func TestDeniedAccessIsAudited(t *testing.T) {
	s := newSecServer(t)
	write, err := s.eng.IssueKey("app", engine.ScopeWrite)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := s.eng.AuditCount()
	if code, _ := s.sql(`DROP TABLE whatever`, write); code != 403 {
		t.Fatalf("write key DDL = %d, want 403", code)
	}
	after, _ := s.eng.AuditCount()
	if after <= before {
		t.Fatalf("denied DDL was not audited: %d → %d", before, after)
	}
	code, body, _ := s.do("GET", "/v2/audit?limit=5", "", s.admin)
	if code != 200 {
		t.Fatalf("audit endpoint: %d %s", code, body)
	}
	if !strings.Contains(string(body), `"action":"sql.denied"`) && !strings.Contains(string(body), `"result":"denied"`) {
		t.Fatalf("audit entry missing: %s", body)
	}
}

func TestSuccessfulDDLIsAudited(t *testing.T) {
	s := newSecServer(t)
	if code, body := s.sql(`CREATE TABLE audited (id text primary key)`, s.admin); code != 200 {
		t.Fatalf("create: %d %s", code, body)
	}
	entries, err := s.eng.ListAudit(20, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Action == "ddl" && e.Target == "audited" {
			found = true
		}
	}
	if !found {
		t.Fatalf("successful CREATE TABLE not audited: %+v", entries)
	}
}

func TestMetricsNeedsKeyUnlessPublic(t *testing.T) {
	s := newSecServer(t)
	if code, _, _ := s.do("GET", "/v2/metrics", "", ""); code != 401 {
		t.Fatalf("metrics without key = %d, want 401", code)
	}
	read, err := s.eng.IssueKey("prom", engine.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.do("GET", "/v2/metrics", "", read); code != 200 {
		t.Fatalf("metrics with read key = %d, want 200", code)
	}

	// 显式打开开关后才免鉴权（给「已经在内网、反代只允许抓取端」的场景留一个开关）
	eng, err := engine.Open(engine.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	srv := httptest.NewServer(New(eng).WithMetricsPublic(true).Routes())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/v2/metrics")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("metrics with -metrics-public = %d, want 200", resp.StatusCode)
	}
}

func TestSecurityHeaders(t *testing.T) {
	s := newSecServer(t)
	_, _, h := s.do("GET", "/v2/health", "", "")
	if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing security headers: %v", h)
	}
	if h.Get("Cache-Control") != "no-store" {
		t.Fatalf("API response is cacheable: %q", h.Get("Cache-Control"))
	}
	// 控制台页面要有 CSP，且不能因为内联脚本而被我们自己的策略打坏：
	// 这里只验证头存在（页面本体由 web/ 静态文件决定）。
	_, _, h2 := s.do("GET", "/", "", "")
	if csp := h2.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Fatalf("console CSP missing: %q", csp)
	}
}

func TestLoginBackoffSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	eng, err := engine.Open(engine.Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.CreateUser("alice", "harbor-quiet-42", engine.ScopeRead); err != nil {
		t.Fatal(err)
	}
	key := "alice|10.0.0.1"
	for i := 0; i < 5; i++ {
		eng.LoginFail(key)
	}
	if d := eng.LoginLocked(key); d <= 0 {
		t.Fatal("five failures did not lock")
	}
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	// 重开同一个目录：锁必须还在（这就是「只放内存」修掉的那个洞）
	eng2, err := engine.Open(engine.Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()
	if d := eng2.LoginLocked(key); d <= 0 {
		t.Fatal("lock disappeared after restart")
	}
	eng2.LoginOK(key)
	if d := eng2.LoginLocked(key); d != 0 {
		t.Fatalf("LoginOK did not clear the lock: %s", d)
	}
}

func TestForeignKeyCascadeCannotEscapeTableScope(t *testing.T) {
	s := newSecServer(t)
	stmts := []string{
		`CREATE TABLE parent (id text primary key, n int)`,
		`CREATE TABLE child (id text primary key, pid text REFERENCES parent(id) ON DELETE CASCADE)`,
		`INSERT INTO parent (id,n) VALUES ('p1',1)`,
		`INSERT INTO child (id,pid) VALUES ('c1','p1')`,
	}
	for _, q := range stmts {
		if code, body := s.sql(q, s.admin); code != 200 {
			t.Fatalf("%s: %d %s", q, code, body)
		}
	}
	// 只给了 parent 权限：DELETE 会把 child 的行级联删掉，必须被挡住
	scoped, err := s.eng.IssueKeyEx(engine.KeySpec{Name: "parent-only", Scope: engine.ScopeWrite, Tables: []string{"parent"}})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := s.sql(`DELETE FROM parent WHERE id='p1'`, scoped); code != 403 {
		t.Fatalf("cascade escaped the table scope: %d %s", code, body)
	}
	// 子表也在白名单里就允许（并且级联真的生效）
	both, err := s.eng.IssueKeyEx(engine.KeySpec{Name: "parent-child", Scope: engine.ScopeWrite, Tables: []string{"parent", "child"}})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := s.sql(`DELETE FROM parent WHERE id='p1'`, both); code != 200 {
		t.Fatalf("allowed cascade failed: %d %s", code, body)
	}
	if code, body := s.sql(`SELECT COUNT(*) FROM child`, s.admin); code != 200 || !strings.Contains(string(body), `"rows":[[0]]`) {
		t.Fatalf("cascade did not remove the child row: %d %s", code, body)
	}
}

func TestTableScopedKeyCannotReadChangesFeed(t *testing.T) {
	s := newSecServer(t)
	scoped, err := s.eng.IssueKeyEx(engine.KeySpec{Name: "orders-only", Scope: engine.ScopeRead, Tables: []string{"orders"}})
	if err != nil {
		t.Fatal(err)
	}
	if code, body, _ := s.do("GET", "/v2/changes?limit=10", "", scoped); code != 403 {
		t.Fatalf("table-scoped key read the whole changes feed: %d %s", code, body)
	}
}
