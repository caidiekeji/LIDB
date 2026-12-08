package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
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

// 从 0.16.x 升上来时，库里已经有一批没有 Prev/Mac 的历史记录。它们不能被判成篡改，
// 但必须如实报出「有多少条无法校验」，否则 verify 会永远红着，最后没人看。
func TestAuditVerifyToleratesLegacyRows(t *testing.T) {
	dir := t.TempDir()
	e, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	// 手工塞 3 条 0.16.x 格式的记录（无 Prev/Mac），键格式与 Audit 一致。
	for i := 1; i <= 3; i++ {
		old := AuditEntry{Seq: uint64(i), Ts: uint64(100 + i), Time: "2026-01-01T00:00:00Z",
			Actor: "user:admin", Action: "login.ok", Target: "admin", Result: "ok"}
		val, _ := json.Marshal(old)
		key := fmt.Sprintf("%s%020d|%06d", auditPrefix, old.Ts, old.Seq)
		if _, err := e.db.Put(key, val); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "key.issue", Target: "n1"}); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := e.VerifyAudit()
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || rep.Checked != 6 || rep.Legacy != 3 {
		t.Fatalf("legacy rows should be reported, not treated as tampering: %+v", rep)
	}
	if rep.Tail == "" {
		t.Fatalf("tail missing: %+v", rep)
	}

	// 无 MAC 记录出现在链中间（删掉一条真记录再塞一条假的）必须报错。
	kv, err := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0)
	if err != nil {
		t.Fatal(err)
	}
	last := kv[len(kv)-1]
	var en AuditEntry
	_ = json.Unmarshal(last.Value, &en)
	en.Mac, en.Prev = "", ""
	val, _ := json.Marshal(en)
	if _, err := e.db.Put(string(last.Key), val); err != nil {
		t.Fatal(err)
	}
	rep, err = e.VerifyAudit()
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || rep.BadReason == "" {
		t.Fatalf("legacy row inside the chain must be rejected: %+v", rep)
	}
}

// 审计条数超上限会裁掉最旧的一段，链头指针因此指向已删记录：必须报 head_trimmed，
// 但不能报「篡改」，否则每次裁剪后监控都报警。
func TestAuditVerifyAfterTrim(t *testing.T) {
	dir := t.TempDir()
	e, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "login.ok", Result: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	// 手工裁掉最旧的 10 条，模拟 AuditKeep 触顶后的状态。
	kv, err := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if _, err := e.db.Delete(string(kv[i].Key)); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := e.VerifyAudit()
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || !rep.HeadTrimmed || rep.Checked != 30 {
		t.Fatalf("trimmed head must verify with head_trimmed=true: %+v", rep)
	}
}

// 给一个已经跑了很久的库补上 -audit-key-file：历史记录是 SHA-256 签的，
// 不能因为「现在有密钥了」就全被判成篡改 —— 那会让一次正常的安全加固
// 变成一条「审计链被改」的假警报，之后没人再信这个告警。
func TestAuditVerifyAfterAddingKey(t *testing.T) {
	dir := t.TempDir()
	e, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "login.ok"}); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := e.VerifyAudit()
	if err != nil || !rep.OK || rep.Unkeyed != 4 || rep.Keyed {
		t.Fatalf("unkeyed chain: %+v %v", rep, err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	key := bytes.Repeat([]byte{3}, 32)
	e, err = Open(Options{Dir: dir, AuditKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for i := 0; i < 2; i++ {
		if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "key.issue", Target: "k"}); err != nil {
			t.Fatal(err)
		}
	}
	rep, err = e.VerifyAudit()
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || !rep.Keyed || rep.Checked != 6 || rep.Unkeyed != 4 || rep.Unverifiable != 0 {
		t.Fatalf("adding a key must not break the old rows: %+v", rep)
	}

	// 新记录必须带算法标记。
	kv, err := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0)
	if err != nil || len(kv) != 6 {
		t.Fatalf("audit rows = %d %v", len(kv), err)
	}
	var newest AuditEntry
	if err := json.Unmarshal(kv[len(kv)-1].Value, &newest); err != nil {
		t.Fatal(err)
	}
	if newest.MacKind != macKindHMAC {
		t.Fatalf("new records must be marked hmac, got %q", newest.MacKind)
	}

	// 旧记录仍要能抓篡改：改一条 SHA 记录的内容。
	var old AuditEntry
	if err := json.Unmarshal(kv[1].Value, &old); err != nil {
		t.Fatal(err)
	}
	old.Detail = "改过"
	raw, _ := json.Marshal(old)
	if _, err := e.db.Put(string(kv[1].Key), raw); err != nil {
		t.Fatal(err)
	}
	rep, err = e.VerifyAudit()
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || rep.FirstBadSeq != old.Seq {
		t.Fatalf("tampering an unkeyed row must still be caught: %+v", rep)
	}
}

// 反向：库里有 HMAC 记录，却拿掉 -audit-key-file 启动。
// 这时算不出来，但那是「无法确认」，不是「被篡改」——必须如实区分开。
func TestAuditVerifyKeyRemovedIsUnverifiable(t *testing.T) {
	dir := t.TempDir()
	key := bytes.Repeat([]byte{5}, 32)
	e, err := Open(Options{Dir: dir, AuditKey: key})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "login.ok"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e, err = Open(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	rep, err := e.VerifyAudit()
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || rep.Unverifiable != 3 {
		t.Fatalf("lost key must report unverifiable, not pass: %+v", rep)
	}
	if !strings.Contains(rep.BadReason, "audit-key-file") {
		t.Fatalf("reason should tell the operator what to do: %q", rep.BadReason)
	}
}
