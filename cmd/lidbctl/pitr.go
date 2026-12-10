package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/shard"
)

// pitr：把库恢复到「某个提交序号」那一刻。
//
// 语义：基线快照 + 归档 WAL 里所有「序号 <= -ts」的批次；序号之后的写入一律丢弃。
// 覆盖不全（归档有缺口 / 没到目标序号）直接失败，不产出半成品目录。
func runPITR(args []string) int {
	fs := flag.NewFlagSet("pitr", flag.ExitOnError)
	base := fs.String("base", "", "基线：某次 snapshot 产出的目录（必需）")
	to := fs.String("to", "", "恢复到哪个空目录（必需，内容会保留下来可直接起服务）")
	arch := fs.String("archive", "", "WAL 归档目录（lidb 的 -wal-archive）")
	ts := fs.Uint64("ts", 0, "目标提交序号：恢复到「<= 该序号」的状态（必需）")
	shardIdx := fs.Int("shard", -1, "多分片布局时只恢复第几个分片（-1 = 单库/自动）")
	encKey := fs.String("enc-key-file", "", "基线目录的加密密钥文件")
	cacheMB := fs.Int64("block-cache-mb", 64, "块缓存（MiB）")
	_ = fs.Parse(args)

	if *base == "" || *to == "" || *ts == 0 {
		fmt.Fprintln(os.Stderr, "pitr 需要 -base、-to、-ts（例如 -ts 12345）")
		return 2
	}
	if *arch == "" {
		fmt.Fprintln(os.Stderr, "pitr 需要 -archive：没有 WAL 归档就只能恢复到快照那一刻，回到中间某一刻无从谈起")
		return 2
	}

	// 1) 还原基线到目标目录（含校验：真的能把 MANIFEST 与每个 SST 读一遍）。
	info, err := arc.RestoreFrom(*base, *to)
	if err != nil {
		fmt.Fprintf(os.Stderr, "还原基线失败: %v\n", err)
		return 1
	}
	fmt.Printf("基线已还原到 %s（%d 个 SST 文件，%s，基线序号 %d）\n",
		*to, info.SSTFiles, humanBytes(info.Bytes), info.Ts)

	// 2) 找到真正要打开的那一层目录：单库布局在根，多分片在 shard-00/shard-01。
	dir := *to
	if *shardIdx >= 0 {
		dir = filepath.Join(*to, fmt.Sprintf("shard-%02d", *shardIdx))
	} else if _, err := os.Stat(filepath.Join(*to, "MANIFEST")); err != nil {
		var cands []string
		for i := 0; i < 64; i++ {
			p := filepath.Join(*to, fmt.Sprintf("shard-%02d", i))
			if _, err := os.Stat(filepath.Join(p, "MANIFEST")); err == nil {
				cands = append(cands, p)
			}
		}
		if len(cands) == 0 {
			fmt.Fprintln(os.Stderr, "目标目录里没有 MANIFEST，也不是 shard-NN 布局；确认 -base 是 LIDB 的快照目录")
			return 1
		}
		fmt.Fprintf(os.Stderr, "这是多分片快照（%d 个分片）。每个分片的提交序号是独立的，"+
			"请用 -shard 逐个恢复：例如 -shard 0 -ts <该分片的序号>\n", len(cands))
		return 2
	}

	opts := arc.Options{
		Dir:             dir,
		BlockCacheSize:  *cacheMB << 20,
		PITRCutoff:      *ts,
		PITRArchiveDir:  *arch,
		WALArchiveDir:   *arch, // 恢复后继续往同一个归档里追加，链条不断
		MemtableSize:    1 << 30,
		SyncWrites:      true,
	}
	if *encKey != "" {
		k, err := arc.LoadKeyFile(*encKey)
		if err != nil {
			fmt.Fprintf(os.Stderr, "读取加密密钥失败: %v\n", err)
			return 1
		}
		opts.EncryptionKey = k
	}

	// 3) 打开即回放：只应用 <= ts 的批次，随后落成 SST（Open 末尾会强制 flush 并删旧 WAL）。
	db, err := arc.Open(dir, opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "回放失败: %v\n", err)
		return 1
	}
	rep := db.PITRReportOf()
	if rep == nil {
		db.Close()
		fmt.Fprintln(os.Stderr, "没有产生 PITR 报告（内部错误）")
		return 1
	}
	last := db.LastTs()
	if err := db.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "关闭失败: %v\n", err)
		return 1
	}

	fmt.Printf("恢复完成：目标序号 %d，实际应用 %d（基线 %d，读了 %d 个归档文件、%d 个批次）\n",
		rep.Cutoff, rep.AppliedTs, rep.BaseTs, rep.Files, rep.Batches)
	if rep.Truncated {
		fmt.Println("已截断：归档里超过目标序号的批次被丢弃")
	}
	fmt.Printf("目录 %s 的提交序号为 %d，可直接用 lidb -dir 启动\n", dir, last)

	// 4) 自检：把恢复后的目录按「多分片」整体打开一次，确认它能被服务正常装载。
	sopts := shard.Options{Dir: *to}
	if *encKey != "" {
		sopts.Engine.EncryptionKey, _ = arc.LoadKeyFile(*encKey)
	}
	if sh, err := shard.Open(sopts); err != nil {
		fmt.Fprintf(os.Stderr, "自检失败：恢复出来的目录打不开: %v\n", err)
		return 1
	} else {
		_ = sh.Close()
	}
	fmt.Println("自检通过：恢复目录能被正常打开")
	return 0
}
