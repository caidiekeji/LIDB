package shard

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// SnapshotTo/RestoreTo 用 arc.SnapshotManifest 做说明文件，单库与分片库格式统一：
// 运维只需要认一种备份目录结构（snapshot.json + shard-XX/），不需要按部署形态分两套脚本。
type SnapshotManifest = arc.SnapshotManifest

// SnapshotTo 逐片导出快照（每片各自一个一致点）。
//
// 一致性口径必须写清，不留想象空间：
//   - 每片内部是一个确定的时间点（arc.DB.SnapshotTo 的刷盘边界），单片的读不会看到半个事务；
//   - 全库不是同一瞬间：A 片与 B 片的快照时刻相差一次「拷 A 片」的时长。
//     这在 LIDB 里是安全的，因为跨分片原子提交是被**拒绝**的（见 BatchMulti），
//     不存在「A 片已提交、B 片未提交」这种需要靠同一瞬间来保护的中间态；
//     不同业务键之间本来就没有原子性承诺，跨片时间差改变不了任何一笔业务的结果。
//     如果哪天引入了跨片事务，这里必须改成全局停写——注释留在这里就是给那天的。
//   - 持 barrier 读锁：写入用的也是读锁，所以写不被挡；它挡的是 Reshard 与 Close
//     （它们要写锁）。正在改分片数时拍快照会拿到一份「迁移到一半」的目录，
//     那是真的不能用，必须排队。
//
// 代价：拷完这些字节需要的时间，库照常读写。
func (s *Shards) SnapshotTo(dst string) (SnapshotManifest, error) {
	m := SnapshotManifest{Format: 1, CreatedAt: time.Now().UTC()}
	if err := ensureEmpty(dst); err != nil {
		return m, err
	}

	s.barrier.RLock()
	defer s.barrier.RUnlock()

	begin := time.Now()

	// 旧布局（单库直接开在根目录，生产库就是这种）：快照根目录里直接放库文件，
	// 不造 shard-00/。造了就等于把「单库布局」改成「1 分片布局」，
	// 恢复时 shard.Open 会去 shard-00 找一个根本不存在的库，起来是一份空库。
	if s.legacyRoot {
		info, err := s.engines[0].SnapshotTo(dst)
		if err != nil {
			return m, err
		}
		m.Shards = 1
		m.ShardTs = []uint64{info.ShardTs[0]}
		m.Files = info.Files
		m.Bytes = info.Bytes
		m.Dir = dst
		m.Note = fmt.Sprintf("single-engine dir (legacy layout), copied %d files / %d bytes in %s",
			m.Files, m.Bytes, time.Since(begin).Round(time.Millisecond))
		if err := arc.WriteSnapshotManifest(dst, m); err != nil {
			return m, err
		}
		return m, nil
	}

	n := len(s.engines)
	m.Shards = n
	m.ShardTs = make([]uint64, n)
	for i, e := range s.engines {
		info, err := e.SnapshotTo(shardDir(dst, i))
		if err != nil {
			return m, fmt.Errorf("shard %d: %w", i, err)
		}
		m.ShardTs[i] = info.ShardTs[0]
		m.Files += info.Files
		m.Bytes += info.Bytes
	}
	// 分片清单是 N 的唯一真相：少了它，恢复出来的库不知道自己该有几片。
	if err := copyShardManifest(manifestPath(s.dir), filepath.Join(dst, filepath.Base(manifestPath(s.dir)))); err != nil {
		return m, err
	}
	// 这句话要能被运维直接引用：快照不挡读写，只挡 reshard/close。
	m.Note = fmt.Sprintf("snapshot took %s for %d files / %d bytes; reads and writes were not blocked",
		time.Since(begin).Round(time.Millisecond), m.Files, m.Bytes)
	m.Dir = dst
	if err := arc.WriteSnapshotManifest(dst, m); err != nil {
		return m, err
	}
	return m, nil
}

// RestoreTo 把快照还原成一个可以直接启动的数据目录，并逐片核对提交序号。
//
// 还原只做「拷贝 + 打开验证」，不做格式转换：快照就是同格式的库。
// 打开验证这一步不能省——备份最危险的形态不是没有，而是「看起来有、恢复时打不开」。
func RestoreTo(snapshot, dst string, opts Options) (SnapshotManifest, error) {
	m, err := arc.ReadSnapshotManifest(snapshot)
	if err != nil {
		return m, err
	}
	if err := ensureEmpty(dst); err != nil {
		return m, err
	}
	// 布局由快照目录本身决定：有 shard-00/ 就是分片布局，否则是单库布局。
	// 这不是猜——两种布局的目录形状不同，认错的话打开会失败或起一份空库，
	// 所以下面还会用「每片序号必须与快照一致」把它锁死。
	sharded := false
	if _, err := os.Stat(shardDir(snapshot, 0)); err == nil {
		sharded = true
	}
	if sharded {
		for i := 0; i < m.Shards; i++ {
			if err := copyTree(shardDir(snapshot, i), shardDir(dst, i)); err != nil {
				return m, fmt.Errorf("shard %d: %w", i, err)
			}
		}
		// 清单最后写：它出现就代表所有分片目录都已就位。
		if err := copyShardManifest(filepath.Join(snapshot, filepath.Base(manifestPath(dst))), manifestPath(dst)); err != nil {
			return m, err
		}
	} else {
		if m.Shards != 1 {
			return m, fmt.Errorf("%w: snapshot says %d shards but has no shard-00 dir",
				arc.ErrSnapshotIncomplete, m.Shards)
		}
		if err := copyTree(snapshot, dst); err != nil {
			return m, err
		}
		// snapshot.json 是给人和工具看的说明，不是库的一部分，不能带进数据目录。
		_ = os.Remove(filepath.Join(dst, arc.SnapshotManifestName))
	}

	// 打开验证：能打开、且每片的 LastTs 与快照时一致，才算还原成功。
	opts.Dir = dst
	opts.Count = m.Shards
	if opts.Engine.BlockCacheSize == 0 {
		opts.Engine.BlockCacheSize = 8 << 20
	}
	sh, err := Open(opts)
	if err != nil {
		return m, fmt.Errorf("%w: restored copy does not open: %v", arc.ErrSnapshotIncomplete, err)
	}
	defer sh.Close()
	for i, e := range sh.engines {
		if got := e.Stats().LastTs; got != m.ShardTs[i] {
			return m, fmt.Errorf("%w: shard %d last_ts=%d, snapshot said %d",
				arc.ErrSnapshotIncomplete, i, got, m.ShardTs[i])
		}
	}
	return m, nil
}

func ensureEmpty(dir string) error {
	st, err := os.Stat(dir)
	if err == nil {
		if !st.IsDir() {
			return fmt.Errorf("%w: %s is not a directory", arc.ErrSnapshotDestNotEmpty, dir)
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		if len(ents) > 0 {
			return fmt.Errorf("%w: %s has %d entries", arc.ErrSnapshotDestNotEmpty, dir, len(ents))
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	return os.MkdirAll(dir, 0o755)
}

func copyShardManifest(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("%w: shard manifest: %v", arc.ErrSnapshotIncomplete, err)
	}
	return os.WriteFile(dst, b, 0o644)
}

// copyTree 递归拷贝目录（快照里只有普通文件与一层子目录）。
func copyTree(src, dst string) error {
	ents, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		if err := copyOne(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return syncDir(dst)
}

func copyOne(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := out.ReadFrom(in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// syncDir 同 arc：Windows 不支持目录 fsync，那里由文件系统保证目录项语义。
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	_ = d.Sync()
	return d.Close()
}
