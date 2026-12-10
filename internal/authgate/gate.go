package authgate

// 认证尝试的闸门。
//
// 为什么单独做一层：口令哈希（PBKDF2-SHA256，当前 60 万轮）单次约 0.5 s 的 CPU，
// 而认证是匿名可达的——1 次/秒的尝试就能吃掉半个核，10 次/秒就能把 2 核打满。
// 登录失败退避（engine.LoginLocked）只按「用户名 + 来源」计数，换个用户名就绕开了；
// 数据面限流（-rate-limit）默认是关的，而且它数的是业务请求，不是认证尝试。
//
// 这里是进程内的令牌桶：按来源 IP 一层、全局一层。不落盘、不进审计——
// 它挡的是洪水，不是可追溯的安全事件（失败的登录本身仍然照常写审计）。
// 参数故意保守：真实登录不会一分钟几十次，而攻击者的每一次尝试都很贵。

import (
	"math"
	"sync"
	"time"
)

type bucket struct {
	tokens float64
	last   time.Time
}

// Gate 是一个按 key（来源 IP）与全局两层的令牌桶。零值不可用，用 New 构造。
type Gate struct {
	perSec      float64
	burst       int
	globalRate  float64
	globalBurst int

	mu      sync.Mutex
	perKey  map[string]*bucket
	global  bucket
	lastGC  time.Time
	blocked uint64
}

// New 按「每分钟多少次」构造：perMin 是单来源，globalMin 是全进程。
func New(perMin, burst, globalMin, globalBurst int) *Gate {
	now := time.Now()
	return &Gate{
		perSec: float64(perMin) / 60, burst: burst,
		globalRate: float64(globalMin) / 60, globalBurst: globalBurst,
		perKey: map[string]*bucket{}, global: bucket{tokens: float64(globalBurst), last: now},
		lastGC: now,
	}
}

func take(b *bucket, rate float64, burst int, now time.Time) (bool, float64) {
	if rate <= 0 || burst <= 0 {
		return true, 0
	}
	b.tokens = math.Min(float64(burst), b.tokens+now.Sub(b.last).Seconds()*rate)
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, math.Max((1-b.tokens)/rate, 0.001)
}

// Allow 判定一次认证尝试；返回 (是否放行, 建议等待秒数)。
func (g *Gate) Allow(key string) (bool, int) {
	if g == nil {
		return true, 0
	}
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()

	// 每 5 分钟清一次过期桶：来源 IP 会变，不能让 map 无限长。
	if now.Sub(g.lastGC) > 5*time.Minute {
		for k, b := range g.perKey {
			if now.Sub(b.last) > 10*time.Minute {
				delete(g.perKey, k)
			}
		}
		g.lastGC = now
	}

	// 先看全局：全局满了就没必要再扣单来源的额度。
	if ok, wait := take(&g.global, g.globalRate, g.globalBurst, now); !ok {
		g.blocked++
		return false, int(math.Ceil(wait))
	}
	b := g.perKey[key]
	if b == nil {
		b = &bucket{tokens: float64(g.burst), last: now}
		g.perKey[key] = b
	}
	if ok, wait := take(b, g.perSec, g.burst, now); !ok {
		g.blocked++
		return false, int(math.Ceil(wait))
	}
	return true, 0
}

// Blocked 是被挡下的尝试次数（给指标用）。
func (g *Gate) Blocked() uint64 {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.blocked
}

// Default 返回给密码认证用的默认参数：单来源 60 次/分钟（突发 20），
// 全进程 120 次/分钟（突发 40）。
//
// 标定依据：单次哈希约 0.5 s CPU。全局 2 次/秒意味着被持续打满时也只用掉约 1.2 个核，
// 留得下一半给业务；而 2 核机器上不设闸门时，4 个并发认证就能把 CPU 吃干净。
// 单来源 20 的突发够一轮「一批设备同时重连」，持续 1 次/秒则挡住单机爆破。
// 共享出口 IP 的场景（办公室 NAT）会共享这一个桶——那是刻意的：CPU 是按 IP 无关的。
func Default() *Gate { return New(60, 20, 120, 40) }
