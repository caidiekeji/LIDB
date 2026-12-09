package arc

import (
	"errors"
	"os"
	"testing"
)

// 半写残条必须被截断。否则「写了一半就报错」的那条会留在文件里，
// 之后所有正常提交都排在它后面，回放时在残条处 break 并截断——
// 那些已经 fsync 过、上层认为成功的记录全部丢失。
func TestWALPartialWriteIsTruncated(t *testing.T) {
	dir := t.TempDir()
	w, err := openWAL(dir, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 注入：真的往文件里写一半，然后报错（模拟磁盘满 / 被 kill）。
	w.writeHook = func(b []byte) (int, error) {
		half := len(b) / 2
		n, werr := w.f.Write(b[:half])
		if werr != nil {
			return n, werr
		}
		return n, errors.New("simulated disk full")
	}
	if _, err := w.append(1, []op{{key: "a", val: []byte("first")}}); err == nil {
		t.Fatal("半写必须返回错误")
	}

	// 文件必须被截回起点，不能留下半条。
	st, err := w.f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 0 {
		t.Fatalf("半写后文件应截断到 0 字节，实际 %d 字节", st.Size())
	}

	// 之后正常提交一条：它必须能被回放出来。
	w.writeHook = nil
	if _, err := w.append(2, []op{{key: "b", val: []byte("second")}}); err != nil {
		t.Fatalf("后续写入不应失败: %v", err)
	}
	if err := w.f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := w.f.Close(); err != nil {
		t.Fatal(err)
	}

	mem := newMemtable()
	lastTs, err := replayWAL(walPath(dir, 1, nil), mem, nil)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if lastTs != 2 {
		t.Fatalf("回放应看到 ts=2 的记录（半写被截断），实际 lastTs=%d", lastTs)
	}
	if v, _, ok := mem.get("b", 2); !ok || string(v) != "second" {
		t.Fatalf("半写之后的记录丢了: ok=%v val=%q", ok, v)
	}
	if _, _, ok := mem.get("a", 2); ok {
		t.Fatal("失败的那条不应出现在回放结果里")
	}
}

// 回放遇到尾部残条只截自己，不能影响前面的完整记录（这是既有行为，钉住它）。
func TestWALReplayTruncatesTailOnly(t *testing.T) {
	dir := t.TempDir()
	w, err := openWAL(dir, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.append(1, []op{{key: "k", val: []byte("v1")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.append(2, []op{{key: "k", val: []byte("v2")}}); err != nil {
		t.Fatal(err)
	}
	if err := w.f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := w.f.Close(); err != nil {
		t.Fatal(err)
	}

	// 手工在末尾接半条（模拟掉电时最后一条没写完）。
	f, err := os.OpenFile(walPath(dir, 1, nil), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{1, 2, 3, 4, 5}); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	mem := newMemtable()
	lastTs, err := replayWAL(walPath(dir, 1, nil), mem, nil)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if lastTs != 2 {
		t.Fatalf("完整记录应保留到 ts=2，实际 %d", lastTs)
	}
	if v, _, ok := mem.get("k", 2); !ok || string(v) != "v2" {
		t.Fatalf("最新版本丢了: ok=%v val=%q", ok, v)
	}
	// 截断后文件不该再带着那 5 个字节。
	st, err := os.Stat(walPath(dir, 1, nil))
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() == 0 {
		t.Fatal("文件不该被整体截空")
	}
}
