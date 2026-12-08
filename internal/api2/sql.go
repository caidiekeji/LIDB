package api2

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/caidiekeji/LIDB/internal/engine"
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
	res, err := a.execSQL(body, params)
	if err != nil {
		a.errs.Add(1)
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
	writeJSON(w, http.StatusOK, map[string]any{
		"columns":  res.Columns,
		"rows":     rows,
		"tag":      res.Tag,
		"affected": affected,
	})
}

// execSQL 按有没有 session 走两条路。
func (a *App) execSQL(body sqlRequest, params []sqlcore.Value) (*sqlcore.Result, error) {
	if id := sessionID(body.Session); id != "" {
		e := a.sqlSessions.acquire(id)
		e.mu.Lock()
		defer e.mu.Unlock()
		ss := a.sqlSessions.open(e)
		if ss == nil {
			return nil, errSQLDisabled
		}
		return ss.Exec(body.SQL, params)
	}
	if sqlcore.IsTxKeyword(sqlcore.FirstKeyword(body.SQL)) {
		return nil, errNoSessionTx
	}
	return a.sql.Session().Exec(body.SQL, params)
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

// authSQL 是 /v2/sql 的鉴权：读语句要 read，其余要 write。
// 判据来自解析器给出的语句种类，不靠关键字子串猜。
func (a *App) authSQL(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
		r.Body = io.NopCloser(bytes.NewReader(raw)) // 回放给真正的处理器
		need := engine.ScopeWrite
		if err == nil {
			var body sqlRequest
			if json.Unmarshal(raw, &body) == nil {
				if kind, kerr := sqlcore.StatementKind(body.SQL); kerr == nil && (kind == "select" || kind == "set") {
					need = engine.ScopeRead
				}
			}
		}
		a.auth(need, next)(w, r)
	}
}
