package sqlcore

import (
	"fmt"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// 用真实 LSM 引擎跑 MATCH：内存 store 的分页是「全量排序」，profiling 会跑偏。
func benchMatchEngine(b *testing.B, query string) {
	e, err := engine.Open(engine.Options{Dir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	s := New(EngineStore{S: e}).Session()
	if _, err := s.Exec(`CREATE TABLE t (id TEXT PRIMARY KEY, body TEXT)`, nil); err != nil {
		b.Fatal(err)
	}
	const n = 50000
	words := []string{"手机", "华为", "小米", "苹果", "充电器", "耳机"}
	for base := 0; base < n; base += 1000 {
		q := "INSERT INTO t (id,body) VALUES "
		for i := base; i < base+1000 && i < n; i++ {
			if i > base {
				q += ","
			}
			q += fmt.Sprintf("('f%06d','%s 原装 正品 %d')", i, words[i%len(words)], i)
		}
		if _, err := s.Exec(q, nil); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := s.Exec(`CREATE FULLTEXT INDEX ON t (body)`, nil); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.Exec(query, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEngineMatchMiss(b *testing.B) {
	benchMatchEngine(b, `SELECT id FROM t WHERE MATCH(body) AGAINST('不存在xyz') LIMIT 3`)
}

func BenchmarkEngineMatchHit(b *testing.B) {
	benchMatchEngine(b, `SELECT id FROM t WHERE MATCH(body) AGAINST('手机') LIMIT 3`)
}
