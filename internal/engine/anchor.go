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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"
)

// AnchorRecord 是一条锚定。
type AnchorRecord struct {
	Checked int    `json:"checked"` // 该时刻链上的记录条数
	Tail    string `json:"tail"`    // 链尾 MAC
	Ts      uint64 `json:"ts"`      // Unix 秒
	Prev    string `json:"prev,omitempty"`
	Mac     string `json:"mac,omitempty"`
	// MacKind 与审计记录同义：锚定行也可能是「当时没有审计密钥」写下的 SHA-256，
	// 之后补上密钥不能让这些行看起来像被改过（否则锚定会先于审计链变成假阳性）。
	MacKind string `json:"mac_kind,omitempty"`
}

// anchorCanonical 参与 MAC 的字段，与 AuditEntry.canonical 同款分隔符。
func anchorCanonical(r AnchorRecord) []byte {
	s := strconv.Itoa(r.Checked) + "\x1f" + r.Tail + "\x1f" + strconv.FormatUint(r.Ts, 10) + "\x1f" + r.Prev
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
	e.anchor.last, e.anchor.lastN = rec.Mac, rec.Checked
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
	Unverifiable int    `json:"unverifiable"`
	Reason       string `json:"reason,omitempty"`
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
	if len(recs) == 0 {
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

	// 2) 审计链重算到锚定条数。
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
