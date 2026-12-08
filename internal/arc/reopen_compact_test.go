package arc

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// 重启前攒下的 L0 文件必须在开机后就被压实，而不是等下一次 memtable 刷盘。
// 构造：先用「永不压实」的阈值写入，制造多个 L0 文件；再用正常阈值重开。
func TestOpenCompactsExistingL0(t *testing.T) {
	dir := t.TempDir()
	writeOpts := Options{MemtableSize: 32 << 10, L0Trigger: 1 << 20, BlockCacheSize: 1 << 20}
	d, err := Open(dir, writeOpts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for i := 0; i < 4000; i++ {
		k := fmt.Sprintf("k%05d", i)
		v, _ := json.Marshal(map[string]string{"k": k})
		if _, err := d.Put(k, v); err != nil {
			t.Fatalf("put: %v", err)
		}
	}
	if err := d.WaitIdle(); err != nil {
		t.Fatalf("idle: %v", err)
	}
	before := d.Stats().LevelFiles[0]
	if err := d.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if before < 4 {
		t.Fatalf("前提不成立：只攒到 %d 个 L0 文件", before)
	}

	d2, err := Open(dir, Options{MemtableSize: 32 << 10, L0Trigger: 4, BlockCacheSize: 1 << 20})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer d2.Close()
	// 故意不写任何数据：压实的触发必须来自开机，而不是后续写入
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := d2.Stats()
		if st.LevelFiles[0] < 4 {
			t.Logf("重开后 L0: %d -> %d（无新写入），压实在开机后被推进", before, st.LevelFiles[0])
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("重开 5 秒后 L0 仍有 %d 个文件：开机没有触发压实", st.LevelFiles[0])
		}
		time.Sleep(20 * time.Millisecond)
	}
}
