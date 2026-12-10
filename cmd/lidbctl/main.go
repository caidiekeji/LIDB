// Command lidbctl 是 LIDB 的运维工具：改分片数、校验二级索引。
//
// 为什么要有它：这两件事都是「一次性的管理动作」，不该常驻在服务里，也不该做成 HTTP——
// 改分片数要求独占目录（迁移期间写屏障 + 关库），放进服务端就等于给线上开了个随时可能被调用的重接口。
//
// 用法：
//
//	lidbctl reshard -dir data/lidb -shards 4
//	lidbctl verify  -dir data/lidb -table orders [-fix]
//	lidbctl tables  -dir data/lidb        # 列出所有表与各类键的数量
//	lidbctl snapshot -addr http://127.0.0.1:9712 -key KEY   # 在线一致快照
//	lidbctl restore -from SNAP -to NEWDIR                   # 还原并验证
//	lidbctl sql -addr http://127.0.0.1:9712 -key KEY -c "SELECT 1"
//
// 注意：命令必须在 lidb 停止时对同一个目录执行（LSM 单进程独占）。
package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/shard"
)

var Version = "dev"

// version 同 cmd/lidb：ldflags 优先，其次是模块信息（go install 场景）。
func version() string {
	if Version != "" && Version != "dev" {
		return Version
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return strings.TrimPrefix(v, "v")
		}
	}
	return "dev"
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	switch cmd {
	case "reshard":
		os.Exit(runReshard(args))
	case "verify":
		os.Exit(runVerify(args))
	case "tables":
		os.Exit(runTables(args))
	case "sql":
		os.Exit(runSQL(args))
	case "user":
		os.Exit(runUser(args))
	case "login":
		os.Exit(runLogin(args))
	case "passwd":
		os.Exit(runSelfPasswd(args))
	case "key":
		os.Exit(runKey(args))
	case "audit":
		os.Exit(runAudit(args))
	case "snapshot":
		os.Exit(runSnapshot(args))
	case "pitr":
		os.Exit(runPITR(os.Args[2:]))
	case "restore":
		os.Exit(runRestore(args))
	case "promote":
		os.Exit(runPromote(args))
	case "snapshot-verify":
		os.Exit(runSnapshotVerify(args))
	case "check":
		os.Exit(runCheck(args))
	case "witness":
		os.Exit(runWitness(args))
	case "version", "-version", "--version":
		fmt.Printf("LIDB ctl %s %s/%s (%s)\n", version(), runtime.GOOS, runtime.GOARCH, runtime.Version())
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令 %q\n", cmd)
		usage()
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `用法：
  lidbctl reshard -dir DIR -shards N     改分片数（停写迁移，旧目录留作 .reshard-old-*）
  lidbctl verify  -dir DIR -table T [-fix]  校验某张表的二级索引与记录是否一致
  lidbctl tables  -dir DIR               列出所有表及各类键的数量
  lidbctl sql -addr URL -key KEY -c SQL  走 HTTP 执行一条 SQL（不需要任何数据库驱动）
  lidbctl login -user NAME               用户名密码换会话 token（打印 export LIDB_KEY=...）
  lidbctl passwd -old PW                 用当前 token 改自己的密码
  lidbctl user ls|add|passwd|scope|rm    账户管理（需要 admin 凭据）
  lidbctl key ls|add|rm|prune             API Key 管理：列指纹、按最小权限签发、吊销
  lidbctl audit [-limit N]                最近的审计事件（登录、DDL、账户与 Key 变更）
  lidbctl snapshot -addr URL -key KEY [-label L]   在线导出一致快照（服务不停；写到服务端 -backup-root）
  lidbctl snapshot -dir DIR -to EMPTYDIR          离线导出（服务已停）
  lidbctl restore -from SNAP -to DIR              还原并打开验证（目标必须为空）
  lidbctl promote -dir DIR                把曾从属别处的目录提升为主库（先确认老主已停）
  lidbctl snapshot-verify -from SNAP              实证「这份备份真能恢复」：还原到临时目录、打开、核对序号
  lidbctl check -dir DIR [-enc-key-file F]        结构体检：层内不重叠、SST 可读、清单与层结构一致
  lidbctl witness -addr :9777 -token T [-state F] 租约仲裁者（独立进程，自动故障切换的第三票）
`)
	os.Exit(2)
}

func runReshard(args []string) int {
	fs := flag.NewFlagSet("reshard", flag.ExitOnError)
	dir := fs.String("dir", "", "数据库目录")
	n := fs.Int("shards", 0, "目标分片数")
	cacheMB := fs.Int64("block-cache-mb", 64, "每个分片的块缓存（MiB）")
	_ = fs.Parse(args)
	if *dir == "" || *n <= 0 {
		fmt.Fprintln(os.Stderr, "reshard 需要 -dir 与 -shards")
		return 2
	}
	// Count 传 0：跟随目录清单，没有清单就是 1。
	sh, err := shard.Open(shard.Options{Dir: *dir, Engine: engine.Options{BlockCacheSize: *cacheMB << 20}})
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开失败（lidb 是否还在运行？）: %v\n", err)
		return 1
	}
	defer sh.Close()
	before := sh.Len()
	res, err := sh.Reshard(*n)
	if err != nil {
		fmt.Fprintf(os.Stderr, "迁移失败: %v\n", err)
		return 1
	}
	fmt.Printf("分片数 %d → %d，记录 %d 条、向量 %d 条，写入键 %d 个（%.1f MiB），用时 %d ms\n",
		before, res.NewShards, res.Records, res.Vectors, res.KeysWritten,
		float64(res.BytesWritten)/(1<<20), res.ElapsedMs)
	if res.BackupDir != "" {
		fmt.Printf("旧数据保留在 %s，确认无误后可删除\n", res.BackupDir)
	}
	return 0
}

func runVerify(args []string) int {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	dir := fs.String("dir", "", "数据库目录")
	table := fs.String("table", "", "表名")
	fix := fs.Bool("fix", false, "修复差异（索引向记录看齐）")
	cacheMB := fs.Int64("block-cache-mb", 64, "块缓存（MiB）")
	_ = fs.Parse(args)
	if *dir == "" || *table == "" {
		fmt.Fprintln(os.Stderr, "verify 需要 -dir 与 -table")
		return 2
	}
	sh, err := shard.Open(shard.Options{Dir: *dir, Engine: engine.Options{BlockCacheSize: *cacheMB << 20}})
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开失败: %v\n", err)
		return 1
	}
	defer sh.Close()
	rep, err := sh.VerifyIndex(*table, *fix, 100)
	if err != nil {
		fmt.Fprintf(os.Stderr, "校验失败: %v\n", err)
		return 1
	}
	fmt.Printf("表 %s：记录 %d、字段索引 %d、排序索引 %d、TTL %d/%d，缺失 %d、悬空 %d",
		rep.Table, rep.Records, rep.FieldKeys, rep.SortKeys, rep.TTLKeys, rep.ExpKeys, rep.Missing, rep.Dangling)
	if *fix {
		fmt.Printf("，已修复 %d", rep.Fixed)
	}
	fmt.Println()
	for _, iss := range rep.Issues {
		fmt.Printf("  - %s %s %s\n", iss.Kind, iss.Key, iss.Detail)
	}
	if rep.Truncated {
		fmt.Println("  （差异超过上限，只显示了前 100 条；用 -fix 直接修）")
	}
	if !rep.Consistent {
		return 1
	}
	return 0
}

func runTables(args []string) int {
	fs := flag.NewFlagSet("tables", flag.ExitOnError)
	dir := fs.String("dir", "", "数据库目录")
	cacheMB := fs.Int64("block-cache-mb", 64, "块缓存（MiB）")
	_ = fs.Parse(args)
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "tables 需要 -dir")
		return 2
	}
	sh, err := shard.Open(shard.Options{Dir: *dir, Engine: engine.Options{BlockCacheSize: *cacheMB << 20}})
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开失败: %v\n", err)
		return 1
	}
	defer sh.Close()
	tables, err := sh.Tables()
	if err != nil {
		fmt.Fprintf(os.Stderr, "统计失败: %v\n", err)
		return 1
	}
	for _, tb := range tables {
		fmt.Printf("%-32s 记录 %7d\n", tb.Table, tb.Records)
	}
	if len(tables) == 0 {
		fmt.Println("（没有表）")
	}
	return 0
}
