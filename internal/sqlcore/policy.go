package sqlcore

// 行级 / 列级权限。
//
// 落点在 Store 层，而不是在 SQL 语法树上加 WHERE：
// 执行器的每一条读（全表扫描、二级索引、JOIN 的一侧、子查询、聚合、UPDATE/DELETE 的
// 匹配阶段）最终都经过 Store；每一条写都经过 Put/Del/Batch。把策略放在这一层，
// 上面无论拼出什么语句，看到的行都只有策略允许的那部分——不需要为每种语法
// 各写一遍注入，也不会出现「JOIN 写对了、子查询忘了」的洞。
//
// 这不是「看起来拦得住」：
//   - 读：不属于自己的行按不存在返回（ErrNotFound / 不出现在扫描结果里），不泄漏存在性；
//   - 写：doc 的行键不在允许值内直接拒绝——否则 UPDATE 一次就能把行搬到别的租户下；
//   - 整表删除：策略表禁止 DeleteAll（DROP TABLE 也会被拒），只能按行删；
//   - 列：被禁止的列从读取结果里删除（SELECT 它会报「列不存在」），写入含该列一律拒绝
//     （写进去却读不回来，比拒绝更危险——那会让人以为存上了）。

import (
	"encoding/json"
	"fmt"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/policy"
)

// ErrForbidden 是策略拒绝的统一错误（转发自 policy 包，调用方只需认这一个）。
var ErrForbidden = policy.ErrForbidden

// Policy 是 policy.Policy 的别名：执行层直接用共享类型，不做二次转换。
type Policy = policy.Policy

type PolicyStore struct {
	Store
	P policy.Policy

	// 表达式规则（RowRule.Expr）的编译缓存与递归深度：编译要用执行器，
	// 由 DB.Session() 通过 setCompiler 注入（见 rowpolicy.go）。
	compile func(string) (Expr, error)
	exprs   map[string]map[string]*rowExpr
	depth   int
}

// BatchMulti 转发到底层的跨表原子提交，但**逐条过策略**。
//
// 这里是安全边界，不是性能优化点：单表写走 Put/Batch 两个已经带校验的入口，
// 跨表事务却换了一条完全不同的提交路径。原来这里直接透传，
// 于是带行策略（dept=3）或列掩码的 Key 只要把两条 INSERT 放进同一个
// BEGIN…COMMIT 就能写到策略之外——比单表写更容易，因为它绕开了校验。
// 校验必须在提交前全部做完：任何一条不满足就整笔拒绝，不能写一半。
func (p *PolicyStore) BatchMulti(ops []engine.TableOp) (uint64, int, bool, error) {
	// 先判能力、再校验：两者正交。把「策略拒绝」报成 supported=false 会让调用方
	// 误以为后端不具备跨表原子能力，从而丢掉这个 error 去走逐表兜底——那就成了
	// 「校验写了、错误被吞了」的假修复（实测：第一版正是这样，测试直接失败）。
	mt, ok := p.Store.(multiTableWriter)
	if !ok {
		return 0, 0, false, nil
	}
	for _, t := range ops {
		var doc json.RawMessage
		if !t.Op.Del {
			doc = t.Op.Doc
		}
		if err := p.CheckWrite(t.Table, t.Op.ID, doc); err != nil {
			return 0, 0, false, err
		}
	}
	return mt.BatchMulti(ops)
}

// SnapshotConsistent 同样要转发：否则「分片库拒绝 REPEATABLE READ」这条判断
// 会被策略层吃掉，变成「支持快照读」的假象。
func (p *PolicyStore) SnapshotConsistent() (consistent, supported bool) {
	if cs, ok := p.Store.(interface{ SnapshotConsistent() (bool, bool) }); ok {
		return cs.SnapshotConsistent()
	}
	return false, false
}

// NewPolicyStore 包装 store；策略为空时原样返回（不做无意义的一层调用）。
func NewPolicyStore(inner Store, p policy.Policy) Store {
	if inner == nil || p.Empty() {
		return inner
	}
	return &PolicyStore{Store: inner, P: p}
}
func (s *PolicyStore) Get(table, id string) (Row, error) {
	r, err := s.Store.Get(table, id)
	if err != nil {
		return r, err
	}
	if !s.allowRow(table, r.Doc) {
		// 按「不存在」返回：把越权读成 404，而不是 403——
		// 403 会告诉对方「这行存在，但你没权限」，那本身就是一次信息泄漏。
		return Row{}, ErrNotFound
	}
	r.Doc = s.P.Apply(table, r.Doc)
	return r, nil
}

// CheckWrite 是策略校验的唯一实现：列 → 行，doc 为 nil 表示删除（先确认这行可见）。
//
// 三个写入口（Put / Batch / BatchMulti）与 SQL 事务的写缓冲都调它。
// 复制三份的版本一定会漂移——第一份改对了、第二份忘了，就是一条绕过路径。
func (s *PolicyStore) CheckWrite(table, id string, doc json.RawMessage) error {
	if doc == nil {
		// 删除也要先确认这行对自己可见；越权行按不存在处理（不泄漏存在性）。
		_, err := s.Get(table, id)
		return err
	}
	if err := s.P.CheckWriteColumns(table, doc); err != nil {
		return err
	}
	// 行判定在这里自己做：表达式规则要执行器才判得出来（policy 包只存字符串）。
	if !s.allowRow(table, doc) {
		return fmt.Errorf("%w: row %q of %q is outside your key policy", ErrForbidden, id, table)
	}
	return nil
}

func (s *PolicyStore) Put(table, id string, doc json.RawMessage, expectTs int64) (uint64, error) {
	if err := s.CheckWrite(table, id, doc); err != nil {
		return 0, err
	}
	return s.Store.Put(table, id, doc, expectTs)
}

func (s *PolicyStore) Del(table, id string, expectTs int64) (uint64, error) {
	// 先按策略确认这行归自己，再删；直接转发会让 DELETE 按 id 打到别人的行。
	if _, err := s.Get(table, id); err != nil {
		return 0, err
	}
	return s.Store.Del(table, id, expectTs)
}

func (s *PolicyStore) ScanPage(table, after string, limit int) ([]Row, bool, error) {
	return s.paged(table, limit, func(cursor string, n int) ([]Row, bool, error) {
		return s.Store.ScanPage(table, cursor, n)
	})
}

// ScanPagePrefix / ScanPagePrefixDesc：带策略的 Key 也要能享受主键区间下推。
// 直接转发会绕过行策略，所以在 paged() 里逐行过 allowRow + 列掩码——与全表扫同一条过滤路径，
// 不会出现「同一把 Key，翻页走快路径时看到别人的行」。
func (s *PolicyStore) ScanPagePrefix(table, prefix, after string, limit int) ([]Row, bool, error) {
	st, ok := s.Store.(interface {
		ScanPagePrefix(table, prefix, after string, limit int) ([]Row, bool, error)
	})
	if !ok {
		return nil, false, errNoPrefixPath
	}
	return s.paged(table, limit, func(cursor string, n int) ([]Row, bool, error) {
		return st.ScanPagePrefix(table, prefix, cursor, n)
	})
}

// ScanPagePrefixFrom 转发含下界的区间取页，仍然逐行过行策略与列掩码。
func (s *PolicyStore) ScanPagePrefixFrom(table, prefix, start string, inclusive bool, limit int) ([]Row, bool, error) {
	st, ok := s.Store.(interface {
		ScanPagePrefixFrom(table, prefix, start string, inclusive bool, limit int) ([]Row, bool, error)
	})
	if !ok {
		return nil, false, errNoPrefixPath
	}
	return s.paged(table, limit, func(cursor string, n int) ([]Row, bool, error) {
		// 第一页直接用调用方给的下界；后续页沿用游标（严格大于）。
		if cursor == "" {
			return st.ScanPagePrefixFrom(table, prefix, start, inclusive, n)
		}
		return st.ScanPagePrefixFrom(table, prefix, cursor, false, n)
	})
}

func (s *PolicyStore) ScanPagePrefixDesc(table, prefix, before string, limit int) ([]Row, bool, error) {
	st, ok := s.Store.(DescPageStore)
	if !ok || !st.DescPageOK() {
		return nil, false, errNoDesc
	}
	return s.paged(table, limit, func(cursor string, n int) ([]Row, bool, error) {
		return st.ScanPagePrefixDesc(table, prefix, cursor, n)
	})
}

// DescPageOK 报告底层能否逆序取页（策略包装不改变这个能力）。
func (s *PolicyStore) DescPageOK() bool {
	st, ok := s.Store.(DescPageStore)
	return ok && st.DescPageOK()
}

func (s *PolicyStore) ByField(table, field string, val Value, after string, limit int) ([]Row, bool, error) {
	return s.paged(table, limit, func(cursor string, n int) ([]Row, bool, error) {
		return s.Store.ByField(table, field, val, cursor, n)
	})
}

// paged 过滤后继续翻页，直到凑满 limit 或底层没有更多：
// 只过滤一次就返回会让调用方以为「这页就这些行」，把后面的行整段漏掉。
// 每页仍按 limit 取，因为过滤比例未知（只取剩余名额会让页数爆炸）。
func (s *PolicyStore) paged(table string, limit int,
	fetch func(cursor string, n int) ([]Row, bool, error)) ([]Row, bool, error) {
	if limit <= 0 {
		return nil, false, nil
	}
	out := make([]Row, 0, limit)
	cursor := ""
	for {
		rows, hasMore, err := fetch(cursor, limit)
		if err != nil {
			return nil, false, err
		}
		for _, r := range rows {
			if !s.allowRow(table, r.Doc) {
				continue
			}
			r.Doc = s.P.Apply(table, r.Doc)
			out = append(out, r)
			if len(out) == limit {
				// 已经够了：底层可能还有，保守地说「还有更多」，让上层继续翻页。
				return out, true, nil
			}
		}
		if !hasMore || len(rows) == 0 {
			return out, false, nil
		}
		cursor = rows[len(rows)-1].ID
	}
}

func (s *PolicyStore) SetSortKeys(table string, fields []string) error {
	return s.Store.SetSortKeys(table, fields)
}

func (s *PolicyStore) Reindex(table string) (int, error) { return s.Store.Reindex(table) }

// DeleteAll 对策略表一律拒绝：整表清空没有「逐行校验」的位置，
// 放行就等于给「一把受限 Key 清空别人的数据」留了口子。
func (s *PolicyStore) DeleteAll(table string) (int, error) {
	if len(s.P.RowsFor(table)) > 0 || len(s.P.RowExprsFor(table)) > 0 {
		return 0, fmt.Errorf("%w: table %q has row policies on this key; delete rows one by one", ErrForbidden, table)
	}
	return s.Store.DeleteAll(table)
}

func (s *PolicyStore) Batch(table string, ops []WriteOp) (int, error) {
	for _, op := range ops {
		if err := s.CheckWrite(table, op.ID, op.Doc); err != nil {
			return 0, err
		}
	}
	return s.Store.Batch(table, ops)
}
