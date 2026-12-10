package sqlcore

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// ErrConflict 表示写入的前置版本条件不满足（乐观锁失败）。
var ErrConflict = errors.New("sqlcore: write conflict")

// WriteOp 是一次原子批写里的一条操作。ExpectTs 为 -1 表示无条件。
type WriteOp struct {
	ID       string
	Doc      json.RawMessage
	Del      bool
	ExpectTs int64
}

// txWrite 是事务缓冲里的一笔写。created 表示这行是本事务新建的——
// 提交时它的前置条件是「必须不存在」，而不是某个版本号。
type txWrite struct {
	table   string
	op      WriteOp
	created bool
}

// savepoint 记录一个保存点：名字 + 创建时的写缓冲长度。
type savepoint struct {
	name string
	mark int
}

// txState 是会话级事务状态。写入先缓冲，COMMIT 时按表分组一次性提交。
type txState struct {
	isolation string
	failed    bool
	writes    []txWrite
	ddlDone   []string // 事务里执行过的 DDL：立即生效，回滚不撤销
	saves     []savepoint
	// deferFKs：写了 DEFERRABLE INITIALLY DEFERRED 外键的表，COMMIT 前统一验一遍
	deferFKs map[string]bool
}

// beginTx 开事务。隔离级别决定读视图：
//   - read committed（默认）：每条语句读最新已提交数据；
//   - repeatable read / serializable：BEGIN 时定格一个提交序号，事务内所有读都看这个视图。
//     写冲突靠提交时的前置版本校验发现（ErrConflict）。
//   - read uncommitted：本引擎不提供脏读，明确拒绝，而不是假装支持。
func (s *Session) beginTx(level string) error {
	if level == "" {
		level = s.isolation
	}
	level, err := normalizeIsolation(level)
	if err != nil {
		return err
	}
	s.tx = &txState{isolation: level}
	s.readTs = 0
	if level == "repeatable read" || level == "serializable" {
		// 先问「这个后端能不能给出跨表一致的快照」：分片模式不能。
		// 分片下 LastTs 只是各片的最大值，把它当全局快照读了，事务里两个查询
		// 看到的是不同分片不同时刻的数据——那是最难排查的一类「读到了不该有的数据」。
		if cs, ok := s.db.store.(interface {
			SnapshotConsistent() (consistent, supported bool)
		}); ok {
			consistent, supported := cs.SnapshotConsistent()
			if supported && !consistent {
				s.tx = nil
				return fmt.Errorf("sql: isolation level %s is not supported on a sharded database: "+
					"there is no cross-shard consistent snapshot; use READ COMMITTED or a single-shard database",
					strings.ToUpper(level))
			}
		}
		ss, ok := s.db.store.(interface{ SnapshotTs() (uint64, bool) })
		if !ok {
			s.tx = nil
			return fmt.Errorf("sql: isolation level %s needs snapshot reads, which this store does not support", strings.ToUpper(level))
		}
		ts, ok := ss.SnapshotTs()
		if !ok {
			s.tx = nil
			return fmt.Errorf("sql: isolation level %s needs snapshot reads, which this store does not support", strings.ToUpper(level))
		}
		s.readTs = ts
	}
	return nil
}

// normalizeIsolation 归一化隔离级别写法。
func normalizeIsolation(level string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", "read committed", "readcommitted", "default":
		return "read committed", nil
	case "repeatable read", "repeatableread", "snapshot":
		return "repeatable read", nil
	case "serializable":
		return "serializable", nil
	case "read uncommitted":
		return "", fmt.Errorf("sql: READ UNCOMMITTED is refused: LIDB never exposes uncommitted rows; use READ COMMITTED")
	}
	return "", fmt.Errorf("sql: unknown isolation level %q", level)
}

// Isolation 返回当前事务（无事务时是会话默认）的隔离级别。
func (s *Session) Isolation() string {
	if s.tx != nil && s.tx.isolation != "" {
		return s.tx.isolation
	}
	if s.isolation == "" {
		return "read committed"
	}
	return s.isolation
}

// deferFK 记下「这张表有延迟外键待查」。
func (t *txState) deferFK(table string) {
	if t.deferFKs == nil {
		t.deferFKs = map[string]bool{}
	}
	t.deferFKs[table] = true
}

// write 是唯一的写入口：自动提交时直接落库，事务里先进缓冲。
func (s *Session) write(table, id string, doc json.RawMessage, expect int64) (uint64, error) {
	del := doc == nil
	// 事务里的写也要在「进缓冲」这一刻就过策略：只在 COMMIT 校验的话，
	// 一句越权 INSERT 会先回一条成功、到提交才失败——中间隔着任意多条语句，
	// 而调用方很可能已经把「插入成功」写进了业务日志。
	if wc, ok := s.db.store.(writeChecker); ok {
		if err := wc.CheckWrite(table, id, doc); err != nil {
			return 0, err
		}
	}
	if s.tx != nil {
		// 同一事务里对同一行的多次写取最后一次，前置条件沿用第一次
		for i := range s.tx.writes {
			w := &s.tx.writes[i]
			if w.table == table && w.op.ID == id {
				if del && w.created { // 本事务建的又删掉：整笔抵消，不必提交
					s.tx.writes = append(s.tx.writes[:i], s.tx.writes[i+1:]...)
					return 0, nil
				}
				w.op = WriteOp{ID: id, Doc: doc, Del: del, ExpectTs: w.op.ExpectTs}
				return 0, nil
			}
		}
		s.tx.writes = append(s.tx.writes, txWrite{
			table:   table,
			op:      WriteOp{ID: id, Doc: doc, Del: del, ExpectTs: expect},
			created: expect == 0,
		})
		return 0, nil
	}
	// 全文索引要按「旧值删词、新值加词」维护，所以先在写之前把旧文档读出来。
	// 只在真的建了全文索引时才多这一次读：没有 FTS 的表零成本。
	var oldDoc json.RawMessage
	hasFTS := false
	if cols, err := s.ftsColumns(table); err == nil && len(cols) > 0 {
		hasFTS = true
		if old, err := s.get(table, id); err == nil {
			oldDoc = old.Doc
		}
	}
	var ts uint64
	var err error
	if del {
		ts, err = s.db.store.Del(table, id, expect)
	} else {
		ts, err = s.db.store.Put(table, id, doc, expect)
	}
	if err != nil {
		return ts, err
	}
	if hasFTS {
		if sc, serr := s.loadSchema(table); serr == nil {
			if ferr := s.ftsSync(table, sc, id, oldDoc, doc); ferr != nil {
				// 数据写成功了、索引没跟上：这是「搜索结果少一条」而不是「数据丢一行」。
				// 报错让调用方知道需要重建索引，但不回滚已提交的数据。
				return ts, fmt.Errorf("sql: row written but fulltext index update failed (%v); rebuild with CREATE FULLTEXT INDEX to repair", ferr)
			}
		}
	}
	return ts, nil
}

// savepoint 建立一个保存点。同名保存点按 SQL 标准覆盖旧的。
func (s *Session) doSavepoint(x *SavepointStmt) (*Result, error) {
	if s.tx == nil {
		return nil, fmt.Errorf("sql: SAVEPOINT can only be used inside a transaction")
	}
	switch x.Kind {
	case "save":
		for i, sp := range s.tx.saves {
			if sp.name == x.Name {
				s.tx.saves = s.tx.saves[:i]
				break
			}
		}
		s.tx.saves = append(s.tx.saves, savepoint{name: x.Name, mark: len(s.tx.writes)})
		return &Result{Tag: "SAVEPOINT"}, nil
	case "release":
		for i := len(s.tx.saves) - 1; i >= 0; i-- {
			if s.tx.saves[i].name == x.Name {
				s.tx.saves = s.tx.saves[:i]
				return &Result{Tag: "RELEASE"}, nil
			}
		}
		return nil, fmt.Errorf("sql: savepoint %q does not exist", x.Name)
	default: // rollback to savepoint
		for i := len(s.tx.saves) - 1; i >= 0; i-- {
			if s.tx.saves[i].name != x.Name {
				continue
			}
			// 丢弃保存点之后的写缓冲；保存点本身仍然存在（PG 语义）
			s.tx.writes = s.tx.writes[:s.tx.saves[i].mark]
			s.tx.saves = s.tx.saves[:i+1]
			// 回滚到保存点后事务可以继续执行（DDL 已生效，这一点在文档里写明）
			s.tx.failed = false
			return &Result{Tag: "ROLLBACK"}, nil
		}
		return nil, fmt.Errorf("sql: savepoint %q does not exist", x.Name)
	}
}

// commit 把事务缓冲按表分组提交。每张表内部原子；跨表不是全局原子，
// 这一条差异写在文档里，不假装是两阶段提交。
func (s *Session) commit() error {
	// 延迟外键在写盘前一次性验证：此时事务内的行都能被自己看到，
	// 「先插子行、后插父行」这种顺序也能通过。
	if err := s.checkDeferredFKs(); err != nil {
		return err
	}
	if len(s.tx.writes) == 0 {
		return nil
	}
	// 事务路径也要维护全文索引：否则 BEGIN;INSERT;COMMIT 写进去的行永远搜不到。
	// 旧文档必须在提交前读——提交之后它已经被覆盖了。
	fts := s.planFTS()
	if err := s.commitWrites(); err != nil {
		return err
	}
	for _, t := range fts {
		if err := s.ftsSync(t.table, t.sc, t.id, t.old, t.new); err != nil {
			return fmt.Errorf("sql: transaction committed but fulltext index update failed (%v); rerun CREATE FULLTEXT INDEX to repair", err)
		}
	}
	return nil
}

// ftsPlan 是「提交后要补的全文索引改动」。
type ftsPlan struct {
	table, id string
	old, new  []byte
	sc        *Schema
}

// planFTS 在提交前收集受影响的全文索引改动（只收集有全文索引的表）。
func (s *Session) planFTS() []ftsPlan {
	var out []ftsPlan
	for _, w := range s.tx.writes {
		cols, err := s.ftsColumns(w.table)
		if err != nil || len(cols) == 0 {
			continue
		}
		sc, err := s.loadSchema(w.table)
		if err != nil {
			continue
		}
		// 注意不能用 s.get：它会把事务缓冲叠上来，读到的就是新值，
		// 「旧词要删掉」这件事就永远不会发生（表现为更新后旧词仍能搜到）。
		var old []byte
		if cur, err := s.db.store.Get(w.table, w.op.ID); err == nil {
			old = cur.Doc
		}
		out = append(out, ftsPlan{table: w.table, id: w.op.ID, old: old, new: w.op.Doc, sc: sc})
	}
	return out
}

// commitWrites 只负责把缓冲落到存储上。
func (s *Session) commitWrites() error {
	// 保持表出现顺序
	var order []string
	groups := map[string][]WriteOp{}
	for _, w := range s.tx.writes {
		if _, ok := groups[w.table]; !ok {
			order = append(order, w.table)
		}
		groups[w.table] = append(groups[w.table], w.op)
	}
	// 跨表事务：优先走「一次事务写多表」的原子路径。
	// 原来的实现是逐表 Batch，第 2 张表冲突时第 1 张已经落盘——半个事务。
	if len(order) > 1 {
		if mt, ok := s.db.store.(multiTableWriter); ok {
			ops := make([]engine.TableOp, 0, len(s.tx.writes))
			for _, w := range s.tx.writes {
				ops = append(ops, engine.TableOp{
					Table:  w.table,
					Op:     engine.Op{ID: w.op.ID, Doc: w.op.Doc, Del: w.op.Del},
					Expect: w.op.ExpectTs,
				})
			}
			_, _, supported, err := mt.BatchMulti(ops)
			// 先把 error 处理掉再谈能力：interfaces 里「supported=false 且 err 非空」
			// 是可以同时成立的（策略拒绝、参数非法都不代表后端不支持），
			// 先判 supported 会把这类错误直接吞掉，落到逐表兜底分支上。
			if err != nil {
				if errors.Is(err, ErrConflict) {
					return fmt.Errorf("sql: transaction conflict, retry: %v", err)
				}
				return err
			}
			if supported {
				return nil
			}
		}
		// 走到这里说明后端不具备跨表原子提交能力：只有分片库会这样，
		// 而分片库在 BEGIN 阶段就已经拒绝跨分片事务（见 isolation 校验），
		// 所以这是「理论上不可达」的兜底，绝不能静默逐表提交。
		return fmt.Errorf("sql: this store cannot commit a transaction across %d tables atomically", len(order))
	}
	for _, table := range order {
		if _, err := s.db.store.Batch(table, groups[table]); err != nil {
			if errors.Is(err, ErrConflict) {
				return fmt.Errorf("sql: transaction conflict, retry: %v", err)
			}
			return err
		}
	}
	return nil
}

// writeChecker 是「写入是否被策略允许」的可选能力（只有 PolicyStore 实现）。
// SQL 的写缓冲一进来就校验它，不必等到 COMMIT。
type writeChecker interface {
	CheckWrite(table, id string, doc json.RawMessage) error
}

// multiTableWriter 是「一次事务写多张表」的可选能力。
type multiTableWriter interface {
	BatchMulti(ops []engine.TableOp) (ts uint64, applied int, supported bool, err error)
}

// checkDeferredFKs 在 COMMIT 前验证所有「延迟外键」表。
// 代价：每张表全扫一遍（构造成本落在提交路径上），这是延迟约束必须付的账，
// 因此只有显式声明 DEFERRABLE INITIALLY DEFERRED 的表才会进这里。
func (s *Session) checkDeferredFKs() error {
	if s.tx == nil || len(s.tx.deferFKs) == 0 {
		return nil
	}
	tables := make([]string, 0, len(s.tx.deferFKs))
	for t := range s.tx.deferFKs {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	for _, table := range tables {
		sc, err := s.loadSchema(table)
		if err != nil {
			return err
		}
		rows, err := s.scanAll(table, nil, nil, false)
		if err != nil {
			return err
		}
		for _, r := range rows {
			vals := sc.typedVals(r.Doc)
			if err := s.checkFK(sc, vals, true); err != nil {
				return fmt.Errorf("%v (deferred constraint is checked at COMMIT)", err)
			}
		}
	}
	return nil
}

// get 读一行，事务里优先看自己的未提交写入。
func (s *Session) get(table, id string) (Row, error) {
	if s.tx != nil {
		for i := len(s.tx.writes) - 1; i >= 0; i-- {
			w := s.tx.writes[i]
			if w.table != table || w.op.ID != id {
				continue
			}
			if w.op.Del {
				return Row{}, ErrNotFound
			}
			return Row{ID: id, Doc: w.op.Doc}, nil
		}
	}
	if s.readTs != 0 {
		if ss, ok := s.snapStore(); ok {
			return ss.GetAt(table, id, s.readTs)
		}
	}
	return s.db.store.Get(table, id)
}

// overlay 把事务内未提交的写入叠加到一批读结果上：覆盖正文、去掉已删、补上新增。
func (s *Session) overlay(table string, rows []Row) []Row {
	if s.tx == nil {
		return rows
	}
	pending := map[string]WriteOp{}
	var added []string
	for _, w := range s.tx.writes {
		if w.table != table {
			continue
		}
		if _, ok := pending[w.op.ID]; !ok {
			added = append(added, w.op.ID)
		}
		pending[w.op.ID] = w.op
	}
	if len(pending) == 0 {
		return rows
	}
	out := make([]Row, 0, len(rows)+len(added))
	seen := map[string]bool{}
	for _, r := range rows {
		seen[r.ID] = true
		op, ok := pending[r.ID]
		if !ok {
			out = append(out, r)
			continue
		}
		if op.Del {
			continue
		}
		out = append(out, Row{ID: r.ID, Doc: op.Doc, Ts: r.Ts})
	}
	for _, id := range added {
		if seen[id] {
			continue
		}
		op := pending[id]
		if op.Del {
			continue
		}
		out = append(out, Row{ID: id, Doc: op.Doc})
	}
	// 引擎按 id 升序返回，叠加完要保持同一顺序，否则游标翻页语义会乱
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// sortSlice 是标准库排序的薄封装，避免在 eval.go 里再 import sort 一次。
func sortSlice(rows [][]Value, less func(a, b []Value) bool) {
	sort.SliceStable(rows, func(i, j int) bool { return less(rows[i], rows[j]) })
}
