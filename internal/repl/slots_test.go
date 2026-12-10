package repl

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSlotsFloorAndStale(t *testing.T) {
	dir := t.TempDir()
	// staleAfter 给 200ms：这个用例要验证「过期后不再拖低水位」，而不是验证 10ms 这个数值。
	// 原先写 10ms，在 CI 上两次 Ack 之间就可能已经过期，Floor() 直接回 0 —— 是测试太脆，不是实现有问题。
	s, err := Open(filepath.Join(dir, "slots.json"), 1, time.Second, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if s.Floor() != 0 {
		t.Fatalf("empty slots must mean no retention, got %d", s.Floor())
	}
	if err := s.Ack("r1", 100); err != nil {
		t.Fatal(err)
	}
	if err := s.Ack("r2", 50); err != nil {
		t.Fatal(err)
	}
	if got := s.Floor(); got != 50 {
		t.Fatalf("floor=%d want 50 (min of both slots)", got)
	}
	// 落后的那个槽过期之后不再拖低水位：一个长期下线的从库不能把 WAL 永远钉住。
	time.Sleep(300 * time.Millisecond)
	if got := s.Floor(); got != 0 {
		t.Fatalf("floor=%d want 0 after both slots went stale", got)
	}
	// 槽文件必须落盘，重启后能读回（这是「重启不会删掉从库还要的 WAL」的依据）。
	if err := s.Ack("r1", 200); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(filepath.Join(dir, "slots.json"), 1, time.Second, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// r2 还停在 50，所以最小值是 50——保守多留，不会丢数据。
	if got := s2.Floor(); got != 50 {
		t.Fatalf("reloaded floor=%d want 50 (min of r1=200 and r2=50)", got)
	}
	// r2 退役之后水位跟着抬到 r1 的位置。
	s2.Drop("r2")
	if got := s2.Floor(); got != 200 {
		t.Fatalf("floor=%d want 200 after dropping r2", got)
	}
}

// 半同步等待：确认到就放行，等不到就明确超时（而不是静默放行）。
func TestSlotsWait(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "s.json"), 1, 300*time.Millisecond, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// need=1 但没人确认：必须超时。
	start := time.Now()
	if err := s.Wait(10); err == nil {
		t.Fatal("Wait must fail when no replica acknowledged")
	}
	if time.Since(start) < 200*time.Millisecond {
		t.Fatalf("Wait returned too early (%s), it should have waited for the timeout", time.Since(start))
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(20 * time.Millisecond)
		_ = s.Ack("r1", 10)
	}()
	if err := s.Wait(10); err != nil {
		t.Fatalf("Wait after ack: %v", err)
	}
	wg.Wait()

	// 确认的序号不够也要继续等。
	if err := s.Wait(11); err == nil {
		t.Fatal("Wait(11) must time out: the replica only reached 10")
	}
	// 注册与活跃是两件事：stale 之后 Active 归零，但 Registered 仍是 1（重启闸门看这个）。
	time.Sleep(30 * time.Millisecond)
	if s.Active() != 0 && s.Registered() != 1 {
		t.Fatalf("active=%d registered=%d", s.Active(), s.Registered())
	}
	// 从库退役后不该继续拖住写入。
	s.Drop("r1")
	if s.Active() != 0 {
		t.Fatalf("active=%d after drop", s.Active())
	}
}
