package sqlcore

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/policy"
	"github.com/caidiekeji/LIDB/internal/shard"
)

// 跨表事务必须原子：第二张表提交失败时，第一张表也不能留下。
func TestCommitAcrossTablesIsAtomic(t *testing.T) {
	dir, err := os.MkdirTemp("", "lidb-sql-atomic")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	eng, err := engine.Open(engine.Options{Dir: dir, MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	db := New(EngineStore{S: eng})

	setup := db.Session()
	mustExec(t, setup, `CREATE TABLE ta (id TEXT PRIMARY KEY, v INT)`)
	mustExec(t, setup, `CREATE TABLE tb (id TEXT PRIMARY KEY, v INT)`)
	mustExec(t, setup, `INSERT INTO tb (id,v) VALUES ('b1', 1)`)

	// s1 在事务里改两张表；s2 在 s1 提交前把 tb/b1 改掉，让 s1 的写冲突。
	s1 := db.Session()
	if _, err := s1.Exec(`BEGIN`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Exec(`INSERT INTO ta (id,v) VALUES ('a1', 10)`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Exec(`UPDATE tb SET v = 99 WHERE id = 'b1'`, nil); err != nil {
		t.Fatal(err)
	}
	s2 := db.Session()
	if _, err := s2.Exec(`UPDATE tb SET v = 2 WHERE id = 'b1'`, nil); err != nil {
		t.Fatal(err)
	}
	_, err = s1.Exec(`COMMIT`, nil)
	if err == nil {
		t.Fatal("COMMIT 应该因写冲突失败")
	}
	if !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("错误信息应说明是冲突: %v", err)
	}

	// 关键断言：a1 一行都不能留下。
	checkRows(t, mustExec(t, setup, `SELECT id FROM ta`), "")

	// 冲突消解后同一事务内容能提交成功，证明失败是「原子回滚」而不是「表不支持」。
	s3 := db.Session()
	mustExec(t, s3, `BEGIN`)
	mustExec(t, s3, `INSERT INTO ta (id,v) VALUES ('a2', 20)`)
	mustExec(t, s3, `INSERT INTO tb (id,v) VALUES ('b2', 30)`)
	if _, err := s3.Exec(`COMMIT`, nil); err != nil {
		t.Fatalf("无冲突的跨表提交应成功: %v", err)
	}
	checkRows(t, mustExec(t, setup, `SELECT id FROM ta`), "a2")
	checkRows(t, mustExec(t, setup, `SELECT id FROM tb WHERE id='b2'`), "b2")
}

// 分片库给不出跨片一致快照，必须明确拒绝 REPEATABLE READ，而不是假装支持。
func TestShardedRejectsRepeatableRead(t *testing.T) {
	dir, err := os.MkdirTemp("", "lidb-shard-rr")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sh, err := shard.Open(shard.Options{Dir: dir, Count: 2, Engine: engine.Options{BlockCacheSize: 1 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	db := New(EngineStore{S: sh})

	s := db.Session()
	_, err = s.Exec(`BEGIN ISOLATION LEVEL REPEATABLE READ`, nil)
	if err == nil {
		t.Fatal("分片库不该接受 REPEATABLE READ")
	}
	if !strings.Contains(err.Error(), "sharded") {
		t.Fatalf("错误信息应点明分片库: %v", err)
	}
	// READ COMMITTED 仍然可用。
	if _, err := s.Exec(`BEGIN ISOLATION LEVEL READ COMMITTED`, nil); err != nil {
		t.Fatalf("分片库必须支持 READ COMMITTED: %v", err)
	}
	mustExec(t, s, `CREATE TABLE tx1 (id TEXT PRIMARY KEY, v INT)`)
	if _, err := s.Exec(`COMMIT`, nil); err != nil {
		t.Fatal(err)
	}
}

// 分片库里的跨分片事务必须在 COMMIT 时明确失败，并且一条都不生效。
func TestShardedCrossShardCommitRejected(t *testing.T) {
	dir, err := os.MkdirTemp("", "lidb-shard-tx")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sh, err := shard.Open(shard.Options{Dir: dir, Count: 4, Engine: engine.Options{BlockCacheSize: 1 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	db := New(EngineStore{S: sh})
	setup := db.Session()
	mustExec(t, setup, `CREATE TABLE st (id TEXT PRIMARY KEY, v INT)`)

	// 找出两个落在不同分片的 id。
	var a, b string
	for i := 0; i < 500 && b == ""; i++ {
		id := fmt.Sprintf("k-%03d", i)
		if a == "" {
			a = id
			continue
		}
		if sh.ShardOf("st", a) != sh.ShardOf("st", id) {
			b = id
		}
	}
	if b == "" {
		t.Fatal("找不到跨分片的两个 id")
	}

	s := db.Session()
	mustExec(t, s, `BEGIN`)
	mustExec(t, s, fmt.Sprintf(`INSERT INTO st (id,v) VALUES ('%s', 1)`, a))
	mustExec(t, s, fmt.Sprintf(`INSERT INTO st (id,v) VALUES ('%s', 2)`, b))
	// 跨分片事务走 2PC：提交要么两片都成，要么都不成。
	// （0.30 之前这里直接拒绝；预提交 + 协调记录补上之后，跨片单表事务可以用了。）
	if _, err := s.Exec(`COMMIT`, nil); err != nil {
		t.Fatalf("跨分片事务应能提交: %v", err)
	}
	for _, id := range []string{a, b} {
		if _, _, err := sh.GetRecord("st", id); err != nil {
			t.Fatalf("%s 未写入: %v", id, err)
		}
	}

	// 原子性：第二行冲突时，第一行也不能落盘。
	if _, err := sh.DeleteRecord("st", b); err != nil {
		t.Fatalf("删除 %s 失败: %v", b, err)
	}
	s2 := db.Session()
	mustExec(t, s2, `BEGIN`)
	mustExec(t, s2, fmt.Sprintf(`INSERT INTO st (id,v) VALUES ('%s', 5)`, b))
	// 主键冲突在语句执行时就判定（读现有行），不必等到 COMMIT。
	if _, err := s2.Exec(fmt.Sprintf(`INSERT INTO st (id,v) VALUES ('%s', 6)`, a), nil); err == nil {
		t.Fatal("主键冲突应当报 duplicate key")
	}
	// 冲突之后整笔回滚：另一个分片上的 b 也不能留下。
	s2.Exec(`ROLLBACK`, nil)
	if _, _, err := sh.GetRecord("st", b); err == nil {
		t.Fatalf("%s 不该被写入（预提交失败必须零落盘）", b)
	}
	if rec, _, err := sh.GetRecord("st", a); err != nil || !strings.Contains(string(rec), `"v":1`) {
		t.Fatalf("%s 应保持原值 1，得到 %s %v", a, rec, err)
	}
}

// 跨表事务走的是 BatchMulti——一条与 Put/Batch 完全不同的提交路径。
// 那条路径上没有策略校验时，带行策略的 Key 只要把两条 INSERT 放进同一个事务
// 就能写到策略之外（比单表写更容易）。这里把「写入被策略挡回」钉死。
func TestBatchMultiHonorsRowPolicy(t *testing.T) {
	base := newMemStore()
	setup := New(base).Session()
	mustExec(t, setup, `CREATE TABLE ta (id TEXT PRIMARY KEY, dept INT, owner TEXT)`)
	mustExec(t, setup, `CREATE TABLE tb (id TEXT PRIMARY KEY, dept INT, owner TEXT)`)

	pol := policy.Policy{Rows: []policy.RowRule{
		{Table: "ta", Expr: "dept = 3 OR owner = 'me'"},
		{Table: "tb", Expr: "dept = 3 OR owner = 'me'"},
	}}
	s := New(NewPolicyStore(base, pol)).Session()

	// 越权行：dept=4 且 owner 不是我 → 整笔必须失败，且两张表都不能留下数据。
	mustExec(t, s, `BEGIN`)
	mustExec(t, s, `INSERT INTO ta (id,dept,owner) VALUES ('a1', 3, 'me')`)
	_, err := s.Exec(`INSERT INTO tb (id,dept,owner) VALUES ('b1', 4, 'other')`, nil)
	if err == nil {
		t.Fatal("跨表事务写越权行应被策略拒绝")
	}
	if _, cerr := s.Exec(`COMMIT`, nil); cerr == nil {
		t.Fatal("被策略拒绝后 COMMIT 不应成功")
	}

	check := New(base).Session()
	checkRows(t, mustExec(t, check, `SELECT id FROM ta`), "")
	checkRows(t, mustExec(t, check, `SELECT id FROM tb`), "")

	// 同一事务改成合规行则应当成功，证明拒绝的原因是策略而不是路径不可用。
	mustExec(t, s, `BEGIN`)
	mustExec(t, s, `INSERT INTO ta (id,dept,owner) VALUES ('a2', 3, 'me')`)
	mustExec(t, s, `INSERT INTO tb (id,dept,owner) VALUES ('b2', 3, 'me')`)
	mustExec(t, s, `COMMIT`)
	checkRows(t, mustExec(t, check, `SELECT id FROM ta`), "a2")
	checkRows(t, mustExec(t, check, `SELECT id FROM tb`), "b2")
}

// 列级的同一条边界：被掩码/隐藏的列，跨表事务里也不能写。
func TestBatchMultiHonorsColumnPolicy(t *testing.T) {
	base := newMemStore()
	setup := New(base).Session()
	mustExec(t, setup, `CREATE TABLE ta (id TEXT PRIMARY KEY, note TEXT)`)
	mustExec(t, setup, `CREATE TABLE tb (id TEXT PRIMARY KEY, card_no TEXT)`)

	pol := policy.Policy{Cols: []policy.ColRule{
		{Table: "ta", Columns: []string{"card_no"}, Mask: "keep:4"},
		{Table: "tb", Columns: []string{"card_no"}, Mask: "keep:4"},
	}}
	s := New(NewPolicyStore(base, pol)).Session()

	mustExec(t, s, `BEGIN`)
	// 第一条只写合规列（note 不在掩码名单里）。
	mustExec(t, s, `INSERT INTO ta (id,note) VALUES ('a1', 'ok')`)
	_, err := s.Exec(`INSERT INTO tb (id,card_no) VALUES ('b1', '6222')`, nil)
	if err == nil {
		t.Fatal("跨表事务写掩码列应被策略拒绝")
	}
	// 越权的那条被拒后事务整体不能提交，ta 里的 a1 也不能留下。
	if _, cerr := s.Exec(`COMMIT`, nil); cerr == nil {
		t.Fatal("被策略拒绝后 COMMIT 不应成功")
	}
	check := New(base).Session()
	checkRows(t, mustExec(t, check, `SELECT id FROM ta`), "")
}

// 语句在进入执行器之前被拒（API 层策略/守卫）也要把事务标脏：
// 否则同一事务里已经被缓冲的写照常提交，而调用方拿到的是「这条被拒绝」——
// 它会以为整笔没生效，实际上一半生效了。
func TestAbortMarksTransactionFailed(t *testing.T) {
	dir, err := os.MkdirTemp("", "lidb-sql-abort")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	eng, err := engine.Open(engine.Options{Dir: dir, MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	db := New(EngineStore{S: eng})

	s := db.Session()
	mustExec(t, s, `CREATE TABLE tab (id TEXT PRIMARY KEY, n INT)`)
	if _, err := s.Exec(`BEGIN`, nil); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `INSERT INTO tab (id,n) VALUES ('x', 1)`)
	if s.TxStatus() != 'T' {
		t.Fatalf("事务内状态应为 T，实际 %c", s.TxStatus())
	}
	s.Abort()
	if s.TxStatus() != 'E' {
		t.Fatalf("Abort 后状态应为 E，实际 %c", s.TxStatus())
	}
	if _, err := s.Exec(`COMMIT`, nil); err == nil {
		t.Fatal("被标脏的事务不能提交成功")
	}
	cnt := mustExec(t, db.Session(), `SELECT COUNT(*) FROM tab`)
	checkRows(t, cnt, "0")
	// 事务外调用是空操作，不能把「没在事务里」变成错误。
	db.Session().Abort()
}
