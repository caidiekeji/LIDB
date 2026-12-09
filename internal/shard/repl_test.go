package shard_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/caidiekeji/LIDB/internal/api2"
	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/repl"
	"github.com/caidiekeji/LIDB/internal/shard"
)

// 分片模式的物理复制：3 片，每片一套 ts 空间；从库必须逐片追平且逐键一致。
func TestShardedReplication(t *testing.T) {
	primary, err := shard.Open(shard.Options{Dir: t.TempDir(), Count: 3, Engine: engine.Options{MemtableSize: 1 << 15}})
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	// 内存表给大：让 100 条小记录都停在当前活动 WAL 里，不触发刷盘回收，
	// 这样从库可以从 ts=1 连续接上（等价于「刚建库就挂从库」的上线路径）。
	for i := 0; i < 60; i++ {
		if _, err := primary.PutRecord("t", fmt.Sprintf("k%03d", i), json.RawMessage(`{"n":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(api2.New(primary).WithReplication("tok", openSlots(t)).Routes())
	defer srv.Close()

	replicaDir := t.TempDir()
	replica, err := shard.Open(shard.Options{
		Dir:    replicaDir,
		Count:  3,
		Engine: engine.Options{MemtableSize: 8 << 20, ReadOnlyReplica: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	if replica.Len() != 3 {
		t.Fatalf("replica has %d shards, want 3", replica.Len())
	}

	for i := 60; i < 100; i++ {
		if _, err := primary.PutRecord("t", fmt.Sprintf("k%03d", i), json.RawMessage(`{"n":2}`)); err != nil {
			t.Fatal(err)
		}
	}
	for sh := 0; sh < replica.Len(); sh++ {
		after := replica.ShardLastTs(sh)
		recs, head, err := fetchShard(srv.URL, "tok", "r1", sh, after)
		if err != nil {
			t.Fatalf("shard %d fetch: %v", sh, err)
		}
		if _, err := replica.ApplyReplicated(sh, recs); err != nil {
			t.Fatalf("shard %d apply: %v", sh, err)
		}
		if replica.ShardLastTs(sh) != head {
			t.Fatalf("shard %d local ts=%d, primary head=%d", sh, replica.ShardLastTs(sh), head)
		}
	}

	for i := 0; i < 100; i++ {
		k := fmt.Sprintf("k%03d", i)
		pv, _, perr := primary.GetRecord("t", k)
		rv, _, rerr := replica.GetRecord("t", k)
		if perr != nil || rerr != nil {
			t.Fatalf("%s: primary err=%v replica err=%v", k, perr, rerr)
		}
		if string(pv) != string(rv) {
			t.Fatalf("%s differs: %s vs %s", k, pv, rv)
		}
	}

	// 每一片都要拒绝本地写（只挂第一片就是假从库）。
	if _, err := replica.PutRecord("t", "k999", json.RawMessage(`{}`)); err == nil {
		t.Fatal("sharded replica accepted a local write")
	}
}

func openSlots(t *testing.T) *repl.Slots {
	t.Helper()
	s, err := repl.Open(filepath.Join(t.TempDir(), "s.json"), 1, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func fetchShard(base, token, id string, sh int, after uint64) ([]arc.ReplRecord, uint64, error) {
	u := fmt.Sprintf("%s/v2/repl/wal?replica=%s&shard=%d&after=%d&applied=%d&limit=512",
		base, url.QueryEscape(id), sh, after, after)
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("X-Arc-Repl-Token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("http %d: %s", resp.StatusCode, body)
	}
	var head struct {
		Head uint64 `json:"head"`
	}
	_ = json.Unmarshal(body, &head)
	recs, err := api2.DecodeReplRecords(body)
	return recs, head.Head, err
}
