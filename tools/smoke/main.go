package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/caidiekeji/LIDB/internal/sqlcore"
	"github.com/caidiekeji/LIDB/lidbproto"
)

func show(v sqlcore.Value) string {
	switch v.K {
	case sqlcore.KNull:
		return "NULL"
	case sqlcore.KInt:
		return strconv.FormatInt(v.I, 10)
	case sqlcore.KFloat:
		return strconv.FormatFloat(v.F, 'g', -1, 64)
	case sqlcore.KText:
		return v.S
	case sqlcore.KBool:
		return strconv.FormatBool(v.B)
	default:
		return v.Text()
	}
}

func dump(tag string, res *sqlcore.Result, err error) {
	if err != nil {
		var pe *lidbproto.ProtoError
		if errors.As(err, &pe) {
			fmt.Printf("ERR code=%d state=%s msg=%s\n", pe.Code, pe.State, pe.Message)
			return
		}
		fmt.Printf("ERR other msg=%v\n", err)
		return
	}
	fmt.Printf("OK tag=%q rows=%d\n", tag, len(res.Rows))
	for _, r := range res.Rows {
		line := ""
		for i, c := range r {
			if i > 0 {
				line += "|"
			}
			line += show(c)
		}
		fmt.Printf("  %s\n", line)
	}
}

func main() {
	if len(os.Args) < 5 {
		fmt.Println("usage: probe <addr> <user> <pass> <query|exec|timeout|cursor|ping|tx> [args]")
		os.Exit(64)
	}
	addr, user, pass := os.Args[1], os.Args[2], os.Args[3]
	cmd := os.Args[4]
	cl, err := lidbproto.Dial(lidbproto.Options{Addr: addr, User: user, Password: pass, DialTimeout: 10 * time.Second})
	if err != nil {
		fmt.Printf("DIAL_ERR %v\n", err)
		os.Exit(2)
	}
	defer cl.Close()
	ctx := context.Background()
	switch cmd {
	case "ping":
		fmt.Printf("PING %v\n", cl.Ping(ctx))
	case "query":
		res, err := cl.Query(ctx, os.Args[5])
		dump("", res, err)
	case "exec":
		tag, n, err := cl.Exec(ctx, os.Args[5])
		dump(tag, &sqlcore.Result{Rows: nil}, err)
		if err == nil {
			fmt.Printf("AFFECTED %d\n", n)
		}
	case "timeout":
		ms, _ := strconv.Atoi(os.Args[5])
		res, err := cl.QueryTimeout(ctx, os.Args[6], time.Duration(ms)*time.Millisecond)
		dump("", res, err)
	case "fill":
		// fill <table> <rows>：按 1000 一批灌数据，用来造「扫描确实有耗时」的表。
		table := os.Args[5]
		n, _ := strconv.Atoi(os.Args[6])
		sql := fmt.Sprintf("INSERT INTO %s (id, n) VALUES ($1,$2)", table)
		for i := 0; i < n; i += 1000 {
			var sets [][]sqlcore.Value
			for j := i; j < i+1000 && j < n; j++ {
				sets = append(sets, []sqlcore.Value{
					sqlcore.TextVal(fmt.Sprintf("r%06d", j)), sqlcore.IntVal(int64(j)),
				})
			}
			if _, err := cl.Batch(ctx, sql, sets); err != nil {
				fmt.Printf("ERR batch at %d: %v\n", i, err)
				os.Exit(1)
			}
		}
		fmt.Printf("FILLED %d\n", n)
	case "cursor":
		page, _ := strconv.Atoi(os.Args[5])
		res, cur, err := cl.QueryPage(ctx, os.Args[6], page)
		dump("", res, err)
		if err == nil && cur != nil {
			more, done, err := cur.Fetch(ctx, page)
			dump("page2", more, err)
			fmt.Printf("DONE %v\n", done)
		}
	case "tx":
		// tx: 逐条执行参数里的语句（同一连接、同一会话）
		for _, stmt := range os.Args[5:] {
			tag, n, err := cl.Exec(ctx, stmt)
			fmt.Printf("STMT %q ", stmt)
			dump(tag, &sqlcore.Result{}, err)
			if err != nil {
				fmt.Printf("  affected=%d\n", n)
			}
		}
	default:
		fmt.Println("unknown cmd")
		os.Exit(64)
	}
}
