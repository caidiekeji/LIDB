package engine

// 审计日志与登录退避的持久化。
//
// 审计为什么要落在库里而不是只打 stdout：出事后要回答「谁在什么时候删了那张表」，
// 而进程日志会被轮转、会被运维漏收、会被 attd 一起抹掉。写进 #audit| 下与数据同一份
// 存储，备份即带走审计。
//
// 抗篡改：每条记录带 Prev（上一条的 MAC）与 Mac（本条摘要），形成一条链。
// 链一旦被改动（删中间一条、改一条的 detail），后续所有 Prev 都对不上，verify 立刻能指到断裂的位置。
// 给了 AuditKey 时用 HMAC-SHA256：没有密钥就算有 root 也重算不出合法链；
// 没给时退化成 SHA-256 链，只能发现「随手改」，挡不住「重算整条链」——这一点
// 必须如实暴露在 verify 结果里（keyed=false），不能含糊成「已防篡改」。
//
// 登录退避为什么要落盘：只在内存里的话，攻击者只要让进程重启（或等到你发版重启）
// 失败计数就清零，慢速爆破的成本会低到可以忽略。

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	auditPrefix = "#audit|"
	// auditTailKey 存链尾 MAC：只用来「接着追加」，不用来做校验依据
	// （校验永远遍历全链重算，否则改掉这一个键就能让链看着是好的）。
	auditTailKey = "#auditmeta|tail"
	// auditTsKey 存最后一条记录的排序 ts，重启后从这里接着往上递增。
	auditTsKey = "#auditmeta|ts"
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
	Prev   string `json:"prev,omitempty"`   // 上一条的 MAC
	Mac    string `json:"mac,omitempty"`    // 本条 MAC
}

var auditSeq atomic.Uint64

// init 让 seq 每次进程启动的起点不同：主键里已含提交序号 ts，这里再错开一次，
// 避免重启后「同 ts 同 seq」把上一轮进程的审计记录覆盖掉。
func init() { auditSeq.Store(uint64(time.Now().UnixNano()) % 1_000_000) }

// canonical 是参与 MAC 的字节序列：字段之间用 0x1f 分隔，
// 避免「a|b」和「a」+「b」拼出同一串这种边界混淆。
func (en AuditEntry) canonical() []byte {
	var b strings.Builder
	for _, f := range []string{
		strconv.FormatUint(en.Seq, 10), strconv.FormatUint(en.Ts, 10), en.Time,
		en.Actor, en.Action, en.Target, en.Result, en.Detail, en.Remote, en.Prev,
	} {
		b.WriteString(f)
		b.WriteByte(0x1f)
	}
	return []byte(b.String())
}

// auditMAC 计算一条记录的 MAC；key 为空时退化为 SHA-256（仍能发现未重算的篡改）。
func auditMAC(key []byte, en AuditEntry) string {
	if len(key) > 0 {
		m := hmac.New(sha256.New, key)
		m.Write(en.canonical())
		return hex.EncodeToString(m.Sum(nil))
	}
	sum := sha256.Sum256(en.canonical())
	return hex.EncodeToString(sum[:])
}

// Audit 追加一条审计。返回错误只用于测试；业务路径上审计失败不该挡住操作，
// 但调用方应当把错误记进日志（否则就是「审计静默失效」）。
func (e *Engine) Audit(en AuditEntry) error {
	if en.Action == "" {
		return fmt.Errorf("%w: audit action is required", ErrInvalid)
	}
	now := e.now()
	en.Time = now.UTC().Format(time.RFC3339)
	if en.Result == "" {
		en.Result = "ok"
	}
	en.Seq = auditSeq.Add(1)

	// 链尾与写库在同一把锁里：两条并发审计若各自读到同一个 prev，
	// 后写的那条会把链分叉，verify 就会把正常写入报成篡改。
	e.auditMu.Lock()
	// 排序 ts 用墙钟纳秒并强制单调：早先版本用 db.LastTs()，空库时是 0，
	// 于是所有审计都挤在同一个 ts 上、只靠 seq 排序，而 seq 每次启动的起点不同，
	// 重启后新记录的键可能排到旧记录前面 —— 审计顺序会乱，链也读不成一条。
	ts := uint64(now.UnixNano())
	if ts <= e.auditTs {
		ts = e.auditTs + 1
	}
	en.Ts = ts
	e.auditTs = ts
	en.Prev = e.auditLast
	en.Mac = auditMAC(e.auditKey, en)
	// 键按 (ts, seq) 排序：字典序即时间序，倒序扫描就是「最近的事件在前」。
	key := fmt.Sprintf("%s%020d|%06d", auditPrefix, en.Ts, en.Seq)
	val, err := json.Marshal(en)
	if err != nil {
		e.auditMu.Unlock()
		return err
	}
	if _, err := e.db.Put(key, val); err != nil {
		e.auditMu.Unlock()
		return err
	}
	e.auditLast = en.Mac
	// 链尾单独存一份：重启后从这里接着写，不必为了拿一个 MAC 扫全表。
	_, _ = e.db.Put(auditTailKey, []byte(en.Mac))
	_, _ = e.db.Put(auditTsKey, []byte(strconv.FormatUint(ts, 10)))
	sink := e.auditSink
	e.auditMu.Unlock()
	// 库外镜像：拿到完整记录（含 MAC）才能校验，所以由引擎回调出去写文件。
	// 镜像失败不阻断业务，但必须打到 stderr —— 静默失效比没有镜像更糟。
	if sink != nil {
		sink(en)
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

// SetAuditSink 注册「每条审计写完后额外调用一次」的回调，用于库外镜像文件。
// 回调在写库之后调用，不参与链的计算。
func (e *Engine) SetAuditSink(fn func(AuditEntry)) {
	e.auditMu.Lock()
	e.auditSink = fn
	e.auditMu.Unlock()
}

// loadAuditTail 在启动时恢复链尾，让跨进程重启的链保持连续。
func (e *Engine) loadAuditTail() {
	if val, err := e.db.Get(auditTailKey); err == nil && len(val) > 0 {
		e.auditLast = string(val)
	}
	if val, err := e.db.Get(auditTsKey); err == nil && len(val) > 0 {
		if ts, err := strconv.ParseUint(string(val), 10, 64); err == nil {
			e.auditTs = ts
		}
	}
	// 老库没有 auditTsKey：退一步取最后一条审计记录的 ts，保证新记录接在后面。
	if e.auditTs == 0 {
		if kv, err := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0); err == nil && len(kv) > 0 {
			var en AuditEntry
			if json.Unmarshal(kv[len(kv)-1].Value, &en) == nil {
				e.auditTs = en.Ts
			}
		}
	}
}

// AuditVerifyReport 是一次链校验的结果。
type AuditVerifyReport struct {
	OK          bool   `json:"ok"`
	Checked     int    `json:"checked"`
	FirstBadSeq uint64 `json:"first_bad_seq,omitempty"` // 第一条对不上的记录
	BadReason   string `json:"bad_reason,omitempty"`
	Keyed       bool   `json:"keyed"`        // true = HMAC 链；false = 纯哈希链（可被整体重算）
	HeadTrimmed bool   `json:"head_trimmed"` // 最旧的记录已被裁剪，链头指针指向已删记录
	Legacy      int    `json:"legacy"`       // 迁移前（0.16.x）的无 MAC 记录条数，无法校验
	Tail        string `json:"tail,omitempty"`
}

// VerifyAudit 从头到尾重算整条链：既校验每条自己的 MAC，也校验 Prev 是否指向上一条的 MAC。
// 只校验 MAC 不校验 Prev 会漏掉「删掉中间一条」；只校验 Prev 会漏掉「改一条的内容」。
//
// 两类「不是篡改」的情况必须区分出来，否则升级或裁剪之后 verify 会一直红着，
// 最后所有人都学会无视它：
//   - Legacy：0.16.x 及更早写下的记录没有 Prev/Mac。它们只能出现在链头之前，
//     出现在链中间就是「删了中间记录、再塞一条无 MAC 的假记录」，按篡改处理。
//   - HeadTrimmed：AuditKeep 上限会裁掉最旧的记录，首条记录的 Prev 因此指向已删记录；
//     链头指针断了，但本条 MAC 仍然必须对得上。
func (e *Engine) VerifyAudit() (AuditVerifyReport, error) {
	rep := AuditVerifyReport{OK: true, Keyed: len(e.auditKey) > 0}
	kv, err := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0)
	if err != nil {
		return rep, err
	}
	prev := ""
	chained := false // 是否已进入带 MAC 的链
	fail := func(en AuditEntry, reason string) (AuditVerifyReport, error) {
		rep.OK = false
		rep.FirstBadSeq = en.Seq
		rep.BadReason = reason
		return rep, nil
	}
	for _, p := range kv {
		var en AuditEntry
		if json.Unmarshal(p.Value, &en) != nil {
			rep.OK = false
			rep.BadReason = "记录无法解析"
			return rep, nil
		}
		rep.Checked++
		if en.Mac == "" {
			if chained {
				return fail(en, "无 mac 的旧格式记录出现在带链的记录之后（中间有记录被删除或被伪造）")
			}
			rep.Legacy++
			continue
		}
		if !chained {
			chained = true
			if en.Prev != "" {
				// 链头指针指向已删记录：要么是 0.16.x 之后首条记录接在旧记录后面（旧记录无 MAC，
				// 所以 Prev 本该为空），要么是被 AuditKeep 裁掉了一段。两种都不算篡改，
				// 但要让调用方知道「这条链不覆盖建库以来的全部历史」。
				rep.HeadTrimmed = true
			}
		} else if en.Prev != prev {
			return fail(en, "prev 与上一条的 mac 不匹配（中间有记录被删除或被插入）")
		}
		if want := auditMAC(e.auditKey, en); want != en.Mac {
			return fail(en, "本条内容与 mac 不匹配（记录被修改）")
		}
		prev = en.Mac
	}
	rep.Tail = prev
	return rep, nil
}
