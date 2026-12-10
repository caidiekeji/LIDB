package lidbproto

// 密码认证：SCRAM 结构（RFC 5802 §3 的密钥派生与证明），密码不上线。
//
// 与 PostgreSQL 的做法一致——客户端先问服务端要 salt 与迭代次数，自己算出
// SaltedPassword，再用「证明」表明自己知道密码；服务端用已存的 SaltedPassword
// 重新推出 StoredKey 来验，最后回一个 ServerSignature，让客户端确认对面真的是
// 知道同一个密码的服务端（双向认证）。
//
// 两处刻意的偏离，都写在 docs/PROTOCOL.md §6 里：
//  1. 不做 SASLprep：口令按 UTF-8 原始字节参与 PBKDF2，与建账户时一致。
//     做 SASLprep 会让「建账户时的口令」和「登录时的口令」在非 ASCII 场景下不一致。
//  2. 字段是二进制（长度前缀），不是 base64 文本：少两层编解码，也少一类解析歧义。
//     因此这不是「线上兼容 PG 的 SCRAM」——它是自己的协议，只是密码学结构照抄。

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strconv"
)

const (
	scramSaltLen   = 16
	scramKeyLen    = 32
	scramNonceLen  = 32 // 字节；hex 之后 64 字符
	scramKeyClient = "Client Key"
	scramKeyServer = "Server Key"
)

// pbkdf2SHA256 是 RFC 8018 的 PBKDF2-HMAC-SHA256，只实现单块足够用的版本。
//
// 为什么自己在协议包里写一份：客户端要能独立实现（Node 版就用 node:crypto 的
// pbkdf2），服务端又不能把整个引擎拖进来。20 行，值这个隔离。
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hashLen := prf.Size()
	blocks := (keyLen + hashLen - 1) / hashLen
	out := make([]byte, 0, blocks*hashLen)
	buf := make([]byte, 4)
	for b := 1; b <= blocks; b++ {
		prf.Reset()
		prf.Write(salt)
		binary.BigEndian.PutUint32(buf, uint32(b))
		prf.Write(buf)
		u := prf.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)
		for n := 2; n <= iter; n++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for i := range t {
				t[i] ^= u[i]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

func hmacSHA256(key, msg []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(msg)
	return m.Sum(nil)
}

func xorBytes(a, b []byte) []byte {
	out := make([]byte, len(a))
	for i := range a {
		out[i] = a[i] ^ b[i]
	}
	return out
}

// scramAuthMessage 把「用户 + 库 + 两个 nonce + salt + 迭代数」拼成被签名的消息。
// 两侧必须逐字节一致，所以定死分隔符与数字格式（十进制，无前导零）。
func scramAuthMessage(user, db, clientNonce, serverNonce, salt string, iter int) []byte {
	return []byte("LIDBP/2\x00" + user + "\x00" + db + "\x00" + clientNonce + "\x00" +
		serverNonce + "\x00" + salt + "\x00" + strconv.Itoa(iter))
}

// ---------- 客户端侧 ----------

type scramClient struct {
	user, db, clientNonce string
	saltedPW              []byte
	salt                  string
	iter                  int
	authMsg               []byte
}

func newClientNonce() (string, error) {
	b := make([]byte, scramNonceLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// answer 收到服务端的 salt/iter/serverNonce 之后算出证明。
func (s *scramClient) answer(serverNonce string) (proof, expectedServerSig []byte) {
	s.authMsg = scramAuthMessage(s.user, s.db, s.clientNonce, serverNonce, s.salt, s.iter)
	clientKey := hmacSHA256(s.saltedPW, []byte(scramKeyClient))
	storedKey := sha256.Sum256(clientKey)
	clientSig := hmacSHA256(storedKey[:], s.authMsg)
	proof = xorBytes(clientKey, clientSig)
	serverKey := hmacSHA256(s.saltedPW, []byte(scramKeyServer))
	return proof, hmacSHA256(serverKey, s.authMsg)
}

// ---------- 服务端侧 ----------

type scramServer struct {
	user, db, clientNonce, serverNonce string
	saltedPW                           []byte
	salt                               string
	iter                               int
	known                              bool
	authMsg                            []byte
}

func newScramServer(user, db, clientNonce, salt string, iter int, saltedPW []byte, known bool) (*scramServer, error) {
	nb := make([]byte, scramNonceLen)
	if _, err := rand.Read(nb); err != nil {
		return nil, err
	}
	return &scramServer{
		user: user, db: db, clientNonce: clientNonce,
		serverNonce: hex.EncodeToString(nb),
		saltedPW:    saltedPW, salt: salt, iter: iter, known: known,
	}, nil
}

// verify 校验客户端证明，返回 ServerSignature。
// 用户不存在时同样算完所有 HMAC（只是结果必然不匹配），不靠时间差泄露账户是否存在。
func (s *scramServer) verify(proof []byte) ([]byte, error) {
	if len(proof) != scramKeyLen {
		return nil, fmt.Errorf("scram: proof must be %d bytes", scramKeyLen)
	}
	s.authMsg = scramAuthMessage(s.user, s.db, s.clientNonce, s.serverNonce, s.salt, s.iter)
	clientKey := hmacSHA256(s.saltedPW, []byte(scramKeyClient))
	storedKey := sha256.Sum256(clientKey)
	clientSig := hmacSHA256(storedKey[:], s.authMsg)
	recovered := xorBytes(proof, clientSig)
	got := sha256.Sum256(recovered)
	if subtle.ConstantTimeCompare(got[:], storedKey[:]) != 1 || !s.known {
		return nil, fmt.Errorf("scram: proof mismatch")
	}
	serverKey := hmacSHA256(s.saltedPW, []byte(scramKeyServer))
	return hmacSHA256(serverKey, s.authMsg), nil
}
