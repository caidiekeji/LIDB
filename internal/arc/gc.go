package arc

// 版本回收（compaction 时的「丢弃旧版本与墓碑」）。
//
// 为什么必须有：LSM 的压实只是把若干个文件归并成新的文件，如果不专门丢版本，
// 同一个 key 被更新 N 次就永久留 N 个副本——空间与扫描成本随「写入次数」增长，
// 而不是随「行数」。RocksDB / Badger 都有这一层：RocksDB 在 bottommost 层做
// tombstone elision（范围墓碑「compacted to the bottom level」即 obsolete），
// Badger 用 discardTs（读水位）+ NumVersionsToKeep 两个条件同时满足才丢。
//
// 这里的三条安全规则，任一违反都会静默丢数据：
//
//  1. 墓碑只能在**最底层**丢。上层丢墓碑会让下层更老的数据「复活」。
//  2. 底层丢墓碑时，该 key 的更老版本必须一起丢（保留最新版本=墓碑，等于整个 key 消失）。
//     只丢墓碑、留下它遮蔽的数据，是最典型的复活 bug。
//  3. 丢弃的版本一律 ts <= cut；cut 由「历史窗口」决定，窗口内的历史读一定可用。
//
// 另一个前提：同一个 user key 的所有版本必须落在同一个 SST 文件里，否则
// 「底层的这个文件就是该 key 的全部版本」不成立。writeOutput 的切分点因此必须
// 落在 user key 边界上（见 writeOutput 里的注释）。

import (
	"sort"
	"time"
)

// gcPlan 是一次压实可以丢弃的版本边界。nil 表示这次不回收。
type gcPlan struct {
	Cut    uint64 // 只丢 ts < Cut 的版本（Cut 即 EarliestTs：ts >= Cut 的历史仍保证可读）
	Keep   int    // 每个 key 至少保留几个更新版本
	Bottom bool   // 本次输出是否落在最底层（只有这里能丢墓碑）

	// Dropped 由 writeOutputGC 回填：本次实际丢掉了多少个版本（含墓碑）。
	// 只要这个数大于 0，「<= Cut 的历史完整」就不再成立，必须推进 EarliestTs，
	// 让历史读过界时明确报错，而不是安静地少几行。
	Dropped int64
}

// ErrHistoryUnavailable 表示请求的历史版本已经被回收。
// 必须显式返回它：静默少几行是最坏的结果，调用方会以为「数据本来就这么少」。
var ErrHistoryUnavailable = errHistory{}

type errHistory struct{}

func (errHistory) Error() string { return "arc: requested history has been reclaimed" }

func (errHistory) Is(target error) bool { _, ok := target.(errHistory); return ok }

// tsSample 是「提交序号 → 墙钟时间」的采样点。
//
// 为什么要它：回收窗口是时间语义（保留最近 24h），而 ts 是逻辑序号，
// 两者之间没有解析关系。每 10s / 每 256 次提交采一个点，4096 个采样
// （约 64KB）就足够把任意时间点映射回 ts。
type tsSample struct {
	Ts uint64
	At int64 // unix nano
}

const (
	// 16384 个采样 × 10s ≈ 45h，覆盖默认 24h 窗口还留一倍冗余。
	maxTsSamples  = 16384
	sampleEveryTs = 256
)

// sampleInterval 是采样间隔：窗口越短采得越密，保证窗口长度内
// 至少有几个采样点，否则回收点会被卡在一个很老的 ts 上动不了。
func (d *DB) sampleInterval() time.Duration {
	if d.opts.HistoryWindow <= 0 {
		return time.Second
	}
	iv := d.opts.HistoryWindow / 1024
	if iv < time.Second {
		iv = time.Second
	}
	if iv > 10*time.Second {
		iv = 10 * time.Second
	}
	return iv
}

// sampleTs 记录一个时间采样。调用方必须持 d.mu 写锁。
func (d *DB) sampleTsLocked(ts uint64) {
	now := time.Now().UnixNano()
	if ts%sampleEveryTs != 0 && now-d.lastSampleAt < int64(d.sampleInterval()) {
		return
	}
	d.samples = append(d.samples, tsSample{Ts: ts, At: now})
	if len(d.samples) > maxTsSamples {
		n := copy(d.samples, d.samples[len(d.samples)-maxTsSamples:])
		d.samples = d.samples[:n]
	}
	d.lastSampleAt = now
}

// tsAtOrBeforeLocked 返回「不晚于 at 的最后一个提交序号」。
// 找不到（库比 at 新）返回 0，调用方据此决定不回收。
func (d *DB) tsAtOrBeforeLocked(at time.Time) uint64 {
	n := len(d.samples)
	if n == 0 {
		return 0
	}
	i := sort.Search(n, func(i int) bool { return d.samples[i].At > at.UnixNano() })
	if i == 0 {
		return 0
	}
	return d.samples[i-1].Ts
}

// changesCursor 是「某个增量消费者正在读的位置」，用来给回收兜底：
// 副本落后时不能被回收甩开，否则它再拉 /v2/changes 就只剩一条明确的错误。
type changesCursor struct {
	Ts  uint64
	At  time.Time
	who string
}

// NoteChangesCursor 登记一次增量读的位置。只保留最近 10 分钟内活跃的最小水位。
func (d *DB) NoteChangesCursor(who string, ts uint64) {
	if ts == 0 {
		return
	}
	d.cursorMu.Lock()
	defer d.cursorMu.Unlock()
	now := time.Now()
	kept := d.cursors[:0]
	for _, c := range d.cursors {
		if c.who != who && now.Sub(c.At) < 10*time.Minute {
			kept = append(kept, c)
		}
	}
	d.cursors = append(kept, changesCursor{Ts: ts, At: now, who: who})
}

// cursorCutLocked 返回活跃消费者的最小水位；没有活跃消费者时返回 0（不限制）。
func (d *DB) cursorCutLocked() uint64 {
	d.cursorMu.Lock()
	defer d.cursorMu.Unlock()
	now := time.Now()
	var min uint64
	for _, c := range d.cursors {
		if now.Sub(c.At) >= 10*time.Minute {
			continue
		}
		if min == 0 || c.Ts < min {
			min = c.Ts
		}
	}
	return min
}

// reclaimPointLocked 算出本轮压实允许丢到哪个 ts。0 表示这一轮不回收。
func (d *DB) reclaimPointLocked() uint64 {
	if d.opts.KeepVersions <= 0 {
		return 0
	}
	var cut uint64
	if d.opts.HistoryWindow <= 0 {
		// 不保留历史：除最新 Keep 个版本外都可以丢。
		cut = d.man.LastTs
	} else {
		cut = d.tsAtOrBeforeLocked(time.Now().Add(-d.opts.HistoryWindow))
	}
	// 活跃增量消费者的位置是硬下限：回收不能跑到它前面，
	// 否则副本的下一次 since 请求会遇到「历史已回收」。
	if c := d.cursorCutLocked(); c > 0 {
		if cut == 0 || c < cut {
			cut = c
		}
	}
	// 注意是「<」而不是「<=」：cut 已经推进到 EarliestTs 之后，上层仍可能压着
	// 待下沉的旧版本与墓碑，这一轮依然要允许回收。用 <= 会让「回收点不动了」
	// 变成「新下沉下来的数据再也不回收」，墓碑永远留在底层。
	if cut == 0 || cut < d.man.EarliestTs {
		return 0
	}
	return cut
}
