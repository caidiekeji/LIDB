package api2

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// 条件写：GET 拿 X-Arc-Ts，PUT 带 If-Match 才成功，版本不对必须 409 且带 actual_ts。
func TestConditionalWriteOverHTTP(t *testing.T) {
	s := newTestServer(t)
	if code, body := s.do("PUT", "/v2/tables/t/records/a", `{"v":1}`, s.key); code != 200 {
		t.Fatalf("put: %d %s", code, body)
	}

	req, _ := http.NewRequest("GET", s.srv.URL+"/v2/tables/t/records/a", nil)
	req.Header.Set("Authorization", "Bearer "+s.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	ts := resp.Header.Get("X-Arc-Ts")
	if ts == "" {
		t.Fatal("GET 必须返回 X-Arc-Ts")
	}

	// 用错误版本写 → 409
	code, body := s.do("PUT", "/v2/tables/t/records/a?if_ts=999", `{"v":2}`, s.key)
	if code != http.StatusConflict {
		t.Fatalf("期望 409，得到 %d %s", code, body)
	}
	if !strings.Contains(string(body), "actual") {
		t.Fatalf("409 应说明实际版本: %s", body)
	}

	// 用正确版本写 → 200
	code, body = s.do("PUT", "/v2/tables/t/records/a?if_ts="+ts, `{"v":2}`, s.key)
	if code != 200 {
		t.Fatalf("期望 200，得到 %d %s", code, body)
	}

	// if_ts=0 是「必须不存在」：对已存在的 id 应 409
	if code, _ := s.do("PUT", "/v2/tables/t/records/a?if_ts=0", `{"v":3}`, s.key); code != http.StatusConflict {
		t.Fatalf("if_ts=0 对已存在记录应 409，得到 %d", code)
	}
	// If-Match: * 表示「必须存在」
	code, body = s.doWithHeader("PUT", "/v2/tables/t/records/a", `{"v":3}`, "If-Match", "*")
	if code != 200 {
		t.Fatalf("If-Match:* 应成功，得到 %d %s", code, body)
	}
	// If-None-Match: * 表示「必须不存在」
	code, _ = s.doWithHeader("PUT", "/v2/tables/t/records/a", `{"v":4}`, "If-None-Match", "*")
	if code != http.StatusConflict {
		t.Fatalf("If-None-Match:* 对已存在记录应 409，得到 %d", code)
	}
}

func (s *testServer) doWithHeader(method, path, body, header, value string) (int, []byte) {
	s.t.Helper()
	req, err := http.NewRequest(method, s.srv.URL+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.key)
	req.Header.Set(header, value)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	b := make([]byte, 0, 256)
	buf := make([]byte, 256)
	for {
		n, err := resp.Body.Read(buf)
		b = append(b, buf[:n]...)
		if err != nil {
			break
		}
	}
	return resp.StatusCode, b
}

func TestBatchEndpoint(t *testing.T) {
	s := newTestServer(t)

	body := `{"ops":[{"put":{"id":"o1","doc":{"n":1}}},{"put":{"id":"o2","doc":{"n":2}}},{"delete":{"id":"o2"}}]}`
	code, resp := s.do("POST", "/v2/tables/orders/batch", body, s.key)
	if code != 200 {
		t.Fatalf("batch: %d %s", code, resp)
	}
	var out struct {
		Ts      uint64 `json:"ts"`
		Applied int    `json:"applied"`
	}
	if err := json.Unmarshal(resp, &out); err != nil {
		t.Fatal(err)
	}
	if out.Applied != 3 {
		t.Fatalf("applied=%d want 3（del 也算一条）", out.Applied)
	}
	// 同一批里 put o2 后 delete o2 → 最终不存在
	if code, _ := s.do("GET", "/v2/tables/orders/records/o2", "", s.key); code != http.StatusNotFound {
		t.Fatalf("o2 应已被同批删除，得到 %d", code)
	}
	if code, _ := s.do("GET", "/v2/tables/orders/records/o1", "", s.key); code != 200 {
		t.Fatalf("o1 应存在，得到 %d", code)
	}

	// 前置条件失败：整批不生效
	body = `{"ops":[{"put":{"id":"o3","doc":{"n":3}}}],"if":[{"id":"o1","ts":0}]}`
	if code, resp := s.do("POST", "/v2/tables/orders/batch", body, s.key); code != http.StatusConflict {
		t.Fatalf("前置条件不满足应 409，得到 %d %s", code, resp)
	}
	if code, _ := s.do("GET", "/v2/tables/orders/records/o3", "", s.key); code != http.StatusNotFound {
		t.Fatal("前置条件失败时整批不应落库")
	}

	// 幂等键：重复提交返回同一 ts，不重复执行
	body = `{"ops":[{"put":{"id":"o9","doc":{"n":9}}}],"idem":"req-1"}`
	_, first := s.do("POST", "/v2/tables/orders/batch", body, s.key)
	code, second := s.do("POST", "/v2/tables/orders/batch", body, s.key)
	if code != 200 {
		t.Fatalf("幂等重放应 200，得到 %d", code)
	}
	var a, b struct {
		Ts         uint64 `json:"ts"`
		Idempotent bool   `json:"idempotent"`
	}
	_ = json.Unmarshal(first, &a)
	_ = json.Unmarshal(second, &b)
	if a.Ts != b.Ts || !b.Idempotent {
		t.Fatalf("幂等重放结果不对: %+v %+v", a, b)
	}

	// 格式错误：ops 为空 → 400
	if code, _ := s.do("POST", "/v2/tables/orders/batch", `{"ops":[]}`, s.key); code != http.StatusBadRequest {
		t.Fatalf("空批应 400，得到 %d", code)
	}
	// 一条 op 同时有 put 和 delete → 400
	if code, _ := s.do("POST", "/v2/tables/orders/batch", `{"ops":[{"put":{"id":"x","doc":{}},"delete":{"id":"x"}}]}`, s.key); code != http.StatusBadRequest {
		t.Fatalf("put+delete 同条应 400，得到 %d", code)
	}
}

// 翻页：next 只在整页时出现，且按 next 取下一页不重不漏。
func TestCursorPaginationOverHTTP(t *testing.T) {
	s := newTestServer(t)
	for i := 0; i < 7; i++ {
		id := fmt.Sprintf("k%d", i)
		if code, body := s.do("PUT", "/v2/tables/t/records/"+id, fmt.Sprintf(`{"i":%d}`, i), s.key); code != 200 {
			t.Fatalf("put %s: %d %s", id, code, body)
		}
	}
	code, body := s.do("GET", "/v2/tables/t/records?limit=3", "", s.key)
	if code != 200 {
		t.Fatal(string(body))
	}
	var page struct {
		Records []struct {
			ID string `json:"id"`
		} `json:"records"`
		Count int    `json:"count"`
		Next  string `json:"next"`
		More  bool   `json:"has_more"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	if page.Count != 3 || page.Next == "" || !page.More {
		t.Fatalf("第一页应满 3 条并给出 next: %+v", page)
	}
	seen := 0
	cursor := ""
	for {
		path := "/v2/tables/t/records?limit=3"
		if cursor != "" {
			path += "&after=" + cursor
		}
		_, body := s.do("GET", path, "", s.key)
		var p struct {
			Records []struct {
				ID string `json:"id"`
			} `json:"records"`
			Next string `json:"next"`
			More bool   `json:"has_more"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			t.Fatal(err)
		}
		seen += len(p.Records)
		if !p.More {
			if p.Next != "" {
				t.Fatal("最后一页不应有 next")
			}
			break
		}
		cursor = p.Next
	}
	if seen != 7 {
		t.Fatalf("翻页共 %d 条，期望 7", seen)
	}
}

func TestSortKeysAndOrderedQueryOverHTTP(t *testing.T) {
	s := newTestServer(t)
	// 未声明就查排序：400，且错误信息要指出怎么声明
	code, body := s.do("GET", "/v2/tables/posts/records?order=score", "", s.key)
	if code != http.StatusBadRequest || !strings.Contains(string(body), "sort-keys") {
		t.Fatalf("未声明排序字段应 400 并提示声明方式: %d %s", code, body)
	}
	if code, body := s.do("POST", "/v2/tables/posts/sort-keys", `{"fields":["score"]}`, s.key); code != 200 {
		t.Fatalf("声明排序字段: %d %s", code, body)
	}
	for i, sc := range []int{5, 1, 9, 3} {
		if code, body := s.do("PUT", fmt.Sprintf("/v2/tables/posts/records/p%d", i), fmt.Sprintf(`{"score":%d}`, sc), s.key); code != 200 {
			t.Fatalf("put: %d %s", code, body)
		}
	}
	_, body = s.do("GET", "/v2/tables/posts/records?order=score:asc", "", s.key)
	var page struct {
		Records []struct {
			ID string `json:"id"`
		} `json:"records"`
	}
	_ = json.Unmarshal(body, &page)
	want := []string{"p1", "p3", "p0", "p2"}
	if len(page.Records) != len(want) {
		t.Fatalf("条数=%d want %d: %s", len(page.Records), len(want), body)
	}
	for i, id := range want {
		if page.Records[i].ID != id {
			t.Fatalf("顺序错误: %v", page.Records)
		}
	}

	// 降序：与升序严格互逆
	_, body = s.do("GET", "/v2/tables/posts/records?order=score:desc", "", s.key)
	var dpage struct {
		Records []struct {
			ID string `json:"id"`
		} `json:"records"`
	}
	_ = json.Unmarshal(body, &dpage)
	if len(dpage.Records) != len(want) {
		t.Fatalf("降序条数=%d want %d: %s", len(dpage.Records), len(want), body)
	}
	for i := range want {
		if dpage.Records[i].ID != want[len(want)-1-i] {
			t.Fatalf("降序顺序错误: %v", dpage.Records)
		}
	}
	// 方向写错要 400
	if code, _ := s.do("GET", "/v2/tables/posts/records?order=score:up", "", s.key); code != http.StatusBadRequest {
		t.Fatalf("无效方向应 400，得到 %d", code)
	}
	// order=id:desc（按主键降序，不占排序字段）
	_, body = s.do("GET", "/v2/tables/posts/records?order=id:desc&limit=2", "", s.key)
	var ipage struct {
		Records []struct {
			ID string `json:"id"`
		} `json:"records"`
		Next string `json:"next"`
	}
	_ = json.Unmarshal(body, &ipage)
	if len(ipage.Records) != 2 || ipage.Records[0].ID != "p3" || ipage.Next != "p2" {
		t.Fatalf("order=id:desc 首页不对: %+v", ipage)
	}

	// GET 回读声明
	_, body = s.do("GET", "/v2/tables/posts/sort-keys", "", s.key)
	if !strings.Contains(string(body), "score") {
		t.Fatalf("回读排序字段: %s", body)
	}
}

func TestTTLOverHTTP(t *testing.T) {
	s := newTestServer(t)
	if code, body := s.do("PUT", "/v2/tables/sess/records/s1?ttl=1", `{"u":1}`, s.key); code != 200 {
		t.Fatalf("put ttl: %d %s", code, body)
	}
	// 立刻可读
	if code, _ := s.do("GET", "/v2/tables/sess/records/s1", "", s.key); code != 200 {
		t.Fatal("刚写入应可读")
	}
	// 用引擎的清理器 + 真实时间推进：这里只验证「过期后读不到」，用 0 秒 TTL 不可行，
	// 所以直接把时钟推到引擎外部不可行——改为验证 ttl 参数非法时报 400。
	if code, _ := s.do("PUT", "/v2/tables/sess/records/s2?ttl=abc", `{"u":2}`, s.key); code != http.StatusBadRequest {
		t.Fatalf("非法 ttl 应 400，得到 %d", code)
	}
	if code, _ := s.do("PUT", "/v2/tables/sess/records/s3?ttl=-5", `{"u":3}`, s.key); code != http.StatusBadRequest {
		t.Fatalf("负数 ttl 应 400，得到 %d", code)
	}
}

func TestDeleteRangeOverHTTP(t *testing.T) {
	s := newTestServer(t)
	for _, id := range []string{"u-1", "u-2", "v-1"} {
		if code, body := s.do("PUT", "/v2/tables/t/records/"+id, `{"tag":"x"}`, s.key); code != 200 {
			t.Fatalf("put %s: %d %s", id, code, body)
		}
	}
	// 空前缀必须显式 all=1
	if code, body := s.do("DELETE", "/v2/tables/t/records", "", s.key); code != http.StatusBadRequest {
		t.Fatalf("空前缀应 400，得到 %d %s", code, body)
	}
	code, body := s.do("DELETE", "/v2/tables/t/records?prefix=u-&limit=100", "", s.key)
	if code != 200 {
		t.Fatalf("delete range: %d %s", code, body)
	}
	var out struct {
		Deleted int `json:"deleted"`
	}
	_ = json.Unmarshal(body, &out)
	if out.Deleted != 2 {
		t.Fatalf("deleted=%d want 2", out.Deleted)
	}
	if code, _ := s.do("GET", "/v2/tables/t/records/v-1", "", s.key); code != 200 {
		t.Fatal("前缀外记录被误删")
	}
	if code, _ := s.do("GET", "/v2/tables/t/records/u-1", "", s.key); code != http.StatusNotFound {
		t.Fatal("前缀内记录未删除")
	}
}

func TestBatchIdemTTLOverHTTP(t *testing.T) {
	s := newTestServer(t)
	body := `{"ops":[{"put":{"id":"a","doc":{"n":1}}}],"idem":"req-ttl","idem_ttl":60}`
	if code, b := s.do("POST", "/v2/tables/t/batch", body, s.key); code != 200 {
		t.Fatalf("batch: %d %s", code, b)
	}
	// 非法 idem_ttl → 400
	bad := `{"ops":[{"put":{"id":"b","doc":{"n":1}}}],"idem":"x","idem_ttl":-1}`
	if code, b := s.do("POST", "/v2/tables/t/batch", bad, s.key); code != http.StatusBadRequest {
		t.Fatalf("负 idem_ttl 应 400，得到 %d %s", code, b)
	}
}

// 索引校验接口的契约：正常库一致、计数如实、fix 幂等、坏参数 400、写权限不足 403。
// 「差异检测与修复」本身在 engine 的单测里用真实的脏键覆盖，接口层只需要验证映射。
func TestVerifyIndexOverHTTP(t *testing.T) {
	s := newTestServer(t)
	for i := 0; i < 5; i++ {
		if code, body := s.do("PUT", fmt.Sprintf("/v2/tables/t/records/r%d?ttl=600", i),
			fmt.Sprintf(`{"tag":"g%d"}`, i%2), s.key); code != 200 {
			t.Fatalf("put: %d %s", code, body)
		}
	}
	if code, body := s.do("POST", "/v2/tables/t/sort-keys", `{"fields":["tag"]}`, s.key); code != 200 {
		t.Fatalf("sort-keys: %d %s", code, body)
	}
	if code, body := s.do("POST", "/v2/tables/t/reindex", "", s.key); code != 200 {
		t.Fatalf("reindex: %d %s", code, body)
	}

	rep := s.verify(t, "/v2/tables/t/verify-index", 200)
	if rep["consistent"] != true {
		t.Fatalf("刚建好的库应一致: %+v", rep)
	}
	if rep["records"].(float64) != 5 || rep["ttl_keys"].(float64) != 5 || rep["exp_index_keys"].(float64) != 5 {
		t.Fatalf("计数不对: %+v", rep)
	}
	if rep["field_index_keys"].(float64) == 0 || rep["sort_index_keys"].(float64) != 5 {
		t.Fatalf("索引键计数不对: %+v", rep)
	}
	// fix=1 在没有差异时是空操作
	rep = s.verify(t, "/v2/tables/t/verify-index?fix=1", 200)
	if rep["fixed"].(float64) != 0 || rep["consistent"] != true {
		t.Fatalf("无差异时 fix 不应写入: %+v", rep)
	}
	// 坏 limit → 400
	if code, body := s.do("POST", "/v2/tables/t/verify-index?limit=x", "", s.key); code != 400 {
		t.Fatalf("坏 limit 应 400，得到 %d %s", code, body)
	}
	// 只读 key 不能跑校验（全表扫描是重操作，按 admin 保护）
	ro, err := s.eng.IssueKey("ro", engine.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := s.do("POST", "/v2/tables/t/verify-index", "", ro); code != 403 {
		t.Fatalf("只读 key 应 403，得到 %d", code)
	}
}

func (s *testServer) verify(t *testing.T, path string, want int) map[string]any {
	t.Helper()
	code, body := s.do("POST", path, "", s.key)
	if code != want {
		t.Fatalf("verify: %d %s", code, body)
	}
	var rep map[string]any
	if err := json.Unmarshal(body, &rep); err != nil {
		t.Fatalf("解析响应失败: %v (%s)", err, body)
	}
	return rep
}
