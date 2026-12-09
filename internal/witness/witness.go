// Package witness 实现「租约仲裁」：一个完全独立的小进程，只回答一个问题——
// 「现在谁是主库」。
//
// 为什么需要它：主 + 从两节点的拓扑里，从库无法区分「主库死了」与「我和主库之间网断了」。
// 前者应该提升，后者提升就是双写（两边各自接受写，事后没有任何办法合并）。
// 靠「ping 不通就提升」的方案在这条线上永远不安全；必须有第三票来回答
// 「另一侧还活着吗」，并且这一票要能给出一个**有期限**的答案——期限一到，
// 旧主必须自己停写，这就是 fencing。
//
// 为什么不是 Raft：Raft 的多数派在「一共两票」时等于 2/2，任一节点故障就失去多数派、
// 写不可用；我们要的是防脑裂，不是分布式一致。租约给出的是唯一需要的那条不变量：
// 「同一时刻最多一个持有者，且旧持有者在 TTL 之后必然不再写」。
package witness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// ErrHeld 表示租约当前被另一个持有者拿着。
var ErrHeld = errors.New("witness: lease is held by another node")

// ErrNoWitness 表示仲裁者不可达（调用方必须把它当成「没有拿到租约」，
// 不能当成「可以继续当主库」——那正好是脑裂的方向）。
var ErrNoWitness = errors.New("witness: arbitration service unreachable")

// Lease 是仲裁者里那份唯一的状态：当前持有者 + 到期时间。
//
// 它只把「上一次的持有者」落盘（不给到期时间做持久化语义）：用途是回答
// 「自我上次持有之后，有没有别人当过主库」。这个问题的答案决定了失租的主库
// 重启后能不能安全地继续当主库；而「租约是否仍然有效」永远只看内存里的到期时间，
// 因为重启后拿一份旧文件当有效租约，正好会造出两个主库。
type Lease struct {
	mu     sync.Mutex
	token  string
	holder string
	prev   string
	exp    time.Time
	granted uint64
	statePath string
}

// New 创建仲裁者；statePath 非空时持久化「上一次的持有者」。
func New(token, statePath string) *Lease {
	l := &Lease{token: token, statePath: statePath}
	if statePath != "" {
		if b, err := os.ReadFile(statePath); err == nil {
			var st struct {
				Holder string `json:"holder"`
			}
			if json.Unmarshal(b, &st) == nil {
				l.holder, l.prev = st.Holder, st.Holder
			}
		}
	}
	return l
}

type leaseReq struct {
	Holder string `json:"holder"`
	TTLSec int    `json:"ttl_sec"`
}

type leaseResp struct {
	Granted   bool   `json:"granted"`
	Holder    string `json:"holder"`
	Prev      string `json:"prev_holder,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
	GrantedN  uint64 `json:"grants"`
	Error     string `json:"error,omitempty"`
}

// Acquire 尝试取得/续租。同一持有者续租无条件成功；换持有者只在旧租约已过期时成功。
// 返回：到期时间、是否授予、当前/前一持有者。
func (l *Lease) Acquire(holder string, ttl time.Duration) (time.Time, bool, string, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.holder != "" && l.holder != holder && now.Before(l.exp) {
		return l.exp, false, l.holder, l.prev
	}
	prev := l.prev
	if l.holder != "" && l.holder != holder {
		prev = l.holder // 换手：上一个持有者成为「上一次的持有者」
	}
	l.holder = holder
	l.exp = now.Add(ttl)
	l.granted++
	if holder != prev {
		l.prev = prev
	}
	if l.statePath != "" {
		if b, err := json.Marshal(map[string]any{"holder": holder, "since": now.UTC()}); err == nil {
			_ = os.WriteFile(l.statePath, b, 0o600)
		}
	}
	return l.exp, true, holder, prev
}

// Holder 返回当前持有者与到期时间（只读观测）。
func (l *Lease) Holder() (string, time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.holder, l.exp
}

// Handler 是仲裁者的 HTTP 入口。路径固定 /v2/witness/lease。
func (l *Lease) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/witness/lease", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if l.token != "" && r.Header.Get("X-LIDB-Witness-Token") != l.token {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(leaseResp{Error: "witness token required (X-LIDB-Witness-Token)"})
			return
		}
		if r.Method == http.MethodGet {
			h, exp := l.Holder()
			_ = json.NewEncoder(w).Encode(leaseResp{Granted: h != "" && time.Now().Before(exp), Holder: h, ExpiresAt: fmtTime(exp)})
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(leaseResp{Error: "use POST"})
			return
		}
		var req leaseReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(leaseResp{Error: "bad json: " + err.Error()})
			return
		}
		if strings.TrimSpace(req.Holder) == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(leaseResp{Error: "holder required"})
			return
		}
		ttl := time.Duration(req.TTLSec) * time.Second
		if ttl <= 0 || ttl > time.Minute {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(leaseResp{Error: "ttl_sec must be 1..60"})
			return
		}
		exp, ok, cur, prev := l.Acquire(req.Holder, ttl)
		if !ok {
			// 409 而不是 200：调用方必须能一眼分清「我拿到了」与「别人拿着」。
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(leaseResp{Granted: false, Holder: cur, Prev: prev, ExpiresAt: fmtTime(exp),
				Error: "lease held by " + cur})
			return
		}
		_ = json.NewEncoder(w).Encode(leaseResp{Granted: true, Holder: req.Holder, Prev: prev, ExpiresAt: fmtTime(exp)})
	})
	return mux
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// Client 是主库/从库侧的仲裁客户端。
type Client struct {
	Base   string
	Token  string
	Holder string
	TTL    time.Duration
	HC     *http.Client
}

func (c *Client) httpClient() *http.Client {
	if c.HC != nil {
		return c.HC
	}
	// 超时必须远小于 TTL：一个挂住的续租请求等于「没续上」，慢比失败更危险。
	return &http.Client{Timeout: c.TTL / 2}
}

// Acquire 取租约，同时返回「上一个持有者」（用于判定失租后重启是否安全）。
func (c *Client) Acquire() (time.Time, string, error) {
	body, err := json.Marshal(leaseReq{Holder: c.Holder, TTLSec: int(c.TTL / time.Second)})
	if err != nil {
		return time.Time{}, "", err
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(c.Base, "/")+"/v2/witness/lease", bytes.NewReader(body))
	if err != nil {
		return time.Time{}, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		req.Header.Set("X-LIDB-Witness-Token", c.Token)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("%w: %v", ErrNoWitness, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	var out leaseResp
	_ = json.Unmarshal(raw, &out)
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusConflict:
		return time.Time{}, out.Prev, fmt.Errorf("%w (holder %s)", ErrHeld, out.Holder)
	default:
		return time.Time{}, out.Prev, fmt.Errorf("%w: http %d %s", ErrNoWitness, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	exp := time.Now().Add(c.TTL)
	if t, err := time.Parse(time.RFC3339Nano, out.ExpiresAt); err == nil && t.Before(exp) {
		exp = t
	}
	return exp, out.Prev, nil
}