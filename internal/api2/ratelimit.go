package api2

// 内置限流：令牌桶，按 Key（或来源 IP）与全局两层。
//
// 为什么必须内置：这之前只有登录有退避，数据面完全没有上限。一把被打包进
// 前端、或者被脚本循环误用的 Key 能把单核打满，把真正在用的请求全部拖到超时。
// 外置网关当然能做，但「部署时忘了配」是这个项目里最常发生的事。
//
// 算法是标准令牌桶（每秒补 rate 个、最多存 burst 个）。
// 不做滑动窗口计数：桶能表达「突发到某个量级」这件事，而固定窗口会在边界处
// 允许两倍瞬时流量——那正好是压垮服务的那一段。

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// RateLimitConfig 是限流参数。0 表示不限制（显式关闭，而不是默认放开）。
type RateLimitConfig struct {
	PerKeyPerSec float64 // 单个 Key 每秒补充的令牌数
	PerKeyBurst  int     // 单个 Key 的桶容量（允许的瞬时突发）
	GlobalPerSec float64 // 全进程每秒补充的令牌数
	GlobalBurst  int
}

// DefaultRateLimit 给出一组「正常压测打不爆、脚本失控能拦住」的默认值。
// 单 Key 1200/s：比单核实测吞吐高一截，留出抖动空间；
// 全局 20000/s：多 Key 并行抓取时不会互相误伤，但能挡住无上限的洪泛。
func DefaultRateLimit() RateLimitConfig {
	return RateLimitConfig{PerKeyPerSec: 1200, PerKeyBurst: 2400, GlobalPerSec: 20000, GlobalBurst: 40000}
}

func (c RateLimitConfig) enabled() bool {
	return c.PerKeyPerSec > 0 && c.PerKeyBurst > 0
}

type bucket struct {
	tokens float64
	last   time.Time
}

type limiter struct {
	mu      sync.Mutex
	cfg     RateLimitConfig
	perKey  map[string]*bucket
	global  bucket
	lastGC  time.Time
	blocked uint64 // 累计被拒请求数（给 metrics 用）
}

func newLimiter(cfg RateLimitConfig) *limiter {
	now := time.Now()
	return &limiter{cfg: cfg, perKey: map[string]*bucket{}, global: bucket{tokens: float64(cfg.GlobalBurst), last: now}, lastGC: now}
}

// take 从桶里取一个令牌。retry 是建议的重试等待秒数（向上取整，至少 1 秒）。
func (l *limiter) take(b *bucket, rate float64, burst int, now time.Time) (bool, float64) {
	// 按经过时间补令牌，上限 burst：桶不能靠「攒着不用」无限蓄水。
	if rate <= 0 || burst <= 0 {
		return true, 0
	}
	b.tokens = math.Min(float64(burst), b.tokens+now.Sub(b.last).Seconds()*rate)
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	need := (1 - b.tokens) / rate
	return false, math.Max(need, 0.001)
}

// allow 判定一次请求；返回 (是否放行, 建议 Retry-After 秒)。
func (l *limiter) allow(key string) (bool, int) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	// 每 5 分钟清一次过期桶，避免「每个临时 Key 留一个永久的 map 项」。
	if now.Sub(l.lastGC) > 5*time.Minute {
		for k, b := range l.perKey {
			if now.Sub(b.last) > 10*time.Minute {
				delete(l.perKey, k)
			}
		}
		l.lastGC = now
	}

	// 先看全局：全局满了就没必要再扣单 Key 的令牌。
	if ok, wait := l.take(&l.global, l.cfg.GlobalPerSec, l.cfg.GlobalBurst, now); !ok {
		l.blocked++
		return false, int(math.Ceil(wait))
	}
	b := l.perKey[key]
	if b == nil {
		b = &bucket{tokens: float64(l.cfg.PerKeyBurst), last: now}
		l.perKey[key] = b
	}
	if ok, wait := l.take(b, l.cfg.PerKeyPerSec, l.cfg.PerKeyBurst, now); !ok {
		l.blocked++
		return false, int(math.Ceil(wait))
	}
	return true, 0
}

// rateLimit 是中间件。它排在最外层：被限流的请求不该先花一次 Key 查询与审计写。
//
// 计数维度优先用 Key 指纹（同一把 Key 在任何 IP 上都共享一个桶，
// 换 IP 不能刷新额度）；没有 Key 时退回来源 IP（覆盖登录、健康检查等匿名面）。
func (a *App) rateLimit(next http.Handler) http.Handler {
	if a.rl == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := ""
		if tok := bearer(r); tok != "" {
			key = "k:" + engine.KeyFingerprint(engine.TokenHash(tok))
		} else {
			key = "ip:" + clientIP(r)
		}
		ok, retry := a.rl.allow(key)
		if !ok {
			a.rls.Add(1)
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{
				"code":                "rate_limited",
				"message":             "too many requests: slow down or request a higher limit",
				"retry_after_seconds": retry,
			}})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// WithRateLimit 打开限流。传零值配置表示关闭（默认关闭，保持既有部署行为不变）。
func (a *App) WithRateLimit(cfg RateLimitConfig) *App {
	if !cfg.enabled() {
		a.rl = nil
		return a
	}
	a.rl = newLimiter(cfg)
	return a
}

// RateLimitStats 给 /v2/metrics 与 /v2/stats 用。
func (a *App) RateLimitStats() (enabled bool, blocked uint64) {
	if a.rl == nil {
		return false, 0
	}
	a.rl.mu.Lock()
	defer a.rl.mu.Unlock()
	return true, a.rl.blocked
}
