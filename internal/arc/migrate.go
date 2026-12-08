package arc

// 明文 → 加密的离线迁移。
//
// 为什么必须离线：重写 SST / 换 WAL / 改 MANIFEST 三步之间只要被打断，
// 目录就会同时存在明文与密文文件。离线做意味着「失败就重跑」，
// 而在线转换需要一套额外的双写状态机，那是另一个量级的风险。
//
// 迁移过程本身是**幂等**的：已经加密的部分会被跳过，
// 所以中途崩了直接再跑一次即可（进程内不会留半成品：SST 先写新文件再改 MANIFEST，
// 旧文件在 MANIFEST 切换成功后才删）。

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// MigrateReport 汇总一次迁移做了什么。
type MigrateReport struct {
	AlreadyEncrypted bool
	TableFiles       int   // 重写的数据文件数（SST）
	TableBytes       int64 // 重写的数据量
	VecSegments      int   // 重写的向量段数
	RemovedPlain     int   // 删掉的明文文件数
}

func (r MigrateReport) String() string {
	if r.AlreadyEncrypted {
		return "已加密，无需迁移"
	}
	return fmt.Sprintf("SST %d 个 / %.1f MB，向量段 %d 个，清理明文文件 %d 个",
		r.TableFiles, float64(r.TableBytes)/(1<<20), r.VecSegments, r.RemovedPlain)
}

// MigrateEncrypt 把一个明文数据目录原地升级为加密目录（含向量段）。
// key 必须是 32 字节（或 64 个 hex 字符，见 ParseKey）。
func MigrateEncrypt(dir string, key []byte) (MigrateReport, error) {
	var rep MigrateReport
	k, err := ParseKey(key)
	if err != nil {
		return rep, err
	}
	c, err := newCipherBox(k)
	if err != nil {
		return rep, err
	}

	// 判断依据不能只看 SST：刚建好、只写过几条记录的库可能连一个 SST 都没有，
	// 数据全在 WAL 里，MANIFEST 也是明文——只看 SST 会把它当「空目录」跳过迁移。
	plain, err := hasPlaintextState(dir)
	if err != nil {
		return rep, err
	}
	if plain {
		n, b, err := migrateTables(dir, c)
		if err != nil {
			return rep, err
		}
		rep.TableFiles, rep.TableBytes = n, b
	}
	rep.AlreadyEncrypted = !plain

	// 向量段：整段重加密，不重建图（不改变布局、不需要 HNSW 在内存里）。
	segs, err := filepath.Glob(filepath.Join(dir, indexSubdir2, "*.vec", "seg-*.vseg"))
	if err != nil {
		return rep, err
	}
	for _, p := range segs {
		done, err := reencryptVecSegFile(p, c)
		if err != nil {
			return rep, fmt.Errorf("迁移向量段 %s 失败：%w", p, err)
		}
		if done {
			rep.VecSegments++
		}
	}

	// 清理残留的明文 WAL / 明文 MANIFEST（此时数据已全部在新文件里）。
	leftovers, _ := filepath.Glob(filepath.Join(dir, "wal-*.log"))
	for _, p := range leftovers {
		if err := os.Remove(p); err == nil {
			rep.RemovedPlain++
		}
	}
	if man, err := os.ReadFile(manifestPath(dir)); err == nil && !isEncManifest(man) {
		// MANIFEST 会在下面用加密模式重写一次；先删掉，避免留下明文 key 区间。
		if err := os.Remove(manifestPath(dir)); err == nil {
			rep.RemovedPlain++
		}
	}
	// 用加密模式打开一次，把 MANIFEST 与 WAL 落成密文形态。
	d, err := Open(dir, Options{EncryptionKey: k})
	if err != nil {
		return rep, err
	}
	return rep, d.Close()
}

// indexSubdir2 与 engine 的 idx 目录同名；放这里是为了避免 arc 反向依赖 engine。
const indexSubdir2 = "idx"

func isEncManifest(b []byte) bool {
	return len(b) >= manifestHdr && string(b[:8]) == manifestMagic
}

// hasPlaintextState 判断目录里是否还有明文数据文件（SST / WAL / MANIFEST）。
// 没有数据文件（全新目录）时返回 false：那就直接以加密模式建库。
func hasPlaintextState(dir string) (bool, error) {
	if plain, _, err := countSST(dir); err != nil {
		return false, err
	} else if plain > 0 {
		return true, nil
	}
	wals, err := filepath.Glob(filepath.Join(dir, "wal-*.log"))
	if err != nil {
		return false, err
	}
	for _, p := range wals {
		if st, err := os.Stat(p); err == nil && st.Size() > 0 {
			return true, nil
		}
	}
	if man, err := os.ReadFile(manifestPath(dir)); err == nil && !isEncManifest(man) {
		return true, nil
	}
	return false, nil
}

func countSST(dir string) (plain, enc int, err error) {
	files, err := filepath.Glob(filepath.Join(dir, sstPrefix+"*.sst"))
	if err != nil {
		return 0, 0, err
	}
	for _, p := range files {
		if fileIsEncryptedSST(p) {
			enc++
		} else {
			plain++
		}
	}
	return plain, enc, nil
}

// migrateTables 把全部明文 SST 归并重写成加密 SST，并切换 MANIFEST。
// 返回重写出的文件数与字节数：报告如果只数「迁移后目录里有几个密文 SST」，
// 那么 14 个文件被归并成 1 个时运维会看到「SST 1 个 / 0.0 MB」，误以为数据被吃掉了。
func migrateTables(dir string, c *cipherBox) (nOut int, bytesOut int64, err error) {
	d, err := Open(dir, Options{})
	if err != nil {
		if errors.Is(err, ErrEncryptionRequired) || errors.Is(err, ErrWrongKey) {
			return 0, 0, fmt.Errorf("目录状态不一致，先停止服务并备份后再迁移：%w", err)
		}
		return 0, 0, err
	}
	// WaitIdle 把内存表刷成 SST，之后不会再有人写：先排空再停后台。
	if err := d.WaitIdle(); err != nil {
		return 0, 0, err
	}
	d.mu.Lock()
	select {
	case <-d.stopCh:
	default:
		close(d.stopCh)
	}
	d.mu.Unlock()
	d.bgWG.Wait()

	d.crypt = c

	// 全库归并：内存表（通常已空）+ 各层文件。
	var its []iterator
	if d.mem.size() > 0 {
		its = append(its, newMemIter(d.mem))
	}
	if d.imm != nil {
		its = append(its, newMemIter(d.imm))
	}
	old := make([]*sstReader, 0, 64)
	for _, lvl := range d.levels {
		for _, r := range lvl {
			r.acquire()
			old = append(old, r)
			its = append(its, newSSTIter(r))
		}
	}
	mi := newMergeIter(its, true)
	files, metas, werr := d.writeOutput(mi, 32<<20, false)
	mi.close()
	if werr != nil {
		for _, r := range old {
			r.release()
		}
		return 0, 0, werr
	}

	var total int64
	for _, m := range metas {
		total += m.Size
	}

	d.mu.Lock()
	d.levels = make([][]*sstReader, len(d.opts.LevelSize)+1)
	d.levels[0] = files
	d.man.Levels = make([][]fileMeta, len(d.opts.LevelSize)+1)
	d.man.Levels[0] = metas
	sortReaders(d.levels[0])
	d.man.NextFile = d.nextFile.Load()
	perr := d.persist()
	d.mu.Unlock()
	if perr != nil {
		for _, r := range old {
			r.release()
		}
		return 0, 0, perr
	}

	// MANIFEST 已指向新文件，旧明文文件现在可以删。
	for _, r := range old {
		d.cache.drop(r.num)
		path := r.path
		r.release()
		_ = os.Remove(path)
	}
	// 旧 WAL 已被 Open 回放并（在 WaitIdle 中）落成 SST，可以删。
	oldWal := d.wal.path
	_ = d.wal.close()
	_ = os.Remove(oldWal)
	num := d.nextFile.Add(1)
	nw, err := openWAL(dir, num, d.opts.SyncWrites, c)
	if err != nil {
		return 0, 0, err
	}
	d.wal = nw
	d.man.NextFile = d.nextFile.Load()

	// 释放新文件句柄：迁移完成后由下次 Open 重新打开（此时已是加密模式）。
	for _, r := range files {
		r.release()
	}
	return len(files), total, nw.close()
}

// reencryptVecSegFile 把一个明文段就地改写成加密段；已是加密段时返回 false。
// 只重排「头 + 密文」这层封装，段内布局（向量区/元数据区/邻接区）一个字节都不动，
// 所以不需要重建 HNSW，也不会因为图算法差异导致召回变化。
func reencryptVecSegFile(path string, c *cipherBox) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if len(raw) < vecSegHeader {
		return false, fmt.Errorf("段文件太短：%s", path)
	}
	magic := string(raw[:8])
	if magic == vecSegEnc {
		return false, nil // 已经是密文
	}
	if magic != vecSegMagic {
		return false, fmt.Errorf("段文件魔数不对：%s", path)
	}
	head := make([]byte, vecSegHeader)
	copy(head, raw[:vecSegHeader])
	copy(head[0:8], vecSegEnc)
	putKeyID(head, c.keyID)
	ct := c.seal(raw[vecSegHeader:], head)
	out := make([]byte, 0, vecSegHeader+len(ct))
	out = append(out, head...)
	out = append(out, ct...)
	tmp := path + ".enc.tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
}

// 段文件头里还有 tomb/entry 等字段，这里只覆盖 keyID 的 8 字节。
func putKeyID(head []byte, id uint64) {
	for i := 0; i < 8; i++ {
		head[vecSegKeyOff+i] = byte(id >> (8 * i))
	}
}
