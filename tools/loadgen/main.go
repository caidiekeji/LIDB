// loadgen 是对 /v2 接口的压测客户端：先灌向量，再按指定并发做检索，
// 输出吞吐与 p50/p95/p99，用于给文档里的数字提供可复现来源。
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

var (
	base = flag.String("url", "http://127.0.0.1:8080", "服务地址")
	tok  = flag.String("token", "", "API Key")
	n    = flag.Int("n", 3000, "写入向量条数")
	dim  = flag.Int("dim", 64, "向量维度")
	w    = flag.Int("w", 8, "写并发")
	qr   = flag.Int("q", 1000, "检索次数")
	qc   = flag.Int("c", 1, "检索并发")
	k    = flag.Int("k", 10, "top-k")
	coll = flag.String("coll", "bench", "集合名")
)

func req(method, path string, body any) (int, error) {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	r, err := http.NewRequest(method, *base+path, rdr)
	if err != nil {
		return 0, err
	}
	r.Header.Set("Authorization", "Bearer "+*tok)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func genVecs(count int) [][]float32 {
	r := rand.New(rand.NewSource(1))
	vecs := make([][]float32, count)
	for i := range vecs {
		v := make([]float32, *dim)
		for j := range v {
			v[j] = float32(r.NormFloat64())
		}
		vecs[i] = v
	}
	return vecs
}

func main() {
	flag.Parse()
	if code, err := req("POST", "/v2/collections", map[string]any{"name": *coll, "dim": *dim, "metric": "cosine"}); err != nil || (code != 201 && code != 200) {
		fmt.Println("create collection failed:", code, err)
		return
	}
	vecs := genVecs(*n)
	var fails atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	chunk := (*n + *w - 1) / *w
	for wi := 0; wi < *w; wi++ {
		wg.Add(1)
		go func(wi int) {
			defer wg.Done()
			lo, hi := wi*chunk, (wi+1)*chunk
			if hi > *n {
				hi = *n
			}
			for i := lo; i < hi; i++ {
				code, err := req("PUT", fmt.Sprintf("/v2/collections/%s/vectors/%06d", *coll, i),
					map[string]any{"vector": vecs[i], "metadata": map[string]any{"i": i}})
				if err != nil || code != 200 {
					fails.Add(1)
				}
			}
		}(wi)
	}
	wg.Wait()
	ins := time.Since(start)
	fmt.Printf("写入 %d x dim%d @%d 并发: %.2fs, %.0f 条/秒, 失败=%d\n",
		*n, *dim, *w, ins.Seconds(), float64(*n)/ins.Seconds(), fails.Load())

	lat := make([]time.Duration, *qr)
	var qi atomic.Int64
	start = time.Now()
	for wi := 0; wi < *qc; wi++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			rr := rand.New(rand.NewSource(seed))
			for {
				i := int(qi.Add(1)) - 1
				if i >= *qr {
					return
				}
				q := vecs[rr.Intn(len(vecs))]
				t0 := time.Now()
				code, err := req("POST", fmt.Sprintf("/v2/collections/%s/search", *coll),
					map[string]any{"vector": q, "k": *k})
				if err != nil || code != 200 {
					fails.Add(1)
				}
				lat[i] = time.Since(t0)
			}
		}(int64(wi))
	}
	wg.Wait()
	elapsed := time.Since(start)
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	p := func(f float64) time.Duration { return lat[int(float64(len(lat)-1)*f)] }
	var mean time.Duration
	for _, d := range lat {
		mean += d
	}
	mean /= time.Duration(len(lat))
	fmt.Printf("检索 %d 次 @%d 并发: %.2fs, %.0f QPS, mean=%s p50=%s p95=%s p99=%s max=%s, 失败=%d\n",
		*qr, *qc, elapsed.Seconds(), float64(*qr)/elapsed.Seconds(),
		mean.Round(time.Microsecond), p(0.5).Round(time.Microsecond),
		p(0.95).Round(time.Microsecond), p(0.99).Round(time.Microsecond),
		lat[len(lat)-1].Round(time.Microsecond), fails.Load())
}
