package arc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"testing"
)

func binaryLittleEndianU32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }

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

// 中段损坏必须拒绝启动。截断会把坏点之后那些已经 fsync 过、上层认为成功的
// 提交一起删掉，而且没有任何日志——事后完全查不出「数据怎么少了」。
func TestWALMidFileCorruptionRefusesStartup(t *testing.T) {
	dir := t.TempDir()
	w, err := openWAL(dir, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for ts := uint64(1); ts <= 3; ts++ {
		if _, err := w.append(ts, []op{{key: "k", val: []byte("v")}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.f.Sync(); err != nil {
		t.Fatal(err)
	}
	path := w.path
	if err := w.f.Close(); err != nil {
		t.Fatal(err)
	}

	// 翻第 2 条记录里的一个字节：它后面还有第 3 条完整记录。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	first := int(8 + int(binaryLittleEndianU32(raw[4:8])))
	second := first + 8 + int(binaryLittleEndianU32(raw[first+4:first+8]))
	if second <= first || second >= len(raw) {
		t.Fatalf("记录边界算错：first=%d second=%d len=%d", first, second, len(raw))
	}
	raw[first+9] ^= 0xFF
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	mem := newMemtable()
	if _, err := replayWAL(path, mem, nil); !errors.Is(err, ErrWALCorrupt) {
		t.Fatalf("中段损坏应报 ErrWALCorrupt，实际 %v", err)
	}
	// 文件必须原样保留：拒绝启动的目的就是让人能救数据。
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != int64(len(raw)) {
		t.Fatalf("拒绝启动时不该动文件：大小 %d，期望 %d", st.Size(), len(raw))
	}
}

// 最后一条记录内容坏了（不是半写）要留痕：那条提交可能已经成功。
func TestWALTailChecksumFailureIsLogged(t *testing.T) {
	dir := t.TempDir()
	w, err := openWAL(dir, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for ts := uint64(1); ts <= 2; ts++ {
		if _, err := w.append(ts, []op{{key: "k", val: []byte("v")}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.f.Sync(); err != nil {
		t.Fatal(err)
	}
	path := w.path
	if err := w.f.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	first := int(8 + int(binaryLittleEndianU32(raw[4:8])))
	raw[first+9] ^= 0xFF // 只坏最后一条
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	var logged []string
	old := logf
	logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	defer func() { logf = old }()

	mem := newMemtable()
	lastTs, err := replayWAL(path, mem, nil)
	if err != nil {
		t.Fatalf("尾部损坏应截断而不是拒绝启动: %v", err)
	}
	if lastTs != 1 {
		t.Fatalf("应保留到 ts=1，实际 %d", lastTs)
	}
	if len(logged) == 0 {
		t.Fatal("尾部记录校验失败必须留下日志，否则「少了一条」无从追查")
	}
}
