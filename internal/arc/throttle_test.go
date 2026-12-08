package arc

import (
	"fmt"
	"math/rand"
	"testing"
	"time"
)

// 限速算术：按速率算出的目标耗时减去已经花掉的时间，就是还要等的时间。
func TestPaceDelay(t *testing.T) {
	cases := []struct {
		name    string
		total   int64
		rate    int64
		elapsed time.Duration
		want    time.Duration
	}{
		{"不限速", 1 << 20, 0, 0, 0},
		{"无数据", 0, 1 << 20, 0, 0},
		{"1MB@1MB/s 未花时间", 1 << 20, 1 << 20, 0, time.Second},
		{"1MB@1MB/s 已花 400ms", 1 << 20, 1 << 20, 400 * time.Millisecond, 600 * time.Millisecond},
		{"已超时不再等待", 1 << 20, 1 << 20, 2 * time.Second, 0},
	}
	for _, c := range cases {
		if got := paceDelay(c.total, c.rate, c.elapsed); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// 层级分数：>=1 表示超限，分数越高越该先压实。
func TestLevelScore(t *testing.T) {
	if got := levelScore(0, 2, 0, 0, 4); got != 0.5 {
		t.Errorf("L0 2/4 = %v", got)
	}
	if got := levelScore(0, 8, 0, 0, 4); got != 2 {
		t.Errorf("L0 8/4 = %v", got)
	}
	if got := levelScore(1, 1, 16<<20, 8<<20, 4); got != 2 {
		t.Errorf("L1 16M/8M = %v", got)
	}
	if got := levelScore(2, 1, 1<<20, 0, 4); got != 0 {
		t.Errorf("阈值为 0 时应为 0，得到 %v", got)
	}
}

// 端到端限速：2MB 压实输出按 8MB/s 限速，至少要跑 ~250ms。
func TestCompactionThrottle(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(dir, Options{
		MemtableSize:       64 << 10,
		L0Trigger:          2,
		BlockCacheSize:     1 << 20,
		CompactBytesPerSec: 8 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 每条记录用各自独立的随机值：同一条值重复出现会被 flate 压到个位数百分比，
	// 那样压实输出字节数远小于写入量，限速就无从测起。
	rnd := rand.New(rand.NewSource(3))
	val := make([]byte, 500)
	const n = 4000
	for i := 0; i < n; i++ {
		rnd.Read(val)
		if _, err := d.Put(fmt.Sprintf("d|t|%06d", i), val); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	st := d.Stats()
	if st.Compactions == 0 || st.CompactOut == 0 {
		t.Fatalf("没有发生压实，限速无从验证: %+v", st)
	}
	// 理论耗时 = 写出字节 / 速率。留 40% 余量吸收调度抖动与压缩率波动。
	const rate = 8 << 20
	wantMs := st.CompactOut * 1000 / rate
	t.Logf("压实 %d 次，写出 %dB，理论耗时 %dms，实测 %dms", st.Compactions, st.CompactOut, wantMs, st.CompactMs)
	if st.CompactMs*10 < wantMs*6 {
		t.Fatalf("限速未生效：实测 %dms，理论至少 %dms", st.CompactMs, wantMs*6/10)
	}
}

// 不限速时同样的数据应该快得多，用相对比较避免依赖机器绝对性能。
func TestCompactionThrottleRelative(t *testing.T) {
	run := func(rate int64) int64 {
		dir := t.TempDir()
		d, err := Open(dir, Options{
			MemtableSize:       64 << 10,
			L0Trigger:          2,
			BlockCacheSize:     1 << 20,
			CompactBytesPerSec: rate,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		rnd := rand.New(rand.NewSource(3))
		val := make([]byte, 500)
		for i := 0; i < 4000; i++ {
			rnd.Read(val)
			if _, err := d.Put(fmt.Sprintf("d|t|%06d", i), val); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.WaitIdle(); err != nil {
			t.Fatal(err)
		}
		return d.Stats().CompactMs
	}
	slow := run(4 << 20)
	fast := run(0)
	t.Logf("限速 4MB/s: %dms，不限速: %dms", slow, fast)
	if slow <= fast {
		t.Fatalf("限速没有让压实变慢：slow=%dms fast=%dms", slow, fast)
	}
}
