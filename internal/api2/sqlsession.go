package api2

// HTTP 是无状态通道，而事务（尤其是 SAVEPOINT）必须有「同一个会话」这个前提。
// 这里给 /v2/sql 加一个显式的会话通道：请求体里带 session 字段，同一 session 名
// 的多次请求共用一个 sqlcore.Session，于是 BEGIN / SAVEPOINT / ROLLBACK TO 才真的有
// 语义。不带 session 的请求仍然是一条语句一个自动事务——不会假装开了事务。

import (
	"strings"
	"sync"
	"time"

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
}

type sessionPool struct {
	mu  sync.Mutex
	m   map[string]*sqlSession
	db  *sqlcore.DB
	now func() time.Time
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
	p.mu.Unlock()
}

// open 在持锁状态下拿到（必要时创建）真实会话。
func (p *sessionPool) open(s *sqlSession) *sqlcore.Session {
	p.mu.Lock()
	db := p.db
	p.mu.Unlock()
	if s.ss == nil && db != nil {
		s.ss = db.Session()
	}
	return s.ss
}

// sessionID 只做基本规整：长度限制 + 去空白，避免把任意字符串当 key。
func sessionID(raw string) string {
	id := strings.TrimSpace(raw)
	if len(id) > 64 {
		id = id[:64]
	}
	return id
}
