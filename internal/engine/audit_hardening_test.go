package engine

// 审计链的完整性回归：写入原子性、末尾截断、锚定尾部删除。

import (
	"os"
	"strings"
	"testing"
)

// 记录、链尾、ts 必须落在同一个提交里：否则「记录在、链尾旧」会让重启后的链永久断裂。
func TestAuditWritesAreAtomic(t *testing.T) {
	e, err := Open(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if err := e.Audit(AuditEntry{Actor: "u", Action: "login.ok"}); err != nil {
		t.Fatal(err)
	}
	kv, err := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 1)
	if err != nil || len(kv) != 1 {
		t.Fatalf("scan: %v %d", err, len(kv))
	}
	_, tsRec, err := e.db.GetVersioned(string(kv[0].Key))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{auditTailKey, auditTsKey} {
		_, ts, err := e.db.GetVersioned(k)
		if err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		if ts != tsRec {
			t.Fatalf("%s ts=%d, audit record ts=%d: not one commit", k, ts, tsRec)
		}
	}
}

// 删掉最后一条审计：剩下的链仍然自洽，只有链尾指针能发现。
func TestAuditTailTruncationDetected(t *testing.T) {
	e, err := Open(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for i := 0; i < 3; i++ {
		if err := e.Audit(AuditEntry{Actor: "u", Action: "login.ok"}); err != nil {
			t.Fatal(err)
		}
	}
	if rep, err := e.VerifyAudit(); err != nil || !rep.OK {
		t.Fatalf("baseline: %+v %v", rep, err)
	}
	kv, err := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Delete(string(kv[len(kv)-1].Key)); err != nil {
		t.Fatal(err)
	}
	rep, err := e.VerifyAudit()
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || !rep.TailMismatch {
		t.Fatalf("tail truncation not detected: %+v", rep)
	}
}

// 删掉锚定文件的最后一行：文件自身仍然首尾自洽，只有库里的锚定指针能发现。
func TestAnchorTailDeletionDetected(t *testing.T) {
	anchorPath := t.TempDir() + "/audit.anchor"
	e, err := Open(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	e.SetAuditAnchor(anchorPath)
	for i := 0; i < 2; i++ {
		if err := e.Audit(AuditEntry{Actor: "u", Action: "login.ok"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.AnchorAudit(); err != nil {
			t.Fatal(err)
		}
	}
	if rep, err := e.VerifyAnchor(); err != nil || !rep.OK || rep.Anchors != 2 {
		t.Fatalf("baseline: %+v %v", rep, err)
	}
	raw, err := os.ReadFile(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("anchor lines = %d", len(lines))
	}
	if err := os.WriteFile(anchorPath, []byte(lines[0]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := e.VerifyAnchor()
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || !strings.Contains(rep.Reason, "锚定行被删") {
		t.Fatalf("anchor truncation not detected: %+v", rep)
	}
}

// 变更流只导出数据键：凭据、会话、审计链、锁、幂等表、派生索引都不能出去。
func TestExportOnlyDataKeys(t *testing.T) {
	e, err := Open(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err := e.PutRecord("t", "a", []byte(`{"id":"a"}`)); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateUser("u1", "Zx9k-pass-2026", ScopeRead); err != nil {
		t.Fatal(err)
	}
	if _, err := e.IssueKey("k1", ScopeWrite); err != nil {
		t.Fatal(err)
	}
	if err := e.Audit(AuditEntry{Actor: "user:u1", Action: "login.ok"}); err != nil {
		t.Fatal(err)
	}
	res, err := e.Export(0, "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) == 0 {
		t.Fatal("no changes exported")
	}
	for _, c := range res.Changes {
		if !exportableKey(c.Key) {
			t.Fatalf("export leaked %q", c.Key)
		}
	}
	found := false
	for _, c := range res.Changes {
		if c.Key == "d|t|a" {
			found = true
		}
	}
	if !found {
		t.Fatalf("record missing from export: %+v", res.Changes)
	}
}
