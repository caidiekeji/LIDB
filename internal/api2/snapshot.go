package api2

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// WithBackupRoot 打开备份端点，并把快照限制写在这个根目录下。
// 传空串表示不开放：默认关闭，因为它是唯一能把全库一次带走的接口。
func (a *App) WithBackupRoot(root string) *App {
	a.backupRoot = root
	return a
}

// 备份标签只允许字母数字与 ._-：它会变成目录名，绝不能让请求体决定路径。
var snapshotLabelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// snapshotNow 在线导出一份一致快照。
//
// 这是「备份」这件事在服务端的唯一入口：客户端只能给一个标签，不能给路径。
// 放在 admin scope 下（快照含全库明文数据，等同拿到库），并要求 -backup-root 已配置；
// 没配置时路由根本不注册，403/404 都不会有——避免出现「看起来支持备份」的假入口。
func (a *App) snapshotNow(w http.ResponseWriter, r *http.Request) {
	sn, ok := a.eng.(snapshotter)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"error": "this store does not implement online snapshot",
		})
		return
	}
	var req struct {
		Label string `json:"label"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad json: " + err.Error()})
			return
		}
	}
	label := req.Label
	if label == "" {
		label = time.Now().UTC().Format("20060102T150405Z")
	}
	if !snapshotLabelRE.MatchString(label) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "label must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}",
		})
		return
	}
	root, err := filepath.Abs(a.backupRoot)
	if err != nil {
		fail(w, err)
		return
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		fail(w, err)
		return
	}
	// 目标必须是 root 的直接子目录：既防 ../ 逃逸，也让「备份在哪」只有一个答案。
	dst := filepath.Join(root, "snap-"+label)
	if filepath.Dir(dst) != root {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "label escapes backup root"})
		return
	}
	if _, err := os.Stat(dst); err == nil {
		// 同名快照已存在：拒绝而不是覆盖。覆盖一份备份，等于同时毁掉新旧两份。
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "snapshot already exists: " + dst,
		})
		return
	}

	begin := time.Now()
	m, err := sn.SnapshotTo(dst)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"snapshot": map[string]any{
			"dir":        m.Dir,
			"shards":     m.Shards,
			"shard_ts":   m.ShardTs,
			"files":      m.Files,
			"bytes":      m.Bytes,
			"created_at": m.CreatedAt,
			"elapsed_ms": time.Since(begin).Milliseconds(),
			"note":       m.Note,
		},
	})
}
