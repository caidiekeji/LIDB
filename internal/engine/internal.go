package engine

import (
	"errors"
	"fmt"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// Internal* 是给分片层写「协调记录」用的窄接口（跨分片事务日志、事务幂等结果）。
//
// 为什么不暴露成 HTTP：这些键不是用户数据，读出来没有意义、写进去能破坏一致性。
// 放在 engine 上只是为了复用「目录/WAL/压实/副本过滤」这一套设施，键前缀用 # 开头，
// 变更流里默认被过滤（见 replica.go 的过滤清单）。
func (e *Engine) InternalGet(key string) ([]byte, error) {
	return e.db.Get(key)
}

func (e *Engine) InternalPut(key string, val []byte) (uint64, error) {
	if len(key) == 0 || key[0] != '#' {
		return 0, fmt.Errorf("%w: internal keys must start with #", ErrInvalid)
	}
	return e.db.Put(key, val)
}

func (e *Engine) InternalDelete(key string) (uint64, error) {
	if len(key) == 0 || key[0] != '#' {
		return 0, fmt.Errorf("%w: internal keys must start with #", ErrInvalid)
	}
	_, err := e.db.Delete(key)
	if errors.Is(err, arc.ErrNotFound) {
		return e.db.LastTs(), nil
	}
	if err != nil {
		return 0, err
	}
	return e.db.LastTs(), nil
}

// InternalScan 扫一段内部键前缀。
func (e *Engine) InternalScan(prefix string, limit int) ([]arc.KV, error) {
	end := prefixEnd(prefix)
	if end == "" {
		end = ""
	}
	return e.db.NewSnapshot().Scan(prefix, end, limit)
}
