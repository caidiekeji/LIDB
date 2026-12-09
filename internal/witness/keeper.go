package witness

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Keeper 在主库侧维持租约，并在租约丢掉时触发一次 OnLost。
//
// 生命周期里只有一条不变量：**租约一旦丢了就再也不自动要回来**。
// 原因是数据安全：主库丢租约通常意味着从库已经或即将提升为主库，
// 此时旧主若重新拿到租约当回主库，两侧就各有一批对方没有的写，
// 而事后没有任何办法判断哪一侧是对的。要恢复只能由人重建（或 -force-primary 明确承担）。
type Keeper struct {
	mu     sync.Mutex
	C      *Client
	OnLost func(err error)
	Logf   func(format string, a ...any)
	// lost 之后为 true，用于让调用方查询（也给测试断言）。
	lost bool
	// exp 是最近一次成功拿到的到期时间。Run 一开始就沿用它：
	// 「取租约的第一次请求失败」不等于「租约丢了」——手上还有剩余时间，
	// 直接转只读会让一次网络抖动变成一次停写。
	exp time.Time
}

func (k *Keeper) logf(format string, a ...any) {
	if k.Logf != nil {
		k.Logf(format, a...)
	}
}

// AcquireInitial 在开始对外服务之前取租约。拿不到就不该启动：
// 一个「不确定自己是不是主库」的进程接受写入，等于把双写当成默认行为。
func (k *Keeper) AcquireInitial() (time.Time, error) {
	exp, _, err := k.C.Acquire()
	if err != nil {
		return time.Time{}, err
	}
	k.mu.Lock()
	k.exp = exp
	k.mu.Unlock()
	k.logf("witness: lease acquired as %q until %s", k.C.Holder, exp.Format(time.RFC3339))
	return exp, nil
}

// Run 续租直到 ctx 结束或租约丢失。丢租约后立即返回，不再重试。
func (k *Keeper) Run(ctx context.Context) {
	k.mu.Lock()
	exp := k.exp
	k.mu.Unlock()
	if exp.IsZero() {
		var err error
		if exp, _, err = k.C.Acquire(); err != nil {
			k.fail(err)
			return
		}
	}
	iv := k.C.TTL / 4
	if iv < 100*time.Millisecond {
		iv = 100 * time.Millisecond
	}
	t := time.NewTicker(iv)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		next, _, err := k.C.Acquire()
		if err == nil {
			exp = next
			k.mu.Lock()
			k.exp = next
			k.mu.Unlock()
			continue
		}
		// 还留着余量就再试一次：一次网络抖动不该让主库停写。
		// 余量用完（本地时钟已到 exp）就必须停——这就是租约语义本身。
		if time.Now().Before(exp) {
			k.logf("witness: renewal failed (%v), lease still valid until %s", err, exp.Format(time.RFC3339))
			continue
		}
		k.fail(err)
		return
	}
}

// Lost 报告租约是否已经丢失（丢失后本进程不应再当主库）。
func (k *Keeper) Lost() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.lost
}

func (k *Keeper) fail(err error) {
	k.mu.Lock()
	k.lost = true
	k.mu.Unlock()
	if errors.Is(err, ErrHeld) {
		k.logf("witness: another node holds the lease (%v); stepping down", err)
	} else {
		k.logf("witness: lease expired without renewal (%v); stepping down", err)
	}
	if k.OnLost != nil {
		k.OnLost(err)
	}
}

// Snapshot 返回当前租约的到期时间与「是否已判定丢失」，供接口层展示。
//
// 只是读两个字段，但必须持锁：Run 在另一条 goroutine 里改它们，
// 而控制台每秒都可能来问一次——数据竞争在这里会变成随机的假状态。
func (k *Keeper) Snapshot() (time.Time, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.exp, k.lost
}
