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

	"github.com/caidiekeji/LIDB/internal/policy"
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
  lidbctl key add -name NAME -scope read|write|admin [-tables a,b] [-allow-ddl] [-ttl 720h]
                 [-row "t.col>=v"] [-row "t.col in (a,b)"] [-mask-col "t.col=last4"]
                 [-deny-col "t.c1,t.c2"] [-addr URL] [-key KEY]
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
	rowFlags := multiFlag{}
	fs.Var(&rowFlags, "row", `行级策略（可重复）："表.列=值1,值2" 或 "表.列>=值" "表.列<值" "表.列 in (a,b)"`)
	exprFlags := multiFlag{}
	fs.Var(&exprFlags, "row-expr", `行级策略表达式（可重复）："表=dept = 3 OR owner = 'me'"、"docs=id IN (SELECT id FROM allowed)"`)
	colFlags := multiFlag{}
	fs.Var(&colFlags, "deny-col", `列级隐藏 "表.列1,表.列2"（可重复；列名对这条 Key 不可见、不可写）`)
	maskFlags := multiFlag{}
	fs.Var(&maskFlags, "mask-col", `列级掩码 "表.列=full|last4|email"（可重复；值变成掩码，可 SELECT 但不可写）`)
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
				PolicyRows  int      `json:"policy_rows"`
				PolicyCols  int      `json:"policy_cols"`
				Owner       string   `json:"owner"`
				Expires     uint64   `json:"expires"`
				Expired     bool     `json:"expired"`
			} `json:"keys"`
		}
		_ = json.Unmarshal(body, &out)
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "指纹\t名字\t作用域\t表\tDDL\t策略\t属主\t过期")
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
			pol := "-"
			if k.PolicyRows > 0 || k.PolicyCols > 0 {
				pol = fmt.Sprintf("行%d/列%d", k.PolicyRows, k.PolicyCols)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%v\t%s\t%s\t%s\n", k.Fingerprint, k.Name, k.Scope, tbs, k.AllowDDL, pol, owner, exp)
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
		if pol, err := buildPolicy(rowFlags, exprFlags, colFlags, maskFlags); err != nil {
			fmt.Fprintf(os.Stderr, "-row/-deny-col/-mask-col 不合法: %v\n", err)
			return 2
		} else if pol != nil {
			payload["policy"] = pol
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

// multiFlag 收集可重复给出的 flag（-row 有时不止一条）。
type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, "; ") }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

// buildPolicy 把命令行写法转成 /v2/keys 的 policy 结构。
//
//	-row "orders.tenant=acme,acme-sg"      → {op:"=", values:[acme,acme-sg]}（等值多值 = in）
//	-row "orders.amount>=1000"             → {op:">=", value:"1000"}
//	-row "orders.status in (paid,refunded)"→ {op:"in", values:[paid,refunded]}
//	-deny-col "orders.card_no"             → 隐藏
//	-mask-col "orders.card_no=last4"       → 掩码
//
// 解析失败一律报错退出：悄悄丢掉一条策略，等于给了比预期更大的权限。
func buildPolicy(rows, exprs, cols, masks multiFlag) (map[string]any, error) {
	pol := map[string]any{}
	if len(rows) > 0 || len(exprs) > 0 {
		arr := make([]map[string]any, 0, len(rows)+len(exprs))
		for _, raw := range rows {
			rule, err := parseRowRule(raw)
			if err != nil {
				return nil, err
			}
			arr = append(arr, rule)
		}
		for _, raw := range exprs {
			tbl, expr, ok := strings.Cut(raw, "=")
			table := strings.TrimSpace(tbl)
			body := strings.TrimSpace(expr)
			if !ok || table == "" || body == "" {
				return nil, fmt.Errorf(`表达式要写成 表=条件：%q（例："docs=dept = 3 OR owner = 'me'"）`, raw)
			}
			// 语法不在本地校验：执行器在服务端，本地自己拼一个解析器只会两套规则。
			// POST /v2/keys 会用 sqlcore.CheckPolicyExpr 校验并回报具体错误。
			arr = append(arr, map[string]any{"table": strings.ToLower(table), "expr": body})
		}
		pol["rows"] = arr
	}
	if len(cols) > 0 {
		arr, err := groupCols(cols, "")
		if err != nil {
			return nil, err
		}
		pol["cols"] = arr
	}
	if len(masks) > 0 {
		byMask := map[string][]string{}
		var order []string
		for _, raw := range masks {
			spec := strings.TrimSpace(raw)
			eq := strings.LastIndex(spec, "=")
			if eq <= 0 || eq == len(spec)-1 {
				return nil, fmt.Errorf("掩码要写成 表.列=算法：%q（full / last4 / email / hash / keep:N / tail:N / pattern:<模板>）", raw)
			}
			left, mask := spec[:eq], strings.TrimSpace(spec[eq+1:])
			table, column, ok := strings.Cut(left, ".")
			if !ok || table == "" || column == "" {
				return nil, fmt.Errorf("列要写成 表.列：%q", left)
			}
			// 掩码算法在这里就归一化：服务端也要校验一遍，但让 CLI 先报错，
			// 免得「签发了才发现写错」，也保证同一种算法不会因为大小写被分成两条规则。
			norm, err := policy.NormalizedMask(mask)
			if err != nil {
				return nil, err
			}
			mask = norm
			key := strings.ToLower(strings.TrimSpace(table)) + "|" + mask
			if _, seen := byMask[key]; !seen {
				order = append(order, key)
			}
			byMask[key] = append(byMask[key], strings.TrimSpace(column))
		}
		arr, _ := pol["cols"].([]map[string]any)
		for _, key := range order {
			table, mask, _ := strings.Cut(key, "|")
			arr = append(arr, map[string]any{"table": table, "columns": byMask[key], "mask": mask})
		}
		pol["cols"] = arr
	}
	if len(pol) == 0 {
		return nil, nil
	}
	return pol, nil
}

// parseRowRule 解析一条行级规则：先看 in / not in，再找比较符（长的先试）。
func parseRowRule(raw string) (map[string]any, error) {
	spec := strings.TrimSpace(raw)
	lower := strings.ToLower(spec)
	for _, kw := range []string{" not in ", " in "} {
		if i := strings.Index(lower, kw); i > 0 {
			left := strings.TrimSpace(spec[:i])
			right := strings.TrimSpace(spec[i+len(kw):])
			right = strings.TrimPrefix(right, "(")
			right = strings.TrimSuffix(right, ")")
			table, column, ok := strings.Cut(left, ".")
			if !ok || table == "" || column == "" {
				return nil, fmt.Errorf("列要写成 表.列：%q", left)
			}
			var vals []string
			for _, v := range strings.Split(right, ",") {
				if v = strings.TrimSpace(v); v != "" {
					vals = append(vals, v)
				}
			}
			if len(vals) == 0 {
				return nil, fmt.Errorf("至少要给一个值：%q", raw)
			}
			op := "in"
			if strings.Contains(kw, "not") {
				op = "not in"
			}
			return map[string]any{"table": strings.ToLower(strings.TrimSpace(table)),
				"column": strings.TrimSpace(column), "op": op, "values": vals}, nil
		}
	}
	op := ""
	idx := -1
	for _, cand := range []string{">=", "<=", "!=", "<>", ">", "<", "="} {
		if i := strings.Index(spec, cand); i > 0 {
			op, idx = cand, i
			break
		}
	}
	if idx <= 0 {
		return nil, fmt.Errorf("缺少比较符或值：%q（应为 表.列=值 / 表.列>=值 / 表.列 in (a,b)）", raw)
	}
	left, right := strings.TrimSpace(spec[:idx]), strings.TrimSpace(spec[idx+len(op):])
	table, column, ok := strings.Cut(left, ".")
	if !ok || table == "" || column == "" {
		return nil, fmt.Errorf("列要写成 表.列：%q", left)
	}
	if right == "" {
		return nil, fmt.Errorf("缺少值：%q", raw)
	}
	if op == "=" {
		var vals []string
		for _, v := range strings.Split(right, ",") {
			if v = strings.TrimSpace(v); v != "" {
				vals = append(vals, v)
			}
		}
		if len(vals) == 0 {
			return nil, fmt.Errorf("至少要给一个值：%q", raw)
		}
		// 单值是 "="，多值是 "in"：语义上等价，写成 in 让存储与执行都只走一条路径。
		if len(vals) == 1 {
			return map[string]any{"table": strings.ToLower(strings.TrimSpace(table)),
				"column": strings.TrimSpace(column), "op": "=", "value": vals[0]}, nil
		}
		return map[string]any{"table": strings.ToLower(strings.TrimSpace(table)),
			"column": strings.TrimSpace(column), "op": "in", "values": vals}, nil
	}
	if op == "<>" {
		op = "!="
	}
	return map[string]any{"table": strings.ToLower(strings.TrimSpace(table)),
		"column": strings.TrimSpace(column), "op": op, "value": right}, nil
}

// groupCols 把 "表.列1,表.列2" 按表归组（隐藏列）。
func groupCols(cols multiFlag, mask string) ([]map[string]any, error) {
	byTable := map[string][]string{}
	var order []string
	for _, raw := range cols {
		for _, one := range strings.Split(raw, ",") {
			one = strings.TrimSpace(one)
			if one == "" {
				continue
			}
			table, column, ok := strings.Cut(one, ".")
			if !ok || table == "" || column == "" {
				return nil, fmt.Errorf("列要写成 表.列：%q", one)
			}
			table = strings.ToLower(strings.TrimSpace(table))
			if _, seen := byTable[table]; !seen {
				order = append(order, table)
			}
			byTable[table] = append(byTable[table], strings.TrimSpace(column))
		}
	}
	arr := make([]map[string]any, 0, len(order))
	for _, t := range order {
		item := map[string]any{"table": t, "columns": byTable[t]}
		if mask != "" {
			item["mask"] = mask
		}
		arr = append(arr, item)
	}
	return arr, nil
}
