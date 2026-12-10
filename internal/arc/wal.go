package arc

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// wal 是追加写的预写日志：每条记录是 [crc32(4)][len(4)][payload]。
//
// 恢复时遇到长度越界或校验失败要分两种情况：**尾部残写**（掉电时最后一条没写完）
// 截断即可；**中段损坏**（坏点之后还能解出完整且校验通过的记录）说明已提交的
// 记录被截掉过——直接截断等于静默丢掉已提交数据，必须拒绝启动。
// 判据见 hasIntactRecordAfter。
//
// 加密模式下文件变成 wal-%06d.enc，头部 16 字节是 ["ARCSWAL1"][keyID]，
// payload 换成 GCM 密文（len 记的是密文长度，CRC 也覆盖密文）。
// 头部不是密文：它只说明「这文件是加密的、用哪把钥匙」，不含任何业务内容。
type wal struct {
	f    *os.File
	path string
	sync bool
	c    *cipherBox
	num  uint64

	// maxTs 是这个文件里最大的一条提交序号：复制槽据此判断「删了会不会让从库追不上」。
	// 用原子量是因为读它的是 flush 后清理路径，而写它的是 append 的临界区。
	maxTS atomic.Uint64

	mu     sync.Mutex // 保护文件写入与 off/synced/closed
	off    int64      // 已写入字节数
	synced int64      // 已 fsync 到的偏移
	syncs  int64      // 实际 fsync 次数

	// 组提交：等待落盘的请求排队，由一个 goroutine 合并成一次 fsync。
	smu     sync.Mutex
	pending []syncWaiter
	syncing bool
	closed  bool

	// syncLatency 仅用于测试：模拟慢盘下的 fsync 耗时，验证组提交确实在合批。
	syncLatency time.Duration
	// writeHook 仅用于测试：注入「写了一半就报错」，验证半写残条会被截断而不是
	// 留在文件里污染后续记录。生产路径为 nil，只多一次 nil 判断。
	writeHook func([]byte) (int, error)
	// syncHook 仅用于测试：替换 f.Sync，注入 fsync 失败。生产路径为 nil。
	syncHook func() error
}

type syncWaiter struct {
	target int64
	ch     chan error
}

type op struct {
	key string
	val []byte
	del bool
}

const (
	walHeaderMagic = "ARCSWAL1"
	walHeaderLen   = 16
)

// walPath 返回 WAL 文件名：加密模式用 .enc，明文模式沿用 .log。
// walNumFromPath 从 wal-000123.log / wal-000123.enc 解析文件号。
// maxTs 返回文件内最大提交序号。
func (w *wal) maxTs() uint64 { return w.maxTS.Load() }

// setMaxTs 用于「重开一个已有文件」时把已知上界补回去（回放时算出来的）。
func (w *wal) setMaxTs(ts uint64) {
	if ts > w.maxTS.Load() {
		w.maxTS.Store(ts)
	}
}

func walNumFromPath(path string) uint64 {
	base := filepath.Base(path)
	var n uint64
	if _, err := fmt.Sscanf(base, "wal-%06d.", &n); err != nil {
		return 0
	}
	return n
}

func walPath(dir string, num uint64, c *cipherBox) string {
	if c != nil {
		return filepath.Join(dir, fmt.Sprintf("wal-%06d.enc", num))
	}
	return filepath.Join(dir, fmt.Sprintf("wal-%06d.log", num))
}

func openWAL(dir string, num uint64, syncWrites bool, c *cipherBox) (*wal, error) {
	path := walPath(dir, num, c)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	w := &wal{f: f, path: path, sync: syncWrites, c: c, num: num}
	if c != nil {
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		if st.Size() == 0 {
			hdr := make([]byte, walHeaderLen)
			copy(hdr, walHeaderMagic)
			binary.LittleEndian.PutUint64(hdr[8:], c.keyID)
			if _, err := f.Write(hdr); err != nil {
				f.Close()
				return nil, err
			}
			if err := f.Sync(); err != nil {
				f.Close()
				return nil, err
			}
			w.off = walHeaderLen
		} else {
			// 已存在（同一文件号被重新打开）：校验头部后接着追加。
			hdr := make([]byte, walHeaderLen)
			if _, err := f.ReadAt(hdr, 0); err != nil {
				f.Close()
				return nil, err
			}
			if string(hdr[:8]) != walHeaderMagic {
				f.Close()
				return nil, fmt.Errorf("%w: %s is not an encrypted WAL", ErrEncryptionRequired, path)
			}
			// 轮换期间老 WAL 可能还是旧钥写的：按头里的 keyID 挑一把，
			// 之后对这个文件的追加也用它（同一文件不能混钥，否则回放读不了）。
			box, ok := c.pick(binary.LittleEndian.Uint64(hdr[8:]))
			if !ok {
				f.Close()
				return nil, fmt.Errorf("%w: %s", ErrWrongKey, path)
			}
			w.c = box
			w.off = st.Size()
		}
	} else {
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		w.off = st.Size()
	}
	return w, nil
}

func encodeBatch(ts uint64, ops []op) []byte {
	buf := make([]byte, 0, 64)
	buf = binary.AppendUvarint(buf, ts)
	buf = binary.AppendUvarint(buf, uint64(len(ops)))
	for _, o := range ops {
		buf = binary.AppendUvarint(buf, uint64(len(o.key)))
		buf = append(buf, o.key...)
		if o.del {
			buf = append(buf, 0)
		} else {
			buf = append(buf, 1)
			buf = binary.AppendUvarint(buf, uint64(len(o.val)))
			buf = append(buf, o.val...)
		}
	}
	return buf
}

// append 追加一条记录，返回该条记录末尾的偏移；落盘由调用方在放开写锁后
// 通过 syncAt 触发，这样多个并发提交才能合并成一次 fsync。
//
// 失败时必须把文件截回起点，这是崩溃一致性的硬要求：这一条写了半截（磁盘满、
// 进程被 kill、I/O 错误），残条留在文件里，之后正常追加的记录就排到残条后面。
// 回放遇残条会把后面全部截掉——那些是**已经 fsync 过的、上层认为成功的提交**。
// 所以宁可现在截断这条失败的记录，也不能让它污染后续。
func (w *wal) append(ts uint64, ops []op) (int64, error) {
	payload := encodeBatch(ts, ops)

	w.mu.Lock()
	defer w.mu.Unlock()
	start := w.off
	if w.c != nil {
		// AAD 用「记录起始偏移」：同一文件内上下挪动记录也会认证失败。
		payload = w.c.seal(payload, encAAD(w.num, start))
	}
	rec := make([]byte, 8+len(payload))
	binary.LittleEndian.PutUint32(rec[0:4], crc32.ChecksumIEEE(payload))
	binary.LittleEndian.PutUint32(rec[4:8], uint32(len(payload)))
	copy(rec[8:], payload)
	var n int
	var err error
	if w.writeHook != nil {
		n, err = w.writeHook(rec)
	} else {
		n, err = w.f.Write(rec)
	}
	if err == nil && n != len(rec) {
		// io.Writer 的契约不允许「短写 + nil 错误」，真遇上了按错误处理。
		err = io.ErrShortWrite
	}
	if err == nil {
		if cur := w.maxTS.Load(); ts > cur {
			w.maxTS.Store(ts)
		}
	}
	if err != nil {
		if n > 0 {
			if terr := w.f.Truncate(start); terr != nil {
				// 连截断都失败：内存里的 off 仍然回退，下一次写会覆盖残条；
				// 但这次必须把两个错误都带出去，不能只说其中之一。
				w.off = start
				return 0, fmt.Errorf("wal: append failed (%v) and truncate to %d failed: %w", err, start, terr)
			}
		}
		w.off = start
		return 0, err
	}
	w.off = start + int64(len(rec))
	return w.off, nil
}

// syncAt 请求把 target 之前的记录落盘；未开启同步写时是空操作。
func (w *wal) syncAt(target int64) error {
	if !w.sync {
		return nil
	}
	return w.requestSync(target)
}

// requestSync 把「需要保证到 target 落盘」的请求入队，并等待一次合并后的 fsync 完成。
// 并发提交时只有第一个请求启动 syncLoop，其余请求被同一批 fsync 覆盖。
func (w *wal) requestSync(target int64) error {
	w.smu.Lock()
	w.mu.Lock()
	if w.closed || w.synced >= target {
		w.mu.Unlock()
		w.smu.Unlock()
		return nil
	}
	w.mu.Unlock()

	ch := make(chan error, 1)
	w.pending = append(w.pending, syncWaiter{target: target, ch: ch})
	kick := !w.syncing
	w.syncing = true
	w.smu.Unlock()

	if kick {
		go w.syncLoop()
	}
	return <-ch
}

func (w *wal) syncLoop() {
	for {
		w.smu.Lock()
		if len(w.pending) == 0 {
			w.syncing = false
			w.smu.Unlock()
			return
		}
		batch := w.pending
		w.pending = nil
		w.smu.Unlock()

		if w.syncLatency > 0 {
			time.Sleep(w.syncLatency)
		}
		w.mu.Lock()
		var err error
		if !w.closed {
			syncFn := w.f.Sync
			if w.syncHook != nil {
				syncFn = w.syncHook
			}
			err = syncFn()
			if err == nil {
				w.synced = w.off // fsync 覆盖调用时刻已写入的全部字节
				w.syncs++
			}
		}
		w.mu.Unlock()

		for _, b := range batch {
			b.ch <- err
		}
	}
}

func (w *wal) stats() (bytes int64, syncs int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.off, w.syncs
}

// close 落盘后关闭文件；此后到达的同步请求直接视为成功（数据已在 SST/MANIFEST 中）。
func (w *wal) close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.sync {
		_ = w.f.Sync()
	}
	return w.f.Close()
}

// replayWAL 回放日志到内存表，返回最后提交序号与是否需要截断。
func replayWAL(path string, mem *memtable, c *cipherBox) (lastTs uint64, err error) {
	last, _, err := replayWALTo(path, mem, c, 0)
	return last, err
}

// walSpan 是本次回放实际覆盖到的提交序号范围（只统计真正应用了的批次）。
type walSpan struct{ Min, Max uint64; Batches int }

// replayWALTo 回放到内存表，cutoff>0 时只应用「提交序号 <= cutoff」的批次
// （PITR 用）：序号是单调提交序号，所以遇到超过 cutoff 的批次即可停止，
// 后面即使还有记录也不应用——它们属于「未来」。
//
// 返回：最后应用到的序号、覆盖范围、错误。
func replayWALTo(path string, mem *memtable, c *cipherBox, cutoff uint64) (lastTs uint64, span walSpan, err error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, span, nil
		}
		return 0, span, err
	}
	defer f.Close()

	data, err := io.ReadAll(bufio.NewReader(f))
	if err != nil {
		return 0, span, err
	}
	off := 0
	good := 0
	// stoppedByCutoff：因为越过 PITR 目标序号而主动停下（不是残尾，不能截断文件）
	stoppedByCutoff := false
	// 用 WAL 文件名里的号，不能用 numFromPath——那个只认 "sst-%06d.sst"，
	// 对 wal-000002.enc 会返回 0，AAD 就和写入时对不上（解密必然失败）。
	fileID := walNumFromPath(path)
	encrypted := false
	if len(data) >= walHeaderLen && string(data[:8]) == walHeaderMagic {
		encrypted = true
		if c == nil {
			return 0, span, fmt.Errorf("%w: %s is encrypted", ErrEncryptionRequired, path)
		}
		box, ok := c.pick(binary.LittleEndian.Uint64(data[8:16]))
		if !ok {
			return 0, span, fmt.Errorf("%w: %s", ErrWrongKey, path)
		}
		c = box
		off, good = walHeaderLen, walHeaderLen
	} else if c != nil {
		// 加密模式遇到明文 WAL：拒绝启动，避免「重放明文后以为自己是加密库」。
		if len(data) > 0 {
			return 0, span, fmt.Errorf("%w: %s", ErrEncryptionRequired, path)
		}
	}
	bad := "" // 尾部停止的原因：short=长度越界（掉电半写），crc/decode=记录内容坏了
	for off+8 <= len(data) {
		want := binary.LittleEndian.Uint32(data[off : off+4])
		n := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		if n <= 0 || off+8+n > len(data) {
			bad = "short"
			break
		}
		payload := data[off+8 : off+8+n]
		if crc32.ChecksumIEEE(payload) != want {
			bad = "crc"
			break
		}
		if encrypted {
			plain, derr := c.open(payload, encAAD(fileID, int64(off)))
			if derr != nil {
				// 认证失败不是「残尾」，是数据被动过或密钥不对：不能当成正常截断吞掉。
				return 0, span, fmt.Errorf("%s: %w", path, derr)
			}
			payload = plain
		}
		ts, ops, err := decodeBatch(payload)
		if err != nil {
			bad = "decode"
			break
		}
		if cutoff > 0 && ts > cutoff {
			// 已越过时间点：这条及之后的批次都不属于这次恢复。
			// 注意不能把这里当成「残尾」去截断文件——这些记录是合法提交，只是「未来」。
			stoppedByCutoff = true
			break
		}
		for _, o := range ops {
			mem.put(internalKey{user: o.key, ts: ts}, o.val, o.del)
		}
		if ts > lastTs {
			lastTs = ts
		}
		if span.Batches == 0 || ts < span.Min {
			span.Min = ts
		}
		if ts > span.Max {
			span.Max = ts
		}
		span.Batches++
		off += 8 + n
		good = off
	}
	if good != len(data) && !stoppedByCutoff {
		// 坏了，但要先判断是「尾部残写」还是「中段损坏」。
		// 中段损坏时截断会把后面那些已经 fsync 过、上层认为成功的提交一起删掉，
		// 而且没有任何日志——之后所有「数据怎么少了」都查不出来。
		if pos, ok := hasIntactRecordAfter(data, good, c, fileID); ok {
			return lastTs, span, fmt.Errorf("%w: %s: 偏移 %d 处的记录损坏，但它之后偏移 %d 处仍有完整记录；"+
				"这是中段损坏，不是尾部残写。拒绝自动截断（会丢掉已提交数据）。"+
				"请备份该目录后人工确认：截掉 [%d,%d) 这段坏区再启动，或从备份/副本恢复",
				ErrWALCorrupt, path, good, pos, good, pos)
		}
		if bad == "crc" || bad == "decode" {
			// 长度合法但内容坏了 = 已经写完整的一条记录被损坏（位翻转/坏扇区）。
			// 它不是「没写完的尾巴」，丢掉的是可能已经 fsync 过、上层认为成功的提交，
			// 所以要留痕：出问题时能对上「某一刻少了一条」。
			logf("arc: %s: 尾部记录校验失败（丢弃 %d 字节），该条提交可能已丢失", path, len(data)-good)
		}
		if err := os.Truncate(path, int64(good)); err != nil {
			return lastTs, span, err
		}
	}
	return lastTs, span, nil
}

// logf 是诊断输出口。默认写标准库日志；测试可替换成收集器。
var logf = log.Printf

// ErrWALCorrupt 表示 WAL 在中段损坏：坏记录之后还有完整记录，
// 截断会丢已提交数据，所以拒绝启动。
var ErrWALCorrupt = errors.New("arc: wal corrupted in the middle")

// hasIntactRecordAfter 判断 data[from:] 里是否存在一条「长度合法 + CRC 通过 +
// 能解出合法批次」的完整记录。存在就意味着 from 处的损坏在中段。
//
// 逐字节滑动而不是按记录边界跳：损坏可能落在长度字段上，按记录头跳会直接跳飞。
// 只有长度合法时才做 CRC（翻一个字节时绝大多数位置的长度字段都越界），
// 所以一次真实损坏的扫描开销是 O(文件长度)，不是 O(长度 × payload)。
func hasIntactRecordAfter(data []byte, from int, c *cipherBox, fileID uint64) (int, bool) {
	for pos := from; pos+8 <= len(data); pos++ {
		want := binary.LittleEndian.Uint32(data[pos : pos+4])
		n := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		if n <= 0 || pos+8+n > len(data) {
			continue
		}
		payload := data[pos+8 : pos+8+n]
		if crc32.ChecksumIEEE(payload) != want {
			continue
		}
		if c != nil {
			// 加密 WAL 的 CRC 覆盖密文，解出来才能验批次结构。
			plain, err := c.open(payload, encAAD(fileID, int64(pos)))
			if err != nil {
				continue
			}
			payload = plain
		}
		if _, _, err := decodeBatch(payload); err != nil {
			continue
		}
		return pos, true
	}
	return 0, false
}

func decodeBatch(payload []byte) (uint64, []op, error) {
	ts, n := binary.Uvarint(payload)
	if n <= 0 {
		return 0, nil, fmt.Errorf("wal: bad ts")
	}
	payload = payload[n:]
	cnt, n := binary.Uvarint(payload)
	if n <= 0 {
		return 0, nil, fmt.Errorf("wal: bad count")
	}
	payload = payload[n:]
	ops := make([]op, 0, cnt)
	for i := uint64(0); i < cnt; i++ {
		kl, n := binary.Uvarint(payload)
		if n <= 0 || uint64(len(payload)) < uint64(n)+kl+1 {
			return 0, nil, fmt.Errorf("wal: bad key")
		}
		payload = payload[n:]
		key := string(payload[:kl])
		payload = payload[kl:]
		flag := payload[0]
		payload = payload[1:]
		var val []byte
		if flag == 1 {
			vl, n := binary.Uvarint(payload)
			if n <= 0 || uint64(len(payload)) < uint64(n)+vl {
				return 0, nil, fmt.Errorf("wal: bad value")
			}
			payload = payload[n:]
			val = append([]byte(nil), payload[:vl]...)
			payload = payload[vl:]
		}
		ops = append(ops, op{key: key, val: val, del: flag == 0})
	}
	return ts, ops, nil
}
