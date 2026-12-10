package shard

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// 跨分片原子写。
//
// 单分片内的批写是引擎自己的事务，天然原子；跨分片没有共享的写锁、也没有全局提交序号，
// 所以这里用「协调记录 + 幂等重放」：
//
//  1. 把整个批写成一条协调记录 #tx|<id>（含表名与 ops，**不写分片号**——
//     分片数会因为 Reshard 变，按旧编号重放会把数据写进「读路径不会去查」的分片）；
//  2. 逐片执行，每片带自己的幂等 token（txid#片号），重复执行不会重复生效；
//  3. 全部成功后写一条幂等结果 #txidem|<客户端 token>，再删协调记录。
//
// 崩在任何一步：重启时 Open 扫 #tx|，把没完成的协调记录重放一遍（靠幂等 token 保证不重复），
// 再补写幂等结果并删除协调记录。
//
// 0.21.0 起补上了**预提交阶段**，把上面这套「redo-only 前滚」补成两阶段：
//
//	阶段一 prepare：对每一片的每个 op 做「校验但不落盘」（engine.Prepare），
//	                能在这时被拒绝的错误（删不存在的记录、本节点非主、文档非法、
//	                TTL 越界……）一律在这时拒绝，此时数据一条都没写。
//	阶段二 commit： 写协调记录 → 逐片执行 → 写幂等结果 → 删协调记录，
//	                这一段只剩「I/O 或崩溃」会失败，而这类失败由协调记录重放兜住。
//
// 所以失败语义从「可能一半生效」收紧为：**能被判定的错误一定一条都不生效**；
// 只有进程崩溃这类情况会出现「部分已落盘、重启后补完」，且结果仍是全部生效。
// 没有 undo：引擎的写一旦进了 WAL 就不再回滚，因此阶段二之后的失败只能前滚，
// 这是设计选择，不是遗漏。
//
// 语义边界（写进接口行为，不做静默降级）：
//   - 只保证「最终全部生效或一条都不生效」，**不提供隔离**：执行期间别的请求可能读到中间状态；
//   - 不支持 if 前置条件：条件只能在单分片内原子判定，跨片判定必然有竞态窗口，
//     而「一片已写、另一片报冲突」比直接拒绝危险得多，所以跨分片批写带 if 直接 400；
//   - 每个分片内部的操作顺序保持，跨分片的先后顺序没有定义。
const (
	txPrefix     = "#tx|"
	txIdemPrefix = "#txidem|"
	// txIdemTTL 是客户端幂等结果保留时长：重试窗口过去后允许同一个 token 重新执行。
	txIdemTTL = 24 * 3600
	// txInternalTTL 是分片内部幂等标记的保留时长，必须远大于一次进程重启的时间。
	txInternalTTL = 30 * 24 * 3600
)

// txGroup 是协调记录里的一组操作。
//
// Shard 只用于读旧记录（0.20.0 及之前写下的那些），重放时一律按**当前**路由重算：
// 分片数改过之后，旧编号指向的分片已经不是这个 key 该去的地方了。
type txGroup struct {
	Shard int         `json:"shard,omitempty"`
	Ops   []engine.Op `json:"ops"`
}

type txRecord struct {
	ID     string    `json:"id"`
	Table  string    `json:"table"`
	Token  string    `json:"token,omitempty"`
	Groups []txGroup `json:"groups"`
	// Conds 是跨片批写的前置条件（CAS / 必须不存在）。扁平存一份、重放时按当前布局
	// 重新路由：条件的 ID 决定它落在哪片，天然是「片内原子判定」。
	// 老记录没有这个字段，Unmarshal 成 nil，行为与以前一致（无条件）。
	Conds   []engine.Cond `json:"conds,omitempty"`
	Created int64         `json:"created"`
}

func txKey(id string) string      { return txPrefix + id }
func txIdemKey(tok string) string { return txIdemPrefix + tok }

// lookupTxIdem 查询客户端幂等结果，返回 (ts, applied, 命中)。
func (s *Shards) lookupTxIdem(tok string) (uint64, int, bool) {
	if tok == "" {
		return 0, 0, false
	}
	v, err := s.engines[0].InternalGet(txIdemKey(tok))
	if err != nil || len(v) == 0 {
		return 0, 0, false
	}
	parts := strings.Split(string(v), "|")
	if len(parts) != 3 {
		return 0, 0, false
	}
	ts, err1 := strconv.ParseUint(parts[0], 10, 64)
	applied, err2 := strconv.Atoi(parts[1])
	exp, err3 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, false
	}
	if exp > 0 && exp <= time.Now().Unix() {
		return 0, 0, false
	}
	return ts, applied, true
}

func (s *Shards) putTxIdem(tok string, ts uint64, applied int) error {
	if tok == "" {
		return nil
	}
	exp := time.Now().Unix() + txIdemTTL
	val := strconv.FormatUint(ts, 10) + "|" + strconv.Itoa(applied) + "|" + strconv.FormatInt(exp, 10)
	_, err := s.engines[0].InternalPut(txIdemKey(tok), []byte(val))
	return err
}

// batchCrossShard 执行跨分片批写。调用方保证：至少涉及两个分片。
//
// 前置条件（conds）跟着一起走：每个条件的 ID 决定它落在哪片，由该片的引擎在自己的
// 事务里判定，所以「片内原子」这个前提没被破坏。跨片之间仍然不隔离——两片的判定之间
// 有窗口，这是 2PC 之外的已知边界，写进文档。
func (s *Shards) batchCrossShard(table string, groups []txGroup, conds []engine.Cond, token string) (engine.BatchResult, error) {
	// 跨片批写强制要求幂等 token：没有它，一次超时重试就会再写一遍，
	// 「客户端以为失败、其实第一次已经生效」会变成两份数据。
	// 这个约束不能靠默认值糊过去——服务端自己生成的 token 客户端根本拿不到，
	// 那就等于没有幂等。
	if token == "" {
		return engine.BatchResult{}, fmt.Errorf("%w: a batch spanning %d shards requires an idempotency token "+
			"(send it in the request; the same token must be reused on retry)", engine.ErrInvalid, len(groups))
	}
	// 写屏障：整段提交（写协调记录 → 逐片重放 → 写幂等结果 → 删协调记录）对读者不可见中间态。
	// 代价是一次跨片批写会短暂阻塞全库读；批写本来就是低频操作，这个代价换的是「读不到半个事务」。
	s.barrier.Lock()
	defer s.barrier.Unlock()
	if ts, applied, ok := s.lookupTxIdem(token); ok {
		return engine.BatchResult{Ts: ts, Applied: applied, Idempotent: true}, nil
	}
	id := txIDFromToken(token)
	// 协调记录只存 ops，不存分片号：重放时按当前分片数重新路由（见 applyTxRecord）。
	var all []engine.Op
	for _, g := range groups {
		all = append(all, g.Ops...)
	}
	// 阶段一：预提交校验。任何一片校验不过，整体一条不写，协调记录也不必留。
	if err := s.prepareCrossShard(table, all, conds); err != nil {
		return engine.BatchResult{}, fmt.Errorf("cross-shard transaction aborted in prepare phase, nothing was written: %w", err)
	}
	rec := txRecord{ID: id, Table: table, Token: token, Groups: []txGroup{{Ops: all}}, Conds: conds, Created: time.Now().Unix()}
	raw, err := json.Marshal(rec)
	if err != nil {
		return engine.BatchResult{}, err
	}
	if _, err := s.engines[0].InternalPut(txKey(id), raw); err != nil {
		return engine.BatchResult{}, err
	}

	ts, applied, err := s.applyTxRecord(rec)
	if err != nil {
		// 协调记录保留，置 pending 让常驻 pump 接手重放；这期间读被挡住。
		// 到这里绝不假装成功：调用方必须知道「有一部分已经写进去了」。
		s.setPending(1)
		return engine.BatchResult{Ts: ts, Applied: applied}, err
	}
	if err := s.putTxIdem(token, ts, applied); err != nil {
		return engine.BatchResult{Ts: ts, Applied: applied}, err
	}
	if _, err := s.engines[0].InternalDelete(txKey(id)); err != nil {
		return engine.BatchResult{Ts: ts, Applied: applied}, err
	}
	return engine.BatchResult{Ts: ts, Applied: applied}, nil
}

// prepareCrossShard 是两阶段提交的第一阶段：逐片做「只校验、不落盘」的预检查。
//
// 不写任何持久状态是刻意的：预提交通过后崩溃，等价于「这个事务没开始」，
// 没有需要回滚的东西；预提交失败更简单——直接返回，数据一条没动。
func (s *Shards) prepareCrossShard(table string, ops []engine.Op, conds []engine.Cond) error {
	if len(ops) == 0 && len(conds) == 0 {
		return nil
	}
	buckets := make(map[int][]engine.Op, len(s.engines))
	condBuckets := make(map[int][]engine.Cond, len(s.engines))
	order := make([]int, 0, len(s.engines))
	for _, op := range ops {
		i := s.shardIndex(table, op.ID)
		if _, ok := buckets[i]; !ok {
			order = append(order, i)
		}
		buckets[i] = append(buckets[i], op)
	}
	for _, c := range conds {
		i := s.shardIndex(table, c.ID)
		if _, ok := condBuckets[i]; !ok {
			order = append(order, i)
		}
		condBuckets[i] = append(condBuckets[i], c)
	}
	sort.Ints(order)
	for _, i := range order {
		if err := s.engines[i].Prepare(table, buckets[i], condBuckets[i]); err != nil {
			return fmt.Errorf("shard %d: %w", i, err)
		}
	}
	return nil
}

// applyTxRecord 重放协调记录：把记录里的 ops 按**当前**分片数重新路由后逐片执行。
//
// 为什么不能直接用记录里的片号：Reshard 会改 len(s.engines)，同一个 key 的路由结果变了。
// 按旧编号落盘，数据会写进一个新布局下不会被读到的分片——GetRecord 查不到，
// 而 pending 已经清零、/v2/ready 也是绿的，属于最难查的静默错位。
//
// 幂等 token 仍是 txid#片号：同一布局下重复重放不会重复生效；布局变了以后
// 同一个 key 会按新布局重写一遍（doc 相同，最终状态一致，只是多一个版本）。
func (s *Shards) applyTxRecord(rec txRecord) (uint64, int, error) {
	var maxTs uint64
	applied := 0
	// 先把所有组摊平：旧记录按片分过组，重放要按新布局重新分。
	var all []engine.Op
	for _, g := range rec.Groups {
		all = append(all, g.Ops...)
	}
	if len(all) == 0 && len(rec.Conds) == 0 {
		return 0, 0, nil
	}
	buckets := make(map[int][]engine.Op, len(s.engines))
	condBuckets := make(map[int][]engine.Cond, len(s.engines))
	order := make([]int, 0, len(s.engines))
	for _, op := range all {
		i := s.shardIndex(rec.Table, op.ID)
		if _, ok := buckets[i]; !ok {
			order = append(order, i)
		}
		buckets[i] = append(buckets[i], op)
	}
	for _, c := range rec.Conds {
		i := s.shardIndex(rec.Table, c.ID)
		if _, ok := condBuckets[i]; !ok {
			order = append(order, i)
		}
		condBuckets[i] = append(condBuckets[i], c)
	}
	sort.Ints(order)
	for _, i := range order {
		res, err := s.engines[i].Batch(rec.Table, buckets[i], condBuckets[i], rec.ID+"#"+strconv.Itoa(i), txInternalTTL)
		if err != nil {
			return maxTs, applied, err
		}
		applied += res.Applied
		if res.Ts > maxTs {
			maxTs = res.Ts
		}
	}
	return maxTs, applied, nil
}

// recoverTx 在 Open 时补完未提交的协调记录。
// 补不完不返回致命错误：剩下的交给常驻 pump，同时置 pending 挡住读。
func (s *Shards) recoverTx() error {
	kv, err := s.engines[0].InternalScan(txPrefix, 1000)
	if err != nil {
		s.setPending(1)
		return err
	}
	if len(kv) > 0 {
		// 先置位：后面无论成功失败，读路径在补完之前都不该看进来。
		s.setPending(int64(len(kv)))
	}
	for _, p := range kv {
		var rec txRecord
		if err := json.Unmarshal(p.Value, &rec); err != nil {
			// 记录本身坏了：删掉并跳过，别让它每次都卡在启动路径上。
			_, _ = s.engines[0].InternalDelete(p.Key)
			continue
		}
		if rec.ID == "" {
			rec.ID = strings.TrimPrefix(p.Key, txPrefix)
		}
		ts, applied, err := s.applyTxRecord(rec)
		if err != nil {
			return fmt.Errorf("recover tx %s: %w", rec.ID, err)
		}
		if err := s.putTxIdem(rec.Token, ts, applied); err != nil {
			return err
		}
		if _, err := s.engines[0].InternalDelete(p.Key); err != nil {
			return err
		}
	}
	s.setPending(0)
	return nil
}
