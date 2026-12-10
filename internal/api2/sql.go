package api2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/policy"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

var (
	errSQLDisabled = errors.New("sql: interface disabled")
	errNoSessionTx = errors.New("sql: 事务语句（BEGIN/COMMIT/SAVEPOINT…）需要会话：请在请求体里带 session 字段，" +
		"同一 session 的多次请求才会共用同一个事务；不带 session 的请求是每条语句一个自动事务")
)

// WithSQL 挂上 SQL 执行器，开启 POST /v2/sql。
//
// 这是「我们自己的连接方式」：不用装驱动、不用说 PG/MySQL 的报文，
// 任何能发 HTTP 的语言（浏览器、小程序、Java、Go、curl）都能直接跑 SQL，
// 鉴权复用同一套 API Key，不额外维护一份数据库账号。
func (a *App) WithSQL(db *sqlcore.DB) *App {
	a.sql = db
	a.sqlSessions = newSessionPool()
	a.sqlSessions.bindDB(db)
	return a
}

type sqlRequest struct {
	SQL    string `json:"sql"`
	Params []any  `json:"params"`
	// Session 是可选的会话名：带上它，同一会话名的多次请求共用一个连接级会话，
	// BEGIN / SAVEPOINT / ROLLBACK TO 才有跨请求的语义（HTTP 本身无状态）。
	Session string `json:"session,omitempty"`
	// DB 是本次语句所在的库。不带时用会话当前库（默认库 main 的裸表名不加前缀）；
	// 带上它就等于「先 USE db 再执行」，控制台把树里选中的库塞在这里。
	DB string `json:"db,omitempty"`
}

// sqlExec 执行一条语句并返回 JSON 结果集。
//
// 两种模式：
//   - 不带 session：一条语句一个自动事务，事务控制语句直接报错，
//     不会返回「BEGIN」却什么都没开（那是谎报）；
//   - 带 session：同一会话名复用同一个 Session，事务与保存点跨请求有效，
//     空闲 2 分钟自动回收（未提交的事务回滚）。
func (a *App) sqlExec(w http.ResponseWriter, r *http.Request) {
	if a.sql == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]string{"code": "not_found", "message": "SQL 接口未启用"}})
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20))
	dec.UseNumber() // 保住整数字面量，别让 9007199254740993 变成 float64
	var body sqlRequest
	if err := dec.Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "invalid_argument", "message": "请求体不是合法 JSON: " + err.Error()}})
		return
	}
	if strings.TrimSpace(body.SQL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "invalid_argument", "message": "sql 不能为空"}})
		return
	}

	a.reqs.Add(1)
	params := make([]sqlcore.Value, 0, len(body.Params))
	for _, p := range body.Params {
		params = append(params, jsonToValue(p))
	}
	meta, _ := metaOf(r)
	res, err := a.execSQL(r.Context(), body, params, meta, keyFPOf(r))
	if err != nil {
		a.errs.Add(1)
		// 客户端断开 / 服务端超时：读路径已被取消，回 499/504 比「sql_error 400」更贴近事实。
		if errors.Is(err, context.Canceled) {
			writeJSON(w, 499, map[string]any{"error": map[string]string{
				"code": "cancelled", "message": "client cancelled the request"}})
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			writeJSON(w, http.StatusGatewayTimeout, map[string]any{"error": map[string]string{
				"code": "timeout", "message": "query exceeded the server deadline"}})
			return
		}
		// 策略拒绝是 403，不是 400：400 会被调用方当成「语句写错了」去改 SQL，
		// 而真正的原因是这条 Key 看不到/写不了这些行。
		if errors.Is(err, policy.ErrForbidden) || errors.Is(err, sqlcore.ErrForbidden) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]string{
				"code": "forbidden", "message": err.Error()}})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "sql_error", "message": err.Error()}})
		return
	}

	rows := make([][]any, 0, len(res.Rows))
	for _, row := range res.Rows {
		out := make([]any, len(row))
		for i, v := range row {
			out[i] = valueToJSON(v)
		}
		rows = append(rows, out)
	}
	affected := res.Affected
	if len(res.Columns) > 0 {
		affected = 0 // 查询没有「影响行数」，别让 3 行结果显示成 affected:3
	}
	// DDL 一定留痕：建表/删表/改表是「不可回滚的结构变更」，
	// 出事后能回答「谁在几点删了表」比事后猜有用。
	if in, aerr := sqlcore.Analyze(body.SQL); aerr == nil && in.NeedsDDL {
		a.audit(engine.AuditEntry{
			Actor: actorOf(r), Action: "ddl", Target: strings.Join(in.Tables, ","),
			Result: "ok", Detail: sqlcore.FirstKeyword(body.SQL), Remote: clientIP(r),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"columns":  res.Columns,
		"rows":     rows,
		"tag":      res.Tag,
		"affected": affected,
	})
}

// execSQL 按有没有 session 走两条路。
func (a *App) execSQL(ctx context.Context, body sqlRequest, params []sqlcore.Value, meta engine.KeyMeta, fp string) (*sqlcore.Result, error) {
	var pol *policy.Policy
	if !meta.PolicyEmpty() {
		pol = &meta.Policy
	}
	if id := sessionID(body.Session); id != "" {
		// 会话名带 Key 指纹与策略指纹：同名会话在不同 Key / 不同策略之间不能共享事务状态。
		e := a.sqlSessions.acquire(sessionKey(id, meta, fp), fp)
		e.mu.Lock()
		defer e.mu.Unlock()
		ss := a.sqlSessions.openAs(e, pol, identityOf(meta))
		if ss == nil {
			return nil, errSQLDisabled
		}
		// 会话里已 USE 过的库要保住，所以只在请求显式给了 db 时才改。
		if body.DB != "" {
			ss.SetDB(body.DB)
		}
		return ss.ExecContext(ctx, body.SQL, params)
	}
	if sqlcore.IsTxKeyword(sqlcore.FirstKeyword(body.SQL)) {
		return nil, errNoSessionTx
	}
	db := a.sql
	if pol != nil {
		// 每条语句一个新 DB：DB 只是一个 Store 指针，开销可以忽略，
		// 但策略因此天然按请求隔离，不会串到别的 Key。
		db = sqlcore.New(sqlcore.NewPolicyStore(a.sql.Store(), *pol))
	}
	if id := identityOf(meta); id.Name != "" || !id.Empty() {
		// 有名字/角色就单独一个 DB：身份不能挂在共享 DB 上，否则两个 Key 会互相借权限。
		if db == a.sql {
			db = sqlcore.New(a.sql.Store())
		}
		db.SetIdentity(id)
	}
	sess := db.Session()
	sess.SetDB(body.DB)
	return sess.ExecContext(ctx, body.SQL, params)
}

// jsonToValue 把 JSON 标量转成 SQL 值。数字按字面量判断整数还是浮点。
func jsonToValue(v any) sqlcore.Value {
	switch x := v.(type) {
	case nil:
		return sqlcore.NullVal()
	case bool:
		return sqlcore.BoolVal(x)
	case json.Number:
		s := string(x)
		if strings.ContainsAny(s, ".eE") {
			if f, err := x.Float64(); err == nil {
				return sqlcore.FloatVal(f)
			}
		} else if i, err := x.Int64(); err == nil {
			return sqlcore.IntVal(i)
		}
		return sqlcore.TextVal(s)
	case string:
		return sqlcore.TextVal(x)
	default:
		b, _ := json.Marshal(x)
		return sqlcore.JSONVal(string(b))
	}
}

// valueToJSON 把 SQL 值转成 JSON 标量；NULL 输出 null，不会变成空串。
func valueToJSON(v sqlcore.Value) any {
	if v.IsNull() {
		return nil
	}
	switch v.K {
	case sqlcore.KInt:
		return v.I
	case sqlcore.KFloat:
		return v.F
	case sqlcore.KBool:
		return v.B
	default:
		return v.Text()
	}
}

// stmtAnalysis 是 sqlcore.StmtInfo 的别名：接口层不复制一遍结构，避免两处漂移。
type stmtAnalysis = sqlcore.StmtInfo

func analyzeSQL(sql string) (stmtAnalysis, error) { return sqlcore.Analyze(sql) }

// authSQL 给 SQL 通道做鉴权：先解析出「这是什么语句、碰哪些表、要不要 DDL」，
// 再用它决定要求的作用域、表白名单与 DDL 许可。
//
// 为什么必须按语法树判定而不是看开头关键字：`WITH x AS (SELECT * FROM secret)
// DELETE FROM orders` 与 `DELETE FROM orders WHERE id IN (SELECT id FROM b)`
// 都会读写「开头那个词没提到的表」，只做字符串前缀判断等于没判。
func (a *App) authSQL(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
		r.Body = io.NopCloser(bytes.NewReader(raw)) // 回放给真正的处理器
		if err != nil {
			a.errs.Add(1)
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": map[string]string{
				"code": "too_large", "message": "request body exceeds 8MB"}})
			return
		}
		var body sqlRequest
		if err := json.Unmarshal(raw, &body); err != nil {
			a.errs.Add(1)
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{
				"code": "invalid_argument", "message": "请求体不是合法 JSON: " + err.Error()}})
			return
		}
		in, aerr := sqlcore.Analyze(body.SQL)
		need := engine.ScopeWrite
		if aerr == nil && !in.NeedsDDL {
			switch in.Kind {
			case "select", "set", "other":
				need = engine.ScopeRead
			}
		}
		req, meta, ok := a.doAuth(w, r, need)
		if !ok {
			return
		}
		if _, msg := a.guardSQL(meta, body.SQL); msg != "" {
			a.abortSession(body, meta, keyFPOf(req))
			a.deny(w, req, http.StatusForbidden, "forbidden", msg, "sql.denied")
			return
		}
		// 危险操作守卫在策略之后判：先回答「这条 Key 有没有资格碰这张表」，
		// 再回答「这条语句是不是一把抹掉整张表」——顺序反了会把策略拒绝伪装成守卫拒绝。
		if !a.guardDanger(w, req, body.SQL, meta) {
			a.abortSession(body, meta, keyFPOf(req))
			return
		}
		next(w, req)
	}
}

// identityOf 把 Key 的元数据翻译成 SQL 身份：admin 是超级用户（不受表级授权约束），
// 带角色的 Key 走 GRANT 判定，都不带则沿用旧行为（Key 自己的 tables 白名单）。
func identityOf(meta engine.KeyMeta) sqlcore.Identity {
	return sqlcore.Identity{
		Name:  meta.Name,
		Roles: meta.Roles,
		Admin: meta.Scope == engine.ScopeAdmin,
	}
}
