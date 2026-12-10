package arc

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// PITR 的端到端语义：从一份「更早」的快照出发，加上 WAL 归档，
// 恢复到中间的某个提交序号，且序号之后的写入必须消失。
func TestPITRRestoresToCutoff(t *testing.T) {
	dir := t.TempDir()
	arch := t.TempDir()
	db, err := Open(dir, Options{WALArchiveDir: arch, MemtableSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	put := func(i int) uint64 {
		ts, err := db.Put(fmt.Sprintf("k%02d", i), []byte(fmt.Sprintf("v%d", i)))
		if err != nil {
			t.Fatal(err)
		}
		return ts
	}

	var tsCut uint64
	for i := 0; i < 10; i++ {
		put(i)
	}
	if err := db.flush(true); err != nil { // 轮转 WAL → 归档第一段
		t.Fatal(err)
	}
	base := t.TempDir()
	if _, err := db.SnapshotTo(base); err != nil {
		t.Fatal(err)
	}

	for i := 10; i < 20; i++ {
		ts := put(i)
		if i == 14 {
			tsCut = ts
		}
	}
	if err := db.flush(true); err != nil {
		t.Fatal(err)
	}
	for i := 20; i < 30; i++ {
		put(i)
	}
	if err := db.flush(true); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if tsCut == 0 {
		t.Fatal("没有记录到 cutoff 序号")
	}

	restored := t.TempDir()
	if _, err := RestoreFrom(base, restored); err != nil {
		t.Fatal(err)
	}
	rdb, err := Open(restored, Options{PITRCutoff: tsCut, PITRArchiveDir: arch})
	if err != nil {
		t.Fatal(err)
	}
	rep := rdb.PITRReportOf()
	if rep == nil || rep.AppliedTs != tsCut {
		t.Fatalf("报告不对: %+v (want applied=%d)", rep, tsCut)
	}
	for i := 0; i < 15; i++ {
		if _, err := rdb.Get(fmt.Sprintf("k%02d", i)); err != nil {
			t.Fatalf("k%02d 应该还在（<= cutoff）: %v", i, err)
		}
	}
	for i := 15; i < 30; i++ {
		if _, err := rdb.Get(fmt.Sprintf("k%02d", i)); err == nil {
			t.Fatalf("k%02d 属于 cutoff 之后，必须不存在", i)
		}
	}
	if err := rdb.Close(); err != nil {
		t.Fatal(err)
	}

	// 恢复出来的目录要能再正常打开一次（数据已落 SST、旧 WAL 已清）。
	again, err := Open(restored, Options{})
	if err != nil {
		t.Fatalf("恢复目录不能重新打开: %v", err)
	}
	defer again.Close()
	if _, err := again.Get("k14"); err != nil {
		t.Fatalf("重开之后 k14 丢了: %v", err)
	}
	if _, err := again.Get("k15"); err == nil {
		t.Fatal("重开之后出现了 cutoff 之后的 k15")
	}
}

// 归档缺一段时必须失败：宁可报错，也不能产出「少了半天数据但看起来正常」的库。
func TestPITRRefusesGapInArchive(t *testing.T) {
	dir := t.TempDir()
	arch := t.TempDir()
	db, err := Open(dir, Options{WALArchiveDir: arch, MemtableSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	var tsCut uint64
	for i := 0; i < 5; i++ {
		if _, err := db.Put(fmt.Sprintf("a%d", i), []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.flush(true); err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	if _, err := db.SnapshotTo(base); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		ts, err := db.Put(fmt.Sprintf("b%d", i), []byte("y"))
		if err != nil {
			t.Fatal(err)
		}
		tsCut = ts
	}
	if err := db.flush(true); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := db.Put(fmt.Sprintf("c%d", i), []byte("z")); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.flush(true); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// 造一个「只有头尾、中间缺失」的归档：剩下第一段和最后一段，6..10 这一段没了。
	files, err := archiveFiles(arch)
	if err != nil || len(files) < 3 {
		t.Fatalf("归档文件不足: %v %v", files, err)
	}
	gapped := t.TempDir()
	for _, src := range []string{files[0], files[len(files)-1]} {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gapped, filepath.Base(src)), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	restored := t.TempDir()
	if _, err := RestoreFrom(base, restored); err != nil {
		t.Fatal(err)
	}
	if rdb, err := Open(restored, Options{PITRCutoff: tsCut, PITRArchiveDir: gapped}); err == nil {
		t.Logf("报告: %+v lastTs=%d", rdb.PITRReportOf(), rdb.LastTs())
		rdb.Close()
		t.Fatal("归档有缺口却恢复成功了——这会静默丢数据")
	}
	// 失败时不能留下一个能打开的「半成品」目录
	if _, err := os.Stat(filepath.Join(restored, "MANIFEST")); err != nil {
		t.Fatalf("基线 MANIFEST 不该被破坏: %v", err)
	}
}

// 目标序号早于基线时直接拒绝：SST 里的「未来版本」撤不掉。
func TestPITRRefusesCutoffBeforeBase(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, Options{MemtableSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		if _, err := db.Put(fmt.Sprintf("k%d", i), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.flush(true); err != nil {
		t.Fatal(err)
	}
	last := db.LastTs()
	base := t.TempDir()
	if _, err := db.SnapshotTo(base); err != nil {
		t.Fatal(err)
	}
	db.Close()

	restored := t.TempDir()
	if _, err := RestoreFrom(base, restored); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(restored, Options{PITRCutoff: last - 3, PITRArchiveDir: t.TempDir()}); err == nil {
		t.Fatal("目标序号早于基线却成功了")
	}
}
