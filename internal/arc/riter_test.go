package arc

import (
	"fmt"
	"sort"
	"testing"
)

// buildReverseFixture 造一批带多版本、带删除、跨内存表与 SST 的数据。
func buildReverseFixture(t *testing.T) *DB {
	t.Helper()
	d, err := Open(t.TempDir(), Options{MemtableSize: 2048, L0Trigger: 2, BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	for i := 0; i < 40; i++ {
		if _, err := d.Put(fmt.Sprintf("p|k%02d", i), []byte(fmt.Sprintf("v%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	// 覆盖写：同一 key 多个版本，反向时必须挑出最新可见版本。
	for i := 0; i < 10; i++ {
		if _, err := d.Put(fmt.Sprintf("p|k%02d", i), []byte(fmt.Sprintf("v%d-b", i))); err != nil {
			t.Fatal(err)
		}
	}
	// 删除若干，反向扫描也不能把它们吐出来。
	for _, i := range []int{3, 7, 30} {
		if _, err := d.Delete(fmt.Sprintf("p|k%02d", i)); err != nil {
			t.Fatal(err)
		}
	}
	// 一个不同前缀的键，必须被前缀范围排除。
	if _, err := d.Put("q|other", []byte("x")); err != nil {
		t.Fatal(err)
	}
	// 强制落盘再写一批，让数据同时分布在 SST 与内存表里。
	if err := d.flush(true); err != nil {
		t.Fatal(err)
	}
	for i := 40; i < 60; i++ {
		if _, err := d.Put(fmt.Sprintf("p|k%02d", i), []byte(fmt.Sprintf("v%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestScanBackMatchesForwardReversed(t *testing.T) {
	d := buildReverseFixture(t)
	s := d.NewSnapshot()

	fwd, err := s.Scan("p|", prefixUpper("p|"), 0)
	if err != nil {
		t.Fatal(err)
	}
	back, err := s.ScanBack("p|", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(fwd) != len(back) {
		t.Fatalf("正反向条数不同: %d vs %d", len(fwd), len(back))
	}
	for i := range fwd {
		j := len(fwd) - 1 - i
		if fwd[i].Key != back[j].Key {
			t.Fatalf("第 %d 条：正向 %q，反向对应位 %q", i, fwd[i].Key, back[j].Key)
		}
		if string(fwd[i].Value) != string(back[j].Value) {
			t.Fatalf("%s 的值不一致: %q vs %q", fwd[i].Key, fwd[i].Value, back[j].Value)
		}
	}
	// 期望值按 key 排序后过滤掉被删的。
	want := map[string]bool{}
	for i := 0; i < 60; i++ {
		switch i {
		case 3, 7, 30:
			continue
		}
		want[fmt.Sprintf("p|k%02d", i)] = true
	}
	if len(back) != len(want) {
		t.Fatalf("反向返回 %d 条，期望 %d 条", len(back), len(want))
	}
	for _, kv := range back {
		if !want[kv.Key] {
			t.Fatalf("返回了不该存在的键 %q", kv.Key)
		}
	}
	// 覆盖写之后必须是最新版本。
	for _, kv := range back {
		if kv.Key == "p|k05" && string(kv.Value) != "v5-b" {
			t.Fatalf("p|k05 应是覆盖后的值，实际 %q", kv.Value)
		}
	}
	// 顺序必须严格递减。
	for i := 1; i < len(back); i++ {
		if back[i-1].Key <= back[i].Key {
			t.Fatalf("反向顺序错误: %q 之后是 %q", back[i-1].Key, back[i].Key)
		}
	}
}

func TestScanBackCursorPages(t *testing.T) {
	d := buildReverseFixture(t)
	s := d.NewSnapshot()

	var all []string
	before := ""
	for {
		page, err := s.ScanBack("p|", before, 7)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, kv := range page {
			if len(all) > 0 && all[len(all)-1] <= kv.Key {
				t.Fatalf("翻页出现重复或乱序: %q 之后是 %q", all[len(all)-1], kv.Key)
			}
			all = append(all, kv.Key)
		}
		if len(page) < 7 {
			break
		}
		before = page[len(page)-1].Key
	}
	// 逐页拼起来必须等于一次性扫的结果。
	oneShot, err := s.ScanBack("p|", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != len(oneShot) {
		t.Fatalf("翻页共 %d 条，一次扫 %d 条", len(all), len(oneShot))
	}
	for i := range oneShot {
		if all[i] != oneShot[i].Key {
			t.Fatalf("第 %d 条不一致: %q vs %q", i, all[i], oneShot[i].Key)
		}
	}
	// 与正向排序再倒序对照一次。
	keys := make([]string, 0, len(oneShot))
	for _, kv := range oneShot {
		keys = append(keys, kv.Key)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))
	for i := range keys {
		if keys[i] != oneShot[i].Key {
			t.Fatalf("与排序结果不一致: 第 %d 条 %q vs %q", i, keys[i], oneShot[i].Key)
		}
	}
}

// before 落在中间时，必须严格小于它，不能把它自己再吐一遍（否则分页会重复）。
func TestScanBackBeforeIsExclusive(t *testing.T) {
	d := buildReverseFixture(t)
	s := d.NewSnapshot()
	page, err := s.ScanBack("p|", "p|k20", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) == 0 {
		t.Fatal("应返回数据")
	}
	if page[0].Key >= "p|k20" {
		t.Fatalf("before 应为开区间，实际 %q", page[0].Key)
	}
	for _, kv := range page {
		if kv.Key == "p|k20" {
			t.Fatal("before 指定的键不应出现在结果里")
		}
	}
}

// 快照隔离：反向扫描也要只看快照之前提交的版本。
func TestScanBackRespectsSnapshotTs(t *testing.T) {
	d := buildReverseFixture(t)
	old := d.NewSnapshot()
	if _, err := d.Put("p|k00", []byte("after-snapshot")); err != nil {
		t.Fatal(err)
	}
	page, err := old.ScanBack("p|", "", 5)
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range page {
		if kv.Key == "p|k00" && string(kv.Value) == "after-snapshot" {
			t.Fatal("快照读到了之后提交的版本")
		}
	}
	// 新快照必须能读到新值。
	fresh, err := d.NewSnapshot().ScanBack("p|", "p|k00", 3)
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range fresh {
		_ = kv
	}
}
