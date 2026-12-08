package engine

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// ---- 测试用的 TSA：自己造一个真实签名的 token，不 mock 校验逻辑 ----

type fakeTSA struct {
	priv   *rsa.PrivateKey
	cert   *x509.Certificate
	der    []byte
	gen    time.Time
	secret []byte // 服务器私钥签的；测试里用来验证「换签名就被发现」
}

func newFakeTSA(t *testing.T) *fakeTSA {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(42),
		Subject:               pkix.Name{CommonName: "Test TSA"},
		NotBefore:             time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeTSA{priv: priv, cert: cert, der: der, gen: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

// token 按 RFC 3161 构造 TimeStampToken，imprint 由调用方给（模拟「TSA 签了这个 imprint」）。
func (f *fakeTSA) token(t *testing.T, imprint []byte) []byte {
	t.Helper()
	sha256Alg := derSeq(derWrap(0x06, mustOID(oidSHA256)))
	mi := derSeq(sha256Alg, derOctet(imprint))
	gt := derWrap(0x18, []byte(f.gen.Format("20060102150405Z")))
	tstInfo := derSeq(
		derInteger(big.NewInt(1)),
		derWrap(0x06, mustOID("1.2.3.4.1")),
		mi,
		derInteger(big.NewInt(7)),
		gt,
	)

	// eContent = OCTET STRING(tstInfo)，encapContentInfo 里是 [0] EXPLICIT OCTET STRING
	eContent := derOctet(tstInfo)
	eci := derSeq(derWrap(0x06, mustOID(oidTSTInfo)), derWrap(0xa0, eContent))

	// signedAttrs：contentType + messageDigest（PKCS#9），参与签名的是 SET 编码
	sum := sha256.Sum256(tstInfo)
	attrType := derSeq(derWrap(0x06, mustOID("1.2.840.113549.1.9.3")), derSet(derWrap(0x06, mustOID(oidTSTInfo))))
	attrDigest := derSeq(derWrap(0x06, mustOID("1.2.840.113549.1.9.4")), derSet(derOctet(sum[:])))
	attrsSet := derSet(attrType, attrDigest)

	h := sha256.Sum256(attrsSet)
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.priv, crypto.SHA256, h[:])
	if err != nil {
		t.Fatal(err)
	}
	// SignerInfo 里的 signedAttrs 是 [0] IMPLICIT：同样的内容，tag 换成 0xa0
	_, attrsBody, err := derContent(attrsSet)
	if err != nil {
		t.Fatal(err)
	}
	attrsImplicit := derWrap(0xa0, attrsBody)

	sid := derSeq(f.cert.RawIssuer, derInteger(f.cert.SerialNumber))
	signerInfo := derSeq(
		derInteger(big.NewInt(1)),
		sid,
		derSeq(derWrap(0x06, mustOID(oidSHA256))),
		attrsImplicit,
		derSeq(derWrap(0x06, mustOID(oidSHA256WithRSA))),
		derOctet(sig),
	)
	certs := derWrap(0xa0, f.der)
	signedData := derSeq(
		derInteger(big.NewInt(1)),
		derSet(derSeq(derWrap(0x06, mustOID(oidSHA256)))),
		eci,
		certs,
		derSet(signerInfo),
	)
	token := derSeq(derWrap(0x06, mustOID(oidSignedData)), derWrap(0xa0, signedData))
	return token
}

// serve 起一个最小的 TSA HTTP 服务：读 imprint，回真实签名的 token。
func (f *fakeTSA) serve(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != "application/timestamp-query" {
			http.Error(w, "bad content type", http.StatusBadRequest)
			return
		}
		body := make([]byte, 1<<16)
		n, _ := r.Body.Read(body)
		_, seq, _, err := derTLV(body[:n])
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		kids, err := derChildren(seq)
		if err != nil || len(kids) < 2 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_, mi, err := derContent(kids[1])
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		miKids, err := derChildren(mi)
		if err != nil || len(miKids) < 2 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_, hv, err := derContent(miKids[1])
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := f.token(t, hv)
		resp := derSeq(derSeq(derInteger(big.NewInt(0))), token)
		w.Header().Set("Content-Type", "application/timestamp-reply")
		w.Write(resp)
	}))
}

func TestParseTSAToken(t *testing.T) {
	f := newFakeTSA(t)
	imprint := sha256.Sum256([]byte("anchor"))
	token := f.token(t, imprint[:])

	res, err := ParseTSAToken(token, imprint[:], nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !res.ImprintOK || !res.SignedOK {
		t.Fatalf("result = %+v", res)
	}
	if !res.GenTime.Equal(f.gen) {
		t.Fatalf("genTime = %v, want %v", res.GenTime, f.gen)
	}
	if res.Signer == "" || res.Serial != "7" || res.Policy != "1.2.3.4.1" {
		t.Fatalf("metadata = %+v", res)
	}
	if res.ChainOK {
		t.Fatal("ChainOK must stay false when no roots are given")
	}

	// 换一个 imprint：token 不是给这条锚定签的
	other := sha256.Sum256([]byte("another anchor"))
	if _, err := ParseTSAToken(token, other[:], nil); err == nil {
		t.Fatal("imprint mismatch must be reported")
	}

	// 篡改签名
	bad := append([]byte(nil), token...)
	bad[len(bad)-1] ^= 0xff
	if _, err := ParseTSAToken(bad, imprint[:], nil); err == nil {
		t.Fatal("tampered signature must be rejected")
	}
}

// TestAuditAnchorTSA 走完整链路：锚定 → 请求 TSA → 写 .tsa → 校验。
func TestAuditAnchorTSA(t *testing.T) {
	f := newFakeTSA(t)
	srv := f.serve(t)
	defer srv.Close()

	dir := t.TempDir()
	anchorPath := filepath.Join(t.TempDir(), "audit.anchor")
	e, err := Open(Options{Dir: dir, AuditKey: []byte("0123456789abcdef0123456789abcdef")})
	if err != nil {
		t.Fatal(err)
	}
	defer e.db.Close()
	e.SetAuditAnchor(anchorPath)
	e.SetAuditTSA(srv.URL, nil, 5*time.Second)

	for i := 0; i < 3; i++ {
		if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "login.ok", Result: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := e.AnchorAudit()
	if err != nil {
		t.Fatalf("anchor: %v", err)
	}
	if rec.TsaHash == "" || rec.TsaTime != uint64(f.gen.Unix()) {
		t.Fatalf("anchor without timestamp: %+v", rec)
	}
	if _, err := os.Stat(tsaPathFor(anchorPath)); err != nil {
		t.Fatalf(".tsa file missing: %v", err)
	}

	rep, err := e.VerifyAnchor()
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK {
		t.Fatalf("verify: %+v", rep)
	}
	if !rep.TSA.Enabled || rep.TSA.Checked != 1 || rep.TSA.Missing != 0 {
		t.Fatalf("tsa report = %+v", rep.TSA)
	}

	// 攻击一：删掉 .tsa（抹掉第三方证据）
	if err := os.Remove(tsaPathFor(anchorPath)); err != nil {
		t.Fatal(err)
	}
	rep, err = e.VerifyAnchor()
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || rep.TSA.Missing != 1 {
		t.Fatalf("deleted timestamp must fail verification: %+v", rep)
	}

	// 攻击二：改锚定行里的 tsa_time —— HMAC 覆盖了时间戳字段，改了就露。
	// 用改后的行重算验证：mac 对不上（不是「时间戳缺失」，而是「这行被改过」）。
	raw, err := os.ReadFile(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	var line AnchorRecord
	if err := json.Unmarshal(bytes.TrimSpace(raw), &line); err != nil {
		t.Fatal(err)
	}
	before := line.Mac
	line.TsaTime++
	ok, verifiable := anchorMacOK([]byte("0123456789abcdef0123456789abcdef"), line)
	if ok || !verifiable {
		t.Fatalf("changed tsa_time must break the anchor mac (ok=%v verifiable=%v, before=%s)", ok, verifiable, before)
	}
}

// TestAnchorTSAUnreachable 明确报错：启用时间戳后 TSA 打不通，锚定必须失败，
// 而不是「悄悄写成一条没有时间戳的锚定」。
func TestAnchorTSAUnreachable(t *testing.T) {
	dir := t.TempDir()
	anchorPath := filepath.Join(t.TempDir(), "audit.anchor")
	e, err := Open(Options{Dir: dir, AuditKey: []byte("0123456789abcdef0123456789abcdef")})
	if err != nil {
		t.Fatal(err)
	}
	defer e.db.Close()
	e.SetAuditAnchor(anchorPath)
	e.SetAuditTSA("http://127.0.0.1:1/tsr", nil, 500*time.Millisecond)
	if err := e.Audit(AuditEntry{Actor: "user:admin", Action: "x", Result: "ok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AnchorAudit(); err == nil {
		t.Fatal("anchor must fail when the TSA is unreachable")
	}
	if _, err := os.Stat(anchorPath); err == nil {
		t.Fatal("no anchor line may be written when the timestamp failed")
	}
}

// TestLoadTSARoots 读 PEM CA。
func TestLoadTSARoots(t *testing.T) {
	f := newFakeTSA(t)
	path := filepath.Join(t.TempDir(), "tsa.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.der}), 0o600); err != nil {
		t.Fatal(err)
	}
	pool, err := LoadTSARoots(path)
	if err != nil {
		t.Fatal(err)
	}
	imprint := sha256.Sum256([]byte("x"))
	res, err := ParseTSAToken(f.token(t, imprint[:]), imprint[:], pool)
	if err != nil {
		t.Fatalf("chain verify: %v", err)
	}
	if !res.ChainOK {
		t.Fatalf("chain should verify against the self-signed cert: %+v", res)
	}
}
