// oltpbench 是面向电商交易形状的压测客户端：单行写、点查、主键范围扫、条件更新。
// 与 tools/loadgen（向量检索）分开：那个测 HNSW，这个测「下单/查单/改单」的链路。
//
// 用法（HTTPS + 严格模式）：
//
//	oltpbench -url https://127.0.0.1:9712 -token <key> -rows 20000 -c 16 -dur 30s
//
// 输出吞吐与 p50/p95/p99，失败按状态码分类计数——不要只看总 QPS，先看失败率。
package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

var (
	base    = flag.String("url", "https://127.0.0.1:9712", "服务地址")
	token   = flag.String("token", "", "API Key（write scope）")
	table   = flag.String("table", "bench_order", "压测表名")
	rows    = flag.Int("rows", 20000, "预置行数")
	conc    = flag.Int("c", 16, "并发")
	dur     = flag.Duration("dur", 30*time.Second, "压测时长")
	wInsert = flag.Int("insert", 20, "插入占比 %")
	wSelect = flag.Int("select", 50, "点查占比 %")
	wRange  = flag.Int("range", 20, "主键范围扫占比 %")
	wUpdate = flag.Int("update", 10, "条件更新占比 %")
	setup   = flag.Bool("setup", true, "压测前建表并预置数据")
	skipTLS = flag.Bool("insecure", true, "跳过证书校验（自签环境）")
)

var client = &http.Client{
	Timeout: 60 * time.Second,
	Transport: &http.Transport{
		MaxIdleConnsPerHost: 256,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
	},
}

type sqlResp struct {
	Rows  [][]any `json:"rows"`
	Tag   string  `json:"tag"`
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func sqlCall(q string, params ...any) (*sqlResp, int, error) {
	body, _ := json.Marshal(map[string]any{"sql": q, "params": params})
	req, err := http.NewRequest("POST", *base+"/v2/sql", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+*token)
	// 危险操作守卫要求显式确认：压测的 DROP TABLE 是刻意的（表名由 -table 指定）。
	req.Header.Set("X-LIDB-Danger", *table)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out sqlResp
	_ = json.Unmarshal(raw, &out)
	return &out, resp.StatusCode, nil
}

func mustSQL(q string, params ...any) {
	res, code, err := sqlCall(q, params...)
	if err != nil || code != 200 {
		fmt.Printf("setup failed: %v code=%d msg=%s\n", err, code, res.Error.Message)
		os.Exit(9)
	}
}

func main() {
	flag.Parse()
	if *skipTLS {
		http.DefaultTransport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	if *token == "" {
		fmt.Println("需要 -token")
		os.Exit(2)
	}

	if *setup {
		mustSQL(fmt.Sprintf("DROP TABLE IF EXISTS %s", *table))
		mustSQL(fmt.Sprintf("CREATE TABLE %s (id TEXT PRIMARY KEY, sku TEXT, qty INT, amount DECIMAL, updated INT)", *table))
		fmt.Printf("预置 %d 行…\n", *rows)
		t0 := time.Now()
		const chunk = 1000
		for i := 0; i < *rows; i += chunk {
			var vals bytes.Buffer
			for j := i; j < i+chunk && j < *rows; j++ {
				if j > i {
					vals.WriteString(",")
				}
				fmt.Fprintf(&vals, "('o%08d','sku%d',%d,%d.50,0)", j, j%500, j%10+1, (j%9+1)*100)
			}
			mustSQL(fmt.Sprintf("INSERT INTO %s (id, sku, qty, amount, updated) VALUES %s", *table, vals.String()))
		}
		fmt.Printf("预置完成：%.2fs（%.0f 行/秒）\n", time.Since(t0).Seconds(), float64(*rows)/time.Since(t0).Seconds())
	}

	total := *wInsert + *wSelect + *wRange + *wUpdate
	if total == 0 {
		fmt.Println("权重全 0")
		os.Exit(2)
	}
	pick := func(r *rand.Rand) byte {
		n := r.Intn(total)
		switch {
		case n < *wInsert:
			return 'i'
		case n < *wInsert+*wSelect:
			return 's'
		case n < *wInsert+*wSelect+*wRange:
			return 'r'
		default:
			return 'u'
		}
	}

	var ops, fails int64
	var failMu sync.Mutex
	failBy := map[string]int64{}
	firstFail := ""
	deadline := time.Now().Add(*dur)
	latMu := make([][]time.Duration, *conc)
	var wg sync.WaitGroup
	seq := int64(*rows)
	// 每轮插入自带随机前缀：否则多轮压测共用同一段 id，第二轮起全撞唯一约束，
	// 失败率 50% 往上，测出来的延迟全是冲突路径的。
	runTag := time.Now().UnixNano() % 1000000

	for w := 0; w < *conc; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(w)*7919 + 13))
			lats := make([]time.Duration, 0, 4096)
			for time.Now().Before(deadline) {
				start := time.Now()
				var err error
				var res *sqlResp
				code := 0
				switch pick(r) {
				case 'i':
					id := fmt.Sprintf("n%06d%08d", runTag, atomic.AddInt64(&seq, 1))
					res, code, err = sqlCall(fmt.Sprintf("INSERT INTO %s (id, sku, qty, amount, updated) VALUES ($1,$2,$3,$4,0)", *table),
						id, fmt.Sprintf("sku%d", r.Intn(500)), r.Intn(3)+1, 199.00)
				case 's':
					id := fmt.Sprintf("o%08d", r.Intn(*rows))
					res, code, err = sqlCall(fmt.Sprintf("SELECT id, amount FROM %s WHERE id = $1", *table), id)
					if err == nil && code == 200 && len(res.Rows) != 1 {
						err = fmt.Errorf("点查漏行")
					}
				case 'r':
					lo := fmt.Sprintf("o%08d", r.Intn(*rows-200))
					// 用含下界（首页写法）。这条路径此前会退化成全表扫（21 万行直接报
					// 扫描超限 400），补上 ListPageFrom 后才有 O(limit) 的区间定位。
					res, code, err = sqlCall(fmt.Sprintf("SELECT id FROM %s WHERE id >= $1 ORDER BY id LIMIT 20", *table), lo)
				case 'u':
					id := fmt.Sprintf("o%08d", r.Intn(*rows))
					res, code, err = sqlCall(fmt.Sprintf("UPDATE %s SET updated = $1 WHERE id = $2", *table), r.Intn(1000), id)
				}
				atomic.AddInt64(&ops, 1)
				lats = append(lats, time.Since(start))
				if err != nil || code != 200 {
					atomic.AddInt64(&fails, 1)
					key := fmt.Sprintf("code=%d", code)
					if err != nil {
						key = "transport"
					}
					failMu.Lock()
					failBy[key]++
					if firstFail == "" {
						msg := ""
						if res := res; res != nil {
							msg = res.Error.Message
						}
						firstFail = fmt.Sprintf("%s: %s", key, msg)
					}
					failMu.Unlock()
				}
			}
			latMu[w] = lats
		}(w)
	}
	wg.Wait()

	var all []time.Duration
	for _, l := range latMu {
		all = append(all, l...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	p := func(f float64) time.Duration {
		if len(all) == 0 {
			return 0
		}
		return all[int(float64(len(all)-1)*f)]
	}
	elapsed := dur.Seconds()
	fmt.Printf("\n=== OLTP 结果（表 %s，%d 并发，%.0fs，预置 %d 行）\n", *table, *conc, elapsed, *rows)
	fmt.Printf("总操作 %d，吞吐 %.0f ops/s，失败 %d（%.3f%%）\n",
		ops, float64(ops)/elapsed, fails, 100*float64(fails)/float64(max64(ops, 1)))
	fmt.Printf("延迟 mean=%s p50=%s p95=%s p99=%s max=%s\n",
		mean(all).Round(time.Microsecond), p(0.5).Round(time.Microsecond),
		p(0.95).Round(time.Microsecond), p(0.99).Round(time.Microsecond), p(1).Round(time.Microsecond))
	if len(failBy) > 0 {
		fmt.Println("首个失败样本：", firstFail)
		fmt.Println("失败分布：")
		for k, v := range failBy {
			fmt.Printf("  %s: %d\n", k, v)
		}
	}
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func mean(v []time.Duration) time.Duration {
	if len(v) == 0 {
		return 0
	}
	var s time.Duration
	for _, d := range v {
		s += d
	}
	return s / time.Duration(len(v))
}
