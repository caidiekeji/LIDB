package arc

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// forceCompactAll 把每一层都压到下一层，直到除最底层外全空。
// 回收只在「输出落进最底层」时才允许丢墓碑，所以测试必须先真正压到底。
func forceCompactAll(t *testing.T, d *DB) {
	t.Helper()
	for {
		moved := false
		for lvl := 0; lvl < len(d.levels)-1; lvl++ {
			d.compactMu.Lock()
			d.mu.Lock()
			if len(d.levels[lvl]) == 0 {
				d.mu.Unlock()
				d.compactMu.Unlock()
				continue
			}
			inputs := append([]*sstReader(nil), d.levels[lvl]...)
			var overlaps []*sstReader
			for _, r := range d.levels[lvl+1] {
				if fileOverlaps(r, inputs) {
					overlaps = append(overlaps, r)
				}
			}
			d.mu.Unlock()
			err := d.compact(lvl, inputs, overlaps)
			d.compactMu.Unlock()
			if err != nil {
				t.Fatalf("compact L%d: %v", lvl, err)
			}
			moved = true
		}
		if !moved {
			// 上层压空了，剩下的事由底层自回收完成（生产里由后台按分钟触发）。
			if err := d.compactBottom(); err != nil {
				t.Fatalf("bottom gc: %v", err)
			}
			return
		}
	}
}

// versionsOf 数一个 user key 在磁盘上还剩多少个版本（含墓碑）。
func versionsOf(t *testing.T, d *DB, key string) int {
	t.Helper()
	d.mu.RLock()
	defer d.mu.RUnlock()
	n := 0
	for _, lvl := range d.levels {
		for _, r := range lvl {
			r.acquire()
			err := r.iterate(func(k internalKey, _ []byte, _ bool) bool {
				if k.user == key {
					n++
				}
				return true
			})
			r.release()
			if err != nil {
				t.Fatalf("iterate: %v", err)
			}
		}
	}
	return n
}

func gcTestDB(t *testing.T, keep int, window bool) *DB {
	t.Helper()
	hist := -1 // 不保留历史：让回收立刻生效，不用等 24h
	if window {
		hist = 0
	}
	d, err := Open(t.TempDir(), Options{
		MemtableSize:  4 << 10,
		L0Trigger:     2,
		LevelSize:     []int64{4 << 10, 8 << 10, 16 << 10},
		KeepVersions:  keep,
		HistoryWindow: timeDuration(hist),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestReclaimKeepsOnlyNewestVersions(t *testing.T) {
	d := gcTestDB(t, 2, false)
	for i := 0; i < 30; i++ {
		if _, err := d.Put("k", []byte(fmt.Sprintf("v%d", i))); err != nil {
			t.Fatal(err)
		}
		if i%5 == 0 {
			if err := d.flush(true); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := d.flush(true); err != nil {
		t.Fatal(err)
	}
	forceCompactAll(t, d)

	// 值必须还是最后写的那一个——回收只能丢旧版本，不能丢最新版本。
	v, err := d.Get("k")
	if err != nil || string(v) != "v29" {
		t.Fatalf("Get = %q, %v; 期望 v29", v, err)
	}
	n := versionsOf(t, d, "k")
	if n > 2 {
		t.Fatalf("压实后还剩 %d 个版本，期望 <= 2", n)
	}
	if n == 0 {
		t.Fatal("最新版本被回收掉了")
	}
}

func TestReclaimDropsTombstoneWithoutResurrection(t *testing.T) {
	d := gcTestDB(t, 2, false)
	for i := 0; i < 6; i++ {
		if _, err := d.Put("k", []byte(fmt.Sprintf("v%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.flush(true); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Delete("k"); err != nil {
		t.Fatal(err)
	}
	if err := d.flush(true); err != nil {
		t.Fatal(err)
	}
	forceCompactAll(t, d)

	// 核心断言：墓碑和它遮蔽的所有旧版本一起消失，读回来必须是「不存在」。
	// 只丢墓碑会留下 v5，删除就复活了。
	if _, err := d.Get("k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删掉的键读回来了: %v", err)
	}
	if n := versionsOf(t, d, "k"); n != 0 {
		t.Fatalf("底层压实后仍残留 %d 个版本", n)
	}
}

func TestHistoryWindowBlocksReclaim(t *testing.T) {
	d := gcTestDB(t, 2, true) // window=true → HistoryWindow 0 按默认 24h 处理
	for i := 0; i < 10; i++ {
		if _, err := d.Put("k", []byte(fmt.Sprintf("v%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.flush(true); err != nil {
		t.Fatal(err)
	}
	forceCompactAll(t, d)
	// 刚写的数据全在 24h 窗口内，一个版本都不许丢。
	if n := versionsOf(t, d, "k"); n != 10 {
		t.Fatalf("窗口内被回收了：剩 %d 个版本，期望 10", n)
	}
	if got := d.EarliestTs(); got != 0 {
		t.Fatalf("窗口内 EarliestTs 不该推进，实际 %d", got)
	}
}

func TestReclaimedHistoryIsRejected(t *testing.T) {
	d := gcTestDB(t, 1, false)
	if _, err := d.Put("k", []byte("old")); err != nil {
		t.Fatal(err)
	}
	oldTs := d.LastTs()
	if err := d.flush(true); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := d.Put("k", []byte("new")); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.flush(true); err != nil {
		t.Fatal(err)
	}
	forceCompactAll(t, d)

	earliest := d.EarliestTs()
	if earliest == 0 {
		t.Fatal("回收后 EarliestTs 应已推进")
	}
	if _, err := d.NewSnapshotAt(oldTs).Get("k"); !errors.Is(err, ErrHistoryUnavailable) {
		t.Fatalf("读已回收的历史应报 ErrHistoryUnavailable，实际 %v", err)
	}
	if _, err := d.NewSnapshotAt(d.LastTs()).Get("k"); err != nil {
		t.Fatalf("读最新版本不该受影响: %v", err)
	}
}

// EarliestTs 必须跨重启保持：重启后历史读不能又「以为数据还在」。
func TestEarliestTsSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(dir, Options{MemtableSize: 4 << 10, L0Trigger: 2,
		LevelSize: []int64{4 << 10, 8 << 10, 16 << 10}, KeepVersions: 1, HistoryWindow: timeDuration(-1)})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err := d.Put("k", []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	oldTs := d.LastTs()
	if err := d.flush(true); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := d.Put("k", []byte("y")); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.flush(true); err != nil {
		t.Fatal(err)
	}
	forceCompactAll(t, d)
	want := d.EarliestTs()
	if want == 0 {
		t.Fatal("未发生回收")
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d2, err := Open(dir, Options{MemtableSize: 4 << 10, L0Trigger: 2,
		LevelSize: []int64{4 << 10, 8 << 10, 16 << 10}, KeepVersions: 1, HistoryWindow: timeDuration(-1)})
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if got := d2.EarliestTs(); got != want {
		t.Fatalf("重启后 EarliestTs = %d，期望 %d", got, want)
	}
	if _, err := d2.NewSnapshotAt(oldTs).Get("k"); !errors.Is(err, ErrHistoryUnavailable) {
		t.Fatalf("重启后读已回收历史应报错，实际 %v", err)
	}
}

// timeDuration 把「秒或负标记」转成 time.Duration，避免测试里到处写 time.Hour。
func timeDuration(v int) time.Duration {
	if v <= 0 {
		return time.Duration(v) * time.Second
	}
	return time.Duration(v) * time.Hour
}

// 时间窗口真正生效：窗口设 1s，等窗口过去后压实才允许回收。
func TestHistoryWindowExpiresByTime(t *testing.T) {
	d, err := Open(t.TempDir(), Options{MemtableSize: 4 << 10, L0Trigger: 2,
		LevelSize: []int64{4 << 10, 8 << 10, 16 << 10}, KeepVersions: 2,
		HistoryWindow: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for i := 0; i < 6; i++ {
		if _, err := d.Put("k", []byte(fmt.Sprintf("v%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.flush(true); err != nil {
		t.Fatal(err)
	}
	forceCompactAll(t, d)
	if n := versionsOf(t, d, "k"); n != 6 {
		t.Fatalf("窗口内被回收：剩 %d 个版本", n)
	}
	// 再写一条不同 key 的提交，产生一个「晚于旧采样点」的新采样，
	// 让回收点能推进到 6 号版本之后；时间窗口语义要求保守，
	// 没有采样点就只能停在上一个采样对应的 ts 上。
	time.Sleep(1100 * time.Millisecond)
	if _, err := d.Put("z", []byte("x")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	forceCompactAll(t, d)
	if n := versionsOf(t, d, "k"); n > 2 {
		t.Fatalf("窗口过期后仍剩 %d 个版本，期望 <= 2", n)
	}
}

// 活跃增量消费者要把回收点钉住：否则副本刚拉到一半就被甩开。
func TestChangesCursorPinsReclaim(t *testing.T) {
	d := gcTestDB(t, 1, false)
	if _, err := d.Put("k", []byte("v0")); err != nil {
		t.Fatal(err)
	}
	pinned := d.LastTs()
	d.NoteChangesCursor("replica-1", pinned)
	for i := 0; i < 5; i++ {
		if _, err := d.Put("k", []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.flush(true); err != nil {
		t.Fatal(err)
	}
	forceCompactAll(t, d)
	// 回收点被压在 pinned，pinned 之前没东西可丢，pinned 之后每 key 保留 1 个版本。
	// 关键是：pinned 那一刻的历史必须还能读。
	if _, err := d.NewSnapshotAt(pinned).Get("k"); err != nil {
		t.Fatalf("被消费者钉住的历史不该被回收: %v", err)
	}
	if got := d.EarliestTs(); got > pinned {
		t.Fatalf("EarliestTs=%d 超过了消费者水位 %d", got, pinned)
	}
}

// 回收必须留下「历史窗口边界那一版」。
//
// EarliestTs 的语义是「ts >= EarliestTs 的历史保证可读」，所以 ts == EarliestTs
// 的读必须能拿到「ts <= EarliestTs 的最新一版」。原来 ts < Cut 的版本按
// 「seen >= Keep 就丢」处理，而 seen 把 ts >= Cut 的版本也算进去了：热点键在
// 窗口内被改 Keep 次之后，边界那一版就被挤掉，ts == EarliestTs 的读返回
// key not found（是错答案，不是 history_unavailable）。
func TestReclaimKeepsHistoryBoundaryVersion(t *testing.T) {
	d, err := Open(t.TempDir(), Options{
		MemtableSize:  4 << 10,
		L0Trigger:     2,
		LevelSize:     []int64{4 << 10, 8 << 10, 16 << 10},
		KeepVersions:  3,
		HistoryWindow: 200 * time.Millisecond, // 短窗口：Cut 才能落在中间
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	// Cut = 9：手工放一个「远在窗口之外」的采样点，reclaimPoint 会取到它。
	d.mu.Lock()
	d.samples = []tsSample{{Ts: 9, At: time.Now().Add(-time.Hour).UnixNano()}}
	d.man.EarliestTs = 0
	d.mu.Unlock()

	// ts=1..5 写 5 版（都在 Cut 之前，配额只有 Keep-1=2 → 必然要丢 3 个）。
	for i := 1; i <= 5; i++ {
		ts, err := d.Put("k", []byte(fmt.Sprintf("v%d", i)))
		if err != nil {
			t.Fatal(err)
		}
		if ts != uint64(i) {
			t.Fatalf("第 %d 版的 ts=%d（用例依赖精确 ts）", i, ts)
		}
	}
	// 把 ts 推到 9，再在 Cut 之后写 v6/v7/v8（ts = 10/11/12）。
	for i := 0; i < 4; i++ {
		if _, err := d.Put(fmt.Sprintf("f%02d", i), []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	for i, v := range []string{"v6", "v7", "v8"} {
		ts, err := d.Put("k", []byte(v))
		if err != nil {
			t.Fatal(err)
		}
		if want := uint64(10 + i); ts != want {
			t.Fatalf("%s 的 ts=%d，期望 %d", v, ts, want)
		}
	}
	if err := d.flush(true); err != nil {
		t.Fatal(err)
	}
	forceCompactAll(t, d)

	if got := d.EarliestTs(); got != 9 {
		t.Fatalf("EarliestTs=%d，期望 9（前提：本轮确实丢了版本）", got)
	}
	if v, err := d.Get("k"); err != nil || string(v) != "v8" {
		t.Fatalf("最新值 = %q, %v；期望 v8", v, err)
	}
	// 核心断言：ts == EarliestTs 必须给出正确的历史值（ts=5 的 v5），
	// 不能是 ErrNotFound。ts=5 是最新一个 ts < Cut 的版本，正是边界版本。
	v, err := d.NewSnapshotAt(9).Get("k")
	if errors.Is(err, ErrNotFound) {
		t.Fatalf("ts=9（== EarliestTs）读回 key not found；边界版本（ts=5）被回收了")
	}
	if err != nil {
		t.Fatalf("ts=9 读失败: %v", err)
	}
	if string(v) != "v5" {
		t.Fatalf("ts=9 读到 %q，期望 v5", v)
	}
	// 窗口内（>= Cut）的每一版都必须仍可按 ts 读回自己的值。
	for ts, want := range map[uint64]string{10: "v6", 11: "v7", 12: "v8"} {
		if v, err := d.NewSnapshotAt(ts).Get("k"); err != nil || string(v) != want {
			t.Fatalf("ts=%d 读到 %q, %v；期望 %s", ts, v, err, want)
		}
	}
	// 早于 EarliestTs 的读必须明确报错，而不是给出 v5 或 not found。
	if _, err := d.NewSnapshotAt(4).Get("k"); !errors.Is(err, ErrHistoryUnavailable) {
		t.Fatalf("ts=4 应报 ErrHistoryUnavailable，实际 %v", err)
	}
}
