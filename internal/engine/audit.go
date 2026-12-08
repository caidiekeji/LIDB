package engine

// 审计日志与登录退避的持久化。
//
// 审计为什么要落在库里而不是只打 stdout：出事后要回答「谁在什么时候删了那张表」，
// 而进程日志会被轮转、会被运维漏收、会被 attd 一起抹掉。写进 #audit| 下与数据同一份
// 存储，备份即带走审计；代价是它只能防「误操作和普通越权」，防不了拿到 root 的人。
//
// 登录退避为什么要落盘：只在内存里的话，攻击者只要让进程重启（或等到你发版重启）
// 失败计数就清零，慢速爆破的成本会低到可以忽略。

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

const (
	auditPrefix = "#audit|"
	// AuditKeep 是审计保留条数上限：超出后裁掉最旧的，防止审计把盘写满
	// （安全措施自己变成可用性故障是最常见的翻车方式）。
	AuditKeep = 20000

	lockPrefix = "#lock|"
	// LockWindow 是失败计数的衰减窗口：15 分钟内没有新的失败就重新计数，
	// 否则「一天里偶尔输错一次密码」累积到第五次就被锁，用户体验不可接受。
	LockWindow = 15 * time.Minute

	// 登录退避参数：连续 5 次失败开始锁，30 秒起，每次翻倍，封顶 5 分钟。
	LoginMaxFails = 5
	LoginLockBase = 30 * time.Second
	LoginLockMax  = 5 * time.Minute
)

// AuditEntry 是一条安全事件。只记「谁对什么做了什么、结果如何」，
// 不记 SQL 全文里的参数值（可能含密码/手机号），也不记 token。
type AuditEntry struct {
	Seq    uint64 `json:"seq"`
	Ts     uint64 `json:"ts"`
	Time   string `json:"time"`
	Actor  string `json:"actor"`            // 账户名，或 key:<名字>#<指纹>
	Action string `json:"action"`           // login.ok / login.fail / key.issue / ddl / table.drop ...
	Target string `json:"target,omitempty"` // 表名 / 用户名 / Key 指纹
	Result string `json:"result"`           // ok / denied / error
	Detail string `json:"detail,omitempty"`
	Remote string `json:"remote,omitempty"` // 客户端地址（不带端口）
}

var auditSeq atomic.Uint64

// init 让 seq 每次进程启动的起点不同：主键里已含提交序号 ts，这里再错开一次，
// 避免重启后「同 ts 同 seq」把上一轮进程的审计记录覆盖掉。
func init() { auditSeq.Store(uint64(time.Now().UnixNano()) % 1_000_000) }

// Audit 追加一条审计。返回错误只用于测试；业务路径上审计失败不该挡住操作，
// 但调用方应当把错误记进日志（否则就是「审计静默失效」）。
func (e *Engine) Audit(en AuditEntry) error {
	if en.Action == "" {
		return fmt.Errorf("%w: audit action is required", ErrInvalid)
	}
	now := e.now()
	en.Ts = e.db.LastTs()
	en.Time = now.UTC().Format(time.RFC3339)
	if en.Result == "" {
		en.Result = "ok"
	}
	en.Seq = auditSeq.Add(1)
	// 键按 (ts, seq) 排序：字典序即时间序，倒序扫描就是「最近的事件在前」。
	key := fmt.Sprintf("%s%020d|%06d", auditPrefix, en.Ts, en.Seq)
	val, err := json.Marshal(en)
	if err != nil {
		return err
	}
	if _, err := e.db.Put(key, val); err != nil {
		return err
	}
	if en.Seq%256 == 0 {
		e.trimAudit()
	}
	return nil
}

// trimAudit 在超限时裁掉最旧的一批（每次删 256 条，摊薄成本）。
func (e *Engine) trimAudit() {
	kv, err := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), AuditKeep+257)
	if err != nil || len(kv) <= AuditKeep {
		return
	}
	for i := 0; i < len(kv)-AuditKeep; i++ {
		_, _ = e.db.Delete(string(kv[i].Key))
	}
}

// ListAudit 返回最近 limit 条审计（新的在前）；since>0 时只要 ts>=since 的。
func (e *Engine) ListAudit(limit int, since uint64) ([]AuditEntry, error) {
	if limit <= 0 || limit > AuditKeep {
		limit = 200
	}
	kv, err := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0)
	if err != nil {
		return nil, err
	}
	out := make([]AuditEntry, 0, limit)
	for i := len(kv) - 1; i >= 0 && len(out) < limit; i-- {
		var en AuditEntry
		if json.Unmarshal(kv[i].Value, &en) != nil {
			continue
		}
		if since > 0 && en.Ts < since {
			continue
		}
		out = append(out, en)
	}
	return out, nil
}

// AuditCount 返回当前审计条数（管理面显示用）。
func (e *Engine) AuditCount() (int, error) {
	kv, err := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0)
	return len(kv), err
}

// lockState 是某个退避键的失败计数。Until 存的是「解除锁定」的 Unix 秒。
type lockState struct {
	Fails int    `json:"fails"`
	Last  uint64 `json:"last"`
	Until uint64 `json:"until"`
}

func (e *Engine) getLock(key string) lockState {
	var st lockState
	val, err := e.db.Get(lockPrefix + key)
	if err != nil || json.Unmarshal(val, &st) != nil {
		return lockState{}
	}
	return st
}

// LoginLocked 返回该键当前的剩余锁定时间；0 表示没被锁。
func (e *Engine) LoginLocked(key string) time.Duration {
	st := e.getLock(key)
	now := uint64(e.now().Unix())
	if st.Until <= now {
		return 0
	}
	return time.Duration(st.Until-now) * time.Second
}

// LoginFail 记一次登录失败并返回因此产生的锁定时长（0 表示还没到阈值）。
// 阈值 5 次、退避 30s 起、指数增长、封顶 5min —— 与 api2 的常量保持一致，
// 但判定放在引擎里，重启后依然生效。
func (e *Engine) LoginFail(key string) time.Duration {
	now := uint64(e.now().Unix())
	st := e.getLock(key)
	if st.Last > 0 && now > st.Last && time.Duration(now-st.Last)*time.Second > LockWindow {
		st.Fails = 0
	}
	st.Fails++
	st.Last = now
	if st.Fails >= LoginMaxFails {
		d := LoginLockBase
		for i := LoginMaxFails; i < st.Fails && d < LoginLockMax; i++ {
			d *= 2
		}
		if d > LoginLockMax {
			d = LoginLockMax
		}
		st.Until = now + uint64(d/time.Second)
	}
	val, _ := json.Marshal(st)
	_, _ = e.db.Put(lockPrefix+key, val)
	if st.Until > now {
		return time.Duration(st.Until-now) * time.Second
	}
	return 0
}

// LoginOK 清除失败计数（成功登录后不再累计）。
func (e *Engine) LoginOK(key string) {
	if st := e.getLock(key); st.Fails == 0 && st.Until == 0 {
		return
	}
	_, _ = e.db.Delete(lockPrefix + key)
}

// PruneLocks 清掉早已过期的退避记录（启动时跑一次，避免键空间长草）。
func (e *Engine) PruneLocks() int {
	kv, err := e.db.NewSnapshot().Scan(lockPrefix, prefixEnd(lockPrefix), 0)
	if err != nil {
		return 0
	}
	now := uint64(e.now().Unix())
	n := 0
	for _, p := range kv {
		var st lockState
		if json.Unmarshal(p.Value, &st) != nil {
			continue
		}
		if st.Until != 0 && st.Until+uint64((2*LockWindow)/time.Second) < now {
			if _, err := e.db.Delete(string(p.Key)); err == nil {
				n++
			}
		}
	}
	return n
}

// LockKeys 汇总当前的锁定状态，给管理面看「谁被锁了多久」。
func (e *Engine) LockKeys() (map[string]uint64, error) {
	kv, err := e.db.NewSnapshot().Scan(lockPrefix, prefixEnd(lockPrefix), 0)
	if err != nil {
		return nil, err
	}
	now := uint64(e.now().Unix())
	out := map[string]uint64{}
	for _, p := range kv {
		var st lockState
		if json.Unmarshal(p.Value, &st) != nil {
			continue
		}
		if st.Until > now {
			out[strings.TrimPrefix(string(p.Key), lockPrefix)] = st.Until - now
		}
	}
	return out, nil
}

// auditActionList 只是给 CLI/文档用的可读清单（保持与代码一致）。
var auditActionList = []string{
	"login.ok", "login.fail", "login.locked", "logout",
	"password.change", "password.reset",
	"user.add", "user.rm", "user.passwd", "user.scope",
	"key.issue", "key.revoke",
	"ddl", "table.drop", "collection.drop",
	"sql.denied",
}

// AuditActions 返回已知的审计动作名（按字典序）。
func AuditActions() []string {
	out := append([]string(nil), auditActionList...)
	sort.Strings(out)
	return out
}
