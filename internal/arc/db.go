package arc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// ErrNotFound 表示键在指定快照中不存在（或已删除）。
var ErrNotFound = errors.New("arc: key not found")

// Options 是引擎配置。零值字段会填入默认值。
type Options struct {
	Dir            string
	MemtableSize   int     // 内存表刷盘阈值（字节）
	SyncWrites     bool    // 每次提交是否 fsync WAL
	L0Trigger      int     // L0 文件数达到该值触发压实
	LevelSize      []int64 // L1 起各层容量阈值
	BlockCacheSize int64   // 块缓存上限（字节）；0=默认 64MB，负数=关闭
	// CompactBytesPerSec 限制压实写入速率（字节/秒），0 表示不限速。
	// 大批量导入时把压实压在磁盘带宽的某个比例内，避免读延迟被压实打满。
	CompactBytesPerSec int64
	// EncryptionKey 非空时整个实例静态加密（32 字节，AES-256-GCM）：
	// SST 块/索引/布隆、WAL 记录、向量段全部密文落盘。
	// 一旦启用，目录里的明文文件会让 Open 直接失败——必须先跑 `lidb -encrypt` 迁移。
	EncryptionKey []byte
	// EncryptionOldKeys 是只读旧钥（在线轮换期间）：读时按文件头 keyID 挑，
	// 写永远用 EncryptionKey。轮换完成、旧钥从参数里拿掉之后，库里就只剩一把钥。
	EncryptionOldKeys [][]byte
}

func (o Options) norm() Options {
	if o.MemtableSize <= 0 {
		o.MemtableSize = 4 << 20
	}
	if o.L0Trigger <= 0 {
		o.L0Trigger = 4
	}
	if len(o.LevelSize) == 0 {
		o.LevelSize = []int64{8 << 20, 64 << 20, 512 << 20}
	}
	if o.BlockCacheSize == 0 {
		o.BlockCacheSize = 64 << 20
	}
	return o
}

// DB 是一个 LSM 引擎实例：单进程内多读并发、写路径短临界区串行。
type DB struct {
	opts      Options
	writeMu   sync.Mutex // 串行化 WAL 追加与版本号分配
	flushMu   sync.Mutex
	compactMu sync.Mutex
	mu        sync.RWMutex // 保护 mem/imm/levels/man
	mem       *memtable
	imm       *memtable
	levels    [][]*sstReader
	man       manifest
	wal       *wal
	nextFile  atomic.Uint64
	cache     *blockCache
	crypt     *cipherBox
	closed    bool

	// 后台维护：刷盘与压实不再占用写线程，写入提交后立即返回。
	bgMu   sync.Mutex
	bgCh   chan struct{}
	stopCh chan struct{}
	bgWG   sync.WaitGroup
	bgErr  error

	compactions atomic.Uint64
	compactNano atomic.Int64
	compactOut  atomic.Int64 // 压实累计写出的 SST 字节数

	// 压实限速状态：按「已写字节 ÷ 速率」算出应耗时，追不上就 sleep。
	paceMu    sync.Mutex
	paceStart time.Time
	paceBytes int64
}

const sstPrefix = "sst-"

func sstPath(dir string, num uint64) string {
	return filepath.Join(dir, fmt.Sprintf("%s%06d.sst", sstPrefix, num))
}

// numFromPath 从 sst-000123.sst 解析出文件号。
func numFromPath(path string) uint64 {
	base := filepath.Base(path)
	var n uint64
	_, _ = fmt.Sscanf(base, "sst-%06d.sst", &n)
	return n
}

// fileIsEncryptedSST 只读 footer 的 magic 判断一个 SST 是否加密。
func fileIsEncryptedSST(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() < sstFooterEnc {
		return false
	}
	buf := make([]byte, 8)
	if _, err := f.ReadAt(buf, st.Size()-sstFooterEnc); err != nil {
		return false
	}
	return string(buf) == sstMagicEnc
}

// Open 打开或创建数据库目录，回放全部 WAL 并装载 SSTable。
func Open(dir string, opts Options) (*DB, error) {
	opts.Dir = dir
	opts = opts.norm()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	var crypt *cipherBox
	if len(opts.EncryptionKey) > 0 {
		c, err := newCipherBox(opts.EncryptionKey)
		if err != nil {
			return nil, err
		}
		if len(opts.EncryptionOldKeys) > 0 {
			if err := c.withOldKeys(opts.EncryptionOldKeys); err != nil {
				return nil, err
			}
		}
		crypt = c
	}
	d := &DB{opts: opts, mem: newMemtable(), cache: newBlockCache(opts.BlockCacheSize), crypt: crypt,
		bgCh: make(chan struct{}, 1), stopCh: make(chan struct{})}
	if err := d.loadManifest(); err != nil {
		return nil, err
	}
	d.nextFile.Store(d.man.NextFile)

	// 回放所有 WAL：崩溃可能发生在刷盘前后，全部回放可保证不丢数据。
	// 两种后缀都要找：加密升级时目录里可能同时存在旧 .log 与新 .enc，
	// 只 Glob 一种会让另一半数据静默消失，那比启动失败糟得多。
	plainWALs, err := filepath.Glob(filepath.Join(dir, "wal-*.log"))
	if err != nil {
		return nil, err
	}
	encWALs, err := filepath.Glob(filepath.Join(dir, "wal-*.enc"))
	if err != nil {
		return nil, err
	}
	if d.crypt != nil && len(plainWALs) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrEncryptionRequired, plainWALs[0])
	}
	if d.crypt == nil && len(encWALs) > 0 {
		return nil, fmt.Errorf("%w: %s is encrypted but no key given", ErrWrongKey, encWALs[0])
	}
	wals := append(plainWALs, encWALs...)
	sort.Strings(wals)
	var maxTs uint64
	for _, p := range wals {
		ts, err := replayWAL(p, d.mem, d.crypt)
		if err != nil {
			return nil, err
		}
		if ts > maxTs {
			maxTs = ts
		}
	}
	if maxTs > d.man.LastTs {
		d.man.LastTs = maxTs
	}

	// 装载各层 SSTable；manifest 未登记的文件（崩溃残留/压实中间产物）直接删除。
	d.levels = make([][]*sstReader, len(d.opts.LevelSize)+1)
	live := make(map[uint64]bool)
	var maxNum uint64
	for lvl, files := range d.man.Levels {
		if lvl >= len(d.levels) {
			return nil, fmt.Errorf("arc: manifest level %d exceeds configured levels", lvl)
		}
		for _, fm := range files {
			r, err := openSST(sstPath(dir, fm.Num), d.cache, d.crypt)
			if err != nil {
				return nil, err
			}
			r.smallest, r.largest = fm.Smallest, fm.Largest
			d.levels[lvl] = append(d.levels[lvl], r)
			live[fm.Num] = true
			if fm.Num > maxNum {
				maxNum = fm.Num
			}
		}
	}
	orphans, err := filepath.Glob(filepath.Join(dir, sstPrefix+"*.sst"))
	if err != nil {
		return nil, err
	}
	for _, p := range orphans {
		if !live[numFromPath(p)] {
			// 加密模式下先确认这真是个加密文件：若是明文残留，保留它并报错，
			// 让用户知道「这里有未迁移的数据」而不是把唯一副本删掉。
			if d.crypt != nil && !fileIsEncryptedSST(p) {
				return nil, fmt.Errorf("%w: %s", ErrEncryptionRequired, p)
			}
			_ = os.Remove(p)
		}
	}
	if maxNum+1 > d.nextFile.Load() {
		d.nextFile.Store(maxNum + 1)
	}

	// 开新 WAL 承接后续写入。
	num := d.nextFile.Add(1)
	w, err := openWAL(dir, num, opts.SyncWrites, d.crypt)
	if err != nil {
		return nil, err
	}
	d.wal = w
	if err := d.persist(); err != nil {
		return nil, err
	}
	// 回放出来的内存表必须先落成 SSTable 再删旧 WAL：
	// 否则这批数据只在内存里，下一次重启就凭空消失。
	if d.mem.size() > 0 {
		if err := d.flush(true); err != nil {
			return nil, err
		}
	}
	cur := d.wal.path
	for _, p := range wals {
		if p != cur {
			_ = os.Remove(p)
		}
	}
	d.bgWG.Add(1)
	go d.maintenance()
	// 开机就踢一次：重启前可能已经攒了 >= L0Trigger 个 L0 文件，
	// 若只等下一次 memtable 攒满 4MB 才唤醒维护，这段窗口里的读要吃满读放大。
	d.kick()
	return d, nil
}

// Close 关闭 WAL 与所有 SSTable 句柄；已提交数据在 WAL 中可恢复。
func (d *DB) Close() error {
	d.writeMu.Lock()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		d.writeMu.Unlock()
		return nil
	}
	d.closed = true
	close(d.stopCh)
	w := d.wal
	files := append([][]*sstReader(nil), d.levels...)
	d.mu.Unlock()
	d.writeMu.Unlock()

	d.bgWG.Wait()

	var firstErr error
	if w != nil {
		firstErr = w.close()
	}
	for _, lvl := range files {
		for _, r := range lvl {
			r.release()
		}
	}
	return firstErr
}

// Put 写入一个键值，返回提交后的版本号。
func (d *DB) Put(key string, val []byte) (uint64, error) {
	return d.write([]op{{key: key, val: val}})
}

// Delete 写入删除标记。
func (d *DB) Delete(key string) (uint64, error) {
	return d.write([]op{{key: key, del: true}})
}

// WriteBatch 原子写入一批操作（同一版本号、同一条 WAL 记录）。
func (d *DB) WriteBatch(puts map[string][]byte, deletes []string) (uint64, error) {
	ops := make([]op, 0, len(puts)+len(deletes))
	for k, v := range puts {
		ops = append(ops, op{key: k, val: v})
	}
	for _, k := range deletes {
		ops = append(ops, op{key: k, del: true})
	}
	if len(ops) == 0 {
		return d.LastTs(), nil
	}
	return d.write(ops)
}

func (d *DB) write(ops []op) (uint64, error) {
	d.writeMu.Lock()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		d.writeMu.Unlock()
		return 0, errors.New("arc: db closed")
	}
	ts := d.man.LastTs + 1
	w := d.wal
	d.mu.Unlock()

	target, err := w.append(ts, ops)
	if err != nil {
		d.writeMu.Unlock()
		return 0, err
	}

	size := func() int {
		d.mu.Lock()
		n := d.applyOps(ts, ops)
		d.man.LastTs = ts
		d.mu.Unlock()
		return n
	}()

	d.writeMu.Unlock()

	// 落盘放在放开 writeMu 之后：这期间别的写者可以继续追加，
	// 它们的请求会被同一次 fsync 顺带覆盖（组提交）。
	if err := w.syncAt(target); err != nil {
		return ts, err
	}

	d.afterCommit(size)
	return ts, nil
}

// applyOps 把一批操作写进内存表，返回提交后内存表的字节数。调用方必须持有 d.mu 写锁。
func (d *DB) applyOps(ts uint64, ops []op) int {
	for _, o := range ops {
		// 值必须拷贝：内存表会持有这片内存直到刷盘，调用方（比如复用一个缓冲区
		// 批量写入的上层）在返回后改写自己的切片就会污染已提交的数据。
		// -race 下这就是一次真实的数据竞争，不是测试写法问题。
		val := o.val
		if len(val) > 0 {
			val = append([]byte(nil), val...)
		}
		d.mem.put(internalKey{user: o.key, ts: ts}, val, o.del)
	}
	return d.mem.size()
}

// afterCommit 在提交完成后按内存表体积决定是否刷盘。内存表涨到两倍阈值时同步刷一次做背压。
func (d *DB) afterCommit(size int) {
	if size >= d.opts.MemtableSize {
		if size >= 2*d.opts.MemtableSize {
			if err := d.flush(false); err != nil {
				return
			}
			d.kick()
			return
		}
		d.kick()
	}
}

// kick 通知后台做一次维护；通道容量为 1，重复通知会被合并。
func (d *DB) kick() {
	select {
	case d.bgCh <- struct{}{}:
	default:
	}
}

// maintenance 是后台维护循环：一次唤醒里把刷盘与压实都推进到无活可干。
func (d *DB) maintenance() {
	defer d.bgWG.Done()
	for {
		select {
		case <-d.stopCh:
			return
		case <-d.bgCh:
			d.bgMu.Lock()
			if err := d.flush(false); err != nil {
				d.bgErr = err
			}
			if err := d.maybeCompact(); err != nil {
				d.bgErr = err
			}
			d.bgMu.Unlock()
		}
	}
}

// WaitIdle 等待后台维护排空，并顺手把当前内存表刷成 SSTable。
// 测试、检查点与关库前使用；正常写路径不调用它。
func (d *DB) WaitIdle() error {
	d.bgMu.Lock()
	defer d.bgMu.Unlock()
	if err := d.flush(true); err != nil {
		return err
	}
	if err := d.maybeCompact(); err != nil {
		return err
	}
	return d.bgErr
}

// Get 读取最新可见版本。
func (d *DB) Get(key string) ([]byte, error) {
	return d.get(key, d.LastTs())
}

// LastTs 返回最后提交序号（作为最新快照）。
func (d *DB) LastTs() uint64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.man.LastTs
}

// view 返回一份可安全使用的读视图：文件读者已加引用，用完必须调用 releaseView。
func (d *DB) view() (mem, imm *memtable, levels [][]*sstReader, release func()) {
	d.mu.RLock()
	mem, imm = d.mem, d.imm
	levels = make([][]*sstReader, len(d.levels))
	for i, rs := range d.levels {
		cp := make([]*sstReader, len(rs))
		for j, r := range rs {
			r.acquire()
			cp[j] = r
		}
		levels[i] = cp
	}
	d.mu.RUnlock()
	return mem, imm, levels, func() {
		for _, rs := range levels {
			for _, r := range rs {
				r.release()
			}
		}
	}
}

// get 在读锁内完成整条查找：锁只保护元数据，持锁期间做块读是可接受的，
// 换来的是每次点查只有一次 RLock，而不是对每个文件做一次引用计数。
func (d *DB) get(key string, ts uint64) ([]byte, error) {
	d.mu.RLock()
	mem, imm, levels := d.mem, d.imm, d.levels
	v, _, del, ok, err := lookup(mem, imm, levels, key, ts)
	d.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotFound
	}
	return pick(v, del)
}

// getV 返回可见版本的原始值与版本号（墓碑也返回，del=true），供条件写与 X-Arc-Ts 使用。
func (d *DB) getV(key string) (val []byte, ets uint64, del bool, err error) {
	d.mu.RLock()
	mem, imm, levels := d.mem, d.imm, d.levels
	v, ts, del, ok, err := lookup(mem, imm, levels, key, d.man.LastTs)
	d.mu.RUnlock()
	if err != nil {
		return nil, 0, false, err
	}
	if !ok {
		return nil, 0, false, ErrNotFound
	}
	if !del {
		v = append([]byte(nil), v...)
	}
	return v, ts, del, nil
}

// GetVersioned 读取键的值与版本号，不存在/墓碑返回 ErrNotFound。
func (d *DB) GetVersioned(key string) ([]byte, uint64, error) {
	v, ts, del, err := d.getV(key)
	if err != nil {
		return nil, 0, err
	}
	if del {
		return nil, 0, ErrNotFound
	}
	return v, ts, nil
}

// lookup 在给定视图（调用方负责持锁）里按快照序号查键。
// 顺序：内存表 → 不可变内存表 → L0（新到旧）→ L1+（区间不重叠，二分定位）。
func lookup(mem, imm *memtable, levels [][]*sstReader, key string, ts uint64) (val []byte, ets uint64, del, ok bool, err error) {
	if v, vts, del, ok := mem.getV(key, ts); ok {
		return v, vts, del, true, nil
	}
	if imm != nil {
		if v, vts, del, ok := imm.getV(key, ts); ok {
			return v, vts, del, true, nil
		}
	}
	for _, r := range levels[0] {
		v, vts, del, ok, err := r.getV(key, ts)
		if err != nil {
			return nil, 0, false, false, err
		}
		if ok {
			return v, vts, del, true, nil
		}
	}
	// L1+ 内文件按键区间有序且互不重叠，二分定位即可，不必逐个比较。
	for lvl := 1; lvl < len(levels); lvl++ {
		lvlFiles := levels[lvl]
		lo, hi := 0, len(lvlFiles)
		for lo < hi {
			mid := (lo + hi) / 2
			if lvlFiles[mid].largest < key {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo >= len(lvlFiles) || key < lvlFiles[lo].smallest {
			continue
		}
		v, vts, del, ok, err := lvlFiles[lo].getV(key, ts)
		if err != nil {
			return nil, 0, false, false, err
		}
		if ok {
			return v, vts, del, true, nil
		}
	}
	return nil, 0, false, false, nil
}

func pick(v []byte, del bool) ([]byte, error) {
	if del {
		return nil, ErrNotFound
	}
	out := make([]byte, len(v))
	copy(out, v)
	return out, nil
}

// flush 把内存表转成 L0 SSTable，并轮换 WAL。force 为 true 时忽略内存表阈值
// （Open 回放后的落盘、显式检查点都用它）。imm 非空期间不重复触发。
func (d *DB) flush(force bool) error {
	d.flushMu.Lock()
	defer d.flushMu.Unlock()

	d.writeMu.Lock()
	d.mu.Lock()
	if d.imm != nil || (!force && d.mem.size() < d.opts.MemtableSize) || d.closed {
		d.mu.Unlock()
		d.writeMu.Unlock()
		return nil
	}
	imm := d.mem
	d.imm = imm
	d.mem = newMemtable()
	oldWal := d.wal
	num := d.nextFile.Add(1)
	newWal, err := openWAL(d.opts.Dir, num, d.opts.SyncWrites, d.crypt)
	if err != nil {
		d.mem = imm
		d.imm = nil
		d.mu.Unlock()
		d.writeMu.Unlock()
		return err
	}
	d.wal = newWal
	d.mu.Unlock()
	d.writeMu.Unlock()

	files, metas, err := d.writeOutput(newMemIter(imm), 1<<62, false)
	if err != nil {
		return err
	}
	d.mu.Lock()
	if len(files) > 0 {
		d.levels[0] = append(files, d.levels[0]...)
		d.man.Levels[0] = append(metas, d.man.Levels[0]...)
	}
	d.imm = nil
	d.man.NextFile = d.nextFile.Load()
	err = d.persist()
	d.mu.Unlock()
	if err != nil {
		return err
	}
	_ = oldWal.close()
	_ = os.Remove(oldWal.path)
	return nil
}

func levelSize(rs []*sstReader) int64 {
	var n int64
	for _, r := range rs {
		n += r.size
	}
	return n
}

func fileOverlaps(r *sstReader, inputs []*sstReader) bool {
	for _, in := range inputs {
		if in.largest < r.smallest || r.largest < in.smallest {
			continue
		}
		return true
	}
	return false
}

// maybeCompact 逐层检查容量：L0 满则整层下沉，L1+ 超容量则每次只搬一个文件，
// 与下一层的重叠文件做流式归并，避免把整层数据物化到内存。
// levelScore 是一个层的「超限倍数」：>=1 表示该层需要压实。
// 用连续分数而不是「先到先压」，压实时总是挑最超限的层，避免小层反复压实而大层堆积。
func levelScore(lvl, files int, size, limit int64, l0Trigger int) float64 {
	if lvl == 0 {
		if l0Trigger <= 0 {
			return 0
		}
		return float64(files) / float64(l0Trigger)
	}
	if limit <= 0 {
		return 0
	}
	return float64(size) / float64(limit)
}

// paceDelay 计算为了把 total 字节按 rate 字节/秒的速率写出去，当前还应该额外等待多久。
// 纯函数，便于在测试里用固定时延验证限速算术，而不依赖真实时钟。
func paceDelay(total, rate int64, elapsed time.Duration) time.Duration {
	if rate <= 0 || total <= 0 {
		return 0
	}
	want := time.Duration(float64(total) / float64(rate) * float64(time.Second))
	if want <= elapsed {
		return 0
	}
	return want - elapsed
}

// throttle 按 CompactBytesPerSec 给压实输出限速。
func (d *DB) resetPace() {
	d.paceMu.Lock()
	d.paceStart = time.Time{}
	d.paceBytes = 0
	d.paceMu.Unlock()
}

func (d *DB) throttle(n int64) {
	rate := d.opts.CompactBytesPerSec
	if rate <= 0 || n <= 0 {
		return
	}
	d.paceMu.Lock()
	if d.paceStart.IsZero() {
		d.paceStart = time.Now()
	}
	d.paceBytes += n
	wait := paceDelay(d.paceBytes, rate, time.Since(d.paceStart))
	d.paceMu.Unlock()
	if wait > 0 {
		time.Sleep(wait)
	}
}

func (d *DB) maybeCompact() error {
	for {
		d.compactMu.Lock()
		d.mu.Lock()
		lvl, best := -1, 1.0
		for i := 0; i < len(d.levels)-1; i++ {
			if len(d.levels[i]) == 0 {
				continue
			}
			var limit int64
			if i > 0 {
				limit = d.opts.LevelSize[i-1]
			}
			sc := levelScore(i, len(d.levels[i]), levelSize(d.levels[i]), limit, d.opts.L0Trigger)
			if sc >= best {
				lvl, best = i, sc
			}
		}
		if lvl < 0 {
			d.mu.Unlock()
			d.compactMu.Unlock()
			d.resetPace() // 一轮压实结束后清零，空闲时间不能攒成下一轮的「带宽额度」
			return nil
		}
		var inputs []*sstReader
		if lvl == 0 {
			// L0 文件键区间互相重叠，必须整层一起下沉。
			inputs = append([]*sstReader(nil), d.levels[0]...)
		} else {
			// L1+ 内部不重叠，挑与下一层重叠量最小的文件下沉，减少写放大。
			inputs = []*sstReader{d.leastOverlapFile(lvl)}
		}
		var overlaps []*sstReader
		for _, r := range d.levels[lvl+1] {
			if fileOverlaps(r, inputs) {
				overlaps = append(overlaps, r)
			}
		}
		d.mu.Unlock()

		if err := d.compact(lvl, inputs, overlaps); err != nil {
			d.compactMu.Unlock()
			return err
		}
		d.compactMu.Unlock()
	}
}

// leastOverlapFile 在目标层里挑一个与下一层重叠字节最少的文件（调用方持 d.mu）。
// 重叠越小，这次压实要重写的下一层数据就越少，写放大越低。
func (d *DB) leastOverlapFile(lvl int) *sstReader {
	if len(d.levels[lvl]) == 1 || lvl+1 >= len(d.levels) {
		return d.levels[lvl][0]
	}
	best := d.levels[lvl][0]
	bestCost := int64(-1)
	for _, r := range d.levels[lvl] {
		var cost int64
		for _, n := range d.levels[lvl+1] {
			if !fileOverlaps(n, []*sstReader{r}) {
				continue
			}
			cost += n.size
		}
		if bestCost < 0 || cost < bestCost {
			best, bestCost = r, cost
		}
	}
	return best
}

type entryRec struct {
	k   internalKey
	val []byte
	del bool
}

// compact 把 lvl 层的若干文件与下一层的重叠文件流式归并，输出到下一层。
func (d *DB) compact(lvl int, inputs, overlaps []*sstReader) error {
	start := time.Now()
	all := make([]*sstReader, 0, len(inputs)+len(overlaps))
	all = append(all, inputs...)
	all = append(all, overlaps...)
	// 迭代器要跨越整个归并过程，先拿引用，避免期间被别的路径释放。
	for _, r := range all {
		r.acquire()
	}
	defer func() {
		for _, r := range all {
			r.release()
		}
	}()

	its := make([]iterator, 0, len(all))
	for _, r := range all {
		its = append(its, newSSTIter(r))
	}
	mi := newMergeIter(its, true)
	newFiles, newMetas, err := d.writeOutput(mi, d.splitSize(lvl), true)
	mi.close()
	if err != nil {
		return err
	}
	d.compactions.Add(1)
	d.compactNano.Add(time.Since(start).Nanoseconds())

	drop := func(rs []*sstReader) map[*sstReader]bool {
		m := make(map[*sstReader]bool, len(rs))
		for _, r := range rs {
			m[r] = true
		}
		return m
	}
	nums := func(rs []*sstReader) map[uint64]bool {
		m := make(map[uint64]bool, len(rs))
		for _, r := range rs {
			m[numFromPath(r.path)] = true
		}
		return m
	}
	inSet, ovSet := drop(inputs), drop(overlaps)
	inNums, ovNums := nums(inputs), nums(overlaps)

	d.mu.Lock()
	var kept []*sstReader
	for _, r := range d.levels[lvl] {
		if !inSet[r] {
			kept = append(kept, r)
		}
	}
	d.levels[lvl] = kept
	var keptNext []*sstReader
	for _, r := range d.levels[lvl+1] {
		if !ovSet[r] {
			keptNext = append(keptNext, r)
		}
	}
	d.levels[lvl+1] = append(keptNext, newFiles...)
	sortReaders(d.levels[lvl+1])

	var metas []fileMeta
	for _, m := range d.man.Levels[lvl] {
		if !inNums[m.Num] {
			metas = append(metas, m)
		}
	}
	d.man.Levels[lvl] = metas
	var nextMetas []fileMeta
	for _, m := range d.man.Levels[lvl+1] {
		if !ovNums[m.Num] {
			nextMetas = append(nextMetas, m)
		}
	}
	d.man.Levels[lvl+1] = append(nextMetas, newMetas...)
	sortMetas(d.man.Levels[lvl+1])
	d.man.NextFile = d.nextFile.Load()
	err = d.persist()
	d.mu.Unlock()
	if err != nil {
		return err
	}

	for _, r := range all {
		d.cache.drop(r.num)
		_ = os.Remove(r.path)
		r.release()
	}
	return nil
}

// splitSize 决定压实输出文件的切分粒度：太小导致文件碎，太大让后续压实粒度过粗。
func (d *DB) splitSize(lvl int) int64 {
	base := int64(8 << 20)
	if lvl < len(d.opts.LevelSize) {
		base = d.opts.LevelSize[lvl] / 4
	}
	if base < 64<<10 {
		base = 64 << 10
	}
	return base
}

func sortReaders(rs []*sstReader) {
	sort.Slice(rs, func(i, j int) bool { return rs[i].smallest < rs[j].smallest })
}

func sortMetas(ms []fileMeta) {
	sort.Slice(ms, func(i, j int) bool { return ms[i].Smallest < ms[j].Smallest })
}

// writeOutput 把一个有序迭代器按目标大小切成若干 SSTable，返回读者与元数据。
// 全程流式：同一时刻内存里只有一个输出块和一个读块。
// background 表示这次输出是后台压实（true）还是前台刷盘（false）。
// 只有后台压实该被限速：刷盘直接卡住写入方，给刷盘限速等于给写请求加延迟；
// 而 CompactOut 这个指标也只该统计压实流量，否则「压实写出多少」永远说不清。
func (d *DB) writeOutput(it iterator, target int64, background bool) ([]*sstReader, []fileMeta, error) {
	var (
		files []*sstReader
		metas []fileMeta
		w     *sstWriter
		num   uint64
		first string
		last  string
	)
	cleanup := func() {
		for _, r := range files {
			_ = r.f.Close()
		}
	}
	finish := func() error {
		if w == nil {
			return nil
		}
		size, err := w.finish()
		if err != nil {
			return err
		}
		r, err := openSST(sstPath(d.opts.Dir, num), d.cache, d.crypt)
		if err != nil {
			return err
		}
		r.smallest, r.largest = first, last
		if background {
			d.compactOut.Add(size)
			d.throttle(size)
		}
		files = append(files, r)
		metas = append(metas, fileMeta{Num: num, Size: size, Smallest: first, Largest: last})
		w = nil
		return nil
	}
	for it.valid() {
		e := it.entry()
		if w == nil {
			num = d.nextFile.Add(1)
			var err error
			w, err = newSSTWriter(sstPath(d.opts.Dir, num), d.crypt)
			if err != nil {
				cleanup()
				return nil, nil, err
			}
			first = e.k.user
		}
		if err := w.add(e.k, e.v, e.del); err != nil {
			cleanup()
			return nil, nil, err
		}
		last = e.k.user
		if w.off+int64(len(w.buf)) >= target {
			if err := finish(); err != nil {
				cleanup()
				return nil, nil, err
			}
		}
		if err := it.next(); err != nil {
			cleanup()
			return nil, nil, err
		}
	}
	if err := finish(); err != nil {
		cleanup()
		return nil, nil, err
	}
	return files, metas, nil
}
