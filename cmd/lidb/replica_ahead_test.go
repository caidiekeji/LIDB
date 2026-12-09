package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 409「replica is ahead of primary」必须先是瞬时错误，持续太久才致命。
//
// 这条覆盖的是 0.22.2 修过的现场事故：主库持续写入时，复制端点的 head 水位会短暂
// 落后于从库的本地水位，旧代码把它当 fatal，从库追到 ts=199599 时自己退了进程。
// 0.22.2 改成 aheadErr + 30s 宽限，但当时只跑了压测，没有注入测试——这里补上：
//   1. 宽限期内：runReplica 不返回（继续重试），进程不会自杀；
//   2. 超过宽限：返回致命错误，文案里带 AHEAD，让人知道该重新 bootstrap。
func TestReplicaAheadIsTransientThenFatal(t *testing.T) {
	_, _, replica, _ := setupPair(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v2/repl/status") {
			// 起步自检要一个比本地高的 head，否则会先被「空目录当从库」挡下来。
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"head_ts":[999],"shards":1}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/v2/health") {
			w.WriteHeader(http.StatusOK)
			return
		}
		// 永远报「你比我新」：模拟从库水位一直压着主库。
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"replica is ahead of primary","replica_ts":999,"primary_ts":998}`))
	}))
	defer srv.Close()

	oldGrace := replAheadGrace
	replAheadGrace = 300 * time.Millisecond
	defer func() { replAheadGrace = oldGrace }()

	errCh := make(chan error, 1)
	go func() {
		errCh <- runReplica(context.Background(), replica, srv.URL, "tok", "r1", 20*time.Millisecond, &replWatch{})
	}()

	// 宽限期内不许退出。
	select {
	case err := <-errCh:
		t.Fatalf("runReplica exited inside the ahead grace window: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	// 超过宽限必须退，而且要说清是 AHEAD（不是普通网络错误）。
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("runReplica returned nil after a persistent ahead condition")
		}
		if !strings.Contains(err.Error(), "AHEAD") {
			t.Fatalf("fatal error does not name the ahead condition: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runReplica never gave up on a persistent ahead condition")
	}
}
