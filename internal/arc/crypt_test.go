package arc

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testKey(t *testing.T, seed byte) []byte {
	t.Helper()
	k := make([]byte, encKeyLen)
	for i := range k {
		k[i] = seed + byte(i)
	}
	return k
}

// 加密库的基本读写、重开、以及「磁盘上找不到明文」三件事一起验。
func TestEncryptedPutGetAndReopen(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t, 1)
	secret := "信用卡号-6222-0000-1111-2222"

	db, err := Open(dir, Options{EncryptionKey: key, MemtableSize: 1 << 10, SyncWrites: true})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300; i++ {
		if _, err := db.Put("k"+string(rune('a'+i%26))+strings.Repeat("x", i%7), []byte(secret)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Put("memo", []byte(secret)); err != nil {
		t.Fatal(err)
	}
	if err := db.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// 磁盘上不能出现明文：SST 与 WAL 里都搜不到密钥内容。
	entries, _ := os.ReadDir(dir)
	sawSST, sawWAL := false, false
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "sst-") && !strings.HasPrefix(name, "wal-") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte("memo")) {
			t.Fatalf("%s 里出现了明文", name)
		}
		if strings.HasPrefix(name, "sst-") {
			sawSST = true
			if !fileIsEncryptedSST(filepath.Join(dir, name)) {
				t.Fatalf("%s 不是加密 SST", name)
			}
		}
		if strings.HasPrefix(name, "wal-") {
			sawWAL = true
			if !strings.HasSuffix(name, ".enc") {
				t.Fatalf("加密模式下 WAL 应该是 .enc：%s", name)
			}
		}
	}
	if !sawSST || !sawWAL {
		t.Fatalf("没有生成预期的文件：sst=%v wal=%v", sawSST, sawWAL)
	}

	// 重开并校验数据。
	db, err = Open(dir, Options{EncryptionKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	v, err := db.Get("memo")
	if err != nil {
		t.Fatal(err)
	}
	if string(v) != secret {
		t.Fatalf("读回不一致：%q", v)
	}
}

// 错密钥必须报 ErrWrongKey，而不是读出乱码或「空库」。
func TestEncryptedWrongKey(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t, 2)
	db, err := Open(dir, Options{EncryptionKey: key, MemtableSize: 1 << 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Put("a", []byte("1234567890")); err != nil {
		t.Fatal(err)
	}
	if err := db.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(dir, Options{EncryptionKey: testKey(t, 3)}); err == nil {
		t.Fatal("错密钥竟然打开了库")
	} else if !strings.Contains(err.Error(), "key") {
		t.Fatalf("错误信息没说明是密钥问题：%v", err)
	}
	// 不给密钥也不能打开。
	if _, err := Open(dir, Options{}); err == nil {
		t.Fatal("无密钥打开了加密库")
	}
	// 正确密钥仍然可读。
	db2, err := Open(dir, Options{EncryptionKey: key})
	if err != nil {
		t.Fatal(err)
	}
	db2.Close()
}

// 加密模式下目录里放着明文库，必须拒绝启动（并提示 -encrypt）。
func TestEncryptedRejectsPlaintext(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Put("a", []byte("plain")); err != nil {
		t.Fatal(err)
	}
	if err := db.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(dir, Options{EncryptionKey: testKey(t, 4)}); err == nil {
		t.Fatal("明文库被加密模式静默接受了")
	}
}

// 密钥文件解析：hex 与原始 32 字节都接受，长度不对要报错。
func TestParseKey(t *testing.T) {
	raw := testKey(t, 5)
	if got, err := ParseKey([]byte(hex.EncodeToString(raw))); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("hex 解析失败：%v", err)
	}
	if got, err := ParseKey([]byte(hex.EncodeToString(raw) + "\n")); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("带换行的 hex 解析失败：%v", err)
	}
	if got, err := ParseKey(raw); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("原始字节解析失败：%v", err)
	}
	if _, err := ParseKey([]byte("short")); err == nil {
		t.Fatal("短密钥被接受了")
	}
}

// 密文被篡改必须被发现（GCM 认证）。
func TestEncryptedTamperDetected(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t, 6)
	db, err := Open(dir, Options{EncryptionKey: key, MemtableSize: 1 << 10})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if _, err := db.Put("k"+strings.Repeat("z", i%5)+string(rune('0'+i%10)), []byte(strings.Repeat("v", 200))); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.WaitIdle(); err != nil {
		t.Fatal(err)
	}
	db.Close()

	files, _ := filepath.Glob(filepath.Join(dir, "sst-*.sst"))
	if len(files) == 0 {
		t.Fatal("没有 SST")
	}
	// 翻掉数据区中间一个字节（避开 48/56 字节 footer 与 CRC 之外的结构，直接改块体）。
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/3] ^= 0xff
	if err := os.WriteFile(files[0], raw, 0o644); err != nil {
		t.Fatal(err)
	}

	db, err = Open(dir, Options{EncryptionKey: key})
	if err != nil {
		return // 打开阶段就发现（索引块被改）也是正确行为
	}
	defer db.Close()
	bad := false
	snap := db.NewSnapshot()
	if _, err := snap.Scan("", "", 1000); err != nil {
		bad = true
	}
	if !bad {
		t.Fatal("被篡改的块没有被检测出来")
	}
}

// 向量段加密：落盘是密文，重开能查回，错密钥被拒。
func TestVecSegEncrypted(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t, 7)
	opt := VecStoreOptions{Dir: dir, Dim: 4, M: 8, EfConstruction: 40, SegSize: 5, EncryptionKey: key}
	v, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	vecs := map[string][]float32{
		"a": {1, 0, 0, 0}, "b": {0, 1, 0, 0}, "c": {1, 0.1, 0, 0},
		"d": {0, 0, 1, 0}, "e": {0, 0, 0, 1}, "f": {1, 1, 0, 0},
	}
	for id, vec := range vecs {
		if err := v.Upsert(id, vec); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.Persist(); err != nil {
		t.Fatal(err)
	}
	v.Close()

	segs, _ := filepath.Glob(filepath.Join(dir, "seg-*.vseg"))
	if len(segs) == 0 {
		t.Fatal("没有段文件")
	}
	for _, p := range segs {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw[0:8]) != vecSegEnc {
			t.Fatalf("%s 不是加密段", p)
		}
		// 密文长度 = 明文长度 + 28（12 字节 nonce + 16 字节 tag），且数据区仍按 4 字节对齐。
		if body := len(raw) - vecSegHeader - encNonceLen - encTagLen; body <= 0 || body%4 != 0 {
			t.Fatalf("%s 密文长度异常：%d", p, len(raw))
		}
		if bytes.Contains(raw[vecSegHeader:], []byte("\x00\x00\x80\x3f")) && len(raw) < 700 {
			// 1.0f 的 IEEE 位模式若整片出现在密文里，说明没加密。
			t.Fatalf("%s 数据区仍有明文浮点", p)
		}
	}

	// 错密钥
	if _, err := OpenVecStore(VecStoreOptions{Dir: dir, Dim: 4, EncryptionKey: testKey(t, 8)}); err == nil {
		t.Fatal("错密钥打开了加密向量段")
	}
	// 不给密钥
	if _, err := OpenVecStore(VecStoreOptions{Dir: dir, Dim: 4}); err == nil {
		t.Fatal("无密钥打开了加密向量段")
	}

	v2, err := OpenVecStore(opt)
	if err != nil {
		t.Fatal(err)
	}
	defer v2.Close()
	ids, _, err := v2.Search([]float32{1, 0, 0, 0}, 3, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) == 0 || ids[0] != "a" {
		t.Fatalf("检索结果不对：%v", ids)
	}
}

// 只有 WAL、一个 SST 都没有时重启：必须能回放（这条路径曾因 AAD 用了 SST 的名字解析而失败）。
func TestEncryptedWALReplay(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t, 11)
	db, err := Open(dir, Options{EncryptionKey: key, MemtableSize: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if _, err := db.Put("w"+string(rune('a'+i)), []byte("payload-"+string(rune('a'+i)))); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "sst-*.sst")); len(files) != 0 {
		t.Fatalf("这个测试要求没有 SST，实际有 %d 个", len(files))
	}
	db, err = Open(dir, Options{EncryptionKey: key, MemtableSize: 1 << 30})
	if err != nil {
		t.Fatalf("回放加密 WAL 失败：%v", err)
	}
	defer db.Close()
	for i := 0; i < 20; i++ {
		k := "w" + string(rune('a'+i))
		v, err := db.Get(k)
		if err != nil {
			t.Fatalf("%s 读不到：%v", k, err)
		}
		if string(v) != "payload-"+string(rune('a'+i)) {
			t.Fatalf("%s = %q", k, v)
		}
	}
}
