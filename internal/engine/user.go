package engine

// 账户与密码层。
//
// 为什么要有它：API Key 只适合「机器对机器」——一把 token 复制到配置文件里谁都看得见，
// 丢了也没法证明你是谁。人到数据库面前需要一个能证明身份、能改密、能注销的东西，
// 而且忘记凭据时必须有路可走（见 cmd/lidb 的 -reset-admin / -passwd）。
//
// 存储两条记录：
//
//	#usr|<username>          账户记录（PBKDF2 盐与摘要，绝不存明文）
//	#sess|<username>|<hash>  该账户名下的会话 Key 索引，用于改密/禁用时一次性全部作废
//
// 会话 Key 本身仍落在 #auth|<hash> 里，和普通 API Key 共用鉴权路径，
// 区别只是它带过期时间与属主，因此「登录换 token」不需要第二套中间件。

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
)

const userPrefix = "#usr|"
const sessPrefix = "#sess|"

// DefaultPBKDF2Iter 是新建账户的迭代次数。6 万轮在 2026 年已经不够：
// 一块消费级显卡对 PBKDF2-SHA256 6 万轮的离线速度到了每秒十几万次，
// 8 位随机口令也撑不了太久。60 万轮 ≈ 10 倍成本，登录一次约 0.5 s（2 vCPU 沙箱），
// 对交互式登录可接受；旧账户在下次登录成功时就地升级（verifyUser 里的 rehash）。
const DefaultPBKDF2Iter = 600000

// Session 是一次成功登录的身份：作用域与「是否必须改密」。
type Session struct {
	Username   string
	Scope      string
	MustChange bool
}

// UserInfo 是对外可见的账户信息，永远不含盐和摘要。
type UserInfo struct {
	Username   string `json:"username"`
	Scope      string `json:"scope"`
	Created    uint64 `json:"created"`
	Updated    uint64 `json:"updated"`
	Disabled   bool   `json:"disabled"`
	MustChange bool   `json:"must_change"`
}

type userRec struct {
	Username   string `json:"username"`
	Salt       string `json:"salt"`
	Hash       string `json:"hash"`
	Iter       int    `json:"iter"`
	Scope      string `json:"scope"`
	Created    uint64 `json:"created"`
	Updated    uint64 `json:"updated"`
	Disabled   bool   `json:"disabled"`
	MustChange bool   `json:"must_change"`
}

// pbkdf2SHA256 是 RFC 8018 的 PBKDF2-HMAC-SHA256。
// 标准库没有现成实现（Go 1.23 的 crypto/pbkdf2 还不存在），而项目要求零第三方依赖，
// 所以这里按规范实现 20 行：每个块做 iter 次 HMAC 并对结果异或。
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hashLen := prf.Size()
	blocks := (keyLen + hashLen - 1) / hashLen
	out := make([]byte, 0, blocks*hashLen)
	var idx [4]byte
	u := make([]byte, hashLen)
	t := make([]byte, hashLen)
	for blk := 1; blk <= blocks; blk++ {
		prf.Reset()
		prf.Write(salt)
		binary.BigEndian.PutUint32(idx[:], uint32(blk))
		prf.Write(idx[:])
		out = prf.Sum(out)
		copy(u, out[len(out)-hashLen:])
		copy(t, u)
		for n := 2; n <= iter; n++ {
			prf.Reset()
			prf.Write(u)
			u = u[:0]
			u = prf.Sum(u)
			for i := range t {
				t[i] ^= u[i]
			}
		}
		copy(out[len(out)-hashLen:], t)
	}
	return out[:keyLen]
}

func newSalt() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// validUsername 限制账户名形态：避免空名、超长名和带前缀分隔符的名字污染索引空间。
func validUsername(name string) error {
	if name == "" {
		return fmt.Errorf("%w: username is required", ErrInvalid)
	}
	if len(name) > 32 {
		return fmt.Errorf("%w: username longer than 32 bytes", ErrInvalid)
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
		default:
			return fmt.Errorf("%w: username may only contain letters, digits, '_', '-', '.'", ErrInvalid)
		}
	}
	if name == "." || name == ".." {
		return fmt.Errorf("%w: bad username", ErrInvalid)
	}
	return nil
}

// MinPasswordLen 是密码最短长度。8 位在 2026 年等于「没有密码」：
// 一块消费级显卡对 PBKDF2-SHA256 6 万轮的离线速度已经到了每秒十几万次，
// 8 位纯小写字母（26^8≈2e11）撑不过几十天，10 位混合字符才勉强够用。
const MinPasswordLen = 10

// weakPasswords 是一张小表：Top 100 里最常用于「照着改个后缀」的那几条，
// 加上本项目自己的产品名。它挡不住针对性爆破，但能挡住绝大多数顺手密码。
var weakPasswords = map[string]bool{
	"1234567890": true, "12345678910": true, "0123456789": true,
	"password": true, "password1": true, "password123": true, "passw0rd": true,
	"qwertyuiop": true, "qwerty123": true, "1qaz2wsx3edc": true,
	"admin12345": true, "administrator": true, "root12345": true,
	"iloveyou12": true, "letmein123": true, "welcome123": true,
	"abcd123456": true, "a123456789": true, "1q2w3e4r5t": true,
	"lidb123456": true, "caidie1234": true, "changeme12": true,
}

// validPassword 校验密码强度：长度、弱口令、与用户名相关、字符单一性。
// 规则是「下限」而不是「评分」：不做复杂度强制（必须含大写/符号），
// 因为那只会逼出 Password1! 这种更难记也更好猜的东西。
func validPassword(pw, username string) error {
	if len(pw) < MinPasswordLen {
		return fmt.Errorf("%w: password must be at least %d characters", ErrInvalid, MinPasswordLen)
	}
	if len(pw) > 256 {
		return fmt.Errorf("%w: password longer than 256 bytes", ErrInvalid)
	}
	low := strings.ToLower(pw)
	if weakPasswords[low] {
		return fmt.Errorf("%w: password is a well-known weak one", ErrInvalid)
	}
	if u := strings.ToLower(username); len(u) >= 3 && strings.Contains(low, u) {
		return fmt.Errorf("%w: password must not contain the username", ErrInvalid)
	}
	if sameRune(low) || monotonic(low) {
		return fmt.Errorf("%w: password must not be a single repeated character or a run like 1234567890", ErrInvalid)
	}
	return nil
}

func sameRune(s string) bool {
	r := []rune(s)
	for i := 1; i < len(r); i++ {
		if r[i] != r[0] {
			return false
		}
	}
	return true
}

// monotonic 判断整串是否是连续升/降序（1234567890 / abcdefghij / zyxwvutsrq）。
func monotonic(s string) bool {
	r := []rune(s)
	if len(r) < 2 {
		return true
	}
	up, down := true, true
	for i := 1; i < len(r); i++ {
		if r[i] != r[i-1]+1 {
			up = false
		}
		if r[i] != r[i-1]-1 {
			down = false
		}
	}
	return up || down
}

func (e *Engine) getUser(name string) (userRec, bool) {
	val, err := e.db.Get(userPrefix + name)
	if err != nil {
		return userRec{}, false
	}
	var u userRec
	if json.Unmarshal(val, &u) != nil {
		return userRec{}, false
	}
	return u, true
}

func (e *Engine) putUser(u userRec) error {
	val, err := json.Marshal(u)
	if err != nil {
		return err
	}
	_, err = e.db.Put(userPrefix+u.Username, val)
	return err
}

// CreateUser 新建账户；同名存在则报错（不静默覆盖别人的密码）。
func (e *Engine) CreateUser(name, password, scope string) error {
	if err := validUsername(name); err != nil {
		return err
	}
	if err := validPassword(password, name); err != nil {
		return err
	}
	if scope == "" {
		scope = ScopeWrite
	}
	if scope != ScopeAdmin && scope != ScopeWrite && scope != ScopeRead {
		return fmt.Errorf("%w: bad scope", ErrInvalid)
	}
	if _, ok := e.getUser(name); ok {
		return fmt.Errorf("%w: user %q already exists", ErrConflict, name)
	}
	salt, err := newSalt()
	if err != nil {
		return err
	}
	sum := pbkdf2SHA256([]byte(password), []byte(salt), DefaultPBKDF2Iter, 32)
	now := e.db.LastTs()
	return e.putUser(userRec{
		Username: name, Salt: salt, Hash: hex.EncodeToString(sum), Iter: DefaultPBKDF2Iter,
		Scope: scope, Created: now, Updated: now,
	})
}

// SetUserPassword 改密；mustChange 用于「管理员重置后强制改」。
// 改密同时作废该账户名下所有会话 Key —— 否则旧 token 还能用，改密就是假的。
func (e *Engine) SetUserPassword(name, password string, mustChange bool) error {
	if err := validPassword(password, name); err != nil {
		return err
	}
	u, ok := e.getUser(name)
	if !ok {
		return fmt.Errorf("%w: no such user %q", arc.ErrNotFound, name)
	}
	salt, err := newSalt()
	if err != nil {
		return err
	}
	sum := pbkdf2SHA256([]byte(password), []byte(salt), DefaultPBKDF2Iter, 32)
	u.Salt, u.Hash, u.Iter = salt, hex.EncodeToString(sum), DefaultPBKDF2Iter
	u.MustChange = mustChange
	u.Updated = e.db.LastTs()
	if err := e.putUser(u); err != nil {
		return err
	}
	_, err = e.RevokeUserSessions(name)
	return err
}

// VerifyUser 校验用户名密码。失败与「用户不存在」返回同一个 false，
// 不给攻击者「这个名字存在」的额外信息；比较用 constant time。
func (e *Engine) VerifyUser(name, password string) (Session, bool) {
	u, ok := e.getUser(name)
	if !ok || u.Disabled || u.Hash == "" {
		// 仍然跑一次 PBKDF2，避免用响应时间区分「用户不存在」和「密码错」。
		pbkdf2SHA256([]byte(password), []byte("dummy-salt"), DefaultPBKDF2Iter, 32)
		return Session{}, false
	}
	iter := u.Iter
	if iter <= 0 {
		iter = DefaultPBKDF2Iter
	}
	sum := pbkdf2SHA256([]byte(password), []byte(u.Salt), iter, 32)
	want, err := hex.DecodeString(u.Hash)
	if err != nil || subtle.ConstantTimeCompare(sum, want) != 1 {
		return Session{}, false
	}
	// 拿到明文口令的这一刻是唯一能升级哈希的时机：旧迭代次数的账户登录成功后
	// 就地换成新盐 + 新迭代次数。失败不影响本次登录（下次再试）。
	if u.Iter < DefaultPBKDF2Iter {
		e.upgradePasswordHash(u, password)
	}
	return Session{Username: u.Username, Scope: u.Scope, MustChange: u.MustChange}, true
}

// upgradePasswordHash 把一条旧迭代次数的账户记录升级到当前的迭代参数。
func (e *Engine) upgradePasswordHash(u userRec, password string) {
	salt, err := newSalt()
	if err != nil {
		return
	}
	sum := pbkdf2SHA256([]byte(password), []byte(salt), DefaultPBKDF2Iter, 32)
	u.Salt, u.Hash, u.Iter = salt, hex.EncodeToString(sum), DefaultPBKDF2Iter
	u.Updated = e.db.LastTs()
	_ = e.putUser(u)
}

// DeleteUser 删账户并作废其会话。
func (e *Engine) DeleteUser(name string) error {
	if _, ok := e.getUser(name); !ok {
		return fmt.Errorf("%w: no such user %q", arc.ErrNotFound, name)
	}
	if _, err := e.RevokeUserSessions(name); err != nil {
		return err
	}
	_, err := e.db.Delete(userPrefix + name)
	return err
}

// SetUserScope 改角色（read/write/admin）。
func (e *Engine) SetUserScope(name, scope string) error {
	if scope != ScopeAdmin && scope != ScopeWrite && scope != ScopeRead {
		return fmt.Errorf("%w: bad scope", ErrInvalid)
	}
	u, ok := e.getUser(name)
	if !ok {
		return fmt.Errorf("%w: no such user %q", arc.ErrNotFound, name)
	}
	u.Scope = scope
	u.Updated = e.db.LastTs()
	return e.putUser(u)
}

// ListUsers 列出全部账户（不含任何凭据材料）。
func (e *Engine) ListUsers() ([]UserInfo, error) {
	kv, err := e.db.NewSnapshot().Scan(userPrefix, prefixEnd(userPrefix), 0)
	if err != nil {
		return nil, err
	}
	out := make([]UserInfo, 0, len(kv))
	for _, p := range kv {
		var u userRec
		if json.Unmarshal(p.Value, &u) != nil {
			continue
		}
		out = append(out, UserInfo{
			Username: u.Username, Scope: u.Scope, Created: u.Created, Updated: u.Updated,
			Disabled: u.Disabled, MustChange: u.MustChange,
		})
	}
	return out, nil
}

// UserCount 给引导逻辑用：库内还没有账户时才自动建 admin。
func (e *Engine) UserCount() (int, error) {
	kv, err := e.db.NewSnapshot().Scan(userPrefix, prefixEnd(userPrefix), 0)
	return len(kv), err
}

// RevokeUserSessions 删掉某账户名下所有会话 Key，返回作废数量。
func (e *Engine) RevokeUserSessions(name string) (int, error) {
	prefix := sessPrefix + name + "|"
	kv, err := e.db.NewSnapshot().Scan(prefix, prefixEnd(prefix), 0)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range kv {
		hash := strings.TrimPrefix(string(p.Key), prefix)
		if _, err := e.db.Delete(authPrefix + hash); err == nil {
			n++
		}
		if _, err := e.db.Delete(string(p.Key)); err != nil {
			return n, err
		}
	}
	return n, nil
}

// IssueSessionKey 签发一把带过期时间与属主的会话 Key（登录用）。
// ttl<=0 时取 12 小时；上限 30 天，避免出现「永不过期的登录态」。
func (e *Engine) IssueSessionKey(owner, scope string, ttl time.Duration, mustChange bool) (string, time.Time, error) {
	if scope != ScopeAdmin && scope != ScopeWrite && scope != ScopeRead {
		return "", time.Time{}, fmt.Errorf("%w: bad scope", ErrInvalid)
	}
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	if ttl > 30*24*time.Hour {
		ttl = 30 * 24 * time.Hour
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, err
	}
	tok := hex.EncodeToString(raw)
	exp := e.now().Add(ttl)
	meta := KeyMeta{
		Name: owner, Scope: scope, Created: e.db.LastTs(),
		Expires: uint64(exp.Unix()), Owner: owner, MustChange: mustChange,
	}
	val, err := json.Marshal(meta)
	if err != nil {
		return "", time.Time{}, err
	}
	if _, err := e.db.Put(authPrefix+hashToken(tok), val); err != nil {
		return "", time.Time{}, err
	}
	if _, err := e.db.Put(sessPrefix+owner+"|"+hashToken(tok), []byte(meta.Name)); err != nil {
		return "", time.Time{}, err
	}
	// 给会话 Key 登记一个到期项，让 TTL 清理器在过期后把三处数据一起删掉
	// （auth 记录、owner 索引、ttl/exp 元数据）。这样读路径不需要任何写。
	var dl [8]byte
	binary.BigEndian.PutUint64(dl[:], uint64(exp.Unix()))
	if _, err := e.db.Put(ttlKey(authExpTable, hashToken(tok)), dl[:]); err != nil {
		return "", time.Time{}, err
	}
	if _, err := e.db.Put(expKey(exp.Unix(), authExpTable, hashToken(tok)), nil); err != nil {
		return "", time.Time{}, err
	}
	return tok, exp, nil
}

// KeyInfo 描述一把 token 的身份，鉴权中间件据此判断作用域与过期。
func (e *Engine) KeyInfo(tok string) (KeyMeta, bool) {
	if tok == "" {
		return KeyMeta{}, false
	}
	val, err := e.db.Get(authPrefix + hashToken(tok))
	if err != nil {
		return KeyMeta{}, false
	}
	var m KeyMeta
	if json.Unmarshal(val, &m) != nil {
		return KeyMeta{}, false
	}
	if m.Expires > 0 && e.now().Unix() > int64(m.Expires) {
		// 只判不写。鉴权在每条请求的读路径上，之前这里顺手 Delete，
		// 等于「一个过期的 token 每次请求都写一次 WAL」——批量重放旧 token
		// 就能把写盘打满。清理交给 TTL 清理器（SweepExpired 的 #auth 分支）。
		return KeyMeta{}, false
	}
	return m, true
}

// RevokeKey 注销单把 token（登出）。
func (e *Engine) RevokeKey(tok string) error {
	if tok == "" {
		return fmt.Errorf("%w: empty token", ErrInvalid)
	}
	h := hashToken(tok)
	if val, err := e.db.Get(authPrefix + h); err == nil {
		var m KeyMeta
		if json.Unmarshal(val, &m) == nil && m.Owner != "" {
			_, _ = e.db.Delete(sessPrefix + m.Owner + "|" + h)
		}
	}
	_, err := e.db.Delete(authPrefix + h)
	return err
}

// KeyEntry 是给管理面看的 Key 视图：只有摘要指纹，绝无明文 token。
// 为什么要指纹：库内只存 sha256，明文发出去那一刻之后就没人能再拿到；
// 要吊销/比对必须先能给这把 Key 一个稳定的名字，指纹就是这个名字。
type KeyEntry struct {
	Fingerprint string   `json:"fingerprint"`
	Name        string   `json:"name"`
	Scope       string   `json:"scope"`
	Created     uint64   `json:"created"`
	Expires     uint64   `json:"expires,omitempty"`
	Owner       string   `json:"owner,omitempty"`
	MustChange  bool     `json:"must_change,omitempty"`
	Tables      []string `json:"tables,omitempty"`
	AllowDDL    bool     `json:"allow_ddl,omitempty"`
	Expired     bool     `json:"expired,omitempty"`
	Session     bool     `json:"session,omitempty"` // 账户登录换来的 token
	// PolicyRows / PolicyCols 是行/列策略的规则条数（0 表示不限制）。
	// 列表里给计数而不是完整规则：运维只需要看「这把 Key 是不是被收窄了」。
	PolicyRows int `json:"policy_rows,omitempty"`
	PolicyCols int `json:"policy_cols,omitempty"`
}

// KeyFingerprint 是 sha256 摘要的前 12 位十六进制（48 bit）：
// 碰撞概率对「几百把 Key」这个量级可以忽略，足够短到能贴在 issue 里讨论。
func KeyFingerprint(hash string) string {
	if len(hash) < 12 {
		return hash
	}
	return hash[:12]
}

// ListKeys 列出库里所有 Key 的元数据（含作用域、白名单、指纹、是否过期）。
func (e *Engine) ListKeys() ([]KeyEntry, error) {
	kv, err := e.db.NewSnapshot().Scan(authPrefix, prefixEnd(authPrefix), 0)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	out := make([]KeyEntry, 0, len(kv))
	for _, p := range kv {
		var m KeyMeta
		if json.Unmarshal(p.Value, &m) != nil {
			continue
		}
		h := strings.TrimPrefix(string(p.Key), authPrefix)
		out = append(out, KeyEntry{
			Fingerprint: KeyFingerprint(h), Name: m.Name, Scope: m.Scope,
			Created: m.Created, Expires: m.Expires, Owner: m.Owner, MustChange: m.MustChange,
			// 展示「有效权限」而不是原始字段：admin 天生可 DDL，
			// 列表里显示 false 会让人以为它不能建表。
			Tables: m.Tables, AllowDDL: m.CanDDL(),
			Expired:    m.Expires > 0 && now > int64(m.Expires),
			Session:    m.Owner != "",
			PolicyRows: len(m.Policy.Rows), PolicyCols: len(m.Policy.Cols),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Created != out[j].Created {
			return out[i].Created < out[j].Created
		}
		return out[i].Fingerprint < out[j].Fingerprint
	})
	return out, nil
}

// RevokeKeyByFingerprint 按指纹吊销。要求指纹唯一命中：
// 命中多把就报冲突而不是「全删」，避免一个手滑的短前缀批量作废生产凭据。
func (e *Engine) RevokeKeyByFingerprint(fp string) (KeyEntry, error) {
	fp = strings.ToLower(strings.TrimSpace(fp))
	if len(fp) < 8 || len(fp) > 64 {
		return KeyEntry{}, fmt.Errorf("%w: fingerprint must be 8-64 hex chars", ErrInvalid)
	}
	if _, err := hex.DecodeString(fp); err != nil {
		return KeyEntry{}, fmt.Errorf("%w: fingerprint must be hex", ErrInvalid)
	}
	kv, err := e.db.NewSnapshot().Scan(authPrefix, prefixEnd(authPrefix), 0)
	if err != nil {
		return KeyEntry{}, err
	}
	var hits []string
	for _, p := range kv {
		h := strings.TrimPrefix(string(p.Key), authPrefix)
		if strings.HasPrefix(h, fp) {
			hits = append(hits, h)
		}
	}
	switch {
	case len(hits) == 0:
		return KeyEntry{}, fmt.Errorf("%w: no key with fingerprint %q", arc.ErrNotFound, fp)
	case len(hits) > 1:
		return KeyEntry{}, fmt.Errorf("%w: fingerprint %q matches %d keys, use a longer prefix", ErrConflict, fp, len(hits))
	}
	h := hits[0]
	val, _ := e.db.Get(authPrefix + h)
	var m KeyMeta
	_ = json.Unmarshal(val, &m)
	entry := KeyEntry{
		Fingerprint: KeyFingerprint(h), Name: m.Name, Scope: m.Scope, Created: m.Created,
		Expires: m.Expires, Owner: m.Owner, Tables: m.Tables, AllowDDL: m.CanDDL(), Session: m.Owner != "",
		PolicyRows: len(m.Policy.Rows), PolicyCols: len(m.Policy.Cols),
	}
	if m.Owner != "" {
		_, _ = e.db.Delete(sessPrefix + m.Owner + "|" + h)
	}
	if _, err := e.db.Delete(authPrefix + h); err != nil {
		return KeyEntry{}, err
	}
	return entry, nil
}

// RevokeAllKeysExcept 批量清理：用于「一键把除自己以外的 Key 全作废」这类应急动作。
// keep 里放要保留的指纹；返回作废数量。
func (e *Engine) RevokeAllKeysExcept(keep []string) (int, error) {
	keys, err := e.ListKeys()
	if err != nil {
		return 0, err
	}
	keepSet := map[string]bool{}
	for _, k := range keep {
		keepSet[strings.ToLower(strings.TrimSpace(k))] = true
	}
	n := 0
	for _, k := range keys {
		if keepSet[k.Fingerprint] {
			continue
		}
		if _, err := e.RevokeKeyByFingerprint(k.Fingerprint); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// ScramCredentials 交出「验证 SCRAM 证明所需的最小信息」：salt、迭代次数、
// 以及 SaltedPassword（即新建账户时 PBKDF2 的输出，落库字段叫 Hash）。
//
// 为什么不复用 VerifyUser：那条路要客户端把明文密码发上来，服务端再算一遍；
// 而 SCRAM 的价值正是密码不上线——客户端自己算 SaltedPassword，服务端只用
// 已存的 SaltedPassword 重新推出 StoredKey/ServerKey 来验证明文为零的证明。
//
// 账户不存在或已禁用时返回 (dummySalt, defaultIter, 随机 32 字节, "", false, false)：
// 调用方照常走完挑战-证明，最后以同一个错误失败，避免用响应速度或错误码区分
// 「用户不存在」和「密码错」。
func (e *Engine) ScramCredentials(name string) (salt string, iter int, saltedPW []byte, scope string, mustChange, ok bool) {
	u, found := e.getUser(name)
	if found && !u.Disabled && u.Hash != "" {
		if b, err := hex.DecodeString(u.Hash); err == nil && len(b) == 32 {
			it := u.Iter
			if it <= 0 {
				it = DefaultPBKDF2Iter
			}
			return u.Salt, it, b, u.Scope, u.MustChange, true
		}
	}
	fake := make([]byte, 32)
	_, _ = rand.Read(fake)
	return "00000000000000000000000000000000", DefaultPBKDF2Iter, fake, "", false, false
}
