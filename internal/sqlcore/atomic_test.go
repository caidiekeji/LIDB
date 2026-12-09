package sqlcore

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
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
	_, err = s.Exec(`COMMIT`, nil)
	if err == nil {
		t.Fatal("跨分片事务必须失败")
	}
	if !strings.Contains(err.Error(), "shard") {
		t.Fatalf("错误信息应说明分片限制: %v", err)
	}
	for _, id := range []string{a, b} {
		if _, _, err := sh.GetRecord("st", id); err == nil {
			t.Fatalf("%s 不该被写入", id)
		}
	}
}
