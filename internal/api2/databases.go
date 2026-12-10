package api2

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// 库清单端点。
//
// 为什么另给一个 REST 端点而不是让控制台去跑 SHOW DATABASES：控制台树在每次刷新时都要
// 知道「有哪些库、每库多少表」，走 SQL 再解析结果集等于把同一件事做两遍；而且这里能顺手
// 把「默认库」标出来，避免界面把 main 也做成可删的节点。
func (a *App) listDatabases(w http.ResponseWriter, r *http.Request) {
	if a.sql == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]string{"code": "not_found", "message": "SQL 接口未启用"}})
		return
	}
	res, err := a.sql.Session().Exec("SHOW DATABASES", nil)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "sql_error", "message": err.Error()}})
		return
	}
	type dbInfo struct {
		Name    string `json:"name"`
		Tables  int    `json:"tables"`
		Default bool   `json:"default"`
	}
	out := make([]dbInfo, 0, len(res.Rows))
	for _, row := range res.Rows {
		if len(row) < 3 {
			continue
		}
		n, _ := row[1].AsFloat()
		out = append(out, dbInfo{
			Name:    row[0].Text(),
			Tables:  int(n),
			Default: strings.EqualFold(row[2].Text(), "yes"),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"databases": out})
}

// createDatabase 处理 POST /v2/databases {"name":"shop"}。
// 走 SQL 通道的同一段代码，保证「界面建库」与「SQL 建库」行为、校验、审计完全一致。
func (a *App) createDatabase(w http.ResponseWriter, r *http.Request) {
	if a.sql == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]string{"code": "not_found", "message": "SQL 接口未启用"}})
		return
	}
	var body struct {
		Name    string `json:"name"`
		IfNotEx bool   `json:"if_not_exists"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "invalid_argument", "message": err.Error()}})
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "invalid_argument", "message": "name 不能为空"}})
		return
	}
	q := "CREATE DATABASE " + name
	if body.IfNotEx {
		q = "CREATE DATABASE IF NOT EXISTS " + name
	}
	if _, err := a.sql.Session().Exec(q, nil); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "sql_error", "message": err.Error()}})
		return
	}
	a.audit(engine.AuditEntry{
		Actor: actorOf(r), Action: "ddl", Target: name, Result: "ok",
		Detail: "CREATE DATABASE " + name, Remote: clientIP(r),
	})
	writeJSON(w, http.StatusOK, map[string]any{"database": name, "created": true})
}
