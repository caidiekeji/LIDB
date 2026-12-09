package arc

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// Verify 必须在健康库上保持沉默，在结构被破坏时明确报出来。
func TestVerifyReportsLevelOverlap(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Dir: dir, MemtableSize: 2048, L0Trigger: 2, LevelSize: []int64{16 << 10, 64 << 10, 256 << 10}}
	db, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := 0; i < 400; i++ {
		if _, err := db.Put(fmt.Sprintf("k%05d", i), bytes.Repeat([]byte("v"), 80)); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	if issues, err := db.Verify(); err != nil || len(issues) != 0 {
		t.Fatalf("healthy db reported issues: %v %v", issues, err)
	}

	// 造一个 L0 文件：写完只刷盘、不等压实，L0 里就有独立文件了。
	for i := 0; i < 40; i++ {
		if _, err := db.Put(fmt.Sprintf("z%05d", i), bytes.Repeat([]byte("w"), 80)); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.flush(true); err != nil {
		t.Fatal(err)
	}

	// 人为把 L0 的一个文件塞进 L1：两层之间的数据天然重叠，Verify 必须报出来。
	db.mu.Lock()
	if len(db.levels[0]) == 0 || len(db.levels[1]) == 0 {
		db.mu.Unlock()
		t.Skip("layout has no L0+L1 files to shuffle")
	}
	stolen := db.levels[0][0]
	db.levels[1] = append([]*sstReader{stolen}, db.levels[1]...)
	db.mu.Unlock()

	issues, err := db.Verify()
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) == 0 {
		t.Fatal("Verify accepted an overlapping level")
	}
	overlap := false
	for _, is := range issues {
		if strings.Contains(is.Msg, "重叠") {
			overlap = true
		}
	}
	if !overlap {
		t.Fatalf("no overlap issue reported: %v", issues)
	}
}
