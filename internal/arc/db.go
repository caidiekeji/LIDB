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

// ErrBackpressure 表示引擎当前不接受新的写：要么后台刷盘一直失败（bgErr），
// 要么内存表已经超过硬上限还没刷下去。调用方应当把请求挡回（HTTP 503 + Retry-After），
// 而不是排队等着——排队只会把内存吃光。
// ErrWALSyncFailed 表示 WAL fsync 失败：这一批写入已进内存表（对读可见）但没有
// 确认落盘。失败的 fsync 之后文件状态不可知，所以引擎进只读，直到重启。
// 这是**二义性**：调用方拿到错误，数据却可能已生效——必须让调用方知道，而不是
// 让它以为「写失败了」而去写别的值。
var ErrWALSyncFailed = errors.New("arc: wal fsync failed (writes are visible but not durable; engine is read-only until restart)")

var ErrBackpressure = errors.New("arc: write backpressure (flush failing or memtable over hard limit)")

// ErrFlushPending 表示一张不可变内存表正在等刷盘，此刻不能开始新的刷盘。
// 它被当作「暂时性」错误返回，而不是像旧版本那样返回 nil 假装成功。
var ErrFlushPending = errors.New("arc: flush already pending")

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
	// KeepVersions 是每个键至少保留的版本数（默认 3）。LSM 里同一个 key 被更新 N 次
	// 就会留下 N 个版本，旧版本不回收会让空间与扫描成本随「写入次数」而不是「行数」增长。
	// 1 表示只留最新版本，此时时间旅行读基本不可用（历史读会被明确拒绝）。
	KeepVersions int
	// HistoryWindow 是「历史版本至少保留多久」（默认 24h）。它是 discard 的安全边界：
	// 窗口内的版本一定还在，窗口外的版本可能已被回收。
	// 0 表示不保留历史（只留 KeepVersions 个版本），负数等价于 0。
	HistoryWindow time.Duration
	// EncryptionKey 非空时整个实例静态加密（32 字节，AES-256-GCM）：
	// SST 块/索引/布隆、WAL 记录、向量段全部密文落盘。
	// 一旦启用，目录里的明文文件会让 Open 直接失败——必须先跑 `lidb -encrypt` 迁移。
	EncryptionKey []byte
	// EncryptionOldKeys 是只读旧钥（在线轮换期间）：读时按文件头 keyID 挑，
	// 写永远用 EncryptionKey。轮换完成、旧钥从参数里拿掉之后，库里就只剩一把钥。
	EncryptionOldKeys [][]byte

	// ReadOnlyReplica 让本地写入口直接拒绝（从库模式）：从库的数据只能来自 apply，
	// 否则「从库比主库多一行」这种分裂在切换后无法解释。
	ReadOnlyReplica bool
	// SyncAck 在半同步复制模式下由上层提供：提交落盘后、返回调用方之前调用。
	// 返回错误表示「这条提交已持久化，但副本没有确认」，上层应把它报给调用方
	// （不能静默成功，也不能回滚——数据已经在 WAL 里了）。
	SyncAck func(ts uint64) error
	// ReplRetain 返回复制槽要求保留的最小 ts：flush 之后删旧 WAL 时，
	// 只要文件里还有 ts 大于它的记录就必须留着——否则慢从库永远追不上（报 gap 重建）。
	// nil 表示没有复制槽，按原逻辑立即删。主库可用 SetReplRetain 在运行期挂上。
	ReplRetain func() uint64

	// WALArchiveDir 非空时，每次 WAL 轮转、在删除旧文件前把它复制到该目录（PITR 的归档）。
	WALArchiveDir string
	// PITRCutoff > 0 表示这次 Open 是「恢复到一个时间点」：
	// 只应用提交序号 <= PITRCutoff 的批次，跳过之后的一切。
	PITRCutoff uint64
	// PITRArchiveDir 配合 PITRCutoff 使用：本地 WAL 回放完之后，再按序应用这里的归档。
	PITRArchiveDir string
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
	if o.KeepVersions <= 0 {
		o.KeepVersions = 3
	}
	if o.HistoryWindow == 0 {
		// 零值按默认窗口处理；要「完全不保留历史」必须显式给负数，
		// 否则一次配置遗漏就静默关掉了时间旅行读。
		o.HistoryWindow = 24 * time.Hour
	}
	if o.HistoryWindow < 0 {
		o.HistoryWindow = 0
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
	// syncErr 是「WAL fsync 失败」：数据已进内存表（对读可见），但没有确认落盘。
	// 一次 fsync 失败之后文件状态不可知，继续写会把「已确认成功」的范围搅乱，
	// 所以直接进只读，直到重启（重启靠 WAL 回放决定真相）。
	syncErr   error
	syncFails uint64
	// 快照停写统计：导出快照会短暂持 writeMu（所有提交被挡），必须可观测。
	snapCount    atomic.Uint64
	snapStallMs  atomic.Int64
	snapStallMax atomic.Int64
	// bgErr 是「致命到必须拒绝写」的后台错误：刷盘写不出 SST、MANIFEST 落不了盘。
	// 参照 RocksDB 的 Background Error Handling：这类错误默认把库切成只读，
	// 拒绝后续写，而不是继续收写然后假装刷盘成功。
	bgErr error
	// compactErr 是非致命错误：压实失败只影响空间与读放大，不影响正确性，
	// 所以记录并暴露，但不拒绝写。
	compactErr error
	// 刷盘失败后的指数退避：immRetryAt 之前不接受新的重试请求，
	// 避免磁盘持续故障时把 CPU 全烧在「重试-失败」上。
	immRetryAt time.Time
	flushFails uint64
	// walTs 是「目录里每个 WAL 文件的最大提交序号」：复制槽据此决定删不删。
	// 只在 Open 与刷盘清理时维护，受 d.mu 保护。
	walTs map[string]uint64
	// submitted 是「已经写进 WAL 的最大提交序号」。它比 man.LastTs 早一步：
	// write 里先 w.append（记录已可被 WALSince 读到）再 applyOps 推进 man.LastTs，
	// 两者之间有一个窗口。复制端点必须用 submitted 判「从库是否领先主库」——
	// 用 man.LastTs 会在这个窗口里误判，把正在追平的从库踢成 fatal
	// （实测：5 万条压测中从库追到 ts=199599 时主库 head 报 199598，从库直接退出）。
	// 只增不减，由 writeMu 串行化推进。
	submitted atomic.Uint64
	// replicaRO 是从库写闸（1=只读）。用原子量而不是 opts：提升主库要在线生效。
	replicaRO  atomic.Bool
	pitrReport *PITRReport
	// immTs 是当前 imm 里最后一条提交的序号；lastFlushedTs 是最近一次成功刷盘的序号。
	// 快照要用它来给副本贴「到了哪个点」的标签：写入口在换表时（持 writeMu + mu）取，
	// 这是唯一没有并发写插入的瞬间；刷盘成功后落成 lastFlushedTs。
	immTs         uint64
	lastFlushedTs uint64
	// retainWAL 是「SST 已写出、但 MANIFEST 还没落盘」期间不能删的 WAL。
	// 这些 WAL 里的记录上层认为已提交，删早了崩溃就丢数据。
	retainWAL []*wal
	// retryScheduled 防止后台重试定时器堆积。
	retryScheduled bool
	// failSSTWrite 仅用于测试：注入「写 SST 失败」，验证失败后不再假成功、
	// 写请求被背压挡回、恢复后能自动转回可写。
	failSSTWrite func() error

	// 版本回收：samples 是 ts→墙钟采样，用来把「历史窗口」换算成 ts 边界；
	// cursors 是活跃增量消费者的位置。两者都只是回收的兜底输入，
	// 丢失（重启后为空）只会让回收更保守。
	samples      []tsSample
	lastSampleAt int64
	cursorMu     sync.Mutex
	cursors      []changesCursor
	// bottomGCAt 是上一次底层自回收的时间，用来限流：
	// 底层全量重写有写放大，不能每次空闲都做一遍。
	bottomGCAt time.Time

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
	if opts.ReadOnlyReplica {
		d.replicaRO.Store(true)
	}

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
	cutoff := opts.PITRCutoff
	if cutoff > 0 && d.man.LastTs > cutoff {
		// 基线本身已经比目标新：SST 里已经有「未来」的版本，回放救不回来。
		// 这时只能换更早的基线快照，不能假装成功。
		return nil, fmt.Errorf("pitr: 目标序号 %d 早于基线目录已落盘的最后提交 %d；"+
			"请换一份更早的快照作为基线（sequence=%d 之后的数据在 SST 里，撤不掉）",
			cutoff, d.man.LastTs, cutoff)
	}
	var maxTs uint64
	d.walTs = make(map[string]uint64, len(wals))
	for _, p := range wals {
		ts, _, err := replayWALTo(p, d.mem, d.crypt, cutoff)
		if err != nil {
			return nil, err
		}
		d.walTs[p] = ts
		if ts > maxTs {
			maxTs = ts
		}
	}
	if cutoff > 0 && opts.PITRArchiveDir != "" {
		// 基线的边界是「MANIFEST 落盘的序号」与「本地 WAL 回放到的序号」中更大的那个：
		// 快照目录通常没有 WAL（快照前已刷盘），只看 WAL 会把基线当 0，缺口判定就失效。
		baseTs := d.man.LastTs
		if maxTs > baseTs {
			baseTs = maxTs
		}
		rep, err := d.replayArchive(opts.PITRArchiveDir, cutoff, baseTs)
		if err != nil {
			return nil, err
		}
		if rep.AppliedTs > maxTs {
			maxTs = rep.AppliedTs
		}
		d.pitrReport = &rep
	}
	if maxTs > d.man.LastTs {
		d.man.LastTs = maxTs
	}
	// 复制水位跟着 WAL 回放结果走：重启后复制端点报的 head 不能比盘上的记录小。
	d.submitted.Store(d.man.LastTs)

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
	// 删旧 WAL：数据已经落成 SST（上面 flush 过），本地重放不需要它们了。
	// 例外是复制槽：从库还没拿到的记录只存在于这些文件里，删了就是让从库去重建。
	cur := d.wal.path
	for _, p := range wals {
		if p == cur {
			continue
		}
		if d.mustRetainWAL(d.walTs[p], d.replRetainFloor()) {
			continue // 从库还需要这一段
		}
		_ = os.Remove(p)
		delete(d.walTs, p)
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

// WriteBatchNils 原子写入一批「只写键、不写值」的操作。
// 语义与 WriteBatch 完全一致（同一版本号、同一条 WAL 记录），
// 只是不让调用方为了 nil 值再复制一份 map —— 索引重建动辄几十万键，那一份拷贝就是几百 MB。
func (d *DB) WriteBatchNils(keys, deletes []string) (uint64, error) {
	ops := make([]op, 0, len(keys)+len(deletes))
	for _, k := range keys {
		ops = append(ops, op{key: k})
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
	if err := d.admitWriteLocked(); err != nil {
		d.mu.Unlock()
		d.writeMu.Unlock()
		return 0, err
	}
	ts := d.man.LastTs + 1
	w := d.wal
	d.mu.Unlock()

	target, err := w.append(ts, ops)
	if err != nil {
		d.writeMu.Unlock()
		return 0, err
	}
	// 记录已经进了 WAL（WALSince 立刻就能读到），先把复制水位推到这里。
	// 否则复制端点会用仍然落后的 man.LastTs 当 head，把追上来的从库判成「领先主库」。
	d.submitted.Store(ts)

	size := func() int {
		d.mu.Lock()
		n := d.applyOps(ts, ops)
		d.man.LastTs = ts
		d.sampleTsLocked(ts)
		d.mu.Unlock()
		return n
	}()

	d.writeMu.Unlock()

	// 落盘放在放开 writeMu 之后：这期间别的写者可以继续追加，
	// 它们的请求会被同一次 fsync 顺带覆盖（组提交）。
	if err := w.syncAt(target); err != nil {
		// 这一条已经 apply 到内存表（对读可见），但没确认落盘——调用方拿到错误时
		// 库里的状态是「可能生效、也可能重启后消失」。这种二义性只能靠停写消除：
		// 继续接受写入会让「哪些提交真的落了盘」彻底无法界定。
		d.mu.Lock()
		d.syncFails++
		if d.syncErr == nil {
			d.syncErr = err
		}
		d.mu.Unlock()
		return ts, fmt.Errorf("%w: %v (this commit is visible to readers but not confirmed durable; the engine now rejects writes until restart)", ErrWALSyncFailed, err)
	}

	// 半同步复制：本地已持久化，但副本没确认时把这件事报给调用方。
	// 数据不会回滚（已在 WAL 里），错误文案必须让调用方明白这一点，
	// 否则它会以为「写失败了，重试安全」——重试会写两次。
	if d.opts.SyncAck != nil {
		if aerr := d.opts.SyncAck(ts); aerr != nil {
			return ts, fmt.Errorf("%w: %v (this commit IS durable on the primary and visible to readers; retrying the same write will apply it twice)", ErrReplicaAckTimeout, aerr)
		}
	}

	d.afterCommit(size)
	return ts, nil
}

// admitWriteLocked 统一判定「现在能不能收写」。调用方必须持 d.mu 与 d.writeMu。
//   - bgErr 非空：后台刷盘或 MANIFEST 写不进去，继续收写只会把内存吃光，
//     然后在重启时一次性丢给 WAL 回放（RocksDB 同样把这类错误升级成只读）；
//   - 内存表超过 4 倍阈值：后台已经跟不上，必须真背压，而不是无限吃内存。
func (d *DB) admitWriteLocked() error {
	if err := d.replicaGate(); err != nil {
		return err
	}
	if d.syncErr != nil {
		return fmt.Errorf("%w: %v", ErrWALSyncFailed, d.syncErr)
	}
	if d.bgErr != nil {
		return fmt.Errorf("%w: %v", ErrBackpressure, d.bgErr)
	}
	if d.opts.MemtableSize > 0 && d.mem.size() >= 4*d.opts.MemtableSize {
		return fmt.Errorf("%w: memtable %d bytes >= hard limit %d",
			ErrBackpressure, d.mem.size(), 4*d.opts.MemtableSize)
	}
	return nil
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
			// 同步刷一次做背压。失败不再是「静默返回」：flush 内部已置 bgErr，
			// 下一次写会在入口被 ErrBackpressure 挡回。
			_ = d.flush(false)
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
			// flush 自己维护 bgErr 与退避，这里不重复设值。
			_ = d.flush(false)
			if err := d.maybeCompact(); err != nil {
				// 压实失败不影响正确性（数据还在，只是空间/读放大变差），
				// 所以只记录、不拒绝写；暴露在 /v2/ready 的告警字段里。
				d.mu.Lock()
				d.compactErr = err
				d.mu.Unlock()
			}
			// 最底层的自回收：普通压实再也碰不到这些文件，
			// 不回写一遍，沉底的墓碑与旧版本就永久占着空间。
			d.mu.RLock()
			due := time.Since(d.bottomGCAt) > time.Minute
			d.mu.RUnlock()
			if due {
				if err := d.compactBottom(); err != nil {
					d.mu.Lock()
					d.compactErr = err
					d.mu.Unlock()
				}
			}
			d.bgMu.Unlock()
		}
	}
}

// Ready 报告引擎是否可写。bgErr 非空（刷盘或 MANIFEST 写不进去）时不可写，
// 由 HTTP 层映射成 503 —— 存活探针用 /v2/health，就绪探针用 /v2/ready，
// 两者分开，避免「磁盘满了被 liveness 重启」这种自伤。
func (d *DB) Ready() error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return errors.New("arc: db closed")
	}
	if d.syncErr != nil {
		return fmt.Errorf("%w: %v", ErrWALSyncFailed, d.syncErr)
	}
	return d.bgErr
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
	// bgErr 受 d.mu 保护：flushImm 里是在持锁状态下改它的，
	// 这里直接裸读会被 -race 抓成真实竞争（WaitIdle 与写路径的同步背压刷盘并发）。
	d.mu.RLock()
	err := d.bgErr
	d.mu.RUnlock()
	return err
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

// SubmittedTs 返回「已经写进 WAL 的最大提交序号」，即复制流的上界。
//
// 它 ≥ LastTs：写路径先 append WAL 再 applyOps 推进 man.LastTs，这中间的窗口里
// 记录已经在 WAL 中（能被 WALSince 读到、也能被从库应用），但 LastTs 还没走。
// 任何「和 WAL 对比」的判断（复制端点判领先/落后、报 head）都必须用它；
// 读快照、快照边界仍是 LastTs——那条路径要的是「内存表和 SST 里都有的边界」。
func (d *DB) SubmittedTs() uint64 {
	m := d.LastTs()
	if s := d.submitted.Load(); s > m {
		return s
	}
	return m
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

// flush 把内存表转成 L0 SSTable，并轮换 WAL。force 为 true 时忽略内存表阈值与退避
// （Open 回放后的落盘、显式检查点都用它）。
//
// 失败语义（0.20.0 起）：
//   - 写 SST 失败 → 保留 imm、置 bgErr、按指数退避排一次重试，并返回错误。
//     旧实现这里直接 return err，而入口又因为 imm != nil 返回 nil，
//     导致刷盘永久空转、mem 一路涨到 OOM 且没有任何信号。
//   - MANIFEST 落盘失败 → SST 已写出但不能删 WAL（元数据没提交，重启要靠 WAL 回放），
//     同样置 bgErr。
func (d *DB) flush(force bool) error {
	d.flushMu.Lock()
	defer d.flushMu.Unlock()
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	return d.flushLocked(force)
}

// FlushAll 强制把当前内存表落成 SST，并推进 WAL 归档点，返回刷盘后的提交序号。
//
// 为什么需要它：PITR 的目标点受「归档目录覆盖到哪里」限制——归档发生在
// 「数据已落 SST、MANIFEST 已提交、要删旧 WAL」的那一刻，**活跃 WAL 段里的
// 最近写入还没进归档**。所以「恢复到 5 分钟前」之前，得先让归档追上现在，
// 否则 lidbctl pitr 会报「归档没覆盖到目标序号」。
func (d *DB) FlushAll() (uint64, error) {
	if err := d.flush(true); err != nil {
		return 0, err
	}
	return d.LastTs(), nil
}

// flushLocked 是 flush 的本体，**要求调用方已持 writeMu**（flushMu 由 flush 持）。
//
// 拆出来是为了快照：它需要在「停写的一段窗口」里把内存表清空并拿到确定的边界，
// 否则边界永远追不上写入口（等价于和写速度赛跑）。锁序与 flush 一致
// （flushMu → writeMu → mu），所以后台刷盘与快照不会互相等死。
func (d *DB) flushLocked(force bool) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	// 已有不可变表：这是「上次写 SST 失败后的重试」路径。
	// 退避未到就明确告诉调用方现在是背压，不能返回 nil 假装完成。
	if d.imm != nil {
		if !force && time.Now().Before(d.immRetryAt) {
			d.mu.Unlock()
			return ErrBackpressure
		}
		imm := d.imm
		ts := d.immTs
		d.mu.Unlock()
		return d.flushImm(imm, ts)
	}
	if !force && d.mem.size() < d.opts.MemtableSize {
		d.mu.Unlock()
		return nil
	}
	imm := d.mem
	d.imm = imm
	// 换表这一瞬持着 writeMu + mu：没有写在这一刻并发提交，所以 man.LastTs
	// 正好是「进 imm 的最后一条」的序号。刷盘成功后它就是这份数据的边界。
	d.immTs = d.man.LastTs
	d.mem = newMemtable()
	oldWal := d.wal
	num := d.nextFile.Add(1)
	newWal, err := openWAL(d.opts.Dir, num, d.opts.SyncWrites, d.crypt)
	if err != nil {
		// 连新 WAL 都开不出来：把内存表放回原位，数据还在旧 WAL 里，没丢。
		d.mem = imm
		d.imm = nil
		d.mu.Unlock()
		return err
	}
	d.wal = newWal
	// 旧 WAL 不能立刻删：它的记录还没进任何被 MANIFEST 引用的 SST。
	d.retainWAL = append(d.retainWAL, oldWal)
	ts := d.immTs
	d.mu.Unlock()
	return d.flushImm(imm, ts)
}

// flushImm 把一张不可变内存表写成 SSTable 并提交元数据。ts 是这张表里最后一条提交的序号。
// 失败时保持 d.imm 不变，调用方（后台重试 / WaitIdle）可以再来一次。
func (d *DB) flushImm(imm *memtable, ts uint64) error {
	if d.failSSTWrite != nil {
		if err := d.failSSTWrite(); err != nil {
			d.noteFatal(err)
			return err
		}
	}
	files, metas, err := d.writeOutput(newMemIter(imm), 1<<62, false)
	if err != nil {
		d.noteFatal(err)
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
	var stale []*wal
	if err == nil {
		// 元数据已落盘，旧 WAL 里的记录都在 L0 里了，这时才能删。
		stale = d.retainWAL
		d.retainWAL = nil
		if ts > d.lastFlushedTs {
			d.lastFlushedTs = ts
		}
		d.bgErr = nil
		d.flushFails = 0
		d.immRetryAt = time.Time{}
	} else {
		d.bgErr = err
		d.flushFails++
		d.immRetryAt = time.Now().Add(d.backoffLocked())
	}
	d.mu.Unlock()

	// 复制槽要求保留的 WAL 不能删：从库还没拿到的记录只在这里。
	// 判断按文件内最大 ts 做，保守但不会误删（宁可多留一段，也不让从库报 gap）。
	floor := d.replRetainFloor()
	d.mu.Lock()
	for _, w := range stale {
		maxTs := w.maxTs()
		_ = w.close()
		if d.mustRetainWAL(maxTs, floor) {
			d.walTs[w.path] = maxTs // 留着给从库读
			continue
		}
		d.archiveWAL(w.path)
		_ = os.Remove(w.path)
		delete(d.walTs, w.path)
	}
	d.mu.Unlock()
	d.gcWAL(floor)
	if err != nil {
		d.scheduleRetry()
	}
	return err
}

// gcWAL 删掉已经全部落到复制槽水位以下的旧 WAL。
// 每次刷盘都调一次：一是回收重启遗留的文件，二是从库追上之后把保留的段落掉。
func (d *DB) gcWAL(floor uint64) {
	if floor == 0 || len(d.walTs) == 0 {
		return
	}
	d.mu.Lock()
	cur := ""
	if d.wal != nil {
		cur = d.wal.path
	}
	var drop []string
	for p, ts := range d.walTs {
		if p == cur || ts > floor {
			continue
		}
		drop = append(drop, p)
	}
	for _, p := range drop {
		delete(d.walTs, p)
	}
	d.mu.Unlock()
	for _, p := range drop {
		_ = os.Remove(p)
	}
}

// noteFatal 记录一个「必须拒绝写」的后台错误，并按指数退避排一次重试。
func (d *DB) noteFatal(err error) {
	d.mu.Lock()
	d.bgErr = err
	d.flushFails++
	d.immRetryAt = time.Now().Add(d.backoffLocked())
	d.mu.Unlock()
	d.scheduleRetry()
}

// backoffLocked：200ms 起、每次翻倍、5s 封顶。调用方必须持 d.mu。
func (d *DB) backoffLocked() time.Duration {
	n := d.flushFails
	if n > 5 {
		n = 5
	}
	d2 := 200 * time.Millisecond << n
	if d2 > 5*time.Second {
		d2 = 5 * time.Second
	}
	return d2
}

// scheduleRetry 安排一次后台重试。只排一个，避免磁盘持续故障时定时器堆积。
func (d *DB) scheduleRetry() {
	d.mu.Lock()
	if d.retryScheduled || d.closed {
		d.mu.Unlock()
		return
	}
	d.retryScheduled = true
	wait := time.Until(d.immRetryAt)
	d.mu.Unlock()
	if wait < 20*time.Millisecond {
		wait = 20 * time.Millisecond
	}
	time.AfterFunc(wait, func() {
		d.mu.Lock()
		d.retryScheduled = false
		d.mu.Unlock()
		d.kick()
	})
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

// overlappingClosure 返回下一层里必须一起参与本次压实的文件：
// 先取与 inputs 相交的文件，再把被这段键区间「夹住」的文件一并纳入，直到区间不再扩张。
//
// 为什么必须做区间闭包：L0 里两个文件的键区间可以不连续（例如 63=[k00000..k00350]
// 与 61=[k00762..k00799]），而下一层恰好在 [k00400..k00761] 上有若干文件。
// 只按「与某个 input 相交」挑文件，这三段互不相交，可归并输出的新文件首末键却从
// k00000 跨到 k00799 —— 新文件的键区间把下一层那几个文件整个盖住，层内出现区间重叠。
// 读路径对 L1+ 假定层内不重叠（按区间定位单个文件），一旦重叠就只查到其中一个文件，
// 表现为「重启后一批键凭空消失」。实测 TestReopenAfterCompaction 约 1/40 概率丢 78 个键。
// RocksDB 的 Compaction 同样把 input_level+1 的全部重叠文件算作 inputs，理由一样。
func overlappingClosure(inputs, next []*sstReader) []*sstReader {
	if len(inputs) == 0 {
		return nil
	}
	lo, hi := inputs[0].smallest, inputs[0].largest
	if hi < lo {
		lo, hi = hi, lo
	}
	for _, r := range inputs[1:] {
		if r.smallest < lo {
			lo = r.smallest
		}
		if r.largest > hi {
			hi = r.largest
		}
	}
	var out []*sstReader
	taken := make(map[*sstReader]bool, len(next))
	for {
		grew := false
		for _, r := range next {
			if taken[r] {
				continue
			}
			if r.largest < lo || hi < r.smallest {
				continue
			}
			taken[r] = true
			out = append(out, r)
			if r.smallest < lo {
				lo = r.smallest
			}
			if r.largest > hi {
				hi = r.largest
			}
			grew = true
		}
		if !grew {
			return out
		}
	}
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
		overlaps := overlappingClosure(inputs, d.levels[lvl+1])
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
	return d.compactTo(lvl, lvl+1, inputs, overlaps)
}

// compactTo 是 compact 的通用形式。target == lvl 时表示「原地重写同一层」，
// 用于最底层的自回收（RocksDB 的 bottommost_level_compaction）：
// 底层文件不再参与普通压实，如果只在普通压实里回收，
// 已经沉到最底层的墓碑与旧版本就永远没有机会被删。
func (d *DB) compactTo(lvl, target int, inputs, overlaps []*sstReader) error {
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
	// 回收边界在写锁里算一次：cut 依赖 LastTs、采样表和消费者水位，
	// 三者都在 d.mu 保护下，放开锁再读会拿到互相不一致的值。
	d.mu.RLock()
	var gc *gcPlan
	if cut := d.reclaimPointLocked(); cut > 0 && cut >= d.man.EarliestTs {
		gc = &gcPlan{Cut: cut, Keep: d.opts.KeepVersions, Bottom: target == len(d.levels)-1}
	}
	d.mu.RUnlock()
	newFiles, newMetas, err := d.writeOutputGC(mi, d.splitSize(lvl), true, gc)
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
	// 先把两层原本的内容取出来：原地重写（target == lvl）时下面两次过滤
	// 会读到同一份被改写的切片，必须先快照。
	var kept, keptNext []*sstReader
	for _, r := range d.levels[lvl] {
		if !inSet[r] {
			kept = append(kept, r)
		}
	}
	if target != lvl {
		for _, r := range d.levels[target] {
			if !ovSet[r] {
				keptNext = append(keptNext, r)
			}
		}
		d.levels[lvl] = kept
		d.levels[target] = append(keptNext, newFiles...)
	} else {
		// 原地重写：inputs 就是这一层的全部输入，替换掉即可。
		// 这里若再按 overlaps 过滤一次，会把已经被删掉的旧文件留在层里。
		d.levels[lvl] = append(kept, newFiles...)
	}
	sortReaders(d.levels[target])

	var metas []fileMeta
	for _, m := range d.man.Levels[lvl] {
		if !inNums[m.Num] {
			metas = append(metas, m)
		}
	}
	var nextMetas []fileMeta
	if target != lvl {
		for _, m := range d.man.Levels[target] {
			if !ovNums[m.Num] {
				nextMetas = append(nextMetas, m)
			}
		}
		d.man.Levels[lvl] = metas
		d.man.Levels[target] = append(nextMetas, newMetas...)
	} else {
		d.man.Levels[lvl] = append(metas, newMetas...)
	}
	sortMetas(d.man.Levels[target])
	d.man.NextFile = d.nextFile.Load()
	if gc != nil && gc.Dropped > 0 && gc.Cut > d.man.EarliestTs {
		// 只要有版本被丢（哪一层都一样），「<= Cut 的历史完整」就不成立了，
		// 必须对读路径如实宣告，否则历史读会安静地少几行。
		d.man.EarliestTs = gc.Cut
	}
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

// compactBottom 原地重写最底层，把已经沉底、再也不会参与普通压实的
// 墓碑与旧版本回收掉。调用方不需要持锁。
func (d *DB) compactBottom() error {
	last := len(d.levels) - 1
	d.compactMu.Lock()
	d.mu.RLock()
	cut := d.reclaimPointLocked()
	empty := len(d.levels[last]) == 0
	d.mu.RUnlock()
	if empty || cut == 0 || cut <= d.EarliestTs() {
		d.compactMu.Unlock()
		return nil
	}
	d.mu.RLock()
	inputs := append([]*sstReader(nil), d.levels[last]...)
	d.mu.RUnlock()
	err := d.compactTo(last, last, inputs, nil)
	d.compactMu.Unlock()
	if err == nil {
		d.mu.Lock()
		d.bottomGCAt = time.Now()
		d.mu.Unlock()
	}
	return err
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
	return d.writeOutputGC(it, target, background, nil)
}

// writeOutputGC 同 writeOutput，但可以顺手回收旧版本与墓碑（gc != nil）。
func (d *DB) writeOutputGC(it iterator, target int64, background bool, gc *gcPlan) ([]*sstReader, []fileMeta, error) {
	var (
		files   []*sstReader
		metas   []fileMeta
		w       *sstWriter
		num     uint64
		first   string
		last    string
		cur     string // 当前 user key（用于按 key 计保留版本数）
		seen    int    // 当前 key 已输出的版本数
		oldSeen int    // 当前 key 已输出的「ts < Cut」版本数（配额只算历史版本）
		dead    bool   // 当前 key 已判定整体消失（底层过窗墓碑）
		dropped int64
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
		if gc != nil {
			if e.k.user != cur {
				cur, seen, oldSeen, dead = e.k.user, 0, 0, false
			}
			drop := false
			switch {
			case dead:
				// 底层墓碑已经把这个 key 之前的所有版本一起埋了，后面的一律不写。
				drop = true
			case e.k.ts < gc.Cut:
				keep := gc.Keep
				if gc.Bottom {
					// 最底层：该 key 在整个库里只剩这一份，按最小配额处理，
					// 否则下一代压实还得再搬一遍这些注定要被丢的旧版本。
					keep = 1
				}
				// 配额只数「ts < Cut 的版本」，且最新那一版已经占了 1 个位。
				// 关键：配额至少为 1——第一个 ts < Cut 的版本是「历史上界版本」，
				// EarliestTs(= Cut) 处的读要的是「ts <= Cut 的最新一版」，就是它。
				// 原来用 seen（含 ts >= Cut 的版本）做配额，热点键在窗口内改够 Keep 次
				// 之后边界版本就被挤掉，ts == EarliestTs 的读变成 key not found——
				// 那是错答案，不是 history_unavailable。
				quota := keep - 1
				if quota < 1 {
					quota = 1
				}
				if oldSeen >= quota {
					drop = true
				} else {
					oldSeen++
				}
			case gc.Bottom && e.del && e.k.ts <= gc.Cut:
				// 墓碑要多留一格：ts == Cut 的那一个还能被读到（EarliestTs 之内的历史保证可读），
				// 而在 Cut 处的墓碑读出来就是「不存在」，把它删掉语义完全等价，
				// 删掉之后空间才真正还回去。前提是它遮蔽的数据也一起丢（dead）。
				if seen == 0 {
					dead, drop = true, true
				} else {
					drop = true
				}
			}
			if drop {
				dropped++
				if err := it.next(); err != nil {
					cleanup()
					return nil, nil, err
				}
				continue
			}
			seen++
		}
		// 切分点必须落在 user key 边界上：同一个 key 的多个版本被切到两个文件里，
		// 「底层某个文件持有该 key 的全部版本」这个前提就不成立，
		// 丢墓碑会丢出「删掉的数据复活」。宁可文件略大于 target。
		//
		// 判断必须发生在写入当前行**之前**：finish() 用 last 作为文件的 largest，
		// 如果先写再判断，largest 会被写成新文件的第一个 key，而那个 key 不在这个文件里，
		// 点查按 index 二分会跳到错误的文件，表现为「重开后随机丢 key」。
		if w != nil && e.k.user != last && w.off+int64(len(w.buf)) >= target {
			if err := finish(); err != nil {
				cleanup()
				return nil, nil, err
			}
		}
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
		if err := it.next(); err != nil {
			cleanup()
			return nil, nil, err
		}
	}
	if err := finish(); err != nil {
		cleanup()
		return nil, nil, err
	}
	if gc != nil {
		gc.Dropped = dropped
	}
	return files, metas, nil
}
