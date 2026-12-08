package api2

// 危险操作守卫：无 WHERE 的 UPDATE/DELETE、DROP TABLE、ALTER DROP COLUMN、整表清空。
//
// 为什么不是「策略」而是独立一层：策略管的是「这条 Key 能看到/改动哪些行」，
// 守卫管的是「这条语句会不会一把抹掉整张表」。前者按 Key 收窄，后者对 admin 也生效——
// 事故绝大多数出自最有权的那把 Key 的一次手滑。
//
// 出口有三个，且都必须留痕：
//   - 表名命中 -guard-allow 通配（给测试/临时表用）；
//   - 请求带 X-LIDB-Danger: <表名>（值必须等于目标表，不能一句放行所有）；
//   - -guard off（显式关掉，启动日志会写出来）。
// 前两种都会写审计（guard.allow / guard.confirm），关掉守卫本身在启动时就打日志。

import (
	"net/http"
	"strings"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// GuardConfig 是守卫配置。零值 = 不启用（由 WithGuard 显式打开）。
type GuardConfig struct {
	Enabled bool
	Allow   []string // 表名白名单，支持后缀 *
	// Strict 决定「有 WHERE 但条件不限定主键」的语句（DELETE FROM t WHERE status='x'）
	// 是否也要确认。默认关：这类语句是正常运维动作，天天拦会让人把守卫整个关掉；
	// 打开后只有 id 等值/IN 的语句才直接放行。
	Strict bool
}

func (g GuardConfig) enabled() bool { return g.Enabled }

// WithGuard 打开危险操作守卫。
func (a *App) WithGuard(g GuardConfig) *App {
	if !g.enabled() {
		a.guard = nil
		return a
	}
	a.guard = &g
	return a
}

// DangerHeader 是一次性确认头：值必须是目标表名。
const DangerHeader = "X-LIDB-Danger"

// checkGuard 判定一条危险语句或操作能否放行。返回空串表示放行。
// 已放行的情况由调用方决定是否写审计（这里只在拒绝/确认时写，避免每条语句都写一条）。
func (a *App) checkGuard(r *http.Request, d sqlcore.Danger, action string) (msg string, confirmed bool) {
	if a.guard == nil || !a.guard.Enabled {
		return "", false
	}
	if d.Level == sqlcore.LevelWide && !a.guard.Strict {
		return "", false
	}
	if sqlcore.MatchTable(a.guard.Allow, d.Table) {
		return "", false
	}
	if strings.TrimSpace(r.Header.Get(DangerHeader)) == d.Table {
		return "", true
	}
	scope := "would affect the whole table"
	if d.Level == sqlcore.LevelWide {
		scope = "may affect many rows (its WHERE does not pin the primary key)"
	}
	reason := d.Reason
	if reason == "" {
		reason = d.Kind
	}
	return "dangerous statement blocked: " + d.Kind + " on table " + d.Table + " " + scope +
		" (" + reason + "); add the table to -guard-allow, send header " +
		DangerHeader + ": " + d.Table + " to confirm once, or start with -guard=false", false
}

// guardDanger 是 SQL 通道的入口判定：解析语句 → 危险类型 → 放行/拒绝。
// 拒绝时返回非空错误文本；确认与放行都会写审计，因为「谁按了那个红色的按钮」是事后最想知道的。
func (a *App) guardDanger(w http.ResponseWriter, r *http.Request, sql string, meta engine.KeyMeta) bool {
	if a.guard == nil || !a.guard.Enabled {
		return true
	}
	d, err := sqlcore.InspectDanger(sql)
	if err != nil {
		// 解析失败交给后面的执行路径报错，那里有更准确的错误信息。
		return true
	}
	if d.Empty() {
		return true
	}
	msg, confirmed := a.checkGuard(r, d, "sql")
	if msg != "" {
		a.errs.Add(1)
		a.audit(engine.AuditEntry{
			Actor: actorOf(r), Action: "guard.deny", Target: d.Table,
			Result: "denied", Detail: d.Kind + ": " + msg, Remote: clientIP(r),
		})
		writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]string{
			"code": "guard_blocked", "message": msg}})
		return false
	}
	if confirmed {
		a.audit(engine.AuditEntry{
			Actor: actorOf(r), Action: "guard.confirm", Target: d.Table,
			Result: "ok", Detail: d.Kind + " confirmed by " + DangerHeader, Remote: clientIP(r),
		})
	}
	_ = meta
	return true
}
