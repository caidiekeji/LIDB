package engine

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 锚定的价值：能抓到「整链重算」——verify 看不出来的那种。
func TestAuditAnchorDetectsChainRewrite(t *testing.T) {
	dir := t.TempDir()
	anchorPath := filepath.Join(t.TempDir(), "audit.anchor")
	key := bytes.Repeat([]byte{7}, 32)
	e, err := Open(Options{Dir: dir, AuditKey: key})
	if err != nil {
		t.Fatal(err)
	}
	e.SetAuditAnchor(anchorPath)
	for i := 0; i < 5; i++ {
		if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "login.ok", Result: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := e.AnchorAudit()
	if err != nil {
		t.Fatal(err)
	}
	if rec.Checked != 5 || rec.Tail == "" || rec.Mac == "" {
		t.Fatalf("anchor record = %+v", rec)
	}
	rep, err := e.VerifyAnchor()
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || rep.Checked != 5 {
		t.Fatalf("fresh anchor should verify: %+v", rep)
	}

	// 攻击：把整条链按新内容重算一遍（拿审计密钥的人能做到），verify 依然通过……
	if err := e.db.Close(); err != nil {
		t.Fatal(err)
	}
	e2, err := Open(Options{Dir: dir, AuditKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	e2.SetAuditAnchor(anchorPath)
	kv, err := e2.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0)
	if err != nil {
		t.Fatal(err)
	}
	prev := ""
	for _, p := range kv {
		var en AuditEntry
		if json.Unmarshal(p.Value, &en) != nil {
			t.Fatal(err)
		}
		en.Detail = "重算过的内容"
		en.Prev = prev
		en.Mac = auditMAC(key, en)
		prev = en.Mac
		val, _ := json.Marshal(en)
		if _, err := e2.db.Put(string(p.Key), val); err != nil {
			t.Fatal(err)
		}
	}
	// 称职的对手会连链尾指针一起改：否则 VerifyAudit 自己就能发现末尾被替换。
	if _, err := e2.db.Put(auditTailKey, []byte(prev)); err != nil {
		t.Fatal(err)
	}
	if rep, err := e2.VerifyAudit(); err != nil || !rep.OK {
		t.Fatalf("rewritten chain passes verify by design, got %+v %v", rep, err)
	}
	// ……但锚定不认：重算后的 tail 与锚定里的对不上。
	rep, err = e2.VerifyAnchor()
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || !strings.Contains(rep.Reason, "tail") {
		t.Fatalf("anchor must catch the rewrite: %+v", rep)
	}
}

// 锚定文件是 append-only 的链：第二条的 prev 必须等于第一条的 mac。
func TestAuditAnchorChainsRecords(t *testing.T) {
	dir := t.TempDir()
	anchorPath := filepath.Join(t.TempDir(), "a.anchor")
	e, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	e.SetAuditAnchor(anchorPath)
	for i := 0; i < 3; i++ {
		if err := e.Audit(AuditEntry{Actor: "u", Action: "login.ok"}); err != nil {
			t.Fatal(err)
		}
		r1, err := e.AnchorAudit()
		if err != nil {
			t.Fatal(err)
		}
		r2, err := e.AnchorAudit()
		if err != nil {
			t.Fatal(err)
		}
		if r2.Prev != r1.Mac {
			t.Fatalf("anchor chain broken: %s != %s", r2.Prev, r1.Mac)
		}
	}
	raw, err := os.ReadFile(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), "\n"); n != 6 {
		t.Fatalf("anchor file lines = %d, want 6", n)
	}
	rep, err := e.VerifyAnchor()
	if err != nil || !rep.OK {
		t.Fatalf("anchor verify: %+v %v", rep, err)
	}
	if rep.Anchors != 6 {
		t.Fatalf("anchors = %d", rep.Anchors)
	}
}

// 链已经坏了就不许锚定：把坏状态固化成「权威」比不锚更糟。
func TestAuditAnchorRefusesBrokenChain(t *testing.T) {
	dir := t.TempDir()
	e, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	e.SetAuditAnchor(filepath.Join(t.TempDir(), "a.anchor"))
	for i := 0; i < 2; i++ {
		if err := e.Audit(AuditEntry{Actor: "u", Action: "login.ok"}); err != nil {
			t.Fatal(err)
		}
	}
	kv, _ := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0)
	var en AuditEntry
	_ = json.Unmarshal(kv[0].Value, &en)
	en.Detail = "改过"
	val, _ := json.Marshal(en)
	if _, err := e.db.Put(string(kv[0].Key), val); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AnchorAudit(); err == nil {
		t.Fatal("anchoring a broken chain must fail")
	}
}

// 锚定文件同样要能承受「事后补上审计密钥」：先没有密钥锚了几条（SHA-256），
// 之后带上 -audit-key-file 启动，旧锚定不能被判成被改动。
func TestAuditAnchorAfterAddingKey(t *testing.T) {
	dir := t.TempDir()
	anchorPath := filepath.Join(t.TempDir(), "a.anchor")
	e, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	e.SetAuditAnchor(anchorPath)
	for i := 0; i < 3; i++ {
		if err := e.Audit(AuditEntry{Actor: "u", Action: "login.ok"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.AnchorAudit(); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	key := bytes.Repeat([]byte{11}, 32)
	e, err = Open(Options{Dir: dir, AuditKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	e.SetAuditAnchor(anchorPath)
	rep, err := e.VerifyAnchor()
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK {
		t.Fatalf("old sha anchors must stay valid after adding a key: %+v", rep)
	}
	if _, err := e.AnchorAudit(); err != nil {
		t.Fatalf("append after key change: %v", err)
	}
	if rep, err = e.VerifyAnchor(); err != nil || !rep.OK {
		t.Fatalf("mixed-kind anchor file must verify: %+v %v", rep, err)
	}
}

// 改锚定文件本身（连 tail 一起改）必须被指出来：否则「改锚定」就是零成本，
// 锚定也就没有意义了。
func TestAuditAnchorFileTamperDetected(t *testing.T) {
	dir := t.TempDir()
	anchorPath := filepath.Join(t.TempDir(), "a.anchor")
	e, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	e.SetAuditAnchor(anchorPath)
	for i := 0; i < 2; i++ {
		if err := e.Audit(AuditEntry{Actor: "u", Action: "login.ok"}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := e.AnchorAudit(); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var rec AnchorRecord
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatal(err)
	}
	rec.Tail = strings.Repeat("ab", 32) // 顺手把 tail 也改掉，光靠 tail 比对是抓不到的
	b, _ := json.Marshal(rec)
	lines[0] = string(b)
	if err := os.WriteFile(anchorPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := e.VerifyAnchor()
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || rep.BadLine != 1 || !strings.Contains(rep.Reason, "锚定") {
		t.Fatalf("tampered anchor file must be caught: %+v", rep)
	}
}

// 崩溃窗口：锚定行已 fsync、库里的指针还没写。这是「文件比指针多」，
// 不是「尾部被删」——以前会误报，这条固定住正确方向。
func TestAnchorPointerBehindIsNotDeletion(t *testing.T) {
	dir := t.TempDir()
	anchorPath := filepath.Join(t.TempDir(), "audit.anchor")
	key := bytes.Repeat([]byte{3}, 32)
	e, err := Open(Options{Dir: dir, AuditKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer e.db.Close()
	e.SetAuditAnchor(anchorPath)

	if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "a", Result: "ok"}); err != nil {
		t.Fatal(err)
	}
	first, err := e.AnchorAudit()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "b", Result: "ok"}); err != nil {
		t.Fatal(err)
	}
	second, err := e.AnchorAudit()
	if err != nil {
		t.Fatal(err)
	}
	// 模拟「第二行落盘了、指针没写成」：把指针退回第一条。
	ptr, _ := json.Marshal(anchorPtr{N: first.N, Mac: first.Mac})
	if _, err := e.db.Put(anchorPtrKey, ptr); err != nil {
		t.Fatal(err)
	}
	rep, err := e.VerifyAnchor()
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || rep.Pending != 1 {
		t.Fatalf("pointer behind file must still verify, pending=1: %+v", rep)
	}

	// 反过来：真的删掉最后一行锚定，必须被抓到。
	raw, err := os.ReadFile(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("want 2 anchor lines, got %d", len(lines))
	}
	if err := os.WriteFile(anchorPath, append(lines[0], '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	ptr2, _ := json.Marshal(anchorPtr{N: second.N, Mac: second.Mac})
	if _, err := e.db.Put(anchorPtrKey, ptr2); err != nil {
		t.Fatal(err)
	}
	rep, err = e.VerifyAnchor()
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || !strings.Contains(rep.Reason, "被删") {
		t.Fatalf("deleted tail anchor must fail: %+v", rep)
	}
}

// TSA 孤儿 token：token 先写、锚定行没写成。以前会被判成「尾部锚定行被删」。
func TestTSAOrphanTokenIsNotDeletion(t *testing.T) {
	f := newFakeTSA(t)
	srv := f.serve(t)
	defer srv.Close()

	dir := t.TempDir()
	anchorPath := filepath.Join(t.TempDir(), "audit.anchor")
	e, err := Open(Options{Dir: dir, AuditKey: []byte("0123456789abcdef0123456789abcdef")})
	if err != nil {
		t.Fatal(err)
	}
	defer e.db.Close()
	e.SetAuditAnchor(anchorPath)
	e.SetAuditTSA(srv.URL, nil, 5*time.Second)
	if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "a", Result: "ok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AnchorAudit(); err != nil {
		t.Fatal(err)
	}
	// 追加一条没人引用的 token（模拟 requestTSA 成功、锚定行写失败）。
	orphan, _ := json.Marshal(tsLine{Ts: 1, GenTime: 1, Hash: "0011223344556677", Token: "AAAA"})
	fh, err := os.OpenFile(tsaPathFor(anchorPath), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.Write(append(orphan, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := fh.Close(); err != nil {
		t.Fatal(err)
	}
	rep, err := e.VerifyAnchor()
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK {
		t.Fatalf("orphan token must not fail verification: %+v", rep)
	}
	if rep.TSA.Orphans != 1 {
		t.Fatalf("want 1 orphan, got %+v", rep.TSA)
	}
}
