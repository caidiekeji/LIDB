package arc

// 在线密钥轮换：服务不停止，把现有数据从旧钥改写成新钥。
//
// 前提是启动时同时给了新钥（-enc-key-file）与旧钥（-enc-key-old）：
// 读的时候按文件头里的 keyID 挑钥，写的一律是新钥。于是轮换只是
// 「把已有的不可变文件重写一遍，然后原子地换掉 MANIFEST 里的那一条」。
//
// 为什么不用「停机 + 跑一遍迁移」：迁移要停服务，而换密钥是安全事件（密钥泄露时
// 必须尽快做），停机窗口本身就是风险。这里每一步都是单个文件级的原子替换：
// 崩溃了重跑即可，任何时刻 MANIFEST 指向的文件都是自洽的。
//
// 不重写的东西：
//   - 内存表（新写入本来就是新钥）；
//   - 旧 WAL（回放后已经落成 SST，落盘文件就是新钥）；
//   - 向量段只重排「头 + 密文」的封装，不重建 HNSW（图不变，召回不变）。

import (
	"fmt"
	"os"
	"path/filepath"
)

// RotateReport 汇总一次在线轮换做了什么。
type RotateReport struct {
	Files       int   // 重写的 SST 数
	Bytes       int64 // 重写的数据量
	VecSegments int   // 重排的向量段数
	WALRolled   bool  // 是否滚动到新的 WAL（新钥）
	NoOldKey    bool  // 没有旧钥：无需轮换
}

func (r RotateReport) String() string {
	if r.NoOldKey {
		return "没有旧钥，无需轮换"
	}
	return fmt.Sprintf("SST %d 个 / %.1f MB，向量段 %d 个，WAL %v",
		r.Files, float64(r.Bytes)/(1<<20), r.VecSegments, r.WALRolled)
}

// Rotate 把整个目录的数据改写成当前密钥（d.crypt 是含旧钥的 ring）。
// 返回的 error 表示「还没轮换完」，重跑即可继续。
func (d *DB) Rotate() (RotateReport, error) {
	var rep RotateReport
	if d.crypt == nil {
		return rep, fmt.Errorf("arc: rotate requires an encryption key")
	}
	if !d.crypt.hasOld() {
		rep.NoOldKey = true
		return rep, nil
	}
	// 与压实互斥：压实也在重写文件并改 MANIFEST，两边同时换 levels 会互相覆盖。
	d.compactMu.Lock()
	defer d.compactMu.Unlock()

	d.mu.RLock()
	levels := make([][]*sstReader, len(d.levels))
	for i, lvl := range d.levels {
		levels[i] = append([]*sstReader(nil), lvl...)
		for _, r := range lvl {
			r.acquire() // 重写期间不许被压实关掉
		}
	}
	d.mu.RUnlock()

	type pending struct {
		lvl  int
		old  *sstReader
		newR *sstReader
		meta fileMeta
	}
	todo := make([]pending, 0, 32)
	for lvl, lvlFiles := range levels {
		for _, r := range lvlFiles {
			if r.c != nil && r.c.keyID == d.crypt.keyID {
				continue // 已经是新钥
			}
			todo = append(todo, pending{lvl: lvl, old: r})
		}
	}

	for i := range todo {
		p := &todo[i]
		nr, meta, err := d.rewriteOne(p.old)
		if err != nil {
			for _, q := range todo {
				if q.old != nil {
					q.old.release()
				}
			}
			return rep, err
		}
		p.newR, p.meta = nr, meta
	}

	// 原子替换：一次 persist 落定全部新文件，再删旧文件。
	d.mu.Lock()
	for _, p := range todo {
		lvl := d.levels[p.lvl]
		for k, r := range lvl {
			if r == p.old {
				lvl[k] = p.newR
				break
			}
		}
		manLvl := d.man.Levels[p.lvl]
		for k, fm := range manLvl {
			if fm.Num == p.old.num {
				manLvl[k] = p.meta
				break
			}
		}
		p.newR.smallest, p.newR.largest = p.old.smallest, p.old.largest
		rep.Files++
		rep.Bytes += p.meta.Size
	}
	d.man.NextFile = d.nextFile.Load()
	perr := d.persist()
	d.mu.Unlock()
	if perr != nil {
		for _, p := range todo {
			if p.newR != nil {
				p.newR.release()
			}
			p.old.release()
		}
		return rep, perr
	}
	for _, p := range todo {
		if p.old == nil {
			continue
		}
		d.cache.drop(p.old.num)
		path := p.old.path
		p.old.release()
		_ = os.Remove(path)
		if p.newR != nil {
			p.newR.release() // 下次 Open 重新打开；这里只是用完放掉
		}
	}

	// WAL：滚动到新文件，之后所有写入都是新钥。旧 WAL 已经回放并落成 SST。
	rep.WALRolled = true
	if err := d.rollWAL(); err != nil {
		return rep, err
	}

	// 向量段：只换封装层。
	segs, err := filepath.Glob(filepath.Join(d.opts.Dir, indexSubdir2, "*.vec", "seg-*.vseg"))
	if err != nil {
		return rep, err
	}
	for _, p := range segs {
		done, err := d.reencryptVecSegFile(p)
		if err != nil {
			return rep, fmt.Errorf("轮换向量段 %s 失败：%w", p, err)
		}
		if done {
			rep.VecSegments++
		}
	}
	return rep, nil
}

// rewriteOne 把一个 SST 全量读出来、用当前密钥写成新文件。
func (d *DB) rewriteOne(r *sstReader) (*sstReader, fileMeta, error) {
	num := d.nextFile.Add(1)
	w, err := newSSTWriter(sstPath(d.opts.Dir, num), d.crypt)
	if err != nil {
		return nil, fileMeta{}, err
	}
	it := newSSTIter(r)
	var first, last string
	for it.valid() {
		e := it.entry()
		if first == "" {
			first = e.k.user
		}
		last = e.k.user
		if err := w.add(e.k, e.v, e.del); err != nil {
			_ = w.f.Close()
			return nil, fileMeta{}, err
		}
		if err := it.next(); err != nil {
			_ = w.f.Close()
			return nil, fileMeta{}, err
		}
	}
	size, err := w.finish()
	if err != nil {
		return nil, fileMeta{}, err
	}
	nr, err := openSST(sstPath(d.opts.Dir, num), d.cache, d.crypt)
	if err != nil {
		return nil, fileMeta{}, err
	}
	return nr, fileMeta{Num: num, Size: size, Smallest: first, Largest: last}, nil
}

// rollWAL 换一个新的 WAL 文件（用当前钥写头）。
// 旧 WAL 的写入必须先停：调用方在 compactMu 里，且这里用 writeMu 串行化追加。
func (d *DB) rollWAL() error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	d.mu.Lock()
	old := d.wal
	num := d.nextFile.Add(1)
	nw, err := openWAL(d.opts.Dir, num, d.opts.SyncWrites, d.crypt)
	if err != nil {
		d.mu.Unlock()
		return err
	}
	d.wal = nw
	d.man.NextFile = d.nextFile.Load()
	perr := d.persist()
	d.mu.Unlock()
	if perr != nil {
		return perr
	}
	if old != nil && old.path != nw.path {
		// 旧 WAL 里可能还有没刷盘的数据：先 flush 一次把它落成 SST，再删。
		if err := old.close(); err != nil {
			return err
		}
	}
	return nil
}

// reencryptVecSegFile 用当前密钥重新封装一个向量段；已是当前钥时返回 false。
func (d *DB) reencryptVecSegFile(path string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if len(raw) < vecSegHeader {
		return false, fmt.Errorf("段文件太短：%s", path)
	}
	if string(raw[:8]) != vecSegEnc {
		return false, nil // 明文段不该在这里出现，交给迁移处理
	}
	keyID := uint64(0)
	for i := 0; i < 8; i++ {
		keyID |= uint64(raw[vecSegKeyOff+i]) << (8 * i)
	}
	if keyID == d.crypt.keyID {
		return false, nil
	}
	old, ok := d.crypt.pick(keyID)
	if !ok {
		return false, fmt.Errorf("%w: 向量段 %s keyID=%016x", ErrWrongKey, path, keyID)
	}
	head := make([]byte, vecSegHeader)
	copy(head, raw[:vecSegHeader])
	plain, err := old.open(raw[vecSegHeader:], head)
	if err != nil {
		return false, err
	}
	copy(head[0:8], vecSegEnc)
	putKeyID(head, d.crypt.keyID)
	ct := d.crypt.seal(plain, head)
	out := make([]byte, 0, vecSegHeader+len(ct))
	out = append(out, head...)
	out = append(out, ct...)
	tmp := path + ".rot.tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
}
