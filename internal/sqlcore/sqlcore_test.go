package sqlcore

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// memStore 是测试用的内存 Store：行为对齐真实引擎里 SQL 层依赖的那部分语义
// （版本号、前置条件、按 id 升序翻页、二级索引等值命中、批写原子性）。
type memStore struct {
	mu       sync.Mutex
	data     map[string]map[string]*memRow
	ts       uint64
	sortKeys map[string][]string
	failNext bool
}

type memRow struct {
	doc json.RawMessage
	ts  uint64
}

func newMemStore() *memStore {
	return &memStore{data: map[string]map[string]*memRow{}, sortKeys: map[string][]string{}}
}

func (m *memStore) tbl(table string) map[string]*memRow {
	t, ok := m.data[table]
	if !ok {
		t = map[string]*memRow{}
		m.data[table] = t
	}
	return t
}

func (m *memStore) check(table, id string, expect int64) error {
	cur, ok := m.tbl(table)[id]
	if expect < 0 {
		return nil
	}
	if expect == 0 {
		if ok {
			return ErrConflict
		}
		return nil
	}
	if !ok || int64(cur.ts) != expect {
		return ErrConflict
	}
	return nil
}

func (m *memStore) Get(table, id string) (Row, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.tbl(table)[id]
	if !ok {
		return Row{}, ErrNotFound
	}
	return Row{ID: id, Doc: r.doc, Ts: r.ts}, nil
}

func (m *memStore) Put(table, id string, doc json.RawMessage, expect int64) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.check(table, id, expect); err != nil {
		return 0, err
	}
	m.ts++
	m.tbl(table)[id] = &memRow{doc: doc, ts: m.ts}
	return m.ts, nil
}

func (m *memStore) Del(table, id string, expect int64) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.check(table, id, expect); err != nil {
		return 0, err
	}
	if _, ok := m.tbl(table)[id]; !ok {
		return 0, ErrNotFound
	}
	delete(m.tbl(table), id)
	m.ts++
	return m.ts, nil
}

func (m *memStore) Batch(table string, ops []WriteOp) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range ops { // 先全体校验，再统一生效
		if err := m.check(table, o.ID, o.ExpectTs); err != nil {
			return 0, err
		}
	}
	n := 0
	for _, o := range ops {
		m.ts++
		if o.Del {
			delete(m.tbl(table), o.ID)
		} else {
			m.tbl(table)[o.ID] = &memRow{doc: o.Doc, ts: m.ts}
		}
		n++
	}
	return n, nil
}

// BatchMulti 模拟「一次事务写多张表」的原子语义：先全体校验，再统一生效。
func (m *memStore) BatchMulti(ops []engine.TableOp) (uint64, int, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, to := range ops {
		if err := m.check(to.Table, to.Op.ID, to.Expect); err != nil {
			return 0, 0, true, err
		}
	}
	n := 0
	for _, to := range ops {
		m.ts++
		if to.Op.Del {
			delete(m.tbl(to.Table), to.Op.ID)
		} else {
			m.tbl(to.Table)[to.Op.ID] = &memRow{doc: to.Op.Doc, ts: m.ts}
		}
		n++
	}
	return m.ts, n, true, nil
}

func (m *memStore) ScanPage(table, after string, limit int) ([]Row, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []string
	for id := range m.tbl(table) {
		if after == "" || id > after {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return m.page(table, ids, limit)
}

func (m *memStore) ByField(table, field string, val Value, after string, limit int) ([]Row, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := indexValue(val)
	var ids []string
	for id, r := range m.tbl(table) {
		raw, ok := fieldRaw(r.doc, field)
		if !ok {
			continue
		}
		if indexValue(fromJSON(raw)) != want {
			continue
		}
		if after == "" || id > after {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return m.page(table, ids, limit)
}

func (m *memStore) page(table string, ids []string, limit int) ([]Row, bool, error) {
	if limit <= 0 || limit > len(ids) {
		limit = len(ids)
	}
	out := make([]Row, 0, limit)
	for _, id := range ids[:limit] {
		r := m.tbl(table)[id]
		out = append(out, Row{ID: id, Doc: r.doc, Ts: r.ts})
	}
	return out, len(ids) > limit, nil
}

func (m *memStore) SetSortKeys(table string, fields []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sortKeys[table] = fields
	return nil
}

func (m *memStore) Reindex(table string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.tbl(table)), nil
}

func (m *memStore) DeleteAll(table string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.tbl(table))
	m.data[table] = map[string]*memRow{}
	return n, nil
}

func fieldRaw(doc json.RawMessage, field string) (json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(doc, &obj) != nil {
		return nil, false
	}
	raw, ok := obj[field]
	return raw, ok
}

// ---- 测试辅助 ----

func mustExec(t *testing.T, s *Session, sql string, args ...Value) *Result {
	t.Helper()
	r, err := s.Exec(sql, args)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return r
}

func execErr(t *testing.T, s *Session, sql string, args ...Value) error {
	t.Helper()
	_, err := s.Exec(sql, args)
	if err == nil {
		t.Fatalf("%s: expected error, got none", sql)
	}
	return err
}

func rowText(r *Result, i int) string {
	var parts []string
	for _, v := range r.Rows[i] {
		if v.IsNull() {
			parts = append(parts, "NULL")
			continue
		}
		parts = append(parts, v.Text())
	}
	return strings.Join(parts, "|")
}

func checkRows(t *testing.T, r *Result, want ...string) {
	t.Helper()
	var got []string
	for i := range r.Rows {
		got = append(got, rowText(r, i))
	}
	if strings.Join(got, ";") != strings.Join(want, ";") {
		t.Fatalf("rows = %v, want %v", got, want)
	}
}

func setup(t *testing.T) *Session {
	t.Helper()
	db := New(newMemStore())
	s := db.Session()
	mustExec(t, s, `CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT, age INT, score DOUBLE, active BOOL)`)
	return s
}

func TestCreateInsertSelect(t *testing.T) {
	s := setup(t)
	r := mustExec(t, s, `INSERT INTO users (id, name, age, score, active) VALUES
		('u1','alice',30,88.5,true), ('u2','bob',25,72.0,false), ('u3','carol',35,91.25,true)`)
	if r.Tag != "INSERT 0 3" {
		t.Fatalf("tag = %q", r.Tag)
	}
	got := mustExec(t, s, `SELECT id, name, age FROM users ORDER BY age`)
	checkRows(t, got, "u2|bob|25", "u1|alice|30", "u3|carol|35")
	if strings.Join(got.Columns, ",") != "id,name,age" {
		t.Fatalf("columns = %v", got.Columns)
	}
}

func TestSelectStarAndAlias(t *testing.T) {
	s := setup(t)
	mustExec(t, s, `INSERT INTO users VALUES ('u1','alice',30,88.5,true)`)
	r := mustExec(t, s, `SELECT * FROM users`)
	if strings.Join(r.Columns, ",") != "id,name,age,score,active" {
		t.Fatalf("columns = %v", r.Columns)
	}
	checkRows(t, r, "u1|alice|30|88.5|t")

	a := mustExec(t, s, `SELECT name AS n, age + 1 AS next FROM users`)
	if strings.Join(a.Columns, ",") != "n,next" {
		t.Fatalf("columns = %v", a.Columns)
	}
	checkRows(t, a, "alice|31")
}

func TestWhereOperators(t *testing.T) {
	s := setup(t)
	mustExec(t, s, `INSERT INTO users (id,name,age,score,active) VALUES
		('u1','alice',30,88.5,true), ('u2','bob',25,72,false), ('u3','carol',35,91,true), ('u4','dave',NULL,NULL,true)`)

	checkRows(t, mustExec(t, s, `SELECT id FROM users WHERE age > 26 ORDER BY id`), "u1", "u3")
	checkRows(t, mustExec(t, s, `SELECT id FROM users WHERE age BETWEEN 25 AND 30 ORDER BY id`), "u1", "u2")
	checkRows(t, mustExec(t, s, `SELECT id FROM users WHERE name IN ('bob','dave') ORDER BY id`), "u2", "u4")
	checkRows(t, mustExec(t, s, `SELECT id FROM users WHERE name LIKE 'a%'`), "u1")
	checkRows(t, mustExec(t, s, `SELECT id FROM users WHERE active = true ORDER BY id`), "u1", "u3", "u4")
	checkRows(t, mustExec(t, s, `SELECT id FROM users WHERE age IS NULL`), "u4")
	checkRows(t, mustExec(t, s, `SELECT id FROM users WHERE age IS NOT NULL AND age <> 30 ORDER BY id`), "u2", "u3")
	checkRows(t, mustExec(t, s, `SELECT id FROM users WHERE NOT (age < 30) ORDER BY id`), "u1", "u3")
	// NULL 参与比较恒为 UNKNOWN，不能返回任何行（与 PG 一致）
	checkRows(t, mustExec(t, s, `SELECT id FROM users WHERE age = NULL`))
}

func TestOrderLimitOffset(t *testing.T) {
	s := setup(t)
	mustExec(t, s, `INSERT INTO users (id,name,age,score,active) VALUES
		('u1','a',10,1,true),('u2','b',20,2,true),('u3','c',30,3,true),('u4','d',40,4,true)`)
	checkRows(t, mustExec(t, s, `SELECT id FROM users ORDER BY age DESC LIMIT 2`), "u4", "u3")
	checkRows(t, mustExec(t, s, `SELECT id FROM users ORDER BY age LIMIT 2 OFFSET 1`), "u2", "u3")
	checkRows(t, mustExec(t, s, `SELECT DISTINCT active FROM users`), "t")
}

func TestUpdateDelete(t *testing.T) {
	s := setup(t)
	mustExec(t, s, `INSERT INTO users (id,name,age,score,active) VALUES ('u1','alice',30,1,true),('u2','bob',25,2,false)`)
	r := mustExec(t, s, `UPDATE users SET age = age + 1, name = 'ALICE' WHERE id = 'u1'`)
	if r.Tag != "UPDATE 1" {
		t.Fatalf("tag = %q", r.Tag)
	}
	checkRows(t, mustExec(t, s, `SELECT name, age FROM users WHERE id = 'u1'`), "ALICE|31")

	r = mustExec(t, s, `DELETE FROM users WHERE age < 30`)
	if r.Tag != "DELETE 1" {
		t.Fatalf("tag = %q", r.Tag)
	}
	checkRows(t, mustExec(t, s, `SELECT id FROM users`), "u1")
	// 无 WHERE 的 DELETE 必须拒绝，避免误删全表
	execErr(t, s, `DELETE FROM users`)
}

func TestAggregates(t *testing.T) {
	s := setup(t)
	mustExec(t, s, `INSERT INTO users (id,name,age,score,active) VALUES
		('u1','alice',30,10,true),('u2','bob',20,20,true),('u3','carol',30,30,false)`)
	checkRows(t, mustExec(t, s, `SELECT COUNT(*), SUM(score), AVG(score), MIN(age), MAX(age) FROM users`),
		"3|60|20|20|30")
	checkRows(t, mustExec(t, s, `SELECT age, COUNT(*) FROM users GROUP BY age ORDER BY age`),
		"20|1", "30|2")
	checkRows(t, mustExec(t, s, `SELECT age, COUNT(*) AS n FROM users GROUP BY age ORDER BY n DESC`),
		"30|2", "20|1")
	// 空表的 COUNT 是 0，SUM/MIN 是 NULL
	empty := New(newMemStore()).Session()
	mustExec(t, empty, `CREATE TABLE t (id TEXT PRIMARY KEY, v INT)`)
	checkRows(t, mustExec(t, empty, `SELECT COUNT(*), SUM(v) FROM t`), "0|NULL")
	// 非聚合列不在 GROUP BY 里必须报错
	execErr(t, s, `SELECT name, COUNT(*) FROM users GROUP BY age`)
}

func TestConstraintsAndTypes(t *testing.T) {
	s := setup(t)
	mustExec(t, s, `INSERT INTO users (id,name,age,score,active) VALUES ('u1','a',1,1,true)`)
	err := execErr(t, s, `INSERT INTO users (id,name,age,score,active) VALUES ('u1','b',2,2,false)`)
	if !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("err = %v", err)
	}
	err = execErr(t, s, `INSERT INTO users (id,name,age,score,active) VALUES ('u2','b','abc',2,false)`)
	if !strings.Contains(err.Error(), "not an integer") {
		t.Fatalf("err = %v", err)
	}
	execErr(t, s, `INSERT INTO users (id,nope) VALUES ('u3',1)`)
	execErr(t, s, `SELECT missing FROM users`)
	execErr(t, s, `CREATE TABLE users (id TEXT PRIMARY KEY)`)
	execErr(t, s, `DROP TABLE nope`)
}

func TestParams(t *testing.T) {
	s := setup(t)
	mustExec(t, s, `INSERT INTO users (id,name,age,score,active) VALUES ($1,$2,$3,$4,$5)`,
		TextVal("u1"), TextVal("alice"), IntVal(30), FloatVal(1.5), BoolVal(true))
	checkRows(t, mustExec(t, s, `SELECT name FROM users WHERE age = $1`, IntVal(30)), "alice")
	checkRows(t, mustExec(t, s, `SELECT name FROM users WHERE age = ?`, IntVal(30)), "alice")
	execErr(t, s, `SELECT name FROM users WHERE age = $3`, IntVal(30))
}

func TestTransactionCommitRollback(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()
	mustExec(t, s, `CREATE TABLE t (id TEXT PRIMARY KEY, v INT)`)

	mustExec(t, s, `BEGIN`)
	mustExec(t, s, `INSERT INTO t (id,v) VALUES ('a',1)`)
	// 事务内自己能看到未提交的写入
	checkRows(t, mustExec(t, s, `SELECT v FROM t WHERE id = 'a'`), "1")
	// 别的事务看不到
	other := db.Session()
	checkRows(t, mustExec(t, other, `SELECT v FROM t`))
	mustExec(t, s, `COMMIT`)
	checkRows(t, mustExec(t, other, `SELECT v FROM t`), "1")

	mustExec(t, s, `BEGIN`)
	mustExec(t, s, `INSERT INTO t (id,v) VALUES ('b',2)`)
	mustExec(t, s, `ROLLBACK`)
	checkRows(t, mustExec(t, s, `SELECT id FROM t`), "a")

	// 事务里的 DDL 立即生效（与 MySQL 的隐式提交一致），ROLLBACK 不会撤销建表
	mustExec(t, s, `BEGIN`)
	mustExec(t, s, `CREATE TABLE t2 (id TEXT PRIMARY KEY)`)
	mustExec(t, s, `ROLLBACK`)
	mustExec(t, s, `INSERT INTO t2 (id) VALUES ('x')`)
	checkRows(t, mustExec(t, s, `SELECT id FROM t2`), "x")
}

func TestTransactionConflict(t *testing.T) {
	db := New(newMemStore())
	a := db.Session()
	b := db.Session()
	mustExec(t, a, `CREATE TABLE t (id TEXT PRIMARY KEY, v INT)`)
	mustExec(t, a, `INSERT INTO t (id,v) VALUES ('k',1)`)

	// 两个事务都读到 v=1，各自 +1；后提交的必须冲突而不是静默覆盖
	mustExec(t, a, `BEGIN`)
	mustExec(t, b, `BEGIN`)
	mustExec(t, a, `UPDATE t SET v = 2 WHERE id = 'k'`)
	mustExec(t, b, `UPDATE t SET v = 3 WHERE id = 'k'`)
	mustExec(t, a, `COMMIT`)
	_, err := b.Exec(`COMMIT`, nil)
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("expected conflict, got %v", err)
	}
	checkRows(t, mustExec(t, a, `SELECT v FROM t`), "2")
}

func TestAbortedTransactionRejectsWork(t *testing.T) {
	s := setup(t)
	mustExec(t, s, `BEGIN`)
	execErr(t, s, `SELECT nope FROM users`)
	// 事务已进入失败态：后续语句必须被拒绝，直到 ROLLBACK
	err := execErr(t, s, `INSERT INTO users (id) VALUES ('x')`)
	if !strings.Contains(err.Error(), "aborted") {
		t.Fatalf("err = %v", err)
	}
	if s.TxStatus() != 'E' {
		t.Fatalf("status = %c", s.TxStatus())
	}
	mustExec(t, s, `ROLLBACK`)
	if s.TxStatus() != 'I' {
		t.Fatalf("status after rollback = %c", s.TxStatus())
	}
}

func TestCreateIndexIdempotentAndComposite(t *testing.T) {
	s := setup(t)
	mustExec(t, s, `INSERT INTO users (id,name,age,score,active) VALUES ('u1','a',1,1,true)`)
	r := mustExec(t, s, `CREATE INDEX idx_age ON users (age)`)
	if !strings.Contains(r.Tag, "CREATE INDEX") {
		t.Fatalf("tag = %q", r.Tag)
	}
	// 多列（复合）索引：落地为派生字段 + 引擎单字段索引
	r = mustExec(t, s, `CREATE INDEX idx2 ON users (age, name)`)
	if !strings.Contains(r.Tag, "CREATE INDEX") {
		t.Fatalf("tag = %q", r.Tag)
	}
	execErr(t, s, `CREATE INDEX idx3 ON users (nope)`)
}

func TestUnsupportedSyntax(t *testing.T) {
	s := setup(t)
	for _, q := range []string{
		`SELECT * FROM users u JOIN other o ON u.id = o.id`,
		`SELECT pg_sleep(1) FROM users`,
		`UPDATE users SET age = 1`,
		`SELECT * FROM users WHERE age = `,
	} {
		if _, err := s.Exec(q, nil); err == nil {
			t.Fatalf("%s: expected error", q)
		}
	}
}

func TestLikeMatch(t *testing.T) {
	cases := []struct {
		s, p string
		want bool
	}{
		{"alice", "a%", true},
		{"alice", "%ice", true},
		{"alice", "a_e", false},
		{"alice", "a____", true},
		{"alice", "%", true},
		{"", "%", true},
		{"", "_", false},
		{"a%b", "a\\%b", false}, // 反斜杠不是转义符，这里明确按字面匹配
	}
	for _, c := range cases {
		if got := likeMatch(c.s, c.p); got != c.want {
			t.Fatalf("like(%q,%q) = %v, want %v", c.s, c.p, got, c.want)
		}
	}
}

func TestDropTableAndTables(t *testing.T) {
	s := setup(t)
	mustExec(t, s, `INSERT INTO users (id,name,age,score,active) VALUES ('u1','a',1,1,true)`)
	r := mustExec(t, s, `DROP TABLE users`)
	if r.Affected != 1 {
		t.Fatalf("affected = %d", r.Affected)
	}
	execErr(t, s, `SELECT * FROM users`)
	mustExec(t, s, `DROP TABLE IF EXISTS users`)
}

func TestDeleteAllPages(t *testing.T) {
	// 验证 DeleteAll 在超过一页时也能清干净
	st := newMemStore()
	db := New(st)
	s := db.Session()
	mustExec(t, s, `CREATE TABLE big (id TEXT PRIMARY KEY, v INT)`)
	for i := 0; i < 30; i++ {
		mustExec(t, s, fmt.Sprintf(`INSERT INTO big (id,v) VALUES ('k%03d',%d)`, i, i))
	}
	n, err := st.DeleteAll("big")
	if err != nil || n != 30 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM big`), "0")
}

// 事务内先 UPDATE 再 DELETE 同一行，提交时不能拿「0 版本」当前置条件。
func TestTransactionUpdateThenDelete(t *testing.T) {
	db := New(newMemStore())
	s := db.Session()
	mustExec(t, s, `CREATE TABLE t (id TEXT PRIMARY KEY, v INT)`)
	mustExec(t, s, `INSERT INTO t (id,v) VALUES ('a',1),('b',2)`)

	mustExec(t, s, `BEGIN`)
	mustExec(t, s, `UPDATE t SET v = 10 WHERE id = 'a'`)
	mustExec(t, s, `DELETE FROM t WHERE v > 5`)
	mustExec(t, s, `COMMIT`)
	checkRows(t, mustExec(t, s, `SELECT id FROM t`), "b")

	// 本事务里新建、又删掉的行，提交时不该出现「删除不存在的行」错误
	mustExec(t, s, `BEGIN`)
	mustExec(t, s, `INSERT INTO t (id,v) VALUES ('c',3)`)
	mustExec(t, s, `DELETE FROM t WHERE id = 'c'`)
	mustExec(t, s, `COMMIT`)
	checkRows(t, mustExec(t, s, `SELECT id FROM t`), "b")
}
