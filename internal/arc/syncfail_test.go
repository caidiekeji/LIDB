package arc

import (
	"errors"
	"strings"
	"testing"
)

// fsync 失败是二义性：这一批已经进了内存表（对读可见），但没有确认落盘。
// 必须做到三件事，否则调用方会活在"写失败了"的错觉里却读到新值：
//  1. 返回明确的 ErrWALSyncFailed，错误文案里说清"可见但未持久"；
//  2. 引擎进只读——继续写会让"哪些提交真的落了盘"永远无法界定；
//  3. 只读状态可观测（Ready/Stats），运维能看出要重启而不是重试。
func TestWALSyncFailureMakesWritesAmbiguousThenReadOnly(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(dir, Options{BlockCacheSize: 1 << 20, SyncWrites: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := d.Put("k", []byte("v1")); err != nil {
		t.Fatalf("基线写失败: %v", err)
	}

	d.wal.mu.Lock()
	d.wal.syncHook = func() error { return errors.New("injected fsync failure: input/output error") }
	d.wal.mu.Unlock()

	ts2, err := d.Put("k", []byte("v2"))
	if !errors.Is(err, ErrWALSyncFailed) {
		t.Fatalf("fsync 失败必须返回 ErrWALSyncFailed，得到 %v", err)
	}
	if ts2 == 0 {
		t.Fatal("失败提交也应返回它拿到的 ts（数据已可见，ts 是调用方判断可见性的依据）")
	}
	if !strings.Contains(err.Error(), "visible") || !strings.Contains(err.Error(), "durable") {
		t.Fatalf("错误文案必须点明二义性（visible but not durable），实际: %v", err)
	}

	// 二义性的另一半：这条数据真的对读可见。测试把这个事实钉住，
	// 免得以后有人"顺手"把失败提交从内存表里回滚，掩盖真实行为。
	got, err := d.Get("k")
	if err != nil {
		t.Fatalf("读失败: %v", err)
	}
	if string(got) != "v2" {
		t.Fatalf("fsync 失败后读到的应是已进内存表的 v2，得到 %q", got)
	}

	// 之后必须拒写（即使盘恢复正常也不自动恢复：失败 fsync 之后文件状态不可知）。
	d.wal.mu.Lock()
	d.wal.syncHook = nil
	d.wal.mu.Unlock()
	if _, err := d.Put("k", []byte("v3")); !errors.Is(err, ErrWALSyncFailed) {
		t.Fatalf("进入只读后必须继续拒绝写，得到 %v", err)
	}

	if err := d.Ready(); !errors.Is(err, ErrWALSyncFailed) {
		t.Fatalf("Ready() 必须反映只读状态，得到 %v", err)
	}
	st := d.Stats()
	if st.SyncErr == "" || st.SyncFails != 1 {
		t.Fatalf("Stats 必须暴露 fsync 失败（SyncErr=%q SyncFails=%d）", st.SyncErr, st.SyncFails)
	}

	// 重启后 WAL 回放决定真相：v2 是否落盘不确定，但库必须能正常打开。
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(dir, Options{BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatalf("重启失败: %v", err)
	}
	defer again.Close()
	if err := again.Ready(); err != nil {
		t.Fatalf("重启后必须可写（只读状态不是持久的）: %v", err)
	}
}
