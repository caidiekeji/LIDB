package api2

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// WithSQL 挂上 SQL 执行器，开启 POST /v2/sql。
//
// 这是「我们自己的连接方式」：不用装驱动、不用说 PG/MySQL 的报文，
// 任何能发 HTTP 的语言（浏览器、小程序、Java、Go、curl）都能直接跑 SQL，
// 鉴权复用同一套 API Key，不额外维护一份数据库账号。
func (a *App) WithSQL(db *sqlcore.DB) *App {
	a.sql = db
	return a
}

type sqlRequest struct {
	SQL    string `json:"sql"`
	Params []any  `json:"params"`
}

// sqlExec 执行一条语句并返回 JSON 结果集。
//
// 一次请求一条语句、一条语句一个事务：HTTP 是无状态通道，
// 跨请求的事务只会制造「以为开着事务其实没开」的错觉，所以不支持。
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
	res, err := a.sql.Session().Exec(body.SQL, params)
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
