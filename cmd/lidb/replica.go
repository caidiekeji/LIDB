package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/caidiekeji/LIDB/internal/api2"
	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/shard"
)

// 从库的拉取循环。
//
// 为什么放在 lidb 进程里而不是又一个独立二进制：从库必须拒绝本地写、按主库的 ts
// 落盘，这两件事都要碰存储层内部状态。同进程做，语义只有一处（没有「ctl 改了但
// 服务不知道」的窗口）；独立进程会多一层需要保持同步的假设。

// replTarget 抹平单库/分片：从库要按片维护自己的游标。
type replTarget interface {
	ReplShards() int
	ReplApply(shard int, recs []arc.ReplRecord) (uint64, error)
	ReplHead(shard int) uint64
}

type replEngineTarget struct{ e *engine.Engine }

func (t replEngineTarget) ReplShards() int { return 1 }
func (t replEngineTarget) ReplApply(_ int, recs []arc.ReplRecord) (uint64, error) {
	return t.e.ApplyReplicated(recs)
}
func (t replEngineTarget) ReplHead(int) uint64 { return t.e.LastTs() }

type replShardTarget struct{ s *shard.Shards }

func (t replShardTarget) ReplShards() int { return t.s.Len() }
func (t replShardTarget) ReplApply(i int, recs []arc.ReplRecord) (uint64, error) {
	return t.s.ApplyReplicated(i, recs)
}
func (t replShardTarget) ReplHead(i int) uint64 { return t.s.ShardLastTs(i) }

func asReplTarget(store api2.Store) (replTarget, bool) {
	switch s := store.(type) {
	case *engine.Engine:
		return replEngineTarget{e: s}, true
	case *shard.Shards:
		return replShardTarget{s: s}, true
	}
	return nil, false
}

// replAheadGrace 是「从库声称领先主库」允许持续多久。
//
// 正常情况下 after>head 只是「主库已把记录写进 WAL、内存表水位还没跟上」的瞬时错位
// （两侧水位都由同一个 submitted 水位算，正常不会出现，但网络乱序、主库刚重启等
// 边界仍可能报一次）。只有持续领先才说明这块盘属于另一个主库或被人写过——那时必须停。
// 旧版本把 409 一律当 fatal，实测在 5 万条压测中从库追到 ts=199599 时被主库
// 「head=199598」踢死，从库就这样在持续写入下自杀。
var replAheadGrace = 30 * time.Second

// runReplica 持续把主库的 WAL 拉到本地。任何「追不上」的状态都直接退出进程，
// 不降级成「只写本地」——从库一旦开始接受本地写，它就不再是从库了。
func runReplica(ctx context.Context, store api2.Store, upstream, token, id string, interval time.Duration, watch *replWatch) error {
	tgt, ok := asReplTarget(store)
	if !ok {
		return fmt.Errorf("replica: this store does not support replication")
	}
	base := strings.TrimRight(upstream, "/")
	if _, err := url.Parse(base); err != nil {
		return fmt.Errorf("replica: bad -replica-of %q: %w", upstream, err)
	}
	client := &http.Client{Timeout: 30 * time.Second}

	// 起步自检：本地必须先有一份与主库同源的基线（空目录直接拉是 gap）。
	for i := 0; i < tgt.ReplShards(); i++ {
		local := tgt.ReplHead(i)
		head, err := replProbe(client, base, token, id, i, local)
		if err != nil {
			return err
		}
		if local == 0 && head > 0 {
			return fmt.Errorf("replica: shard %d is empty but primary is at ts=%d; "+
				"bootstrap first: `lidbctl snapshot` on the primary + `lidbctl restore` into this dir, "+
				"then start this replica again", i, head)
		}
		if local > head {
			return fmt.Errorf("replica: shard %d local ts=%d is AHEAD of primary ts=%d; "+
				"refusing to continue (this replica belonged to another primary)", i, local, head)
		}
	}
	log.Printf("replica: %d shard(s) accepted, upstream %s, id %s", tgt.ReplShards(), base, id)

	aheadSince := make([]time.Time, tgt.ReplShards())
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		moved := false
		for i := 0; i < tgt.ReplShards(); i++ {
			after := tgt.ReplHead(i)
			recs, head, err := replFetch(client, base, token, id, i, after, after, 512)
			if err != nil {
				if ae, ok := err.(aheadErr); ok {
					if aheadSince[i].IsZero() {
						aheadSince[i] = time.Now()
					}
					if waited := time.Since(aheadSince[i]); waited > replAheadGrace {
						return fmt.Errorf("replica: shard %d local ts=%d has been AHEAD of primary ts=%d for %s; "+
							"refusing to continue (this replica belonged to another primary, or was written locally): %s",
							i, after, ae.primaryTs, waited.Round(time.Second), ae.msg)
					}
					watch.failed(err)
					log.Printf("replica: shard %d local ts=%d > primary head ts=%d, treating as transient (retrying)", i, after, ae.primaryTs)
					time.Sleep(200 * time.Millisecond)
					continue
				}
				aheadSince[i] = time.Time{}
				if isFatalReplErr(err) {
					return err
				}
				watch.failed(err)
				log.Printf("replica: shard %d fetch: %v (will retry)", i, err)
				time.Sleep(time.Second)
				continue
			}
			aheadSince[i] = time.Time{}
			if len(recs) > 0 {
				if _, err := tgt.ReplApply(i, recs); err != nil {
					return fmt.Errorf("replica: shard %d apply: %w", i, err)
				}
				moved = true
				log.Printf("replica: shard %d applied %d record(s) up to ts=%d (primary head %d)",
					i, len(recs), tgt.ReplHead(i), head)
			}
			// 无论有没有新记录，这次拉取都证明「主库此刻还在、且它自报的水位就是 head」。
			// 故障切换的 RPO 闸门靠这两个数（见 replWatch.fresh），所以空拉也要记。
			watch.ok(i, tgt.ReplHead(i), head)
		}
		if !moved {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(interval):
			}
		}
	}
}

type fatalReplErr struct{ msg string }

func (e fatalReplErr) Error() string { return e.msg }

func isFatalReplErr(err error) bool {
	_, ok := err.(fatalReplErr)
	return ok
}

// aheadErr 是「这次 after 比主库报的 head 大」：默认当瞬时错位重试，
// 只有持续超过 replAheadGrace 才升级成致命错误（见 runReplica）。
type aheadErr struct {
	msg       string
	primaryTs uint64
}

func (e aheadErr) Error() string { return e.msg }

// replFetch 拉一批记录。applied 与 after 分开传：重试时 after 不变、applied 也不变，
// 只有真正落盘之后 applied 才前进（槽水位不会因为「拉到了但没存」而提前推进）。
func replFetch(c *http.Client, base, token, id string, shardIdx int, after, applied uint64, limit int) ([]arc.ReplRecord, uint64, error) {
	u := fmt.Sprintf("%s/v2/repl/wal?replica=%s&shard=%d&after=%d&applied=%d&limit=%d",
		base, url.QueryEscape(id), shardIdx, after, applied, limit)
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("X-Arc-Repl-Token", token)
	resp, err := c.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, 0, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusGone:
		return nil, 0, fatalReplErr{msg: "replica fell behind the primary's WAL retention: " + string(body) +
			"\nre-bootstrap: lidbctl snapshot (primary) + lidbctl restore (here), then restart this replica"}
	case http.StatusConflict:
		var pt struct {
			PrimaryTs uint64 `json:"primary_ts"`
		}
		_ = json.Unmarshal(body, &pt)
		return nil, 0, aheadErr{msg: "primary refused: " + string(body), primaryTs: pt.PrimaryTs}
	default:
		return nil, 0, fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var head struct {
		Head uint64 `json:"head"`
	}
	_ = json.Unmarshal(body, &head)
	recs, err := api2.DecodeReplRecords(body)
	if err != nil {
		return nil, 0, err
	}
	return recs, head.Head, nil
}

// replProbe 问主库「你现在到哪了」。
//
// 走 /v2/repl/status 而不是拉一条 WAL：拉 WAL 的请求在 after==head 时会挂成长轮询
// （启动自检要多等 1s），而且 410 的 body 里没有 head 字段——把 410 当成功解析会得到
// head=0，于是把「主库 WAL 已回收」误报成「本地领先主库」（实测踩到过）。
func replProbe(c *http.Client, base, token, id string, shardIdx int, local uint64) (uint64, error) {
	req, err := http.NewRequest("GET", base+"/v2/repl/status", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Arc-Repl-Token", token)
	resp, err := c.Do(req)
	if err != nil {
		return 0, fmt.Errorf("replica: cannot reach primary %s: %w", base, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		return 0, fmt.Errorf("replica: primary rejected the replication token")
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("replica: bad probe response (http %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var st struct {
		HeadTs []uint64 `json:"head_ts"`
	}
	if err := json.Unmarshal(body, &st); err != nil {
		return 0, fmt.Errorf("replica: bad probe response (http %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if shardIdx >= len(st.HeadTs) {
		return 0, fmt.Errorf("replica: primary reports %d shard(s) but we need shard %d", len(st.HeadTs), shardIdx)
	}
	return st.HeadTs[shardIdx], nil
}
