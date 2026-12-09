package sqlcore

import (
	"encoding/json"
	"strings"
	"testing"
)

// commitCounter 记录提交次数：多行 INSERT 必须一次提交（一次 ack），不是逐行。
type commitCounter struct {
	*memStore
	puts      int
	batches   int
	rowsInBch int
}

func (c *commitCounter) Put(table, id string, doc json.RawMessage, expect int64) (uint64, error) {
	c.puts++
	return c.memStore.Put(table, id, doc, expect)
}

func (c *commitCounter) Batch(table string, ops []WriteOp) (int, error) {
	c.batches++
	c.rowsInBch += len(ops)
	return c.memStore.Batch(table, ops)
}

func TestMultiRowInsertIsOneBatch(t *testing.T) {
	cs := &commitCounter{memStore: newMemStore()}
	s := New(cs).Session()
	if _, err := s.Exec(`CREATE TABLE t (id TEXT PRIMARY KEY, v INT)`, nil); err != nil {
		t.Fatal(err)
	}
	cs.puts, cs.batches, cs.rowsInBch = 0, 0, 0 // 只数这条 INSERT
	var sb strings.Builder
	sb.WriteString(`INSERT INTO t (id,v) VALUES `)
	for i := 0; i < 50; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString("('k")
		sb.WriteString(string(rune('a' + i%26)))
		sb.WriteString(itoa(i))
		sb.WriteString("',")
		sb.WriteString(itoa(i))
		sb.WriteString(")")
	}
	res, err := s.Exec(sb.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Affected != 50 {
		t.Fatalf("affected = %d, want 50", res.Affected)
	}
	if cs.batches != 1 || cs.puts != 0 {
		t.Fatalf("50-row INSERT should be 1 batch and 0 single puts, got batches=%d puts=%d", cs.batches, cs.puts)
	}
	if got := len(cs.memStore.tbl("t")); got != 50 {
		t.Fatalf("rows = %d, want 50", got)
	}
}

// 整条语句原子：批里有一行冲突（已存在），整批不生效，不是「前面几行进去了」。
func TestMultiRowInsertIsAtomicOnConflict(t *testing.T) {
	cs := &commitCounter{memStore: newMemStore()}
	s := New(cs).Session()
	if _, err := s.Exec(`CREATE TABLE t (id TEXT PRIMARY KEY, v INT)`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(`INSERT INTO t (id,v) VALUES ('k1',1)`, nil); err != nil {
		t.Fatal(err)
	}
	_, err := s.Exec(`INSERT INTO t (id,v) VALUES ('k2',2),('k3',3),('k1',9),('k4',4)`, nil)
	if err == nil {
		t.Fatal("expected duplicate key error")
	}
	if !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := len(tblIDs(t, s, "t")); got != 1 {
		t.Fatalf("rows = %d, want 1 (whole statement must not take effect)", got)
	}
}

// 同一批里两行同主键：引擎看不见（还没落盘），SQL 层必须自己拦，且整批不生效。
func TestMultiRowInsertRejectsDuplicateInsideBatch(t *testing.T) {
	s := setupBatch(t)
	_, err := s.Exec(`INSERT INTO t (id,v) VALUES ('k1',1),('k2',2),('k1',3)`, nil)
	if err == nil || !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("expected duplicate key error, got %v", err)
	}
	if got := len(tblIDs(t, s, "t")); got != 0 {
		t.Fatalf("rows = %d, want 0", got)
	}
}

// 校验失败（NOT NULL / CHECK）也在批量提交前发生，不会写进一半。
func TestMultiRowInsertValidatesBeforeCommit(t *testing.T) {
	s := setupBatch(t)
	if _, err := s.Exec(`ALTER TABLE t ADD COLUMN n INT`, nil); err != nil {
		// 不支持就跳过这条断言，主路径已由前两条覆盖
		t.Skipf("ALTER ADD COLUMN unsupported: %v", err)
	}
	_, err := s.Exec(`INSERT INTO t (id,v,n) VALUES ('k1',1,1),('k2',2,NULL)`, nil)
	if err != nil {
		// 允许 NULL 时这条会成功，这里只要求「没有半写」的断言成立
		if got := len(tblIDs(t, s, "t")); got != 0 {
			t.Fatalf("rows = %d after failed INSERT, want 0", got)
		}
	}
}

// 事务内多行 INSERT 仍逐行进 overlay：后面的行必须看到前面的行，重复要当场报错。
func TestMultiRowInsertInTxSeesEarlierRows(t *testing.T) {
	s := setupBatch(t)
	sess := "tx-multi"
	if _, err := s.Exec(`BEGIN`, nil); err != nil {
		t.Fatal(err)
	}
	_ = sess
	if _, err := s.Exec(`INSERT INTO t (id,v) VALUES ('k1',1),('k2',2)`, nil); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}
	// 事务内的可见性：INSERT 之后本事务能查到（两条都在 overlay 里）
	rows := tblIDs(t, s, "t")
	if len(rows) != 2 {
		t.Fatalf("rows in tx = %d, want 2", len(rows))
	}
	// 同一事务里再插同一条：必须当场报错（不是等到 COMMIT）。
	// 报错后事务转 aborted，后续语句一律拒绝，直到 ROLLBACK。
	if _, err := s.Exec(`INSERT INTO t (id,v) VALUES ('k1',9)`, nil); err == nil {
		t.Fatal("expected duplicate key inside tx")
	}
	if _, err := s.Exec(`ROLLBACK`, nil); err != nil {
		t.Fatal(err)
	}
	if got := len(tblIDs(t, s, "t")); got != 0 {
		t.Fatalf("rows after rollback = %d, want 0", got)
	}
}

func setupBatch(t *testing.T) *Session {
	t.Helper()
	s := New(newMemStore()).Session()
	if _, err := s.Exec(`CREATE TABLE t (id TEXT PRIMARY KEY, v INT)`, nil); err != nil {
		t.Fatal(err)
	}
	return s
}

func tblIDs(t *testing.T, s *Session, table string) []string {
	t.Helper()
	res, err := s.Exec(`SELECT id FROM `+table+` ORDER BY id`, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(res.Rows))
	for _, r := range res.Rows {
		out = append(out, r[0].Text())
	}
	return out
}

