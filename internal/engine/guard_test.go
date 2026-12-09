package engine

import (
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// 写栅栏必须覆盖 engine 的全部写入口，且在写入临界区内生效。
//
// 这条用例替代了原先挂在 arc 层的守卫测试：arc.Options 里也有一个 WriteGuard，
// 但没有任何生产代码设置它——那套守卫只在测试里生效，是「两套栅栏、只活一套」的
// 典型。栅栏现在只有一处：engine 的 checkGuard，在 arc.Update 的闭包首行
// （此时 arc 已持写锁），所以检查与写入之间没有窗口。
func TestWriteGuardCoversAllWritePaths(t *testing.T) {
	e := openEngine(t, t.TempDir())
	var deny atomic.Bool
	deny.Store(true)
	e.SetWriteGuard(func() error {
		if deny.Load() {
			return ErrNotLeader
		}
		return nil
	})

	doc := json.RawMessage(`{"v":1}`)
	if _, err := e.PutRecord("docs", "a1", doc); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("PutRecord 应被栅栏拒绝，实际 %v", err)
	}
	if _, err := e.Batch("docs", []Op{{ID: "a2", Doc: doc}}, nil, "", 0); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("Batch 应被栅栏拒绝，实际 %v", err)
	}
	if _, err := e.BatchMulti([]TableOp{{Table: "docs", Op: Op{ID: "a3", Doc: doc}, Expect: -1}}, "", 0); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("BatchMulti 应被栅栏拒绝，实际 %v", err)
	}
	if _, err := e.DeleteRecord("docs", "a1"); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("DeleteRecord 应被栅栏拒绝，实际 %v", err)
	}
	// 被拒绝的写不能占提交序号，也不能落盘。
	if ts := e.db.LastTs(); ts != 0 {
		t.Fatalf("被拒的写不该占用提交序号，LastTs=%d", ts)
	}
	if _, _, err := e.GetRecord("docs", "a1"); !errors.Is(err, arc.ErrNotFound) {
		t.Fatalf("被拒的写不该落盘: %v", err)
	}

	// 读不受栅栏影响：从节点要能读。
	if _, err := e.ListRecords("docs", "", 10); err != nil {
		t.Fatalf("读不该被栅栏挡住: %v", err)
	}

	deny.Store(false)
	if _, err := e.PutRecord("docs", "a1", doc); err != nil {
		t.Fatalf("放行后应能写: %v", err)
	}
	if got, _, err := e.GetRecord("docs", "a1"); err != nil || string(got) != string(doc) {
		t.Fatalf("Get = %s, %v", got, err)
	}

	// 卸载栅栏（单机模式 WithCluster(nil) 走的就是这条）之后必须完全能写。
	e.SetWriteGuard(nil)
	if _, err := e.PutRecord("docs", "a2", doc); err != nil {
		t.Fatalf("卸载栅栏后应能写: %v", err)
	}
}

// 副本重放不受本节点栅栏限制：那是节点间数据同步，不是客户端写。
// 少了这条，从节点永远收不到主的数据（实测 merge 报 "this node is not the leader"）。
func TestWriteGuardDoesNotBlockReplicaApply(t *testing.T) {
	e := openEngine(t, t.TempDir())
	e.SetWriteGuard(func() error { return ErrNotLeader })

	if _, err := e.ApplyChange(recKey("docs", "r1"), []byte(`{"v":7}`), false); err != nil {
		t.Fatalf("ApplyChange 不应被本节点栅栏挡住: %v", err)
	}
	if got, _, err := e.GetRecord("docs", "r1"); err != nil || string(got) != `{"v":7}` {
		t.Fatalf("重放后应能读到: %s %v", got, err)
	}
}
