package engine

import (
	"testing"
	"time"
)

// 过期的会话 Key：读路径只判不写，物理清理交给 SweepExpired。
func TestExpiredSessionKeySweptWithoutReadWrites(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	e := openTxEngine(t, &now)
	if err := e.CreateUser("alice", "p@ssw0rd-long", ScopeAdmin); err != nil {
		t.Fatal(err)
	}
	tok, _, err := e.IssueSessionKey("alice", ScopeWrite, time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := e.KeyInfo(tok); !ok {
		t.Fatal("未到期的会话 Key 应有效")
	}

	// 时间推过期。KeyInfo 必须失效，而且不能产生任何写入。
	now = now.Add(2 * time.Minute)
	before := e.db.LastTs()
	for i := 0; i < 5; i++ {
		if _, ok := e.KeyInfo(tok); ok {
			t.Fatal("过期后 KeyInfo 应返回无效")
		}
	}
	if after := e.db.LastTs(); after != before {
		t.Fatalf("读路径产生了写入：ts %d -> %d", before, after)
	}

	// 清理器把它删掉。
	n, err := e.SweepExpired(100)
	if err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatalf("应至少清理 1 条，实际 %d", n)
	}
	if _, ok := e.KeyInfo(tok); ok {
		t.Fatal("清理后仍然有效")
	}
	// 属主索引也要一起清掉，否则 ListKeys/改密路径会看到悬空条目。
	kv, err := e.db.NewSnapshot().Scan(sessPrefix+"alice|", prefixEnd(sessPrefix+"alice|"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(kv) != 0 {
		t.Fatalf("属主索引残留 %d 条", len(kv))
	}
}
