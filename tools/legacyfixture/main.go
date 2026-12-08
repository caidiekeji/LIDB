// Command legacyfixture 造一个「更名前」的库目录，用来验证 lidb -migrate 真的能搬。
//
// 为什么需要它：真实 0.9 时代的导出文件仓库里已经不留了，但迁移要验的是
// 「系统表叫 __arcdb_schema、用户数据都在」这个形态——拿真实引擎写出来即可复现，
// 造完就能用发行版二进制跑 -migrate 并查询，不需要纸张般的推断。
//
// 用法：go run ./tools/legacyfixture -dir /tmp/old
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"

	"github.com/caidiekeji/LIDB/internal/engine"
)

// 旧系统表名，故意写死字符串：迁就历史，不引用包内常量（常量改名时这里不该跟着变）。
const legacyCatalog = "__arcdb_schema"

func main() {
	dir := flag.String("dir", "", "要生成的旧库目录")
	flag.Parse()
	if *dir == "" {
		log.Fatal("-dir 必填")
	}
	eng, err := engine.Open(engine.Options{Dir: *dir, BlockCacheSize: 64 << 20})
	if err != nil {
		log.Fatalf("open: %v", err)
	}
	defer eng.Close()

	// 一张旧表：id + name + age
	schema := map[string]any{
		"table":   "orders",
		"columns": []map[string]string{{"name": "id", "type": "text"}, {"name": "amount", "type": "int"}},
		"primary": "id",
	}
	b, _ := json.Marshal(schema)
	if _, err := eng.PutRecord(legacyCatalog, "orders", b); err != nil {
		log.Fatalf("put schema: %v", err)
	}
	for i, amount := range []int{10, 20, 30} {
		doc, _ := json.Marshal(map[string]any{"id": fmt.Sprintf("o%d", i+1), "amount": amount})
		if _, err := eng.PutRecord("orders", fmt.Sprintf("o%d", i+1), doc); err != nil {
			log.Fatalf("put row: %v", err)
		}
	}
	fmt.Printf("旧库已生成：%s（系统表 %s 里 1 张表，orders 里 3 条记录）\n", *dir, legacyCatalog)
}
