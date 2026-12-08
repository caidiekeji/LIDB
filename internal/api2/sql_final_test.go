package api2

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// 隔离级别、递归 CTE、WITH + INSERT ... SELECT 的端到端行为。
func newSQLServer(t *testing.T) (string, string) {
	t.Helper()
	eng, err := engine.Open(engine.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	key, err := eng.IssueKey("test", engine.ScopeAdmin)
	if err != nil {
		t.Fatalf("issue key: %v", err)
	}
	db := sqlcore.New(sqlcore.EngineStore{S: eng})
	srv := httptest.NewServer(New(eng).WithSQL(db).Routes())
	t.Cleanup(srv.Close)
	return srv.URL, key
}

func sqlDo(t *testing.T, url, key, query, session string) (int, map[string]any) {
	t.Helper()
	payload := map[string]any{"sql": query}
	if session != "" {
		payload["session"] = session
	}
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, url+"/v2/sql", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

func sqlOK(t *testing.T, url, key, query, session string) map[string]any {
	t.Helper()
	code, out := sqlDo(t, url, key, query, session)
	if code != 200 {
		t.Fatalf("%s -> %d %v", query, code, out)
	}
	return out
}

func rowsOf(out map[string]any) [][]any {
	if r, ok := out["rows"].([]any); ok {
		var res [][]any
		for _, row := range r {
			if rr, ok := row.([]any); ok {
				res = append(res, rr)
			}
		}
		return res
	}
	return nil
}

// 可重复读：事务内两次读到同一个快照，别的事务提交的新行不会冒出来。
func TestRepeatableReadIsolation(t *testing.T) {
	url, key := newSQLServer(t)
	sqlOK(t, url, key, `CREATE TABLE rr (id text primary key, n int)`, "")
	sqlOK(t, url, key, `INSERT INTO rr (id,n) VALUES ('a',1)`, "")

	sqlOK(t, url, key, `BEGIN ISOLATION LEVEL REPEATABLE READ`, "rr-1")
	if n := rowsOf(sqlOK(t, url, key, `SELECT COUNT(*) FROM rr`, "rr-1"))[0][0]; n.(float64) != 1 {
		t.Fatalf("first count = %v", n)
	}
	// 另一个会话提交一行：快照事务看不见
	sqlOK(t, url, key, `INSERT INTO rr (id,n) VALUES ('b',2)`, "")
	if n := rowsOf(sqlOK(t, url, key, `SELECT COUNT(*) FROM rr`, "rr-1"))[0][0]; n.(float64) != 1 {
		t.Fatalf("repeatable read broke: count = %v (want 1)", n)
	}
	// 全表扫也走快照
	if got := len(rowsOf(sqlOK(t, url, key, `SELECT id FROM rr ORDER BY id`, "rr-1"))); got != 1 {
		t.Fatalf("scan saw %d rows in snapshot, want 1", got)
	}
	sqlOK(t, url, key, `COMMIT`, "rr-1")
	// 事务结束后读最新
	if n := rowsOf(sqlOK(t, url, key, `SELECT COUNT(*) FROM rr`, "rr-1"))[0][0]; n.(float64) != 2 {
		t.Fatalf("after commit count = %v (want 2)", n)
	}

	// READ UNCOMMITTED 明确拒绝
	code, out := sqlDo(t, url, key, `BEGIN ISOLATION LEVEL READ UNCOMMITTED`, "rr-2")
	if code == 200 {
		t.Fatalf("READ UNCOMMITTED should be refused: %v", out)
	}
	// SET TRANSACTION ISOLATION LEVEL 影响后续事务
	sqlOK(t, url, key, `SET TRANSACTION ISOLATION LEVEL SERIALIZABLE`, "rr-3")
	sqlOK(t, url, key, `BEGIN`, "rr-3")
	if n := rowsOf(sqlOK(t, url, key, `SELECT COUNT(*) FROM rr`, "rr-3"))[0][0]; n.(float64) != 2 {
		t.Fatalf("serializable count = %v", n)
	}
	sqlOK(t, url, key, `ROLLBACK`, "rr-3")
}

// WITH RECURSIVE 与 WITH + INSERT ... SELECT
func TestRecursiveCTEAndWithInsert(t *testing.T) {
	url, key := newSQLServer(t)
	sqlOK(t, url, key, `CREATE TABLE nodes (id text primary key, up text)`, "")
	sqlOK(t, url, key, `INSERT INTO nodes (id,up) VALUES ('1',''), ('2','1'), ('3','2')`, "")

	out := sqlOK(t, url, key, `WITH RECURSIVE chain(id) AS (
		SELECT '3' UNION ALL SELECT n.up FROM nodes n JOIN chain c ON n.id = c.id WHERE n.up <> ''
	) SELECT id FROM chain`, "")
	rows := rowsOf(out)
	if len(rows) != 3 || rows[0][0] != "3" || rows[2][0] != "1" {
		t.Fatalf("recursive rows = %v", rows)
	}

	// WITH ... INSERT ... SELECT：把递归结果落到另一张表
	sqlOK(t, url, key, `CREATE TABLE chain_copy (id text primary key)`, "")
	sqlOK(t, url, key, `WITH RECURSIVE chain(id) AS (SELECT '3' UNION ALL SELECT n.up FROM nodes n JOIN chain c ON n.id = c.id WHERE n.up <> '')
		INSERT INTO chain_copy (id) SELECT id FROM chain`, "")
	if n := rowsOf(sqlOK(t, url, key, `SELECT COUNT(*) FROM chain_copy`, ""))[0][0]; n.(float64) != 3 {
		t.Fatalf("copy count = %v", n)
	}

	// WITH ... DELETE：CTE 在子查询里可见
	sqlOK(t, url, key, `WITH gone AS (SELECT id FROM chain_copy WHERE id = '1') DELETE FROM chain_copy WHERE id IN (SELECT id FROM gone)`, "")
	if n := rowsOf(sqlOK(t, url, key, `SELECT COUNT(*) FROM chain_copy`, ""))[0][0]; n.(float64) != 2 {
		t.Fatalf("after delete count = %v", n)
	}
}
