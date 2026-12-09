package api2

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/repl"
)

// 复制端点的边界：密钥、gap、领先、槽推进。每一条错了都会让从库「看起来在追、其实缺数据」。
func TestReplEndpoints(t *testing.T) {
	primary, err := engine.Open(engine.Options{Dir: t.TempDir(), MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	slots, err := repl.Open(filepath.Join(t.TempDir(), "slots.json"), 1, 200*time.Millisecond, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(primary).WithReplication("tok", slots).Routes())
	defer srv.Close()

	get := func(q, tok string) (int, map[string]any, []byte) {
		t.Helper()
		req, err := http.NewRequest("GET", srv.URL+"/v2/repl/wal?"+q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tok != "" {
			req.Header.Set("X-Arc-Repl-Token", tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		buf := make([]byte, 0, 1024)
		tmp := make([]byte, 512)
		for {
			n, rerr := resp.Body.Read(tmp)
			buf = append(buf, tmp[:n]...)
			if rerr != nil {
				break
			}
		}
		_ = json.Unmarshal(buf, &out)
		return resp.StatusCode, out, buf
	}

	// 1) 没 token：401（拿到这个端点等于能拉走全库）。
	if code, _, _ := get("replica=r1&shard=0&after=0", ""); code != 401 {
		t.Fatalf("want 401 without token, got %d", code)
	}
	// 2) 空库：head=0，没有记录。
	if code, out, _ := get("replica=r1&shard=0&after=0", "tok"); code != 200 || out["head"].(float64) != 0 {
		t.Fatalf("empty primary: code=%d out=%v", code, out)
	}
	// 3) 写 5 条，从 0 拉全量。
	for i := 0; i < 5; i++ {
		if _, err := primary.PutRecord("t", string(rune('a'+i)), json.RawMessage(`{"v":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	code, _, body := get("replica=r1&shard=0&after=0&applied=0", "tok")
	if code != 200 {
		t.Fatalf("fetch: %d %s", code, body)
	}
	recs, err := DecodeReplRecords(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 5 {
		t.Fatalf("got %d records want 5", len(recs))
	}
	// 每条记录必须是完整的一次提交（ts 连续）。
	for i := 1; i < len(recs); i++ {
		if recs[i].Ts != recs[i-1].Ts+1 {
			t.Fatalf("records are not consecutive: %d -> %d", recs[i-1].Ts, recs[i].Ts)
		}
	}
	// 4) 上报 applied 之后槽位前进（主库据此保留 WAL）。
	if err := slots.Ack("r1#0", 0); err != nil { // 先确认现有 API 不 panic
		t.Fatal(err)
	}
	if code, out, _ := get("replica=r1&shard=0&after=5&applied=5", "tok"); code != 200 {
		t.Fatalf("ack fetch: %d %v", code, out)
	}
	if got := slots.Floor(); got != 5 {
		t.Fatalf("slot floor=%d want 5 after the replica reported applied=5", got)
	}
	// 5) 从库领先：409（说明它在跟另一个主库，不能继续）。
	if code, _, _ := get("replica=r1&shard=0&after=99&applied=99", "tok"); code != 409 {
		t.Fatalf("want 409 when replica is ahead, got %d", code)
	}
	// 6) shard 越界：400。
	if code, _, _ := get("replica=r1&shard=3&after=0", "tok"); code != 400 {
		t.Fatalf("want 400 for bad shard, got %d", code)
	}
	// 7) status 能看到槽与同步需求。
	req, _ := http.NewRequest("GET", srv.URL+"/v2/repl/status", nil)
	req.Header.Set("X-Arc-Repl-Token", "tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var st map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&st)
	if st["sync_need"].(float64) != 1 {
		t.Fatalf("status sync_need=%v", st["sync_need"])
	}
}

// 长轮询：从库已经追平 head 时请求挂住，主库下一次提交立刻返回。
// 这是半同步写延迟的全部来源（没有它，每笔写都要等一个完整的轮询间隔）。
func TestReplLongPoll(t *testing.T) {
	primary, err := engine.Open(engine.Options{Dir: t.TempDir(), MemtableSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	if _, err := primary.PutRecord("t", "k0", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	head := primary.LastTs()
	srv := httptest.NewServer(New(primary).WithReplication("tok", mustSlots(t)).WithReplicaHold(3 * time.Second).Routes())
	defer srv.Close()

	go func() {
		time.Sleep(150 * time.Millisecond)
		_, _ = primary.PutRecord("t", "k1", json.RawMessage(`{}`))
	}()
	start := time.Now()
	req, _ := http.NewRequest("GET", srv.URL+fmt.Sprintf("/v2/repl/wal?replica=r1&shard=0&after=%d&applied=%d", head, head), nil)
	req.Header.Set("X-Arc-Repl-Token", "tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	took := time.Since(start)
	if took < 140*time.Millisecond {
		t.Fatalf("request returned after %s: it should have waited for the next commit", took)
	}
	// 不能等满整个 hold：写完成就应该返回（否则等于定时轮询）。
	if took > 2500*time.Millisecond {
		t.Fatalf("request took %s: the long poll did not wake up on commit", took)
	}
	recs, err := DecodeReplRecords(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].Ts != head+1 {
		t.Fatalf("long poll returned %d records (want the single new one at ts=%d)", len(recs), head+1)
	}
}

// 落后到 WAL 已被回收：必须 410，而不是「从现存最旧的一条开始给」。
func TestReplEndpointReportsGap(t *testing.T) {
	primary, err := engine.Open(engine.Options{Dir: t.TempDir(), MemtableSize: 1 << 13})
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	for i := 0; i < 400; i++ {
		if _, err := primary.PutRecord("t", fmt.Sprintf("k%03d", i), json.RawMessage(`{"v":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := primary.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	head := primary.LastTs()
	if head < 400 {
		t.Fatalf("head=%d", head)
	}
	srv := httptest.NewServer(New(primary).WithReplication("tok", mustSlots(t)).Routes())
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/v2/repl/wal?replica=r1&shard=0&after=1&applied=1&limit=512", nil)
	req.Header.Set("X-Arc-Repl-Token", "tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusGone {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("want 410 when the requested range was GC'd, got %d: %s", resp.StatusCode, body)
	}
}

func mustSlots(t *testing.T) *repl.Slots {
	t.Helper()
	s, err := repl.Open(filepath.Join(t.TempDir(), "s.json"), 1, time.Second, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// 没配 token 时端点必须根本不存在：避免出现「看起来能复制」的入口。
func TestReplEndpointAbsentWithoutToken(t *testing.T) {
	primary, err := engine.Open(engine.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	srv := httptest.NewServer(New(primary).Routes())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/v2/repl/wal?replica=r1&shard=0&after=0")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 404 && resp.StatusCode != 405 {
		t.Fatalf("replication endpoint must not exist without -repl-token, got %d", resp.StatusCode)
	}
}

// 半同步：主库的写要等副本确认。这条测的是「arc 的 SyncAck 真的在返回前被调用」。
func TestSyncAckBlocksCommit(t *testing.T) {
	dir := t.TempDir()
	var ackErr error
	slow := make(chan struct{})
	eng, err := engine.Open(engine.Options{
		Dir: dir, MemtableSize: 1 << 16,
		SyncAck: func(ts uint64) error {
			<-slow // 卡住，验证写这时代码路径确实在等
			return ackErr
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	done := make(chan error, 1)
	go func() {
		_, err := eng.PutRecord("t", "k", json.RawMessage(`{}`))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("write returned before the replica acked: %v", err)
	case <-time.After(80 * time.Millisecond):
	}
	close(slow)
	if err := <-done; err != nil {
		t.Fatalf("write failed: %v", err)
	}

	ackErr = errors.New("no replica")
	if _, err := eng.PutRecord("t", "k2", json.RawMessage(`{}`)); !errors.Is(err, arc.ErrReplicaAckTimeout) {
		t.Fatalf("want ErrReplicaAckTimeout, got %v", err)
	}
	// 数据必须已经在库里（错误 ≠ 回滚）。
	if _, _, err := eng.GetRecord("t", "k2"); err != nil {
		t.Fatalf("the commit that failed to ack must still be readable: %v", err)
	}
}
