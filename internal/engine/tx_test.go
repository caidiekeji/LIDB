package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// openTxEngine 用可注入的时钟开库：TTL 测试不能靠 sleep。
func openTxEngine(t *testing.T, now *time.Time) *Engine {
	t.Helper()
	e, err := Open(Options{Dir: t.TempDir(), MemtableSize: 1 << 16, Now: func() time.Time { return *now }})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func TestBatchAtomicAllOrNothing(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)

	// 第 2 条 id 非法 → 整批失败，第 1 条也不能落库。
	_, err := e.Batch("orders", []Op{
		{ID: "o1", Doc: json.RawMessage(`{"n":1}`)},
		{ID: "bad|id", Doc: json.RawMessage(`{"n":2}`)},
	}, nil, "", 0)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err=%v want ErrInvalid", err)
	}
	if _, _, err := e.GetRecord("orders", "o1"); !errors.Is(err, arc.ErrNotFound) {
		t.Fatalf("o1 不应存在: %v", err)
	}

	res, err := e.Batch("orders", []Op{
		{ID: "o1", Doc: json.RawMessage(`{"n":1}`)},
		{ID: "o2", Doc: json.RawMessage(`{"n":2}`)},
	}, nil, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != 2 {
		t.Fatalf("applied=%d want 2", res.Applied)
	}
	// 两条记录必须同一个版本号：原子性的可观测证据。
	s := e.db.NewSnapshot()
	_, ts1, _ := s.GetVersioned(recKey("orders", "o1"))
	_, ts2, _ := s.GetVersioned(recKey("orders", "o2"))
	if ts1 != res.Ts || ts2 != res.Ts {
		t.Fatalf("ts=%d/%d want %d", ts1, ts2, res.Ts)
	}
}

func TestBatchConditionAndIdempotency(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)

	// 唯一约束的写法：if ts=0 表示「必须不存在」。
	first, err := e.Batch("users", []Op{{ID: "u1", Doc: json.RawMessage(`{"mail":"a@x"}`)}},
		[]Cond{{ID: "u1", Ts: 0}}, "create-u1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Batch("users", []Op{{ID: "u1", Doc: json.RawMessage(`{"mail":"b@x"}`)}},
		[]Cond{{ID: "u1", Ts: 0}}, "create-u1-again", 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("重复创建应 409: %v", err)
	}

	// 同一个幂等键重放：返回原 ts，不再执行 ops。
	again, err := e.Batch("users", []Op{{ID: "u1", Doc: json.RawMessage(`{"mail":"c@x"}`)}},
		[]Cond{{ID: "u1", Ts: 0}}, "create-u1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Idempotent || again.Ts != first.Ts || again.Applied != 0 {
		t.Fatalf("幂等重放结果不对: %+v want ts=%d", again, first.Ts)
	}
	doc, _, err := e.GetRecord("users", "u1")
	if err != nil || !strings.Contains(string(doc), "a@x") {
		t.Fatalf("幂等重放不应改写数据: %s %v", doc, err)
	}
}

// 计数器：读-改-写必须原子，否则并发下必丢更新。这是 CAS 能不能用来做库存/额度的地方。
func TestConditionalWriteNoLostUpdate(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if _, err := e.PutRecord("c", "k", json.RawMessage(`{"n":0}`)); err != nil {
		t.Fatal(err)
	}
	const rounds = 30
	for i := 0; i < rounds; i++ {
		for {
			doc, ts, err := e.GetRecord("c", "k")
			if err != nil {
				t.Fatal(err)
			}
			var cur struct {
				N int `json:"n"`
			}
			if err := json.Unmarshal(doc, &cur); err != nil {
				t.Fatal(err)
			}
			expect := int64(ts)
			next := json.RawMessage(fmt.Sprintf(`{"n":%d}`, cur.N+1))
			if _, err := e.PutRecordEx("c", "k", next, 0, &expect); err != nil {
				if errors.Is(err, ErrConflict) {
					continue // 版本变了，重读重试——这正是 CAS 的用法
				}
				t.Fatal(err)
			}
			break
		}
	}
	doc, _, _ := e.GetRecord("c", "k")
	var got struct {
		N int `json:"n"`
	}
	_ = json.Unmarshal(doc, &got)
	if got.N != rounds {
		t.Fatalf("n=%d want %d", got.N, rounds)
	}
}

func TestConflictCarriesActualTs(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	ts, err := e.PutRecordEx("d", "a", json.RawMessage(`{"v":1}`), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	wrong := int64(ts + 5)
	_, err = e.PutRecordEx("d", "a", json.RawMessage(`{"v":2}`), 0, &wrong)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err=%v want conflict", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("actual %d", ts)) {
		t.Fatalf("冲突信息应带 actual ts: %v", err)
	}
	// 用正确的 ts 再写一次应当成功。
	good := int64(ts)
	if _, err := e.PutRecordEx("d", "a", json.RawMessage(`{"v":2}`), 0, &good); err != nil {
		t.Fatal(err)
	}
}

func TestTTLVisibilityAndRenew(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)

	if _, err := e.PutRecord("sess", "s1", json.RawMessage(`{"u":1}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutRecordEx("sess", "s2", json.RawMessage(`{"u":2}`), 60, nil); err != nil {
		t.Fatal(err)
	}

	now = now.Add(30 * time.Second)
	if _, _, err := e.GetRecord("sess", "s2"); err != nil {
		t.Fatalf("未到期应可读: %v", err)
	}

	now = now.Add(31 * time.Second) // 总计 61s
	if _, _, err := e.GetRecord("sess", "s2"); !errors.Is(err, arc.ErrNotFound) {
		t.Fatalf("已到期应读不到: %v", err)
	}
	// 读路径过滤：列表里也不能出现。
	list, err := e.ListRecords("sess", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range list {
		if r.ID == "s2" {
			t.Fatal("过期记录不应出现在列表里")
		}
	}
	// 但物理上还在（等清理器），另一条没设 TTL 的仍在。
	if _, _, err := e.GetRecord("sess", "s1"); err != nil {
		t.Fatalf("s1 不该受影响: %v", err)
	}

	// 续期：把 s2 的 TTL 重置，清理器就不该删它。
	if _, err := e.PutRecordEx("sess", "s2", json.RawMessage(`{"u":2}`), 3600, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SweepExpired(100); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.GetRecord("sess", "s2"); err != nil {
		t.Fatalf("续期后不应被清理: %v", err)
	}
}

func TestSweepRemovesExpiredOnly(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)

	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("s%d", i)
		if _, err := e.PutRecordEx("sess", id, json.RawMessage(`{"v":1}`), 10, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.PutRecordEx("sess", "keep", json.RawMessage(`{"v":1}`), 3600, nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(11 * time.Second)

	n, err := e.SweepExpired(100)
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("清理了 %d 条，期望 5", n)
	}
	// 物理键必须真的没了：直接查底层，不经过 TTL 过滤。
	if _, _, err := e.db.GetVersioned(recKey("sess", "s0")); !errors.Is(err, arc.ErrNotFound) {
		t.Fatalf("记录键应已删除: %v", err)
	}
	if _, _, err := e.db.GetVersioned(ttlKey("sess", "s0")); !errors.Is(err, arc.ErrNotFound) {
		t.Fatalf("TTL 元数据应已删除: %v", err)
	}
	if _, _, err := e.GetRecord("sess", "keep"); err != nil {
		t.Fatalf("未到期记录被误删: %v", err)
	}
	if n, err := e.SweepExpired(100); err != nil || n != 0 {
		t.Fatalf("重复清理应为 0: n=%d err=%v", n, err)
	}
}

func TestSortEncodingOrder(t *testing.T) {
	// 同一类型内字节序必须等于值序。
	cases := []struct{ a, b string }{
		{`1`, `2`},
		{`-5`, `-1`},
		{`-1`, `0`},
		{`9`, `10`},
		{`1.5`, `1.6`},
		{`"\u0000a"`, `"\u0000b"`}, // 带 0x00 的串：转义后仍保持顺序
		{`"a"`, `"ab"`},
		{`"ab"`, `"b"`},
		{`false`, `true`},
	}
	for _, c := range cases {
		ea, oka := encodeSort(json.RawMessage(c.a))
		eb, okb := encodeSort(json.RawMessage(c.b))
		if !oka || !okb {
			t.Fatalf("编码失败: %s / %s", c.a, c.b)
		}
		if strings.Compare(string(ea), string(eb)) >= 0 {
			t.Fatalf("%s 应排在 %s 之前（编码 %x vs %x）", c.a, c.b, ea, eb)
		}
	}
}

func TestOrderedQueryAndCursor(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if err := e.SetSortKeys("posts", []string{"score"}); err != nil {
		t.Fatal(err)
	}
	// 乱序写入 8 条，其中一条分数重复（同分按 id 升序，保证翻页不重不漏）。
	scores := []int{5, 1, 8, 3, 3, 2, 9, 0}
	for i, s := range scores {
		doc := json.RawMessage(fmt.Sprintf(`{"score":%d,"i":%d}`, s, i))
		if _, err := e.PutRecord("posts", fmt.Sprintf("p%d", i), doc); err != nil {
			t.Fatal(err)
		}
	}
	// 未声明排序字段时必须报错，而不是返回空列表。
	if _, err := e.QueryOrdered("posts", "i", "", 10); !errors.Is(err, ErrInvalid) {
		t.Fatalf("未声明字段应报错: %v", err)
	}

	seen := []string{}
	after := ""
	for {
		page, err := e.QueryOrdered("posts", "score", after, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Records {
			seen = append(seen, r.ID)
		}
		if !page.More {
			break
		}
		if len(page.Records) == 0 {
			t.Fatal("More=true 但没返回记录，会死循环")
		}
		after = page.Records[len(page.Records)-1].ID
	}
	if len(seen) != len(scores) {
		t.Fatalf("翻页拿到 %d 条，期望 %d：%v", len(seen), len(scores), seen)
	}
	// 校验顺序：分数升序；同分按 id。
	var prev int
	for i, id := range seen {
		var doc struct {
			Score int `json:"score"`
		}
		d, _, err := e.GetRecord("posts", id)
		if err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(d, &doc)
		if i > 0 && doc.Score < prev {
			t.Fatalf("顺序错误: %v", seen)
		}
		prev = doc.Score
	}
	// 重复分数 3 的两条：p3 与 p4，字母序 p3 在前。
	idx3, idx4 := -1, -1
	for i, id := range seen {
		if id == "p3" {
			idx3 = i
		}
		if id == "p4" {
			idx4 = i
		}
	}
	if idx3 < 0 || idx4 < 0 || idx3 > idx4 {
		t.Fatalf("同分记录应按 id 升序: %v", seen)
	}
}

// 改分值后排序索引必须跟着变，否则翻页会漏记录（老索引项指向新值的位置）。
func TestOrderedIndexFollowsUpdate(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if err := e.SetSortKeys("t", []string{"v"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutRecord("t", "a", json.RawMessage(`{"v":10}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutRecord("t", "b", json.RawMessage(`{"v":20}`)); err != nil {
		t.Fatal(err)
	}
	page, err := e.QueryOrdered("t", "v", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 2 || page.Records[0].ID != "a" {
		t.Fatalf("初始顺序错误: %+v", page.Records)
	}
	if _, err := e.PutRecord("t", "a", json.RawMessage(`{"v":30}`)); err != nil {
		t.Fatal(err)
	}
	page, err = e.QueryOrdered("t", "v", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 2 {
		t.Fatalf("改值后应仍是 2 条（旧索引项必须清掉）: %+v", page.Records)
	}
	if page.Records[0].ID != "b" {
		t.Fatalf("a 改成 30 后应排在后: %+v", page.Records)
	}
}

func TestCursorPaginationNoDupNoGap(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	const total = 25
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("k-%02d", i)
		if _, err := e.PutRecord("t", id, json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	after := ""
	pages := 0
	for {
		page, err := e.ListPage("t", "", after, 10)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, r := range page.Records {
			if seen[r.ID] {
				t.Fatalf("重复记录 %s", r.ID)
			}
			seen[r.ID] = true
		}
		if !page.More {
			break
		}
		after = page.Records[len(page.Records)-1].ID
	}
	if len(seen) != total {
		t.Fatalf("共拿到 %d 条，期望 %d", len(seen), total)
	}
	if pages != 3 {
		t.Fatalf("期望 3 页，实际 %d 页", pages)
	}
}

func TestBatchDeleteIsIdempotent(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if _, err := e.PutRecord("t", "a", json.RawMessage(`{"v":1}`)); err != nil {
		t.Fatal(err)
	}
	// 批里的删除对不存在的 id 是空操作（幂等重试友好）；单条 DELETE 仍然报 not found。
	if _, err := e.Batch("t", []Op{{ID: "a", Del: true}, {ID: "missing", Del: true}}, nil, "", 0); err != nil {
		t.Fatalf("批删除应幂等: %v", err)
	}
	if _, err := e.DeleteRecord("t", "missing"); !errors.Is(err, arc.ErrNotFound) {
		t.Fatalf("单条删除应报 not found: %v", err)
	}
}

func TestSortKeysPersistAcrossReopen(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	dir := t.TempDir()
	opts := Options{Dir: dir, MemtableSize: 1 << 16, Now: func() time.Time { return now }}
	e, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.SetSortKeys("t", []string{"v"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutRecord("t", "a", json.RawMessage(`{"v":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	e2, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	fields, err := e2.SortKeys("t")
	if err != nil || len(fields) != 1 || fields[0] != "v" {
		t.Fatalf("排序字段没有恢复: %v %v", fields, err)
	}
	page, err := e2.QueryOrdered("t", "v", "", 10)
	if err != nil || len(page.Records) != 1 {
		t.Fatalf("重开后排序索引不可用: %v %+v", err, page.Records)
	}
}

// 不带 TTL 的普通写不能在 x| 命名空间留下墓碑：否则每一次记录写都多一条无意义的变更，
// 副本要重放它、压实要处理它，收益为零。这是性能不变量，用测试钉住。
func TestPutWithoutTTLLeavesNoTTLKey(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	for i := 0; i < 20; i++ {
		if _, err := e.PutRecord("t", fmt.Sprintf("k%d", i), json.RawMessage(`{"a":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	kv, err := e.db.NewSnapshot().Scan(ttlPrefix, prefixEnd(ttlPrefix), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(kv) != 0 {
		t.Fatalf("没有 TTL 的写入不应产生 x| 键，实际 %d 个", len(kv))
	}
	// 设了再清除，也必须回到 0 个。
	if _, err := e.PutRecordEx("t", "k0", json.RawMessage(`{"a":1}`), 60, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutRecordEx("t", "k0", json.RawMessage(`{"a":1}`), 0, nil); err != nil {
		t.Fatal(err)
	}
	kv, _ = e.db.NewSnapshot().Scan(ttlPrefix, prefixEnd(ttlPrefix), 0)
	if len(kv) != 0 {
		t.Fatalf("清除 TTL 后不应残留 x| 键，实际 %d 个", len(kv))
	}
	exp, _ := e.db.NewSnapshot().Scan(expPrefix, prefixEnd(expPrefix), 0)
	if len(exp) != 0 {
		t.Fatalf("清除 TTL 后不应残留 e| 键，实际 %d 个", len(exp))
	}
}

// 过期但未清理的记录对条件写而言必须等于「不存在」：
// 否则会话过期后用同一个 id 重建会一直 409，直到清理器跑过（最长一个 -ttl-sweep 周期）。
func TestExpiredRecordCountsAsAbsentForCond(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if _, err := e.PutRecordEx("sess", "s1", json.RawMessage(`{"u":1}`), 10, nil); err != nil {
		t.Fatal(err)
	}
	// 未到期时：必须不存在 → 冲突
	if _, err := e.PutRecordEx("sess", "s1", json.RawMessage(`{"u":2}`), 0, ptr(int64(0))); !errors.Is(err, ErrConflict) {
		t.Fatalf("未到期应冲突: %v", err)
	}
	now = now.Add(11 * time.Second)
	// 已到期但物理还在（没走清理器）
	if _, _, err := e.db.GetVersioned(recKey("sess", "s1")); err != nil {
		t.Fatalf("前置条件：这一步记录应仍在磁盘上: %v", err)
	}
	if _, err := e.PutRecordEx("sess", "s1", json.RawMessage(`{"u":2}`), 0, ptr(int64(0))); err != nil {
		t.Fatalf("过期记录对条件写应等于不存在: %v", err)
	}
}

func ptr[T any](v T) *T { return &v }

// 降序必须与升序结果严格互逆，且游标翻页不重不漏。
func TestOrderedDescIsReverseOfAsc(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if err := e.SetSortKeys("posts", []string{"score"}); err != nil {
		t.Fatal(err)
	}
	for i, sc := range []int{5, 1, 9, 3, 3, 2, 9, 0} {
		if _, err := e.PutRecord("posts", fmt.Sprintf("p%d", i), json.RawMessage(fmt.Sprintf(`{"score":%d}`, sc))); err != nil {
			t.Fatal(err)
		}
	}
	asc, err := e.QueryOrdered("posts", "score", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := e.QueryOrderedDesc("posts", "score", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(asc.Records) != len(desc.Records) {
		t.Fatalf("条数不同: %d vs %d", len(asc.Records), len(desc.Records))
	}
	for i := range asc.Records {
		j := len(desc.Records) - 1 - i
		if asc.Records[i].ID != desc.Records[j].ID {
			t.Fatalf("第 %d 条不互逆: 升序 %s，降序倒数第 %d 条 %s", i, asc.Records[i].ID, i, desc.Records[j].ID)
		}
	}

	// 降序翻页（每页 3 条）
	var ids []string
	before := ""
	for {
		page, err := e.QueryOrderedDesc("posts", "score", before, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Records {
			ids = append(ids, r.ID)
		}
		if !page.More {
			break
		}
		before = page.Records[len(page.Records)-1].ID
	}
	if len(ids) != len(desc.Records) {
		t.Fatalf("翻页共 %d 条，期望 %d", len(ids), len(desc.Records))
	}
	for i := range ids {
		if ids[i] != desc.Records[i].ID {
			t.Fatalf("第 %d 条翻页结果不一致: %s vs %s", i, ids[i], desc.Records[i].ID)
		}
	}
}

func TestListPageDescAndCursor(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	for i := 0; i < 12; i++ {
		if _, err := e.PutRecord("t", fmt.Sprintf("k%02d", i), json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	page, err := e.ListPageDesc("t", "", "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 5 || page.Records[0].ID != "k11" || !page.More {
		t.Fatalf("首页应从 k11 开始且满 5 条: %+v", page.Records)
	}
	next, err := e.ListPageDesc("t", "", page.Records[len(page.Records)-1].ID, 5)
	if err != nil {
		t.Fatal(err)
	}
	if next.Records[0].ID != "k06" {
		t.Fatalf("第二页应从 k06 开始，实际 %s", next.Records[0].ID)
	}
}

// 范围删除：前缀内全删（含已过期未清理的），前缀外不动；分页删除不重不漏。
func TestDeleteRange(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	for _, id := range []string{"u-01", "u-02", "u-03", "v-01"} {
		if _, err := e.PutRecord("t", id, json.RawMessage(`{"tag":"x"}`)); err != nil {
			t.Fatal(err)
		}
	}
	// 一条已过期未清理的，也要被范围删除带走
	if _, err := e.PutRecordEx("t", "u-04", json.RawMessage(`{"tag":"x"}`), 5, nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Second)

	n, _, err := e.DeleteRange("t", "u-", 100)
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Fatalf("删除 %d 条，期望 4（含过期那条）", n)
	}
	left, err := e.ListRecords("t", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].ID != "v-01" {
		t.Fatalf("前缀外记录被误删: %+v", left)
	}
	// 字段索引也要跟着清掉，否则按 tag 查会命中已删记录
	q, err := e.QueryByField("t", "tag", "x", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 || q[0].ID != "v-01" {
		t.Fatalf("字段索引残留: %+v", q)
	}
}

// 幂等键必须自己过期，否则去重表只增不减。
func TestIdemKeyExpires(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	body := []Op{{ID: "a", Doc: json.RawMessage(`{"n":1}`)}}
	first, err := e.Batch("t", body, nil, "tok", 10)
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.Batch("t", body, nil, "tok", 10)
	if err != nil || !again.Idempotent {
		t.Fatalf("窗口内应幂等: %+v %v", again, err)
	}
	now = now.Add(11 * time.Second)
	// 过期后同一个 token 会被当成新的请求（这是取舍：去重窗口有限，换来键空间不会无限增长）
	third, err := e.Batch("t", body, nil, "tok", 10)
	if err != nil {
		t.Fatal(err)
	}
	if third.Idempotent || third.Ts == first.Ts {
		t.Fatalf("过期后应重新执行: %+v first=%d", third, first.Ts)
	}
	// 清理器把过期幂等键删掉
	now = now.Add(20 * time.Second)
	if _, err := e.SweepExpired(100); err != nil {
		t.Fatal(err)
	}
	kv, err := e.db.NewSnapshot().Scan(idemPrefix, prefixEnd(idemPrefix), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(kv) != 0 {
		t.Fatalf("过期幂等键应被清理，剩 %d 个", len(kv))
	}
}
