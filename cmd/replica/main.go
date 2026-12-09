// Command replica 基于 /v2/changes 增量变更流，把主库收敛到本地只读副本。
//
// 单主单副本、最终一致：上游按 (since, after) 双游标吐出「每键最新版本」，
// 副本用同一套引擎写路径重放（记录、字段索引、HNSW 全部由引擎自己维护），
// checkpoint 落在副本目录下，重启后从断点继续。
//
// 边界：分片模式的主库没有全局有序的 ts，变更流不成立，上游会返回 501。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/caidiekeji/LIDB/internal/engine"
)

type change struct {
	Key   string `json:"key"`
	Ts    uint64 `json:"ts"`
	Del   bool   `json:"del"`
	Value []byte `json:"value"`
}

type page struct {
	Changes  []change `json:"changes"`
	Count    int      `json:"count"`
	RawCount int      `json:"raw_count"`
	After    string   `json:"after"`
	MaxTs    uint64   `json:"max_ts"`
	LastTs   uint64   `json:"last_ts"`
	// 分片库用这两个字段做增量：Cursors 是「每片已同步到的 ts」，Round 是本轮
	// 开始时刻每片的 ts 快照。单库模式下它们为空串。
	Cursors string `json:"cursors"`
	Round   string `json:"round"`
	Sharded bool   `json:"sharded"`
}

// state 是副本 checkpoint：ts 表示「ts<=ts 的变更都已应用」，after 是上一批最后一条 key。
// 分片库没有全局 ts，用 Cursors（每片水位）与 Round（本轮开始时的各片 ts）代替 Ts。
type state struct {
	Ts      uint64 `json:"ts"`
	After   string `json:"after"`
	Cursors string `json:"cursors,omitempty"`
	Round   string `json:"round,omitempty"`
}

func statePath(dir string) string { return filepath.Join(dir, "_replica.state") }

func loadState(dir string) (state, error) {
	var st state
	raw, err := os.ReadFile(statePath(dir))
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return st, err
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return st, fmt.Errorf("副本 checkpoint 损坏（%s）：%w", statePath(dir), err)
	}
	return st, nil
}

func saveState(dir string, st state) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := statePath(dir) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, statePath(dir))
}

// pullOnce 拉一批变更并重放，返回已应用条数与「上游是否还有下一批」。
// 判断依据是上游的原始批大小（raw_count），不是实际应用条数——一批可能全是
// 被过滤的内部键（#auth|/idx|），这时应用 0 条但仍然要继续翻页。
func pullOnce(client *http.Client, base, key string, eng *engine.Engine, dir string, limit int) (int, bool, error) {
	st, err := loadState(dir)
	if err != nil {
		return 0, false, err
	}
	q := url.Values{}
	q.Set("since", strconv.FormatUint(st.Ts, 10))
	q.Set("limit", strconv.Itoa(limit))
	if st.After != "" {
		q.Set("after", st.After)
	}
	if st.Cursors != "" {
		q.Set("cursors", st.Cursors)
	}
	if st.Round != "" {
		q.Set("round", st.Round)
	}
	req, err := http.NewRequest(http.MethodGet, base+"/v2/changes?"+q.Encode(), nil)
	if err != nil {
		return 0, false, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
	if err != nil {
		return 0, false, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, false, err
	}
	if res.StatusCode != http.StatusOK {
		return 0, false, fmt.Errorf("上游返回 %d: %.200s", res.StatusCode, raw)
	}
	var p page
	if err := json.Unmarshal(raw, &p); err != nil {
		return 0, false, fmt.Errorf("解析变更页: %w", err)
	}

	applied := 0
	for _, c := range p.Changes {
		if _, err := eng.ApplyChange(c.Key, c.Value, c.Del); err != nil {
			return applied, false, fmt.Errorf("重放 %s(ts=%d): %w", c.Key, c.Ts, err)
		}
		applied++
	}
	// 先应用后推进 checkpoint：崩在中间只会重复应用同一批（重放按 key 幂等），不会丢。
	next := st
	if p.After != "" {
		next.After = p.After
	}
	if p.MaxTs > next.Ts {
		next.Ts = p.MaxTs
	}
	if p.Sharded {
		// 分片库：本轮用 round 做 ts 过滤的基准，游标靠 after 推进。
		next.Round = p.Round
		if p.RawCount < limit {
			// 一轮扫完：本轮见过所有键的最新版本，每片水位可以推进到 round。
			next.Cursors = p.Round
			next.Round = ""
			next.After = ""
		}
	} else if p.RawCount < limit {
		// 本批没装满说明已到末尾：下一趟从新的 ts 起、游标清零，
		// 否则「ts 更新但键更小」的记录会被 after 游标挡掉。
		next.After = ""
	}
	if err := saveState(dir, next); err != nil {
		return applied, false, err
	}
	return applied, p.RawCount >= limit, nil
}

// replicate 反复拉取直到没有新数据（用于 -once 与测试）。
func replicate(client *http.Client, base, key string, eng *engine.Engine, dir string, limit int) (int, error) {
	total := 0
	for {
		n, more, err := pullOnce(client, base, key, eng, dir, limit)
		if err != nil {
			return total, err
		}
		total += n
		if !more {
			return total, nil
		}
	}
}

func main() {
	upstream := flag.String("upstream", os.Getenv("UPSTREAM"), "主库 base URL，如 http://127.0.0.1:8080")
	key := flag.String("key", os.Getenv("API_KEY"), "上游 API Key（需要 read 作用域）")
	dir := flag.String("dir", os.Getenv("REPLICA_DIR"), "本地副本目录")
	interval := flag.Duration("interval", 2*time.Second, "轮询间隔")
	limit := flag.Int("limit", 500, "每批拉取的变更数")
	once := flag.Bool("once", false, "一次性追平上游后退出（适合 cron / 初始化）")
	flag.Parse()

	if *upstream == "" || *dir == "" {
		log.Fatal("-upstream 与 -dir 必需")
	}
	base := strings.TrimRight(*upstream, "/")

	eng, err := engine.Open(engine.Options{Dir: *dir})
	if err != nil {
		log.Fatalf("open replica: %v", err)
	}
	defer eng.Close()

	client := &http.Client{Timeout: 30 * time.Second}
	if *once {
		n, err := replicate(client, base, *key, eng, *dir, *limit)
		if err != nil {
			log.Fatalf("同步失败: %v", err)
		}
		st, _ := loadState(*dir)
		log.Printf("追平完成：应用 %d 条，checkpoint ts=%d", n, st.Ts)
		return
	}
	for {
		n, _, err := pullOnce(client, base, *key, eng, *dir, *limit)
		if err != nil {
			log.Printf("同步失败: %v", err)
			time.Sleep(*interval)
			continue
		}
		st, _ := loadState(*dir)
		log.Printf("已应用 %d 条，checkpoint ts=%d", n, st.Ts)
		time.Sleep(*interval)
	}
}
