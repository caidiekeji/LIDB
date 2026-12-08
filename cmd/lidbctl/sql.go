package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"
)

// runSQL 是「自家连接方式」的命令行入口：一条语句 → 一个 HTTP 请求，鉴权用 API Key。
//
// 为什么不做成独立协议：HTTP 已经是这个服务唯一必须对外暴露的通道，
// 再发明一套线协议只会多一个要维护、要调试、要写驱动的东西。任何语言都能发这个请求，
// 而给人用的壳子就是这个终端。
//
// 两种用法：
//
//	lidbctl sql -key KEY -c "SELECT * FROM users"   # 一条语句，给脚本用
//	lidbctl sql -key KEY                            # 交互式，支持 \dt / \d 表名 / \q
func runSQL(args []string) int {
	fs := flag.NewFlagSet("sql", flag.ExitOnError)
	base := fs.String("addr", "http://127.0.0.1:9712", "服务地址")
	key := fs.String("key", os.Getenv("LIDB_KEY"), "API Key（也可用 LIDB_KEY 环境变量）")
	query := fs.String("c", "", "要执行的 SQL；留空则进入交互式终端（或从管道读取）")
	cacert := fs.String("cacert", "", "自签 CA 的 PEM 文件（服务用 -tls-cert 自签时给这个）")
	insecure := fs.Bool("insecure", false, "跳过服务端证书校验（仅限本机调试，中间人可篡改结果）")
	_ = fs.Parse(args)

	c, cerr := newClient(*base, *key, *cacert, *insecure)
	if cerr != nil {
		fmt.Fprintln(os.Stderr, cerr)
		return 2
	}
	if c.key == "" {
		fmt.Fprintln(os.Stderr, "缺少 API Key：用 -key 或 LIDB_KEY（服务首次启动会打印一把 admin Key）")
		return 2
	}
	if *query != "" {
		return c.runStatement(*query)
	}

	// 管道输入（echo "..." | lidbctl sql）按整段当脚本执行；终端输入才进交互模式。
	st, err := os.Stdin.Stat()
	if err == nil && st.Mode()&os.ModeCharDevice == 0 {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "读标准输入失败: %v\n", err)
			return 1
		}
		return c.runScript(string(b))
	}
	return c.repl()
}

// sqlClient 是这份 CLI 唯一的 HTTP 出口：不引第三方库，保持零依赖。
type sqlClient struct {
	base   string
	key    string
	client *http.Client
}

// newClient 构造 HTTP 客户端。默认用系统根证书校验服务端；
// -cacert 追加自签 CA（自建内网最常见），-insecure 明确关闭校验（只给本机调试，
// 名字写清楚代价：中间人可以任意改你看到的查询结果）。
func newClient(base, key, cacert string, insecure bool) (*sqlClient, error) {
	c := &sqlClient{base: strings.TrimRight(base, "/"), key: key}
	tr := &http.Transport{}
	switch {
	case insecure:
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
	case cacert != "":
		pem, err := os.ReadFile(cacert)
		if err != nil {
			return nil, fmt.Errorf("读 -cacert 失败: %v", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("-cacert %s 里没有可用的 PEM 证书", cacert)
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	c.client = &http.Client{Timeout: 60 * time.Second, Transport: tr}
	return c, nil
}

// httpClient 返回可用的客户端（零值 sqlClient 也能用）。
func (c *sqlClient) httpClient() *http.Client {
	if c.client != nil {
		return c.client
	}
	return &http.Client{Timeout: 60 * time.Second}
}

type sqlResult struct {
	Columns  []string `json:"columns"`
	Rows     [][]any  `json:"rows"`
	Tag      string   `json:"tag"`
	Affected int64    `json:"affected"`
}

// exec 发一条语句。返回 (结果, 0) 或 (nil, 退出码)。
func (c *sqlClient) exec(sql string) (*sqlResult, int) {
	body, _ := json.Marshal(map[string]any{"sql": sql})
	req, err := http.NewRequest(http.MethodPost, c.base+"/v2/sql", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintf(os.Stderr, "构造请求失败: %v\n", err)
		return nil, 1
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "请求失败（服务在 %s 吗？）: %v\n", c.base, err)
		return nil, 1
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "%s: %s\n", resp.Status, strings.TrimSpace(string(raw)))
		return nil, 1
	}
	var out sqlResult
	if err := json.Unmarshal(raw, &out); err != nil {
		fmt.Fprintf(os.Stderr, "解析响应失败: %v\n", err)
		return nil, 1
	}
	return &out, 0
}

// runStatement 执行一条语句并打印。
func (c *sqlClient) runStatement(sql string) int {
	res, code := c.exec(sql)
	if code != 0 {
		return code
	}
	printResult(res)
	return 0
}

// runScript 把一段脚本按分号切开逐条执行，遇到错误就停（脚本要失败得干脆）。
func (c *sqlClient) runScript(src string) int {
	for _, stmt := range splitStatements(src) {
		if code := c.runStatement(stmt); code != 0 {
			return code
		}
	}
	return 0
}

// repl 是交互式终端：多行输入直到分号，反斜杠命令走本地自省。
func (c *sqlClient) repl() int {
	fmt.Println("LIDB Shell（\\dt 列表 · \\d 表名 看结构 · \\? 帮助 · \\q 退出）")
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 64*1024), 4<<20)

	// 编辑中途 Ctrl-C 只清空当前缓冲；缓冲为空时再按才退出。
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)

	var buf strings.Builder
	prompt := "lidb> "
	for {
		select {
		case <-sig:
			if buf.Len() > 0 {
				buf.Reset()
				prompt = "lidb> "
				fmt.Println("^C")
				continue
			}
			fmt.Println()
			return 0
		default:
		}
		fmt.Print(prompt)
		if !in.Scan() {
			if err := in.Err(); err != nil {
				fmt.Fprintf(os.Stderr, "读输入失败: %v\n", err)
				return 1
			}
			fmt.Println()
			return 0
		}
		line := in.Text()
		trimmed := strings.TrimSpace(line)

		// 只在缓冲为空时把反斜杠当命令，避免误伤字符串里的反斜杠
		if buf.Len() == 0 && strings.HasPrefix(trimmed, "\\") {
			code, quit := c.slash(trimmed)
			if quit {
				return 0
			}
			if code != 0 {
				continue // 自省命令失败也不踢人
			}
			continue
		}
		if trimmed == "" && buf.Len() == 0 {
			continue
		}
		buf.WriteString(line)
		buf.WriteString("\n")
		if !strings.HasSuffix(strings.TrimSpace(buf.String()), ";") {
			prompt = "   -> "
			continue
		}
		src := buf.String()
		buf.Reset()
		prompt = "lidb> "
		for _, stmt := range splitStatements(src) {
			// 单条出错就报，不退出：交互式里一个笔误不该踢掉整个会话
			_ = c.runStatement(stmt)
		}
	}
}

// slash 处理本地自省命令。第二个返回值表示是否退出。
func (c *sqlClient) slash(cmd string) (int, bool) {
	fields := strings.Fields(cmd)
	switch fields[0] {
	case "\\q", "\\quit", "\\exit":
		return 0, true
	case "\\?", "\\h", "\\help":
		fmt.Println(`  \dt            列出所有表
  \d 表名        看某张表的列、类型、主键、索引
  \d             列全部表并逐张看结构
  \q             退出`)
		return 0, false
	case "\\dt", "\\d":
		if len(fields) >= 2 {
			return c.runStatement("DESCRIBE " + fields[1]), false
		}
		res, code := c.exec("SHOW TABLES")
		if code != 0 {
			return code, false
		}
		printResult(res)
		if fields[0] != "\\d" {
			return 0, false
		}
		// psql 的 \d 不带参数会给每张表的结构，这里保持同样的期待
		for _, row := range res.Rows {
			if len(row) == 0 {
				continue
			}
			if name, ok := row[0].(string); ok {
				fmt.Printf("\n表 %s\n", name)
				_ = c.runStatement("DESCRIBE " + name)
			}
		}
		return 0, false
	}
	fmt.Fprintf(os.Stderr, "未知命令 %s（\\? 看帮助）\n", fields[0])
	return 0, false
}

// splitStatements 按分号切语句，跳过空段。字符串字面量里的分号不切。
func splitStatements(src string) []string {
	var out []string
	var cur strings.Builder
	inStr := false
	for i := 0; i < len(src); i++ {
		ch := src[i]
		if ch == '\'' {
			// 单引号内的 '' 是转义的单引号
			if inStr && i+1 < len(src) && src[i+1] == '\'' {
				cur.WriteByte(ch)
				cur.WriteByte(src[i+1])
				i++
				continue
			}
			inStr = !inStr
		}
		if ch == ';' && !inStr {
			if s := strings.TrimSpace(cur.String()); s != "" {
				out = append(out, s)
			}
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}

// printResult 把结果集渲染成表格；无列（INSERT/UPDATE/DDL）只打印 tag。
func printResult(res *sqlResult) {
	if len(res.Columns) == 0 {
		if res.Tag != "" {
			fmt.Println(res.Tag)
		}
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 8, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(res.Columns, "\t"))
	for _, row := range res.Rows {
		cells := make([]string, len(row))
		for i, v := range row {
			cells[i] = cellText(v)
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	_ = tw.Flush()
	fmt.Printf("(%d 行)\n", len(res.Rows))
}

// cellText 把 JSON 标量渲染成终端里的样子：NULL 显示为 NULL，不显示成空串。
func cellText(v any) string {
	if v == nil {
		return "NULL"
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%g", x)
	case bool:
		if x {
			return "t"
		}
		return "f"
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}
