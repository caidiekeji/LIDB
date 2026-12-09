package api2

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// 这一组端点是「控制台不是只读看板」的那一半：备份能列出来、能证明能恢复、
// 能真的还原成一个可启动目录；运行时能回答「我在哪个端口、开了什么」。
//
// 设计边界（都是有意的）：
//   - 快照/恢复只认标签名，不认客户端给的路径——请求体永远不能决定写盘位置。
//   - 还原目标必须是 -restore-root 的直接子目录，且必须原本不存在：覆盖一份数据
//     比拒绝服务严重得多。
//   - 恢复不做「就地覆盖当前库」：进程正打开着自己的目录，任何自称能在线覆盖它的
//     实现都是在骗人。恢复产出新目录 + 一条可复制的启动命令，切换动作留给人。

// ServerInfo 是 /v2/server/info 返回的运行时身份。控制台的「服务」页靠它渲染，
// 不再靠前端猜端口或写死版本号。
type ServerInfo struct {
	Version   string    `json:"version"`
	Addr      string    `json:"addr"`
	Dir       string    `json:"dir"`
	Shards    int       `json:"shards"`
	StartedAt time.Time `json:"started_at"`
}

// TableCount 是恢复/校验结果里的逐表记录数：只报「文件都在」不算证据，
// 能报出每张表多少行、合计多少，才算这份备份真能服务。
type TableCount struct {
	Table   string `json:"table"`
	Records int    `json:"records"`
}

// RestoreResult 是一次真实还原的产出。
type RestoreResult struct {
	Dir       string       `json:"dir"`
	Tables    []TableCount `json:"tables"`
	Records   int          `json:"records"`
	Shards    int          `json:"shards"`
	ShardTs   []uint64     `json:"shard_ts"`
	Files     int          `json:"files"`
	Bytes     int64        `json:"bytes"`
	ElapsedMS int64        `json:"elapsed_ms"`
}

// Restorer 把一份快照还原成可启动的数据目录。
//
// 为什么是注入的回调：加密钥、块缓存、分片配置属于进程启动参数，接口层不持有
// 这些秘密。cmd 层知道自己是怎么打开的，就由它提供「按同样方式打开一份副本」的能力。
type Restorer func(from, to string) (RestoreResult, error)

// WithServerInfo 注入运行时身份（版本/端口/目录/能力开关）。
func (a *App) WithServerInfo(i ServerInfo) *App {
	a.info = i
	return a
}

// WithHA 注入高可用状态回调。standalone 与租约仲裁部署都走这一条，
// 由 cmd 层决定返回什么结构，接口层不假设拓扑。
func (a *App) WithHA(fn func() any) *App {
	a.ha = fn
	return a
}

// WithRestoreRoot 打开恢复相关端点：列快照、校验快照、还原到新目录。
// root 为空表示不开放——恢复会把全库明文落到磁盘上，没有理由默认开。
func (a *App) WithRestoreRoot(root string, r Restorer) *App {
	a.restoreRoot = root
	a.restorer = r
	return a
}

// snapshotEntry 是快照列表里的一条。
type snapshotEntry struct {
	Label     string    `json:"label"`
	Dir       string    `json:"dir"`
	Name      string    `json:"name"`
	Valid     bool      `json:"valid"`
	Error     string    `json:"error,omitempty"`
	Shards    int       `json:"shards,omitempty"`
	ShardTs   []uint64  `json:"shard_ts,omitempty"`
	Files     int       `json:"files"`
	Bytes     int64     `json:"bytes"`
	CreatedAt time.Time `json:"created_at"`
	Note      string    `json:"note,omitempty"`
}

// listSnapshots 把备份根目录里的快照列出来。
//
// 数字以「现场递归统计」为准，manifest 只作为对照：一份快照可能被手工拷进来、
// 也可能被别的进程写过，manifest 里的字节数与磁盘实际不一致时，磁盘才是事实。
func (a *App) listSnapshots(w http.ResponseWriter, r *http.Request) {
	root, err := filepath.Abs(a.backupRoot)
	if err != nil {
		fail(w, err)
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, map[string]any{"root": root, "count": 0, "snapshots": []snapshotEntry{}})
			return
		}
		fail(w, err)
		return
	}
	out := make([]snapshotEntry, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "snap-") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		it := snapshotEntry{Label: strings.TrimPrefix(e.Name(), "snap-"), Dir: dir, Name: e.Name()}
		if m, err := arc.ReadSnapshotManifest(dir); err == nil {
			it.Valid = true
			it.Shards = m.Shards
			it.ShardTs = m.ShardTs
			it.CreatedAt = m.CreatedAt
			it.Note = m.Note
		} else {
			it.Error = err.Error()
			if st, serr := os.Stat(dir); serr == nil {
				it.CreatedAt = st.ModTime().UTC()
			}
		}
		it.Files, it.Bytes = dirUsage(dir)
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	writeJSON(w, http.StatusOK, map[string]any{"root": root, "count": len(out), "snapshots": out})
}

// dirUsage 递归统计目录里的文件数与字节数（快照是扁平目录，成本可忽略）。
func dirUsage(dir string) (files int, bytes int64) {
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			files++
			bytes += fi.Size()
		}
		return nil
	})
	return files, bytes
}

// snapshotDir 把标签解析成快照目录，并保证它落在备份根目录的直接子目录里。
func (a *App) snapshotDir(label string) (string, error) {
	if !snapshotLabelRE.MatchString(label) {
		return "", errBadLabel
	}
	root, err := filepath.Abs(a.backupRoot)
	if err != nil {
		return "", err
	}
	dst := filepath.Join(root, "snap-"+label)
	if filepath.Dir(dst) != root {
		return "", errBadLabel
	}
	if st, err := os.Stat(dst); err != nil || !st.IsDir() {
		return "", errNoSnapshot
	}
	return dst, nil
}

var (
	errBadLabel   = errors.New("label must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}")
	errNoSnapshot = errors.New("no such snapshot")
)

// restoreMu 串行化校验与恢复：两个 33MB 的还原同时跑会把磁盘打满，
// 而且它们都要抢同一份快照目录的读。
var restoreMu sync.Mutex

// verifySnapshot 做「这份备份真能恢复」的实证：还原到临时目录、打开、读表清单，然后删掉。
// 只读清单不算验证——坏备份最典型的样子是「文件都在、一打开就报错」。
func (a *App) verifySnapshot(w http.ResponseWriter, r *http.Request) {
	if a.restorer == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "restore is not enabled (-restore-root)"})
		return
	}
	var req struct {
		Label string `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad json: " + err.Error()})
		return
	}
	from, err := a.snapshotDir(req.Label)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errNoSnapshot) {
			code = http.StatusNotFound
		}
		writeJSON(w, code, map[string]any{"error": err.Error()})
		return
	}
	root := a.restoreRoot
	if root == "" {
		root = filepath.Dir(from)
	}
	tmp := filepath.Join(root, ".verify-"+req.Label+"-"+time.Now().UTC().Format("150405.000000000"))
	if err := os.MkdirAll(root, 0o755); err != nil {
		fail(w, err)
		return
	}
	restoreMu.Lock()
	defer restoreMu.Unlock()
	defer os.RemoveAll(tmp)
	begin := time.Now()
	res, err := a.restorer(from, tmp)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "snapshot cannot be restored: " + err.Error(), "dir": from,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "dir": from, "tables": res.Tables, "records": res.Records,
		"shards": res.Shards, "shard_ts": res.ShardTs, "files": res.Files, "bytes": res.Bytes,
		"elapsed_ms": time.Since(begin).Milliseconds(), "work_dir_removed": true,
	})
}

// restoreSnapshot 把快照还原成 -restore-root 下的一个新目录，并给出切换命令。
//
// 不覆盖当前数据目录是刻意的：本进程正把它打开着，所谓「在线原地恢复」只能是
// 两种结局之一——写坏正在服务的目录，或者假装成功而实际没换。还原出新目录 +
// 一条可复制的切换命令，是唯一诚实的做法，也能被 bin 级的 check 再验一遍。
func (a *App) restoreSnapshot(w http.ResponseWriter, r *http.Request) {
	if a.restorer == nil || a.restoreRoot == "" {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "restore is not enabled (-restore-root)"})
		return
	}
	var req struct {
		Label string `json:"label"`
		Name  string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad json: " + err.Error()})
		return
	}
	from, err := a.snapshotDir(req.Label)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errNoSnapshot) {
			code = http.StatusNotFound
		}
		writeJSON(w, code, map[string]any{"error": err.Error()})
		return
	}
	name := req.Name
	if name == "" {
		name = req.Label
	}
	if !snapshotLabelRE.MatchString(name) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": errBadLabel.Error()})
		return
	}
	root, err := filepath.Abs(a.restoreRoot)
	if err != nil {
		fail(w, err)
		return
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		fail(w, err)
		return
	}
	dst := filepath.Join(root, name)
	if filepath.Dir(dst) != root {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "name escapes restore root"})
		return
	}
	if _, err := os.Stat(dst); err == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{
			"code": "conflict", "message": "restore target already exists: " + dst,
		}})
		return
	}
	restoreMu.Lock()
	defer restoreMu.Unlock()
	begin := time.Now()
	res, err := a.restorer(from, dst)
	if err != nil {
		_ = os.RemoveAll(dst) // 半成品目录比没有更危险：下一次恢复会以为它已经在
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": "restore failed: " + err.Error(), "dir": from,
		})
		return
	}
	res.Dir = dst
	res.ElapsedMS = time.Since(begin).Milliseconds()
	writeJSON(w, http.StatusOK, map[string]any{
		"restore": res,
		"next_steps": []string{
			"停掉旧进程（先 touch 停库标记或用 systemctl stop，别让它自己改回来）",
			"把当前数据目录改名留档：mv " + a.info.Dir + " " + a.info.Dir + ".old-" + time.Now().UTC().Format("20060102"),
			"mv " + dst + " " + a.info.Dir,
			"用原来的启动参数起服；起来后跑 lidbctl check -dir " + a.info.Dir,
		},
	})
}

// serverInfo 把运行时身份与最新表数一起返回：控制台「服务」页一次拿全。
func (a *App) serverInfo(w http.ResponseWriter, r *http.Request) {
	info := a.info
	// 能力开关按接口层自己的配置回答，不复制一份到 ServerInfo：
	// 「两个真源」必然会在某次改动后对不上，而这里对不上就等于页面显示了一个假入口。
	writeJSON(w, http.StatusOK, map[string]any{
		"version": info.Version, "addr": info.Addr, "dir": info.Dir, "shards": info.Shards,
		"started_at": info.StartedAt, "uptime_secs": int64(time.Since(info.StartedAt).Seconds()),
		"backup_root": a.backupRoot, "restore_root": a.restoreRoot,
		"snapshot":    a.backupRoot != "",
		"restore":     a.restorer != nil && a.restoreRoot != "",
		"verify":      a.restorer != nil,
		"replication": a.replSrc != nil, "sql": a.sql != nil,
	})
}

// haStatus 由 cmd 层注入：单机 / 租约仲裁 / 从库跟随，返回什么结构由它决定。
func (a *App) haStatus(w http.ResponseWriter, r *http.Request) {
	if a.ha == nil {
		writeJSON(w, http.StatusOK, map[string]any{"mode": "standalone"})
		return
	}
	writeJSON(w, http.StatusOK, a.ha())
}
