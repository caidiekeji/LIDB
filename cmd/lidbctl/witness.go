package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/caidiekeji/LIDB/internal/witness"
)

// witness 子命令：租约仲裁者。
//
// 它必须是一个**独立于两个数据库进程**的进程，否则「主库死了」和「仲裁者死了」
// 就变成同一件事，从库永远拿不到提升许可。它也不碰任何数据：只维护
// 「谁是主库、到几点为止」，因此可以跑在最小配置的机器上。
func runWitness(args []string) int {
	fs := flag.NewFlagSet("witness", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:9777", "监听地址")
	token := fs.String("token", os.Getenv("LIDB_WITNESS_TOKEN"), "共享密钥（客户端用 -witness-token 提供）")
	state := fs.String("state", "", "把「上一个持有者」落盘到这个文件（重启后据此判断能否安全续任主库）")
	_ = fs.Parse(args)

	l := witness.New(*token, *state)
	if *token == "" {
		// 没有密钥的仲裁者等于「谁都能宣布自己是主库」，宁可不启动。
		fmt.Fprintln(os.Stderr, "witness 需要 -token（或 LIDB_WITNESS_TOKEN）：无鉴权的仲裁者等于让任何人都能把主库踢掉")
		return 2
	}
	if *state == "" {
		log.Printf("witness: no -state file; after a restart this arbiter cannot tell whether another node took over, " +
			"so a primary that lost its lease will need -force-primary to come back")
	}
	srv := &http.Server{
		Addr:              *addr,
		Handler:           l.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	log.Printf("witness listening on %s (lease validity is decided per request by the client's ttl)", *addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("witness: %v", err)
		return 1
	}
	return 0
}