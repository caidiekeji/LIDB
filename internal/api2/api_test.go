package api2

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
)

type testServer struct {
	t   *testing.T
	srv *httptest.Server
	key string
	eng *engine.Engine
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	eng, err := engine.Open(engine.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	key, err := eng.IssueKey("test", engine.ScopeAdmin)
	if err != nil {
		t.Fatalf("issue key: %v", err)
	}
	srv := httptest.NewServer(New(eng).Routes())
	t.Cleanup(srv.Close)
	return &testServer{t: t, srv: srv, key: key, eng: eng}
}

func (s *testServer) do(method, path, body, key string) (int, []byte) {
	s.t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, s.srv.URL+path, rdr)
	if err != nil {
		s.t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestAuth(t *testing.T) {
	s := newTestServer(t)
	if code, _ := s.do("GET", "/v2/stats", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("无 Key 应 401，得到 %d", code)
	}
	if code, _ := s.do("GET", "/v2/stats", "", "deadbeef"); code != http.StatusUnauthorized {
		t.Fatalf("错 Key 应 401，得到 %d", code)
	}
	if code, body := s.do("GET", "/v2/health", "", ""); code != http.StatusOK || !bytes.Contains(body, []byte(`"status":"ok"`)) {
		t.Fatalf("health = %d %s", code, body)
	}
}

func TestScopeEnforcement(t *testing.T) {
	s := newTestServer(t)
	eng := engineOf(t, s)
	readKey, err := eng.IssueKey("reader", engine.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := s.do("GET", "/v2/stats", "", readKey); code != http.StatusOK {
		t.Fatalf("read Key 读应 200，得到 %d", code)
	}
	if code, _ := s.do("PUT", "/v2/tables/d/records/1", `{"a":1}`, readKey); code != http.StatusForbidden {
		t.Fatalf("read Key 写应 403，得到 %d", code)
	}
	if code, _ := s.do("POST", "/v2/keys", `{"name":"x"}`, readKey); code != http.StatusForbidden {
		t.Fatalf("read Key 签发 Key 应 403，得到 %d", code)
	}
}

// engineOf 取测试服务背后的引擎实例，用于在测试里直接签发 Key。
func engineOf(t *testing.T, s *testServer) *engine.Engine {
	t.Helper()
	if s.eng == nil {
		t.Fatal("测试服务没有绑定引擎")
	}
	return s.eng
}

func TestRecordLifecycle(t *testing.T) {
	s := newTestServer(t)
	code, body := s.do("PUT", "/v2/tables/docs/records/d1", `{"title":"hello","tag":"rag"}`, s.key)
	if code != http.StatusOK {
		t.Fatalf("put = %d %s", code, body)
	}
	code, body = s.do("GET", "/v2/tables/docs/records/d1", "", s.key)
	if code != http.StatusOK || !bytes.Contains(body, []byte(`"title":"hello"`)) {
		t.Fatalf("get = %d %s", code, body)
	}
	code, body = s.do("PUT", "/v2/tables/docs/records/d2", `{"title":"world","tag":"web"}`, s.key)
	if code != http.StatusOK {
		t.Fatalf("put d2 = %d %s", code, body)
	}
	code, body = s.do("GET", "/v2/tables/docs/records?prefix=d&limit=10", "", s.key)
	if code != http.StatusOK || !bytes.Contains(body, []byte(`"count":2`)) {
		t.Fatalf("list = %d %s", code, body)
	}
	code, body = s.do("GET", "/v2/tables/docs/records?field=tag&value=rag", "", s.key)
	if code != http.StatusOK || !bytes.Contains(body, []byte(`"id":"d1"`)) || bytes.Contains(body, []byte(`"id":"d2"`)) {
		t.Fatalf("field query = %d %s", code, body)
	}
	code, _ = s.do("POST", "/v2/tables/docs/reindex", "", s.key)
	if code != http.StatusOK {
		t.Fatalf("reindex = %d", code)
	}
	code, body = s.do("DELETE", "/v2/tables/docs/records/d1", "", s.key)
	if code != http.StatusOK {
		t.Fatalf("delete = %d %s", code, body)
	}
	if code, _ := s.do("GET", "/v2/tables/docs/records/d1", "", s.key); code != http.StatusNotFound {
		t.Fatalf("删除后应 404，得到 %d", code)
	}
}

func TestErrorMapping(t *testing.T) {
	s := newTestServer(t)
	if code, _ := s.do("PUT", "/v2/tables/docs/records/bad|id", `{"a":1}`, s.key); code != http.StatusBadRequest {
		t.Fatalf("非法 id 应 400，得到 %d", code)
	}
	if code, _ := s.do("PUT", "/v2/tables/docs/records/x", `{not json`, s.key); code != http.StatusBadRequest {
		t.Fatalf("非法 JSON 应 400，得到 %d", code)
	}
	if code, _ := s.do("GET", "/v2/tables/docs/records/missing", "", s.key); code != http.StatusNotFound {
		t.Fatalf("不存在应 404，得到 %d", code)
	}
	if code, _ := s.do("POST", "/v2/collections", `{"name":"c","dim":4,"metric":"cosine"}`, s.key); code != http.StatusCreated {
		t.Fatalf("建集合应 201，得到 %d", code)
	}
	if code, _ := s.do("POST", "/v2/collections", `{"name":"c","dim":8,"metric":"cosine"}`, s.key); code != http.StatusConflict {
		t.Fatalf("维度冲突应 409，得到 %d", code)
	}
}

func TestVectorEndpoints(t *testing.T) {
	s := newTestServer(t)
	if code, body := s.do("POST", "/v2/collections", `{"name":"chunks","dim":3,"metric":"cosine"}`, s.key); code != http.StatusCreated {
		t.Fatalf("create collection = %d %s", code, body)
	}
	for i, vec := range []string{`[1,0,0]`, `[0,1,0]`, `[0.9,0.1,0]`} {
		payload := fmt.Sprintf(`{"vector":%s,"metadata":{"i":%d}}`, vec, i)
		if code, body := s.do("PUT", fmt.Sprintf("/v2/collections/chunks/vectors/v%d", i), payload, s.key); code != http.StatusOK {
			t.Fatalf("upsert v%d = %d %s", i, code, body)
		}
	}
	code, body := s.do("POST", "/v2/collections/chunks/search", `{"vector":[1,0,0],"k":2}`, s.key)
	if code != http.StatusOK {
		t.Fatalf("search = %d %s", code, body)
	}
	var resp struct {
		Hits []struct {
			ID       string          `json:"id"`
			Distance float32         `json:"distance"`
			Metadata json.RawMessage `json:"metadata"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Hits) != 2 || resp.Hits[0].ID != "v0" {
		t.Fatalf("hits = %+v", resp.Hits)
	}
	if len(resp.Hits[0].Metadata) == 0 {
		t.Fatal("metadata 丢失")
	}
	if code, _ := s.do("POST", "/v2/collections/chunks/search", `{"vector":[1,0],"k":2}`, s.key); code != http.StatusBadRequest {
		t.Fatalf("维度不符应 400，得到 %d", code)
	}
	if code, _ := s.do("DELETE", "/v2/collections/chunks/vectors/v0", "", s.key); code != http.StatusOK {
		t.Fatalf("delete vector = %d", code)
	}
	code, body = s.do("POST", "/v2/collections/chunks/search", `{"vector":[1,0,0],"k":1}`, s.key)
	if code != http.StatusOK || bytes.Contains(body, []byte(`"id":"v0"`)) {
		t.Fatalf("删除后仍命中: %s", body)
	}
}

func TestStatsAndMetrics(t *testing.T) {
	s := newTestServer(t)
	s.do("PUT", "/v2/tables/docs/records/d1", `{"a":1}`, s.key)
	code, body := s.do("GET", "/v2/stats", "", s.key)
	if code != http.StatusOK || !bytes.Contains(body, []byte(`"engine"`)) {
		t.Fatalf("stats = %d %s", code, body)
	}
	code, body = s.do("GET", "/v2/metrics", "", s.key)
	if code != http.StatusOK {
		t.Fatalf("metrics = %d", code)
	}
	for _, want := range []string{"lidb_last_ts", "lidb_route_requests_total", "lidb_block_cache_hits_total"} {
		if !bytes.Contains(body, []byte(want)) {
			t.Fatalf("metrics 缺少 %s:\n%s", want, body)
		}
	}
}
