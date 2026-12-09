package arc

import (
	"errors"
	"testing"
	"time"
)

// 刷盘失败必须是「可见的失败 + 拒绝新写」，而不是静默空转。
// 旧实现里 writeOutput 失败后 imm 留在原地，flush 入口又因为 imm != nil 返回 nil，
// 后台每次唤醒都「成功」返回、mem 继续涨到 OOM，健康检查全绿。
func TestFlushFailureIsVisibleAndBackpressures(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(dir, Options{MemtableSize: 4 << 10, SyncWrites: false})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := d.Update(func(tx *Tx) error { tx.Put("k1", []byte("v1")); return nil }); err != nil {
		t.Fatal(err)
	}

	boom := errors.New("simulated sst write failure")
	d.failSSTWrite = func() error { return boom }

	// 强制刷盘：必须返回错误，而不是 nil。
	if err := d.flush(true); err == nil {
		t.Fatal("刷盘失败必须返回错误")
	}

	st := d.Stats()
	if st.BgErr == "" {
		t.Fatal("刷盘失败后 Stats().BgErr 必须非空（健康检查要能看到）")
	}
	if st.FlushFails == 0 {
		t.Fatal("失败次数没有记录")
	}
	if err := d.Ready(); err == nil {
		t.Fatal("刷盘失败后 Ready() 必须报不可写")
	}
	// 失败后写请求必须被背压挡回，不能继续收写把内存吃满。
	if _, err := d.Update(func(tx *Tx) error { tx.Put("k2", []byte("v2")); return nil }); !errors.Is(err, ErrBackpressure) {
		t.Fatalf("刷盘失败后的写应返回 ErrBackpressure，实际 %v", err)
	}

	// 磁盘恢复：清掉注入，强制刷一次。引擎必须自己转回可写，旧数据不丢。
	d.failSSTWrite = nil
	if err := d.flush(true); err != nil {
		t.Fatalf("恢复后刷盘应成功: %v", err)
	}
	if err := d.Ready(); err != nil {
		t.Fatalf("恢复后 Ready 应通过: %v", err)
	}
	if st := d.Stats(); st.FlushFails != 0 || st.BgErr != "" {
		t.Fatalf("成功后失败状态应清零: %+v", st)
	}
	if _, err := d.Update(func(tx *Tx) error { tx.Put("k3", []byte("v3")); return nil }); err != nil {
		t.Fatalf("恢复后应能继续写: %v", err)
	}
	// k1 是从「失败的那张 imm」里刷出去的，必须还读得到。
	if v, err := d.Get("k1"); err != nil || string(v) != "v1" {
		t.Fatalf("刷盘重试后旧数据丢了: v=%q err=%v", v, err)
	}
}

// 后台重试要真的把库从失败状态拉回来，不需要人工干预。
func TestFlushRecoversThroughBackgroundRetry(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(dir, Options{MemtableSize: 4 << 10})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := d.Update(func(tx *Tx) error { tx.Put("a", []byte("1")); return nil }); err != nil {
		t.Fatal(err)
	}
	d.failSSTWrite = func() error { return errors.New("io error") }
	if err := d.flush(true); err == nil {
		t.Fatal("应失败")
	}
	d.failSSTWrite = nil

	// 等后台按退避重试（首次 200ms 起）把 imm 刷下去。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		d.kick()
		if d.Ready() == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := d.Ready(); err != nil {
		t.Fatalf("后台重试没能恢复: %v", err)
	}
}
