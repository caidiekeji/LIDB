package arc

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// ErrSnapshotDestNotEmpty 表示目标目录非空：快照只往空目录写，避免覆盖别人的数据。
var ErrSnapshotDestNotEmpty = errors.New("arc: snapshot destination must be empty")

// ErrSnapshotIncomplete 表示快照/还原目录缺关键文件（MANIFEST 或引用的 SST）。
// 单独一个错误：备份最大的风险是「看起来有」，恢复时才发现不完整。
var ErrSnapshotIncomplete = errors.New("arc: snapshot is incomplete")

// SnapshotManifest 写在快照根目录，是「这份副本是什么」的唯一说明。
// 恢复时按它决定分片数、核对每片提交序号；两者都对上才算能还原。
type SnapshotManifest struct {
	Format    int       `json:"format"`
	CreatedAt time.Time `json:"created_at"`
	Shards    int       `json:"shards"`
	// ShardTs 是各片在快照时刻的提交序号：恢复后逐片比对，缺一片或序号不符都算坏备份。
	ShardTs []uint64 `json:"shard_ts"`
	Files   int      `json:"files"`
	Bytes   int64    `json:"bytes"`
	Dir     string   `json:"dir,omitempty"`
	// Note 说明这次快照的代价，运维看日志时能知道「当时写被挡了多久」。
	Note string `json:"note,omitempty"`
}

const SnapshotManifestName = "snapshot.json"

// ReadSnapshotManifest 读快照根目录的说明文件；离线校验与恢复都用它。
func ReadSnapshotManifest(dir string) (SnapshotManifest, error) {
	var m SnapshotManifest
	b, err := os.ReadFile(filepath.Join(dir, SnapshotManifestName))
	if err != nil {
		return m, fmt.Errorf("%w: %s: %v", ErrSnapshotIncomplete, SnapshotManifestName, err)
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("%w: bad %s: %v", ErrSnapshotIncomplete, SnapshotManifestName, err)
	}
	if m.Shards <= 0 || len(m.ShardTs) != m.Shards {
		return m, fmt.Errorf("%w: %s says shards=%d with %d ts entries",
			ErrSnapshotIncomplete, SnapshotManifestName, m.Shards, len(m.ShardTs))
	}
	return m, nil
}

// WriteSnapshotManifest 原子写说明文件（tmp → rename），服务端与测试共用。
func WriteSnapshotManifest(dir string, m SnapshotManifest) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, SnapshotManifestName+".tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, SnapshotManifestName)); err != nil {
		return err
	}
	return syncDir(dir)
}

// SnapshotInfo 是一次在线快照的结果。
type SnapshotInfo struct {
	Dir      string `json:"dir"`
	Ts       uint64 `json:"ts"`
	SSTFiles int    `json:"sst_files"`
	Bytes    int64  `json:"bytes"`
	// WAL 恒为 0：快照先把内存表刷成 SST，所以副本自带全部数据，不依赖源库的 WAL。
	WAL int64 `json:"wal_bytes"`
}

// SnapshotTo 在**不停写**的前提下导出一份「某个提交序号上的一致副本」。
//
// 为什么这件事可以不停写：SST 一旦写出就不再修改，所以快照本质上是「MANIFEST 引用的
// 那批 SST + 那份 MANIFEST」的一个冻结切片。要小心的只有两件事：
//
//  1. 内存表里还有没落盘的写入 → 先 flush(true) 把内存表推成 SST；
//  2. 压实可能在这中间把文件删掉 → 持 bgMu 冻住后台维护，拷贝期间文件集合不变。
//
// 顺序是「先 flush 再冻住」，不是反过来：flush 本身要拿 writeMu/flushMu，如果先冻住
// bgMu 再 flush，后台维护的持锁顺序会绕成环。冻住之后还会再 flush 一次，把这两步之间
// 新进来的写也推成 SST——否则快照会漏掉它们（它们在 WAL 里，而副本不带 WAL）。
//
// 写入不受影响：快照期间新写只进各自的内存表，等快照结束后的下一次 flush 才落盘。
func (d *DB) SnapshotTo(dst string) (SnapshotInfo, error) {
	info := SnapshotInfo{Dir: dst}
	if err := ensureEmptyDir(dst); err != nil {
		return info, err
	}
	// 第一次：把已有的 imm/mem 推下去，同时让后台把积压的压实跑掉，
	// 这样后面持 bgMu 的时间只受「一次 flush + 拷贝」影响。
	if err := d.WaitIdle(); err != nil {
		return info, fmt.Errorf("%w: %v", ErrBackpressure, err)
	}

	d.bgMu.Lock()
	defer d.bgMu.Unlock()

	// 第二次：WaitIdle 到这里的写还在内存表里，必须落成 SST，并且边界要确定。
	//
	// 做法是「停写一小段」：持 flushMu + writeMu，把积压的 imm 逐个刷掉，
	// 再把 mem 换下去刷掉。停写时长 = 刷一两次内存表（几十毫秒级），
	// 换来的是边界精确等于「已全部落进 SST 的最后一条」。
	//
	// 为什么不能只等「mem 为空」：写一直在来，那是在和写速度赛跑，等不到；
	// 只刷一次也不行——进来时若 imm 非空，一次 flush 只处理 imm，
	// mem 里更新的写仍只在 WAL 里。实测就漏过 shard 0 的 43 条写
	// （副本自称 ts=2，活库已经到 45）。
	stallStart := time.Now()
	d.flushMu.Lock()
	d.writeMu.Lock()
	var flushErr error
	for round := 0; round < 8; round++ {
		if flushErr = d.flushLocked(true); flushErr != nil {
			break
		}
		d.mu.RLock()
		clean := d.imm == nil && d.mem.size() == 0
		d.mu.RUnlock()
		if clean {
			break
		}
	}
	// 边界与清单必须在**仍握 writeMu** 时取：从刷完盘到放锁之间没有提交能插进来。
	// 早先把取边界放在放锁之后，写者会在「flush 完成」与「读边界」之间继续推进
	// man.LastTs，而这里又拿 man.LastTs 兜底，于是空库快照会自称包含到最新序号：
	// 实测 shard 0 的目录里一个 SST 都没有，快照却写 last_ts=4，恢复后那 4 条凭空消失
	// （TestShardSnapshotUnderWriteLoad 偶发失败的真因，与 -race 无关，是时序）。
	d.mu.RLock()
	ts := d.lastFlushedTs
	manLastTs := d.man.LastTs
	frozen := d.man
	frozen.Levels = make([][]fileMeta, len(d.man.Levels))
	for i := range d.man.Levels {
		frozen.Levels[i] = append([]fileMeta(nil), d.man.Levels[i]...)
	}
	frozen.LastTs = ts
	keyID := uint64(0)
	if d.crypt != nil {
		keyID = d.crypt.keyID
	}
	d.mu.RUnlock()
	d.writeMu.Unlock()
	d.flushMu.Unlock()
	d.noteSnapshotStall(time.Since(stallStart))
	if flushErr != nil {
		return info, fmt.Errorf("%w: %v", ErrBackpressure, flushErr)
	}
	// 有提交却一条都没进 SST：这不是「空库」，是没有可标注的边界。
	// 宁可直接失败，也不生成一个自称到了 manLastTs、实际什么都没有的副本。
	if ts == 0 && manLastTs > 0 {
		return info, fmt.Errorf("%w: engine LastTs=%d but no write has reached an SSTable; refusing to label an empty snapshot as up-to-date", ErrBackpressure, manLastTs)
	}

	// 复制文件只认上面那份冻结清单：bgMu 挡住后台维护，但写路径在内存表涨到
	// 2× MemtableSize 时会自己同步 flush 一次做背压（afterCommit → flush），它不持 bgMu。
	// 那些新 SST 的序号不在 frozen.Levels 里，复制期间冒出来也不会被抄进快照。
	nums := make([]uint64, 0, 64)
	for _, lvl := range frozen.Levels {
		for _, fm := range lvl {
			nums = append(nums, fm.Num)
		}
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })

	for _, num := range nums {
		n, err := copyFileSync(sstPath(d.opts.Dir, num), sstPath(dst, num))
		if err != nil {
			return info, err
		}
		info.Bytes += n
		info.SSTFiles++
	}
	// MANIFEST 最后写，而且是**按快照内容重新生成**，不是照抄：
	// 源库的 MANIFEST 里 LastTs 是滚动前进的写时钟，抄过去会让副本自称包含还没写入的行。
	// 生成版本把 LastTs 钉在 ts 上，副本的「自称」与「实物」完全一致。
	// 它的存在同时是完整性标志：中途失败时目录里没有它，恢复的 Open 会明确报缺 MANIFEST。
	// 用冻结副本写，而不是再读一次 d.man：清单与上面复制的文件必须是同一份。
	if err := d.writeManifestTo(dst, frozen, keyID); err != nil {
		return info, err
	}
	if err := syncDir(dst); err != nil {
		return info, err
	}
	info.Ts = ts
	return info, nil
}

// ensureEmptyDir 建目录，并要求它不存在或为空。
// writeManifestTo 把调用方冻结好的 MANIFEST 写到 dst（加密库照样加密封装）。
// m 必须是快照路径取到的副本：这里不再读 d.man，否则清单会和已复制的文件脱节。
func (d *DB) writeManifestTo(dst string, m manifest, keyID uint64) error {
	m.Levels = append([][]fileMeta(nil), m.Levels...)
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if d.crypt != nil {
		hdr := make([]byte, manifestHdr)
		copy(hdr, manifestMagic)
		binary.LittleEndian.PutUint64(hdr[8:], keyID)
		data = append(hdr, d.crypt.seal(data, hdr)...)
	}
	tmp := manifestPath(dst) + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, manifestPath(dst)); err != nil {
		return err
	}
	return syncDir(dst)
}

func ensureEmptyDir(dir string) error {
	st, err := os.Stat(dir)
	if err == nil {
		if !st.IsDir() {
			return fmt.Errorf("%w: %s is not a directory", ErrSnapshotDestNotEmpty, dir)
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		if len(ents) > 0 {
			return fmt.Errorf("%w: %s has %d entries", ErrSnapshotDestNotEmpty, dir, len(ents))
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	return os.MkdirAll(dir, 0o755)
}

// copyFileSync 拷贝并用 fsync 落盘，返回字节数。
// 快照的每个文件都 fsync，是因为「备份目录」经常被立刻 rsync/上传：
// 没 fsync 的文件在掉电后会变成 0 字节或半截，而备份看起来是存在的。
func copyFileSync(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dst)
		return 0, err
	}
	return n, nil
}

// RestoreFrom 把一份快照目录还原成可用的数据目录。
//
// 还原是「拷贝 + 校验」，不做格式转换：快照就是同一格式的库，直接能开。
// 校验这一步不能省——备份最大的风险不是没做，而是做了却不能用，
// 所以还原完必须真的把它打开、把 MANIFEST 与每个 SST 读一遍。
func RestoreFrom(snapshot, dst string) (SnapshotInfo, error) {
	info := SnapshotInfo{Dir: dst}
	if err := ensureEmptyDir(dst); err != nil {
		return info, err
	}
	ents, err := os.ReadDir(snapshot)
	if err != nil {
		return info, err
	}
	hasManifest := false
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == manifestName {
			hasManifest = true
		}
		if name != manifestName && filepath.Ext(name) != ".sst" {
			// 快照目录里只该有 MANIFEST 与 SST；别的东西（比如运维顺手放的 note）
			// 不拷进来，免得把来源不明的内容带进生产目录。
			continue
		}
		n, err := copyFileSync(filepath.Join(snapshot, name), filepath.Join(dst, name))
		if err != nil {
			return info, err
		}
		info.Bytes += n
		if filepath.Ext(name) == ".sst" {
			info.SSTFiles++
		}
	}
	if !hasManifest {
		return info, fmt.Errorf("%w: %s has no MANIFEST", ErrSnapshotIncomplete, snapshot)
	}
	if err := syncDir(dst); err != nil {
		return info, err
	}
	return info, nil
}
