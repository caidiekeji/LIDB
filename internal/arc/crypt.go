package arc

// 静态加密（at-rest）：SST 数据块、索引块、布隆块、WAL 记录、向量段全部落盘即密文。
//
// 密钥从外部来（-enc-key-file / LIDB_ENC_KEY），库里不存任何可解出明文的材料。
// 算法是 AES-256-GCM：自带认证，密钥不对或被改过都会在解密时报错，
// 不会出现「解出半截乱码还继续当成数据用」。
//
// 每块随机 nonce，并把「文件号 + 块偏移」作为 AAD 一起认证：
// 这样即便有人把 A 文件的密文块搬到 B 文件、或把块 3 的密文贴到块 7，
// 解密也会失败——重排/拼接是磁盘级攻击里最容易做的一种。

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// ErrWrongKey 表示文件是用另一把密钥写的。
var ErrWrongKey = errors.New("arc: encryption key does not match the data")

// ErrEncryptionRequired 表示目录里有明文文件，而本次启动要求加密。
var ErrEncryptionRequired = errors.New("arc: directory contains plaintext files; run `lidb -encrypt` with the key first")

const (
	encNonceLen = 12
	encTagLen   = 16
	// encKeyLen 固定 32 字节（AES-256）：短密钥会让人以为「8 个字符也就够了」。
	encKeyLen = 32
)

// cipherBox 是一把密钥的加解密器。
//
// 轮换期间它还挂着几把「只读」的旧钥：文件头里的 keyID 决定用哪把解开，
// 新写入一律用自己（当前钥）。这样服务不用停就能换钥，
// 代价是内存里同时存在新旧密钥——轮换收尾、旧钥从参数里拿掉之后才真正只剩一把。
type cipherBox struct {
	aead   cipher.AEAD
	keyID  uint64 // sha256(key) 前 8 字节，写进文件头用于诊断「密钥不对」
	others map[uint64]*cipherBox
}

// withOldKeys 挂上只读旧钥，用于在线轮换：读时按 keyID 挑，写时永远用自己。
func (c *cipherBox) withOldKeys(olds [][]byte) error {
	for _, k := range olds {
		b, err := newCipherBox(k)
		if err != nil {
			return err
		}
		if b.keyID == c.keyID {
			continue // 新旧相同：不是错误，但也没必要挂
		}
		if c.others == nil {
			c.others = map[uint64]*cipherBox{}
		}
		c.others[b.keyID] = b
	}
	return nil
}

// pick 按文件里的 keyID 选出一把能解密的密钥。
func (c *cipherBox) pick(keyID uint64) (*cipherBox, bool) {
	if c.keyID == keyID {
		return c, true
	}
	if b, ok := c.others[keyID]; ok {
		return b, true
	}
	return nil, false
}

// hasOld 报告是否还挂着旧钥（轮换尚未收尾时用来提示）。
func (c *cipherBox) hasOld() bool { return len(c.others) > 0 }

// newCipherBox 从 32 字节密钥构造。长度不对直接报错，不做「补齐/截断」——
// 静默改密钥长度会让同一个密码在不同版本里解出不同的结果。
func newCipherBox(key []byte) (*cipherBox, error) {
	if len(key) != encKeyLen {
		return nil, fmt.Errorf("arc: encryption key must be %d bytes, got %d", encKeyLen, len(key))
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(key)
	return &cipherBox{aead: aead, keyID: binary.LittleEndian.Uint64(sum[:8])}, nil
}

// ParseKey 接受两种写法：64 个十六进制字符，或 32 字节原始内容。
// 十六进制是给人手抄/放环境变量的；原始 32 字节给 KMS/密钥文件。
func ParseKey(raw []byte) ([]byte, error) {
	s := strings.TrimSpace(string(raw))
	if len(s) == encKeyLen*2 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == encKeyLen {
			return b, nil
		}
	}
	if len(raw) == encKeyLen {
		return append([]byte(nil), raw...), nil
	}
	return nil, fmt.Errorf("arc: key must be %d raw bytes or %d hex chars", encKeyLen, encKeyLen*2)
}

// LoadKeyFile 读密钥文件：允许尾部换行（echo 出来的文件），其余字节按 ParseKey 处理。
func LoadKeyFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseKey(raw)
}

// aad 生成附加认证数据：文件号 + 块起始偏移。
func encAAD(fileID uint64, off int64) []byte {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:8], fileID)
	binary.LittleEndian.PutUint64(b[8:16], uint64(off))
	return b[:]
}

// seal 返回 [nonce][ciphertext+tag]。
func (c *cipherBox) seal(plain, aad []byte) []byte {
	out := make([]byte, encNonceLen, encNonceLen+len(plain)+encTagLen)
	if _, err := rand.Read(out); err != nil {
		// crypto/rand 失败意味着系统的熵源坏了；继续用可预测 nonce 比直接崩更危险。
		panic("arc: crypto/rand failed: " + err.Error())
	}
	return c.aead.Seal(out, out[:encNonceLen], plain, aad)
}

// open 解开 [nonce][ciphertext+tag]；任何不匹配都返回错误，绝不返回半截明文。
func (c *cipherBox) open(blob, aad []byte) ([]byte, error) {
	if len(blob) < encNonceLen+encTagLen {
		return nil, fmt.Errorf("arc: ciphertext too short (%d bytes)", len(blob))
	}
	out, err := c.aead.Open(nil, blob[:encNonceLen], blob[encNonceLen:], aad)
	if err != nil {
		return nil, fmt.Errorf("%w: authentication failed (wrong key or tampered data)", ErrWrongKey)
	}
	return out, nil
}
