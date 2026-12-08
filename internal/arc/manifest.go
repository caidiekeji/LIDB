package arc

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

const manifestName = "MANIFEST"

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
