package api2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/shard"
)

// 管理端点的闭环测试：列快照 → 校验快照 → 还原到新目录 → 用还原出来的目录真的读出数据。
//
// 这些断言都对着「备份到底能不能用」：只报文件数没有意义，能打开并读出原先写入的行才有意义。
func TestAdminSnapshotsVerifyRestore(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	backupRoot := filepath.Join(base, "snaps")
	restoreRoot := filepath.Join(base, "restored")

	sh, err := shard.Open(shard.Options{Dir: dataDir, Count: 1, Engine: engine.Options{BlockCacheSize: 4 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sh.IssueKey("root", engine.ScopeAdmin)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"a", "b", "c"} {
		if _, err := sh.PutRecord("notes", id, json.RawMessage(`{"n":`+string(rune('0'+i))+`}`)); err != nil {
			t.Fatal(err)
		}
	}

	restorer := func(from, to string) (RestoreResult, error) {
		opts := shard.Options{Dir: to, Engine: engine.Options{BlockCacheSize: 4 << 20}}
		m, err := shard.RestoreTo(from, to, opts)
		if err != nil {
			return RestoreResult{}, err
		}
		cp, err := shard.Open(shard.Options{Dir: to, Engine: engine.Options{BlockCacheSize: 4 << 20}})
		if err != nil {
			return RestoreResult{}, err
		}
		tables, terr := cp.Tables()
		cp.Close()
		if terr != nil {
			return RestoreResult{}, terr
		}
		res := RestoreResult{Shards: m.Shards, ShardTs: m.ShardTs, Files: m.Files, Bytes: m.Bytes}
		for _, tb := range tables {
			res.Tables = append(res.Tables, TableCount{Table: tb.Table, Records: tb.Records})
			res.Records += tb.Records
		}
		return res, nil
	}

	srv := httptest.NewServer(New(sh).
		WithBackupRoot(backupRoot).
		WithRestoreRoot(restoreRoot, restorer).
		WithServerInfo(ServerInfo{Version: "test", Addr: ":9712", Dir: dataDir, Shards: 1}).
		Routes())
	defer srv.Close()

	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+admin)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 空目录也要能列（返回 0 条，而不是 404）：控制台首屏不该因为「还没备份过」报错。
	if code, out := call("GET", "/v2/admin/snapshots", ""); code != 200 || out["count"].(float64) != 0 {
		t.Fatalf("empty list should be 200/0, got %d %v", code, out)
	}

	if code, out := call("POST", "/v2/admin/snapshot", `{"label":"t1"}`); code != 200 {
		t.Fatalf("snapshot failed: %d %v", code, out)
	}
	code, out := call("GET", "/v2/admin/snapshots", "")
	list, _ := out["snapshots"].([]any)
	if code != 200 || len(list) != 1 {
		t.Fatalf("want 1 snapshot, got %d %v", code, out)
	}
	first, _ := list[0].(map[string]any)
	if first["valid"] != true || first["label"] != "t1" {
		t.Fatalf("snapshot entry looks wrong: %v", first)
	}
	if first["files"].(float64) < 1 || first["bytes"].(float64) < 1 {
		t.Fatalf("entry must report real size on disk: %v", first)
	}

	// 校验：必须报出「能打开、有几张表、多少行」。
	code, out = call("POST", "/v2/admin/snapshot/verify", `{"label":"t1"}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("verify failed: %d %v", code, out)
	}
	if out["records"].(float64) != 3 {
		t.Fatalf("verify should count 3 rows, got %v", out["records"])
	}
	if entries, err := os.ReadDir(filepath.Join(restoreRoot)); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".verify-") {
				t.Fatalf("verify must clean its temp dir, found %s", e.Name())
			}
		}
	}

	// 恢复：目标目录必须真的出现，并且能读出那 3 行。
	code, out = call("POST", "/v2/admin/restore", `{"label":"t1","name":"r1"}`)
	if code != 200 {
		t.Fatalf("restore failed: %d %v", code, out)
	}
	if got, _ := out["restore"].(map[string]any)["dir"].(string); got != filepath.Join(restoreRoot, "r1") {
		t.Fatalf("restore response must name the new dir, got %q", got)
	}
	restored := filepath.Join(restoreRoot, "r1")
	if _, err := os.Stat(restored); err != nil {
		t.Fatalf("restored dir missing: %v", err)
	}
	cp, err := shard.Open(shard.Options{Dir: restored, Engine: engine.Options{BlockCacheSize: 4 << 20}})
	if err != nil {
		t.Fatalf("restored dir does not open: %v", err)
	}
	rec, _, err := cp.GetRecord("notes", "b")
	cp.Close()
	if err != nil || !strings.Contains(string(rec), `"n":1`) {
		t.Fatalf("restored copy lost data: %s %v", rec, err)
	}
	if steps, _ := out["next_steps"].([]any); len(steps) == 0 {
		t.Fatal("restore must tell the operator how to switch over")
	}

	// 同名目标必须拒绝：覆盖一份数据比拒绝服务严重。
	if code, _ := call("POST", "/v2/admin/restore", `{"label":"t1","name":"r1"}`); code != 409 {
		t.Fatalf("existing restore target should be 409, got %d", code)
	}
	// 路径逃逸必须拒绝。
	if code, _ := call("POST", "/v2/admin/restore", `{"label":"../../etc","name":"x"}`); code != 400 && code != 404 {
		t.Fatalf("label escape should be refused, got %d", code)
	}
	if code, _ := call("POST", "/v2/admin/restore", `{"label":"t1","name":"../x"}`); code != 400 {
		t.Fatalf("name escape should be 400, got %d", code)
	}

	// 服务信息与 HA：控制台靠这两条渲染，字段缺一个页面就空一块。
	code, out = call("GET", "/v2/server/info", "")
	if code != 200 || out["version"] != "test" || out["restore"] != true {
		t.Fatalf("server info wrong: %d %v", code, out)
	}
	if code, out = call("GET", "/v2/ha/status", ""); code != 200 || out["mode"] != "standalone" {
		t.Fatalf("ha status should default to standalone: %d %v", code, out)
	}

	sh.Close()
}

// 未配置恢复能力时不能出现「看起来能恢复」的入口。
func TestAdminRestoreNotServedWithoutConfig(t *testing.T) {
	dir := t.TempDir()
	eng, err := engine.Open(engine.Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	admin, err := eng.IssueKey("root", engine.ScopeAdmin)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(eng).WithBackupRoot(filepath.Join(t.TempDir(), "s")).Routes())
	defer srv.Close()
	for _, p := range []string{"/v2/admin/snapshot/verify", "/v2/admin/restore"} {
		req, _ := http.NewRequest("POST", srv.URL+p, strings.NewReader(`{"label":"x"}`))
		req.Header.Set("Authorization", "Bearer "+admin)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 404 && resp.StatusCode != 405 {
			t.Fatalf("%s should not be served without a restorer, got %d", p, resp.StatusCode)
		}
	}
}
