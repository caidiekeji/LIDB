// Package arc 是一个自研的 LSM 存储引擎：WAL + 跳表内存表 + 不可变 SSTable +
// 分层合并压实，配合基于版本链的 MVCC 快照隔离，为上层文档与向量检索提供底座。
//
// 设计取舍（与 LevelDB / RocksDB / Pebble / Badger 的对照见 docs/ENGINE.md）：
//   - 键按 (userKey 升序, commitTs 降序) 排列，读时取第一个 ts<=快照 的版本；
//   - 写路径只在「追加 WAL + 插入内存表」期间持写锁，读路径全程无锁读不可变结构；
//   - 层压实采用整层合并，实现简单且结果可验证，代价是写放大高于细粒度 Leveled Compaction。
package arc

// internalKey 是带版本的内部键。ts 是提交序号，同一 user key 的多个版本按 ts 降序排列。
type internalKey struct {
	user string
	ts   uint64
}

// cmpKey 按 user 升序、ts 降序比较。
func cmpKey(a, b internalKey) int {
	if a.user != b.user {
		if a.user < b.user {
			return -1
		}
		return 1
	}
	if a.ts > b.ts {
		return -1
	}
	if a.ts < b.ts {
		return 1
	}
	return 0
}
