package main

// 账户相关的运维命令。
//
// 两条路各有各的场合：
//   - 在线（lidbctl user / login）：需要 admin 凭据，适合日常开号、重置别人密码；
//   - 离线（lidb -reset-admin / -passwd）：不需要任何凭据，适合「谁都进不去」的时候。
// 后者是刚需：只要能碰到数据目录，就有权恢复访问——这和 MySQL 的 --skip-grant-tables、
// Redis 改 ACL 文件是同一类思路；反过来，在线接口永远不给「无凭据改密」的后门。

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

func runUser(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, `用法：
  lidbctl user ls    [-addr URL] [-key KEY]
  lidbctl user add   -name NAME [-scope read|write|admin] [-password PW] [-addr URL] [-key KEY]
  lidbctl user passwd -name NAME [-password PW] [-no-force] [-addr URL] [-key KEY]
  lidbctl user scope -name NAME -scope read|write|admin [-addr URL] [-key KEY]
  lidbctl user rm    -name NAME [-addr URL] [-key KEY]`)
		return 2
	}
	sub := args[0]
	fs := flag.NewFlagSet("user "+sub, flag.ExitOnError)
	base := fs.String("addr", "http://127.0.0.1:9712", "服务地址")
	key := fs.String("key", os.Getenv("LIDB_KEY"), "admin API Key / 会话 token（也可用 LIDB_KEY）")
	name := fs.String("name", "", "用户名")
	scope := fs.String("scope", "", "角色：read | write | admin")
	password := fs.String("password", "", "密码；留空则交互式输入（不回显）")
	noForce := fs.Bool("no-force", false, "重置后不强制对方下次登录改密")
	cacert := fs.String("cacert", "", "自签 CA 的 PEM 文件")
	insecure := fs.Bool("insecure", false, "跳过服务端证书校验（仅限本机调试）")
	_ = fs.Parse(args[1:])

	if *key == "" {
		fmt.Fprintln(os.Stderr, "缺少凭据：用 -key 或 LIDB_KEY（可用 admin 账户登录换 token，见 lidbctl login）")
		return 2
	}
	c, cerr := newClient(*base, *key, *cacert, *insecure)
	if cerr != nil {
		fmt.Fprintln(os.Stderr, cerr)
		return 2
	}

	switch sub {
	case "ls":
		code, body := c.doJSON("GET", "/v2/users", nil)
		if code != 200 {
			return reportHTTP("列出账户", code, body)
		}
		var out struct {
			Users []struct {
				Username   string `json:"username"`
				Scope      string `json:"scope"`
				MustChange bool   `json:"must_change"`
				Updated    uint64 `json:"updated"`
			} `json:"users"`
		}
		_ = json.Unmarshal(body, &out)
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "用户名\t角色\t待改密\t版本")
		for _, u := range out.Users {
			fmt.Fprintf(tw, "%s\t%s\t%v\t%d\n", u.Username, u.Scope, u.MustChange, u.Updated)
		}
		_ = tw.Flush()
		return 0

	case "add":
		if *name == "" {
			fmt.Fprintln(os.Stderr, "缺少 -name")
			return 2
		}
		pw := *password
		if pw == "" {
			pw = promptPassword("设置密码（至少 8 位）：")
		}
		body, _ := json.Marshal(map[string]any{"username": *name, "password": pw, "scope": defaultScope(*scope)})
		code, resp := c.doJSON("POST", "/v2/users", body)
		if code != 201 {
			return reportHTTP("建账户", code, resp)
		}
		fmt.Printf("账户 %s 已创建，角色 %s\n", *name, defaultScope(*scope))
		return 0

	case "passwd":
		if *name == "" {
			fmt.Fprintln(os.Stderr, "缺少 -name")
			return 2
		}
		pw := *password
		if pw == "" {
			pw = promptPassword("新密码（至少 10 位，不能含用户名）：")
		}
		body, _ := json.Marshal(map[string]any{"password": pw, "must_change": !*noForce})
		code, resp := c.doJSON("POST", "/v2/users/"+*name+"/password", body)
		if code != 200 {
			return reportHTTP("重置密码", code, resp)
		}
		fmt.Printf("已重置 %s 的密码；该账户所有会话已作废", *name)
		if !*noForce {
			fmt.Print("，下次登录必须先改密")
		}
		fmt.Println()
		return 0

	case "scope":
		if *name == "" || *scope == "" {
			fmt.Fprintln(os.Stderr, "需要 -name 与 -scope")
			return 2
		}
		body, _ := json.Marshal(map[string]any{"scope": *scope})
		code, resp := c.doJSON("PATCH", "/v2/users/"+*name, body)
		if code != 200 {
			return reportHTTP("改角色", code, resp)
		}
		fmt.Printf("%s 的角色已改为 %s\n", *name, *scope)
		return 0

	case "rm":
		if *name == "" {
			fmt.Fprintln(os.Stderr, "缺少 -name")
			return 2
		}
		code, resp := c.doJSON("DELETE", "/v2/users/"+*name, nil)
		if code != 200 {
			return reportHTTP("删除账户", code, resp)
		}
		fmt.Printf("账户 %s 已删除（它的会话同时作废）\n", *name)
		return 0
	}
	fmt.Fprintf(os.Stderr, "未知子命令 %q\n", sub)
	return 2
}

// runLogin 用用户名密码换一把会话 token，并打印可直接喂给其它命令的用法。
func runLogin(args []string) int {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	base := fs.String("addr", "http://127.0.0.1:9712", "服务地址")
	user := fs.String("user", "", "用户名")
	password := fs.String("password", "", "密码；留空则交互式输入")
	ttl := fs.Int64("ttl", 0, "token 有效期（秒），默认 12 小时，上限 30 天")
	cacert := fs.String("cacert", "", "自签 CA 的 PEM 文件")
	insecure := fs.Bool("insecure", false, "跳过服务端证书校验（仅限本机调试）")
	_ = fs.Parse(args)

	if *user == "" {
		fmt.Fprintln(os.Stderr, "缺少 -user")
		return 2
	}
	pw := *password
	if pw == "" {
		pw = promptPassword("密码：")
	}
	body, _ := json.Marshal(map[string]any{"username": *user, "password": pw, "ttl_seconds": *ttl})
	c, cerr := newClient(*base, "", *cacert, *insecure)
	if cerr != nil {
		fmt.Fprintln(os.Stderr, cerr)
		return 2
	}
	code, resp := c.doJSON("POST", "/v2/auth/login", body)
	if code != 200 {
		return reportHTTP("登录", code, resp)
	}
	var out struct {
		Key        string `json:"key"`
		Username   string `json:"username"`
		Scope      string `json:"scope"`
		ExpiresAt  int64  `json:"expires_at"`
		MustChange bool   `json:"must_change"`
	}
	_ = json.Unmarshal(resp, &out)
	fmt.Printf("已登录：%s（%s），有效期至 %s\n", out.Username, out.Scope,
		time.Unix(out.ExpiresAt, 0).Format("2006-01-02 15:04:05"))
	fmt.Printf("export LIDB_KEY=%s\n", out.Key)
	if out.MustChange {
		fmt.Println("注意：这是管理员发的一次性密码，先改密才能用别的接口：")
		fmt.Println("  lidbctl passwd -old '<刚才的密码>'")
	}
	return 0
}

func (c *sqlClient) doJSON(method, path string, body []byte) (int, []byte) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, c.base+path, rdr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "构造请求失败: %v\n", err)
		return 0, nil
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "请求失败: %v\n", err)
		return 0, nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b
}

func reportHTTP(what string, code int, body []byte) int {
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	msg := e.Error.Message
	if msg == "" {
		msg = string(body)
	}
	fmt.Fprintf(os.Stderr, "%s 失败（HTTP %d）：%s\n", what, code, msg)
	if strings.Contains(msg, "reset-admin") || strings.Contains(msg, "last admin") {
		fmt.Fprintln(os.Stderr, "提示：最后一个管理员删不掉/降不了级。真锁死了就停服务，跑：lidb -dir <数据目录> -reset-admin")
	}
	return 1
}

func defaultScope(s string) string {
	if s == "" {
		return "write"
	}
	return s
}

// promptPassword 从终端读密码。没有终端（管道/CI）时退回读一行标准输入，
// 这样 `echo pw | lidbctl user add -name x` 也能脚本化。
func promptPassword(hint string) string {
	fmt.Fprint(os.Stderr, hint)
	st, err := os.Stdin.Stat()
	if err == nil && st.Mode()&os.ModeCharDevice != 0 {
		// 终端：不回显
		if pw, err := readPasswordNoEcho(); err == nil {
			fmt.Fprintln(os.Stderr)
			return pw
		}
	}
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimRight(line, "\r\n")
}

// runSelfPasswd 用当前 token 改自己的密码（管理员重置后强制改密就走这条）。
func runSelfPasswd(args []string) int {
	fs := flag.NewFlagSet("passwd", flag.ExitOnError)
	base := fs.String("addr", "http://127.0.0.1:9712", "服务地址")
	key := fs.String("key", os.Getenv("LIDB_KEY"), "会话 token（也可用 LIDB_KEY）")
	oldPw := fs.String("old", "", "当前密码")
	newPw := fs.String("new", "", "新密码；留空则交互式输入")
	cacert := fs.String("cacert", "", "自签 CA 的 PEM 文件")
	insecure := fs.Bool("insecure", false, "跳过服务端证书校验（仅限本机调试）")
	_ = fs.Parse(args)

	if *key == "" {
		fmt.Fprintln(os.Stderr, "缺少 token：先 lidbctl login -user <名字>，再 export LIDB_KEY=...")
		return 2
	}
	op, np := *oldPw, *newPw
	if op == "" {
		op = promptPassword("当前密码：")
	}
	if np == "" {
		np = promptPassword("新密码（至少 10 位，不能含用户名）：")
	}
	c, cerr := newClient(*base, *key, *cacert, *insecure)
	if cerr != nil {
		fmt.Fprintln(os.Stderr, cerr)
		return 2
	}
	body, _ := json.Marshal(map[string]any{"old_password": op, "new_password": np})
	code, resp := c.doJSON("POST", "/v2/auth/password", body)
	if code != 200 {
		return reportHTTP("改密", code, resp)
	}
	fmt.Println("密码已改；该账户的所有会话（含当前这把）已作废，请重新登录")
	return 0
}
