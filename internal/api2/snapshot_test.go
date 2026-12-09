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
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// 备份端点的边界行为。这些都是「一旦错了就会毁掉备份」的地方：
// 未配置时不能有假入口、label 不能变成路径、同名快照不能覆盖。
func TestSnapshotEndpoint(t *testing.T) {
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
	read, err := eng.IssueKey("reader", engine.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.PutRecord("notes", "n-1", json.RawMessage(`{"body":"hi"}`)); err != nil {
		t.Fatal(err)
	}
	db := sqlcore.New(sqlcore.EngineStore{S: eng})
	backupRoot := filepath.Join(t.TempDir(), "snaps")

	// 1) 没配 -backup-root：路由不注册（没有「看起来能备份」的入口）。
	off := httptest.NewServer(New(eng).WithSQL(db).Routes())
	defer off.Close()
	resp, err := http.Post(off.URL+"/v2/admin/snapshot", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", off.URL+"/v2/admin/snapshot", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+admin)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != 404 && r2.StatusCode != 405 {
		t.Fatalf("unconfigured backup root should not serve the route, got %d (anon %d)", r2.StatusCode, resp.StatusCode)
	}
	resp.Body.Close()

	on := httptest.NewServer(New(eng).WithSQL(db).WithBackupRoot(backupRoot).Routes())
	defer on.Close()

	post := func(body, key string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequest("POST", on.URL+"/v2/admin/snapshot", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(r.Body).Decode(&out)
		return r.StatusCode, out
	}

	// 2) read key 不够（快照 = 带走全库）。
	if code, _ := post(`{"label":"x"}`, read); code != 403 {
		t.Fatalf("read key must not snapshot, got %d", code)
	}
	// 3) label 不能当路径用。
	for _, bad := range []string{"../etc", "a/b", ".hidden", "with space"} {
		if code, _ := post(`{"label":"`+bad+`"}`, admin); code != 400 {
			t.Fatalf("label %q should be rejected, got %d", bad, code)
		}
	}
	// 4) 正常快照：落到 backup-root 下的子目录。
	code, out := post(`{"label":"nightly"}`, admin)
	if code != 200 {
		t.Fatalf("snapshot failed: %d %v", code, out)
	}
	snap, _ := out["snapshot"].(map[string]any)
	gotDir, _ := snap["dir"].(string)
	want := filepath.Join(backupRoot, "snap-nightly")
	if gotDir != want {
		t.Fatalf("dir=%q want %q", gotDir, want)
	}
	if _, err := os.Stat(filepath.Join(want, "MANIFEST")); err != nil {
		t.Fatalf("snapshot has no MANIFEST: %v", err)
	}
	if _, err := os.Stat(filepath.Join(want, "snapshot.json")); err != nil {
		t.Fatalf("snapshot has no snapshot.json: %v", err)
	}
	// 5) 同名再拍必须 409，不能覆盖。
	if code, _ := post(`{"label":"nightly"}`, admin); code != 409 {
		t.Fatalf("duplicate label should conflict, got %d", code)
	}
}
