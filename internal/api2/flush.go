package api2

import (
	"net/http"
)

// flusher 是「强制刷盘」的可选能力：引擎与分片库都实现了，内存测试 store 没有。
type flusher interface {
	FlushAll() (uint64, error)
}

// flushNow 强制刷盘，把内存表落成 SST 并推进 WAL 归档点。
//
// 存在的理由：PITR 的目标点受「归档目录覆盖到哪里」限制。误删数据后想恢复到
// 几分钟前，会先撞上「归档没覆盖到该序号」——因为最近写入还在活跃 WAL 段里。
// 调用这个端点先刷一次盘，归档就追上现在了，再跑 lidbctl pitr 才是完整的。
func (a *App) flushNow(w http.ResponseWriter, r *http.Request) {
	f, ok := a.eng.(flusher)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"error": "this store does not support forced flush",
		})
		return
	}
	ts, err := f.FlushAll()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "flush failed: " + err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "flushed", "ts": ts})
}
