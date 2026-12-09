package shard

import (
	"fmt"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// ShardIssue 是「哪个分片、什么问题」，让运维能直接定位到目录。
type ShardIssue struct {
	Shard int
	arc.IntegrityIssue
}

func (s ShardIssue) String() string {
	return fmt.Sprintf("shard %d: %s", s.Shard, s.IntegrityIssue.String())
}

// Verify 逐片校验结构完整性。持 barrier 读锁，挡住 reshard 与 close，不挡读写。
func (s *Shards) Verify() ([]ShardIssue, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	var out []ShardIssue
	for i, e := range s.engines {
		issues, err := e.Verify()
		if err != nil {
			return out, fmt.Errorf("shard %d: %w", i, err)
		}
		for _, is := range issues {
			out = append(out, ShardIssue{Shard: i, IntegrityIssue: is})
		}
	}
	return out, nil
}
