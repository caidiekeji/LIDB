package api2

// 限流的行为：超过桶容量要 429 且带 Retry-After；不同 Key 各自计桶；
// 关闭配置时完全不影响请求。

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/caidiekeji/LIDB/internal/engine"
)

func TestRateLimitReturns429(t *testing.T) {
	eng, err := engine.Open(engine.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	key, err := eng.IssueKey("rl", engine.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	app := New(eng).WithRateLimit(RateLimitConfig{PerKeyPerSec: 1, PerKeyBurst: 3, GlobalPerSec: 1000, GlobalBurst: 1000})
	srv := httptest.NewServer(app.Routes())
	t.Cleanup(srv.Close)

	do := func(k string) *http.Response {
		req, _ := http.NewRequest("GET", srv.URL+"/v2/health", nil)
		req.Header.Set("Authorization", "Bearer "+k)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	// 桶容量 3：前 3 次放行，第 4 次 429。
	for i := 0; i < 3; i++ {
		if resp := do(key); resp.StatusCode != 200 {
			t.Fatalf("request %d = %d, want 200", i+1, resp.StatusCode)
		}
	}
	resp := do(key)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("4th request = %d, want 429", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("429 without Retry-After")
	}
	// 另一把 Key 有自己的桶：不该被上一把拖累。
	key2, _ := eng.IssueKey("rl2", engine.ScopeRead)
	if resp := do(key2); resp.StatusCode != 200 {
		t.Fatalf("second key = %d, want 200 (buckets must be per key)", resp.StatusCode)
	}
}

func TestRateLimitDisabledByDefault(t *testing.T) {
	eng, err := engine.Open(engine.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	key, _ := eng.IssueKey("no-limit", engine.ScopeRead)
	app := New(eng)
	srv := httptest.NewServer(app.Routes())
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest("GET", srv.URL+"/v2/health", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	// 100 次全放行（默认不开启限流，保持既有部署行为）
	for i := 0; i < 100; i++ {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("request %d = %d", i, resp.StatusCode)
		}
	}
}
