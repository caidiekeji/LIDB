package api2

// 账户与登录相关的 HTTP 面。
//
// 设计取舍：
//   - 登录换来的仍是 Bearer token，复用同一套鉴权路径，不引入第二种中间件；
//   - 会话 token 带过期时间与属主，改密/删号时按属主一次性作废（不然改密是假的）；
//   - 「必须改密」的 token 只能用来自改密码或登出，其余路由一律 403，
//     避免管理员发的一次性密码被拿去当长期凭据；
//   - 失败计数落盘（engine.LoginFail），按「用户名|来源地址」指数退避：
//     只放内存的话，攻击者等到进程重启就能把计数清零，慢速爆破几乎免费。

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/caidiekeji/LIDB/internal/authgate"
	"github.com/caidiekeji/LIDB/internal/engine"
)

const maxLoginBodyLen = 1 << 16

func clientIP(r *http.Request) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	// 只有对端是本机时才采信转发头：反向隧道 / 本机反代看到的是 127.0.0.1，
	// 不采信就让「按 IP 登录锁定」变成全局锁——攻击者错 5 次就把 admin 封死。
	// 对端不是回环时一律用连接地址，避免公网客户端自带 XFF 伪造。
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if v := firstValidIP(r.Header.Get("CF-Connecting-IP")); v != "" {
			return v
		}
		if v := firstValidIP(r.Header.Get("X-Forwarded-For")); v != "" {
			return v
		}
	}
	return host
}

// firstValidIP 取逗号分隔列表里第一个能解析的 IP（XFF 最左是原始客户端）。
func firstValidIP(raw string) string {
	for _, part := range strings.Split(raw, ",") {
		if ip := net.ParseIP(strings.TrimSpace(part)); ip != nil {
			return ip.String()
		}
	}
	return ""
}

// authThrottle 返回进程内的认证闸门（惰性创建，参数固定，不受 -rate-limit 影响）。
func (a *App) authThrottle() *authgate.Gate {
	a.authGateMu.Lock()
	defer a.authGateMu.Unlock()
	if a.authGate == nil {
		a.authGate = authgate.Default()
	}
	return a.authGate
}

// login: POST /v2/auth/login {username, password, ttl_seconds?}
// 成功返回一把会话 Key（默认 12 小时），调用方之后照常用 Authorization: Bearer。
func (a *App) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username   string `json:"username"`
		Password   string `json:"password"`
		TTLSeconds int64  `json:"ttl_seconds"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, maxLoginBodyLen))
	if err := dec.Decode(&body); err != nil {
		a.errs.Add(1)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{
			"code": "invalid_argument", "message": "bad json: " + err.Error()}})
		return
	}
	name := strings.TrimSpace(body.Username)
	ip := clientIP(r)
	// 认证闸门排在最前：认证单次约 0.5 s CPU，必须在校验任何东西之前先扣额度，
	// 否则攻击者换用户名就能让「失败退避」完全不生效。
	at := a.authThrottle()
	if ok, wait := at.Allow(ip); !ok {
		a.authBlocked.Add(1)
		a.audit(engine.AuditEntry{Actor: "login:" + name, Action: "login.throttled",
			Result: "denied", Detail: fmt.Sprintf("gate: retry in %ds", wait), Remote: ip})
		w.Header().Set("Retry-After", fmt.Sprintf("%d", wait))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]string{
			"code":    "too_many_attempts",
			"message": fmt.Sprintf("too many authentication attempts from this address, retry in %ds", wait),
		}})
		return
	}
	key := name + "|" + ip
	if d := a.eng.LoginLocked(key); d > 0 {
		a.errs.Add(1)
		a.audit(engine.AuditEntry{Actor: "login:" + name, Action: "login.locked",
			Result: "denied", Detail: "locked " + d.Round(time.Second).String(), Remote: ip})
		w.Header().Set("Retry-After", fmt.Sprintf("%d", int(d.Seconds())+1))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]string{
			"code":    "too_many_attempts",
			"message": fmt.Sprintf("too many failed logins, retry in %s", d.Round(time.Second)),
		}})
		return
	}
	sess, ok := a.eng.VerifyUser(name, body.Password)
	if !ok {
		a.errs.Add(1)
		lock := a.eng.LoginFail(key)
		a.audit(engine.AuditEntry{Actor: "login:" + name, Action: "login.fail",
			Target: name, Result: "denied", Detail: "bad username or password", Remote: clientIP(r)})
		msg := "invalid username or password"
		if lock > 0 {
			msg = fmt.Sprintf("invalid username or password; locked for %s", lock.Round(time.Second))
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{
			"code": "unauthorized", "message": msg}})
		return
	}
	a.eng.LoginOK(key)
	a.audit(engine.AuditEntry{Actor: "login:" + name, Action: "login.ok",
		Target: name, Result: "ok", Detail: "scope=" + sess.Scope, Remote: clientIP(r)})
	ttl := time.Duration(body.TTLSeconds) * time.Second
	tok, exp, err := a.eng.IssueSessionKey(sess.Username, sess.Scope, ttl, sess.MustChange)
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"key":         tok,
		"username":    sess.Username,
		"scope":       sess.Scope,
		"expires_at":  exp.Unix(),
		"expires_in":  int64(time.Until(exp).Seconds()),
		"must_change": sess.MustChange,
	})
}

// me: GET /v2/auth/me —— 让客户端知道「我拿的是谁的 token、还能活多久」。
func (a *App) whoami(w http.ResponseWriter, r *http.Request) {
	info, _ := a.eng.KeyInfo(bearer(r))
	out := map[string]any{
		"name":    info.Name,
		"scope":   info.Scope,
		"owner":   info.Owner,
		"created": info.Created,
	}
	if info.Expires > 0 {
		out["expires_at"] = info.Expires
		out["expires_in"] = int64(info.Expires) - time.Now().Unix()
	}
	if info.MustChange {
		out["must_change"] = true
	}
	writeJSON(w, http.StatusOK, out)
}

// changePassword: POST /v2/auth/password {old_password, new_password}
// 只有「登录得来的 token」能改密；纯 API Key 没有属主，改不了谁的密码。
func (a *App) changePassword(w http.ResponseWriter, r *http.Request) {
	info, ok := a.eng.KeyInfo(bearer(r))
	if !ok || info.Owner == "" {
		a.errs.Add(1)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]string{
			"code":    "forbidden",
			"message": "this token has no owner; change the password with an account token (POST /v2/auth/login) or reset it offline with `lidb -passwd <user>`",
		}})
		return
	}
	var body struct {
		Old string `json:"old_password"`
		New string `json:"new_password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxLoginBodyLen)).Decode(&body); err != nil {
		a.errs.Add(1)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{
			"code": "invalid_argument", "message": "bad json"}})
		return
	}
	if _, ok := a.eng.VerifyUser(info.Owner, body.Old); !ok {
		a.errs.Add(1)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{
			"code": "unauthorized", "message": "old password is wrong"}})
		return
	}
	if err := a.eng.SetUserPassword(info.Owner, body.New, false); err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	a.audit(engine.AuditEntry{Actor: "user:" + info.Owner, Action: "password.change",
		Target: info.Owner, Result: "ok", Remote: clientIP(r)})
	writeJSON(w, http.StatusOK, map[string]any{
		"username": info.Owner,
		"message":  "password changed; all sessions of this account were revoked, log in again",
	})
}

// logout: POST /v2/auth/logout —— 只注销当前这把 token。
func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	if err := a.eng.RevokeKey(bearer(r)); err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	a.audit(engine.AuditEntry{Actor: actorOf(r), Action: "logout", Result: "ok", Remote: clientIP(r)})
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true})
}

// listUsers: GET /v2/users（admin）
func (a *App) listUsers(w http.ResponseWriter, _ *http.Request) {
	us, err := a.eng.ListUsers()
	if err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": us, "count": len(us)})
}

// createUser: POST /v2/users {username, password, scope}（admin）
func (a *App) createUser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Scope    string `json:"scope"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxLoginBodyLen)).Decode(&body); err != nil {
		a.errs.Add(1)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{
			"code": "invalid_argument", "message": "bad json"}})
		return
	}
	if err := a.eng.CreateUser(strings.TrimSpace(body.Username), body.Password, body.Scope); err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	a.audit(engine.AuditEntry{Actor: actorOf(r), Action: "user.add",
		Target: strings.TrimSpace(body.Username), Result: "ok",
		Detail: "scope=" + scopeOr(body.Scope, engine.ScopeWrite), Remote: clientIP(r)})
	writeJSON(w, http.StatusCreated, map[string]any{
		"username": strings.TrimSpace(body.Username), "scope": scopeOr(body.Scope, engine.ScopeWrite),
	})
}

// resetUserPassword: POST /v2/users/{name}/password {password, must_change}（admin）
// 重置后该账户所有会话立即失效；默认要求本人下次登录先改密。
func (a *App) resetUserPassword(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Password   string `json:"password"`
		MustChange *bool  `json:"must_change"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxLoginBodyLen)).Decode(&body); err != nil {
		a.errs.Add(1)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{
			"code": "invalid_argument", "message": "bad json"}})
		return
	}
	must := true
	if body.MustChange != nil {
		must = *body.MustChange
	}
	if err := a.eng.SetUserPassword(name, body.Password, must); err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	a.audit(engine.AuditEntry{Actor: actorOf(r), Action: "password.reset",
		Target: name, Result: "ok", Detail: fmt.Sprintf("must_change=%v", must), Remote: clientIP(r)})
	writeJSON(w, http.StatusOK, map[string]any{
		"username": name, "must_change": must,
		"message": "password reset; every session of this account was revoked",
	})
}

// patchUser: PATCH /v2/users/{name} {scope}（admin）
func (a *App) patchUser(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Scope string `json:"scope"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxLoginBodyLen)).Decode(&body); err != nil || body.Scope == "" {
		a.errs.Add(1)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{
			"code": "invalid_argument", "message": "want {\"scope\":\"read|write|admin\"}"}})
		return
	}
	if err := a.guardLastAdmin(name, body.Scope); err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	if err := a.eng.SetUserScope(name, body.Scope); err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	a.audit(engine.AuditEntry{Actor: actorOf(r), Action: "user.scope",
		Target: name, Result: "ok", Detail: "scope=" + body.Scope, Remote: clientIP(r)})
	writeJSON(w, http.StatusOK, map[string]any{"username": name, "scope": body.Scope})
}

// deleteUser: DELETE /v2/users/{name}（admin）
// 不允许删掉最后一个 admin 账户：那会把人锁在门外，恢复只能下机跑 -reset-admin。
func (a *App) deleteUser(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := a.guardLastAdmin(name, ""); err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	if err := a.eng.DeleteUser(name); err != nil {
		a.errs.Add(1)
		fail(w, err)
		return
	}
	a.audit(engine.AuditEntry{Actor: actorOf(r), Action: "user.rm",
		Target: name, Result: "ok", Remote: clientIP(r)})
	writeJSON(w, http.StatusOK, map[string]any{"username": name, "deleted": true})
}

// guardLastAdmin 在「删号」和「降级」前挡住最后一个 admin。
func (a *App) guardLastAdmin(name, newScope string) error {
	us, err := a.eng.ListUsers()
	if err != nil {
		return err
	}
	admins := 0
	targetIsAdmin := false
	for _, u := range us {
		if u.Scope == engine.ScopeAdmin {
			admins++
			if u.Username == name {
				targetIsAdmin = true
			}
		}
	}
	if !targetIsAdmin {
		return nil
	}
	if newScope == engine.ScopeAdmin {
		return nil
	}
	if admins <= 1 {
		return fmt.Errorf("%w: %q is the last admin account; create another admin or use `lidb -reset-admin` offline",
			engine.ErrConflict, name)
	}
	return nil
}

func scopeOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func bearer(r *http.Request) string {
	return strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
}

// isPasswordSelfService 判断这条路由是否允许「必须改密」状态的 token 访问。
func isPasswordSelfService(path string) bool {
	switch path {
	case "/v2/auth/password", "/v2/auth/logout", "/v2/auth/me":
		return true
	}
	return false
}
