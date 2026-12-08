package engine

import (
	"bytes"
	"encoding/json"
	"testing"
)

// 审计链：写入后能验通；改一条内容、删一条中间记录，都必须被指出来。
func TestAuditChainDetectsTampering(t *testing.T) {
	dir := t.TempDir()
	key := bytes.Repeat([]byte{9}, 32)
	e, err := Open(Options{Dir: dir, AuditKey: key})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "login.ok", Target: "admin", Result: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := e.VerifyAudit()
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || rep.Checked != 6 || !rep.Keyed {
		t.Fatalf("clean chain should verify: %+v", rep)
	}

	// 重启后链要能接上（否则每次重启都会把链打断，verify 变成永远报错）
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	e, err = Open(Options{Dir: dir, AuditKey: key})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "key.issue", Target: "k1"}); err != nil {
		t.Fatal(err)
	}
	rep, err = e.VerifyAudit()
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || rep.Checked != 7 {
		t.Fatalf("chain broke across restart: %+v", rep)
	}

	// 篡改：直接改库里一条审计的内容（模拟拿到写权限的人）
	kv, err := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(kv) < 3 {
		t.Fatalf("audit rows = %d", len(kv))
	}
	target := string(kv[2].Key)
	var en AuditEntry
	_ = json.Unmarshal(kv[2].Value, &en)
	en.Detail = "我把这条改了"
	raw, _ := json.Marshal(en)
	if _, err := e.db.Put(target, raw); err != nil {
		t.Fatal(err)
	}
	rep, err = e.VerifyAudit()
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || rep.FirstBadSeq != en.Seq {
		t.Fatalf("tampered chain not detected: %+v (bad seq want %d)", rep, en.Seq)
	}

	// 删除中间一条：prev 链接断裂
	e2dir := t.TempDir()
	e2, err := Open(Options{Dir: e2dir, AuditKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	for i := 0; i < 5; i++ {
		_ = e2.Audit(AuditEntry{Actor: "user:admin", Action: "login.ok"})
	}
	kv2, _ := e2.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0)
	if _, err := e2.db.Delete(string(kv2[1].Key)); err != nil {
		t.Fatal(err)
	}
	rep2, err := e2.VerifyAudit()
	if err != nil {
		t.Fatal(err)
	}
	if rep2.OK {
		t.Fatalf("deleted record not detected: %+v", rep2)
	}
	if rep2.FirstBadSeq != 0 && rep2.FirstBadSeq <= 1 {
		t.Logf("first bad seq = %d", rep2.FirstBadSeq)
	}
	_ = key
}
