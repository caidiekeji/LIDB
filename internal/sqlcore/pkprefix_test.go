package sqlcore

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/policy"
)

// prefixStore 给 memStore 加上「按主键前缀取一页」，模拟真实引擎的 ListPage(idPrefix)。
// 用它和不带这个能力的 memStore 跑同一批查询做对拍：快路径只能改变速度，不能改变结果。
type prefixStore struct{ *memStore }

func (p prefixStore) ScanPagePrefix(table, prefix, after string, limit int) ([]Row, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []string
	for id := range p.tbl(table) {
		if prefix != "" && !hasPrefix(id, prefix) {
			continue
		}
		if after != "" && id <= after {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return p.dsPage(table, ids, limit)
}

// ScanPagePrefixFrom 模拟引擎的 ListPageFrom(idPrefix, start, inclusive)：含下界的区间取页。
func (p prefixStore) ScanPagePrefixFrom(table, prefix, start string, inclusive bool, limit int) ([]Row, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []string
	for id := range p.tbl(table) {
		if prefix != "" && !hasPrefix(id, prefix) {
			continue
		}
		if start != "" {
			if inclusive {
				if id < start {
					continue
				}
			} else if id <= start {
				continue
			}
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return p.dsPage(table, ids, limit)
}

// ScanPagePrefixDesc 模拟引擎的 ListPageDesc(idPrefix, before)：主键逆序取一页。
func (p prefixStore) ScanPagePrefixDesc(table, prefix, before string, limit int) ([]Row, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []string
	for id := range p.tbl(table) {
		if prefix != "" && !hasPrefix(id, prefix) {
			continue
		}
		if before != "" && id >= before {
			continue
		}
		ids = append(ids, id)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	return p.dsPage(table, ids, limit)
}

// DescPageOK 模拟真实引擎（engine / shard 都有 ListPageDesc）。
func (p prefixStore) DescPageOK() bool { return true }

func (p prefixStore) dsPage(table string, ids []string, limit int) ([]Row, bool, error) {
	return p.page(table, ids, limit)
}

func hasPrefix(s, p string) bool { return len(s) >= len(p) && s[:len(p)] == p }

// seedPostTable 造一张「主键带分类前缀」的帖子表：p:<board>:<seq>。
func seedPostTable(t *testing.T, st Store) {
	t.Helper()
	db := New(st)
	s := db.Session()
	if _, err := s.Exec(`CREATE TABLE posts (id TEXT PRIMARY KEY, board TEXT, seq INT, title TEXT)`, nil); err != nil {
		t.Fatal(err)
	}
	for b := 0; b < 3; b++ {
		for i := 0; i < 40; i++ {
			id := fmt.Sprintf("p:%d:%03d", b, i)
			doc, _ := json.Marshal(map[string]any{"id": id, "board": fmt.Sprint(b), "seq": i, "title": "t"})
			if _, err := st.Put("posts", id, doc, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func runQueries(t *testing.T, st Store, queries []string) [][][]Value {
	t.Helper()
	db := New(st)
	out := make([][][]Value, 0, len(queries))
	for _, q := range queries {
		s := db.Session()
		res, err := s.Exec(q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		out = append(out, res.Rows)
	}
	return out
}

// 快路径（前缀下推）与全表扫必须给出一模一样的结果。
func TestPkPrefixListMatchesFullScan(t *testing.T) {
	base := newMemStore()
	seedPostTable(t, base)

	queries := []string{
		`SELECT id FROM posts WHERE id LIKE 'p:1:%' ORDER BY id LIMIT 10`,
		`SELECT id FROM posts WHERE id LIKE 'p:1:%' ORDER BY id LIMIT 10 OFFSET 5`,
		`SELECT id FROM posts WHERE id LIKE 'p:1:%' LIMIT 10`,
		`SELECT id FROM posts WHERE id LIKE 'p:%' ORDER BY id LIMIT 100`,
		`SELECT id FROM posts WHERE id LIKE 'p:1:%' AND id > 'p:1:010' ORDER BY id LIMIT 5`,
		`SELECT id FROM posts WHERE id > 'p:1:030' ORDER BY id LIMIT 5`,
		// 含下界：现在走 ListPageFrom(inclusive=true)，仍须与全表扫逐值相等
		`SELECT id FROM posts WHERE id >= 'p:1:035' ORDER BY id LIMIT 5`,
		`SELECT id FROM posts WHERE id >= 'p:1:000' ORDER BY id LIMIT 10 OFFSET 3`,
		`SELECT id FROM posts WHERE id >= 'p:1:010' AND id LIKE 'p:1:%' ORDER BY id LIMIT 8`,
		`SELECT id FROM posts WHERE id >= 'p:2:039' ORDER BY id LIMIT 5`,
		`SELECT id FROM posts WHERE id >= 'p:9:000' ORDER BY id LIMIT 5`,
		// 下列形状不许下推（有上界/非主键条件/降序），必须仍然正确
		`SELECT id FROM posts WHERE id >= 'p:1:035' ORDER BY id DESC LIMIT 5`,
		`SELECT id FROM posts WHERE id <= 'p:1:035' ORDER BY id LIMIT 5`,
		`SELECT id FROM posts WHERE id LIKE 'p:1:%' AND board = '1' ORDER BY id LIMIT 5`,
		`SELECT id FROM posts WHERE id LIKE 'p:1:%' ORDER BY id DESC LIMIT 5`,
		`SELECT id FROM posts WHERE id LIKE 'p:1:%' ORDER BY id DESC LIMIT 5 OFFSET 7`,
		`SELECT id, title FROM posts WHERE id LIKE 'p:2:%' ORDER BY id DESC LIMIT 3`,
		`SELECT id FROM posts WHERE id > 'p:1:030' ORDER BY id DESC LIMIT 5`,
		`SELECT id FROM posts WHERE id LIKE 'p:1:%'`,
		`SELECT count(*) FROM posts WHERE id LIKE 'p:1:%'`,
		// 无 WHERE：整表主键区间，正序/逆序都该等价（最新 N 条 / 前 N 条）
		`SELECT id FROM posts ORDER BY id LIMIT 7`,
		`SELECT id FROM posts ORDER BY id DESC LIMIT 7`,
		`SELECT id FROM posts ORDER BY id DESC LIMIT 7 OFFSET 3`,
		`SELECT id, title FROM posts ORDER BY id DESC LIMIT 100`,
	}

	fast := runQueries(t, prefixStore{base}, queries)
	slow := runQueries(t, base, queries)

	for i, q := range queries {
		if len(fast[i]) != len(slow[i]) {
			t.Fatalf("%s: fast path returned %d rows, full scan %d", q, len(fast[i]), len(slow[i]))
		}
		for r := range fast[i] {
			for c := range fast[i][r] {
				if fast[i][r][c] != slow[i][r][c] {
					t.Fatalf("%s: row %d col %d differs: fast=%v slow=%v", q, r, c, fast[i][r][c], slow[i][r][c])
				}
			}
		}
	}
}

// 前缀下推必须真的少扫行：给一个会 panic 的「扫描超量」探针做不到，
// 这里改为断言前缀查询只碰了前缀内的行（用计数 store）。
type countingStore struct {
	*prefixStore
	seen int
}

func (c *countingStore) ScanPagePrefix(table, prefix, after string, limit int) ([]Row, bool, error) {
	rows, more, err := c.prefixStore.ScanPagePrefix(table, prefix, after, limit)
	c.seen += len(rows)
	return rows, more, err
}

func TestPkPrefixListDoesNotScanWholeTable(t *testing.T) {
	base := newMemStore()
	seedPostTable(t, base)
	cs := &countingStore{prefixStore: &prefixStore{base}}

	db := New(cs)
	s := db.Session()
	res, err := s.Exec(`SELECT id FROM posts WHERE id LIKE 'p:1:%' ORDER BY id LIMIT 5`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 5 {
		t.Fatalf("want 5 rows, got %d", len(res.Rows))
	}
	// 表里 120 行，前缀内 40 行；取 5 条最多只该碰 5 行的量级
	if cs.seen > 10 {
		t.Fatalf("prefix scan touched %d rows for LIMIT 5 — the pushdown is not taking effect", cs.seen)
	}
}

// EXPLAIN 必须和真实执行一致：命中前缀下推时不能再说 Sort + SeqScan；
// 下推不成立时（含底层不支持降序扫描）必须如实退回全表扫 + 排序。
func TestExplainReflectsPkPrefixPushdown(t *testing.T) {
	newSess := func(st Store) *Session {
		s := New(st).Session()
		if _, err := s.Exec(`CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT)`, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Exec(`INSERT INTO users (id,name) VALUES ('p:1','a'),('p:2','b'),('q:1','c')`, nil); err != nil {
			t.Fatal(err)
		}
		return s
	}
	plan := func(s *Session, sql string) string {
		r, err := s.Exec(`EXPLAIN `+sql, nil)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, row := range r.Rows {
			b.WriteString(row[0].S)
			b.WriteString("\n")
		}
		return b.String()
	}

	s := newSess(prefixStore{newMemStore()})

	got := plan(s, `SELECT id FROM users WHERE id LIKE 'p:%' ORDER BY id LIMIT 1`)
	if !strings.Contains(got, "PrefixScan") {
		t.Fatalf("plan should show PrefixScan, got:\n%s", got)
	}
	if strings.Contains(got, "Sort ") || strings.Contains(got, "SeqScan") {
		t.Fatalf("plan must not claim Sort/SeqScan when pushed down, got:\n%s", got)
	}

	// 纯前缀 + 降序：走逆序扫描，仍然不排序
	got = plan(s, `SELECT id FROM users WHERE id LIKE 'p:%' ORDER BY id DESC LIMIT 1`)
	if !strings.Contains(got, "PrefixScan") || !strings.Contains(got, "逆序") {
		t.Fatalf("DESC pure prefix should push down as reverse scan, got:\n%s", got)
	}
	if strings.Contains(got, "Sort ") || strings.Contains(got, "SeqScan") {
		t.Fatalf("DESC pushdown must not claim Sort/SeqScan, got:\n%s", got)
	}

	// 降序 + 主键下界：需要双向区间，引擎逆序扫描表达不了，必须退回全表扫 + 排序
	got = plan(s, `SELECT id FROM users WHERE id > 'p:0' ORDER BY id DESC LIMIT 1`)
	if !strings.Contains(got, "SeqScan") || !strings.Contains(got, "Sort ") {
		t.Fatalf("DESC with lower bound should fall back to SeqScan+Sort, got:\n%s", got)
	}

	// 底层不支持降序扫描时不许谎报：EXPLAIN 必须和真实执行一样退回
	plain := newSess(newMemStore())
	got = plan(plain, `SELECT id FROM users ORDER BY id DESC LIMIT 1`)
	if !strings.Contains(got, "SeqScan") {
		t.Fatalf("store without desc scan must not claim pushdown, got:\n%s", got)
	}
}

// 带行策略的 Key 走主键区间下推时，绝不能看到策略外的行：
// 下推改变了「怎么取行」，不允许改变「谁能看到哪些行」。
func TestPkPrefixPushdownRespectsRowPolicy(t *testing.T) {
	base := prefixStore{newMemStore()}
	setup := New(base).Session()
	for _, q := range []string{
		`CREATE TABLE docs (id TEXT PRIMARY KEY, owner TEXT, secret TEXT)`,
		`INSERT INTO docs (id, owner, secret) VALUES ('d1','me','s1'),('d2','you','s2'),('d3','me','s3'),('d4','you','s4')`,
	} {
		if _, err := setup.Exec(q, nil); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
	}
	pol := policy.Policy{Rows: []policy.RowRule{{Table: "docs", Expr: "owner = 'me'"}}}
	s := New(NewPolicyStore(base, pol)).Session()

	// 先确认这条查询真的命中了下推（否则这个测试什么也没验证）
	plan, err := s.Exec(`EXPLAIN SELECT id FROM docs WHERE id LIKE 'd%' ORDER BY id LIMIT 10`, nil)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range plan.Rows {
		b.WriteString(r[0].S)
	}
	if !strings.Contains(b.String(), "PrefixScan") {
		t.Fatalf("expected pushdown so the policy path is really exercised, plan:\n%s", b.String())
	}

	got := idsOf(t, s, `SELECT id FROM docs WHERE id LIKE 'd%' ORDER BY id LIMIT 10`)
	want := []string{"d1", "d3"}
	if len(got) != len(want) {
		t.Fatalf("row policy bypassed by pushdown: got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("row policy bypassed by pushdown: got %v want %v", got, want)
		}
	}

	// 降序同样不能越权
	gotDesc := idsOf(t, s, `SELECT id FROM docs WHERE id LIKE 'd%' ORDER BY id DESC LIMIT 10`)
	wantDesc := []string{"d3", "d1"}
	if len(gotDesc) != len(wantDesc) {
		t.Fatalf("desc pushdown bypassed row policy: got %v want %v", gotDesc, wantDesc)
	}
	for i := range wantDesc {
		if gotDesc[i] != wantDesc[i] {
			t.Fatalf("desc pushdown bypassed row policy: got %v want %v", gotDesc, wantDesc)
		}
	}
}

// 含下界（>=）必须真的少扫行：过去这条路径退回全表扫，21 万行的表上
// `WHERE id >= ? ORDER BY id LIMIT 20` 会直接撞上 20 万行扫描上限返回 400。
func TestPkInclusiveBoundDoesNotScanWholeTable(t *testing.T) {
	base := newMemStore()
	seedPostTable(t, base)
	cs := &countingStore{prefixStore: &prefixStore{base}}

	s := New(cs).Session()
	res, err := s.Exec(`SELECT id FROM posts WHERE id >= 'p:1:030' ORDER BY id LIMIT 5`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 5 {
		t.Fatalf("want 5 rows, got %d", len(res.Rows))
	}
	if got := res.Rows[0][0].S; got != "p:1:030" {
		t.Fatalf("inclusive bound must include the bound itself, first row = %q", got)
	}
	// 命中区间内只有 10 行（030..039），取 5 条不该碰满表 120 行
	if cs.seen > 16 {
		t.Fatalf("inclusive bound touched %d rows for LIMIT 5 — pushdown not effective", cs.seen)
	}
}

// EXPLAIN 对含下界要写 >=，不能说成 >（差一条的语义，运维会据此判断分页边界）。
func TestExplainShowsInclusiveBound(t *testing.T) {
	st := prefixStore{newMemStore()}
	s := New(st).Session()
	for _, q := range []string{
		`CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT)`,
		`INSERT INTO users (id,name) VALUES ('p:1','a'),('p:2','b'),('p:3','c')`,
	} {
		if _, err := s.Exec(q, nil); err != nil {
			t.Fatal(err)
		}
	}
	r, err := s.Exec(`EXPLAIN SELECT id FROM users WHERE id >= 'p:2' ORDER BY id LIMIT 1`, nil)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, row := range r.Rows {
		b.WriteString(row[0].S)
		b.WriteString("\n")
	}
	got := b.String()
	if !strings.Contains(got, `>= "p:2"`) {
		t.Fatalf("plan should show >= bound, got:\n%s", got)
	}
	if strings.Contains(got, "SeqScan") {
		t.Fatalf("inclusive bound must not fall back to SeqScan, got:\n%s", got)
	}
}
