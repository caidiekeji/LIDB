package sqlcore

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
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
	failed  bool
	writes  []txWrite
	ddlDone []string // 事务里执行过的 DDL：立即生效，回滚不撤销
	saves   []savepoint
}

// write 是唯一的写入口：自动提交时直接落库，事务里先进缓冲。
func (s *Session) write(table, id string, doc json.RawMessage, expect int64) (uint64, error) {
	del := doc == nil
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
	if del {
		return s.db.store.Del(table, id, expect)
	}
	return s.db.store.Put(table, id, doc, expect)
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
	if len(s.tx.writes) == 0 {
		return nil
	}
	// 保持表出现顺序
	var order []string
	groups := map[string][]WriteOp{}
	for _, w := range s.tx.writes {
		if _, ok := groups[w.table]; !ok {
			order = append(order, w.table)
		}
		groups[w.table] = append(groups[w.table], w.op)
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
