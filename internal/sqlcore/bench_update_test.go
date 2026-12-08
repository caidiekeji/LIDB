package sqlcore

import (
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/shard"
)

func benchExec(b *testing.B, s *Session, q string) {
	b.Helper()
	res, err := s.Exec(q, nil)
	if err != nil {
		b.Fatalf("%s: %v", q, err)
	}
	_ = res
}

func BenchmarkUpdateOneRow(b *testing.B) {
	dir := b.TempDir()
	sh, err := shard.Open(shard.Options{Dir: dir, Count: 1, Engine: engine.Options{MemtableSize: 1 << 16}})
	if err != nil {
		b.Fatal(err)
	}
	defer sh.Close()
	store := EngineStore{S: sh}
	s := New(store).Session()
	benchExec(b, s, `CREATE TABLE b1 (id TEXT PRIMARY KEY, n INT)`)
	benchExec(b, s, `INSERT INTO b1 (id,n) VALUES ('a', 0)`)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchExec(b, s, `UPDATE b1 SET n = n + 1 WHERE id = 'a'`)
	}
}

func BenchmarkInsertOneRow(b *testing.B) {
	dir := b.TempDir()
	sh, err := shard.Open(shard.Options{Dir: dir, Count: 1, Engine: engine.Options{MemtableSize: 1 << 16}})
	if err != nil {
		b.Fatal(err)
	}
	defer sh.Close()
	s := New(EngineStore{S: sh}).Session()
	benchExec(b, s, `CREATE TABLE b2 (id TEXT PRIMARY KEY, n INT)`)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchExec(b, s, `INSERT INTO b2 (id,n) VALUES ('a', 0)`)
		if _, err := s.Exec(`DELETE FROM b2 WHERE id = 'a'`, nil); err != nil {
			b.Fatal(err)
		}
	}
}
