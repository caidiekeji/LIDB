package api2

// HTTP 是无状态通道，而事务（尤其是 SAVEPOINT）必须有「同一个会话」这个前提。
// 这里给 /v2/sql 加一个显式的会话通道：请求体里带 session 字段，同一 session 名
// 的多次请求共用一个 sqlcore.Session，于是 BEGIN / SAVEPOINT / ROLLBACK TO 才真的有
// 语义。不带 session 的请求仍然是一条语句一个自动事务——不会假装开了事务。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/policy"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

const (
	sessionIdleTTL = 2 * time.Minute
	sessionMax     = 512
	// sessionPerKey 是单把 Key 的会话上限。只有全局 512 时，一把 write Key 用 512 个
	// 不同会话名就能把池占满，随后每个新会话都会把别人的事务挤掉——配额必须按 Key 分。
	sessionPerKey = 64
)

type sqlSession struct {
	mu   sync.Mutex
	ss   *sqlcore.Session
	last time.Time
	// fp 是创建这个会话的 Key 指纹：会话池按它做配额，别让一把 Key 挤掉别人的会话。
	fp string
	// pol 是该会话绑定的行/列策略指纹；非空时会话用自己的 DB（策略包在 Store 外面），
	// 而不是共享 a.sql——否则同一个 session id 被另一把 Key 复用时，事务状态会跨权限串。
	pol string
	db  *sqlcore.DB
}

type sessionPool struct {
	mu   sync.Mutex
	m    map[string]*sqlSession
	db   *sqlcore.DB
	base sqlcore.Store // 策略会话从这层重新包，而不是复用已包过的 Store
	now  func() time.Time
}

// abortSession 把该请求所在的事务标记为出错。语句在 authSQL 里就被拒（策略、守卫）
// 时调用：它没有进 SQL 层，若不在这里置位，同一事务前面已经缓冲的写会在 COMMIT 时落盘。
func (a *App) abortSession(body sqlRequest, meta engine.KeyMeta, fp string) {
	id := sessionID(body.Session)
	if id == "" {
		return
	}
	e := a.sqlSessions.acquire(sessionKey(id, meta, fp), fp)
	e.mu.Lock()
	if e.ss != nil {
		e.ss.Abort()
	}
	e.mu.Unlock()
}

func newSessionPool() *sessionPool {
	return &sessionPool{m: map[string]*sqlSession{}, now: time.Now}
}

// acquire 取（或新建）一个会话，并顺手清掉过期的。
func (p *sessionPool) acquire(id, fp string) *sqlSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for k, s := range p.m {
		if now.Sub(s.last) > sessionIdleTTL {
			delete(p.m, k)
			s.rollback()
		}
	}
	if s, ok := p.m[id]; ok {
		s.last = now
		return s
	}
	// 单 Key 配额：满了只踢这把 Key 自己最旧的会话，别人的会话一个都不动。
	var own int
	var oldestKey string
	var oldest time.Time
	for k, s := range p.m {
		if s.fp != fp {
			continue
		}
		own++
		if oldestKey == "" || s.last.Before(oldest) {
			oldestKey, oldest = k, s.last
		}
	}
	if oldestKey != "" && own >= sessionPerKey {
		delete(p.m, oldestKey)
	}
	if len(p.m) >= sessionMax {
		// 全局兜底：各 Key 都没超配额却挤满了，只能踢全局最旧的一个，保证新会话可用
		var victim string
		var oldestGlobal time.Time
		for k, s := range p.m {
			if victim == "" || s.last.Before(oldestGlobal) {
				victim, oldestGlobal = k, s.last
			}
		}
		if victim != "" {
			delete(p.m, victim)
		}
	}
	s := &sqlSession{ss: nil, last: now, fp: fp}
	p.m[id] = s
	return s
}

// rollback 丢弃会话里未结束的事务：会话被清出池子时不能把半截写留在内存里。
func (s *sqlSession) rollback() {
	s.mu.Lock()
	if s.ss != nil && s.ss.InTx() {
		_, _ = s.ss.Exec("ROLLBACK", nil)
	}
	s.mu.Unlock()
}

// bindDB 让会话池知道该用哪个 SQL 入口（App 挂 SQL 时调用一次）。
func (p *sessionPool) bindDB(db *sqlcore.DB) {
	p.mu.Lock()
	p.db = db
	if db != nil {
		p.base = db.Store()
	}
	p.mu.Unlock()
}

// baseStore 返回未包策略的原始 Store（策略会话在它外面再包一层）。
func (p *sessionPool) baseStore() sqlcore.Store {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.base
}

// open 在持锁状态下拿到（必要时创建）真实会话。
// pol 非空时用「策略包着的 Store」新建一个专属 DB，避免与共享会话互相污染。
func (p *sessionPool) open(s *sqlSession, pol *policy.Policy) *sqlcore.Session {
	return p.openAs(s, pol, sqlcore.Identity{})
}

// openAs 是带身份的 open：有角色时给这条会话一个专属 DB（身份不能挂在共享 DB 上）。
func (p *sessionPool) openAs(s *sqlSession, pol *policy.Policy, id sqlcore.Identity) *sqlcore.Session {
	if s.ss != nil {
		return s.ss
	}
	// 身份非空（哪怕只是有名字、没有角色）就给独立 DB：requireAdmin 靠 Name 判断
	// 「这是一把具体的 Key，不是 CLI 直连」，少了它 write Key 就能建角色。
	if id.Name != "" || !id.Empty() {
		base := p.baseStore()
		if base == nil {
			return nil
		}
		var st sqlcore.Store = base
		if pol != nil && !pol.Empty() {
			st = sqlcore.NewPolicyStore(base, *pol)
		}
		db := sqlcore.New(st)
		db.SetIdentity(id)
		s.ss = db.Session()
		return s.ss
	}
	var db *sqlcore.DB
	if pol != nil && !pol.Empty() {
		base := p.baseStore()
		if base == nil {
			return nil
		}
		db = sqlcore.New(sqlcore.NewPolicyStore(base, *pol))
	} else {
		p.mu.Lock()
		db = p.db
		p.mu.Unlock()
	}
	if db == nil {
		return nil
	}
	s.ss = db.Session()
	return s.ss
}

// policyTag 是策略的短指纹：不同策略必须落到不同会话，否则事务状态会跨权限串。
// sessionKey 是会话池的键：会话名 + Key 指纹 + 策略指纹，三者缺一不可。
// 只带策略指纹时，两把策略相同（常见：都没有策略）的 Key 用同一个 session 名
// 就能拿到同一条 sqlcore.Session——读到对方未提交的行，或者干脆把对方的事务回滚掉。
func sessionKey(id string, meta engine.KeyMeta, fp string) string {
	return id + "|" + fp + "|" + policyTag(meta.Policy)
}

func policyTag(p policy.Policy) string {
	if p.Empty() {
		return ""
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "pol"
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:4])
}

// sessionID 只做基本规整：长度限制 + 去空白，避免把任意字符串当 key。
func sessionID(raw string) string {
	id := strings.TrimSpace(raw)
	if len(id) > 64 {
		id = id[:64]
	}
	return id
}
