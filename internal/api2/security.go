package api2

// 安全层：鉴权（含表级授权）、安全响应头、Key 管理与审计查询。
//
// 为什么把「鉴权」从一行 scope 比较扩张到这里：
// 只有 read/write/admin 三档时，一把给 BI 用的 read Key 等价于「全库只读」，
// 一把 write Key 等价于「全库可写 + 可 DROP」。真正能落地的最小权限必须收窄到表，
// 并且 DDL 要单独授权 —— 这就是 KeyMeta.Tables 与 KeyMeta.AllowDDL 的来源。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/policy"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

type ctxKey int

const (
	ctxKeyMeta ctxKey = iota
	ctxKeyActor
	ctxKeyKeyFP
)

// WithMetricsPublic 决定 /v2/metrics 是否需要 Key。默认 false：
// Prometheus 抓取端配一个 read Key 即可，没有理由把表数量、QPS、错误率、
// 每条路由的延迟裸奔到公网（那是最省事的侦察入口）。
func (a *App) WithMetricsPublic(on bool) *App {
	a.metricsPublic = on
	return a
}

// securityHeaders 给所有响应加一组保守的安全头。
//
// CSP 只放 'self'：控制台是独立的 index.html + app.js，没有内联脚本，
// 因此不需要 'unsafe-inline'（有内联脚本的页面加 CSP 会直接把界面打坏，
// 这里没有那个负担）。connect-src 'self' 允许页面自己调 /v2/*。
// SecurityHeaders 是 securityHeaders 的导出版：控制台静态页由 cmd/lidb 直接挂，
// 不经过 api2 的 mux，因此需要在那一层也用同一套头（否则页面没有 CSP）。
func SecurityHeaders(next http.Handler) http.Handler { return securityHeaders(next) }

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		if strings.HasPrefix(r.URL.Path, "/v2/") {
			// 数据面响应不缓存：中间层缓存住一次查询结果，越权与串号都从这里来。
			h.Set("Cache-Control", "no-store")
		} else {
			h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'")
		}
		next.ServeHTTP(w, r)
	})
}

// audit 写一条审计。失败不阻断业务，但一定打到 stderr：
// 「审计静默失效」比「没有审计」更危险，因为它给人已经记过的错觉。
func (a *App) audit(en engine.AuditEntry) {
	if err := a.eng.Audit(en); err != nil {
		fmt.Fprintf(os.Stderr, "lidb: audit write failed: %v\n", err)
	}
}

// keyActor 给人看的行动者标识：会话 token 记账户名，普通 Key 记名字 + 指纹前 6 位。
func keyActor(m engine.KeyMeta, tok string) string {
	if m.Owner != "" {
		return "user:" + m.Owner
	}
	fp := engine.KeyFingerprint(engine.TokenHash(tok))
	if fp == "" {
		return "key:" + m.Name
	}
	return "key:" + m.Name + "#" + fp[:6]
}

// metaOf 取回当前请求的 Key 元数据（由 doAuth 注入）。
func metaOf(r *http.Request) (engine.KeyMeta, bool) {
	m, ok := r.Context().Value(ctxKeyMeta).(engine.KeyMeta)
	return m, ok
}

// keyFPOf 取回当前请求所用 Key 的指纹（sha256 前 12 位，不回传原文）。
func keyFPOf(r *http.Request) string {
	if s, ok := r.Context().Value(ctxKeyKeyFP).(string); ok {
		return s
	}
	return ""
}

// actorOf 取回当前请求的行动者标识。
func actorOf(r *http.Request) string {
	if s, ok := r.Context().Value(ctxKeyActor).(string); ok {
		return s
	}
	return "anonymous"
}

// deny 统一的拒绝响应 + 错误计数 + 审计。
func (a *App) deny(w http.ResponseWriter, r *http.Request, code int, errCode, msg, action string) {
	a.errs.Add(1)
	a.audit(engine.AuditEntry{
		Actor: actorOf(r), Action: action, Target: r.URL.Path,
		Result: "denied", Detail: msg, Remote: clientIP(r),
	})
	writeJSON(w, code, map[string]any{"error": map[string]string{"code": errCode, "message": msg}})
}

// doAuth 是唯一的鉴权实现：校验 token、必须改密门禁、作用域、表级白名单。
// 返回带上下文的请求；ok=false 时已经写好响应。
func (a *App) doAuth(w http.ResponseWriter, r *http.Request, need string) (*http.Request, engine.KeyMeta, bool) {
	tok := bearer(r)
	info, ok := a.eng.KeyInfo(tok)
	if !ok {
		a.errs.Add(1)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{
			"code": "unauthorized", "message": "missing or invalid API key"}})
		return r, engine.KeyMeta{}, false
	}
	// 一次性密码换来的 token 只能自改密码或登出。
	if info.MustChange && !isPasswordSelfService(r.URL.Path) {
		a.errs.Add(1)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]string{
			"code":    "password_change_required",
			"message": "this account must change its password first: POST /v2/auth/password",
		}})
		return r, engine.KeyMeta{}, false
	}
	actor := keyActor(info, tok)
	// Key 指纹跟着请求走：SQL 会话池要靠它区分「同名会话、不同 Key」，
	// 否则拿到别人的 session 名就能读到未提交的行、甚至 ROLLBACK 掉别人的事务。
	fp := engine.KeyFingerprint(engine.TokenHash(tok))
	ctx := context.WithValue(r.Context(), ctxKeyMeta, info)
	ctx = context.WithValue(ctx, ctxKeyActor, actor)
	ctx = context.WithValue(ctx, ctxKeyKeyFP, fp)
	r = r.WithContext(ctx)
	if !scopeAllows(info.Scope, need) {
		a.deny(w, r, http.StatusForbidden, "forbidden",
			"key scope "+info.Scope+" cannot "+need, "sql.denied")
		return r, info, false
	}
	// 表级白名单在这里统一生效：REST 的 {table} 与 SQL 语句各自校验，
	// 但只要是「路径里点名了某张表」的请求，都从这里挡住。
	if t := r.PathValue("table"); t != "" && !info.AllowsTable(t) {
		a.deny(w, r, http.StatusForbidden, "table_forbidden",
			"this key is not allowed to access table "+t, "sql.denied")
		return r, info, false
	}
	// 向量集合与 SQL 表共用同一份白名单：集合名走 /v2/collections/{name}，
	// 路径变量名是 {name}（不是 {table}），必须单独判一次，否则
	//「只能访问 orders 的 Key」能对任意集合做写入、检索、删除。
	if strings.HasPrefix(r.URL.Path, "/v2/collections/") {
		if n := r.PathValue("name"); n != "" && !info.AllowsTable(n) {
			a.deny(w, r, http.StatusForbidden, "collection_forbidden",
				"this key is not allowed to access collection "+n, "sql.denied")
			return r, info, false
		}
	}
	// 全库级读端点：变更流按底层键导出，不经过 SQL 执行器，因此行/列策略与
	// 表白名单在这里都是失效的。带任何限制的 Key 一律不给读变更流：
	// 表级是为了不越表，策略级是为了不绕过掩码（掩码列原文就在变更里）。
	if r.URL.Path == "/v2/changes" && (len(info.Tables) > 0 || !info.PolicyEmpty()) {
		a.deny(w, r, http.StatusForbidden, "table_forbidden",
			"the changes feed exports raw keys and bypasses row/column policy; a restricted key must read data via /v2/tables/{table} or SQL", "sql.denied")
		return r, info, false
	}
	return r, info, true
}

// auth 是包在 handler 外面的作用域校验（不需要 KeyMeta 的处理器用它）。
func (a *App) auth(need string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req, _, ok := a.doAuth(w, r, need)
		if !ok {
			return
		}
		next(w, req)
	}
}

// authed 在 auth 之上再跑一段授权检查：返回空字符串表示放行，
// 否则返回给调用方看的拒绝原因（HTTP 403）。
func (a *App) authed(need string, check func(engine.KeyMeta) string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req, meta, ok := a.doAuth(w, r, need)
		if !ok {
			return
		}
		if msg := check(meta); msg != "" {
			a.deny(w, req, http.StatusForbidden, "forbidden", msg, "sql.denied")
			return
		}
		next(w, req)
	}
}

// guardSQL 校验一条语句是否被这把 Key 允许：DDL 要 CanDDL，涉及的表要落在白名单里。
// 语句解析失败时一律拒绝（不执行看不懂的东西）。
//
// 删除/更新还要额外过一遍外键级联闭包：ON DELETE CASCADE 会改到语句里没点名的子表，
// 只看语句本身就等于给级联留了一条越权通道。
func (a *App) guardSQL(meta engine.KeyMeta, sql string) (stmtAnalysis, string) {
	in, err := analyzeSQL(sql)
	if err != nil {
		return in, "cannot parse statement: " + err.Error()
	}
	if in.NeedsDDL && !meta.CanDDL() {
		return in, "this key may not run DDL (CREATE/DROP/ALTER/INDEX); use an admin key or a key issued with allow_ddl"
	}
	if in.AllTables && len(meta.Tables) > 0 {
		return in, "this key is table-scoped and cannot run a whole-database statement"
	}
	for _, t := range in.Tables {
		if !meta.AllowsTable(t) {
			return in, "this key is not allowed to access table " + t
		}
	}
	// 列级策略：把语句引用的列全扫出来求交。不做「按表归属的精确判定」——
	// JOIN 之后同名列可能来自不同表，精确归属要做完整名字解析，漏判的代价是静默越权。
	// 误伤是可见的（换别名/改列名），所以宁可严。
	if len(meta.Policy.Cols) > 0 {
		hidden := meta.Policy.HiddenByTable()
		if a.sql != nil {
			// 按表归属解析：`orders JOIN customers` 里 orders.id 不再被
			// customers.id 的禁止规则误伤；归属判不准的（派生表单字段、同名列）
			// 仍回退到「全局列名求交」的保守判定，不漏。
			hits, err := sqlcore.ColumnRefsScoped(sql, a.sql.Columns)
			if err != nil {
				return in, "cannot parse statement: " + err.Error()
			}
			for _, h := range hits {
				if h.Exact {
					if hidden[h.Table][h.Name] {
						return in, "column " + h.Name + " of table " + h.Table + " is hidden by your key policy"
					}
					continue
				}
				for tbl, cols := range hidden {
					if cols[h.Name] {
						return in, "column " + h.Name + " is hidden by your key policy (on table " + tbl + ")"
					}
				}
			}
		} else {
			cols, err := sqlcore.ColumnRefs(sql)
			if err != nil {
				return in, "cannot parse statement: " + err.Error()
			}
			if bad := meta.Policy.DeniedColumnIn(cols); bad != "" {
				return in, "column " + bad + " is hidden by your key policy"
			}
		}
		// 掩码列只允许出现在 SELECT 的裸列投影里：换个位置（WHERE/ORDER BY/聚合参数）
		// 就会拿掩码值参与计算，给出「看起来正常的错答案」，那比拒绝更难发现。
		if bad, err := sqlcore.MaskedMisuse(sql, meta.Policy.MaskedColumns()); err != nil {
			return in, "cannot parse statement: " + err.Error()
		} else if bad != "" {
			return in, "column " + bad + " is masked on your key; it may only be selected as a plain column" +
				" (not in WHERE / GROUP BY / ORDER BY / aggregate arguments)"
		}
	}
	if len(meta.Tables) > 0 && a.sql != nil {
		switch in.Kind {
		case "delete", "update", "ddl":
			closure, err := a.sql.CascadeClosure(in.Tables)
			if err != nil {
				return in, "cannot resolve foreign keys: " + err.Error()
			}
			for _, t := range closure {
				if !meta.AllowsTable(t) {
					return in, "this key is not allowed to access table " + t +
						" (reachable through ON DELETE/UPDATE CASCADE from the tables in this statement)"
				}
			}
		}
	}
	return in, ""
}

// ---- Key 管理与审计的 HTTP 面 ----

// listKeys: GET /v2/keys（admin）—— 返回指纹与作用域，绝不含 token 明文。
func (a *App) listKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := a.eng.ListKeys()
	if err != nil {
		fail(w, err)
		return
	}
	// count 字段保留：控制台的「Key 数量」直接读它，改结构不能把界面打坏。
	writeJSON(w, http.StatusOK, map[string]any{"count": len(keys), "keys": keys})
}

// issueKey: POST /v2/keys {name, scope, tables?, allow_ddl?, ttl_seconds?}（admin）
func (a *App) issueKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name       string        `json:"name"`
		Scope      string        `json:"scope"`
		Roles      []string      `json:"roles"`
		Tables     []string      `json:"tables"`
		AllowDDL   bool          `json:"allow_ddl"`
		TTLSeconds int64         `json:"ttl_seconds"`
		Policy     policy.Policy `json:"policy"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		fail(w, fmt.Errorf("%w: bad json: %v", engine.ErrInvalid, err))
		return
	}
	if err := checkPolicyExprs(body.Policy, body.Tables); err != nil {
		fail(w, err)
		return
	}
	spec := engine.KeySpec{
		Name: body.Name, Scope: body.Scope, Roles: body.Roles, Tables: body.Tables, AllowDDL: body.AllowDDL,
		Policy: body.Policy,
	}
	if body.TTLSeconds > 0 {
		spec.TTL = time.Duration(body.TTLSeconds) * time.Second
	}
	tok, err := a.eng.IssueKeyEx(spec)
	if err != nil {
		fail(w, err)
		return
	}
	meta, _ := a.eng.KeyInfo(tok)
	a.audit(engine.AuditEntry{
		Actor: actorOf(r), Action: "key.issue", Target: body.Name, Result: "ok",
		Detail: fmt.Sprintf("scope=%s tables=%v allow_ddl=%v rows=%d cols=%d",
			body.Scope, body.Tables, meta.AllowDDL, len(meta.Policy.Rows), len(meta.Policy.Cols)),
		Remote: clientIP(r),
	})
	writeJSON(w, http.StatusCreated, map[string]any{
		"key": tok, "scope": meta.Scope, "name": body.Name,
		"tables": meta.Tables, "roles": meta.Roles, "allow_ddl": meta.AllowDDL, "policy": meta.Policy,
		"policy_rows": len(meta.Policy.Rows), "policy_cols": len(meta.Policy.Cols),
		"fingerprint": engine.KeyFingerprint(engine.TokenHash(tok)),
	})
}

// checkPolicyExprs 在签发前校验行策略表达式：语法、能否当布尔条件、子查询读了哪些表。
//
// 为什么必须在这里拦：策略是「签出去就一直生效」的东西，一句写错的表达式在运行期
// 只会表现成「一行都读不到」（fail-closed），用户很难判断是策略写错还是数据没了；
// 更糟的是子查询读了超范围的表——那是把表白名单从策略表达式里绕过去。
func checkPolicyExprs(p policy.Policy, tables []string) error {
	for _, r := range p.Rows {
		if r.Expr == "" {
			continue
		}
		tbl := strings.ToLower(strings.TrimSpace(r.Table))
		if tbl == "" {
			return fmt.Errorf("%w: row policy expression needs a table", engine.ErrInvalid)
		}
		if _, err := sqlcore.CheckPolicyExpr(r.Expr); err != nil {
			return fmt.Errorf("%w: row policy for table %q: %v", engine.ErrInvalid, r.Table, err)
		}
		// 行策略不能引用本表被隐藏/掩码的列：那会让「表达式成立与否」成为探针，
		// 用返回行数反推一个本来读不到的值。
		hidden := p.ColsFor(tbl)
		masks := p.MasksFor(tbl)
		cols, err := sqlcore.ExprColumns(r.Expr)
		if err != nil {
			return fmt.Errorf("%w: row policy for table %q: %v", engine.ErrInvalid, r.Table, err)
		}
		for _, c := range cols {
			if hidden[c] {
				return fmt.Errorf("%w: row policy for table %q uses column %q which is hidden by the same policy",
					engine.ErrInvalid, r.Table, c)
			}
			if _, ok := masks[c]; ok {
				return fmt.Errorf("%w: row policy for table %q uses column %q which is masked by the same policy",
					engine.ErrInvalid, r.Table, c)
			}
		}
		refs, err := sqlcore.ExprTables(r.Expr)
		if err != nil {
			return fmt.Errorf("%w: row policy for table %q: %v", engine.ErrInvalid, r.Table, err)
		}
		scope := engine.KeyMeta{Tables: tables}
		for _, t := range refs {
			if len(tables) > 0 && !scope.AllowsTable(t) {
				return fmt.Errorf("%w: row policy for table %q reads table %q via subquery, which is outside this key's table scope",
					engine.ErrInvalid, r.Table, t)
			}
		}
	}
	return nil
}

// revokeKey: DELETE /v2/keys/{fingerprint}（admin）
func (a *App) revokeKey(w http.ResponseWriter, r *http.Request) {
	fp := r.PathValue("fingerprint")
	entry, err := a.eng.RevokeKeyByFingerprint(fp)
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	a.audit(engine.AuditEntry{
		Actor: actorOf(r), Action: "key.revoke", Target: entry.Fingerprint, Result: "ok",
		Detail: "name=" + entry.Name + " scope=" + entry.Scope, Remote: clientIP(r),
	})
	writeJSON(w, http.StatusOK, map[string]any{"revoked": entry, "count": 1})
}

// listAudit: GET /v2/audit?limit=&since=（admin）
func (a *App) listAudit(w http.ResponseWriter, r *http.Request) {
	limit, err := queryInt(r, "limit")
	if err != nil {
		fail(w, err)
		return
	}
	if limit <= 0 {
		limit = 200
	}
	since, err := queryInt(r, "since")
	if err != nil {
		fail(w, err)
		return
	}
	entries, err := a.eng.ListAudit(int(limit), uint64(since))
	if err != nil {
		fail(w, err)
		return
	}
	total, _ := a.eng.AuditCount()
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "count": len(entries), "total": total})
}

// listLocks: GET /v2/locks（admin）—— 谁被登录退避锁着、还剩多少秒。
func (a *App) listLocks(w http.ResponseWriter, _ *http.Request) {
	locks, err := a.eng.LockKeys()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"locks": locks, "count": len(locks)})
}

// verifyAudit: GET /v2/audit/verify（admin）
// 从头重算整条审计链，返回第一处断裂的位置。keyed=false 表示用的是纯哈希链，
// 只能发现「随手改」，挡不住「整链重算」——这一点必须让调用方看见。
func (a *App) verifyAudit(w http.ResponseWriter, r *http.Request) {
	rep, err := a.eng.VerifyAudit()
	if err != nil {
		fail(w, err)
		return
	}
	a.audit(engine.AuditEntry{
		Actor: actorOf(r), Action: "audit.verify", Target: "audit",
		Result: map[bool]string{true: "ok", false: "error"}[rep.OK],
		Detail: fmt.Sprintf("checked=%d keyed=%v trimmed=%v", rep.Checked, rep.Keyed, rep.HeadTrimmed),
		Remote: clientIP(r),
	})
	writeJSON(w, http.StatusOK, rep)
}

// verifyAnchor: GET /v2/audit/anchor —— 用库外锚定校验链尾。
// 与 /v2/audit/verify 的区别必须说清楚：verify 校验「链自洽」，anchor 校验
// 「链没被整条重算」。后者能发现前者看不见的攻击。
func (a *App) verifyAnchor(w http.ResponseWriter, r *http.Request) {
	rep, err := a.eng.VerifyAnchor()
	if err != nil {
		fail(w, err)
		return
	}
	a.audit(engine.AuditEntry{
		Actor: actorOf(r), Action: "audit.anchor.check", Target: "audit",
		Result: map[bool]string{true: "ok", false: "error"}[rep.OK],
		Detail: fmt.Sprintf("anchors=%d checked=%d reason=%s", rep.Anchors, rep.Checked, rep.Reason),
		Remote: clientIP(r),
	})
	writeJSON(w, http.StatusOK, rep)
}

// anchorNow: POST /v2/audit/anchor —— 立刻锚定一次（发布/变更前后的手动打点）。
func (a *App) anchorNow(w http.ResponseWriter, r *http.Request) {
	rec, err := a.eng.AnchorAudit()
	if err != nil {
		fail(w, err)
		return
	}
	a.audit(engine.AuditEntry{Actor: actorOf(r), Action: "audit.anchor", Target: "audit",
		Result: "ok", Detail: fmt.Sprintf("checked=%d tail=%.12s", rec.Checked, rec.Tail), Remote: clientIP(r)})
	writeJSON(w, http.StatusOK, rec)
}
