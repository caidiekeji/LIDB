package cluster

// 选举状态的持久化。
//
// 为什么必须有这个文件：Raft 的安全性前提是「currentTerm 与 votedFor 是持久状态，
// 在回复任何 RPC 之前落盘」（Ongaro & Ousterhout, In Search of an Understandable
// Consensus Algorithm, Figure 2）。只在内存里放一份，节点崩溃重启后 term 回到 0、
// votedFor 被清空，同一个 term 里就可以给第二个候选投票——同一任期两个主，
// 写栅栏（fence）随之失去意义。这不是「未做日志复制的代价」，而是选举本身的错误。
//
// 落盘方式与 MANIFEST 一致：写临时文件 → fsync 文件 → rename → fsync 目录。
// 只 fsync 文件不 fsync 目录，掉电后 rename 可能整体丢失（目录项更新未落盘），
// 那就等于没持久化。

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrNoStatePath 表示配了 peers 却没给选举状态文件路径。
// 这种情况下拒绝启动：静默退回「只在内存投票」比直接失败危险得多。
var ErrNoStatePath = errors.New("cluster: state path required when peers are configured")

// persistentState 是落盘的那两个字段。字段名用下划线，和 HTTP 面保持一致。
type persistentState struct {
	Term     uint64 `json:"term"`
	VotedFor string `json:"voted_for"`
}

// loadState 读取状态文件。文件不存在时返回零值（首次启动，term=0 是合法的初始态）；
// 文件存在但解析失败时返回错误——绝不能当成 0 继续跑，那正是「同任期二次投票」的入口。
func loadState(path string) (persistentState, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return persistentState{}, nil
		}
		return persistentState{}, err
	}
	if len(b) == 0 {
		return persistentState{}, fmt.Errorf("cluster: raft state %s is empty (torn write?)", path)
	}
	var st persistentState
	if err := json.Unmarshal(b, &st); err != nil {
		return persistentState{}, fmt.Errorf("cluster: corrupt raft state %s: %w", path, err)
	}
	return st, nil
}

// saveState 原子替换状态文件。任何一步失败都返回错误，调用方据此拒绝授票。
func saveState(path string, st persistentState) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// 顺序不能反：先 rename 覆盖目标，再 fsync 目录。
	// 反之（先 fsync 目录再 rename）目录项根本没写完，白做一次 fsync。
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// syncDir 把目录本身 fsync 一次。Linux 上这是 rename 持久化的必要条件。
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
