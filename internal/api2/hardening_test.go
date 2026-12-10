package api2

// 越权与串号回归：变更流不得泄露内部键/策略数据，会话池不得跨 Key 复用。

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/authgate"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/policy"
)

// 变更流是底层键导出：任何带行/列策略的 Key 必须被拒，否则掩码列原文等于公开。
func TestChangesRejectsPolicyKey(t *testing.T) {
	s := newSecServer(t)
	if code, body := s.sql(`CREATE TABLE ch (id text primary key, tenant text, secret text)`, s.admin); code != 200 {
		t.Fatalf("create: %d %s", code, body)
	}
	if code, body := s.sql(`INSERT INTO ch (id, tenant, secret) VALUES ('a','t1','s1')`, s.admin); code != 200 {
		t.Fatalf("insert: %d %s", code, body)
	}
	scoped, err := s.eng.IssueKeyEx(engine.KeySpec{
		Name: "t1-only", Scope: engine.ScopeRead, Tables: []string{"ch"},
		Policy: policy.Policy{
			Rows: []policy.RowRule{{Table: "ch", Column: "tenant", Values: []string{"t1"}}},
			Cols: []policy.ColRule{{Table: "ch", Columns: []string{"secret"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if code, body, _ := s.do("GET", "/v2/changes", "", scoped); code != 403 {
		t.Fatalf("policy key must not read changes, got %d %s", code, body)
	}
	// 无策略的 read Key 仍可用，但不得看到任何内部键。
	plain, err := s.eng.IssueKeyEx(engine.KeySpec{Name: "plain", Scope: engine.ScopeRead})
	if err != nil {
		t.Fatal(err)
	}
	code, body, _ := s.do("GET", "/v2/changes?limit=500", "", plain)
	if code != 200 {
		t.Fatalf("plain read key: %d %s", code, body)
	}
	var out struct {
		Changes []struct {
			Key string `json:"key"`
		} `json:"changes"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("bad changes body: %v (%s)", err, body)
	}
	if len(out.Changes) == 0 {
		t.Fatal("changes feed empty: test cannot prove filtering")
	}
	for _, c := range out.Changes {
		for _, bad := range []string{"#usr|", "#sess|", "#audit|", "#auditmeta|", "#auth|", "#lock|", "#idem|", "#merge|", "idx|", "e|"} {
			if strings.HasPrefix(c.Key, bad) {
				t.Fatalf("changes leaked internal key %q", c.Key)
			}
		}
	}
}

// 同名 session 必须按 Key 隔离：否则另一把 Key 能读别人未提交的行，还能把别人的事务回滚掉。
func TestSessionNotSharedAcrossKeys(t *testing.T) {
	s := newSecServer(t)
	if code, body := s.sql(`CREATE TABLE sx (id text primary key, n int)`, s.admin); code != 200 {
		t.Fatalf("create: %d %s", code, body)
	}
	k1, err := s.eng.IssueKey("w1", engine.ScopeWrite)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := s.eng.IssueKey("w2", engine.ScopeWrite)
	if err != nil {
		t.Fatal(err)
	}
	code, out := sqlDo(t, s.base, k1, `BEGIN`, "same")
	if code != 200 {
		t.Fatalf("begin k1: %d %v", code, out)
	}
	if code, out := sqlDo(t, s.base, k1, `INSERT INTO sx (id, n) VALUES ('u', 1)`, "same"); code != 200 {
		t.Fatalf("insert k1: %d %v", code, out)
	}
	// k2 用同一个 session 名：看不到 k1 未提交的行
	out2 := sqlOK(t, s.base, k2, `SELECT COUNT(*) FROM sx`, "same")
	rows := out2["rows"].([]any)
	if n := rows[0].([]any)[0].(float64); n != 0 {
		t.Fatalf("k2 saw k1 uncommitted rows: %v", n)
	}
	// k2 的 ROLLBACK 不能作用到 k1 的事务
	sqlOK(t, s.base, k2, `ROLLBACK`, "same")
	if code, out := sqlDo(t, s.base, k1, `COMMIT`, "same"); code != 200 {
		t.Fatalf("k1 commit after k2 rollback: %d %v", code, out)
	}
	out3 := sqlOK(t, s.base, s.admin, `SELECT COUNT(*) FROM sx`, "")
	if n := out3["rows"].([]any)[0].([]any)[0].(float64); n != 1 {
		t.Fatalf("k1 transaction lost: rows = %v", n)
	}
}

// 登录闸门：同一来源的认证尝试在算哈希之前就被挡住（否则换用户名就能无限烧 CPU）。
func TestLoginThrottledBeforeHash(t *testing.T) {
	s := newSecServer(t)
	s.app.authGate = authgate.New(6, 1, 600, 100) // 0.1 次/秒：一次真实哈希的耗时补不回额度
	body := `{"username":"nobody","password":"whatever-123"}`
	if code, resp, _ := s.do("POST", "/v2/auth/login", body, ""); code != 401 {
		t.Fatalf("first attempt: %d %s", code, resp)
	}
	code, resp, hdr := s.do("POST", "/v2/auth/login", body, "")
	if code != 429 {
		t.Fatalf("second attempt must be throttled, got %d %s", code, resp)
	}
	if hdr.Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
}

// 一把 Key 用超过配额的不同会话名，只能挤掉自己最旧的会话，不能动别人的。
func TestSessionQuotaIsPerKey(t *testing.T) {
	p := newSessionPool()
	for i := 0; i < sessionPerKey; i++ {
		p.acquire(fmt.Sprintf("a%d|fpA|", i), "fpA")
	}
	p.acquire("b|fpB|", "fpB")
	p.acquire("a-new|fpA|", "fpA")
	var a, b int
	for _, s := range p.m {
		switch s.fp {
		case "fpA":
			a++
		case "fpB":
			b++
		}
	}
	if a != sessionPerKey {
		t.Fatalf("per-key quota not enforced: fpA has %d sessions", a)
	}
	if b != 1 {
		t.Fatalf("another key's session was evicted: fpB has %d", b)
	}
}
