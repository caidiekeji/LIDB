package arc

import (
	"fmt"
	"path/filepath"
)

// IntegrityIssue 是一处结构性问题的描述。Level 为层号（-1 表示库级），Num 为文件号（0 表示不针对具体文件）。
type IntegrityIssue struct {
	Level int
	Num   uint64
	Msg   string
}

func (i IntegrityIssue) String() string {
	if i.Num == 0 {
		return fmt.Sprintf("L%d: %s", i.Level, i.Msg)
	}
	return fmt.Sprintf("L%d %d: %s", i.Level, i.Num, i.Msg)
}

// Verify 只读地校验 LSM 结构，返回发现的问题（空表示通过）。
//
// 检查三件事，都是「结构坏了但进程还能跑」的那类——它们不会报错，只会让读路径
// 安静地少给数据，所以必须有一个能独立跑的命令把它们揪出来：
//  1. 层内（L1 及以上）文件的键区间必须互不重叠。读路径对 L1+ 按区间定位单个文件，
//     一旦重叠，只会查到其中一个，另一份数据等于消失。
//  2. 每个 SST 必须能被完整迭代，且实际首末键与 MANIFEST 记录一致；
//     不一致意味着读路径会按错误的区间剪枝，同样表现为少给数据。
//  3. MANIFEST 的文件清单与内存里的层结构、以及目录里真实存在的文件对得上。
//
// 全程不刷盘、不压实、不删除任何文件，所以可以对着线上副本跑。
func (d *DB) Verify() ([]IntegrityIssue, error) {
	d.mu.RLock()
	levels := make([][]*sstReader, len(d.levels))
	for i := range d.levels {
		levels[i] = append([]*sstReader(nil), d.levels[i]...)
	}
	man := d.man
	man.Levels = nil
	for _, lvl := range d.man.Levels {
		man.Levels = append(man.Levels, append([]fileMeta(nil), lvl...))
	}
	dir := d.opts.Dir
	d.mu.RUnlock()

	for _, rs := range levels {
		for _, r := range rs {
			r.acquire()
		}
	}
	defer func() {
		for _, rs := range levels {
			for _, r := range rs {
				r.release()
			}
		}
	}()

	var issues []IntegrityIssue

	// 1. 层内区间不重叠。
	for lvl := 1; lvl < len(levels); lvl++ {
		for i := 1; i < len(levels[lvl]); i++ {
			prev, cur := levels[lvl][i-1], levels[lvl][i]
			if cur.smallest <= prev.largest {
				issues = append(issues, IntegrityIssue{Level: lvl, Num: cur.num,
					Msg: fmt.Sprintf("键区间与前一个文件重叠：%d=[%s..%s] 与 %d=[%s..%s]",
						prev.num, prev.smallest, prev.largest, cur.num, cur.smallest, cur.largest)})
			}
		}
	}

	// 2. 每个 SST 可读且首末键与元数据一致。
	metaByNum := make(map[uint64]fileMeta)
	for _, lvl := range man.Levels {
		for _, m := range lvl {
			metaByNum[m.Num] = m
		}
	}
	for lvl, rs := range levels {
		for _, r := range rs {
			first, last, n, err := sstRange(r)
			if err != nil {
				issues = append(issues, IntegrityIssue{Level: lvl, Num: r.num, Msg: "无法完整读取: " + err.Error()})
				continue
			}
			if n == 0 {
				issues = append(issues, IntegrityIssue{Level: lvl, Num: r.num, Msg: "文件里没有任何键"})
				continue
			}
			m, ok := metaByNum[r.num]
			if !ok {
				issues = append(issues, IntegrityIssue{Level: lvl, Num: r.num, Msg: "MANIFEST 里没有这个文件"})
				continue
			}
			if first != m.Smallest || last != m.Largest {
				issues = append(issues, IntegrityIssue{Level: lvl, Num: r.num,
					Msg: fmt.Sprintf("首末键与 MANIFEST 不一致：实际 [%s..%s]，记录 [%s..%s]",
						first, last, m.Smallest, m.Largest)})
			}
			if want := filepath.Join(dir, fmt.Sprintf("sst-%06d.sst", r.num)); r.path != want {
				issues = append(issues, IntegrityIssue{Level: lvl, Num: r.num,
					Msg: fmt.Sprintf("文件路径异常：%s", r.path)})
			}
			_ = m
		}
	}

	// 3. MANIFEST 与内存层结构一致。
	if len(man.Levels) != len(levels) {
		issues = append(issues, IntegrityIssue{Level: -1,
			Msg: fmt.Sprintf("MANIFEST 有 %d 层，内存里有 %d 层", len(man.Levels), len(levels))})
	} else {
		for lvl := range levels {
			if len(man.Levels[lvl]) != len(levels[lvl]) {
				issues = append(issues, IntegrityIssue{Level: lvl,
					Msg: fmt.Sprintf("MANIFEST 记录 %d 个文件，内存里有 %d 个", len(man.Levels[lvl]), len(levels[lvl]))})
			}
		}
	}
	// MANIFEST 里列出、但层结构里没有的文件号（说明清单与结构脱节）。
	inLevels := make(map[uint64]bool)
	for _, rs := range levels {
		for _, r := range rs {
			inLevels[r.num] = true
		}
	}
	for num := range metaByNum {
		if !inLevels[num] {
			issues = append(issues, IntegrityIssue{Level: -1, Num: num, Msg: "MANIFEST 引用了不在任何层里的文件"})
		}
	}
	return issues, nil
}

// sstRange 完整迭代一个 SSTable，返回首末 user key 与键数量。
func sstRange(r *sstReader) (string, string, int, error) {
	it := newSSTIter(r)
	var first, last string
	n := 0
	for it.valid() {
		u := it.entry().k.user
		if n == 0 {
			first = u
		}
		last = u
		n++
		if err := it.next(); err != nil {
			return first, last, n, err
		}
	}
	return first, last, n, nil
}
