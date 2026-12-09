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
)

type sqlSession struct {
	mu   sync.Mutex
	ss   *sqlcore.Session
	last time.Time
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
func (a *App) abortSession(body sqlRequest, meta engine.KeyMeta) {
	id := sessionID(body.Session)
	if id == "" {
		return
	}
	e := a.sqlSessions.acquire(id + "|" + policyTag(meta.Policy))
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
func (p *sessionPool) acquire(id string) *sqlSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for k, s := range p.m {
		if now.Sub(s.last) > sessionIdleTTL {
			delete(p.m, k)
			// 过期时事务还没结束：回滚掉，别把半截写留在内存里
			s.mu.Lock()
			if s.ss.InTx() {
				_, _ = s.ss.Exec("ROLLBACK", nil)
			}
			s.mu.Unlock()
		}
	}
	if s, ok := p.m[id]; ok {
		s.last = now
		return s
	}
	if len(p.m) >= sessionMax {
		// 满了先踢最旧的一个，保证新会话可用
		var oldestKey string
		var oldest time.Time
		for k, s := range p.m {
			if oldestKey == "" || s.last.Before(oldest) {
				oldestKey, oldest = k, s.last
			}
		}
		if oldestKey != "" {
			delete(p.m, oldestKey)
		}
	}
	s := &sqlSession{ss: nil, last: now}
	p.m[id] = s
	return s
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
	if s.ss != nil {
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
