package arc

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

const (
	manifestName  = "MANIFEST"
	manifestMagic = "ARCMNF01"
	manifestHdr   = 16 // magic(8) + keyID(8)
)

type fileMeta struct {
	Num      uint64 `json:"num"`
	Size     int64  `json:"size"`
	Smallest string `json:"smallest"`
	Largest  string `json:"largest"`
}

type manifest struct {
	Format   int          `json:"format"`
	NextFile uint64       `json:"next_file"`
	LastTs   uint64       `json:"last_ts"`
	Levels   [][]fileMeta `json:"levels"`
	// EarliestTs 是「已经被回收掉的最老版本边界」：ts < EarliestTs 的历史版本
	// 不再保证可读。它必须持久化——否则重启后历史读会以为数据还在，
	// 返回「少了几行但看起来正常」的结果，而不是明确报错。
	EarliestTs uint64 `json:"earliest_ts,omitempty"`
}

func manifestPath(dir string) string { return filepath.Join(dir, manifestName) }

func (d *DB) loadManifest() error {
	data, err := os.ReadFile(manifestPath(d.opts.Dir))
	if err != nil {
		if os.IsNotExist(err) {
			d.man = manifest{Format: 1, NextFile: 1, Levels: make([][]fileMeta, len(d.opts.LevelSize)+1)}
			return nil
		}
		return err
	}
	// MANIFEST 里存着每个文件的 key 区间（smallest/largest），那本身就是数据，
	// 只加密 SST 而让 MANIFEST 裸着，等于把「库里有哪些 id」印在目录里。
	if len(data) >= manifestHdr && string(data[:8]) == manifestMagic {
		if d.crypt == nil {
			return fmt.Errorf("%w: %s is encrypted but no key given", ErrWrongKey, manifestName)
		}
		box, ok := d.crypt.pick(binary.LittleEndian.Uint64(data[8:manifestHdr]))
		if !ok {
			return fmt.Errorf("%w: %s", ErrWrongKey, manifestName)
		}
		plain, err := box.open(data[manifestHdr:], data[:manifestHdr])
		if err != nil {
			return err
		}
		data = plain
	} else if d.crypt != nil {
		return fmt.Errorf("%w: %s", ErrEncryptionRequired, manifestName)
	}
	if err := json.Unmarshal(data, &d.man); err != nil {
		return fmt.Errorf("arc: corrupt manifest: %w", err)
	}
	if d.man.Levels == nil {
		d.man.Levels = make([][]fileMeta, len(d.opts.LevelSize)+1)
	}
	return nil
}

// persist 原子写 MANIFEST：先写临时文件并 fsync，再 rename 覆盖。
func (d *DB) persist() error {
	data, err := json.Marshal(d.man)
	if err != nil {
		return err
	}
	if d.crypt != nil {
		hdr := make([]byte, manifestHdr)
		copy(hdr, manifestMagic)
		binary.LittleEndian.PutUint64(hdr[8:], d.crypt.keyID)
		data = append(hdr, d.crypt.seal(data, hdr)...)
	}
	tmp := manifestPath(d.opts.Dir) + ".tmp"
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
	// 先 rename 再 fsync 目录。只 fsync 临时文件是不够的：rename 改的是目录项，
	// 目录项没落盘时掉电，重启会看到旧 MANIFEST（甚至看不到新文件），
	// 而 SST 已经写出去了——那些文件变成孤儿，元数据回退。这是经典的崩溃一致性缺口。
	if err := os.Rename(tmp, manifestPath(d.opts.Dir)); err != nil {
		return err
	}
	return syncDir(d.opts.Dir)
}

// syncDir 把目录本身 fsync 一次，保证 rename 的目录项落盘。
//
// Windows 不支持对目录句柄 fsync（返回 access denied），而 MoveFileEx 的目录项
// 语义由文件系统保证，所以那里直接跳过；这也让交叉编译出的 windows 包不会在
// 每次刷盘时打印一条假错误。
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
