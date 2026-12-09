// Package repl 是主库侧的复制协调器：复制槽（保留哪段 WAL）+ 半同步等待。
//
// 为什么槽要落盘：从库落后是常态（重启、网络抖动、维护）。主库重启后如果不知道
// 「从库追到哪了」，就会把从库还需要的那段 WAL 删掉，从库再追只能报 gap 重建。
// 槽文件就是这份记忆，很小（每从库一个 ts），丢了只会多保留 WAL，不会丢数据。
package repl

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Slots 记录每个从库已确认应用到的 ts。
type Slots struct {
	mu   sync.Mutex
	path string
	m    map[string]slot
	// need 是半同步要求同时确认的从库数；0 表示异步（提交不等副本）。
	need int
	// timeout 是单次提交等待副本确认的上限。
	timeout time.Duration
	// staleAfter 之后没再出现的槽不参与计数：一个下线的从库不能让主库永久写失败。
	staleAfter time.Duration

	// notify 每次确认后重建，用来唤醒等待者（广播）。
	notify chan struct{}
}

type slot struct {
	Ts   uint64    `json:"ts"`
	Seen time.Time `json:"seen"`
}

type slotFile struct {
	Format int             `json:"format"`
	Slots  map[string]slot `json:"slots"`
}

// Open 打开（或创建）槽文件。
func Open(path string, need int, timeout, staleAfter time.Duration) (*Slots, error) {
	s := &Slots{path: path, m: map[string]slot{}, need: need, timeout: timeout,
		staleAfter: staleAfter, notify: make(chan struct{})}
	b, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		return s, nil
	}
	var f slotFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("repl: corrupt slot file %s: %w", path, err)
	}
	if f.Slots != nil {
		s.m = f.Slots
	}
	return s, nil
}

// Need 返回半同步要求数。
func (s *Slots) Need() int { return s.need }

// Floor 返回所有活跃槽里最小的 ts（= 必须保留 WAL 的最小水位）。
// 没有活跃槽时返回 0：没有从库就没人需要旧 WAL，按常规回收。
func (s *Slots) Floor() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var min uint64
	for _, v := range s.m {
		if time.Since(v.Seen) > s.staleAfter {
			continue
		}
		if min == 0 || v.Ts < min {
			min = v.Ts
		}
	}
	return min
}

// Ack 记录某从库已应用到 ts（只前进不后退），并落盘。
func (s *Slots) Ack(id string, ts uint64) error {
	s.mu.Lock()
	cur, ok := s.m[id]
	if ok && ts <= cur.Ts {
		// 只刷新存活时间：重复上报旧 ts 不代表它倒退了。
		s.m[id] = slot{Ts: cur.Ts, Seen: time.Now()}
	} else {
		s.m[id] = slot{Ts: ts, Seen: time.Now()}
	}
	changed := !ok || ts > cur.Ts
	data, err := s.marshalLocked()
	close(s.notify)
	s.notify = make(chan struct{})
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if changed {
		return writeFileAtomic(s.path, data)
	}
	return nil
}

// Drop 删掉一个槽（从库退役）。返回是否真的删了。
func (s *Slots) Drop(id string) bool {
	s.mu.Lock()
	_, ok := s.m[id]
	delete(s.m, id)
	data, err := s.marshalLocked()
	s.mu.Unlock()
	if ok && err == nil {
		_ = writeFileAtomic(s.path, data)
	}
	return ok
}

// Snapshot 返回一份拷贝，供 /v2/repl/status 展示。
func (s *Slots) Snapshot() map[string]map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]map[string]any, len(s.m))
	for id, v := range s.m {
		out[id] = map[string]any{
			"ts":       v.Ts,
			"seen":     v.Seen.UTC(),
			"stale":    time.Since(v.Seen) > s.staleAfter,
			"lag_secs": int64(time.Since(v.Seen).Seconds()),
		}
	}
	return out
}

// Wait 等至少 need 个活跃从库确认到 ts。
//
// 语义必须说清：超时返回错误，但这条提交**已经落盘且可读**。
// 调用方拿到错误时不能当「写失败」处理（重试会写两次），这是半同步的固有代价；
// 要避免二义性只能选「不等」（异步）或「等到死」（可用性归零）。这里选明确失败。
func (s *Slots) Wait(ts uint64) error {
	if s.need <= 0 {
		return nil
	}
	deadline := time.Now().Add(s.timeout)
	for {
		s.mu.Lock()
		n := 0
		var behind []string
		for id, v := range s.m {
			if time.Since(v.Seen) > s.staleAfter {
				continue
			}
			if v.Ts >= ts {
				n++
			} else {
				behind = append(behind, fmt.Sprintf("%s@%d", id, v.Ts))
			}
		}
		ch := s.notify
		s.mu.Unlock()
		if n >= s.need {
			return nil
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return fmt.Errorf("need %d replica(s) at ts>=%d, have %d (behind: %v), timed out after %s",
				s.need, ts, n, behind, s.timeout)
		}
		t := time.NewTimer(remain)
		select {
		case <-ch:
			t.Stop()
		case <-t.C:
			return fmt.Errorf("need %d replica(s) at ts>=%d, have %d (behind: %v), timed out after %s",
				s.need, ts, n, behind, s.timeout)
		}
	}
}

// Registered 返回已知槽的数量（不看是否 stale）。
//
// 与 Active 的区别是启动闸门要用的：主库停机超过 staleAfter 之后重启，
// 从库此刻一定还没连上（它连的是没起来的端口），Active()==0。
// 若拿 Active 当「有没有部署从库」的判据，-repl-sync 1 的主库重启就会永久拒绝启动——
// 闸门把正常重启锁死。Registered 只回答「曾经有从库注册过」，这才是要判的事。
func (s *Slots) Registered() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// Active 返回活跃从库数（供启动自检）。
func (s *Slots) Active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, v := range s.m {
		if time.Since(v.Seen) <= s.staleAfter {
			n++
		}
	}
	return n
}

func (s *Slots) marshalLocked() ([]byte, error) {
	return json.MarshalIndent(slotFile{Format: 1, Slots: s.m}, "", "  ")
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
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
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil
	}
	defer d.Close()
	_ = d.Sync()
	return nil
}
