package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/caidiekeji/LIDB/internal/shard"
)

// runCheck 校验库的结构完整性：层内不重叠、每个 SST 可读且首末键与清单一致、
// MANIFEST 与层结构对得上。
//
// 这些问题的共同点是「进程照跑、接口照答，只是某些键查不到」，靠业务侧看不出来，
// 必须有一个独立命令能对着一份目录（线上副本或已停机的库）直接体检。
func runCheck(args []string) int {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	dir := fs.String("dir", "", "数据库目录（服务未停时必须指向副本）")
	encKey := fs.String("enc-key-file", "", "数据目录的加密密钥文件")
	cacheMB := fs.Int64("block-cache-mb", 64, "块缓存（MiB）")
	_ = fs.Parse(args)
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "check 需要 -dir")
		return 2
	}
	opts, err := offlineOpts(*dir, *encKey, *cacheMB)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	begin := time.Now()
	sh, err := shard.Open(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开失败（服务是否还在跑？）: %v\n", err)
		return 1
	}
	issues, err := sh.Verify()
	shards := sh.Len()
	sh.Close()
	if err != nil {
		fmt.Fprintf(os.Stderr, "校验中断: %v\n", err)
		return 1
	}
	if len(issues) == 0 {
		fmt.Printf("结构校验通过：%d 个分片，无层内重叠、无不可读文件、清单与层结构一致（%s）\n",
			shards, time.Since(begin).Round(time.Millisecond))
		return 0
	}
	fmt.Printf("结构校验发现 %d 处问题（%d 个分片，%s）：\n", len(issues), shards, time.Since(begin).Round(time.Millisecond))
	for _, is := range issues {
		fmt.Printf("  %s\n", is.String())
	}
	return 1
}
