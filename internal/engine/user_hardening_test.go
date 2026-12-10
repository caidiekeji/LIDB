package engine

// 口令哈希参数回归：旧迭代次数的账户在登录成功后就地升级，不能等到改密。

import (
	"encoding/hex"
	"testing"
)

func TestVerifyUserUpgradesLegacyIter(t *testing.T) {
	e, err := Open(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	const pass = "Zx9k-pass-2026"
	if err := e.CreateUser("bob", pass, ScopeRead); err != nil {
		t.Fatal(err)
	}
	u, ok := e.getUser("bob")
	if !ok {
		t.Fatal("user missing")
	}
	if u.Iter != DefaultPBKDF2Iter {
		t.Fatalf("new user iter = %d, want %d", u.Iter, DefaultPBKDF2Iter)
	}
	// 模拟老库：迭代次数退回 1000，哈希按 1000 轮重算。
	legacy := u
	legacy.Iter = 1000
	legacy.Hash = hex.EncodeToString(pbkdf2SHA256([]byte(pass), []byte(legacy.Salt), 1000, 32))
	if err := e.putUser(legacy); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.VerifyUser("bob", pass); !ok {
		t.Fatal("legacy password must still verify")
	}
	u, _ = e.getUser("bob")
	if u.Iter != DefaultPBKDF2Iter {
		t.Fatalf("iter after login = %d, want %d", u.Iter, DefaultPBKDF2Iter)
	}
	if _, ok := e.VerifyUser("bob", pass); !ok {
		t.Fatal("password must still verify after rehash")
	}
	if _, ok := e.VerifyUser("bob", "wrong-password"); ok {
		t.Fatal("wrong password accepted")
	}
}
