package sqlcore

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/shard"
)

// 这组测试跑在真实引擎上（LSM + 二级索引 + 分片路由），验证 SQL 层与存储层的契约：
// 索引编码是否对得上、重启后 schema 与数据是否还在、分片模式下是否透明。
func openShards(t *testing.T, dir string, n int) *shard.Shards {
	t.Helper()
	s, err := shard.Open(shard.Options{Dir: dir, Count: n, Engine: engine.Options{MemtableSize: 1 << 16}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEngineBackedCRUD(t *testing.T) {
	dir := t.TempDir()
	sh := openShards(t, dir, 1)
	defer sh.Close()

	s := New(EngineStore{S: sh}).Session()
	mustExec(t, s, `CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT, age INT, active BOOL)`)
	mustExec(t, s, `INSERT INTO users (id,name,age,active) VALUES
		('u1','alice',30,true),('u2','bob',25,false),('u3','carol',30,true)`)

	checkRows(t, mustExec(t, s, `SELECT id FROM users WHERE age = 30 ORDER BY id`), "u1", "u3")
	checkRows(t, mustExec(t, s, `SELECT id FROM users WHERE active = true ORDER BY id`), "u1", "u3")
	checkRows(t, mustExec(t, s, `SELECT name FROM users WHERE id = 'u2'`), "bob")
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM users WHERE age = 30`), "2")

	mustExec(t, s, `UPDATE users SET age = 31 WHERE id = 'u3'`)
	checkRows(t, mustExec(t, s, `SELECT age FROM users WHERE id = 'u3'`), "31")

	mustExec(t, s, `DELETE FROM users WHERE id = 'u2'`)
	checkRows(t, mustExec(t, s, `SELECT id FROM users ORDER BY id`), "u1", "u3")

	// 按条件删除走的是全表扫
	mustExec(t, s, `DELETE FROM users WHERE age > 30`)
	checkRows(t, mustExec(t, s, `SELECT id FROM users`), "u1")

	// 事务里先改后删同一行
	mustExec(t, s, `BEGIN`)
	mustExec(t, s, `UPDATE users SET age = 99 WHERE id = 'u1'`)
	mustExec(t, s, `DELETE FROM users WHERE age > 50`)
	mustExec(t, s, `COMMIT`)
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM users`), "0")
}

// 二级索引的布尔/数字编码必须与引擎一致，否则等值查询会静默漏行。
// 这条测试专门盯 indexValue 的布尔形态（引擎存 "true"/"false"）。
func TestEngineBoolIndexMatch(t *testing.T) {
	dir := t.TempDir()
	sh := openShards(t, dir, 1)
	defer sh.Close()
	s := New(EngineStore{S: sh}).Session()
	mustExec(t, s, `CREATE TABLE flags (id TEXT PRIMARY KEY, on_ BOOL)`)
	for i, v := range []string{"true", "false", "true", "false"} {
		mustExec(t, s, fmt.Sprintf(`INSERT INTO flags (id,on_) VALUES ('f%d',%s)`, i, v))
	}
	checkRows(t, mustExec(t, s, `SELECT id FROM flags WHERE on_ = true ORDER BY id`), "f0", "f2")
	checkRows(t, mustExec(t, s, `SELECT id FROM flags WHERE on_ = false ORDER BY id`), "f1", "f3")
}

// 重启后 schema（存在引擎里的目录记录）和行数据都要在。
func TestEnginePersistenceAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	sh := openShards(t, dir, 1)
	s := New(EngineStore{S: sh}).Session()
	mustExec(t, s, `CREATE TABLE t (id TEXT PRIMARY KEY, v INT)`)
	mustExec(t, s, `INSERT INTO t (id,v) VALUES ('a',1),('b',2),('c',3)`)
	if err := sh.Close(); err != nil {
		t.Fatal(err)
	}

	sh2 := openShards(t, dir, 1)
	defer sh2.Close()
	s2 := New(EngineStore{S: sh2}).Session()
	checkRows(t, mustExec(t, s2, `SELECT id, v FROM t ORDER BY v DESC`), "c|3", "b|2", "a|1")
	checkRows(t, mustExec(t, s2, `SELECT COUNT(*) FROM t`), "3")
	// 表结构还在，可以继续写
	mustExec(t, s2, `INSERT INTO t (id,v) VALUES ('d',4)`)
	checkRows(t, mustExec(t, s2, `SELECT COUNT(*) FROM t`), "4")
}

// 分片模式下 SQL 层不该感知分片：同一个表的数据散在不同分片，查询结果必须完整。
func TestEngineSharded(t *testing.T) {
	dir := t.TempDir()
	sh := openShards(t, dir, 4)
	defer sh.Close()
	s := New(EngineStore{S: sh}).Session()
	mustExec(t, s, `CREATE TABLE big (id TEXT PRIMARY KEY, g INT)`)
	for i := 0; i < 200; i++ {
		mustExec(t, s, fmt.Sprintf(`INSERT INTO big (id,g) VALUES ('k%03d',%d)`, i, i%4))
	}
	// 200 条要散到 4 个分片，且总数、分组、排序都要对
	stats := sh.ShardStats()
	used := 0
	for _, st := range stats {
		if st.LastTs > 0 {
			used++
		}
	}
	if used < 2 {
		t.Fatalf("数据没有分散到多个分片: %+v", stats)
	}
	tabs, err := sh.Tables()
	if err != nil {
		t.Fatal(err)
	}
	var total int
	for _, tb := range tabs {
		if tb.Table == "big" {
			total = tb.Records
		}
	}
	if total != 200 {
		t.Fatalf("分片表记录数 = %d, want 200", total)
	}
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM big`), "200")
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM big WHERE g = 2`), "50")
	checkRows(t, mustExec(t, s, `SELECT id FROM big ORDER BY id DESC LIMIT 1`), "k199")
}

func TestEngineTransactionAtomic(t *testing.T) {
	dir := t.TempDir()
	sh := openShards(t, dir, 1)
	defer sh.Close()
	s := New(EngineStore{S: sh}).Session()
	mustExec(t, s, `CREATE TABLE t (id TEXT PRIMARY KEY, v INT)`)

	mustExec(t, s, `BEGIN`)
	mustExec(t, s, `INSERT INTO t (id,v) VALUES ('a',1)`)
	mustExec(t, s, `INSERT INTO t (id,v) VALUES ('b',2)`)
	mustExec(t, s, `COMMIT`)
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM t`), "2")

	// 事务里插重复主键：COMMIT 必须整批失败，不能只写进去一半
	mustExec(t, s, `BEGIN`)
	mustExec(t, s, `INSERT INTO t (id,v) VALUES ('c',3)`)
	_, err := s.Exec(`INSERT INTO t (id,v) VALUES ('a',9)`, nil)
	if err == nil || !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("expected duplicate key, got %v", err)
	}
	// 事务已失败，提交会被拒绝；这里显式回滚
	mustExec(t, s, `ROLLBACK`)
	checkRows(t, mustExec(t, s, `SELECT COUNT(*) FROM t`), "2")
	checkRows(t, mustExec(t, s, `SELECT id FROM t ORDER BY id`), "a", "b")
}

func TestEngineDropTableFreesRows(t *testing.T) {
	dir := t.TempDir()
	sh := openShards(t, dir, 2)
	defer sh.Close()
	s := New(EngineStore{S: sh}).Session()
	mustExec(t, s, `CREATE TABLE gone (id TEXT PRIMARY KEY, v INT)`)
	for i := 0; i < 30; i++ {
		mustExec(t, s, fmt.Sprintf(`INSERT INTO gone (id,v) VALUES ('k%02d',%d)`, i, i))
	}
	mustExec(t, s, `DROP TABLE gone`)
	tabs, err := sh.Tables()
	if err != nil {
		t.Fatal(err)
	}
	for _, tb := range tabs {
		if tb.Table == "gone" && tb.Records != 0 {
			t.Fatalf("DROP TABLE 后仍有 %d 条记录", tb.Records)
		}
	}
	execErr(t, s, `SELECT * FROM gone`)
}

// 并发 `UPDATE t SET n = n + 1` 不能丢更新。
//
// 这条测试盯的是写前置条件的取值：CAS 必须基于「算值所依据的那一版」（扫描时读到的 ts），
// 用「写前重读的最新版」当基准会把读值与写回之间别人已提交的那次加减静默覆盖掉——
// 症状是 SQL 报告成功 N 次、库里只涨了不到 N。
func TestConcurrentUpdateNoLostUpdate(t *testing.T) {
	dir := t.TempDir()
	store := EngineStore{S: openShards(t, dir, 1)}
	mustExec(t, New(store).Session(), `CREATE TABLE cnt (id TEXT PRIMARY KEY, n INT)`)
	mustExec(t, New(store).Session(), `INSERT INTO cnt (id,n) VALUES ('c1', 0)`)

	const workers, rounds = 16, 12
	var mu sync.Mutex
	ok, conflict := 0, 0
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := New(store).Session()
			for i := 0; i < rounds; i++ {
				_, err := s.Exec(`UPDATE cnt SET n = n + 1 WHERE id = 'c1'`, nil)
				mu.Lock()
				if err == nil {
					ok++
				} else if strings.Contains(err.Error(), "concurrent update") {
					conflict++
				} else {
					t.Errorf("unexpected error: %v", err)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	res := mustExec(t, New(store).Session(), `SELECT n FROM cnt WHERE id = 'c1'`)
	got := res.Rows[0][0].Text()
	if want := fmt.Sprint(ok); got != want {
		t.Fatalf("lost update: %d statements succeeded (conflicts %d) but n = %s", ok, conflict, got)
	}
	if ok == 0 {
		t.Fatalf("no statement succeeded, test is vacuous")
	}
}
