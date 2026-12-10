package main

// 启动时的安全基线：把「这份部署在哪些维度上是降级的」一次讲清楚。
// 不是拒绝启动——很多降级是有意的（本地压测、单机内网）；但必须让人看见，
// 否则「开了 TLS、开了加密、开了审计」全凭记忆，出事时没人说得清当时到底开没开。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type baselineOpts struct {
	Dir          string
	EncKeyFile   string
	AuditKeyFile string
	AuditAnchor  string
	AuditMirror  string
	ReplToken    string
	Witness      string
	SyncWrites   bool
	TLS          bool
}

// securityFindings 返回需要显式提示的降级项；空表示全部就位。
func securityFindings(o baselineOpts) []string {
	var out []string
	if !o.SyncWrites {
		out = append(out, "fsync 关闭（LIDB_FSYNC=0）：写返回只代表进了页缓存，断电/内核崩溃会丢最后一段提交")
	}
	if o.EncKeyFile == "" {
		out = append(out, "未配置 -enc-key-file：SST/WAL/向量段在盘上是明文")
	} else if withinDir(o.Dir, o.EncKeyFile) {
		out = append(out, "加密密钥文件位于数据目录内：拿到数据目录就等于拿到密钥，静态加密失去意义")
	}
	if o.AuditKeyFile == "" {
		out = append(out, "未配置 -audit-key-file：审计链没有 HMAC，任何能写盘的人都能重写历史")
	} else if withinDir(o.Dir, o.AuditKeyFile) {
		out = append(out, "审计密钥文件位于数据目录内：拿到数据目录就能重算审计链")
	}
	if o.AuditAnchor == "" {
		out = append(out, "未配置 -audit-anchor：审计链可被整体重写/回滚而不被发现")
	} else if withinDir(o.Dir, o.AuditAnchor) {
		out = append(out, "审计锚定文件位于数据目录内：删库与删锚定可以同时完成，锚定失效")
	}
	if o.AuditMirror == "" {
		out = append(out, "未配置 -audit-mirror：审计没有异地副本，单盘损坏即丢失")
	}
	if !o.TLS {
		out = append(out, "未配置 -tls-cert/-tls-key：HTTP 明文，Key 与数据在链路上可被读取")
	}
	if o.ReplToken == "" {
		out = append(out, "未配置 -repl-token：复制端点不提供（单机部署可忽略）")
	}
	if o.Witness == "" {
		out = append(out, "未配置 -witness：没有第三方仲裁，双主脑裂无法被外部阻断")
	}
	return out
}

// securityBlockers 返回「开了 -require-hardening 就必须拒绝启动」的项。
//
// 判据是「这一项失守之后，另一层防护是否被整体绕过」：
//   - fsync 关：确认成功的写断电即丢，等于承诺没兑现；
//   - 密钥/锚定文件在数据目录内：拿到数据目录就同时拿到密钥与锚定，加密与防篡改名存实亡；
//   - 没有审计密钥：审计链退化成可重算的 SHA-256；
//   - 没有 TLS：Key 与数据在链路上明文。
//
// 异地镜像、witness、repl-token 不在其中：它们分别是取证/仲裁/多机能力，
// 单机部署缺了它们不影响「这台机器上的数据是否正确」。
func securityBlockers(o baselineOpts) []string {
	var out []string
	if !o.SyncWrites {
		out = append(out, "fsync 关闭（LIDB_FSYNC=0）")
	}
	if o.EncKeyFile == "" {
		out = append(out, "未配置 -enc-key-file")
	} else if withinDir(o.Dir, o.EncKeyFile) {
		out = append(out, "加密密钥文件位于数据目录内")
	}
	if o.AuditKeyFile == "" {
		out = append(out, "未配置 -audit-key-file")
	} else if withinDir(o.Dir, o.AuditKeyFile) {
		out = append(out, "审计密钥文件位于数据目录内")
	}
	if o.AuditAnchor == "" {
		out = append(out, "未配置 -audit-anchor")
	} else if withinDir(o.Dir, o.AuditAnchor) {
		out = append(out, "审计锚定文件位于数据目录内")
	}
	if !o.TLS {
		out = append(out, "未配置 -tls-cert/-tls-key")
	}

	// 密钥文件权限：放在数据目录外但 chmod 644，等于让同机任何账户都能读走密钥，
	// 「文件不在数据目录里」就只是形式上的达标。
	for _, f := range []string{o.EncKeyFile, o.AuditKeyFile, o.AuditAnchor} {
		if f == "" {
			continue
		}
		if bad := loosePerm(f); bad != "" {
			out = append(out, bad)
		}
	}
	return out
}

// loosePerm 报告密钥类文件是否对本组其他用户或任意用户开放；不存在（如尚未生成的锚定文件）不算问题。
func loosePerm(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	m := fi.Mode().Perm()
	switch {
	case m&0o002 != 0:
		return fmt.Sprintf("%s 对任意用户可写（mode %o）", path, m)
	case m&0o004 != 0:
		return fmt.Sprintf("%s 对任意用户可读（mode %o），密钥等于公开", path, m)
	}
	return ""
}

// withinDir 判断 path 是否落在 dir 目录树内（相对路径按当前工作目录解析）。
func withinDir(dir, path string) bool {
	if dir == "" || path == "" {
		return false
	}
	ad, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	ap, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(ad, ap)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func formatFindings(o baselineOpts) string {
	f := securityFindings(o)
	if len(f) == 0 {
		return "security baseline: all hardening options enabled"
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("security baseline: %d degraded item(s)", len(f)))
	for _, s := range f {
		b.WriteString("\n  - " + s)
	}
	return b.String()
}
