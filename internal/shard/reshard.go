package shard

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// 分片再平衡：改分片数（N）不需要把数据重新导入一遍。
//
// 做法：在同一个根目录下建一个临时目录，按**新路由**把旧分片的原始键逐个写入新分片，
// 逐个引擎核对「应写入多少 / 实际写入多少」，核对通过后关闭旧引擎、把旧目录改名成备份、
// 把临时目录改名成正式目录，再把新引擎打开。分片数写进根目录的 SHARDS 清单，
// 重启时以清单为准（否则会用旧路由读新数据，这是最危险的一种「看起来正常」）。
//
// 代价与边界（写进代码，不靠记忆）：
//   - 迁移期间持写屏障：全库读写会停住，持续时间与数据量成正比。这是「停写迁移」，不是在线迁移；
//     真正的在线再平衡需要双写 + 后台拷贝 + 增量追平，这里没有做，也不假装做了。
//   - 迁移只搬「每键最新版本」，不搬历史版本（LSM 的历史版本本来就不是对外语义）；
//   - 迁移后 ts 重新从 1 开始（值没变，但版本号不连续）。依赖 ts 做增量复制的副本必须在迁移后
//     重新全量同步一次，否则会因为 ts 变小而漏数据。
//   - 旧目录默认保留为 .reshard-old-<ts>，确认无误后再手工删；不自动删是怕一次误操作把唯一副本清掉。

// manifestName 记录当前分片数。
const manifestName = "SHARDS"

// ReshardResult 是一次改分片数的结果摘要。
type ReshardResult struct {
	OldShards      int    `json:"old_shards"`
	NewShards      int    `json:"new_shards"`
	Records        int    `json:"records"`
	Vectors        int    `json:"vectors"`
	FieldIndexKeys int    `json:"field_index_keys"`
	SortIndexKeys  int    `json:"sort_index_keys"`
	TTLKeys        int    `json:"ttl_keys"`
	ExpKeys        int    `json:"exp_keys"`
	MetaCopies     int    `json:"meta_copies"`
	OtherKeys      int    `json:"other_keys"`
	KeysWritten    int    `json:"keys_written"`
	BytesWritten   int64  `json:"bytes_written"`
	BackupDir      string `json:"backup_dir,omitempty"`
	ElapsedMs      int64  `json:"elapsed_ms"`
}

// Reshard 把分片数改成 n。
func (s *Shards) Reshard(n int) (ReshardResult, error) {
	var res ReshardResult
	if n <= 0 || n > 256 {
		return res, fmt.Errorf("%w: shard count must be within 1..256", engine.ErrInvalid)
	}
	s.barrier.Lock()
	defer s.barrier.Unlock()
	// 有跨片事务没补完时改分片数会把重放引向错误的路由。重放现在按当前布局重算
	// （见 applyTxRecord），但「一半按老布局写完、一半按新布局写」仍然不可接受：
	// 直接拒绝，让调用方等补偿清零（通常几十毫秒）后重试。
	if n := s.TxPending(); n > 0 {
		return res, fmt.Errorf("%w: %d cross-shard transaction(s) are still pending; "+
			"wait for compensation to finish (or fix the failing shard) before resharding", engine.ErrConflict, n)
	}
	old := len(s.engines)
	res.OldShards, res.NewShards = old, n
	if n == old {
		return res, nil
	}
	start := time.Now()

	stamp := strconv.FormatInt(time.Now().UnixNano(), 36)
	staging := filepath.Join(s.dir, ".reshard-"+stamp)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return res, err
	}
	cleanup := func() {
		_ = os.RemoveAll(staging)
	}

	newEngs := make([]*engine.Engine, n)
	for i := 0; i < n; i++ {
		eo := s.opts.Engine
		eo.Dir = shardDir(staging, i)
		e, err := engine.Open(eo)
		if err != nil {
			for j := 0; j < i; j++ {
				_ = newEngs[j].Close()
			}
			cleanup()
			return res, fmt.Errorf("open new shard %d: %w", i, err)
		}
		newEngs[i] = e
	}
	abort := func(err error) (ReshardResult, error) {
		for _, e := range newEngs {
			_ = e.Close()
		}
		cleanup()
		return res, err
	}

	// 期望写入计数：每写一个键到 targets 个分片，就给这些分片各记一笔。
	want := make([]map[string]int, n)
	for i := range want {
		want[i] = map[string]int{}
	}
	puts := make([]map[string][]byte, n)
	for i := range puts {
		puts[i] = map[string][]byte{}
	}
	flush := func(i int) error {
		// 单批上限压在 1000：一条 WAL 记录太大反而拖慢组提交。
		for len(puts[i]) > 0 {
			batch := make(map[string][]byte, 1024)
			for key, val := range puts[i] {
				batch[key] = val
				delete(puts[i], key)
				if len(batch) >= 1000 {
					break
				}
			}
			if err := newEngs[i].RawPut(batch); err != nil {
				return err
			}
			for key, val := range batch {
				want[i][keyClass(key)]++
				res.BytesWritten += int64(len(key) + len(val))
			}
		}
		return nil
	}

	for _, e := range s.engines {
		err := e.ExportRaw(func(key string, val []byte) error {
			class := keyClass(key)
			switch class {
			case clsRecords:
				res.Records++
			case clsVectors:
				res.Vectors++
			case clsFieldIdx:
				res.FieldIndexKeys++
			case clsSortIdx:
				res.SortIndexKeys++
			case clsTTL:
				res.TTLKeys++
			case clsExp:
				res.ExpKeys++
			case clsMeta:
				res.MetaCopies++
			default:
				res.OtherKeys++
			}
			for _, t := range routeKey(key, n) {
				puts[t][key] = val
				res.KeysWritten++
				if len(puts[t]) >= 1000 {
					if err := flush(t); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil {
			return abort(fmt.Errorf("export %s: %w", e.Dir(), err))
		}
	}
	for i := 0; i < n; i++ {
		if err := flush(i); err != nil {
			return abort(fmt.Errorf("write new shard %d: %w", i, err))
		}
	}

	// 核对：每个新分片每个类别的实际键数必须等于「按路由算出来的期望值」。
	for i := 0; i < n; i++ {
		actual := map[string]int{}
		if err := newEngs[i].ExportRaw(func(key string, _ []byte) error {
			actual[keyClass(key)]++
			return nil
		}); err != nil {
			return abort(fmt.Errorf("recount new shard %d: %w", i, err))
		}
		for class, w := range want[i] {
			if actual[class] != w {
				return abort(fmt.Errorf("shard %d class %s: wrote %d got %d", i, class, w, actual[class]))
			}
		}
		if len(actual) != len(want[i]) {
			return abort(fmt.Errorf("shard %d has %d classes, expected %d", i, len(actual), len(want[i])))
		}
	}

	// 交换：关旧引擎 → 挪目录 → 写清单 → 开新引擎。
	for _, e := range s.engines {
		if err := e.Close(); err != nil {
			return abort(fmt.Errorf("close old shard %s: %w", e.Dir(), err))
		}
	}
	backup := filepath.Join(s.dir, ".reshard-old-"+stamp)
	if err := os.MkdirAll(backup, 0o755); err != nil {
		return abort(err)
	}
	if s.legacyRoot {
		// 旧布局：库文件直接在根目录，全部挪进备份，再让新分片目录占位。
		root := filepath.Join(backup, "root")
		if err := os.MkdirAll(root, 0o755); err != nil {
			return abort(err)
		}
		if err := moveRootFiles(s.dir, root); err != nil {
			return abort(fmt.Errorf("move legacy root files: %w", err))
		}
	} else {
		for i := 0; i < old; i++ {
			src := shardDir(s.dir, i)
			if _, err := os.Stat(src); err != nil {
				continue
			}
			if err := os.Rename(src, filepath.Join(backup, filepath.Base(src))); err != nil {
				return abort(fmt.Errorf("move old shard %d: %w", i, err))
			}
		}
	}
	for i := 0; i < n; i++ {
		if err := os.Rename(shardDir(staging, i), shardDir(s.dir, i)); err != nil {
			return abort(fmt.Errorf("move new shard %d: %w", i, err))
		}
	}
	if err := writeShardManifest(s.dir, n); err != nil {
		return abort(err)
	}
	_ = os.RemoveAll(staging) // 只剩下空目录

	opened := make([]*engine.Engine, 0, n)
	for i := 0; i < n; i++ {
		eo := s.opts.Engine
		eo.Dir = shardDir(s.dir, i)
		e, err := engine.Open(eo)
		if err != nil {
			// 到这里磁盘上已经是新布局：把已经打开的关掉，并明确告诉调用方备份目录在哪。
			for _, x := range opened {
				_ = x.Close()
			}
			return res, fmt.Errorf("reshard 已写入新布局但重新打开分片 %d 失败: %w（旧数据在 %s）", i, err, backup)
		}
		opened = append(opened, e)
	}
	s.engines = opened
	s.opts.Count = n
	s.legacyRoot = false
	res.BackupDir = backup
	res.ElapsedMs = time.Since(start).Milliseconds()
	return res, nil
}

// 键的类别：迁移核对与统计用。分类只看前缀，不解析内容。
const (
	clsRecords  = "records"
	clsVectors  = "vectors"
	clsFieldIdx = "field_idx"
	clsSortIdx  = "sort_idx"
	clsTTL      = "ttl"
	clsExp      = "exp"
	clsMeta     = "meta"
	clsOther    = "other"
)

// keyClass 给原始键归类。前缀必须与 engine 包的常量一致，改键空间时要同步这里。
func keyClass(key string) string {
	switch {
	case strings.HasPrefix(key, "d|"):
		return clsRecords
	case strings.HasPrefix(key, "v|"):
		return clsVectors
	case strings.HasPrefix(key, "idx|"):
		return clsFieldIdx
	case strings.HasPrefix(key, "o|"):
		return clsSortIdx
	case strings.HasPrefix(key, "x|"):
		return clsTTL
	case strings.HasPrefix(key, "e|"):
		return clsExp
	case strings.HasPrefix(key, "#collections|"), strings.HasPrefix(key, "#sort|"):
		return clsMeta
	default:
		return clsOther
	}
}

// routeKey 给出一个原始键在新分片数下应该落到哪些分片。
//
// 路由规则必须和写入时完全一致，否则迁移后「查得到记录、查不到索引」：
//   - 记录/向量/字段索引/排序索引/TTL 两侧键：按「表名 + 记录 id」哈希；
//   - 集合元数据、排序字段声明：每个分片都要有一份（各分片自己读自己的）；
//   - API Key、幂等键、跨片事务记录等内部键：只放 0 号分片（鉴权与协调都走 0 号）。
func routeKey(key string, n int) []int {
	all := make([]int, 0, n)
	for i := 0; i < n; i++ {
		all = append(all, i)
	}
	switch {
	case strings.HasPrefix(key, "d|"), strings.HasPrefix(key, "v|"):
		parts := strings.SplitN(key, "|", 3)
		if len(parts) == 3 {
			return []int{shardIndexFor(n, parts[1], parts[2])}
		}
	case strings.HasPrefix(key, "idx|"):
		// idx|<table>|<field>|<hex>|<id>
		parts := strings.SplitN(key, "|", 5)
		if len(parts) == 5 {
			return []int{shardIndexFor(n, parts[1], parts[4])}
		}
	case strings.HasPrefix(key, "o|"):
		// o|<table>|<field>|<enc>|<id>：enc 是二进制，不能按 | 切，取最后一个 | 之后为 id。
		if t, id, ok := tableAndID(key, "o|"); ok {
			return []int{shardIndexFor(n, t, id)}
		}
	case strings.HasPrefix(key, "x|"):
		parts := strings.SplitN(key, "|", 3)
		if len(parts) == 3 {
			return []int{shardIndexFor(n, parts[1], parts[2])}
		}
	case strings.HasPrefix(key, "e|"):
		// e|<hex16>|<table>|<id>
		parts := strings.SplitN(key, "|", 4)
		if len(parts) == 4 {
			return []int{shardIndexFor(n, parts[2], parts[3])}
		}
	case strings.HasPrefix(key, "#collections|"), strings.HasPrefix(key, "#sort|"):
		return all
	}
	return []int{0}
}

// tableAndID 从「前缀 + 表名 + ... + id」里取表名与 id（id 是最后一段）。
func tableAndID(key, prefix string) (table, id string, ok bool) {
	rest := strings.TrimPrefix(key, prefix)
	first := strings.Index(rest, "|")
	last := strings.LastIndex(rest, "|")
	if first <= 0 || last <= first {
		return "", "", false
	}
	return rest[:first], rest[last+1:], true
}

// ---------- 分片数清单 ----------

func manifestPath(dir string) string { return filepath.Join(dir, manifestName) }

// ManifestCount 返回目录里记录的分片数，0 表示还没有清单（全新目录）。
// 启动流程用它判断「这个目录是不是分片布局」——分片布局的根目录下没有 LSM 文件，
// 只有 shard-XX 子目录，拿单库引擎去开它等于换一套空目录，会把数据「藏起来」。
func ManifestCount(dir string) int {
	n, err := readShardManifest(dir)
	if err != nil {
		return -1
	}
	return n
}

func readShardManifest(dir string) (int, error) {
	b, err := os.ReadFile(manifestPath(dir))
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%w: 坏的分片清单 %s: %q", engine.ErrInvalid, manifestPath(dir), strings.TrimSpace(string(b)))
	}
	return n, nil
}

func writeShardManifest(dir string, n int) error {
	tmp := manifestPath(dir) + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(n)+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, manifestPath(dir))
}

// writeShardManifestIfAbsent 首次启动时落清单；已有清单不覆盖（它是 N 的唯一真相）。
func writeShardManifestIfAbsent(dir string, n int) error {
	if _, err := os.Stat(manifestPath(dir)); err == nil {
		return nil
	}
	return writeShardManifest(dir, n)
}

// sortShardDirs 列出目录里现有的分片目录名（测试与诊断用）。
func sortShardDirs(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() && strings.HasPrefix(e.Name(), "shard-") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// TableStat 是一张表的记录数。
type TableStat struct {
	Table   string `json:"table"`
	Records int    `json:"records"`
}

// MergeChange 把对端的一条变更按 LWW 应用到对应的那一个分片。
//
// 分片模式下合并是按「单个键」做的：键先路由到分片，再在该分片内部裁决，
// 因此永远不会跨分片。持读屏障即可——它和一次普通单片写是同一级别的操作。
func (s *Shards) MergeChange(k string, val []byte, del bool, ts uint64, origin string) (engine.MergeResult, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	routes := routeKey(k, len(s.engines))
	if len(routes) != 1 {
		return engine.MergeResult{}, fmt.Errorf("%w: key %q is not mergeable", engine.ErrInvalid, k)
	}
	return s.engines[routes[0]].MergeChange(k, val, del, ts, origin)
}

// SetNodeID 把节点身份下发给全部分片：合并水位由各分片自己的引擎维护。
func (s *Shards) SetNodeID(id string) {
	for _, e := range s.engines {
		e.SetNodeID(id)
	}
}

// Tables 列出库里出现过的所有表名与记录数。
// 记录键本身就带表名（d|<table>|<id>），所以扫一遍记录键前缀即可，不需要额外的表清单元数据——
// 多一份元数据就多一处可能不一致的地方。
func (s *Shards) Tables() ([]TableStat, error) {
	s.barrier.RLock()
	defer s.barrier.RUnlock()
	counts := map[string]int{}
	for _, e := range s.engines {
		err := e.ExportRaw(func(key string, _ []byte) error {
			if !strings.HasPrefix(key, "d|") {
				return nil
			}
			parts := strings.SplitN(key, "|", 3)
			if len(parts) == 3 {
				counts[parts[1]]++
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	out := make([]TableStat, 0, len(counts))
	for t, n := range counts {
		out = append(out, TableStat{Table: t, Records: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Table < out[j].Table })
	return out, nil
}

// shardDirsOnDisk 返回目录里已有的 shard-XX 目录名（升序）。
func shardDirsOnDisk(dir string) []string { return sortShardDirs(dir) }

// isEngineDir 判断根目录是不是一个「单库」布局：直接有 MANIFEST 文件。
// 用它做判断而不是「目录非空」，是为了不把用户随手放的文件当成数据库。
func isEngineDir(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "MANIFEST")); err == nil {
		return true
	}
	return false
}

// moveRootFiles 把旧布局根目录里的库文件挪进备份目录（reshard 从单库升级到分片时用）。
// 只挪文件、不挪目录：staging 目录还在根下，跳过它。
func moveRootFiles(dir, backup string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() {
			continue
		}
		if name == manifestName || strings.HasSuffix(name, ".tmp") {
			continue
		}
		if err := os.Rename(filepath.Join(dir, name), filepath.Join(backup, name)); err != nil {
			return err
		}
	}
	return nil
}
