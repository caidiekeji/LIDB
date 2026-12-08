package arc

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// wal 是追加写的预写日志：每条记录是 [crc32(4)][len(4)][payload]。
// 恢复时遇到长度越界或校验失败即视为尾部残写，截断到最后一个完整记录。
type wal struct {
	f    *os.File
	path string
	sync bool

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

func walPath(dir string, num uint64) string {
	return filepath.Join(dir, fmt.Sprintf("wal-%06d.log", num))
}

func openWAL(dir string, num uint64, syncWrites bool) (*wal, error) {
	path := walPath(dir, num)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &wal{f: f, path: path, sync: syncWrites}, nil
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
func (w *wal) append(ts uint64, ops []op) (int64, error) {
	payload := encodeBatch(ts, ops)
	rec := make([]byte, 8+len(payload))
	binary.LittleEndian.PutUint32(rec[0:4], crc32.ChecksumIEEE(payload))
	binary.LittleEndian.PutUint32(rec[4:8], uint32(len(payload)))
	copy(rec[8:], payload)

	w.mu.Lock()
	n, err := w.f.Write(rec)
	w.off += int64(n)
	target := w.off
	w.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return target, nil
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
			err = w.f.Sync()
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
func replayWAL(path string, mem *memtable) (lastTs uint64, err error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	defer f.Close()

	data, err := io.ReadAll(bufio.NewReader(f))
	if err != nil {
		return 0, err
	}
	off := 0
	good := 0
	for off+8 <= len(data) {
		want := binary.LittleEndian.Uint32(data[off : off+4])
		n := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		if n <= 0 || off+8+n > len(data) {
			break
		}
		payload := data[off+8 : off+8+n]
		if crc32.ChecksumIEEE(payload) != want {
			break
		}
		ts, ops, err := decodeBatch(payload)
		if err != nil {
			break
		}
		for _, o := range ops {
			mem.put(internalKey{user: o.key, ts: ts}, o.val, o.del)
		}
		if ts > lastTs {
			lastTs = ts
		}
		off += 8 + n
		good = off
	}
	if good != len(data) {
		if err := os.Truncate(path, int64(good)); err != nil {
			return lastTs, err
		}
	}
	return lastTs, nil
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
