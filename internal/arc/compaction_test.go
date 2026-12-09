package arc

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestCompactionKeepsLevelsDisjoint 钉住「压实不能让同一层出现区间重叠」这条不变量：
// 先在 Close 之前验一遍，再重开验一遍，任何一次丢失都直接失败。
//
// 背景：L0 下沉时若只挑「与某个 input 相交」的下一层文件参与归并，L0 两段互不相连的
// 键区间会合出一个首末键跨过下一层中间文件的新文件，层内立刻重叠；读路径对 L1+ 按
// 区间只定位一个文件，重启后就有一批键查不到（实测约 1/40 概率丢 78 个键）。
func TestCompactionKeepsLevelsDisjoint(t *testing.T) {
	for round := 0; round < 30; round++ {
		dir := filepath.Join(t.TempDir(), "db")
		opts := Options{
			Dir:          dir,
			MemtableSize: 2048,
			L0Trigger:    2,
			LevelSize:    []int64{16 << 10, 64 << 10, 256 << 10},
		}
		db, err := Open(dir, opts)
		if err != nil {
			t.Fatal(err)
		}
		const n = 800
		for i := 0; i < n; i++ {
			if _, err := db.Put(fmt.Sprintf("k%05d", i), bytes.Repeat([]byte("v"), 80)); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < n; i += 5 {
			if _, err := db.Delete(fmt.Sprintf("k%05d", i)); err != nil {
				t.Fatal(err)
			}
		}
		var liveBefore []string
		for i := 0; i < n; i++ {
			k := fmt.Sprintf("k%05d", i)
			_, gerr := db.Get(k)
			if i%5 == 0 {
				if gerr == nil {
					t.Fatalf("round %d: %s should be deleted before close", round, k)
				}
				continue
			}
			if gerr != nil {
				liveBefore = append(liveBefore, k)
			}
		}
		if db.levelsOverlap() {
			t.Logf("round %d: level overlap before close", round)
			db.dumpLevelsForTest(t)
			db.Close()
			t.Fatalf("round %d: compaction left overlapping files in one level", round)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		ents, _ := os.ReadDir(dir)
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			names = append(names, e.Name())
		}
		db2, err := Open(dir, opts)
		if err != nil {
			t.Fatal(err)
		}
		var lost []string
		for _, k := range liveBefore {
			if _, gerr := db2.Get(k); gerr != nil {
				lost = append(lost, k)
			}
		}
		if len(lost) > 0 {
			t.Logf("round %d: %d keys lost across reopen, first=%v", round, len(lost), lost[:min(5, len(lost))])
			db2.dumpLevelsForTest(t)
			db2.Close()
			t.Fatalf("round %d: reopen lost %d live keys (lost before close: %d); files=%v",
				round, len(lost), 0, names)
		}
		db2.Close()
	}
}

// levelsOverlap 报告各层内是否存在键区间重叠（L1+ 必须不重叠）。
func (d *DB) levelsOverlap() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for lvl := 1; lvl < len(d.levels); lvl++ {
		prev := ""
		for _, r := range d.levels[lvl] {
			if prev != "" && prev >= r.smallest {
				return true
			}
			prev = r.largest
		}
	}
	return false
}

func sstRealRange(r *sstReader) (string, string, int) {
	r.acquire()
	defer r.release()
	it := newSSTIter(r)
	var first, last string
	n := 0
	for it.valid() {
		u := it.entry().k.user
		if n == 0 {
			first = u
		}
		last = u
		n++
		if err := it.next(); err != nil {
			break
		}
	}
	return first, last, n
}

func (d *DB) dumpLevelsForTest(t *testing.T) {
	t.Helper()
	d.mu.RLock()
	defer d.mu.RUnlock()
	for lvl, rs := range d.levels {
		t.Logf("level %d: %d files, man=%d", lvl, len(rs), len(d.man.Levels[lvl]))
		for i, r := range rs {
			rf, rl, cnt := sstRealRange(r)
			var m fileMeta
			if i < len(d.man.Levels[lvl]) {
				m = d.man.Levels[lvl][i]
			}
			t.Logf("  file num=%d path=%s man=[%q,%q] real=[%q,%q] keys=%d",
				r.num, filepath.Base(r.path), m.Smallest, m.Largest, rf, rl, cnt)
		}
	}
	t.Logf("earliest_ts=%d last_ts=%d", d.man.EarliestTs, d.man.LastTs)
}
