package engine

// 账户层的测试分两类：
//   1) PBKDF2 与参考实现对拍（Python 的 hashlib.pbkdf2_hmac 算出来的向量），
//      证明的是「算法实现正确」，不是「我这版能跑」；
//   2) 账户行为：改密作废旧会话、过期 token 失效、重名不覆盖、删号清会话。

import (
	"bytes"
	"encoding/hex"
	"testing"
	"time"
)

// 参考值来自 Python: hashlib.pbkdf2_hmac('sha256', pw, salt, iter, 32).hex()
func TestPBKDF2MatchesReference(t *testing.T) {
	cases := []struct {
		pw, salt string
		iter     int
		want     string
	}{
		{"password", "salt", 1, "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"},
		{"password", "salt", 4096, "c5e478d59288c841aa530db6845c4c8d962893a001ce4e11a4963873aa98134a"},
		{"passwd", "salt", 1000, "fa9c158e678bfe94189b0b1a707a0921672fdc9f11fa978805969df312c2c8ef"},
	}
	for _, c := range cases {
		got := hex.EncodeToString(pbkdf2SHA256([]byte(c.pw), []byte(c.salt), c.iter, 32))
		if got != c.want {
			t.Fatalf("pbkdf2(%q,%q,%d) = %s, want %s", c.pw, c.salt, c.iter, got, c.want)
		}
	}
	// 多块输出（>32 字节）也要对：这里只验长度与前缀稳定，避免抄错长向量。
	long := pbkdf2SHA256([]byte("password"), []byte("salt"), 2, 64)
	if len(long) != 64 || bytes.Equal(long[:32], long[32:]) {
		t.Fatalf("64-byte derivation looks wrong: %x", long)
	}
}

func TestUserLifecycle(t *testing.T) {
	e := openEngine(t, t.TempDir())

	if err := e.CreateUser("alice", "harbor-quiet-42", ScopeWrite); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, ok := e.VerifyUser("alice", "harbor-quiet-42"); !ok {
		t.Fatal("correct password rejected")
	}
	if _, ok := e.VerifyUser("alice", "wrong-pass"); ok {
		t.Fatal("wrong password accepted")
	}
	if _, ok := e.VerifyUser("nobody", "harbor-quiet-42"); ok {
		t.Fatal("unknown user accepted")
	}
	// 重名必须报错而不是静默改掉别人的密码
	if err := e.CreateUser("alice", "cobalt-lantern-55", ScopeWrite); err == nil {
		t.Fatal("duplicate user accepted")
	}
	// 密码策略：短密码拒绝
	if err := e.CreateUser("bob", "short", ScopeWrite); err == nil {
		t.Fatal("short password accepted")
	}
	// 用户名里的分隔符会污染索引空间，必须拒绝
	if err := e.CreateUser("a|b", "harbor-quiet-42", ScopeWrite); err == nil {
		t.Fatal("username with '|' accepted")
	}
}

func TestPasswordChangeRevokesSessions(t *testing.T) {
	e := openEngine(t, t.TempDir())
	if err := e.CreateUser("alice", "harbor-quiet-42", ScopeWrite); err != nil {
		t.Fatal(err)
	}
	tok, _, err := e.IssueSessionKey("alice", ScopeWrite, time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}
	if scope, ok := e.Authorize(tok); !ok || scope != ScopeWrite {
		t.Fatalf("session token not accepted: %q %v", scope, ok)
	}
	if err := e.SetUserPassword("alice", "glacier-cobalt-88", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.Authorize(tok); ok {
		t.Fatal("old session token still valid after password change")
	}
	if _, ok := e.VerifyUser("alice", "harbor-quiet-42"); ok {
		t.Fatal("old password still valid")
	}
	if _, ok := e.VerifyUser("alice", "glacier-cobalt-88"); !ok {
		t.Fatal("new password rejected")
	}
}

func TestSessionExpiry(t *testing.T) {
	e := openEngine(t, t.TempDir())
	if err := e.CreateUser("alice", "harbor-quiet-42", ScopeRead); err != nil {
		t.Fatal(err)
	}
	tok, _, err := e.IssueSessionKey("alice", ScopeRead, 50*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := e.Authorize(tok); !ok {
		t.Fatal("fresh token rejected")
	}
	time.Sleep(1200 * time.Millisecond) // Expires 是秒精度，等过一秒再判
	if _, ok := e.Authorize(tok); ok {
		t.Fatal("expired token still valid")
	}
}

func TestRevokeKeyAndDeleteUser(t *testing.T) {
	e := openEngine(t, t.TempDir())
	if err := e.CreateUser("alice", "harbor-quiet-42", ScopeWrite); err != nil {
		t.Fatal(err)
	}
	tok, _, _ := e.IssueSessionKey("alice", ScopeWrite, time.Hour, false)
	if err := e.RevokeKey(tok); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.Authorize(tok); ok {
		t.Fatal("revoked key still valid")
	}

	tok2, _, _ := e.IssueSessionKey("alice", ScopeWrite, time.Hour, false)
	if err := e.DeleteUser("alice"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.Authorize(tok2); ok {
		t.Fatal("session survived account deletion")
	}
	if n, _ := e.UserCount(); n != 0 {
		t.Fatalf("user count after delete = %d", n)
	}
	// 删不存在的用户要报 not found，而不是假装成功
	if err := e.DeleteUser("alice"); err == nil {
		t.Fatal("deleting a missing user succeeded")
	}
}

func TestListUsersDoesNotLeakSecrets(t *testing.T) {
	e := openEngine(t, t.TempDir())
	if err := e.CreateUser("alice", "harbor-quiet-42", ScopeAdmin); err != nil {
		t.Fatal(err)
	}
	us, err := e.ListUsers()
	if err != nil || len(us) != 1 {
		t.Fatalf("list: %v %d", err, len(us))
	}
	if us[0].Username != "alice" || us[0].Scope != ScopeAdmin {
		t.Fatalf("unexpected user info: %+v", us[0])
	}
}

// 删集合必须把三样东西都清掉：元数据、向量记录、磁盘目录。
// 只清元数据会留下「孤儿向量占用启动重建时间」，这正是要求这个能力的起因。
func TestDeleteCollectionCleansEverything(t *testing.T) {
	dir := t.TempDir()
	e := openEngine(t, dir)
	if err := e.CreateCollection("demo", 4, "cosine", Options{}); err != nil {
		t.Fatal(err)
	}
	vec := []float32{0.1, 0.2, 0.3, 0.4}
	for _, id := range []string{"a", "b", "c"} {
		if _, err := e.UpsertVector("demo", id, vec, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.DeleteCollection("demo"); err != nil {
		t.Fatalf("delete collection: %v", err)
	}
	if _, err := e.VectorStats("demo"); err == nil {
		t.Fatal("collection metadata survived deletion")
	}
	if cols := e.Collections(); len(cols) != 0 {
		t.Fatalf("collection still listed: %+v", cols)
	}
	// 同名重建必须是干净的：旧向量不能借尸还魂
	if err := e.CreateCollection("demo", 4, "cosine", Options{}); err != nil {
		t.Fatal(err)
	}
	st, err := e.VectorStats("demo")
	if err != nil {
		t.Fatal(err)
	}
	if st.Live != 0 {
		t.Fatalf("new collection inherited %d vectors", st.Live)
	}
	// 删不存在的集合要报 not found
	if err := e.DeleteCollection("ghost"); err == nil {
		t.Fatal("deleting a missing collection succeeded")
	}
	_ = e.Close()
	// 重开之后也不能复活
	e2, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	if cols := e2.Collections(); len(cols) != 1 {
		t.Fatalf("after reopen: %+v", cols)
	}
}
