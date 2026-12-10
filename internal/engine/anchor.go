package engine

// 审计链的外部锚定。
//
// 链本身只能证明「库里的记录自洽」：拿到写权限的人可以把整条链重算一遍，
// 让 verify 看起来完全正常。锚定的作用是把「某一刻的链尾」抄到库外：
// 之后无论谁重算链，重算出来的 tail 都与锚定对不上，除非他连锚定文件一起改——
// 而锚定文件在库外、append-only、每行还带自己的 HMAC 链。
//
// 锚定记录只存 (条数, 链尾 MAC)，不存审计内容：泄漏锚定文件等于泄漏「某一刻有多少条审计」，
// 那是可接受的；把内容抄出去反而会变成一份没有生命周期管理的副本。

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// anchorPtrKey 存「锚定文件写到第几条、最后一行 mac」。
// 文件里的行只靠自己串不成链尾证据：删掉最后 N 行，剩下的行仍然首尾自洽。
// 把 (N, mac) 另存一份在库里，删除尾部锚定行就必须同时改库里的指针，
// 而库里这个键又会被下一次 verify 与文件比对——两处都改才不报警，成本更高。
const anchorPtrKey = "#auditmeta|anchor"

type anchorPtr struct {
	N   int    `json:"n"`
	Mac string `json:"mac"`
}

// AnchorRecord 是一条锚定。
type AnchorRecord struct {
	// N 是锚定序号（从 1 递增）。0 表示 0.19 之前写下的旧行，只跳过序号校验。
	N       int    `json:"n,omitempty"`
	Checked int    `json:"checked"` // 该时刻链上的记录条数
	Tail    string `json:"tail"`    // 链尾 MAC
	Ts      uint64 `json:"ts"`      // Unix 秒
	Prev    string `json:"prev,omitempty"`
	Mac     string `json:"mac,omitempty"`
	// MacKind 与审计记录同义：锚定行也可能是「当时没有审计密钥」写下的 SHA-256，
	// 之后补上密钥不能让这些行看起来像被改过（否则锚定会先于审计链变成假阳性）。
	MacKind string `json:"mac_kind,omitempty"`
	// TsaHash 是这条锚定的 RFC 3161 时间戳 token 的 SHA-256（token 存在 <anchor>.tsa）；
	// TsaTime 是 TSA 签下的 genTime（Unix 秒）。没有启用第三方时间戳时为空/0。
	TsaHash string `json:"tsa_hash,omitempty"`
	TsaTime uint64 `json:"tsa_time,omitempty"`
}

// anchorCore 是不含时间戳字段的部分：TSA 的 messageImprint 就是对它求 SHA-256。
// 时间戳请求发出时还不知道 token 的 hash，所以 imprint 只能覆盖这四项。
func anchorCore(r AnchorRecord) []byte {
	s := strconv.Itoa(r.Checked) + "\x1f" + r.Tail + "\x1f" + strconv.FormatUint(r.Ts, 10) + "\x1f" + r.Prev
	return []byte(s)
}

// anchorCanonical 参与 MAC 的字段：核心四项 + 时间戳标识。
// 时间戳字段为空时字节与旧版本完全一致——0.18 及以前写下的锚定行照样验得过。
func anchorCanonical(r AnchorRecord) []byte {
	s := string(anchorCore(r))
	if r.TsaHash != "" {
		s += "\x1f" + r.TsaHash + "\x1f" + strconv.FormatUint(r.TsaTime, 10)
	}
	return []byte(s)
}

// anchorMAC 用审计密钥签锚定行；没有密钥时退化为 SHA-256（仍能发现未重算的改动）。
func anchorMAC(key []byte, r AnchorRecord) string {
	if len(key) > 0 {
		m := hmac.New(sha256.New, key)
		m.Write(anchorCanonical(r))
		return hex.EncodeToString(m.Sum(nil))
	}
	sum := sha256.Sum256(anchorCanonical(r))
	return hex.EncodeToString(sum[:])
}

// anchorMacOK 与 auditMacOK 同一套兼容规则：按行自带的 MacKind 校验，
// 无标记的行两种算法都试，用当前密钥算不了的报「无法校验」而不是「被改」。
func anchorMacOK(key []byte, r AnchorRecord) (ok, verifiable bool) {
	shaOK := func() bool {
		sum := sha256.Sum256(anchorCanonical(r))
		return hmac.Equal([]byte(hex.EncodeToString(sum[:])), []byte(r.Mac))
	}
	hmacOK := func() bool {
		m := hmac.New(sha256.New, key)
		m.Write(anchorCanonical(r))
		return hmac.Equal([]byte(hex.EncodeToString(m.Sum(nil))), []byte(r.Mac))
	}
	switch r.MacKind {
	case macKindHMAC:
		if len(key) == 0 {
			return false, false
		}
		return hmacOK(), true
	case macKindSHA:
		return shaOK(), true
	}
	if shaOK() {
		return true, true
	}
	if len(key) > 0 {
		if hmacOK() {
			return true, true
		}
		return false, true
	}
	return false, false
}

// anchorMu 串行化锚定文件的追加（并发锚定会写出两条 prev 相同的记录）。
type anchorState struct {
	mu     sync.Mutex
	last   string // 上一条锚定的 mac
	lastN  int
	loaded bool
}

// SetAuditAnchor 设置锚定文件路径；空串表示关闭（默认）。
func (e *Engine) SetAuditAnchor(path string) {
	e.auditMu.Lock()
	e.anchorPath = path
	e.auditMu.Unlock()
}

// SetAuditTSA 启用第三方时间戳：url 为空表示关闭（默认）；roots 为空时只验签名自洽，
// 不做证书链校验（报告里会明确标出来）。
func (e *Engine) SetAuditTSA(url string, roots *x509.CertPool, timeout time.Duration) {
	e.auditMu.Lock()
	e.tsaURL = strings.TrimSpace(url)
	e.tsaRoots = roots
	e.tsaTimeout = timeout
	e.auditMu.Unlock()
}

// tsaPathFor 返回时间戳文件路径：与锚定文件同目录、同名前缀，扩展名 .tsa。
func tsaPathFor(anchorPath string) string { return anchorPath + ".tsa" }

// requestTSA 为一条锚定申请时间戳，成功时写进 .tsa 文件（先写 token 再写锚定行：
// 宁可多一条没人引用的 token，也不要出现「锚定说有时间戳、token 却没了」）。
func (e *Engine) requestTSA(ctx context.Context, anchorPath string, rec *AnchorRecord) error {
	imprint := sha256.Sum256(anchorCore(*rec))
	nonce, err := randInt()
	if err != nil {
		return err
	}
	req := buildTSRequest(imprint[:], nonce, true)
	token, err := tsaRequest(ctx, e.tsaURL, req, e.tsaTimeout)
	if err != nil {
		return err
	}
	res, err := ParseTSAToken(token, imprint[:], e.tsaRoots)
	if err != nil {
		return err
	}
	rec.TsaHash = tokenImprint(token)
	rec.TsaTime = uint64(res.GenTime.Unix())

	line, err := json.Marshal(tsLine{
		Ts: rec.Ts, GenTime: rec.TsaTime, Hash: rec.TsaHash, Token: b64(token),
	})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(tsaPathFor(anchorPath), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

func randInt() (*big.Int, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return new(big.Int).SetBytes(b), nil
}

// AnchorAudit 追加一条锚定，返回这条记录。
// 调用频率由上层控制（-audit-anchor-interval），这里不做节流：
// 锚定是「某一刻的快照」，写多写少都成立，只是文件大小不同。
func (e *Engine) AnchorAudit() (AnchorRecord, error) {
	var rec AnchorRecord
	e.auditMu.Lock()
	path := e.anchorPath
	e.auditMu.Unlock()
	if path == "" {
		return rec, fmt.Errorf("%w: audit anchor is not configured (-audit-anchor)", ErrInvalid)
	}
	rep, err := e.VerifyAudit()
	if err != nil {
		return rec, err
	}
	if !rep.OK {
		// 链已经不对了，锚定它等于把「坏的」固化成「权威的」。
		return rec, fmt.Errorf("refusing to anchor a broken chain: seq %d: %s", rep.FirstBadSeq, rep.BadReason)
	}
	rec = AnchorRecord{Checked: rep.Checked, Tail: rep.Tail, Ts: uint64(e.now().Unix())}

	e.anchor.mu.Lock()
	defer e.anchor.mu.Unlock()
	if !e.anchor.loaded {
		last, n, err := readAnchorTail(path)
		if err != nil {
			return rec, err
		}
		e.anchor.last, e.anchor.lastN, e.anchor.loaded = last, n, true
	}
	rec.Prev = e.anchor.last
	rec.N = e.anchor.lastN + 1
	e.auditMu.Lock()
	tsaURL := e.tsaURL
	e.auditMu.Unlock()
	if tsaURL != "" {
		// 时间戳在算 mac 之前拿：token 标识要进 mac 覆盖范围，
		// 否则「把 tsa_hash 换成另一条 token 的」不会破坏锚定行自身的校验。
		if err := e.requestTSA(context.Background(), path, &rec); err != nil {
			return rec, fmt.Errorf("audit anchor: %w", err)
		}
	}
	rec.MacKind = macKindOf(e.auditKey)
	rec.Mac = anchorMAC(e.auditKey, rec)
	line, err := json.Marshal(rec)
	if err != nil {
		return rec, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return rec, err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return rec, err
	}
	// fsync：锚定的价值在于「断电也不丢」，只写进页缓存等于没锚。
	if err := f.Sync(); err != nil {
		return rec, err
	}
	// 锚定文件已落盘，再把指针写进库：顺序反过来会出现「库里说有第 N 条、文件里没有」。
	ptr, _ := json.Marshal(anchorPtr{N: rec.N, Mac: rec.Mac})
	if _, err := e.db.Put(anchorPtrKey, ptr); err != nil {
		return rec, fmt.Errorf("audit anchor: record written but pointer update failed: %w", err)
	}
	e.anchor.last, e.anchor.lastN = rec.Mac, rec.N
	return rec, nil
}

// readAnchorTail 读锚定文件的最后一行（重启后接着写，保持 prev 连续）。
func readAnchorTail(path string) (last string, n int, err error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", 0, nil
		}
		return "", 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec AnchorRecord
		if json.Unmarshal(line, &rec) != nil {
			// 半行（断电写在中间）：忽略它，下一条会重新接上。
			continue
		}
		last = rec.Mac
		n++
	}
	return last, n, sc.Err()
}

// AuditAnchorReport 是一次「锚定校验」的结果。
type AuditAnchorReport struct {
	OK         bool   `json:"ok"`
	Anchors    int    `json:"anchors"`            // 读到的锚定条数
	Checked    int    `json:"checked"`            // 最近一条锚定覆盖的记录条数
	AnchorTail string `json:"anchor_tail"`        // 锚定里的链尾
	NowTail    string `json:"now_tail"`           // 当前链在同等条数处的链尾
	BadLine    int    `json:"bad_line,omitempty"` // 锚定文件里第一条自校验失败的行号（1 起）
	// Unverifiable 是用当前密钥算不出 mac 的锚定行数：不算「被改」，但也无法确认。
	Unverifiable int `json:"unverifiable"`
	// Pending 是「文件里已有、库里指针还没跟上」的锚定条数：崩溃窗口的正常产物，不是篡改。
	Pending int    `json:"pending_anchors,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// TSA 是第三方时间戳的校验情况：Checked 为通过条数，Missing 为「锚定说有时间戳、
	// 但 .tsa 里找不到或验不过」的条数（>0 即 ok=false）。
	TSA struct {
		Enabled bool `json:"enabled"`
		Checked int  `json:"checked"`
		Missing int  `json:"missing"`
		// Orphans 是 .tsa 里没被任何锚定行引用的 token 数（token 先写、锚定行没写成），不是篡改证据。
		Orphans    int    `json:"orphans"`
		ChainFails int    `json:"chain_fails"`
		ChainError string `json:"chain_error,omitempty"`
		ChainOK    bool   `json:"chain_ok"`
		GenTime    uint64 `json:"gen_time,omitempty"`
		Signer     string `json:"signer,omitempty"`
	} `json:"tsa"`
}

// VerifyAnchor 用锚定文件校验当前链：先把锚定文件自己的 mac 链验一遍
// （否则改锚定文件这一招就没有成本），再把审计链重算到锚定条数与 tail 对比。
// 这一步能抓到 verify 抓不到的攻击——「整条链重算 + 丢掉锚定之前的部分」。
func (e *Engine) VerifyAnchor() (AuditAnchorReport, error) {
	var rep AuditAnchorReport
	e.auditMu.Lock()
	path := e.anchorPath
	e.auditMu.Unlock()
	if path == "" {
		return rep, fmt.Errorf("%w: audit anchor is not configured (-audit-anchor)", ErrInvalid)
	}
	recs, err := readAnchors(path)
	if err != nil {
		return rep, err
	}
	rep.Anchors = len(recs)

	// 库里的指针（(N, mac)）是「最后一条已提交的锚定」。它比文件落后是正常的：
	// 先追加文件、再写指针，中间崩溃就会出现「文件多一行、指针没动」。反过来
	// （文件比指针少、或指针位置那一行的 mac 变了）才是删行/替换。
	var ptr anchorPtr
	ptrOK := false
	if raw, err := e.db.Get(anchorPtrKey); err == nil && len(raw) > 0 {
		if json.Unmarshal(raw, &ptr) == nil && ptr.N > 0 && ptr.Mac != "" {
			ptrOK = true
		}
	}
	if len(recs) == 0 {
		if ptrOK {
			rep.Reason = fmt.Sprintf("锚定文件是空的，但库里记录已写到第 %d 条：锚定文件被清空或整体替换了", ptr.N)
			return rep, nil
		}
		return rep, fmt.Errorf("%w: no anchor records yet", ErrInvalid)
	}

	// 1) 锚定文件自身的链：改一行（或删中间一行）必须被指出来。
	prevMac := ""
	for i, r := range recs {
		if i > 0 && r.Prev != prevMac {
			rep.BadLine = i + 1
			rep.Reason = fmt.Sprintf("锚定文件第 %d 行的 prev 与上一行 mac 不匹配：锚定被改动或被删行", i+1)
			return rep, nil
		}
		if i > 0 && r.N != 0 && recs[i-1].N != 0 && r.N != recs[i-1].N+1 {
			rep.BadLine = i + 1
			rep.Reason = fmt.Sprintf("锚定文件第 %d 行的序号是 %d，上一行是 %d：中间有锚定行被删", i+1, r.N, recs[i-1].N)
			return rep, nil
		}
		ok, verifiable := anchorMacOK(e.auditKey, r)
		if !ok {
			if !verifiable {
				rep.Unverifiable++
			} else {
				rep.BadLine = i + 1
				rep.Reason = fmt.Sprintf("锚定文件第 %d 行的 mac 不匹配：锚定被改动", i+1)
				return rep, nil
			}
		}
		prevMac = r.Mac
	}
	if rep.Unverifiable > 0 {
		rep.Reason = fmt.Sprintf("有 %d 条锚定用当前密钥算不出 mac（不是被改，也无法确认）：换回当时配置的 -audit-key-file 再校验", rep.Unverifiable)
		return rep, nil
	}

	// 1b) 尾部锚定行被整段删掉时，文件自己仍然自洽（首尾都对），只能和库里的指针比：
	// 指针指向的那一条必须还在、且 mac 一致；文件比指针多出来的行是「指针没写成」的残留，不算删。
	if ptrOK {
		found := -1
		maxN := 0
		for i, r := range recs {
			if r.N == ptr.N {
				found = i
			}
			if r.N > maxN {
				maxN = r.N
			}
		}
		switch {
		case found >= 0 && recs[found].Mac != ptr.Mac:
			rep.Reason = fmt.Sprintf("锚定文件第 %d 条的 mac 与库里指针不一致：这一条锚定被替换了", ptr.N)
			return rep, nil
		case maxN < ptr.N:
			rep.Reason = fmt.Sprintf("锚定文件最大序号是 %d，库里记录已写到第 %d 条：尾部的锚定行被删了", maxN, ptr.N)
			return rep, nil
		case found < 0:
			rep.Reason = fmt.Sprintf("库里指针指向第 %d 条，锚定文件里找不到这一条（序号被改过）", ptr.N)
			return rep, nil
		}
		if maxN > ptr.N {
			rep.Pending = maxN - ptr.N
		}
	}

	// 2) 第三方时间戳：每条带 tsa_hash 的锚定都要能在 .tsa 里找到对应 token，
	// 且 token 的 messageImprint 必须等于这条锚定的 SHA-256（token 被换、锚定被改都会对不上）。
	if err := e.verifyAnchorsTSA(recs, tsaPathFor(path), &rep); err != nil {
		return rep, err
	}
	if rep.TSA.Missing > 0 {
		rep.Reason = fmt.Sprintf("有 %d 条锚定的第三方时间戳缺失或校验失败：.tsa 文件被删、被替换，或锚定行被改", rep.TSA.Missing)
		return rep, nil
	}
	if rep.TSA.ChainFails > 0 {
		rep.Reason = fmt.Sprintf("有 %d 条时间戳的证书链不通过（签名本身有效）：%s", rep.TSA.ChainFails, rep.TSA.ChainError)
		return rep, nil
	}

	// 3) 审计链重算到锚定条数。
	last := recs[len(recs)-1]
	rep.Checked = last.Checked
	rep.AnchorTail = last.Tail

	kv, err := e.db.NewSnapshot().Scan(auditPrefix, prefixEnd(auditPrefix), 0)
	if err != nil {
		return rep, err
	}
	if last.Checked > len(kv) {
		rep.Reason = fmt.Sprintf("锚定记录了 %d 条，当前链只有 %d 条：尾部的审计被删了", last.Checked, len(kv))
		return rep, nil
	}
	prev := ""
	for i := 0; i < last.Checked; i++ {
		var en AuditEntry
		if json.Unmarshal(kv[i].Value, &en) != nil {
			rep.Reason = "记录无法解析"
			return rep, nil
		}
		if en.Mac != "" {
			prev = en.Mac
		}
	}
	rep.NowTail = prev
	if prev != last.Tail {
		rep.Reason = "链重算到锚定条数时 tail 与锚定不一致：审计链被重写过（verify 会看不出来）"
		return rep, nil
	}
	rep.OK = true
	return rep, nil
}

// verifyAnchorsTSA 校验锚定行与 .tsa 文件里时间戳的对应关系。
func (e *Engine) verifyAnchorsTSA(recs []AnchorRecord, tsPath string, rep *AuditAnchorReport) error {
	e.auditMu.Lock()
	enabled := e.tsaURL != ""
	roots := e.tsaRoots
	e.auditMu.Unlock()
	tokens, err := readTSLines(tsPath)
	if err != nil {
		return err
	}
	byHash := make(map[string]tsLine, len(tokens))
	for _, ln := range tokens {
		byHash[ln.Hash] = ln
	}
	rep.TSA.Enabled = enabled
	withTSA := 0
	for _, r := range recs {
		if r.TsaHash != "" {
			withTSA++
		}
	}
	// .tsa 是 append-only，顺序是「先写 token、再写锚定行」：多出来的 token 是那条锚定行
	// 没写成（崩溃窗口）留下的孤儿，不是删行的证据——尾部删行由 1b 的指针比对负责。
	referenced := make(map[string]bool, withTSA)
	for _, r := range recs {
		if r.TsaHash != "" {
			referenced[r.TsaHash] = true
		}
	}
	for _, ln := range tokens {
		if !referenced[ln.Hash] {
			rep.TSA.Orphans++
		}
	}
	for _, r := range recs {
		if r.TsaHash == "" {
			// 旧锚定（启用前写下的）没有时间戳：不算失败，但也不计入 checked。
			continue
		}
		ln, ok := byHash[r.TsaHash]
		if !ok {
			rep.TSA.Missing++
			continue
		}
		token, err := base64.StdEncoding.DecodeString(ln.Token)
		if err != nil {
			rep.TSA.Missing++
			continue
		}
		imprint := sha256.Sum256(anchorCore(r))
		res, err := ParseTSAToken(token, imprint[:], roots)
		if err != nil {
			rep.TSA.Missing++
			continue
		}
		if res.ChainErr != "" {
			// 签名自洽但链不通过：与「token 缺失」分开报，否则排查时不知道是该换 CA 还是补文件。
			rep.TSA.ChainFails++
			rep.TSA.ChainError = res.ChainErr
		}
		rep.TSA.Checked++
		rep.TSA.ChainOK = rep.TSA.ChainOK || res.ChainOK
		if res.GenTime.Unix() > int64(rep.TSA.GenTime) {
			rep.TSA.GenTime = uint64(res.GenTime.Unix())
		}
		if rep.TSA.Signer == "" {
			rep.TSA.Signer = res.Signer
		}
	}
	return nil
}

// readAnchors 读全部锚定行；半行（断电写在中间）跳过，坏 JSON 也算坏行交给上层判断。
func readAnchors(path string) ([]AnchorRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []AnchorRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec AnchorRecord
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		out = append(out, rec)
	}
	return out, sc.Err()
}

// StartAuditAnchor 每 interval 锚定一次，直到 stop 关闭。
// 链路没有变化（条数与 tail 都没动）时跳过写入：空闲进程不该每小时长出一个文件。
func (e *Engine) StartAuditAnchor(interval time.Duration) {
	if interval <= 0 {
		return
	}
	e.auditMu.Lock()
	path := e.anchorPath
	e.auditMu.Unlock()
	if path == "" {
		return
	}
	e.anchorWG.Add(1)
	go func() {
		defer e.anchorWG.Done()
		t := time.NewTicker(interval)
		defer t.Stop()
		lastChecked, lastTail := -1, ""
		for {
			select {
			case <-e.stopCh:
				return
			case <-t.C:
				rep, err := e.VerifyAudit()
				if err != nil || !rep.OK {
					continue
				}
				if rep.Checked == lastChecked && rep.Tail == lastTail {
					continue
				}
				if _, err := e.AnchorAudit(); err != nil {
					// 锚定失败要留痕：静默失败会让「有锚定」变成一句空话。
					fmt.Fprintf(os.Stderr, "audit anchor failed: %v\n", err)
					continue
				}
				lastChecked, lastTail = rep.Checked, rep.Tail
			}
		}
	}()
}
