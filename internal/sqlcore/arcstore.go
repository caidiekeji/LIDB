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

// Counter 是可选能力：能直接数行数而不读文档。memStore 之类没实现的，
// 执行器自动回落全表扫（慢但结果一样）。
type Counter interface {
	Count(table string) (int64, error)
}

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
