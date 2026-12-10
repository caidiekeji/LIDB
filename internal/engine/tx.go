package engine

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// 事务相关的键空间（与记录键同库，不另开文件）：
//
//	x|<table>|<id>                         TTL 截止时间，8 字节大端 unix 秒
//	e|<hex16 截止>|<table>|<id>            到期索引（时间有序，清理时顺序扫、遇未到期即停）
//	o|<table>|<field>|<enc(value)>|<id>    排序索引（按表声明，默认不建）
//	#sort|<table>                          声明的排序字段，值为 JSON {"fields":[...]}
//	#idem|<token>                          幂等键 → 已提交的 ts
const (
	ttlPrefix = "x|"
	expPrefix = "e|"
	// authExpTable 是「会话 Key 到期项」的伪表名：TTL 清理器扫到它时
	// 删的是鉴权记录（#auth| / #sess|），不是普通记录。
	authExpTable = "#auth"
	sortPrefix   = "o|"
	sortMeta     = "#sort|"
	idemPrefix   = "#idem|"

	// MaxBatchOps 是单批操作上限。再大就不是「一次小额原子写」而是导入工具该干的事。
	MaxBatchOps = 1000
	// DefaultIdemTTL 是幂等键的默认保留时长：重试窗口过去之后它就该消失，否则会一直占着键空间。
	DefaultIdemTTL int64 = 24 * 3600
	// maxSortFields 限制每张表声明的排序字段数：每个字段都是一次额外的索引写放大。
	maxSortFields = 4
)

// Op 是批写里的一条操作。
type Op struct {
	ID  string          `json:"id"`
	Doc json.RawMessage `json:"doc,omitempty"`
	TTL int64           `json:"ttl,omitempty"` // 秒；<=0 表示不设/清除
	Del bool            `json:"del,omitempty"`
}

// Cond 是批写的前置条件：Ts=0 表示「必须不存在」，Ts=N 表示「当前版本必须等于 N」。
type Cond struct {
	ID string `json:"id"`
	Ts int64  `json:"ts"`
}

// BatchResult 是一次原子写的结果。
type BatchResult struct {
	Ts         uint64 `json:"ts"`
	Applied    int    `json:"applied"`
	Idempotent bool   `json:"idempotent,omitempty"`
}

// Page 是一页列表结果。More 表示「后面还有」，由引擎扫描后确认，不由调用方按条数猜。
type Page struct {
	Records []Record `json:"records"`
	More    bool     `json:"next,omitempty"`
}

func (e *Engine) now() time.Time {
	if e.clock != nil {
		return e.clock()
	}
	return time.Now()
}

func recKey(table, id string) string { return recPrefix + table + "|" + id }
func ttlKey(table, id string) string { return ttlPrefix + table + "|" + id }

func expKey(deadline int64, table, id string) string {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(deadline))
	return expPrefix + hex.EncodeToString(b[:]) + "|" + table + "|" + id
}

func idemKey(token string) string { return idemPrefix + token }

// ---------- 排序值编码 ----------

// encodeSort 把顶层标量编成「字节序即值序」的键片段。
//
//	tag 'b' + 0x00/0x01            布尔
//	tag 'n' + 8 字节有序 float64    数字（负数全取反，正数只翻符号位）
//	tag 's' + 转义串 + 0x00 0x00    字符串（0x00 → 0x00 0xFF，保证前缀序）
//
// 已知损失：整数超过 2^53 后按 float64 比较会丢精度——这是格式选择，不是实现缺陷，文档里写明。
func encodeSort(raw json.RawMessage) ([]byte, bool) {
	v := strings.TrimSpace(string(raw))
	if v == "" {
		return nil, false
	}
	switch v[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil, false
		}
		out := make([]byte, 0, len(s)+3)
		out = append(out, 's')
		for i := 0; i < len(s); i++ {
			if s[i] == 0x00 {
				out = append(out, 0x00, 0xFF)
				continue
			}
			out = append(out, s[i])
		}
		return append(out, 0x00, 0x00), true
	case 't':
		return []byte{'b', 0x01}, true
	case 'f':
		return []byte{'b', 0x00}, true
	}
	var f float64
	if json.Unmarshal(raw, &f) != nil {
		return nil, false
	}
	bits := math.Float64bits(f)
	if bits&(1<<63) != 0 {
		bits = ^bits
	} else {
		bits |= 1 << 63
	}
	out := make([]byte, 9)
	out[0] = 'n'
	binary.BigEndian.PutUint64(out[1:], bits)
	return out, true
}

// SortValue 对外暴露排序值编码：分片层做跨片归并必须用同一套编码比较，不能再写一份。
func SortValue(doc json.RawMessage, field string) ([]byte, bool) { return sortValueOf(doc, field) }

// sortValueOf 取出一条文档里可排序的字段（只取顶层标量）。
func sortValueOf(doc json.RawMessage, field string) ([]byte, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(doc, &obj) != nil {
		return nil, false
	}
	raw, ok := obj[field]
	if !ok {
		return nil, false
	}
	return encodeSort(raw)
}

func sortKey(table, field string, enc []byte, id string) string {
	return sortPrefix + table + "|" + field + "|" + string(enc) + "|" + id
}

// ---------- 声明式排序字段 ----------

// SetSortKeys 声明一张表的排序字段（最多 4 个）。声明只影响之后的写入，
// 历史数据要 ReindexTable 才会进排序索引。
func (e *Engine) SetSortKeys(table string, fields []string) error {
	if !validName(table) {
		return fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	if len(fields) > maxSortFields {
		return fmt.Errorf("%w: at most %d sort fields", ErrInvalid, maxSortFields)
	}
	seen := map[string]bool{}
	for _, f := range fields {
		if !validName(f) {
			return fmt.Errorf("%w: bad sort field %q", ErrInvalid, f)
		}
		if seen[f] {
			return fmt.Errorf("%w: duplicate sort field %q", ErrInvalid, f)
		}
		seen[f] = true
	}
	meta, err := json.Marshal(map[string][]string{"fields": fields})
	if err != nil {
		return err
	}
	if _, err := e.db.Put(sortMeta+table, meta); err != nil {
		return err
	}
	e.sortMu.Lock()
	e.sortKeys[table] = append([]string(nil), fields...)
	e.sortMu.Unlock()
	return nil
}

// SortKeys 返回一张表已声明的排序字段。
func (e *Engine) SortKeys(table string) ([]string, error) {
	if !validName(table) {
		return nil, fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	e.sortMu.RLock()
	f := e.sortKeys[table]
	e.sortMu.RUnlock()
	return append([]string(nil), f...), nil
}

func (e *Engine) loadSortKeys() error {
	kv, err := e.db.NewSnapshot().Scan(sortMeta, prefixEnd(sortMeta), 0)
	if err != nil {
		return err
	}
	for _, p := range kv {
		table := strings.TrimPrefix(p.Key, sortMeta)
		var meta struct {
			Fields []string `json:"fields"`
		}
		if json.Unmarshal(p.Value, &meta) != nil {
			continue // 元数据坏了不影响主数据，最多少一个排序索引
		}
		e.sortMu.Lock()
		e.sortKeys[table] = meta.Fields
		e.sortMu.Unlock()
	}
	return nil
}

// ---------- 记录级事务 ----------

// applyOp 在事务里执行一条记录操作：记录、字段索引、排序索引、TTL 元数据在同一个 tx 里改。
// 调用方负责校验 table/doc。
func (e *Engine) applyOp(tx *arc.Tx, table string, op Op) error {
	rk := recKey(table, op.ID)
	oldVal, _, oldErr := tx.Get(rk)
	exists := oldErr == nil
	if oldErr != nil && !errors.Is(oldErr, arc.ErrNotFound) {
		return oldErr
	}

	// 旧的 TTL 截止时间：删记录/改 TTL 时必须把旧的 e| 键一起清掉，否则清理器会去删一个活着的记录。
	var oldDeadline int64
	hasTTL := false
	if exists {
		if b, _, err := tx.Get(ttlKey(table, op.ID)); err == nil && len(b) == 8 {
			oldDeadline, hasTTL = int64(binary.BigEndian.Uint64(b)), true
		}
	}

	// 旧的索引键（字段索引 + 排序索引）先全部删掉，再按新文档重建。
	if exists {
		for _, k := range indexKeys(table, op.ID, scalarFields(oldVal)) {
			tx.Delete(k)
		}
		e.deleteSortKeys(tx, table, op.ID, oldVal)
	}

	if op.Del {
		if !exists {
			return arc.ErrNotFound
		}
		tx.Delete(rk)
		if hasTTL {
			tx.Delete(ttlKey(table, op.ID))
		}
		if oldDeadline > 0 {
			tx.Delete(expKey(oldDeadline, table, op.ID))
		}
		return nil
	}

	tx.Put(rk, op.Doc)
	for _, k := range indexKeys(table, op.ID, scalarFields(op.Doc)) {
		tx.Put(k, nil)
	}
	e.putSortKeys(tx, table, op.ID, op.Doc)

	if op.TTL > 0 {
		deadline := e.now().Unix() + op.TTL
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(deadline))
		tx.Put(ttlKey(table, op.ID), b[:])
		tx.Put(expKey(deadline, table, op.ID), nil)
		if oldDeadline > 0 && oldDeadline != deadline {
			tx.Delete(expKey(oldDeadline, table, op.ID))
		}
		return nil
	}
	// 不带 TTL 的写 = 清除过期时间（覆盖语义），否则「改一条会话记录」会把 TTL 静默搞丢。
	// 只在原本有 TTL 时才写墓碑：否则每次普通写都会多出一个 x| 墓碑，变更流和压实都被污染。
	if hasTTL {
		tx.Delete(ttlKey(table, op.ID))
	}
	if oldDeadline > 0 {
		tx.Delete(expKey(oldDeadline, table, op.ID))
	}
	return nil
}

func (e *Engine) putSortKeys(tx *arc.Tx, table, id string, doc json.RawMessage) {
	e.sortMu.RLock()
	fields := e.sortKeys[table]
	e.sortMu.RUnlock()
	for _, f := range fields {
		enc, ok := sortValueOf(doc, f)
		if !ok {
			continue
		}
		tx.Put(sortKey(table, f, enc, id), nil)
	}
}

func (e *Engine) deleteSortKeys(tx *arc.Tx, table, id string, doc json.RawMessage) {
	e.sortMu.RLock()
	fields := e.sortKeys[table]
	e.sortMu.RUnlock()
	for _, f := range fields {
		enc, ok := sortValueOf(doc, f)
		if !ok {
			continue
		}
		tx.Delete(sortKey(table, f, enc, id))
	}
}

// mutate 是批写/条件写/单写的共同实现：条件检查与全部写入落在同一个 arc.Update 里。
func (e *Engine) mutate(table string, ops []Op, conds []Cond, idem string, idemTTL int64, strict bool) (BatchResult, error) {
	return e.mutateG(table, ops, conds, idem, idemTTL, strict, true)
}

// mutateG 是 mutate 的内部形式。guarded=false 用于副本重放（ApplyChange）：
// 那是节点间的数据同步，不是客户端写，不能因为「本节点不是主」被拒——
// 否则从节点永远收不到数据，多主合并直接失效。
func (e *Engine) mutateG(table string, ops []Op, conds []Cond, idem string, idemTTL int64, strict, guarded bool) (BatchResult, error) {
	if !validName(table) {
		return BatchResult{}, fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	if len(ops) == 0 && len(conds) == 0 {
		return BatchResult{}, fmt.Errorf("%w: empty batch", ErrInvalid)
	}
	if len(ops) > MaxBatchOps {
		return BatchResult{}, fmt.Errorf("%w: batch has %d ops (max %d)", ErrInvalid, len(ops), MaxBatchOps)
	}
	for _, op := range ops {
		if !validID(op.ID) {
			return BatchResult{}, fmt.Errorf("%w: bad record id %q", ErrInvalid, op.ID)
		}
		if !op.Del {
			if len(op.Doc) == 0 || !json.Valid(op.Doc) {
				return BatchResult{}, fmt.Errorf("%w: doc of %q is not valid JSON", ErrInvalid, op.ID)
			}
		}
		if op.TTL < 0 || op.TTL > 10*365*24*3600 {
			return BatchResult{}, fmt.Errorf("%w: ttl of %q out of range", ErrInvalid, op.ID)
		}
	}

	res := BatchResult{}
	ts, err := e.db.Update(func(tx *arc.Tx) error {
		if guarded {
			if err := e.checkGuard(); err != nil {
				return err
			}
		}
		if idem != "" {
			if v, _, err := tx.Get(idemKey(idem)); err == nil {
				if n, exp, ok := parseIdem(v); ok && (exp == 0 || exp > e.now().Unix()) {
					res.Ts, res.Idempotent = n, true
					return nil // 空事务：不写任何键，Update 直接返回
				}
			}
		}
		// 前置条件：在写锁内读，读到的是「已提交的最新版本」，中间没有别的写者。
		for _, c := range conds {
			if !validID(c.ID) {
				return fmt.Errorf("%w: bad record id %q", ErrInvalid, c.ID)
			}
			actual, err := e.condActual(tx, table, c.ID)
			if err != nil {
				return err
			}
			if c.Ts < 0 { // 负数表示「必须存在」（对应 HTTP If-Match: *）
				if actual == 0 {
					return fmt.Errorf("%w: %s/%s expected to exist, actual 0", ErrConflict, table, c.ID)
				}
				continue
			}
			if actual != c.Ts {
				return fmt.Errorf("%w: %s/%s expected ts %d, actual %d", ErrConflict, table, c.ID, c.Ts, actual)
			}
		}
		for _, op := range ops {
			if err := e.applyOp(tx, table, op); err != nil {
				if errors.Is(err, arc.ErrNotFound) && !op.Del {
					return err
				}
				if errors.Is(err, arc.ErrNotFound) && !strict {
					continue // 批里的删除对不存在的 id 是幂等空操作
				}
				return err
			}
			res.Applied++
			e.stampLocalTx(tx, recKey(table, op.ID), op.Del)
		}
		if idem != "" {
			if idemTTL <= 0 {
				idemTTL = DefaultIdemTTL
			}
			exp := e.now().Unix() + idemTTL
			tx.Put(idemKey(idem), []byte(strconv.FormatUint(tx.Ts(), 10)+"|"+strconv.FormatInt(exp, 10)))
		}
		return nil
	})
	if err != nil {
		return BatchResult{}, err
	}
	if !res.Idempotent {
		res.Ts = ts
	}
	return res, nil
}

// condActual 返回一条记录对「条件写」而言的当前版本：0 表示不存在。
//
// 已过期但还没被清理的记录必须算作不存在：否则「会话过期后用同一个 id 重新建」会一直拿到 409，
// 直到清理器跑过（最长一个 -ttl-sweep 周期）。这条是读路径 TTL 语义在写路径的对齐。
func (e *Engine) condActual(tx *arc.Tx, table, id string) (int64, error) {
	_, ets, err := tx.Get(recKey(table, id))
	if errors.Is(err, arc.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	b, _, terr := tx.Get(ttlKey(table, id))
	if terr == nil && len(b) == 8 && int64(binary.BigEndian.Uint64(b)) <= e.now().Unix() {
		return 0, nil
	}
	return int64(ets), nil
}

// Batch 原子执行一批记录操作。全部成功或全部不生效；conds 不满足返回 ErrConflict。
func (e *Engine) Batch(table string, ops []Op, conds []Cond, idem string, idemTTL int64) (BatchResult, error) {
	if idem != "" && !validID(idem) {
		return BatchResult{}, fmt.Errorf("%w: bad idempotency token", ErrInvalid)
	}
	if idemTTL < 0 || idemTTL > 30*24*3600 {
		return BatchResult{}, fmt.Errorf("%w: idem_ttl out of range", ErrInvalid)
	}
	return e.mutate(table, ops, conds, idem, idemTTL, false)
}

// errPrepareAbort 是 Prepare 用来「检查完就回滚」的内部哨兵，绝不外泄。
var errPrepareAbort = errors.New("engine: prepare abort")

// Prepare 只做校验、不落盘：把整批写会拒绝的条件全部判一遍，然后把事务主动回滚。
//
// 它的存在是为了让跨分片写能有一个真正的「预提交」阶段：多分片场景下，
// 如果第一片已经落盘、第二片才发现「删除的记录不存在 / 本节点不是主 / 文档非法」，
// 那就出现了无法撤销的半提交——引擎没有 undo，一旦进了 WAL 就只能前滚。
// 预提交把这个窗口压到「只可能因为 I/O 或崩溃而失败」，而这类失败由协调记录重放兜住。
//
// 注意：校验之间不存在写，所以判过的条件在真正提交时仍可能被别人改掉（不是隔离）。
// 跨分片批写本来就不提供隔离，这一点写在接口说明里，不用 Prepare 假装解决。
func (e *Engine) Prepare(table string, ops []Op, conds []Cond) error {
	if !validName(table) {
		return fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	if len(ops) == 0 && len(conds) == 0 {
		return fmt.Errorf("%w: empty batch", ErrInvalid)
	}
	if len(ops) > MaxBatchOps {
		return fmt.Errorf("%w: batch has %d ops (max %d)", ErrInvalid, len(ops), MaxBatchOps)
	}
	for _, op := range ops {
		if !validID(op.ID) {
			return fmt.Errorf("%w: bad record id %q", ErrInvalid, op.ID)
		}
		if !op.Del && (len(op.Doc) == 0 || !json.Valid(op.Doc)) {
			return fmt.Errorf("%w: doc of %q is not valid JSON", ErrInvalid, op.ID)
		}
		if op.TTL < 0 || op.TTL > 10*365*24*3600 {
			return fmt.Errorf("%w: ttl of %q out of range", ErrInvalid, op.ID)
		}
	}
	// 同一批里重复删除同一个 id：真正提交时第二次会拿到 ErrNotFound，
	// 预提交也得按同样顺序判，否则「预提交通过、提交失败」的窗口又回来了。
	seenDel := make(map[string]bool, len(ops))
	_, err := e.db.Update(func(tx *arc.Tx) error {
		if err := e.checkGuard(); err != nil {
			return err
		}
		for _, c := range conds {
			if !validID(c.ID) {
				return fmt.Errorf("%w: bad record id %q", ErrInvalid, c.ID)
			}
			actual, err := e.condActual(tx, table, c.ID)
			if err != nil {
				return err
			}
			if c.Ts < 0 {
				if actual == 0 {
					return fmt.Errorf("%w: %s/%s expected to exist, actual 0", ErrConflict, table, c.ID)
				}
				continue
			}
			if actual != c.Ts {
				return fmt.Errorf("%w: %s/%s expected ts %d, actual %d", ErrConflict, table, c.ID, c.Ts, actual)
			}
		}
		for _, op := range ops {
			_, _, gerr := tx.Get(recKey(table, op.ID))
			exists := gerr == nil
			if gerr != nil && !errors.Is(gerr, arc.ErrNotFound) {
				return gerr
			}
			if op.Del {
				if !exists || seenDel[op.ID] {
					return fmt.Errorf("%w: delete %s/%s: record does not exist", arc.ErrNotFound, table, op.ID)
				}
				seenDel[op.ID] = true
				continue
			}
			// 预提交阶段把文档也解码一遍：类型不对的 doc（比如顶层是数组）
			// 在真正写入时才会由索引代码报错，提前一步挡住。
			var probe map[string]json.RawMessage
			if err := json.Unmarshal(op.Doc, &probe); err != nil {
				return fmt.Errorf("%w: doc of %q is not a JSON object: %v", ErrInvalid, op.ID, err)
			}
		}
		return errPrepareAbort
	})
	if errors.Is(err, errPrepareAbort) {
		return nil
	}
	return err
}

// parseIdem 解析幂等键的值：`<ts>|<expiry>`；老格式只有 ts（视为永不过期）。
func parseIdem(v []byte) (ts uint64, expiry int64, ok bool) {
	s := string(v)
	a, b, hasExp := strings.Cut(s, "|")
	n, err := strconv.ParseUint(a, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	if !hasExp {
		return n, 0, true
	}
	exp, err := strconv.ParseInt(b, 10, 64)
	if err != nil {
		return n, 0, true
	}
	return n, exp, true
}

// PutRecordEx 写入/覆盖一条记录，可选 TTL 与期望版本（CAS）。
// expect 为 nil 表示无条件；指向 0 表示「必须不存在」。
func (e *Engine) PutRecordEx(table, id string, doc json.RawMessage, ttl int64, expect *int64) (uint64, error) {
	var conds []Cond
	if expect != nil {
		conds = []Cond{{ID: id, Ts: *expect}}
	}
	res, err := e.mutate(table, []Op{{ID: id, Doc: doc, TTL: ttl}}, conds, "", 0, true)
	if err != nil {
		return 0, err
	}
	return res.Ts, nil
}

// DeleteRecordEx 删除一条记录，可选期望版本。不存在时返回 ErrNotFound（不伪装成功），
// 例外：带 expect 且 expect==0 时语义是「必须不存在」，直接返回 not found 也是一致的。
func (e *Engine) DeleteRecordEx(table, id string, expect *int64) (uint64, error) {
	var conds []Cond
	if expect != nil {
		conds = []Cond{{ID: id, Ts: *expect}}
	}
	res, err := e.mutate(table, []Op{{ID: id, Del: true}}, conds, "", 0, true)
	if err != nil {
		return 0, err
	}
	return res.Ts, nil
}

// ApplyTTL 设置/清除一条记录的过期时间（deadline 为 0 表示清除）。
// 副本重放 x| 变更时用它，保证 x| 与 e| 两个键一致，不会出现「记录过期但索引还在」。
func (e *Engine) ApplyTTL(table, id string, deadline int64) error {
	if !validName(table) || !validID(id) {
		return fmt.Errorf("%w: bad table or id", ErrInvalid)
	}
	_, err := e.db.Update(func(tx *arc.Tx) error {
		old, _, err := tx.Get(ttlKey(table, id))
		has := err == nil && len(old) == 8
		var oldDeadline int64
		if has {
			oldDeadline = int64(binary.BigEndian.Uint64(old))
		}
		if deadline <= 0 {
			if has {
				tx.Delete(ttlKey(table, id))
				tx.Delete(expKey(oldDeadline, table, id))
			}
			return nil
		}
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(deadline))
		tx.Put(ttlKey(table, id), b[:])
		tx.Put(expKey(deadline, table, id), nil)
		if has && oldDeadline != deadline {
			tx.Delete(expKey(oldDeadline, table, id))
		}
		return nil
	})
	return err
}

// ---------- 读路径：TTL 过滤 ----------

// expired 判断一条记录是否已过期。返回错误时按「不过期」处理并向上报告，宁可多给一条也不静默丢数据。
func (e *Engine) expired(table, id string) (bool, error) {
	b, err := e.db.Get(ttlKey(table, id))
	if errors.Is(err, arc.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(b) != 8 {
		return false, nil
	}
	return int64(binary.BigEndian.Uint64(b)) <= e.now().Unix(), nil
}

// expiredAt 在指定快照序号上判断 TTL：可重复读要看到「那一刻」的截止时间，
// 而不是此刻的。ttl 键本身也是版本化存储，直接按快照读即可。
func (e *Engine) expiredAt(table, id string, ts uint64) (bool, error) {
	b, err := e.db.NewSnapshotAt(ts).Get(ttlKey(table, id))
	if errors.Is(err, arc.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(b) != 8 {
		return false, nil
	}
	return int64(binary.BigEndian.Uint64(b)) <= e.now().Unix(), nil
}

// SweepExpired 物理删除一批已过期记录（记录 + 字段索引 + 排序索引 + TTL 元数据），
// 顺带清掉过期的幂等键。返回值是两者之和。
//
// 关键：删除在 Update 内复核「截止时间没变 且 已过期」之后再执行。
// 如果扫描之后这条记录被续期或改写，deadline 会变，这里就不删——否则会把活着的记录删掉。
func (e *Engine) SweepExpired(limit int) (int, error) {
	if limit <= 0 {
		limit = 256
	}
	now := e.now().Unix()
	kv, err := e.db.NewSnapshot().Scan(expPrefix, prefixEnd(expPrefix), limit)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, p := range kv {
		rest := strings.TrimPrefix(p.Key, expPrefix)
		bar, tail, ok := strings.Cut(rest, "|")
		if !ok || len(bar) != 16 {
			continue
		}
		raw, err := hex.DecodeString(bar)
		if err != nil || len(raw) != 8 {
			continue
		}
		deadline := int64(binary.BigEndian.Uint64(raw))
		if deadline > now {
			break // 时间有序：后面的都没到期
		}
		table, id, ok := strings.Cut(tail, "|")
		if !ok {
			continue
		}
		if table == authExpTable {
			// 会话 Key 到期：把鉴权记录、属主索引、两份元数据一起删掉。
			// 读路径（KeyInfo）只判过期、不写盘，清理只能落在这里。
			done, err := e.db.Update(func(tx *arc.Tx) error {
				b, _, err := tx.Get(ttlKey(authExpTable, id))
				if err != nil {
					tx.Delete(p.Key)
					return nil
				}
				if len(b) != 8 || int64(binary.BigEndian.Uint64(b)) != deadline || deadline > e.now().Unix() {
					return nil
				}
				owner := ""
				if v, _, err := tx.Get(authPrefix + id); err == nil {
					var m KeyMeta
					if json.Unmarshal(v, &m) == nil {
						owner = m.Owner
					}
					tx.Delete(authPrefix + id)
				}
				if owner != "" {
					tx.Delete(sessPrefix + owner + "|" + id)
				}
				tx.Delete(ttlKey(authExpTable, id))
				tx.Delete(p.Key)
				removed++
				return nil
			})
			if err != nil {
				return removed, err
			}
			_ = done
			continue
		}
		done, err := e.db.Update(func(tx *arc.Tx) error {
			b, _, err := tx.Get(ttlKey(table, id))
			if errors.Is(err, arc.ErrNotFound) {
				tx.Delete(p.Key) // 元数据已没了，这个到期项是残留
				return nil
			}
			if err != nil {
				return err
			}
			if len(b) != 8 || int64(binary.BigEndian.Uint64(b)) != deadline || deadline > e.now().Unix() {
				return nil // 已被续期/改写：不动
			}
			old, _, err := tx.Get(recKey(table, id))
			if err == nil {
				for _, k := range indexKeys(table, id, scalarFields(old)) {
					tx.Delete(k)
				}
				e.deleteSortKeys(tx, table, id, old)
				tx.Delete(recKey(table, id))
				removed++
			}
			tx.Delete(ttlKey(table, id))
			tx.Delete(p.Key)
			return nil
		})
		if err != nil {
			return removed, err
		}
		_ = done
	}
	// 幂等键也要过期：重试窗口过去之后它就没有保留价值。
	// 这里按前缀限量扫，避免为了一张「去重表」把整库翻一遍。
	idem, err := e.db.NewSnapshot().Scan(idemPrefix, prefixEnd(idemPrefix), 256)
	if err != nil {
		return removed, err
	}
	now = e.now().Unix()
	for _, p := range idem {
		_, exp, ok := parseIdem(p.Value)
		if !ok || exp == 0 || exp > now {
			continue
		}
		if _, err := e.db.Update(func(tx *arc.Tx) error {
			cur, _, err := tx.Get(p.Key)
			if errors.Is(err, arc.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			// 复核：扫描之后可能被同一个 token 重新写过，期限变了就不能删。
			if _, curExp, ok := parseIdem(cur); ok && curExp == exp && exp <= e.now().Unix() {
				tx.Delete(p.Key)
			}
			return nil
		}); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// sweepLoop 是后台清理循环；interval<=0 表示关闭。
func (e *Engine) sweepLoop(interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-e.stopCh:
			return
		case <-t.C:
			if _, err := e.SweepExpired(256); err != nil {
				e.sweepErr.Store(err.Error())
			}
		}
	}
}

// ---------- 读路径：分页 ----------

// idAfter 返回「严格大于 after」的起始键；id 不允许含 0x00，所以直接追加即可。
func idAfter(after string) string { return after + "\x00" }

// clampLimit 统一 limit 语义：<=0 取默认，>1000 截到 1000。
func clampLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	if limit > 1000 {
		return 1000
	}
	return limit
}

// TTLOf 返回一条记录的过期截止时间（unix 秒），0 表示没有设置。
// 运维排查与副本测试要用它；HTTP 层暂不暴露，避免把内部元数据当成契约。
func (e *Engine) TTLOf(table, id string) (int64, error) {
	if !validName(table) || !validID(id) {
		return 0, fmt.Errorf("%w: bad table or id", ErrInvalid)
	}
	b, err := e.db.Get(ttlKey(table, id))
	if errors.Is(err, arc.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if len(b) != 8 {
		return 0, nil
	}
	return int64(binary.BigEndian.Uint64(b)), nil
}

// DeleteRange 删除一段 id 前缀下的记录，返回删除条数与提交版本号。
//
// 这里按「原始键」扫描而不是 ListPage：ListPage 会过滤过期记录，而范围删除的目的
// 恰恰包括把已经过期、还没被清理器收走的数据一起清掉。
func (e *Engine) DeleteRange(table, idPrefix string, limit int) (int, uint64, error) {
	if !validName(table) {
		return 0, 0, fmt.Errorf("%w: bad table name", ErrInvalid)
	}
	limit = clampLimit(limit)
	head := recPrefix + table + "|"
	start := head + idPrefix
	end := prefixEnd(start)
	if end == "" {
		end = prefixEnd(head)
	}
	kv, err := e.db.NewSnapshot().Scan(start, end, limit)
	if err != nil {
		return 0, 0, err
	}
	if len(kv) == 0 {
		return 0, e.db.LastTs(), nil
	}
	ops := make([]Op, 0, len(kv))
	for _, p := range kv {
		ops = append(ops, Op{ID: strings.TrimPrefix(p.Key, head), Del: true})
	}
	res, err := e.mutate(table, ops, nil, "", 0, false)
	if err != nil {
		return 0, 0, err
	}
	return res.Applied, res.Ts, nil
}

// TableOp 是「带表名的一次记录写」，用于跨表原子提交。
type TableOp struct {
	Table string
	Op    Op
	// Expect 是写前必须满足的版本条件：-1 不检查，0 表示「必须不存在」，N 表示等于 N。
	// SQL 事务的写缓冲里每一行都带这个，跨表原子提交不能把它丢掉。
	Expect int64
}

// BatchMulti 用一个事务（同一提交序号、同一条 WAL 记录）写入多张表。
//
// 为什么需要它：SQL 的一个事务可能改多张表。原来的提交是「按表逐次 Batch」，
// 第 2 张表报冲突时第 1 张表已经落盘，事务只成功了一半——这是最典型的
// 「文档写着跨表不是原子的」被当成设计取舍，实际是数据损坏。
//
// 所有表共用同一个 arc 实例、同一条 WAL，所以一次 arc.Update 就能覆盖多表，
// 不需要两阶段提交（RocksDB 的跨 CF 原子写也是这个思路：共享 WAL + 单次提交）。
func (e *Engine) BatchMulti(ops []TableOp, idem string, idemTTL int64) (BatchResult, error) {
	if len(ops) == 0 {
		return BatchResult{}, fmt.Errorf("%w: empty batch", ErrInvalid)
	}
	if len(ops) > MaxBatchOps {
		return BatchResult{}, fmt.Errorf("%w: batch has %d ops (max %d)", ErrInvalid, len(ops), MaxBatchOps)
	}
	if idem != "" && !validID(idem) {
		return BatchResult{}, fmt.Errorf("%w: bad idempotency token", ErrInvalid)
	}
	res := BatchResult{}
	ts, err := e.db.Update(func(tx *arc.Tx) error {
		if err := e.checkGuard(); err != nil {
			return err
		}
		if idem != "" {
			if v, _, err := tx.Get(idemKey(idem)); err == nil {
				if n, exp, ok := parseIdem(v); ok && (exp == 0 || exp > e.now().Unix()) {
					res.Ts, res.Idempotent = n, true
					return nil
				}
			}
		}
		for _, to := range ops {
			if !validName(to.Table) {
				return fmt.Errorf("%w: bad table name %q", ErrInvalid, to.Table)
			}
			if !validID(to.Op.ID) {
				return fmt.Errorf("%w: bad record id %q", ErrInvalid, to.Op.ID)
			}
			if !to.Op.Del && (len(to.Op.Doc) == 0 || !json.Valid(to.Op.Doc)) {
				return fmt.Errorf("%w: doc of %q is not valid JSON", ErrInvalid, to.Op.ID)
			}
			if to.Expect >= 0 {
				actual, err := e.condActual(tx, to.Table, to.Op.ID)
				if err != nil {
					return err
				}
				if actual != to.Expect {
					return fmt.Errorf("%w: %s/%s expected ts %d, actual %d", ErrConflict, to.Table, to.Op.ID, to.Expect, actual)
				}
			}
			if err := e.applyOp(tx, to.Table, to.Op); err != nil {
				if errors.Is(err, arc.ErrNotFound) && to.Op.Del {
					continue // 删不存在的行是幂等空操作，与单表 Batch 一致
				}
				return err
			}
			res.Applied++
			e.stampLocalTx(tx, recKey(to.Table, to.Op.ID), to.Op.Del)
		}
		if idem != "" {
			if idemTTL <= 0 {
				idemTTL = DefaultIdemTTL
			}
			exp := e.now().Unix() + idemTTL
			tx.Put(idemKey(idem), []byte(strconv.FormatUint(tx.Ts(), 10)+"|"+strconv.FormatInt(exp, 10)))
		}
		return nil
	})
	if err != nil {
		return BatchResult{}, err
	}
	if !res.Idempotent {
		res.Ts = ts
	}
	return res, nil
}
