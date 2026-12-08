package engine

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// 正常写入之后校验必须是干净的：没有差异、consistent=true。
func TestVerifyIndexClean(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if err := e.SetSortKeys("docs", []string{"score"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		doc := json.RawMessage(fmt.Sprintf(`{"tag":"g%d","score":%d}`, i%3, i))
		if _, err := e.PutRecordEx("docs", fmt.Sprintf("d%02d", i), doc, 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.PutRecordEx("docs", "ttl-1", json.RawMessage(`{"tag":"x"}`), 3600, nil); err != nil {
		t.Fatal(err)
	}
	rep, err := e.VerifyIndex("docs", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Consistent || len(rep.Issues) != 0 {
		t.Fatalf("刚写完就有差异: %+v", rep)
	}
	// 21 条记录；ttl-1 没有 score 字段，所以排序索引是 20 条。
	if rep.Records != 21 || rep.FieldKeys == 0 || rep.SortKeys != 20 || rep.TTLKeys != 1 || rep.ExpKeys != 1 {
		t.Fatalf("计数不对: %+v", rep)
	}
}

// 少了字段索引键：必须报 missing，修完之后查询恢复。
func TestVerifyFindsMissingFieldIndexAndFixes(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	doc := json.RawMessage(`{"tag":"rag","n":1}`)
	if _, err := e.PutRecordEx("docs", "a", doc, 0, nil); err != nil {
		t.Fatal(err)
	}
	// 手工删掉字段索引键：模拟「索引键丢了、记录还在」。
	if _, err := e.db.Delete(idxKey("docs", "tag", "rag", "a")); err != nil {
		t.Fatal(err)
	}
	page, err := e.QueryFieldPage("docs", "tag", "rag", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 0 {
		t.Fatal("前提不成立：删掉索引键后不应还能查到")
	}

	rep, err := e.VerifyIndex("docs", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Consistent || len(rep.Issues) != 1 || rep.Issues[0].Kind != issueMissingField || rep.Issues[0].ID != "a" {
		t.Fatalf("差异报告不对: %+v", rep)
	}
	if rep.Missing != 1 || rep.Dangling != 0 {
		t.Fatalf("分类计数不对: %+v", rep)
	}

	rep, err = e.VerifyIndex("docs", true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Fixed != 1 || len(rep.FixErrors) != 0 || !rep.Consistent {
		t.Fatalf("修复结果不对: %+v", rep)
	}
	page, err = e.QueryFieldPage("docs", "tag", "rag", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 1 || page.Records[0].ID != "a" {
		t.Fatalf("修复后仍查不到: %+v", page)
	}
}

// 悬空索引键（字段值已经变了/记录已经没了）：必须报 dangling 并删净。
func TestVerifyFindsDanglingIndexes(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if _, err := e.PutRecordEx("docs", "b", json.RawMessage(`{"tag":"new","n":1}`), 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.SetSortKeys("docs", []string{"n"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReindexTable("docs"); err != nil {
		t.Fatal(err)
	}
	// 三条脏键：旧字段值、指向不存在记录的字段键、旧排序值。
	dirty := []string{
		idxKey("docs", "tag", "old", "b"),
		idxKey("docs", "tag", "new", "ghost"),
		sortKey("docs", "n", []byte{'n', 0, 0, 0, 0, 0, 0, 0, 0}, "b"),
	}
	for _, k := range dirty {
		if _, err := e.db.Put(k, nil); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := e.VerifyIndex("docs", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Dangling != 3 || rep.Missing != 0 {
		t.Fatalf("悬空计数不对: %+v", rep)
	}
	kinds := map[string]int{}
	for _, iss := range rep.Issues {
		kinds[iss.Kind]++
	}
	if kinds[issueDanglingField] != 2 || kinds[issueDanglingSort] != 1 {
		t.Fatalf("差异类型不对: %+v", rep.Issues)
	}

	rep, err = e.VerifyIndex("docs", true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Fixed != 3 || !rep.Consistent {
		t.Fatalf("修复结果不对: %+v", rep)
	}
	for _, k := range dirty {
		if _, err := e.db.Get(k); !errors.Is(err, arc.ErrNotFound) {
			t.Fatalf("%s 应被删掉: %v", k, err)
		}
	}
	// 正常的索引键不能被误删。
	if page, err := e.QueryFieldPage("docs", "tag", "new", "", 10); err != nil || len(page.Records) != 1 {
		t.Fatalf("正常索引被误删: %+v %v", page, err)
	}
}

// TTL 两侧的一致性：缺 x|、缺 e|、e| 与 x| 不一致都要报出来，修完之后过期仍能被清掉。
func TestVerifyTTLKeys(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if _, err := e.PutRecordEx("docs", "t1", json.RawMessage(`{"n":1}`), 60, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutRecordEx("docs", "t2", json.RawMessage(`{"n":2}`), 60, nil); err != nil {
		t.Fatal(err)
	}
	// t1：删掉到期索引 → missing_exp
	b, err := e.db.Get(ttlKey("docs", "t1"))
	if err != nil {
		t.Fatal(err)
	}
	deadline := int64(b[0])<<56 | int64(b[1])<<48 | int64(b[2])<<40 | int64(b[3])<<32 |
		int64(b[4])<<24 | int64(b[5])<<16 | int64(b[6])<<8 | int64(b[7])
	if _, err := e.db.Delete(expKey(deadline, "docs", "t1")); err != nil {
		t.Fatal(err)
	}
	// t2：删掉 TTL 元数据 → dangling_exp
	if _, err := e.db.Delete(ttlKey("docs", "t2")); err != nil {
		t.Fatal(err)
	}

	rep, err := e.VerifyIndex("docs", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, iss := range rep.Issues {
		kinds[iss.Kind]++
	}
	if kinds[issueMissingExp] != 1 || kinds[issueDanglingExp] != 1 {
		t.Fatalf("TTL 差异不对: %+v", rep.Issues)
	}

	if rep, err = e.VerifyIndex("docs", true, 0); err != nil || rep.Fixed != 2 || !rep.Consistent {
		t.Fatalf("修复失败: %+v %v", rep, err)
	}
	// 修完之后 t1 仍然按 TTL 过期：清理器能找到它。
	now = now.Add(2 * time.Minute)
	n, err := e.SweepExpired(100)
	if err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatalf("修复后过期记录没被清掉: n=%d", n)
	}
	if _, _, err := e.GetRecord("docs", "t1"); !errors.Is(err, arc.ErrNotFound) {
		t.Fatalf("t1 应已过期: %v", err)
	}
}

// 上限与分离：issues 超过上限时截断并标记，避免把百万条差异全塞进响应。
func TestVerifyTruncatesIssues(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if _, err := e.PutRecordEx("docs", "c", json.RawMessage(`{"tag":"v"}`), 0, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		if _, err := e.db.Put(idxKey("docs", "tag", fmt.Sprintf("x%d", i), "ghost"), nil); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := e.VerifyIndex("docs", false, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Truncated || len(rep.Issues) != 5 || rep.Dangling != 30 {
		t.Fatalf("截断行为不对: len=%d dangling=%d truncated=%v", len(rep.Issues), rep.Dangling, rep.Truncated)
	}
	// 计数不受截断影响：total 仍然如实统计。
	if rep.Dangling != 30 {
		t.Fatalf("差异总数被截断影响了: %d", rep.Dangling)
	}
}

// 校验必须忽略别的表的键，也不能把别的表的数据算进来。
func TestVerifyIsolatesTables(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if _, err := e.PutRecordEx("a", "1", json.RawMessage(`{"k":"v"}`), 0, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutRecordEx("ab", "2", json.RawMessage(`{"k":"v"}`), 0, nil); err != nil {
		t.Fatal(err)
	}
	rep, err := e.VerifyIndex("a", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Records != 1 || !rep.Consistent {
		t.Fatalf("串表了: %+v", rep)
	}
	if _, err := e.VerifyIndex("a|b", false, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("非法表名应报错: %v", err)
	}
}

// 十六进制键解析：parseExpKey 必须能从键里还原出 deadline/table/id。
func TestParseExpKey(t *testing.T) {
	k := expKey(1700000060, "docs", "t1")
	deadline, table, id, ok := parseExpKey(k)
	if !ok || deadline != 1700000060 || table != "docs" || id != "t1" {
		t.Fatalf("解析失败: %d %s %s %v (%s)", deadline, table, id, ok, k)
	}
	if _, _, _, ok := parseExpKey("e|zz|docs|t1"); ok {
		t.Fatal("坏键应解析失败")
	}
	// hex 编码本身是 8 字节大端：再确认一次编码口径。
	raw, err := hex.DecodeString("00000000655298ec")
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 8 {
		t.Fatal("长度不对")
	}
}
