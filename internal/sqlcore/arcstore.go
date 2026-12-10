package sqlcore

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/engine"
)

// DocStore 是引擎与分片层都实现了的文档接口。单机模式直接传 *engine.Engine，
// 分片模式传 *shard.Shards——SQL 层不需要知道数据落在哪一片。
type DocStore interface {
	GetRecord(table, id string) (json.RawMessage, uint64, error)
	PutRecordEx(table, id string, doc json.RawMessage, ttl int64, expect *int64) (uint64, error)
	DeleteRecordEx(table, id string, expect *int64) (uint64, error)
	Batch(table string, ops []engine.Op, conds []engine.Cond, idem string, idemTTL int64) (engine.BatchResult, error)
	ListPage(table, idPrefix, after string, limit int) (engine.Page, error)
	QueryFieldPage(table, field, value, after string, limit int) (engine.Page, error)
	SetSortKeys(table string, fields []string) error
	ReindexTable(table string) (int, error)
	DeleteRange(table, idPrefix string, limit int) (int, uint64, error)
}

// ListPageDescStore 是可选能力：按主键降序取一页（「最新 N 条」列表）。
// 引擎与分片层都实现了；内存测试 store 没实现时，SQL 层退回全表排序。
type ListPageDescStore interface {
	ListPageDesc(table, idPrefix, before string, limit int) (engine.Page, error)
}

// SnapStore 是可选能力：能按历史提交序号读（可重复读 / 时间旅行）。
// 引擎与分片层都实现了它；内存测试 store 没实现时，隔离级别语法仍可用，
// 但会退回「读最新」并在 BEGIN 时明确告知不支持。
type SnapStore interface {
	SnapshotTs() uint64
	GetRecordAt(table, id string, ts uint64) (json.RawMessage, uint64, error)
	ListPageAt(table, idPrefix, after string, limit int, ts uint64) (engine.Page, error)
	QueryFieldPageAt(table, field, value, after string, limit int, ts uint64) (engine.Page, error)
}

// SnapshotTs 返回当前最新提交序号；store 不支持时 ok=false。
func (s EngineStore) SnapshotTs() (uint64, bool) {
	if ss, ok := s.S.(SnapStore); ok {
		return ss.SnapshotTs(), true
	}
	return 0, false
}

// SnapshotConsistent 报告底层能否给出跨表一致快照。
// supported=false 表示底层连快照读都没有（内存测试 store）。
func (s EngineStore) SnapshotConsistent() (consistent, supported bool) {
	c, ok := s.S.(interface{ SnapshotConsistent() bool })
	if !ok {
		return false, false
	}
	return c.SnapshotConsistent(), true
}

// GetAt 在指定快照序号上读一行。
func (s EngineStore) GetAt(table, id string, ts uint64) (Row, error) {
	ss, ok := s.S.(SnapStore)
	if !ok {
		return Row{}, errNoSnapshot
	}
	doc, _, err := ss.GetRecordAt(table, id, ts)
	if err != nil {
		return Row{}, mapErr(err)
	}
	return Row{ID: id, Doc: doc, Ts: ts}, nil
}

// ScanPageAt 在指定快照序号上翻页。
func (s EngineStore) ScanPageAt(table, after string, limit int, ts uint64) ([]Row, bool, error) {
	ss, ok := s.S.(SnapStore)
	if !ok {
		return nil, false, errNoSnapshot
	}
	p, err := ss.ListPageAt(table, "", after, limit, ts)
	if err != nil {
		return nil, false, err
	}
	return toRows(p.Records), p.More, nil
}

// ByFieldAt 在指定快照序号上走二级索引等值查询。
func (s EngineStore) ByFieldAt(table, field string, val Value, after string, limit int, ts uint64) ([]Row, bool, error) {
	ss, ok := s.S.(SnapStore)
	if !ok {
		return nil, false, errNoSnapshot
	}
	p, err := ss.QueryFieldPageAt(table, field, indexValue(val), after, limit, ts)
	if err != nil {
		return nil, false, err
	}
	return toRows(p.Records), p.More, nil
}

var errNoSnapshot = fmt.Errorf("sql: this store cannot read a historical snapshot")

// Counter 是可选能力：能直接数行数而不读文档。memStore 之类没实现的，
// 执行器自动回落全表扫（慢但结果一样）。
type Counter interface {
	Count(table string) (int64, error)
}

// FieldCounter 是可选能力：不解析文档就能数「某一列的非空行数 / 不同取值个数」。
// 引擎实现只扫记录键值、按字节匹配列名，等价于用覆盖索引做计数。
type FieldCounter interface {
	CountField(table, field string, distinct bool) (int64, error)
}

// CountField 走引擎的列计数快路径。
func (s EngineStore) CountField(table, field string, distinct bool) (int64, error) {
	if c, ok := s.S.(interface {
		CountField(table, field string, distinct bool) (int64, error)
	}); ok {
		return c.CountField(table, field, distinct)
	}
	if e, ok := s.S.(*engine.Engine); ok {
		return e.CountField(table, field, distinct)
	}
	return 0, errNoFieldCount
}

var errNoFieldCount = fmt.Errorf("sql: store does not support column counting")

// EngineStore 把引擎/分片层的文档接口适配成 SQL 执行器要的 Store。
type EngineStore struct {
	S DocStore
}

func (s EngineStore) Get(table, id string) (Row, error) {
	doc, ts, err := s.S.GetRecord(table, id)
	if err != nil {
		return Row{}, mapErr(err)
	}
	return Row{ID: id, Doc: doc, Ts: ts}, nil
}

func (s EngineStore) Put(table, id string, doc json.RawMessage, expect int64) (uint64, error) {
	var exp *int64
	if expect >= 0 {
		e := expect
		exp = &e
	}
	ts, err := s.S.PutRecordEx(table, id, doc, 0, exp)
	if err != nil {
		return 0, mapErr(err)
	}
	return ts, nil
}

func (s EngineStore) Del(table, id string, expect int64) (uint64, error) {
	var exp *int64
	if expect >= 0 {
		e := expect
		exp = &e
	}
	ts, err := s.S.DeleteRecordEx(table, id, exp)
	if err != nil {
		return 0, mapErr(err)
	}
	return ts, nil
}

// BatchMulti 原子提交跨多张表的一批写。
// 底层 DocStore 支持（单库引擎 / 单分片分片库）时返回 (ts, applied, true)；
// 不支持时 ok=false，调用方退回逐表提交并**必须**如实告知调用方不是原子的。
func (s EngineStore) BatchMulti(ops []engine.TableOp) (uint64, int, bool, error) {
	mw, ok := s.S.(interface {
		BatchMulti([]engine.TableOp, string, int64) (engine.BatchResult, error)
	})
	if !ok {
		return 0, 0, false, nil
	}
	res, err := mw.BatchMulti(ops, "", 0)
	if err != nil {
		return 0, 0, true, mapErr(err)
	}
	return res.Ts, res.Applied, true, nil
}

func (s EngineStore) Batch(table string, ops []WriteOp) (int, error) {
	eops := make([]engine.Op, 0, len(ops))
	var conds []engine.Cond
	for _, o := range ops {
		op := engine.Op{ID: o.ID, Doc: o.Doc, Del: o.Del}
		eops = append(eops, op)
		if o.ExpectTs >= 0 {
			conds = append(conds, engine.Cond{ID: o.ID, Ts: o.ExpectTs})
		}
	}
	// 跨片实现提供 BatchAutoIdem：SQL 层没有「一次请求」的语义 id，跨片批写
	// 又强制要幂等 token，不带就是 400。让它自己生成一次性 token（10 分钟窗口）。
	if ab, ok := s.S.(interface {
		BatchAutoIdem(table string, ops []engine.Op, conds []engine.Cond) (engine.BatchResult, error)
	}); ok {
		res, err := ab.BatchAutoIdem(table, eops, conds)
		if err != nil {
			return 0, mapErr(err)
		}
		return res.Applied, nil
	}
	res, err := s.S.Batch(table, eops, conds, "", 0)
	if err != nil {
		return 0, mapErr(err)
	}
	return res.Applied, nil
}

// Count 走引擎的计数快路径（不解析文档、无 TTL 时跳过逐行过期检查）。
func (s EngineStore) Count(table string) (int64, error) {
	switch src := s.S.(type) {
	case *engine.Engine:
		return src.CountRecords(table, "")
	case interface {
		CountRecords(table, idPrefix string) (int64, error)
	}:
		return src.CountRecords(table, "")
	}
	return 0, fmt.Errorf("count not supported by this store")
}

// ScanPagePrefix 从「主键以 prefix 开头」的第一条开始取一页。
//
// 引擎的 ListPage 本来就有 idPrefix 参数（REST 的游标列表一直在用），
// 但 SQL 层此前一律传空串：`WHERE id LIKE 'post:1:%' ORDER BY id LIMIT 20`
// 于是退化成「全表扫一遍再排序」。实测 12 万行 419ms，接上之后是 O(20)。
func (s EngineStore) ScanPagePrefix(table, prefix, after string, limit int) ([]Row, bool, error) {
	page, err := s.S.ListPage(table, prefix, after, limit)
	if err != nil {
		return nil, false, err
	}
	return toRows(page.Records), page.More, nil
}

// ScanPagePrefixFrom 从「主键以 prefix 开头、且不小于 start」的第一条开始取一页
// （inclusive=false 时严格大于）。对应 SQL 的 `id >= ?` / `id > ?` 加 LIMIT。
func (s EngineStore) ScanPagePrefixFrom(table, prefix, start string, inclusive bool, limit int) ([]Row, bool, error) {
	type listPageFrom interface {
		ListPageFrom(table, idPrefix, start string, inclusive bool, limit int) (engine.Page, error)
	}
	ls, ok := s.S.(listPageFrom)
	if !ok {
		return nil, false, errNoPrefixPath
	}
	page, err := ls.ListPageFrom(table, prefix, start, inclusive, limit)
	if err != nil {
		return nil, false, err
	}
	return toRows(page.Records), page.More, nil
}

// DescPageStore 是可选能力：按主键前缀逆序取一页。DescPageOK 报告底层是否真支持，
// 让 SQL 层在选择执行路径前就能判定，而不是「先用后失败」。
type DescPageStore interface {
	ScanPagePrefixDesc(table, prefix, before string, limit int) ([]Row, bool, error)
	DescPageOK() bool
}

// DescPageOK 报告底层 store 能否按主键降序取页。
func (s EngineStore) DescPageOK() bool {
	_, ok := s.S.(ListPageDescStore)
	return ok
}

// errNoPrefixPath 表示底层 store 不支持按主键前缀取页；调用方据此退回全表扫。
var errNoPrefixPath = errors.New("sql: store does not support prefix page scan")

// errNoDesc 表示底层 store 不支持按主键降序取页；调用方据此退回全表排序。
var errNoDesc = errors.New("sql: store does not support descending key scan")

// ScanPagePrefixDesc 从「主键以 prefix 开头、且小于 before」的最大一条开始逆序取一页。
// 对应「最新 N 条」这类列表：论坛新帖、笔记列表、订单列表的默认排序都是主键降序。
func (s EngineStore) ScanPagePrefixDesc(table, prefix, before string, limit int) ([]Row, bool, error) {
	ls, ok := s.S.(ListPageDescStore)
	if !ok {
		return nil, false, errNoDesc
	}
	page, err := ls.ListPageDesc(table, prefix, before, limit)
	if err != nil {
		return nil, false, err
	}
	return toRows(page.Records), page.More, nil
}

func (s EngineStore) ScanPage(table, after string, limit int) ([]Row, bool, error) {
	p, err := s.S.ListPage(table, "", after, limit)
	if err != nil {
		return nil, false, err
	}
	return toRows(p.Records), p.More, nil
}

func (s EngineStore) ByField(table, field string, val Value, after string, limit int) ([]Row, bool, error) {
	p, err := s.S.QueryFieldPage(table, field, indexValue(val), after, limit)
	if err != nil {
		return nil, false, err
	}
	return toRows(p.Records), p.More, nil
}

func (s EngineStore) SetSortKeys(table string, fields []string) error {
	return s.S.SetSortKeys(table, fields)
}

func (s EngineStore) Reindex(table string) (int, error) {
	return s.S.ReindexTable(table)
}

func (s EngineStore) DeleteAll(table string) (int, error) {
	total := 0
	for {
		n, _, err := s.S.DeleteRange(table, "", 1000)
		if err != nil {
			return total, err
		}
		total += n
		if n == 0 {
			return total, nil
		}
	}
}

func toRows(recs []engine.Record) []Row {
	out := make([]Row, 0, len(recs))
	for _, r := range recs {
		out = append(out, Row{ID: r.ID, Doc: r.Doc, Ts: r.Ts})
	}
	return out
}

// indexValue 把值转成引擎二级索引里存的字符串形态。
// 引擎对布尔存 "true"/"false"、对数字存 JSON 数字字面量，这里必须严格对上，
// 否则等值查询会静默漏行。
func indexValue(v Value) string {
	switch v.K {
	case KBool:
		if v.B {
			return "true"
		}
		return "false"
	case KFloat:
		return strconv.FormatFloat(v.F, 'g', -1, 64)
	}
	return v.Text()
}

// mapErr 把引擎错误收敛成 sqlcore 的两种：不存在 / 冲突 / 其它。
func mapErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, arc.ErrNotFound):
		return ErrNotFound
	case errors.Is(err, engine.ErrConflict):
		return ErrConflict
	}
	msg := err.Error()
	if strings.Contains(msg, "expected ts") || strings.Contains(msg, "expected to exist") {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	return err
}
