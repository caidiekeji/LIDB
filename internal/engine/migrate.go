package engine

import (
	"os"
	"path/filepath"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// MigrateEncrypt 离线把数据目录升级为静态加密（SQL/记录数据与向量段一起）。
// 调用方必须先停掉服务：迁移期间会重写 SST、切换 MANIFEST、整段重加密向量段。
// 过程可重跑（幂等），失败不会留下半新半旧的 MANIFEST。
func MigrateEncrypt(dir string, key []byte) (arc.MigrateReport, error) {
	var rep arc.MigrateReport
	if err := os.MkdirAll(filepath.Join(dir, indexSubdir), 0o755); err != nil {
		return rep, err
	}
	return arc.MigrateEncrypt(dir, key)
}
