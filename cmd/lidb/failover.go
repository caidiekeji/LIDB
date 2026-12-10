package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/caidiekeji/LIDB/internal/api2"
	"github.com/caidiekeji/LIDB/internal/witness"
)

// 自动故障切换（0.23.0）。
//
// 设计只有一条不变量要守：**任何时刻最多一个节点接受写**。
// 守它的手段是租约仲裁（见 internal/witness），本文件负责三件事：
//   1. 主库侧：租约丢了立刻转只读，并落一个 lease.lost 标记（重启也不许悄悄当主库）；
//   2. 从库侧：主库持续不可达、且本地数据足够新、且拿到租约，才提升；
//   3. 双方都不做「猜」：从库不确定主库是否还活着就不提升，主库不确定自己是否还是主就不写。

// 标记文件名。放在数据目录里，跟着数据走：换机器、换路径都还在。
const (
	// leaseLostMark：本节点曾经丢掉租约（说明可能已经有别的节点当过主库）。
	leaseLostMark = "lease.lost"
	// promoteMark：本节点是从从库自动提升上来的（重启时据此知道自己是主库，且来源是提升）。
	promoteMark = "promote.state"
)

// replWatch 让故障切换逻辑能问两个问题：主库最近一次答我是什么时候、我有没有追平它的最新水位。
//
// 为什么不看「最后一次成功应用写入的时间」：那样一个安静的集群永远切换不了——
// 主库空闲 30 秒，从库的「最近应用时间」就老了 30 秒，主库这时死掉、从库会以
// 「数据太旧」为由拒绝接班，而实际上一条写都没丢。演练时就是这么卡住的。
// RPO 该问的是「主库已经确认过的写，我是不是全都收到了」，所以看两件事：
// 每个分片的本地水位是否等于主库水位（追平），以及最后一次成功对话距今多久（未知窗口）。
type replWatch struct {
	mu      sync.Mutex
	lastOK  time.Time // 最后一次成功从主库取到回应（哪怕没有新记录）
	local   []uint64  // 各分片本地已应用水位
	head    []uint64  // 各分片主库水位（最后一次拉取时主库自报）
	lastErr error
}

func (w *replWatch) grow(i int) {
	for len(w.local) <= i {
		w.local = append(w.local, 0)
		w.head = append(w.head, 0)
	}
}

// ok 记录一次成功拉取：本地水位、主库水位、以及「主库此刻还在跟我说话」。
func (w *replWatch) ok(shard int, applied, head uint64) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.grow(shard)
	w.local[shard] = applied
	w.head[shard] = head
	w.lastOK = time.Now()
	w.lastErr = nil
	w.mu.Unlock()
}

// applied 只推进应用水位（用于不带上游水位的调用方：测试与一次性补数据）。
// 它不算一次「与主库对话」，因此不会把未知窗口清零。
func (w *replWatch) applied() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.lastOK = time.Now()
	w.lastErr = nil
	w.mu.Unlock()
}

func (w *replWatch) failed(err error) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.lastErr = err
	w.mu.Unlock()
}

// fresh 判断「现在接班会不会丢已知或未知的写」：
//  1. 追平：每个分片 local == head。落后说明主库确认过的记录我还没拿到，接班就是永久丢。
//  2. 未知窗口：距最后一次成功对话不超过 d。断联越久，主库在这段里写过的可能性越大，
//     而那段我永远补不回来——宁可停下来叫人，也不要悄悄少一段。
func (w *replWatch) fresh(d time.Duration) (bool, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lastOK.IsZero() {
		return false, "this replica has never received data from the primary"
	}
	for i := range w.local {
		if w.local[i] < w.head[i] {
			return false, fmt.Sprintf("shard %d is behind: local ts=%d, primary ts=%d (%d record(s) not yet applied)",
				i, w.local[i], w.head[i], w.head[i]-w.local[i])
		}
	}
	if age := time.Since(w.lastOK); age > d {
		return false, fmt.Sprintf("no successful sync from the primary for %s (limit %s); "+
			"it may have accepted writes during that window that this replica never saw",
			age.Round(time.Second), d)
	}
	return true, ""
}

type failoverCfg struct {
	dir          string
	upstream     string // 主库 URL（探活目标）
	witnessURL   string
	witnessToken string
	holder       string // 本节点在仲裁者里的名字（必须全网唯一）
	ttl          time.Duration
	after        time.Duration // 主库连续不可达多久才考虑提升
	maxDataLoss  time.Duration // 本地数据最多允许多旧
}

func (c failoverCfg) client() *witness.Client {
	return &witness.Client{Base: c.witnessURL, Token: c.witnessToken, Holder: c.holder, TTL: c.ttl}
}

// probePrimary 只问「主库的 HTTP 还答不答」，不问业务。
// 用 /v2/health（不鉴权、不做 SQL）：“能连上但业务层坏了”不该触发提升，
// 那种情况提升只会把一个坏掉的服务复制成两个。
func probePrimary(c *http.Client, base string) error {
	resp, err := c.Get(base + "/v2/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health returned http %d", resp.StatusCode)
	}
	return nil
}

// promoteToPrimary 把本地从库变成主库。顺序不能调换：
// 先拿到租约（证明没有别人在当主），再清标记、再放开写。
// 反过来的话，放开的这一瞬间就可能是第二个主库。
func promoteToPrimary(store api2.Store, cfg failoverCfg, exp time.Time) error {
	ro, ok := store.(interface{ SetReadOnly(bool) })
	if !ok {
		return fmt.Errorf("this store cannot switch out of replica mode")
	}
	mark := filepath.Join(cfg.dir, "replica.state")
	if err := os.Remove(mark); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove replica marker: %w", err)
	}
	b, _ := json.Marshal(map[string]any{
		"promoted_at": time.Now().UTC(), "from": cfg.upstream,
		"lease_holder": cfg.holder, "lease_expires": exp.UTC(),
	})
	if err := os.WriteFile(filepath.Join(cfg.dir, promoteMark), b, 0o600); err != nil {
		return fmt.Errorf("write promote marker: %w", err)
	}
	ro.SetReadOnly(false)
	return nil
}

// runFailover 是从库侧的自提升守护。它只在「主库确实不在了」时动手：
// 探活失败持续 after、本地数据不超过 maxDataLoss、且仲裁者把租约给我。
func runFailover(ctx context.Context, store api2.Store, w *replWatch, cfg failoverCfg, cancelReplica context.CancelFunc) {
	hc := &http.Client{Timeout: 3 * time.Second}
	var downSince time.Time
	var warnedFresh, warnedHeld bool
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := probePrimary(hc, cfg.upstream); err == nil {
			downSince = time.Time{}
			warnedFresh, warnedHeld = false, false
			continue
		}
		if downSince.IsZero() {
			downSince = time.Now()
			log.Printf("failover: primary %s unreachable, watching (promote after %s if data stays fresh)",
				cfg.upstream, cfg.after)
			continue
		}
		if wait := time.Until(downSince.Add(cfg.after)); wait > 0 {
			continue
		}
		if ok, why := w.fresh(cfg.maxDataLoss); !ok {
			if !warnedFresh {
				log.Printf("failover: refusing to promote — %s; promoting now would silently drop "+
					"whatever the primary accepted after that", why)
				warnedFresh = true
			}
			continue
		}
		exp, _, err := cfg.client().Acquire()
		if err != nil {
			if !warnedHeld {
				log.Printf("failover: cannot take the lease (%v); staying read-only", err)
				warnedHeld = true
			}
			continue
		}
		// 拿到租约之后再看一眼数据新鲜度：取租约本身花了时间，主库也可能在这期间恢复。
		if ok, why := w.fresh(cfg.maxDataLoss); !ok {
			log.Printf("failover: lease granted but data is not safe to take over (%s); staying read-only", why)
			continue
		}
		if err := probePrimary(hc, cfg.upstream); err == nil {
			log.Printf("failover: primary came back before promotion; not promoting")
			downSince = time.Time{}
			continue
		}
		log.Printf("failover: primary has been unreachable for %s and local data is fresh; promoting to primary as %q",
			time.Since(downSince).Round(time.Second), cfg.holder)
		if err := promoteToPrimary(store, cfg, exp); err != nil {
			log.Printf("failover: promotion failed: %v (staying read-only)", err)
			return
		}
		cancelReplica() // 停止向旧主库拉取：它已经不是我们的上游了
		log.Printf("failover: PROMOTED — this instance now accepts writes (lease %q until %s)",
			cfg.holder, exp.Format(time.RFC3339))
		// 提升后继续续租：不续的话 TTL 一到，别的节点就能把它踢掉。
		// 丢租约必须和主库走同一条降级路径（只读 + 落标记），否则「提升过一次」
		// 就等于「从此不再受仲裁约束」：新主上位后旧主还在写，两个写者同时改同一份数据。
		k := &witness.Keeper{C: cfg.client(), Logf: log.Printf}
		go demoteOnLeaseLoss(ctx, store, cfg.dir, k)
		return
	}
}

// leaseGuard 是主库侧的租约守护：先取租约再服务，运行中丢租约立刻转只读。
func leaseGuard(ctx context.Context, store api2.Store, cfg failoverCfg, k *witness.Keeper) {
	if _, err := k.AcquireInitial(); err != nil {
		log.Fatalf(`refusing to become primary: cannot acquire the lease from %s: %v

Another node may be the primary right now, or the arbitration service is down.
Starting anyway would allow two writers on this dataset, which is unrecoverable.
  - if the witness is simply not started yet: start it, then restart this instance
  - if this instance was promoted manually and you are certain no other primary runs:
      restart with -force-primary
`, cfg.witnessURL, err)
	}
	go demoteOnLeaseLoss(ctx, store, cfg.dir, k)
}

// demoteOnLeaseLoss 在 keeper 退出且确认丢租约后把本实例降为只读，并落重启标记。
// 主库启动路径与「提升后」路径共用它：两条路径的降级语义必须完全一致。
func demoteOnLeaseLoss(ctx context.Context, store api2.Store, dir string, k *witness.Keeper) {
	k.Run(ctx)
	if !k.Lost() {
		return
	}
	// 丢租约 = 可能已有别的节点成为主库。立刻停写，并落标记：
	// 重启后也不许悄悄回来当主库（否则上一次提升白做、数据还可能对不上）。
	if ro, ok := store.(interface{ SetReadOnly(bool) }); ok {
		ro.SetReadOnly(true)
	}
	mark := filepath.Join(dir, leaseLostMark)
	_ = os.WriteFile(mark, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
	log.Printf("lease lost: this instance is now READ-ONLY and will refuse to be primary again "+
		"on restart (marker %s). Re-bootstrap it as a replica: lidbctl snapshot (new primary) + "+
		"lidbctl restore (here), then start with -replica-of.", mark)
}

// leaseResumeSafe 回答「我上次丢租约之后，有没有别的节点当过主库」。
// 依据是仲裁者持久化的「上一个持有者」：如果它还是我，说明租约从没被别的节点拿走过，
// 那段时间里不可能有第二个主库写入。其余情况（别人拿过、或仲裁者自己也重启丢了状态）
// 一律当作不安全——宁可让人做一次显式决定，也不要悄悄造出两个主库。
func leaseResumeSafe(cfg failoverCfg) error {
	exp, prev, err := cfg.client().Acquire()
	if err != nil {
		return err
	}
	_ = exp
	if prev != cfg.holder {
		return fmt.Errorf("the last lease holder was %q, not this node (%q)", prev, cfg.holder)
	}
	return nil
}
