package engine

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 明文库（含向量集合）→ 迁移 → 加密库可读、磁盘无明文、重跑幂等。
func TestMigrateEncryptEndToEnd(t *testing.T) {
	dir := t.TempDir()
	e, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	secret := "身份证-3301-0000-0000"
	for i := 0; i < 200; i++ {
		rec, _ := json.Marshal(map[string]string{"name": secret, "i": strings.Repeat("x", i%9)})
		if _, err := e.PutRecord("people", "p"+strings.Repeat("0", 3)+string(rune('a'+i%26)), rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.CreateCollection("chunks", 4, "l2", Options{}); err != nil {
		t.Fatal(err)
	}
	for i, v := range [][]float32{{1, 0, 0, 0}, {0, 1, 0, 0}, {1, 0.1, 0, 0}} {
		if _, err := e.UpsertVector("chunks", "c"+string(rune('0'+i)), v, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	key := bytes.Repeat([]byte{7}, 32)
	rep, err := MigrateEncrypt(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	if rep.TableFiles == 0 {
		t.Fatalf("没有重写任何数据文件：%+v", rep)
	}

	// 目录里不能再出现任何明文字节。
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("%s 里仍有明文数据", p)
		}
		if bytes.Contains(raw, []byte("people")) && !strings.HasSuffix(p, ".meta") {
			t.Fatalf("%s 里仍有表名明文", p)
		}
		return nil
	})

	// 加密库能打开、能读、能检索。
	e2, err := Open(Options{Dir: dir, EncryptionKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	rec, _, err := e2.GetRecord("people", "p000a")
	if err != nil {
		t.Fatalf("读回失败：%v", err)
	}
	var m map[string]string
	if err := json.Unmarshal(rec, &m); err != nil {
		t.Fatal(err)
	}
	if m["name"] != secret {
		t.Fatalf("读回内容不对：%v", m)
	}
	hits, err := e2.SearchVectors("chunks", []float32{1, 0, 0, 0}, 2, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("加密向量段检索不到结果")
	}

	// 不给密钥打不开。
	if _, err := Open(Options{Dir: dir}); err == nil {
		t.Fatal("无密钥打开了加密库")
	}
	// 错密钥也打不开。
	if _, err := Open(Options{Dir: dir, EncryptionKey: bytes.Repeat([]byte{8}, 32)}); err == nil {
		t.Fatal("错密钥打开了加密库")
	}

	// 重跑迁移：应该是空操作。
	rep2, err := MigrateEncrypt(dir, key)
	if err != nil {
		t.Fatalf("重跑迁移失败：%v", err)
	}
	if rep2.VecSegments != 0 {
		t.Fatalf("重跑又转了向量段：%+v", rep2)
	}
}
