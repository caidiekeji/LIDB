package engine

// RFC 3161 时间戳（第三方时间锚）。
//
// 锚定文件本身是 append-only + HMAC 链，但它和库在同一台机器、同一把密钥下：
// 拿到 root 的人可以连锚定文件一起重写。第三方时间戳把「这一条锚定在某个时刻
// 已经存在」交给一个不在你机房里的人签字——重写锚定就没法同时伪造他的签名。
//
// 实现只用标准库：DER 编解码自己写（要的字段很少），RSA PKCS#1 v1.5 与 ECDSA
// 验签走 crypto/*。不引入 CMS 库的理由很实际：这条链路只在「写一条锚定」时用，
// 依赖一个只在发布时校验的东西，出问题时的排查成本远高于自己维护 300 行 DER。
//
// 校验分两层，结果分开报，不合并成一个 ok：
//   - imprint：token 里的 messageImprint 必须等于本条锚定的 SHA-256。
//     这一层证明「这个 token 是给这条锚定签的」，改一个字节就对不上；
//   - signature：token 的 CMS 签名必须能被 TSA 证书验过（RSA / ECDSA + SHA-256/384/512）。
//     给了 -audit-tsa-ca 才会做信任链校验；只给证书时验签通过也明确标「未做信任链」——
//     不把「签名自洽」说成「身份可信」。

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"hash"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"
)

// ---- 极简 DER ----

// derTLV 读一个 TLV，返回 tag 字节、内容与剩余字节。
func derTLV(b []byte) (tag byte, content, rest []byte, err error) {
	if len(b) < 2 {
		return 0, nil, nil, fmt.Errorf("der: truncated")
	}
	tag = b[0]
	l := int(b[1])
	off := 2
	if l&0x80 != 0 {
		n := l & 0x7f
		if n == 0 || n > 4 || len(b) < 2+n {
			return 0, nil, nil, fmt.Errorf("der: bad length")
		}
		l = 0
		for i := 0; i < n; i++ {
			l = l<<8 | int(b[2+i])
		}
		off = 2 + n
	}
	if l < 0 || len(b) < off+l {
		return 0, nil, nil, fmt.Errorf("der: length exceeds buffer")
	}
	return tag, b[off : off+l], b[off+l:], nil
}

// derChildren 把 SEQUENCE/SET 的内容拆成子项。
func derChildren(b []byte) ([][]byte, error) {
	var out [][]byte
	for len(b) > 0 {
		var (
			tag     byte
			content []byte
			err     error
		)
		start := b
		_, content, b, err = derTLV(b)
		if err != nil {
			return nil, err
		}
		// 保留完整 TLV（含头），签名校验要原始编码
		used := len(start) - len(b)
		out = append(out, start[:used])
		_ = tag
		_ = content
	}
	return out, nil
}

// derContent 取一个 TLV 的内容部分。
func derContent(tlv []byte) (byte, []byte, error) {
	tag, content, _, err := derTLV(tlv)
	return tag, content, err
}

// derInt 把 INTEGER 内容转成 big.Int。
func derInt(content []byte) *big.Int {
	return new(big.Int).SetBytes(content)
}

// derOIDEqual 比较 OID 的 DER 内容（不含 tag/length）。
func derOIDEqual(content []byte, oid string) bool {
	enc, err := marshalOID(oid)
	if err != nil {
		return false
	}
	return bytes.Equal(content, enc)
}

// marshalOID 把点分 OID 编码成 DER 内容（不含 tag/length）。
func marshalOID(s string) ([]byte, error) {
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return nil, fmt.Errorf("der: bad oid %q", s)
	}
	nums := make([]int, len(parts))
	for i, p := range parts {
		n := 0
		if p == "" {
			return nil, fmt.Errorf("der: bad oid %q", s)
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return nil, fmt.Errorf("der: bad oid %q", s)
			}
			n = n*10 + int(c-'0')
			if n > 1<<28 {
				return nil, fmt.Errorf("der: oid arc too large")
			}
		}
		nums[i] = n
	}
	first := nums[0]*40 + nums[1]
	out := encodeOIDArc(nil, first)
	for _, n := range nums[2:] {
		out = encodeOIDArc(out, n)
	}
	return out, nil
}

func encodeOIDArc(b []byte, v int) []byte {
	if v < 0x80 {
		return append(b, byte(v))
	}
	var tmp []byte
	for v > 0 {
		tmp = append([]byte{byte(v & 0x7f)}, tmp...)
		v >>= 7
	}
	for i := 0; i < len(tmp)-1; i++ {
		tmp[i] |= 0x80
	}
	return append(b, tmp...)
}

// derSeq 编码一个 SEQUENCE。
func derSeq(parts ...[]byte) []byte {
	var body []byte
	for _, p := range parts {
		body = append(body, p...)
	}
	return derWrap(0x30, body)
}

// derSet 编码一个 SET。
func derSet(parts ...[]byte) []byte {
	var body []byte
	for _, p := range parts {
		body = append(body, p...)
	}
	return derWrap(0x31, body)
}

func derWrap(tag byte, body []byte) []byte {
	out := []byte{tag}
	l := len(body)
	switch {
	case l < 0x80:
		out = append(out, byte(l))
	case l < 0x100:
		out = append(out, 0x81, byte(l))
	case l < 0x10000:
		out = append(out, 0x82, byte(l>>8), byte(l))
	default:
		out = append(out, 0x83, byte(l>>16), byte(l>>8), byte(l))
	}
	return append(out, body...)
}

func derInteger(v *big.Int) []byte {
	b := v.Bytes()
	if len(b) == 0 {
		b = []byte{0}
	}
	if b[0]&0x80 != 0 {
		b = append([]byte{0}, b...)
	}
	return derWrap(0x02, b)
}

func derOctet(b []byte) []byte { return derWrap(0x04, b) }

func derBool(v bool) []byte {
	if v {
		return []byte{0x01, 0x01, 0xff}
	}
	return []byte{0x01, 0x01, 0x00}
}

// ---- 时间戳请求 ----

const (
	oidSHA256          = "2.16.840.1.101.3.4.2.1"
	oidSHA384          = "2.16.840.1.101.3.4.2.2"
	oidSHA512          = "2.16.840.1.101.3.4.2.3"
	oidSHA1            = "1.3.14.3.2.26"
	oidSignedData      = "1.2.840.113549.1.7.2"
	oidTSTInfo         = "1.2.840.113549.1.9.16.1.4"
	oidRSAEncrypt      = "1.2.840.113549.1.1.1"
	oidSHA256WithRSA   = "1.2.840.113549.1.1.11"
	oidSHA384WithRSA   = "1.2.840.113549.1.1.12"
	oidSHA512WithRSA   = "1.2.840.113549.1.1.13"
	oidSHA1WithRSA     = "1.2.840.113549.1.1.5"
	oidECPublicKey     = "1.2.840.10045.2.1"
	oidECDSAWithSHA256 = "1.2.840.10045.4.3.2"
	oidECDSAWithSHA384 = "1.2.840.10045.4.3.3"
	oidECDSAWithSHA512 = "1.2.840.10045.4.3.4"
)

// buildTSRequest 构造 RFC 3161 的 TimeStampReq。
func buildTSRequest(imprint []byte, nonce *big.Int, certReq bool) []byte {
	alg := derSeq(derWrap(0x06, mustOID(oidSHA256))) // AlgorithmIdentifier: sha256 无参数
	mi := derSeq(alg, derOctet(imprint))
	parts := [][]byte{derInteger(big.NewInt(1)), mi}
	if nonce != nil {
		parts = append(parts, derInteger(nonce))
	}
	if certReq {
		parts = append(parts, derBool(true))
	}
	return derSeq(parts...)
}

func mustOID(s string) []byte {
	b, err := marshalOID(s)
	if err != nil {
		panic(err)
	}
	return b
}

// tsaRequest 向 TSA 请求时间戳，返回 TimeStampToken（DER）。
// 失败就报错：调用方（AnchorAudit）启用了 -audit-tsa 就必须拿到时间戳，
// 静默降级会让「有第三方锚定」变成一句假话。
func tsaRequest(ctx context.Context, url string, reqDER []byte, timeout time.Duration) ([]byte, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	c := &http.Client{Timeout: timeout}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(reqDER))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/timestamp-query")
	httpReq.Header.Set("Accept", "application/timestamp-reply")
	resp, err := c.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("tsa: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("tsa: read reply: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tsa: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return parseTSResponse(body)
}

// parseTSResponse 从 TimeStampResp 里取出 token，并检查 PKIStatus。
func parseTSResponse(b []byte) ([]byte, error) {
	_, seq, _, err := derTLV(b)
	if err != nil {
		return nil, fmt.Errorf("tsa: bad reply: %w", err)
	}
	children, err := derChildren(seq)
	if err != nil {
		return nil, fmt.Errorf("tsa: bad reply: %w", err)
	}
	if len(children) < 1 {
		return nil, fmt.Errorf("tsa: empty reply")
	}
	_, statusInfo, err := derContent(children[0])
	if err != nil {
		return nil, fmt.Errorf("tsa: bad status: %w", err)
	}
	statusKids, err := derChildren(statusInfo)
	if err != nil || len(statusKids) == 0 {
		return nil, fmt.Errorf("tsa: bad status")
	}
	_, stContent, err := derContent(statusKids[0])
	if err != nil {
		return nil, fmt.Errorf("tsa: bad status")
	}
	status := derInt(stContent)
	switch status.Int64() {
	case 0, 1: // granted / grantedWithMods
	case 2:
		return nil, fmt.Errorf("tsa: request rejected (rejection)")
	case 3:
		return nil, fmt.Errorf("tsa: request rejected (waiting)")
	case 4:
		return nil, fmt.Errorf("tsa: request rejected (revocationWarning)")
	case 5:
		return nil, fmt.Errorf("tsa: request rejected (revocationNotification)")
	default:
		return nil, fmt.Errorf("tsa: request rejected (status %d)", status.Int64())
	}
	if len(children) < 2 {
		return nil, fmt.Errorf("tsa: reply has no timeStampToken")
	}
	return children[1], nil
}

// ---- 时间戳校验 ----

// TSAResult 是一次 token 校验的结果。
type TSAResult struct {
	GenTime   time.Time // token 里的 genTime
	ImprintOK bool      // messageImprint 与预期一致
	SignedOK  bool      // CMS 签名验证通过
	ChainOK   bool      // 证书链校验通过（需要 -audit-tsa-ca）
	ChainErr  string    // 链校验失败的原文（签名本身没问题，是信任链的问题）
	Signer    string    // 签名者证书的 Subject
	Policy    string    // TSA 策略 OID（点分）
	Serial    string    // token 序列号
}

// ParseTSAToken 校验一个 TimeStampToken：imprint 必须等于 want，
// CMS 签名必须能用 token 自带的证书验过（RSA / ECDSA）。
// roots 非空时再做一次链式验签；为空时 ChainOK 恒 false（不假装验过）。
func ParseTSAToken(tokenDER, wantImprint []byte, roots *x509.CertPool) (TSAResult, error) {
	var res TSAResult
	_, ci, _, err := derTLV(tokenDER)
	if err != nil {
		return res, fmt.Errorf("tsa: bad token: %w", err)
	}
	ciKids, err := derChildren(ci)
	if err != nil || len(ciKids) < 2 {
		return res, fmt.Errorf("tsa: bad token structure")
	}
	_, ctOID, err := derContent(ciKids[0])
	if err != nil || !derOIDEqual(ctOID, oidSignedData) {
		return res, fmt.Errorf("tsa: token is not CMS SignedData")
	}
	// content 是 [0] EXPLICIT SignedData
	_, explicit, err := derContent(ciKids[1])
	if err != nil {
		return res, fmt.Errorf("tsa: bad SignedData wrapper")
	}
	_, sd, _, err := derTLV(explicit)
	if err != nil {
		return res, fmt.Errorf("tsa: bad SignedData")
	}
	sdKids, err := derChildren(sd)
	if err != nil || len(sdKids) < 4 {
		return res, fmt.Errorf("tsa: bad SignedData fields")
	}
	// 0 version, 1 digestAlgorithms, 2 encapContentInfo, [3 certificates], [4 crls], signerInfos
	_, eci, err := derContent(sdKids[2])
	if err != nil {
		return res, fmt.Errorf("tsa: bad encapContentInfo")
	}
	eciKids, err := derChildren(eci)
	if err != nil || len(eciKids) < 2 {
		return res, fmt.Errorf("tsa: bad encapContentInfo")
	}
	_, etype, err := derContent(eciKids[0])
	if err != nil || !derOIDEqual(etype, oidTSTInfo) {
		return res, fmt.Errorf("tsa: token content is not TSTInfo")
	}
	_, octets, err := derContent(eciKids[1])
	if err != nil {
		return res, fmt.Errorf("tsa: bad eContent")
	}
	_, tst, _, err := derTLV(octets) // eContent 里是一个 OCTET STRING
	if err != nil {
		return res, fmt.Errorf("tsa: bad tstInfo")
	}
	if err := parseTSTInfo(tst, wantImprint, &res); err != nil {
		return res, err
	}

	// 证书与 SignerInfo
	var certs []*x509.Certificate
	var signerInfo []byte
	for _, k := range sdKids[3:] {
		tag, content, err := derContent(k)
		if err != nil {
			continue
		}
		switch tag {
		case 0xa0: // certificates [0] IMPLICIT
			kids, err := derChildren(content)
			if err != nil {
				continue
			}
			for _, c := range kids {
				raw := c
				// 证书是 SEQUENCE，直接用原始 TLV 解析
				if cert, err := x509.ParseCertificate(raw); err == nil {
					certs = append(certs, cert)
				}
			}
		case 0xa1: // crls
		case 0x31: // signerInfos SET
			kids, err := derChildren(content)
			if err == nil && len(kids) > 0 {
				signerInfo = kids[0]
			}
		}
	}
	if signerInfo == nil {
		return res, fmt.Errorf("tsa: token has no SignerInfo")
	}
	if len(certs) == 0 {
		return res, fmt.Errorf("tsa: token has no certificate (TSA must be asked with certReq)")
	}
	signer, err := verifyCMS(signerInfo, certs)
	if err != nil {
		return res, err
	}
	res.Signer = signer.Subject.String()
	res.SignedOK = true
	if roots != nil {
		// 中间证书必须一起交给 Verify：TSA 的 token 一般只带叶证书 + 中间证书，
		// 根在系统库里。不传 Intermediates 就会报「signed by unknown authority」，
		// 那是我们自己的错，不是 TSA 的问题。
		inter := x509.NewCertPool()
		for _, c := range certs {
			if !c.Equal(signer) && !bytes.Equal(c.Raw, signer.Raw) && c.IsCA {
				inter.AddCert(c)
			}
		}
		// KeyUsages 必须显式给 TimeStamping：默认要求 ServerAuth，TSA 证书没有它，
		// 会得到「incompatible key usage」——那看起来像证书有问题，其实是校验姿势不对。
		if _, err := signer.Verify(x509.VerifyOptions{
			Roots: roots, Intermediates: inter, CurrentTime: res.GenTime,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
		}); err != nil {
			res.ChainErr = err.Error()
		} else {
			res.ChainOK = true
		}
	}
	return res, nil
}

// parseTSTInfo 解析 TSTInfo 并校验 messageImprint。
func parseTSTInfo(tst, want []byte, res *TSAResult) error {
	_, body, err := derContent(tst)
	if err != nil {
		return fmt.Errorf("tsa: bad tstInfo")
	}
	kids, err := derChildren(body)
	if err != nil || len(kids) < 5 {
		return fmt.Errorf("tsa: bad tstInfo fields")
	}
	// 0 version, 1 policy, 2 messageImprint, 3 serialNumber, 4 genTime
	_, pol, err := derContent(kids[1])
	if err == nil {
		res.Policy = decodeOID(pol)
	}
	_, sn, err := derContent(kids[3])
	if err == nil {
		res.Serial = derInt(sn).String()
	}
	_, gt, err := derContent(kids[4])
	if err != nil {
		return fmt.Errorf("tsa: bad genTime")
	}
	t, err := parseGeneralizedTime(string(gt))
	if err != nil {
		return fmt.Errorf("tsa: bad genTime: %w", err)
	}
	res.GenTime = t

	_, mi, err := derContent(kids[2])
	if err != nil {
		return fmt.Errorf("tsa: bad messageImprint")
	}
	miKids, err := derChildren(mi)
	if err != nil || len(miKids) < 2 {
		return fmt.Errorf("tsa: bad messageImprint")
	}
	_, _, err = derContent(miKids[0]) // AlgorithmIdentifier
	if err != nil {
		return fmt.Errorf("tsa: bad messageImprint")
	}
	_, hv, err := derContent(miKids[1])
	if err != nil {
		return fmt.Errorf("tsa: bad messageImprint hash")
	}
	if !bytes.Equal(hv, want) {
		return fmt.Errorf("tsa: messageImprint mismatch: token signs %s, this anchor hashes to %s",
			hex.EncodeToString(hv), hex.EncodeToString(want))
	}
	res.ImprintOK = true
	return nil
}

// verifyCMS 用 token 自带的证书验证 SignerInfo 的签名。
//
// signedAttrs 参与签名时是 [0] IMPLICIT，验签必须把它重新编码成 SET（0x31）——
// 这是 PKCS#7 最容易踩的坑：直接拿原始 [0] 编码去验，所有 TSA 都会验签失败。
func verifyCMS(signerInfo []byte, certs []*x509.Certificate) (*x509.Certificate, error) {
	_, body, err := derContent(signerInfo)
	if err != nil {
		return nil, fmt.Errorf("tsa: bad SignerInfo")
	}
	kids, err := derChildren(body)
	if err != nil || len(kids) < 5 {
		return nil, fmt.Errorf("tsa: bad SignerInfo fields")
	}
	sid := kids[1]
	_, digestAlg, err := derContent(kids[2])
	if err != nil {
		return nil, fmt.Errorf("tsa: bad digestAlgorithm")
	}
	dAlgKids, err := derChildren(digestAlg)
	if err != nil || len(dAlgKids) == 0 {
		return nil, fmt.Errorf("tsa: bad digestAlgorithm")
	}
	_, dOID, err := derContent(dAlgKids[0])
	if err != nil {
		return nil, fmt.Errorf("tsa: bad digestAlgorithm")
	}
	cryptoHash, h, err := hashFor(oidString(dOID))
	if err != nil {
		return nil, err
	}

	idx := 3
	var signedAttrs []byte
	tag, content, err := derContent(kids[idx])
	if err == nil && tag == 0xa0 {
		signedAttrs = kids[idx]
		_ = content
		idx++
	}
	if len(kids) < idx+2 {
		return nil, fmt.Errorf("tsa: bad SignerInfo fields")
	}
	_, sigAlg, err := derContent(kids[idx])
	if err != nil {
		return nil, fmt.Errorf("tsa: bad signatureAlgorithm")
	}
	_, sigVal, err := derContent(kids[idx+1])
	if err != nil {
		return nil, fmt.Errorf("tsa: bad signature")
	}

	cert := matchSigner(sid, certs)
	if cert == nil {
		return nil, fmt.Errorf("tsa: no certificate matches SignerInfo")
	}

	// 待签数据：有 signedAttrs 就签 SET 编码的它，否则签 eContent。
	var payload []byte
	if signedAttrs != nil {
		_, attrsBody, err := derContent(signedAttrs)
		if err != nil {
			return nil, fmt.Errorf("tsa: bad signedAttrs")
		}
		payload = derSet(rawChildren(attrsBody)...)
	} else {
		return nil, fmt.Errorf("tsa: SignerInfo has no signedAttrs (cannot bind TSTInfo to signature)")
	}
	hh := h()
	hh.Write(payload)
	digest := hh.Sum(nil)

	sAlgKids, _ := func() ([][]byte, error) {
		_, c, err := derContent(sigAlg)
		if err != nil {
			return nil, err
		}
		return derChildren(c)
	}()
	var sOID []byte
	if len(sAlgKids) > 0 {
		_, sOID, _ = derContent(sAlgKids[0])
	}
	switch pub := cert.PublicKey.(type) {
	case *rsa.PublicKey:
		if err := rsa.VerifyPKCS1v15(pub, cryptoHash, digest, sigVal); err != nil {
			return nil, fmt.Errorf("tsa: RSA signature: %w", err)
		}
	case *ecdsa.PublicKey:
		var ecdsaSig struct{ R, S *big.Int }
		if _, err := asn1.Unmarshal(sigVal, &ecdsaSig); err != nil {
			return nil, fmt.Errorf("tsa: bad ECDSA signature: %w", err)
		}
		if !ecdsa.Verify(pub, digest, ecdsaSig.R, ecdsaSig.S) {
			return nil, fmt.Errorf("tsa: ECDSA signature mismatch")
		}
	default:
		return nil, fmt.Errorf("tsa: unsupported signer key type %T (algorithm %s)", cert.PublicKey, oidString(sOID))
	}
	return cert, nil
}

// rawChildren 按 TLV 切开内容（保留原始编码）。
func rawChildren(b []byte) [][]byte {
	var out [][]byte
	for len(b) > 0 {
		start := b
		_, _, rest, err := derTLV(b)
		if err != nil {
			return out
		}
		used := len(start) - len(rest)
		out = append(out, start[:used])
		b = rest
	}
	return out
}

// matchSigner 按 IssuerAndSerialNumber 匹配证书。
func matchSigner(sid []byte, certs []*x509.Certificate) *x509.Certificate {
	_, body, err := derContent(sid)
	if err != nil {
		return nil
	}
	kids, err := derChildren(body)
	if err != nil || len(kids) < 2 {
		return nil
	}
	_, serialBytes, err := derContent(kids[1])
	if err != nil {
		return nil
	}
	serial := derInt(serialBytes)
	_, issuerRaw, _, err := derTLV(kids[0])
	if err != nil {
		return nil
	}
	for _, c := range certs {
		if c.SerialNumber != nil && c.SerialNumber.Cmp(serial) == 0 && bytes.Equal(c.RawIssuer, issuerRaw) {
			return c
		}
	}
	// issuer 编码可能因 DER 规范化差异不等：退一步只按序列号匹配（序列号唯一性由 TSA 保证）
	for _, c := range certs {
		if c.SerialNumber != nil && c.SerialNumber.Cmp(serial) == 0 {
			return c
		}
	}
	return nil
}

func hashFor(oid string) (crypto.Hash, func() hash.Hash, error) {
	switch oid {
	case oidSHA256:
		return crypto.SHA256, sha256.New, nil
	case oidSHA384:
		return crypto.SHA384, sha512.New384, nil
	case oidSHA512:
		return crypto.SHA512, sha512.New, nil
	case oidSHA1:
		return crypto.SHA1, crypto.SHA1.New, nil
	}
	return 0, nil, fmt.Errorf("tsa: unsupported digest algorithm %s", oid)
}

// decodeOID 把 DER OID 内容转回点分形式。第一段是 40*arc1+arc2 的合编码，
// 而且可能本身就是多字节（2.16.840... 的 96 就需要两字节）。
func decodeOID(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	var arcs []int
	cur, started := 0, false
	for _, c := range b {
		cur = cur<<7 | int(c&0x7f)
		started = true
		if c&0x80 == 0 {
			arcs = append(arcs, cur)
			cur, started = 0, false
		}
	}
	if !started && len(arcs) == 0 {
		return ""
	}
	first := arcs[0]
	out := fmt.Sprintf("%d.%d", first/40, first%40)
	for _, a := range arcs[1:] {
		out += fmt.Sprintf(".%d", a)
	}
	return out
}

func oidString(content []byte) string { return decodeOID(content) }

// parseGeneralizedTime 解析 RFC 3161 的 GeneralizedTime（YYYYMMDDHHMMSS[.fff]Z）。
func parseGeneralizedTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{"20060102150405Z", "20060102150405.000Z", "20060102150405-0700"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	// 手工兜底：允许分数秒任意位数
	if strings.HasSuffix(s, "Z") && len(s) >= 15 {
		base := s[:14]
		if t, err := time.Parse("20060102150405", base); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported GeneralizedTime %q", s)
}

// LoadTSARoots 读 PEM 里的 CA 证书（可多个），用于 TSA 证书链校验。
func LoadTSARoots(path string) (*x509.CertPool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	n := 0
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return nil, fmt.Errorf("tsa: parse CA certificate: %w", err)
		}
		pool.AddCert(c)
		n++
	}
	if n == 0 {
		return nil, fmt.Errorf("tsa: no certificate found in %s", path)
	}
	return pool, nil
}

// tsLine 是 .tsa 文件里的一行：时间、genTime 与 base64 token。
type tsLine struct {
	Ts      uint64 `json:"ts"`
	GenTime uint64 `json:"gen_time"`
	Hash    string `json:"hash"`
	Token   string `json:"token"`
}

func readTSLines(path string) ([]tsLine, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []tsLine
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ln tsLine
		if json.Unmarshal([]byte(line), &ln) != nil {
			continue
		}
		out = append(out, ln)
	}
	return out, nil
}

// tokenImprint 返回 sha256(token) 的 hex，作为「这条 token 的标识」。
func tokenImprint(token []byte) string {
	sum := sha256.Sum256(token)
	return hex.EncodeToString(sum[:])
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
