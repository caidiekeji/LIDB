package shard

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/engine"
)

func openTestShards(t *testing.T, dir string, n int) *Shards {
	t.Helper()
	sh, err := Open(Options{Dir: dir, Count: n, Engine: engine.Options{BlockCacheSize: 8 << 20}})
	if err != nil {
		t.Fatalf("open shards: %v", err)
	}
	t.Cleanup(func() { sh.Close() })
	return sh
}

// 分片库的备份必须做到：还原后每片序号一致、记录一条不少、墓碑不回魂。
func TestShardSnapshotRestore(t *testing.T) {
	dir := t.TempDir() + "/db"
	sh := openTestShards(t, dir, 3)

	const n = 300
	for i := 0; i < n; i++ {
		doc := json.RawMessage(fmt.Sprintf(`{"v":%d}`, i))
		if _, err := sh.PutRecord("orders", fmt.Sprintf("o-%04d", i), doc); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 50; i++ {
		if _, err := sh.DeleteRecord("orders", fmt.Sprintf("o-%04d", i)); err != nil {
			t.Fatal(err)
		}
	}

	snap := t.TempDir() + "/snap"
	m, err := sh.SnapshotTo(snap)
	if err != nil {
		t.Fatalf("SnapshotTo: %v", err)
	}
	if m.Shards != 3 || len(m.ShardTs) != 3 {
		t.Fatalf("manifest: %+v", m)
	}
	for i := 0; i < 3; i++ {
		if got := sh.engines[i].Stats().LastTs; got != m.ShardTs[i] {
			t.Fatalf("shard %d: manifest %d, live %d", i, m.ShardTs[i], got)
		}
	}

	back := t.TempDir() + "/back"
	if _, err := RestoreTo(snap, back, Options{Engine: engine.Options{BlockCacheSize: 8 << 20}}); err != nil {
		t.Fatalf("RestoreTo: %v", err)
	}
	r, err := Open(Options{Dir: back, Count: 3, Engine: engine.Options{BlockCacheSize: 8 << 20}})
	if err != nil {
		t.Fatalf("open restored: %v", err)
	}
	defer r.Close()
	for i := 0; i < 3; i++ {
		if got := r.engines[i].Stats().LastTs; got != m.ShardTs[i] {
			t.Fatalf("restored shard %d last_ts=%d want %d", i, got, m.ShardTs[i])
		}
	}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("o-%04d", i)
		_, _, err := r.GetRecord("orders", id)
		if i < 50 {
			if err == nil {
				t.Fatalf("%s came back from the dead", id)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s missing after restore: %v", id, err)
		}
	}
}

// 快照与写入并发：每片快照点之前的写必须一条不少地出现在还原副本里。
// 这是快照最容易出错的地方——把「拷贝的那一刻」当成快照点，就会丢掉刷盘边界到拷贝之间的写。
func TestShardSnapshotUnderWriteLoad(t *testing.T) {
	dir := t.TempDir() + "/db"
	sh := openTestShards(t, dir, 3)

	type written struct {
		id    string
		shard int
		ts    uint64
	}
	var mu sync.Mutex
	var done []written

	stop := make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		for i := 0; i < 2000; i++ {
			id := fmt.Sprintf("k-%05d", i)
			ts, err := sh.PutRecord("evt", id, json.RawMessage(`{"n":1}`))
			if err != nil {
				writerDone <- err
				return
			}
			mu.Lock()
			done = append(done, written{id: id, shard: sh.ShardOf("evt", id), ts: ts})
			mu.Unlock()
			select {
			case <-stop:
				writerDone <- nil
				return
			default:
			}
		}
		writerDone <- nil
	}()

	snap := t.TempDir() + "/snap"
	m, err := sh.SnapshotTo(snap)
	close(stop)
	werr := <-writerDone
	if err != nil {
		t.Fatalf("SnapshotTo: %v", err)
	}
	if werr != nil {
		t.Fatalf("writer: %v", werr)
	}

	back := t.TempDir() + "/back"
	if _, err := RestoreTo(snap, back, Options{Engine: engine.Options{BlockCacheSize: 8 << 20}}); err != nil {
		t.Fatalf("RestoreTo: %v", err)
	}
	r, err := Open(Options{Dir: back, Count: m.Shards, Engine: engine.Options{BlockCacheSize: 8 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	mu.Lock()
	all := append([]written(nil), done...)
	mu.Unlock()
	if len(all) == 0 {
		t.Fatal("nothing was written during the snapshot")
	}
	checked, missing := 0, 0
	for _, w := range all {
		if w.ts > m.ShardTs[w.shard] {
			continue // 快照点之后的写，允许多允许多少
		}
		checked++
		if _, _, err := r.GetRecord("evt", w.id); err != nil {
			missing++
			if missing <= 3 {
				t.Errorf("%s (shard %d ts=%d) is missing from the snapshot", w.id, w.shard, w.ts)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no write fell inside the snapshot window; test proved nothing")
	}
	if missing != 0 {
		// 诊断信息：边界、恢复库各片 ts、以及第一个缺失键的归属，
		// 免得下次只看到「缺了一条」还要重新猜它属于哪片。
		rts := make([]uint64, 0, m.Shards)
		for i := 0; i < r.Len(); i++ {
			rts = append(rts, r.ShardLastTs(i))
		}
		for i := 0; i < m.Shards; i++ {
			d := snap + "/shard-00"
			if m.Shards > 1 {
				d = fmt.Sprintf("%s/shard-%02d", snap, i)
			}
			ents, _ := os.ReadDir(d)
			names := make([]string, 0, len(ents))
			for _, e := range ents {
				names = append(names, e.Name())
			}
			raw, _ := os.ReadFile(d + "/MANIFEST")
			t.Logf("shard %d dir=%v manifest=%s", i, names, string(raw))
		}
		src0 := dir + "/shard-00"
		if ents, cerr := os.ReadDir(dir); cerr == nil {
			names := make([]string, 0, len(ents))
			for _, e := range ents {
				names = append(names, e.Name())
			}
			t.Logf("source root dir=%v", names)
			if _, serr := os.Stat(dir + "/shard-00"); serr == nil {
				src0 = dir + "/shard-00"
			}
		}
		if ents, cerr := os.ReadDir(src0); cerr == nil {
			names := make([]string, 0, len(ents))
			for _, e := range ents {
				names = append(names, e.Name())
			}
			t.Logf("source shard0 dir=%v", names)
			if raw, rerr := os.ReadFile(src0 + "/MANIFEST"); rerr == nil {
				t.Logf("source shard0 manifest=%s", string(raw))
			}
		}
		for _, w := range all {
			if w.shard == 0 && w.ts <= 8 {
				_, _, gerr := r.GetRecord("evt", w.id)
				t.Logf("shard0 ts=%d %s get=%v", w.ts, w.id, gerr)
			}
		}
		t.Fatalf("%d/%d writes at or before the snapshot point are missing; "+
			"snapshot ts=%v restored ts=%v", missing, checked, m.ShardTs, rts)
	}
	t.Logf("verified %d writes across %d shards", checked, m.Shards)
}

// 目标非空必须拒绝；缺清单的快照必须报不完整。
func TestShardSnapshotRejectsBadInput(t *testing.T) {
	sh := openTestShards(t, t.TempDir()+"/db", 2)
	if _, err := sh.SnapshotTo(t.TempDir() + "/snap"); err != nil {
		t.Fatal(err)
	}
	snap := t.TempDir() + "/snap2"
	if _, err := sh.SnapshotTo(snap); err != nil {
		t.Fatal(err)
	}
	if _, err := sh.SnapshotTo(snap); err == nil {
		t.Fatal("second snapshot into the same dir must fail")
	} else if !errors.Is(err, arc.ErrSnapshotDestNotEmpty) {
		t.Fatalf("want ErrSnapshotDestNotEmpty, got %v", err)
	}

	empty := t.TempDir() + "/empty"
	if err := ensureEmpty(empty); err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreTo(empty, t.TempDir()+"/back", Options{}); !errors.Is(err, arc.ErrSnapshotIncomplete) {
		t.Fatalf("want ErrSnapshotIncomplete, got %v", err)
	}
}

// 旧布局（单库直接开在根目录，生产库就是这种）必须能备份与恢复。
// 这条容易漏：把单库快照写成 shard-00/ 之后，恢复出来的是一份空库而不是报错。
func TestShardSnapshotLegacyLayout(t *testing.T) {
	root := t.TempDir() + "/legacy"
	e, err := engine.Open(engine.Options{Dir: root, BlockCacheSize: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutRecord("notes", "n-1", json.RawMessage(`{"t":"hello"}`)); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	sh, err := Open(Options{Dir: root, Engine: engine.Options{BlockCacheSize: 8 << 20}})
	if err != nil {
		t.Fatalf("open legacy: %v", err)
	}
	if sh.Len() != 1 {
		t.Fatalf("legacy dir should hold 1 engine, got %d", sh.Len())
	}
	snap := t.TempDir() + "/snap"
	m, err := sh.SnapshotTo(snap)
	if err != nil {
		sh.Close()
		t.Fatalf("SnapshotTo legacy: %v", err)
	}
	sh.Close()
	if m.Shards != 1 {
		t.Fatalf("legacy snapshot shards=%d", m.Shards)
	}
	if _, err := os.Stat(snap + "/shard-00"); !os.IsNotExist(err) {
		t.Fatal("legacy snapshot must not create shard-00/")
	}

	back := t.TempDir() + "/back"
	if _, err := RestoreTo(snap, back, Options{Engine: engine.Options{BlockCacheSize: 8 << 20}}); err != nil {
		t.Fatalf("RestoreTo legacy: %v", err)
	}
	r, err := Open(Options{Dir: back, Engine: engine.Options{BlockCacheSize: 8 << 20}})
	if err != nil {
		t.Fatalf("open restored legacy: %v", err)
	}
	defer r.Close()
	doc, _, err := r.GetRecord("notes", "n-1")
	if err != nil {
		t.Fatalf("record lost in legacy restore: %v", err)
	}
	if !strings.Contains(string(doc), "hello") {
		t.Fatalf("unexpected doc: %s", doc)
	}
}
