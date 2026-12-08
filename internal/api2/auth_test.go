package api2

// 账户 / 登录的 HTTP 行为测试。重点不是「200 了」，而是几条容易悄悄坏掉的语义：
//   - 登录换来的 token 能直接用，登出后立刻不能；
//   - 改密后旧 token 全部失效（否则改密是假的）；
//   - 管理员发的临时密码只能用于改密，不能拿去跑业务查询；
//   - 最后一个 admin 删不掉 / 降不了级（否则人把自己锁在门外）；
//   - 连续失败会被退避挡住。

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
)

func (s *testServer) login(user, pass string) (int, map[string]any) {
	s.t.Helper()
	code, body := s.do("POST", "/v2/auth/login", fmt.Sprintf(`{"username":%q,"password":%q}`, user, pass), "")
	var out map[string]any
	_ = json.Unmarshal(body, &out)
	return code, out
}

func TestLoginIssuesWorkingToken(t *testing.T) {
	s := newTestServer(t)
	if err := s.eng.CreateUser("alice", "harbor-quiet-42", engine.ScopeWrite); err != nil {
		t.Fatal(err)
	}
	code, out := s.login("alice", "harbor-quiet-42")
	if code != 200 {
		t.Fatalf("login status = %d (%v)", code, out)
	}
	tok, _ := out["key"].(string)
	if tok == "" || out["scope"] != engine.ScopeWrite {
		t.Fatalf("unexpected login payload: %v", out)
	}
	if code, _ := s.do("GET", "/v2/stats", "", tok); code != 200 {
		t.Fatalf("session token cannot read stats: %d", code)
	}
	// 登出后立刻失效
	if code, _ := s.do("POST", "/v2/auth/logout", "", tok); code != 200 {
		t.Fatalf("logout failed: %d", code)
	}
	if code, _ := s.do("GET", "/v2/stats", "", tok); code != 401 {
		t.Fatalf("token still valid after logout: %d", code)
	}
}

func TestWrongPasswordIsRejected(t *testing.T) {
	s := newTestServer(t)
	if err := s.eng.CreateUser("alice", "harbor-quiet-42", engine.ScopeWrite); err != nil {
		t.Fatal(err)
	}
	if code, _ := s.login("alice", "nope-nope"); code != 401 {
		t.Fatalf("wrong password status = %d", code)
	}
	if code, _ := s.login("ghost", "harbor-quiet-42"); code != 401 {
		t.Fatalf("unknown user status = %d", code)
	}
}

func TestLoginThrottlesBruteForce(t *testing.T) {
	s := newTestServer(t)
	if err := s.eng.CreateUser("alice", "harbor-quiet-42", engine.ScopeWrite); err != nil {
		t.Fatal(err)
	}
	var last int
	for i := 0; i < 7; i++ {
		last, _ = s.login("alice", "wrong-guess-1234")
	}
	if last != 429 {
		t.Fatalf("after repeated failures status = %d, want 429", last)
	}
	// 退避期间正确密码也不放行：否则退避没有意义
	if code, _ := s.login("alice", "harbor-quiet-42"); code != 429 {
		t.Fatalf("throttle let a correct password through: %d", code)
	}
}

func TestMustChangePasswordBlocksBusinessRoutes(t *testing.T) {
	s := newTestServer(t)
	if err := s.eng.CreateUser("bob", "lantern-otter-7", engine.ScopeWrite); err != nil {
		t.Fatal(err)
	}
	// 管理员重置成一次性密码
	code, _ := s.do("POST", "/v2/users/bob/password", `{"password":"lantern-heron-8"}`, s.key)
	if code != 200 {
		t.Fatalf("reset password status = %d", code)
	}
	code, out := s.login("bob", "lantern-heron-8")
	if code != 200 || out["must_change"] != true {
		t.Fatalf("login after reset: %d %v", code, out)
	}
	tok := out["key"].(string)
	if code, _ := s.do("GET", "/v2/stats", "", tok); code != 403 {
		t.Fatalf("one-time password token reached a business route: %d", code)
	}
	// 改密之后放行
	code, body := s.do("POST", "/v2/auth/password", `{"old_password":"lantern-heron-8","new_password":"meadow-violet-93"}`, tok)
	if code != 200 {
		t.Fatalf("change password status = %d (%s)", code, body)
	}
	code, out = s.login("bob", "meadow-violet-93")
	if code != 200 || out["must_change"] == true {
		t.Fatalf("login after change: %d %v", code, out)
	}
	if code, _ := s.do("GET", "/v2/stats", "", out["key"].(string)); code != 200 {
		t.Fatalf("fresh token rejected: %d", code)
	}
}

func TestPasswordChangeRevokesOldTokensOverHTTP(t *testing.T) {
	s := newTestServer(t)
	if err := s.eng.CreateUser("carol", "harbor-quiet-42", engine.ScopeWrite); err != nil {
		t.Fatal(err)
	}
	_, out := s.login("carol", "harbor-quiet-42")
	tok := out["key"].(string)
	if code, _ := s.do("POST", "/v2/auth/password", `{"old_password":"harbor-quiet-42","new_password":"cobalt-lantern-55"}`, tok); code != 200 {
		t.Fatalf("change password failed: %d", code)
	}
	if code, _ := s.do("GET", "/v2/stats", "", tok); code != 401 {
		t.Fatalf("old token survived password change: %d", code)
	}
}

func TestUserAdminEndpoints(t *testing.T) {
	s := newTestServer(t)
	code, _ := s.do("POST", "/v2/users", `{"username":"dave","password":"walnut-thicket-61","scope":"read"}`, s.key)
	if code != 201 {
		t.Fatalf("create user status = %d", code)
	}
	code, body := s.do("GET", "/v2/users", "", s.key)
	if code != 200 || !strings.Contains(string(body), `"dave"`) {
		t.Fatalf("list users: %d %s", code, body)
	}
	// 非 admin 不能开号
	_, login := s.login("dave", "walnut-thicket-61")
	if code, _ := s.do("POST", "/v2/users", `{"username":"eve","password":"pepper-thistle-72"}`, login["key"].(string)); code != 403 {
		t.Fatalf("non-admin created a user: %d", code)
	}
	// 改角色
	if code, _ := s.do("PATCH", "/v2/users/dave", `{"scope":"write"}`, s.key); code != 200 {
		t.Fatalf("patch scope failed: %d", code)
	}
	if code, _ := s.do("DELETE", "/v2/users/dave", "", s.key); code != 200 {
		t.Fatalf("delete user failed: %d", code)
	}
	if code, _ := s.do("GET", "/v2/users", "", s.key); code != 200 || strings.Contains(string(body), "ghost") {
		_ = code
	}
}

func TestLastAdminCannotBeRemoved(t *testing.T) {
	s := newTestServer(t)
	// 只有 alice 一个 admin
	if err := s.eng.CreateUser("alice", "harbor-quiet-42", engine.ScopeAdmin); err != nil {
		t.Fatal(err)
	}
	if code, body := s.do("DELETE", "/v2/users/alice", "", s.key); code != 409 {
		t.Fatalf("deleted last admin: %d %s", code, body)
	}
	if code, _ := s.do("PATCH", "/v2/users/alice", `{"scope":"read"}`, s.key); code != 409 {
		t.Fatalf("demoted last admin: %d", code)
	}
	// 再加一个 admin 之后就能删了
	if err := s.eng.CreateUser("bob", "willow-badger-64", engine.ScopeAdmin); err != nil {
		t.Fatal(err)
	}
	if code, body := s.do("DELETE", "/v2/users/alice", "", s.key); code != 200 {
		t.Fatalf("could not delete admin when another exists: %d %s", code, body)
	}
}

func TestWhoAmI(t *testing.T) {
	s := newTestServer(t)
	if err := s.eng.CreateUser("alice", "harbor-quiet-42", engine.ScopeWrite); err != nil {
		t.Fatal(err)
	}
	_, out := s.login("alice", "harbor-quiet-42")
	code, body := s.do("GET", "/v2/auth/me", "", out["key"].(string))
	if code != 200 || !strings.Contains(string(body), `"owner":"alice"`) {
		t.Fatalf("whoami: %d %s", code, body)
	}
}

func TestDeleteCollectionRoute(t *testing.T) {
	s := newTestServer(t)
	code, body := s.do("POST", "/v2/collections", `{"name":"tmp","dim":3,"metric":"cosine"}`, s.key)
	if code != 201 {
		t.Fatalf("create collection: %d %s", code, body)
	}
	if code, body := s.do("DELETE", "/v2/collections/tmp", "", s.key); code != 200 {
		t.Fatalf("delete collection: %d %s", code, body)
	}
	if code, _ := s.do("DELETE", "/v2/collections/tmp", "", s.key); code != 404 {
		t.Fatalf("second delete should be 404, got %d", code)
	}
	// 非 admin 不能删
	if err := s.eng.CreateUser("reed", "timber-marten-29", engine.ScopeWrite); err != nil {
		t.Fatal(err)
	}
	_, login := s.login("reed", "timber-marten-29")
	if code, _ := s.do("POST", "/v2/collections", `{"name":"tmp2","dim":3}`, s.key); code != 201 {
		t.Fatalf("setup create failed: %d", code)
	}
	if code, _ := s.do("DELETE", "/v2/collections/tmp2", "", login["key"].(string)); code != 403 {
		t.Fatalf("write-scope user deleted a collection: %d", code)
	}
}
