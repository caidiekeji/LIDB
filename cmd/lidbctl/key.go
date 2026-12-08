package main

// key / audit 两个运维子命令：都走 HTTP，复用同一套 admin 凭据。
//
// 为什么要有 key rm：Key 一旦泄露，能不能立刻作废决定了事故范围。
// 早先只有 POST /v2/keys 能发、不能列、不能删，等于「发出去的凭据永远有效」。

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

// parseTTL 只接受 Go 的时长写法（24h / 720h / 30m）：
// 不接受「7」这种裸数字，避免把 7 秒当成 7 天的灾难性误读。
func parseTTL(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("want 24h / 720h / 30m, got %q", s)
	}
	if d <= 0 {
		return 0, fmt.Errorf("ttl must be positive")
	}
	return d, nil
}

func runKey(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, `用法：
  lidbctl key ls  [-addr URL] [-key KEY]
  lidbctl key add -name NAME -scope read|write|admin [-tables a,b] [-allow-ddl] [-ttl 720h] [-addr URL] [-key KEY]
  lidbctl key rm  -fingerprint FP [-addr URL] [-key KEY]
  lidbctl key prune -keep FP1,FP2 [-addr URL] [-key KEY]`)
		return 2
	}
	sub := args[0]
	fs := flag.NewFlagSet("key "+sub, flag.ExitOnError)
	base := fs.String("addr", "http://127.0.0.1:9712", "服务地址")
	key := fs.String("key", os.Getenv("LIDB_KEY"), "admin API Key（也可用 LIDB_KEY）")
	name := fs.String("name", "", "Key 名字（给人和日志看的）")
	scope := fs.String("scope", "read", "作用域：read | write | admin")
	tables := fs.String("tables", "", "允许访问的表，逗号分隔（留空=全库）")
	allowDDL := fs.Bool("allow-ddl", false, "允许这条 Key 执行 DDL（默认不允许，admin 除外）")
	ttl := fs.String("ttl", "", "有效期，如 24h / 720h（留空=永不过期）")
	fp := fs.String("fingerprint", "", "要吊销的指纹（列表里的 fingerprint 列）")
	keep := fs.String("keep", "", "保留这些指纹，其余全部作废（逗号分隔）")
	cacert := fs.String("cacert", "", "自签 CA 的 PEM 文件")
	insecure := fs.Bool("insecure", false, "跳过服务端证书校验（仅限本机调试）")
	_ = fs.Parse(args[1:])

	if *key == "" {
		fmt.Fprintln(os.Stderr, "缺少凭据：用 -key 或 LIDB_KEY")
		return 2
	}
	c, cerr := newClient(*base, *key, *cacert, *insecure)
	if cerr != nil {
		fmt.Fprintln(os.Stderr, cerr)
		return 2
	}

	switch sub {
	case "ls":
		code, body := c.doJSON("GET", "/v2/keys", nil)
		if code != 200 {
			return reportHTTP("列出 Key", code, body)
		}
		var out struct {
			Count int `json:"count"`
			Keys  []struct {
				Fingerprint string   `json:"fingerprint"`
				Name        string   `json:"name"`
				Scope       string   `json:"scope"`
				Tables      []string `json:"tables"`
				AllowDDL    bool     `json:"allow_ddl"`
				Owner       string   `json:"owner"`
				Expires     uint64   `json:"expires"`
				Expired     bool     `json:"expired"`
			} `json:"keys"`
		}
		_ = json.Unmarshal(body, &out)
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "指纹\t名字\t作用域\t表\tDDL\t属主\t过期")
		for _, k := range out.Keys {
			tbs := "全库"
			if len(k.Tables) > 0 {
				tbs = strings.Join(k.Tables, ",")
			}
			exp := "永不过期"
			if k.Expires > 0 {
				exp = fmt.Sprintf("%d", k.Expires)
				if k.Expired {
					exp += "(已过期)"
				}
			}
			owner := k.Owner
			if owner == "" {
				owner = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%v\t%s\t%s\n", k.Fingerprint, k.Name, k.Scope, tbs, k.AllowDDL, owner, exp)
		}
		_ = tw.Flush()
		fmt.Printf("共 %d 把 Key（库内只有摘要，明文不可找回；泄露就 rm 掉重发）\n", out.Count)
		return 0

	case "add":
		if *name == "" {
			fmt.Fprintln(os.Stderr, "缺少 -name")
			return 2
		}
		payload := map[string]any{"name": *name, "scope": *scope, "allow_ddl": *allowDDL}
		if *tables != "" {
			var arr []string
			for _, t := range strings.Split(*tables, ",") {
				if t = strings.TrimSpace(t); t != "" {
					arr = append(arr, t)
				}
			}
			payload["tables"] = arr
		}
		if *ttl != "" {
			d, err := parseTTL(*ttl)
			if err != nil {
				fmt.Fprintf(os.Stderr, "-ttl 不合法: %v\n", err)
				return 2
			}
			payload["ttl_seconds"] = int64(d.Seconds())
		}
		body, _ := json.Marshal(payload)
		code, resp := c.doJSON("POST", "/v2/keys", body)
		if code != 201 {
			return reportHTTP("签发 Key", code, resp)
		}
		var out struct {
			Key         string `json:"key"`
			Fingerprint string `json:"fingerprint"`
		}
		_ = json.Unmarshal(resp, &out)
		fmt.Printf("%s\n", out.Key)
		fmt.Fprintf(os.Stderr, "已签发：指纹 %s（明文只显示这一次，请立刻存进密钥管理）\n", out.Fingerprint)
		return 0

	case "rm":
		if *fp == "" {
			fmt.Fprintln(os.Stderr, "缺少 -fingerprint")
			return 2
		}
		code, body := c.doJSON("DELETE", "/v2/keys/"+strings.TrimSpace(*fp), nil)
		if code != 200 {
			return reportHTTP("吊销 Key", code, body)
		}
		fmt.Printf("已吊销 %s\n", *fp)
		return 0

	case "prune":
		if *keep == "" {
			fmt.Fprintln(os.Stderr, "缺少 -keep（至少保留自己在用的那把）")
			return 2
		}
		code, body := c.doJSON("GET", "/v2/keys", nil)
		if code != 200 {
			return reportHTTP("列出 Key", code, body)
		}
		var out struct {
			Keys []struct {
				Fingerprint string `json:"fingerprint"`
			} `json:"keys"`
		}
		_ = json.Unmarshal(body, &out)
		keepSet := map[string]bool{}
		for _, k := range strings.Split(*keep, ",") {
			keepSet[strings.TrimSpace(k)] = true
		}
		n := 0
		for _, k := range out.Keys {
			if keepSet[k.Fingerprint] {
				continue
			}
			code, body := c.doJSON("DELETE", "/v2/keys/"+k.Fingerprint, nil)
			if code != 200 {
				return reportHTTP("吊销 "+k.Fingerprint, code, body)
			}
			n++
		}
		fmt.Printf("已作废 %d 把 Key，保留 %d 把\n", n, len(keepSet))
		return 0
	default:
		fmt.Fprintf(os.Stderr, "未知子命令 %q\n", sub)
		return 2
	}
}

func runAudit(args []string) int {
	fs := flag.NewFlagSet("audit", flag.ExitOnError)
	base := fs.String("addr", "http://127.0.0.1:9712", "服务地址")
	key := fs.String("key", os.Getenv("LIDB_KEY"), "admin API Key（也可用 LIDB_KEY）")
	limit := fs.Int("limit", 100, "最多显示多少条（新的在前）")
	cacert := fs.String("cacert", "", "自签 CA 的 PEM 文件")
	insecure := fs.Bool("insecure", false, "跳过服务端证书校验（仅限本机调试）")
	_ = fs.Parse(args)

	if *key == "" {
		fmt.Fprintln(os.Stderr, "缺少凭据：用 -key 或 LIDB_KEY")
		return 2
	}
	c, cerr := newClient(*base, *key, *cacert, *insecure)
	if cerr != nil {
		fmt.Fprintln(os.Stderr, cerr)
		return 2
	}
	code, body := c.doJSON("GET", fmt.Sprintf("/v2/audit?limit=%d", *limit), nil)
	if code != 200 {
		return reportHTTP("读取审计", code, body)
	}
	var out struct {
		Entries []struct {
			Seq    uint64 `json:"seq"`
			Time   string `json:"time"`
			Actor  string `json:"actor"`
			Action string `json:"action"`
			Target string `json:"target"`
			Result string `json:"result"`
			Detail string `json:"detail"`
			Remote string `json:"remote"`
		} `json:"entries"`
		Total int `json:"total"`
	}
	_ = json.Unmarshal(body, &out)
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "时间\t行动者\t动作\t对象\t结果\t来源\t备注")
	for _, e := range out.Entries {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.Time, e.Actor, e.Action, e.Target, e.Result, e.Remote, e.Detail)
	}
	_ = tw.Flush()
	fmt.Printf("共 %d 条（库内保留上限 %d 条，超出自动裁旧）\n", out.Total, 20000)
	return 0
}
