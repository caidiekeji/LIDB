package shard

import (
	"fmt"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// 分片模式下的物理复制：每片一套 ts 空间，所以复制流也按片走。
//
// 一个刻意的简化：复制槽水位（保留 WAL 的最小 ts）用**所有片里最小的那个 ts**。
// 各片 ts 尺度不同（同一时刻片 0 可能已经 1 万，片 1 只有 3 千），用最小值会让
// 「ts 大的片」多保留一些 WAL——只多占磁盘，不会丢任何一片的数据。
// 反过来按片分别算需要把水位做成 N 元组并持久化 N 份，换来的只是磁盘，不换正确性。

// WALSince 返回某一片 ts > after 的记录。
func (s *Shards) WALSince(shard int, after uint64, limit int) ([]arc.ReplRecord, error) {
	if shard < 0 || shard >= len(s.engines) {
		return nil, fmt.Errorf("%w: shard %d out of range 0..%d", arc.ErrReplGap, shard, len(s.engines)-1)
	}
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	return s.engines[shard].WALSince(after, limit)
}

// ApplyReplicated 把主库某一分片的记录应用到本地同一片。
func (s *Shards) ApplyReplicated(shard int, recs []arc.ReplRecord) (uint64, error) {
	if shard < 0 || shard >= len(s.engines) {
		return 0, fmt.Errorf("%w: shard %d out of range", arc.ErrReplGap, shard)
	}
	return s.engines[shard].ApplyReplicated(recs)
}

// WaitAfter 等到某一片出现 ts > after 的提交，或超时。
func (s *Shards) WaitAfter(shard int, after uint64, timeout time.Duration) uint64 {
	if shard < 0 || shard >= len(s.engines) {
		return 0
	}
	return s.engines[shard].WaitAfter(after, timeout)
}

// SetReadOnly 把全部分片切成只读（从库模式）。
func (s *Shards) SetReadOnly(on bool) {
	for _, e := range s.engines {
		e.SetReadOnly(on)
	}
}

// ReadOnly 报告是否只读（按第一片判断：全片同开关）。
func (s *Shards) ReadOnly() bool { return len(s.engines) > 0 && s.engines[0].ReadOnly() }

// ShardLastTs 返回一片的当前序号（复制游标用）。
func (s *Shards) ShardLastTs(shard int) uint64 {
	if shard < 0 || shard >= len(s.engines) {
		return 0
	}
	return s.engines[shard].LastTs()
}

// ShardSubmittedTs 返回一片「已写进 WAL」的最大序号（≥ ShardLastTs）。
// 复制端点用它判「从库是否领先主库」：用 ShardLastTs 会撞上
// 「WAL 已有该 ts、man.LastTs 还没推进」的窗口，把追上来的从库判成领先。
func (s *Shards) ShardSubmittedTs(shard int) uint64 {
	if shard < 0 || shard >= len(s.engines) {
		return 0
	}
	return s.engines[shard].SubmittedTs()
}
