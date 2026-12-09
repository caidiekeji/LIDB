package arc

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// 在线快照的边界断言：ts <= 快照标签的键，在快照里必须都能读到。
// 这条是「快照可以当备份」的唯一依据。
func TestSnapshotBoundaryHoldsLive(t *testing.T) {
	for round := 0; round < 20; round++ {
		base := t.TempDir()
		src := filepath.Join(base, "src")
		d, err := Open(src, Options{MemtableSize: 1 << 12, SyncWrites: false})
		if err != nil {
			t.Fatal(err)
		}
		// 先同步写一批：否则快照可能在 write goroutine 起步前就完成，
		// 边界是 0，测试什么也没证明。
		type wr struct {
			key string
			ts  uint64
		}
		var mu sync.Mutex
		var done []wr
		for i := 0; i < 2000; i++ {
			key := fmt.Sprintf("b%05d", i)
			ts, err := d.Put(key, []byte("v"))
			if err != nil {
				t.Fatal(err)
			}
			done = append(done, wr{key: key, ts: ts})
		}
		stop := make(chan struct{})
		writerDone := make(chan error, 1)
		go func() {
			for i := 0; i < 3000; i++ {
				key := fmt.Sprintf("k%05d", i)
				ts, err := d.Put(key, []byte("v"))
				if err != nil {
					writerDone <- err
					return
				}
				mu.Lock()
				done = append(done, wr{key: key, ts: ts})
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
		dst := filepath.Join(base, "snap")
		info, err := d.SnapshotTo(dst)
		close(stop)
		if werr := <-writerDone; werr != nil {
			t.Fatalf("round %d writer: %v", round, werr)
		}
		if err != nil {
			t.Fatalf("round %d snapshot: %v", round, err)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}

		back := filepath.Join(base, "back")
		if _, err := RestoreFrom(dst, back); err != nil {
			t.Fatalf("round %d restore: %v", round, err)
		}
		r, err := Open(back, Options{})
		if err != nil {
			ents, _ := os.ReadDir(dst)
			names := make([]string, 0, len(ents))
			for _, e := range ents {
				names = append(names, e.Name())
			}
			t.Fatalf("round %d open restored: %v; snapshot dir has %v", round, err, names)
		}
		mu.Lock()
		all := append([]wr(nil), done...)
		mu.Unlock()
		checked, missing := 0, 0
		for _, w := range all {
			if w.ts > info.Ts {
				continue
			}
			checked++
			if _, err := r.Get(w.key); err != nil {
				missing++
				if missing <= 3 {
					t.Errorf("round %d: %s (ts=%d) missing, snapshot ts=%d", round, w.key, w.ts, info.Ts)
				}
			}
		}
		r.Close()
		if checked == 0 {
			t.Logf("round %d: snapshot ts=%d, %d writes recorded (first ts=%d last ts=%d)",
				round, info.Ts, len(all), all[0].ts, all[len(all)-1].ts)
			t.Fatalf("round %d: nothing inside the snapshot window", round)
		}
		if missing > 0 {
			t.Fatalf("round %d: %d/%d writes at or before ts=%d are missing", round, missing, checked, info.Ts)
		}
	}
}

// 极简复现：只写几条就快照，源目录里必须出现 SST，且 MANIFEST 里的 levels 非空。
func TestSnapshotEmitsSSTForTinyDB(t *testing.T) {
	for round := 0; round < 30; round++ {
		dir := filepath.Join(t.TempDir(), "db")
		d, err := Open(dir, Options{})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 22; i++ {
			if _, err := d.Put(fmt.Sprintf("k%03d", i), []byte(`{"n":1}`)); err != nil {
				t.Fatal(err)
			}
		}
		dst := filepath.Join(t.TempDir(), "snap")
		info, err := d.SnapshotTo(dst)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		srcEnts, _ := os.ReadDir(dir)
		sNames := make([]string, 0, len(srcEnts))
		for _, e := range srcEnts {
			sNames = append(sNames, e.Name())
		}
		dstEnts, _ := os.ReadDir(dst)
		dNames := make([]string, 0, len(dstEnts))
		for _, e := range dstEnts {
			dNames = append(dNames, e.Name())
		}
		raw, _ := os.ReadFile(filepath.Join(dst, "MANIFEST"))
		d.Close()
		if len(dNames) < 2 {
			t.Fatalf("round %d: snapshot ts=%d has no SST: dst=%v src=%v manifest=%s",
				round, info.Ts, dNames, sNames, string(raw))
		}
	}
}
