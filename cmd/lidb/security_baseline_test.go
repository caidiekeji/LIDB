package main

import (
	"os"
	"strings"
	"testing"
)

func TestSecurityFindingsFlagsDegraded(t *testing.T) {
	base := baselineOpts{
		Dir: "/data/lidb", EncKeyFile: "/etc/lidb/enc.key", AuditKeyFile: "/etc/lidb/audit.key",
		AuditAnchor: "/etc/lidb/audit.anchor", AuditMirror: "/mnt/audit/mirror",
		ReplToken: "t", Witness: "http://w", SyncWrites: true, TLS: true,
	}
	if f := securityFindings(base); len(f) != 0 {
		t.Fatalf("hardened config reported findings: %v", f)
	}
	// 密钥放在数据目录里必须被点出来：拿到数据目录就等于拿到密钥。
	bad := base
	bad.EncKeyFile = "/data/lidb/enc.key"
	bad.AuditAnchor = "/data/lidb/audit.anchor"
	bad.SyncWrites = false
	bad.TLS = false
	f := securityFindings(bad)
	joined := strings.Join(f, "\n")
	for _, want := range []string{"加密密钥文件位于数据目录内", "审计锚定文件位于数据目录内", "fsync 关闭", "明文"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing finding %q in:\n%s", want, joined)
		}
	}
	// 前缀相同但不是子目录的路径不能误判。
	if withinDir("/data/lidb", "/data/lidb2/enc.key") {
		t.Fatal("sibling directory treated as inside")
	}
}

// 严格模式只阻断「另一层防护被整体绕过」的项，不阻断单机部署常见的缺省。
func TestSecurityBlockers(t *testing.T) {
	ok := baselineOpts{
		Dir: "/data/lidb", EncKeyFile: "/etc/lidb/enc.key", AuditKeyFile: "/etc/lidb/audit.key",
		AuditAnchor: "/etc/lidb/audit.anchor", SyncWrites: true, TLS: true,
	}
	if b := securityBlockers(ok); len(b) != 0 {
		t.Fatalf("hardened config has blockers: %v", b)
	}
	// 单机不配 mirror / witness / repl-token：不是阻断项。
	bad := ok
	bad.EncKeyFile = "/data/lidb/enc.key"
	bad.SyncWrites = false
	b := securityBlockers(bad)
	if len(b) != 2 {
		t.Fatalf("want 2 blockers, got %v", b)
	}
	noAudit := ok
	noAudit.AuditKeyFile = ""
	noAudit.AuditAnchor = ""
	if len(securityBlockers(noAudit)) != 2 {
		t.Fatalf("missing audit key/anchor must block: %v", securityBlockers(noAudit))
	}
}

// 密钥文件在数据目录外、但 chmod 644：严格模式仍然要拒——等于让同机任何账户读走密钥。
func TestSecurityBlockersRejectsLooseKeyPerm(t *testing.T) {
	d := t.TempDir()
	key := d + "/enc.key"
	if err := os.WriteFile(key, []byte("0123456789abcdef0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	ak, an := d+"/audit.key", d+"/audit.anchor"
	for _, f := range []string{ak, an} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	o := baselineOpts{Dir: d + "/data", EncKeyFile: key, AuditKeyFile: ak, AuditAnchor: an, SyncWrites: true, TLS: true}
	if b := securityBlockers(o); len(b) != 0 {
		t.Fatalf("0600 key must pass: %v", b)
	}
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	if b := securityBlockers(o); len(b) != 1 {
		t.Fatalf("0644 key must block: %v", b)
	}
}
