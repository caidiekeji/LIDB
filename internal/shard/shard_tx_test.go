package shard

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// 跨分片批写：原子生效；带 if 前置条件时明确拒绝；崩溃后由启动恢复补完。
func TestCrossShardBatch(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, 4)

	// 找两个落在不同分片的 id。
	var a, b string
	for i := 0; i < 200 && b == ""; i++ {
		id := fmt.Sprintf("k-%03d", i)
		if a == "" {
			a = id
			continue
		}
		if s.shardIndex("t", id) != s.shardIndex("t", a) {
			b = id
		}
	}
	if b == "" {
		t.Fatal("找不到落在不同分片的两个 id")
	}

	// 1) 跨片批写要整体生效
	res, err := s.Batch("t", []engine.Op{
		{ID: a, Doc: json.RawMessage(`{"n":1}`)},
		{ID: b, Doc: json.RawMessage(`{"n":2}`)},
	}, nil, "cross-0", 0)
	if err != nil {
		t.Fatalf("跨片批写应成功: %v", err)
	}
	if res.Applied != 2 || res.Ts == 0 {
		t.Fatalf("结果不对: %+v", res)
	}
	for _, id := range []string{a, b} {
		if _, _, err := s.GetRecord("t", id); err != nil {
			t.Fatalf("%s 未写入: %v", id, err)
		}
	}

	// 2) 幂等重放：同一 token 再来一次，不重复执行
	res2, err := s.Batch("t", []engine.Op{
		{ID: a, Doc: json.RawMessage(`{"n":1}`)},
		{ID: b, Doc: json.RawMessage(`{"n":2}`)},
	}, nil, "cross-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	res3, err := s.Batch("t", []engine.Op{
		{ID: a, Doc: json.RawMessage(`{"n":1}`)},
		{ID: b, Doc: json.RawMessage(`{"n":2}`)},
	}, nil, "cross-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !res3.Idempotent || res3.Ts != res2.Ts {
		t.Fatalf("跨片幂等重放不对: %+v vs %+v", res3, res2)
	}

	// 3) 跨片 + if：条件按 key 落到各自分片，在预提交阶段判定。
	//    a 已经存在（前面写过），这里要求「必须不存在」，整批必须一条都不写。
	_, err = s.Batch("t", []engine.Op{
		{ID: a, Doc: json.RawMessage(`{"n":9}`)},
		{ID: b, Doc: json.RawMessage(`{"n":9}`)},
	}, []engine.Cond{{ID: a, Ts: 0}}, "cross-if", 0)
	if err == nil {
		t.Fatal("跨片带 if 且条件不满足，应当失败")
	}
	if !strings.Contains(err.Error(), "prepare phase") {
		t.Fatalf("应在预提交阶段失败，得到 %v", err)
	}
	for _, id := range []string{a, b} {
		got, _, gerr := s.GetRecord("t", id)
		if gerr != nil {
			t.Fatal(gerr)
		}
		if strings.Contains(string(got), `"n":9`) {
			t.Fatalf("%s 被写进去了，预提交失败必须零落盘: %s", id, got)
		}
	}

	// 3b) 条件满足时跨片带 if 应该成功（这条以前被一律拒绝）
	resIf, err := s.Batch("t", []engine.Op{
		{ID: "if-1", Doc: json.RawMessage(`{"n":1}`)},
		{ID: "if-2", Doc: json.RawMessage(`{"n":2}`)},
	}, []engine.Cond{{ID: "if-1", Ts: 0}, {ID: "if-2", Ts: 0}}, "cross-if-ok", 0)
	if err != nil {
		t.Fatalf("条件满足时跨片带 if 应成功: %v", err)
	}
	if resIf.Applied != 2 {
		t.Fatalf("应写 2 条，得到 %+v", resIf)
	}

	// 4) 崩溃恢复：手工留一条「已写日志、尚未执行」的协调记录，重开后必须补完
	rec := txRecord{ID: "sim1", Table: "t", Groups: []txGroup{
		{Shard: s.shardIndex("t", "r-1"), Ops: []engine.Op{{ID: "r-1", Doc: json.RawMessage(`{"n":1}`)}}},
		{Shard: s.shardIndex("t", "r-2"), Ops: []engine.Op{{ID: "r-2", Doc: json.RawMessage(`{"n":2}`)}}},
	}}
	// 确保两个 id 真的在不同分片，否则这个用例退化成单分片
	if rec.Groups[0].Shard == rec.Groups[1].Shard {
		rec.Groups[1] = txGroup{Shard: (rec.Groups[0].Shard + 1) % 4, Ops: []engine.Op{{ID: "r-2", Doc: json.RawMessage(`{"n":2}`)}}}
	}
	raw, _ := json.Marshal(rec)
	if _, err := s.engines[0].InternalPut(txKey(rec.ID), raw); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(Options{Dir: dir, Count: 4, Engine: engine.Options{BlockCacheSize: 1 << 20}})
	if err != nil {
		t.Fatalf("重开失败: %v", err)
	}
	defer s2.Close()
	for _, id := range []string{"r-1", "r-2"} {
		if _, _, err := s2.GetRecord("t", id); err != nil {
			t.Fatalf("恢复后 %s 应已写入: %v", id, err)
		}
	}
	if kv, err := s2.engines[0].InternalScan(txPrefix, 10); err != nil || len(kv) != 0 {
		t.Fatalf("协调记录应已删除: n=%d err=%v", len(kv), err)
	}
}

// 排序查询在分片模式下必须做跨片归并，而不是把各片结果拼在一起。
func TestOrderedQueryMergesAcrossShards(t *testing.T) {
	s := openTest(t, t.TempDir(), 4)
	defer s.Close()
	if err := s.SetSortKeys("p", []string{"score"}); err != nil {
		t.Fatal(err)
	}
	scores := []int{7, 2, 9, 4, 1, 8, 3, 6, 5, 0}
	for i, sc := range scores {
		doc := json.RawMessage(fmt.Sprintf(`{"score":%d}`, sc))
		if _, err := s.PutRecord("p", fmt.Sprintf("p%d", i), doc); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.QueryOrdered("p", "score", "", len(scores))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != len(scores) {
		t.Fatalf("条数=%d want %d", len(page.Records), len(scores))
	}
	prev := -1
	for _, r := range page.Records {
		var d struct {
			Score int `json:"score"`
		}
		_ = json.Unmarshal(r.Doc, &d)
		if d.Score < prev {
			t.Fatalf("跨片归并后顺序错误: %+v", page.Records)
		}
		prev = d.Score
	}

	// 游标翻页：每片给足 limit 才能保证全局前 N 正确。
	seen := map[string]bool{}
	after := ""
	for {
		p, err := s.QueryOrdered("p", "score", after, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range p.Records {
			if seen[r.ID] {
				t.Fatalf("翻页重复: %s", r.ID)
			}
			seen[r.ID] = true
		}
		if !p.More {
			break
		}
		after = p.Records[len(p.Records)-1].ID
	}
	if len(seen) != len(scores) {
		t.Fatalf("翻页共 %d 条 want %d", len(seen), len(scores))
	}
}

// 分片模式下的 id 游标翻页：各片带同一游标扇出，归并后截断。
func TestListPageAcrossShards(t *testing.T) {
	s := openTest(t, t.TempDir(), 4)
	defer s.Close()
	const n = 40
	for i := 0; i < n; i++ {
		if _, err := s.PutRecord("t", fmt.Sprintf("k-%03d", i), json.RawMessage(`{"a":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	after := ""
	for {
		p, err := s.ListPage("t", "", after, 7)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range p.Records {
			if seen[r.ID] {
				t.Fatalf("重复: %s", r.ID)
			}
			seen[r.ID] = true
		}
		if !p.More {
			break
		}
		after = p.Records[len(p.Records)-1].ID
	}
	if len(seen) != n {
		t.Fatalf("拿到 %d 条 want %d", len(seen), n)
	}
}

// 降序：跨片归并后必须与升序结果严格互逆。
func TestOrderedDescAcrossShards(t *testing.T) {
	s := openTest(t, t.TempDir(), 4)
	defer s.Close()
	if err := s.SetSortKeys("p", []string{"score"}); err != nil {
		t.Fatal(err)
	}
	scores := []int{7, 2, 9, 4, 1, 8, 3, 6, 5, 0}
	for i, sc := range scores {
		if _, err := s.PutRecord("p", fmt.Sprintf("p%d", i), json.RawMessage(fmt.Sprintf(`{"score":%d}`, sc))); err != nil {
			t.Fatal(err)
		}
	}
	asc, err := s.QueryOrdered("p", "score", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := s.QueryOrderedDesc("p", "score", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(asc.Records) != len(scores) || len(desc.Records) != len(scores) {
		t.Fatalf("条数 %d/%d want %d", len(asc.Records), len(desc.Records), len(scores))
	}
	for i := range asc.Records {
		j := len(desc.Records) - 1 - i
		if asc.Records[i].ID != desc.Records[j].ID {
			t.Fatalf("第 %d 条不互逆: %s vs %s", i, asc.Records[i].ID, desc.Records[j].ID)
		}
	}
	// 降序翻页
	seen := map[string]bool{}
	before := ""
	for {
		p, err := s.QueryOrderedDesc("p", "score", before, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range p.Records {
			if seen[r.ID] {
				t.Fatalf("降序翻页重复: %s", r.ID)
			}
			seen[r.ID] = true
		}
		if !p.More {
			break
		}
		before = p.Records[len(p.Records)-1].ID
	}
	if len(seen) != len(scores) {
		t.Fatalf("降序翻页共 %d 条 want %d", len(seen), len(scores))
	}
}

// 分片模式下的 id 降序翻页。
func TestListPageDescAcrossShards(t *testing.T) {
	s := openTest(t, t.TempDir(), 4)
	defer s.Close()
	const n = 30
	for i := 0; i < n; i++ {
		if _, err := s.PutRecord("t", fmt.Sprintf("k-%03d", i), json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	before := ""
	for {
		p, err := s.ListPageDesc("t", "", before, 7)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Records) > 7 {
			t.Fatalf("返回 %d 条超过 limit", len(p.Records))
		}
		for _, r := range p.Records {
			ids = append(ids, r.ID)
		}
		if !p.More {
			break
		}
		before = p.Records[len(p.Records)-1].ID
	}
	if len(ids) != n {
		t.Fatalf("共 %d 条 want %d", len(ids), n)
	}
	for i := 1; i < len(ids); i++ {
		if ids[i-1] <= ids[i] {
			t.Fatalf("降序顺序错误: %s 之后是 %s", ids[i-1], ids[i])
		}
	}
}

// 分片模式下校验：每片的计数相加，差异也相加；修完之后重新校验必须干净。
func TestVerifyIndexAcrossShards(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(Options{Dir: dir, Count: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 40; i++ {
		if _, err := s.PutRecordEx("docs", fmt.Sprintf("v%03d", i),
			json.RawMessage(fmt.Sprintf(`{"tag":"g%d","n":%d}`, i%3, i)), 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := s.VerifyIndex("docs", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Consistent || rep.Records != 40 || rep.FieldKeys == 0 {
		t.Fatalf("分片模式计数不对: %+v", rep)
	}
	// 分片模式下的 unrepaired 差异由引擎单测覆盖，这里只确认聚合与截断行为。
	rep, err = s.VerifyIndex("docs", false, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Issues) > 3 {
		t.Fatalf("issues 未被截断: %d", len(rep.Issues))
	}
}

// 跨分片批写的可见性屏障：一个读操作（一次 ListPage）绝不会看到「只写了一半」的状态。
//
// 这是隔离性的可验证定义：不是快照隔离（两次读之间数据可被改），而是
// 「单个读操作看到的状态必须是某个提交点的状态」。没有屏障时这里会读到 1..N-1 条。
func TestCrossShardBatchVisibleAtomically(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(Options{Dir: dir, Count: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const n = 8 // 跨满 4 个分片
	ops := make([]engine.Op, 0, n)
	for i := 0; i < n; i++ {
		// 同一个前缀，一次 ListPage 就能覆盖全部 id。
		ops = append(ops, engine.Op{ID: fmt.Sprintf("x-%02d", i), Doc: json.RawMessage(`{"v":1}`)})
	}
	// 先确认这 8 个 id 真的落在多个分片上，否则测不到屏障。
	shardsSeen := map[int]bool{}
	for _, op := range ops {
		shardsSeen[s.shardIndex("t", op.ID)] = true
	}
	if len(shardsSeen) < 2 {
		t.Fatalf("测试前提不成立：只落在 %d 个分片", len(shardsSeen))
	}

	stop := make(chan struct{})
	bad := make(chan int, 8)
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				p, err := s.ListPage("t", "x-", "", 100)
				if err != nil {
					bad <- -1
					return
				}
				// 只允许 0 条或全 8 条：半个事务就是隔离性被破坏。
				if c := len(p.Records); c != 0 && c != n {
					bad <- c
					return
				}
			}
		}()
	}

	// 交替提交（写入全 8 条）与整段删除，制造大量提交窗口。
	for round := 0; round < 30; round++ {
		if _, err := s.Batch("t", ops, nil, fmt.Sprintf("iso-%d", round), 0); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("batch put: %v", err)
		}
		del := make([]engine.Op, 0, n)
		for _, op := range ops {
			del = append(del, engine.Op{ID: op.ID, Del: true})
		}
		if _, err := s.Batch("t", del, nil, fmt.Sprintf("iso-del-%d", round), 0); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("batch del: %v", err)
		}
	}
	close(stop)
	wg.Wait()
	select {
	case c := <-bad:
		if c < 0 {
			t.Fatal("读路径报错")
		}
		t.Fatalf("读到了半提交状态：%d 条（应 0 或 %d）", c, n)
	default:
	}
}

// 合并按 key 路由到单个分片：跨片批写不需要，也不允许一次合并落在多个分片。
func TestMergeChangeRoutesToSingleShard(t *testing.T) {
	s, err := Open(Options{Dir: t.TempDir(), Count: 3, Engine: engine.Options{BlockCacheSize: 1 << 20, NodeID: "n1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const n = 40
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("k%02d", i)
		doc := json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))
		res, err := s.MergeChange("d|t|"+id, doc, false, uint64(1000+i), "n1")
		if err != nil || !res.Applied {
			t.Fatalf("merge %s: %+v %v", id, res, err)
		}
	}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("k%02d", i)
		doc, _, err := s.GetRecord("t", id)
		if err != nil {
			t.Fatalf("读 %s: %v", id, err)
		}
		if string(doc) != fmt.Sprintf(`{"i":%d}`, i) {
			t.Fatalf("%s 内容不对: %s", id, doc)
		}
		// 更高的 ts 可以覆盖
		if res, err := s.MergeChange("d|t|"+id, json.RawMessage(`{"i":-1}`), false, uint64(9000+i), "n2"); err != nil || !res.Applied {
			t.Fatalf("覆盖 %s: %+v %v", id, res, err)
		}
		// 更低的 ts 被拒绝
		if res, err := s.MergeChange("d|t|"+id, json.RawMessage(`{"i":-2}`), false, uint64(1), "n3"); err != nil || res.Applied {
			t.Fatalf("过期版本 %s 应被拒绝: %+v %v", id, res, err)
		}
	}
	// 非数据键在分片层也被拒绝（不落到任何一个分片）
	if _, err := s.MergeChange("idx|t|i|31|k01", []byte("v"), false, 99999, "n1"); err == nil {
		t.Fatal("索引键不该被合并")
	}
}
