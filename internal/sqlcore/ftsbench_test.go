package sqlcore

import (
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
)

func buildFTSDB(b *testing.B, rows int) *Session {
	b.Helper()
	eng, err := engine.Open(engine.Options{Dir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { eng.Close() })
	s := New(EngineStore{S: eng}).Session()
	if _, err := s.Exec(`CREATE TABLE big (id TEXT PRIMARY KEY, body TEXT)`, nil); err != nil {
		b.Fatal(err)
	}
	words := []string{"华为", "小米", "苹果", "手机", "手机壳", "充电器", "蓝牙", "耳机", "平板", "笔记本", "保修", "原装", "快充", "防摔", "硅胶"}
	for off := 0; off < rows; off += 2000 {
		var sb strings.Builder
		sb.WriteString(`INSERT INTO big (id,body) VALUES `)
		for i := off; i < off+2000 && i < rows; i++ {
			if i > off {
				sb.WriteString(",")
			}
			sb.WriteString("('b")
			sb.WriteString(pad6(i))
			sb.WriteString("','")
			sb.WriteString(words[i%len(words)])
			sb.WriteString(" ")
			sb.WriteString(words[(i*3)%len(words)])
			sb.WriteString(" ")
			sb.WriteString(words[(i*7)%len(words)])
			sb.WriteString("')")
		}
		if _, err := s.Exec(sb.String(), nil); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := s.Exec(`CREATE FULLTEXT INDEX ON big (body)`, nil); err != nil {
		b.Fatal(err)
	}
	return s
}

func pad6(n int) string {
	d := []byte("000000")
	for i := 5; i >= 0 && n > 0; i-- {
		d[i] = byte('0' + n%10)
		n /= 10
	}
	return string(d)
}

func BenchmarkFulltextQuery(b *testing.B) {
	s := buildFTSDB(b, 20000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.Exec(`SELECT id FROM big WHERE MATCH(body) AGAINST('手机') LIMIT 5`, nil); err != nil {
			b.Fatal(err)
		}
	}
}
