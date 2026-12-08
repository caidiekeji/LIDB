package arc

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
	return os.Rename(tmp, manifestPath(d.opts.Dir))
}
