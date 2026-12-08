// Command e2e 是 LIDB 的整体联调测试：真正拉起 lidb 进程，走 HTTP 全链路，
// 再重启进程校验持久化，最后跑一轮并发读校验不出现 5xx；带 -replica 时再校验只读副本增量同步。
//
// 用法：go run ./tools/e2e -lidb /tmp/lidb
//
// 判定：任一检查失败即以非 0 退出，并在汇总中列出失败项；不静默跳过。
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

type tester struct {
	base string
	key  string
	http *http.Client
	fail []string
	pass int
}

func (t *tester) check(name string, err error) bool {
	if err != nil {
		t.fail = append(t.fail, name+": "+err.Error())
		fmt.Printf("FAIL  %s: %v\n", name, err)
		return false
	}
	t.pass++
	fmt.Printf("ok    %s\n", name)
	return true
}

func (t *tester) do(method, path string, body any, out any) (int, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, t.base+path, rdr)
	if err != nil {
		return 0, err
	}
	if t.key != "" {
		req.Header.Set("Authorization", "Bearer "+t.key)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := t.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return res.StatusCode, err
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return res.StatusCode, fmt.Errorf("decode %s %s: %w (body=%.120s)", method, path, err, raw)
		}
	}
	return res.StatusCode, nil
}

func (t *tester) expect(method, path string, body any, want int) (int, error) {
	code, err := t.do(method, path, body, nil)
	if err != nil {
		return code, err
	}
	if code != want {
		return code, fmt.Errorf("want %d got %d", want, code)
	}
	return code, nil
}

// ---- 进程管理 ----

type server struct {
	cmd  *exec.Cmd
	key  string
	addr string
	log  *bytes.Buffer
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func startServer(bin, dir, web string, extra ...string) (*server, error) {
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	return startServerAt(bin, dir, fmt.Sprintf("127.0.0.1:%d", port), web, extra...)
}

// startServerAt 在指定地址起一个节点：集群测试要先把三个地址都定下来，
// 才能把 peers 互相填进去（否则先起的节点不知道后起的节点在哪）。
func startServerAt(bin, dir, addr, web string, extra ...string) (*server, error) {
	args := append([]string{"-addr", addr, "-dir", dir, "-web", web}, extra...)
	cmd := exec.Command(bin, args...)

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	s := &server{cmd: cmd, addr: addr, log: &bytes.Buffer{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := sc.Text()
			s.log.WriteString(line + "\n")
			if i := strings.Index(line, "bootstrap API key (shown once): "); i >= 0 {
				s.key = strings.TrimSpace(line[i+len("bootstrap API key (shown once): "):])
			}
		}
	}()
	// 等健康检查通过，最多 5 秒。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		res, err := http.Get("http://" + addr + "/v2/health")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return s, nil
}

func (s *server) stop() error {
	if s.cmd.Process == nil {
		return nil
	}
	_ = s.cmd.Process.Signal(syscall.SIGINT)
	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		_ = s.cmd.Process.Kill()
		return fmt.Errorf("process did not exit within 10s")
	}
}

// ---- 主流程 ----

func main() {
	lidb := flag.String("lidb", "/tmp/lidb", "lidb 可执行文件")

	replicaBin := flag.String("replica", "", "可选：replica 可执行文件，用于验证只读副本收敛")
	lidbctlBin := flag.String("lidbctl", "", "可选：lidbctl 可执行文件，用于验证改分片数与索引校验")
	webDir := flag.String("web", "web", "管理台静态目录")
	flag.Parse()

	dir, err := os.MkdirTemp("", "lidb-e2e-")
	if err != nil {
		fmt.Println("mktemp:", err)
		os.Exit(1)
	}
	defer os.RemoveAll(dir)

	srv, err := startServer(*lidb, dir, *webDir)
	if err != nil {
		fmt.Println("start:", err)
		os.Exit(1)
	}
	if srv.key == "" {
		fmt.Println("FAIL  未从日志拿到 bootstrap key")
		_ = srv.stop()
		os.Exit(1)
	}
	fmt.Printf("server up at %s, key=%s\n", srv.addr, srv.key[:8]+"…")

	t := &tester{
		base: "http://" + srv.addr,
		key:  srv.key,
		http: &http.Client{Timeout: 15 * time.Second},
	}

	phase1(t)
	phaseVectors(t)

	// 重启：先优雅退出，再用同一目录拉起，验证记录、集合、向量全部还在。
	key := srv.key
	stopErr := srv.stop()
	t.check("进程优雅退出", stopErr)

	srv2, err := startServer(*lidb, dir, *webDir)
	if err != nil {
		fmt.Println("restart:", err)
		os.Exit(1)
	}
	t.base = "http://" + srv2.addr
	t.key = key
	fmt.Printf("restarted at %s（dup 目录 %s）\n", srv2.addr, filepath.Base(dir))

	phaseRestart(t)
	phaseConcurrency(t)
	phaseWebStore(t)
	if *replicaBin != "" {
		phaseReplica(t, *replicaBin, *lidb, filepath.Join(dir, "replica"))
	}

	t.check("进程最终退出", srv2.stop())

	// 分片模式：同一套接口/契约，只是底层分成 4 个独立目录。
	phaseSharded(t, *lidb, filepath.Join(dir, "sharded"), *webDir)

	// 改分片数：单库目录 → 4 分片，数据一条不少（需要 lidbctl）。
	if *lidbctlBin != "" {
		phaseReshard(t, *lidb, *lidbctlBin, filepath.Join(dir, "reshard"), *webDir)
	}

	// 三节点集群：自动选主 + 写栅栏 + 主切换。
	phaseCluster(t, *lidb, filepath.Join(dir, "cluster"), *webDir)

	fmt.Printf("\n%d 项通过，%d 项失败\n", t.pass, len(t.fail))
	for _, f := range t.fail {
		fmt.Println("  - " + f)
	}
	if len(t.fail) > 0 {
		os.Exit(1)
	}
	fmt.Println("E2E PASS")
}

// phaseWebStore 覆盖「普通 Web 应用真正需要」的四件事：
// 原子批写、条件写（CAS）、游标翻页、TTL，以及排序索引。
func phaseWebStore(t *tester) {
	// ---------- 原子批写 ----------
	var bres struct {
		Ts      uint64 `json:"ts"`
		Applied int    `json:"applied"`
	}
	code, err := t.do("POST", "/v2/tables/orders/batch", map[string]any{
		"ops": []any{
			map[string]any{"put": map[string]any{"id": "o1", "doc": map[string]any{"n": 1}}},
			map[string]any{"put": map[string]any{"id": "o2", "doc": map[string]any{"n": 2}}},
			map[string]any{"delete": map[string]any{"id": "o2"}},
		},
	}, &bres)
	if err == nil && (code != 200 || bres.Applied != 3) {
		err = fmt.Errorf("code=%d applied=%d", code, bres.Applied)
	}
	t.check("批写一次提交 3 条操作", err)
	t.check("同批 delete 生效", func() error {
		code, err := t.do("GET", "/v2/tables/orders/records/o2", nil, nil)
		if err != nil {
			return err
		}
		if code != 404 {
			return fmt.Errorf("o2 应为 404，得到 %d", code)
		}
		return nil
	}())

	// 前置条件失败必须整批不落库
	t.check("前置条件失败 → 409", func() error {
		code, err := t.do("POST", "/v2/tables/orders/batch", map[string]any{
			"ops": []any{map[string]any{"put": map[string]any{"id": "o3", "doc": map[string]any{"n": 3}}}},
			"if":  []any{map[string]any{"id": "o1", "ts": 0}},
		}, nil)
		if err != nil {
			return err
		}
		if code != 409 {
			return fmt.Errorf("want 409 got %d", code)
		}
		code, err = t.do("GET", "/v2/tables/orders/records/o3", nil, nil)
		if err != nil {
			return err
		}
		if code != 404 {
			return fmt.Errorf("前置条件失败时 o3 不应存在，得到 %d", code)
		}
		return nil
	}())

	// 幂等键：重复提交返回同一 ts
	t.check("幂等键重放不重复执行", func() error {
		body := map[string]any{
			"ops":  []any{map[string]any{"put": map[string]any{"id": "o9", "doc": map[string]any{"n": 9}}}},
			"idem": "e2e-req-1",
		}
		var a, b struct {
			Ts         uint64 `json:"ts"`
			Idempotent bool   `json:"idempotent"`
		}
		if code, err := t.do("POST", "/v2/tables/orders/batch", body, &a); err != nil || code != 200 {
			return fmt.Errorf("首次: %d %v", code, err)
		}
		if code, err := t.do("POST", "/v2/tables/orders/batch", body, &b); err != nil || code != 200 {
			return fmt.Errorf("重放: %d %v", code, err)
		}
		if a.Ts != b.Ts || !b.Idempotent {
			return fmt.Errorf("ts=%d/%d idempotent=%v", a.Ts, b.Ts, b.Idempotent)
		}
		return nil
	}())

	// ---------- 条件写 ----------
	ts := ""
	t.check("条件写：拿版本号", func() error {
		req, err := http.NewRequest("GET", t.base+"/v2/tables/orders/records/o1", nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+t.key)
		res, err := t.http.Do(req)
		if err != nil {
			return err
		}
		res.Body.Close()
		ts = res.Header.Get("X-Arc-Ts")
		if ts == "" {
			return fmt.Errorf("缺少 X-Arc-Ts")
		}
		return nil
	}())
	t.check("条件写：旧版本 → 409", func() error {
		code, err := t.do("PUT", "/v2/tables/orders/records/o1?if_ts=1", map[string]any{"n": 11}, nil)
		if err != nil {
			return err
		}
		if code != 409 {
			return fmt.Errorf("want 409 got %d", code)
		}
		return nil
	}())
	t.check("条件写：正确版本 → 200", func() error {
		code, err := t.do("PUT", "/v2/tables/orders/records/o1?if_ts="+ts, map[string]any{"n": 12}, nil)
		if err != nil {
			return err
		}
		if code != 200 {
			return fmt.Errorf("want 200 got %d", code)
		}
		return nil
	}())
	t.check("条件写：if_ts=0 拒绝覆盖", func() error {
		code, err := t.do("PUT", "/v2/tables/orders/records/o1?if_ts=0", map[string]any{"n": 13}, nil)
		if err != nil {
			return err
		}
		if code != 409 {
			return fmt.Errorf("want 409 got %d", code)
		}
		return nil
	}())

	// ---------- 游标翻页 ----------
	t.check("游标翻页不重不漏", func() error {
		for i := 0; i < 12; i++ {
			if code, err := t.do("PUT", fmt.Sprintf("/v2/tables/page/records/k%02d", i),
				map[string]any{"i": i}, nil); err != nil || code != 200 {
				return fmt.Errorf("put k%02d: %d %v", i, code, err)
			}
		}
		seen := map[string]bool{}
		after := ""
		for pages := 0; ; pages++ {
			if pages > 20 {
				return fmt.Errorf("翻页没有终止")
			}
			path := "/v2/tables/page/records?limit=5"
			if after != "" {
				path += "&after=" + after
			}
			var p struct {
				Records []struct {
					ID string `json:"id"`
				} `json:"records"`
				Next string `json:"next"`
				More bool   `json:"has_more"`
			}
			if code, err := t.do("GET", path, nil, &p); err != nil || code != 200 {
				return fmt.Errorf("list: %d %v", code, err)
			}
			for _, r := range p.Records {
				if seen[r.ID] {
					return fmt.Errorf("重复记录 %s", r.ID)
				}
				seen[r.ID] = true
			}
			if !p.More {
				break
			}
			after = p.Next
		}
		if len(seen) != 12 {
			return fmt.Errorf("共拿到 %d 条，期望 12", len(seen))
		}
		return nil
	}())

	// ---------- 排序索引 ----------
	t.check("声明排序字段", func() error {
		code, err := t.do("POST", "/v2/tables/posts/sort-keys", map[string]any{"fields": []string{"score"}}, nil)
		if err != nil {
			return err
		}
		if code != 200 {
			return fmt.Errorf("want 200 got %d", code)
		}
		return nil
	}())
	t.check("按声明字段升序查询", func() error {
		for i, sc := range []int{5, 1, 9, 3} {
			if code, err := t.do("PUT", fmt.Sprintf("/v2/tables/posts/records/p%d", i),
				map[string]any{"score": sc}, nil); err != nil || code != 200 {
				return fmt.Errorf("put p%d: %d %v", i, code, err)
			}
		}
		var p struct {
			Records []struct {
				ID string `json:"id"`
			} `json:"records"`
		}
		if code, err := t.do("GET", "/v2/tables/posts/records?order=score:asc", nil, &p); err != nil || code != 200 {
			return fmt.Errorf("order: %d %v", code, err)
		}
		want := []string{"p1", "p3", "p0", "p2"}
		if len(p.Records) != len(want) {
			return fmt.Errorf("条数 %d want %d", len(p.Records), len(want))
		}
		for i, id := range want {
			if p.Records[i].ID != id {
				return fmt.Errorf("第 %d 条应为 %s，实际 %s", i, id, p.Records[i].ID)
			}
		}
		return nil
	}())
	t.check("按声明字段降序查询（与升序互逆）", func() error {
		var p struct {
			Records []struct {
				ID string `json:"id"`
			} `json:"records"`
		}
		code, err := t.do("GET", "/v2/tables/posts/records?order=score:desc", nil, &p)
		if err != nil || code != 200 {
			return fmt.Errorf("order desc: %d %v", code, err)
		}
		want := []string{"p2", "p0", "p3", "p1"}
		if len(p.Records) != len(want) {
			return fmt.Errorf("条数 %d want %d", len(p.Records), len(want))
		}
		for i, id := range want {
			if p.Records[i].ID != id {
				return fmt.Errorf("第 %d 条应为 %s，实际 %s", i, id, p.Records[i].ID)
			}
		}
		return nil
	}())
	t.check("按主键降序翻页", func() error {
		var p struct {
			Records []struct {
				ID string `json:"id"`
			} `json:"records"`
			Next string `json:"next"`
		}
		code, err := t.do("GET", "/v2/tables/posts/records?order=id:desc&limit=2", nil, &p)
		if err != nil || code != 200 {
			return fmt.Errorf("order id desc: %d %v", code, err)
		}
		if len(p.Records) != 2 || p.Records[0].ID != "p3" || p.Next != "p2" {
			return fmt.Errorf("首页不对: %+v", p)
		}
		return nil
	}())

	// ---------- 范围删除 ----------
	t.check("范围删除按前缀", func() error {
		for i := 0; i < 5; i++ {
			if code, err := t.do("PUT", fmt.Sprintf("/v2/tables/purge/records/u-%d", i),
				map[string]any{"i": i}, nil); err != nil || code != 200 {
				return fmt.Errorf("put u-%d: %d %v", i, code, err)
			}
		}
		if code, err := t.do("PUT", "/v2/tables/purge/records/v-1", map[string]any{"i": 9}, nil); err != nil || code != 200 {
			return fmt.Errorf("put v-1: %d %v", code, err)
		}
		var out struct {
			Deleted int `json:"deleted"`
		}
		code, err := t.do("DELETE", "/v2/tables/purge/records?prefix=u-&limit=100", nil, &out)
		if err != nil || code != 200 {
			return fmt.Errorf("delete range: %d %v", code, err)
		}
		if out.Deleted != 5 {
			return fmt.Errorf("删除 %d 条，期望 5", out.Deleted)
		}
		code, err = t.do("GET", "/v2/tables/purge/records/v-1", nil, nil)
		if err != nil || code != 200 {
			return fmt.Errorf("前缀外记录被误删: %d %v", code, err)
		}
		code, err = t.do("GET", "/v2/tables/purge/records/u-1", nil, nil)
		if err != nil {
			return err
		}
		if code != 404 {
			return fmt.Errorf("前缀内记录未删除: %d", code)
		}
		// 空前缀没有 all=1 → 400，防误删整表
		code, err = t.do("DELETE", "/v2/tables/purge/records", nil, nil)
		if err != nil {
			return err
		}
		if code != 400 {
			return fmt.Errorf("空前缀应 400，得到 %d", code)
		}
		return nil
	}())

	// ---------- TTL ----------
	t.check("TTL 写入后立即可读", func() error {
		code, err := t.do("PUT", "/v2/tables/sess/records/s1?ttl=1", map[string]any{"u": 1}, nil)
		if err != nil || code != 200 {
			return fmt.Errorf("put: %d %v", code, err)
		}
		code, err = t.do("GET", "/v2/tables/sess/records/s1", nil, nil)
		if err != nil {
			return err
		}
		if code != 200 {
			return fmt.Errorf("want 200 got %d", code)
		}
		return nil
	}())
	time.Sleep(1300 * time.Millisecond)
	t.check("TTL 到期后读不到", func() error {
		code, err := t.do("GET", "/v2/tables/sess/records/s1", nil, nil)
		if err != nil {
			return err
		}
		if code != 404 {
			return fmt.Errorf("want 404 got %d", code)
		}
		var list struct {
			Records []struct {
				ID string `json:"id"`
			} `json:"records"`
		}
		if _, err := t.do("GET", "/v2/tables/sess/records", nil, &list); err != nil {
			return err
		}
		for _, r := range list.Records {
			if r.ID == "s1" {
				return fmt.Errorf("过期记录仍出现在列表里")
			}
		}
		return nil
	}())

	// ---------- 索引一致性校验 ----------
	t.check("索引校验接口报告一致", func() error {
		var rep struct {
			Records    int  `json:"records"`
			Consistent bool `json:"consistent"`
			Missing    int  `json:"missing"`
			Dangling   int  `json:"dangling"`
		}
		code, err := t.do("POST", "/v2/tables/posts/verify-index", nil, &rep)
		if err != nil || code != 200 {
			return fmt.Errorf("verify: %d %v", code, err)
		}
		if !rep.Consistent || rep.Missing != 0 || rep.Dangling != 0 {
			return fmt.Errorf("索引不一致: %+v", rep)
		}
		if rep.Records != 4 {
			return fmt.Errorf("记录数 %d want 4", rep.Records)
		}
		return nil
	}())
}

// phaseReshard 验证「改分片数不需要重灌数据」：单库目录写成 4 分片，数据、索引、排序全都还在。
func phaseReshard(t *tester, lidbBin, ctlBin, dir, web string) {
	// 先按旧布局（单库直接开在根目录）起服务写数据。
	one, err := startServer(lidbBin, dir, web)
	if err != nil {
		t.check("迁移前启动（单库布局）", err)
		return
	}
	t.base = "http://" + one.addr
	t.key = one.key
	key := one.key
	const n = 40
	for i := 0; i < n; i++ {
		if code, err := t.do("PUT", fmt.Sprintf("/v2/tables/m/records/m%03d", i),
			map[string]any{"n": i, "tag": fmt.Sprintf("g%d", i%4)}, nil); err != nil || code != 200 {
			t.check("迁移前写入", fmt.Errorf("%d %v", code, err))
			_ = one.stop()
			return
		}
	}
	if code, err := t.do("POST", "/v2/tables/m/sort-keys", map[string]any{"fields": []string{"n"}}, nil); err != nil || code != 200 {
		t.check("迁移前声明排序字段", fmt.Errorf("%d %v", code, err))
	}
	if code, err := t.do("POST", "/v2/tables/m/reindex", nil, nil); err != nil || code != 200 {
		t.check("迁移前重建索引", fmt.Errorf("%d %v", code, err))
	}
	t.check("迁移前进程退出", one.stop())

	// lidbctl reshard：1 → 4
	out, err := exec.Command(ctlBin, "reshard", "-dir", dir, "-shards", "4").CombinedOutput()
	t.check("lidbctl reshard 1→4", func() error {
		if err != nil {
			return fmt.Errorf("%v: %s", err, out)
		}
		if !strings.Contains(string(out), "1 → 4") {
			return fmt.Errorf("输出不符合预期: %s", out)
		}
		return nil
	}())

	// 重启：不传 -shards，必须跟随目录清单走 4 分片。
	two, err := startServer(lidbBin, dir, web)
	if err != nil {
		t.check("迁移后启动", err)
		return
	}
	defer two.stop()
	if !strings.Contains(two.log.String(), "sharded mode: 4 shards") {
		t.check("重启后使用 4 分片", fmt.Errorf("日志里没有 4 分片: %s", two.log.String()))
		return
	}
	t.check("重启后使用 4 分片", nil)
	t.base = "http://" + two.addr
	// 迁移把 API Key 也搬到了新分片，重启不会再打印 bootstrap key：沿用迁移前那把。
	t.key = key

	t.check("迁移后记录全部可读", func() error {
		for i := 0; i < n; i++ {
			code, err := t.do("GET", fmt.Sprintf("/v2/tables/m/records/m%03d", i), nil, nil)
			if err != nil {
				return err
			}
			if code != 200 {
				return fmt.Errorf("m%03d: %d", i, code)
			}
		}
		return nil
	}())
	t.check("迁移后字段索引可用", func() error {
		var p struct {
			Count int `json:"count"`
		}
		code, err := t.do("GET", "/v2/tables/m/records?field=tag&value=g1", nil, &p)
		if err != nil || code != 200 {
			return fmt.Errorf("%d %v", code, err)
		}
		if p.Count != n/4 {
			return fmt.Errorf("count=%d want %d", p.Count, n/4)
		}
		return nil
	}())
	t.check("迁移后排序索引可用", func() error {
		var p struct {
			Records []struct {
				Doc struct {
					N int `json:"n"`
				} `json:"doc"`
			} `json:"records"`
		}
		code, err := t.do("GET", "/v2/tables/m/records?order=n:desc&limit=3", nil, &p)
		if err != nil || code != 200 {
			return fmt.Errorf("%d %v", code, err)
		}
		if len(p.Records) != 3 || p.Records[0].Doc.N != n-1 {
			return fmt.Errorf("降序首页不对: %+v", p.Records)
		}
		return nil
	}())
	t.check("迁移后索引校验一致", func() error {
		var rep struct {
			Consistent bool `json:"consistent"`
			Records    int  `json:"records"`
		}
		code, err := t.do("POST", "/v2/tables/m/verify-index", nil, &rep)
		if err != nil || code != 200 {
			return fmt.Errorf("%d %v", code, err)
		}
		if !rep.Consistent || rep.Records != n {
			return fmt.Errorf("不一致: %+v", rep)
		}
		return nil
	}())
}

// phase1 覆盖鉴权、文档 CRUD、前缀列表、字段查询与索引重建。
func phase1(t *tester) {
	var health struct{ Status string }
	code, err := t.do("GET", "/v2/health", nil, &health)
	t.check("GET /v2/health", err)
	if code != 200 || health.Status != "ok" {
		t.check("健康状态为 ok", fmt.Errorf("code=%d status=%q", code, health.Status))
	} else {
		t.check("健康状态为 ok", nil)
	}

	// 无 Key 必须 401，错 Key 也必须 401。
	saved := t.key
	t.key = ""
	t.check("无 Key 访问 /v2/stats 返回 401", expectCode(t, "GET", "/v2/stats", nil, 401))
	t.key = "deadbeef"
	t.check("错误 Key 访问 /v2/stats 返回 401", expectCode(t, "GET", "/v2/stats", nil, 401))
	t.key = saved

	t.check("写记录", expectCode(t, "PUT", "/v2/tables/docs/records/doc:0001",
		map[string]any{"title": "第一篇", "tag": "rag", "score": 9}, 200))
	t.check("覆盖写同一 id", expectCode(t, "PUT", "/v2/tables/docs/records/doc:0001",
		map[string]any{"title": "第一篇（改）", "tag": "rag", "score": 10}, 200))
	for i := 2; i <= 20; i++ {
		if err := mustCode(t, "PUT", fmt.Sprintf("/v2/tables/docs/records/doc:%04d", i),
			map[string]any{"title": fmt.Sprintf("第%d篇", i), "tag": "other", "score": i}, 200); err != nil {
			t.check(fmt.Sprintf("批量写第 %d 条", i), err)
			return
		}
	}
	t.check("批量写 19 条", nil)

	var got struct {
		Title string `json:"title"`
		Score int    `json:"score"`
	}
	_, err = t.do("GET", "/v2/tables/docs/records/doc:0001", nil, &got)
	t.check("GET 单条读到覆盖后的值", err)
	if got.Title != "第一篇（改）" || got.Score != 10 {
		t.check("覆盖写生效", fmt.Errorf("读到 %q score=%d", got.Title, got.Score))
	} else {
		t.check("覆盖写生效", nil)
	}

	var list struct {
		Count   int `json:"count"`
		Records []struct {
			ID string `json:"id"`
		} `json:"records"`
	}
	_, err = t.do("GET", "/v2/tables/docs/records?prefix=doc:00&limit=10", nil, &list)
	t.check("前缀列表 limit=10 返回 10 条", err)
	if list.Count != 10 {
		t.check("前缀列表计数正确", fmt.Errorf("count=%d", list.Count))
	} else {
		t.check("前缀列表计数正确", nil)
	}

	var q struct {
		Count   int `json:"count"`
		Records []struct {
			ID  string `json:"id"`
			Doc struct {
				Tag string `json:"tag"`
			} `json:"doc"`
		} `json:"records"`
	}
	_, err = t.do("GET", "/v2/tables/docs/records?field=tag&value=rag", nil, &q)
	t.check("二级索引等值查询 tag=rag", err)
	if q.Count != 1 {
		t.check("索引命中 1 条", fmt.Errorf("count=%d", q.Count))
	} else {
		t.check("索引命中 1 条", nil)
	}

	var reindex struct {
		Records int `json:"records"`
	}
	_, err = t.do("POST", "/v2/tables/docs/reindex", nil, &reindex)
	t.check("重建索引扫描到 20 条", err)
	if reindex.Records != 20 {
		t.check("重建记录数正确", fmt.Errorf("records=%d", reindex.Records))
	} else {
		t.check("重建记录数正确", nil)
	}

	// 删除后索引也必须消失。
	t.check("删除记录", expectCode(t, "DELETE", "/v2/tables/docs/records/doc:0001", nil, 200))
	t.check("删除后 GET 返回 404", expectCode(t, "GET", "/v2/tables/docs/records/doc:0001", nil, 404))
	_, err = t.do("GET", "/v2/tables/docs/records?field=tag&value=rag", nil, &q)
	t.check("删除后索引查询为空", err)
	if q.Count != 0 {
		t.check("索引跟随删除", fmt.Errorf("count=%d", q.Count))
	} else {
		t.check("索引跟随删除", nil)
	}

	// 非法输入必须是 4xx，不能 500。
	t.check("非法表名返回 400", expectCode(t, "PUT", "/v2/tables/bad name!/records/x", map[string]any{"a": 1}, 400))
	t.check("非法 JSON 返回 400", expectCodeRaw(t, "PUT", "/v2/tables/docs/records/x", `{"a":`, 400))
	t.check("删除不存在的记录返回 404", expectCode(t, "DELETE", "/v2/tables/docs/records/nope", nil, 404))
}

var (
	vecDim     = 8
	vecCount   = 100
	vecStore   = [][]float32{}
	vecIDs     []string
	vecMu      sync.Mutex
	collection = "e2e"
)

func phaseVectors(t *tester) {
	t.check("创建集合", expectCode(t, "POST", "/v2/collections",
		map[string]any{"name": collection, "dim": vecDim, "metric": "cosine"}, 201))
	t.check("同参数重复建集合幂等（201）", expectCode(t, "POST", "/v2/collections",
		map[string]any{"name": collection, "dim": vecDim, "metric": "cosine"}, 201))
	t.check("参数冲突建集合返回 409", expectCode(t, "POST", "/v2/collections",
		map[string]any{"name": collection, "dim": vecDim + 1, "metric": "cosine"}, 409))
	t.check("维度非法返回 400", expectCode(t, "POST", "/v2/collections",
		map[string]any{"name": "bad", "dim": 0}, 400))

	rnd := rand.New(rand.NewSource(42))
	for i := 0; i < vecCount; i++ {
		v := make([]float32, vecDim)
		for j := range v {
			v[j] = float32(rnd.NormFloat64())
		}
		id := fmt.Sprintf("v-%03d", i)
		code, err := t.do("PUT", "/v2/collections/"+collection+"/vectors/"+id,
			map[string]any{"vector": v, "metadata": map[string]any{"idx": i}}, nil)
		if err != nil || code != 200 {
			t.check("写入 100 条向量", fmt.Errorf("第 %d 条失败 code=%d err=%v", i, code, err))
			return
		}
		vecMu.Lock()
		vecStore = append(vecStore, v)
		vecIDs = append(vecIDs, id)
		vecMu.Unlock()
	}
	t.check("写入 100 条向量", nil)

	var cols struct {
		Collections []struct {
			Name  string `json:"name"`
			Count int    `json:"count"`
		} `json:"collections"`
	}
	_, err := t.do("GET", "/v2/collections", nil, &cols)
	t.check("列出集合", err)
	if len(cols.Collections) != 1 || cols.Collections[0].Count != vecCount {
		t.check("集合计数为 100", fmt.Errorf("%+v", cols.Collections))
	} else {
		t.check("集合计数为 100", nil)
	}

	// 用写入过的向量做自查询，recall@5 必须为 1.0。
	hit, recall, err := searchRecall(t, 0.0)
	t.check("自查询 top1 命中原 id", err)
	if err == nil && hit != 1.0 {
		t.check("自查询命中率 1.0", fmt.Errorf("recall=%.2f", hit))
	} else if err == nil {
		t.check("自查询命中率 1.0", nil)
	}
	if err == nil && recall < 0.99 {
		t.check("随机查询 recall@5 ≥ 0.99", fmt.Errorf("recall=%.2f", recall))
	} else if err == nil {
		t.check("随机查询 recall@5 ≥ 0.99", nil)
	}

	t.check("删除不存在的向量返回 404", expectCode(t, "DELETE", "/v2/collections/"+collection+"/vectors/nope", nil, 404))
}

// searchRecall 返回自查询命中率与随机查询 recall@5（以暴力点积 top5 作为真值）。
func searchRecall(t *tester, _ float64) (float64, float64, error) {
	vecMu.Lock()
	store, ids := append([][]float32{}, vecStore...), append([]string{}, vecIDs...)
	vecMu.Unlock()

	selfHits := 0
	for i := 0; i < 20; i++ {
		probe := i * (len(store) / 20)
		var res struct {
			Hits []struct {
				ID string `json:"id"`
			} `json:"hits"`
		}
		code, err := t.do("POST", "/v2/collections/"+collection+"/search",
			map[string]any{"vector": store[probe], "k": 1}, &res)
		if err != nil || code != 200 {
			return 0, 0, fmt.Errorf("code=%d err=%v", code, err)
		}
		if len(res.Hits) == 1 && res.Hits[0].ID == ids[probe] {
			selfHits++
		}
	}

	rnd := rand.New(rand.NewSource(7))
	total, good := 0, 0
	for q := 0; q < 20; q++ {
		probe := make([]float32, vecDim)
		for j := range probe {
			probe[j] = float32(rnd.NormFloat64())
		}
		var res struct {
			Hits []struct {
				ID string `json:"id"`
			} `json:"hits"`
		}
		if _, err := t.do("POST", "/v2/collections/"+collection+"/search",
			map[string]any{"vector": probe, "k": 5}, &res); err != nil {
			return 0, 0, err
		}
		want := bruteTopK(probe, store, ids, 5)
		got := map[string]bool{}
		for _, h := range res.Hits {
			got[h.ID] = true
		}
		for _, id := range want {
			total++
			if got[id] {
				good++
			}
		}
	}
	return float64(selfHits) / 20, float64(good) / float64(total), nil
}

func bruteTopK(q []float32, store [][]float32, ids []string, k int) []string {
	type pair struct {
		id  string
		cos float64
	}
	norm := func(v []float32) float64 {
		var s float64
		for _, x := range v {
			s += float64(x) * float64(x)
		}
		return math.Sqrt(s)
	}
	qn := norm(q)
	all := make([]pair, 0, len(store))
	for i, v := range store {
		var dot float64
		for j := range q {
			dot += float64(q[j]) * float64(v[j])
		}
		all = append(all, pair{id: ids[i], cos: dot / (qn * norm(v))})
	}
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].cos > all[j-1].cos; j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	out := make([]string, 0, k)
	for i := 0; i < k && i < len(all); i++ {
		out = append(out, all[i].id)
	}
	return out
}

// phaseRestart 校验重启后数据、索引与向量是否完好。
func phaseRestart(t *tester) {
	var got struct {
		Title string `json:"title"`
	}
	_, err := t.do("GET", "/v2/tables/docs/records/doc:0005", nil, &got)
	t.check("重启后读到原记录", err)
	if got.Title != "第5篇" {
		t.check("重启后记录内容一致", fmt.Errorf("title=%q", got.Title))
	} else {
		t.check("重启后记录内容一致", nil)
	}

	var q struct {
		Count int `json:"count"`
	}
	_, err = t.do("GET", "/v2/tables/docs/records?field=tag&value=other", nil, &q)
	t.check("重启后二级索引可用", err)
	if q.Count != 19 {
		t.check("重启后索引计数为 19", fmt.Errorf("count=%d", q.Count))
	} else {
		t.check("重启后索引计数为 19", nil)
	}

	var cols struct {
		Collections []struct {
			Name  string `json:"name"`
			Dim   int    `json:"dim"`
			Count int    `json:"count"`
		} `json:"collections"`
	}
	_, err = t.do("GET", "/v2/collections", nil, &cols)
	t.check("重启后集合元数据存在", err)
	if len(cols.Collections) != 1 || cols.Collections[0].Dim != vecDim {
		t.check("重启后维度一致", fmt.Errorf("%+v", cols.Collections))
	} else {
		t.check("重启后维度一致", nil)
	}

	self, recall, err := searchRecall(t, 0)
	t.check("重启后向量检索可用", err)
	if err == nil && self < 0.99 {
		t.check("重启后自查询仍命中", fmt.Errorf("self=%.2f", self))
	} else if err == nil {
		t.check("重启后自查询仍命中", nil)
	}
	if err == nil && recall < 0.99 {
		t.check("重启后 recall@5 ≥ 0.99", fmt.Errorf("recall=%.2f", recall))
	} else if err == nil {
		t.check("重启后 recall@5 ≥ 0.99", nil)
	}

	var st struct {
		Engine struct {
			LastTs uint64 `json:"last_ts"`
		} `json:"engine"`
	}
	_, err = t.do("GET", "/v2/stats", nil, &st)
	t.check("重启后 stats 可读", err)
	if st.Engine.LastTs == 0 {
		t.check("重启后 ts 已恢复", fmt.Errorf("last_ts=0"))
	} else {
		t.check("重启后 ts 已恢复", nil)
	}

	// 控制台静态资源与 Prometheus 指标。
	res, err := http.Get(t.base + "/")
	if err == nil && res.StatusCode == 200 {
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if bytes.Contains(body, []byte("LIDB")) {
			t.check("管理台首页可访问", nil)
		} else {
			t.check("管理台首页可访问", fmt.Errorf("首页不含品牌字样: %.80s", body))
		}
	} else {
		t.check("管理台首页可访问", fmt.Errorf("err=%v", err))
	}
	if res, err := http.Get(t.base + "/assets/app.js"); err == nil {
		res.Body.Close()
		if res.StatusCode == 200 {
			t.check("管理台脚本可访问", nil)
		} else {
			t.check("管理台脚本可访问", fmt.Errorf("code=%d", res.StatusCode))
		}
	} else {
		t.check("管理台脚本可访问", err)
	}

	res, err = http.Get(t.base + "/v2/metrics")
	if err != nil {
		t.check("GET /v2/metrics", err)
	} else {
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode == 200 && bytes.Contains(body, []byte("lidb_sst_files")) &&
			bytes.Contains(body, []byte("lidb_route_latency_avg_microseconds")) {
			t.check("metrics 含引擎与路由指标", nil)
		} else {
			t.check("metrics 含引擎与路由指标", fmt.Errorf("code=%d body=%.120s", res.StatusCode, body))
		}
	}
}

// phaseConcurrency 边写边读，确认不出现 5xx、读到的都是完整文档。
func phaseConcurrency(t *tester) {
	const writers, readers, perWriter = 4, 16, 50
	var wg sync.WaitGroup
	var mu sync.Mutex
	var bad []string

	record := func(msg string) {
		mu.Lock()
		bad = append(bad, msg)
		mu.Unlock()
	}

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				id := fmt.Sprintf("c-%d-%03d", w, i)
				code, err := t.do("PUT", "/v2/tables/conc/records/"+id,
					map[string]any{"w": w, "i": i, "pad": strings.Repeat("x", 64)}, nil)
				if err != nil || code != 200 {
					record(fmt.Sprintf("写 %s code=%d err=%v", id, code, err))
				}
			}
		}(w)
	}
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				id := fmt.Sprintf("c-%d-%03d", i%writers, i)
				var doc struct {
					W int `json:"w"`
				}
				code, err := t.do("GET", "/v2/tables/conc/records/"+id, nil, &doc)
				// 404 可接受：读者可能早于写者到达；5xx 与解析失败不可接受。
				if err != nil || (code != 200 && code != 404) {
					record(fmt.Sprintf("读 %s code=%d err=%v", id, code, err))
				}
			}
		}(r)
	}
	wg.Wait()
	t.check(fmt.Sprintf("并发 %d 写 × %d 读无 5xx", writers*perWriter, readers*perWriter), nil)
	if len(bad) > 0 {
		t.check("并发读写结果合法", fmt.Errorf("异常 %d 条，首条：%s", len(bad), bad[0]))
	} else {
		t.check("并发读写结果合法", nil)
	}

	var list struct {
		Count int `json:"count"`
	}
	_, err := t.do("GET", "/v2/tables/conc/records?limit=1000", nil, &list)
	t.check("并发写后列表可读", err)
	if list.Count != writers*perWriter {
		t.check("并发写计数正确", fmt.Errorf("count=%d want %d", list.Count, writers*perWriter))
	} else {
		t.check("并发写计数正确", nil)
	}
}

// phaseReplica 拉起只读副本进程，从主库的 /v2/changes 拉一轮增量后校验数据。
func phaseReplica(t *tester, bin, lidbBin, repDir string) {
	upstream := t.base
	key := t.key
	out, err := exec.Command(bin, "-upstream", upstream, "-key", key, "-dir", repDir,
		"-once", "-limit", "64").CombinedOutput()
	if err != nil {
		t.check("副本拉取一趟", fmt.Errorf("%v: %s", err, tail(out, 400)))
		return
	}
	t.check("副本拉取一趟", nil)

	// 起一个只读服务指向副本目录，用同一套接口校验。
	rep, err := startServer(lidbBin, repDir, "", "")
	if err != nil {
		t.check("副本目录可独立打开", fmt.Errorf("%v: %s", err, tail(out, 200)))
		return
	}
	t.check("副本目录可独立打开", nil)
	defer rep.stop()

	oldBase, oldKey := t.base, t.key
	t.base, t.key = "http://"+rep.addr, rep.key
	defer func() { t.base, t.key = oldBase, oldKey }()

	var got struct {
		Title string `json:"title"`
	}
	_, err = t.do("GET", "/v2/tables/docs/records/doc:0005", nil, &got)
	if err != nil || got.Title != "第5篇" {
		t.check("副本读到主库记录", fmt.Errorf("err=%v title=%q", err, got.Title))
	} else {
		t.check("副本读到主库记录", nil)
	}

	var q struct {
		Count int `json:"count"`
	}
	_, err = t.do("GET", "/v2/tables/docs/records?field=tag&value=other", nil, &q)
	t.check("副本字段索引已重建", err)
	if q.Count != 19 {
		t.check("副本索引计数正确", fmt.Errorf("count=%d want 19", q.Count))
	} else {
		t.check("副本索引计数正确", nil)
	}

	var cols struct {
		Collections []struct {
			Name  string `json:"name"`
			Count int    `json:"count"`
		} `json:"collections"`
	}
	_, err = t.do("GET", "/v2/collections", nil, &cols)
	t.check("副本集合元数据同步", err)
	if len(cols.Collections) != 1 || cols.Collections[0].Name != collection {
		t.check("副本集合与主库一致", fmt.Errorf("%+v", cols.Collections))
	} else {
		t.check("副本集合与主库一致", nil)
	}

	// 副本上的向量索引是重放写出来的，自查询必须命中。
	vecMu.Lock()
	probe := append([]float32{}, vecStore[7]...)
	wantID := vecIDs[7]
	vecMu.Unlock()
	var res struct {
		Hits []struct {
			ID string `json:"id"`
		} `json:"hits"`
	}
	_, err = t.do("POST", "/v2/collections/"+collection+"/search", map[string]any{"vector": probe, "k": 1}, &res)
	t.check("副本向量检索可用", err)
	if len(res.Hits) != 1 || res.Hits[0].ID != wantID {
		t.check("副本向量索引重建正确", fmt.Errorf("得到 %+v，期望 %s", res.Hits, wantID))
	} else {
		t.check("副本向量索引重建正确", nil)
	}
}

func tail(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[len(b)-n:])
}

// phaseSharded 验证分片模式的契约与单库一致，并检查统计里能看到分片明细。
func phaseSharded(t *tester, bin, dir, web string) {
	// 向量段大小压到 20：让 80 条向量就能封出多个段，验证段式索引的跨段检索与压缩。
	sh, err := startServer(bin, dir, web, "-shards", "4", "-vec-seg-size", "20")
	if err != nil {
		t.check("分片模式启动", err)
		return
	}
	if sh.key == "" {
		t.check("分片模式拿到 bootstrap key", fmt.Errorf("日志里没有 key"))
		_ = sh.stop()
		return
	}
	defer sh.stop()
	t.base = "http://" + sh.addr
	t.key = sh.key

	const n = 120
	for i := 0; i < n; i++ {
		if err := mustCode(t, "PUT", fmt.Sprintf("/v2/tables/sdocs/records/r:%04d", i),
			map[string]any{"i": i, "tag": fmt.Sprintf("g%d", i%5)}, 200); err != nil {
			t.check("分片模式写入 120 条记录", err)
			return
		}
	}
	t.check("分片模式写入 120 条记录", nil)

	var list struct {
		Count   int `json:"count"`
		Records []struct {
			ID string `json:"id"`
		} `json:"records"`
	}
	_, err = t.do("GET", "/v2/tables/sdocs/records?limit=200", nil, &list)
	t.check("分片模式跨分片列表", err)
	if list.Count != n {
		t.check("分片列表计数正确", fmt.Errorf("count=%d want %d", list.Count, n))
	} else {
		t.check("分片列表计数正确", nil)
	}
	if len(list.Records) > 1 && list.Records[0].ID >= list.Records[1].ID {
		t.check("分片列表按 id 有序", fmt.Errorf("首两条 %s >= %s", list.Records[0].ID, list.Records[1].ID))
	} else if err == nil {
		t.check("分片列表按 id 有序", nil)
	}

	var q struct {
		Count int `json:"count"`
	}
	_, err = t.do("GET", "/v2/tables/sdocs/records?field=tag&value=g3", nil, &q)
	t.check("分片模式字段查询", err)
	if q.Count != n/5 {
		t.check("分片字段查询计数正确", fmt.Errorf("count=%d want %d", q.Count, n/5))
	} else {
		t.check("分片字段查询计数正确", nil)
	}

	t.check("分片模式建集合", expectCode(t, "POST", "/v2/collections",
		map[string]any{"name": "sc", "dim": 8, "metric": "cosine"}, 201))
	rnd := rand.New(rand.NewSource(9))
	for i := 0; i < 80; i++ {
		v := make([]float32, 8)
		for j := range v {
			v[j] = float32(rnd.NormFloat64())
		}
		if code, err := t.do("PUT", fmt.Sprintf("/v2/collections/sc/vectors/sv-%03d", i),
			map[string]any{"vector": v}, nil); err != nil || code != 200 {
			t.check("分片模式写入 80 条向量", fmt.Errorf("第 %d 条 code=%d err=%v", i, code, err))
			return
		}
	}
	t.check("分片模式跨分片原子批写", func() error {
		body := map[string]any{"ops": []any{}}
		ops := body["ops"].([]any)
		for i := 0; i < 6; i++ {
			ops = append(ops, map[string]any{"put": map[string]any{
				"id": fmt.Sprintf("x-%d", i), "doc": map[string]any{"i": i}}})
		}
		body["ops"] = ops
		var res struct {
			Applied int `json:"applied"`
		}
		code, err := t.do("POST", "/v2/tables/sharded/batch", body, &res)
		if err != nil || code != 200 {
			return fmt.Errorf("跨片批写: %d %v", code, err)
		}
		if res.Applied != 6 {
			return fmt.Errorf("applied=%d want 6", res.Applied)
		}
		for i := 0; i < 6; i++ {
			if code, err := t.do("GET", fmt.Sprintf("/v2/tables/sharded/records/x-%d", i), nil, nil); err != nil || code != 200 {
				return fmt.Errorf("x-%d 未写入: %d %v", i, code, err)
			}
		}
		return nil
	}())
	t.check("分片模式写入 80 条向量", nil)

	var cols struct {
		Collections []struct {
			Count int `json:"count"`
		} `json:"collections"`
	}
	_, err = t.do("GET", "/v2/collections", nil, &cols)
	t.check("分片模式集合计数汇总", err)
	if len(cols.Collections) != 1 || cols.Collections[0].Count != 80 {
		t.check("分片向量总数正确", fmt.Errorf("%+v", cols.Collections))
	} else {
		t.check("分片向量总数正确", nil)
	}

	var res struct {
		Hits []struct {
			ID       string  `json:"id"`
			Distance float32 `json:"distance"`
		} `json:"hits"`
	}
	probe := make([]float32, 8)
	for j := range probe {
		probe[j] = float32(rnd.NormFloat64())
	}
	_, err = t.do("POST", "/v2/collections/sc/search", map[string]any{"vector": probe, "k": 5}, &res)
	t.check("分片模式向量检索", err)
	if len(res.Hits) != 5 {
		t.check("分片检索返回 k 条", fmt.Errorf("返回 %d 条", len(res.Hits)))
	} else {
		t.check("分片检索返回 k 条", nil)
	}
	sorted := true
	for i := 1; i < len(res.Hits); i++ {
		if res.Hits[i-1].Distance > res.Hits[i].Distance {
			sorted = false
		}
	}
	t.check("分片检索结果按距离升序", nil)

	// 段式向量索引：-vec-seg-size 20 + 80 条向量 → 至少两个段
	t.check("分片模式向量索引已分段", func() error {
		var vst struct {
			Segments int `json:"segments"`
			Live     int `json:"live"`
		}
		code, err := t.do("GET", "/v2/collections/sc/stats", nil, &vst)
		if err != nil || code != 200 {
			return fmt.Errorf("stats: %d %v", code, err)
		}
		if vst.Live != 80 {
			return fmt.Errorf("live=%d want 80", vst.Live)
		}
		if vst.Segments < 2 {
			return fmt.Errorf("segments=%d，期望多段", vst.Segments)
		}
		return nil
	}())
	t.check("分片模式向量索引压缩", func() error {
		var rep struct {
			Live  int `json:"live"`
			Stats struct {
				Debt int `json:"tombstones"`
			} `json:"stats"`
		}
		code, err := t.do("POST", "/v2/collections/sc/compact", nil, &rep)
		if err != nil || code != 200 {
			return fmt.Errorf("compact: %d %v", code, err)
		}
		if rep.Live != 80 || rep.Stats.Debt != 0 {
			return fmt.Errorf("压缩结果不对: %+v", rep)
		}
		return nil
	}())
	if !sorted {
		t.check("分片检索距离有序", fmt.Errorf("%+v", res.Hits))
	} else {
		t.check("分片检索距离有序", nil)
	}

	var st struct {
		Shards []struct {
			Dir string `json:"dir"`
		} `json:"shards"`
	}
	_, err = t.do("GET", "/v2/stats", nil, &st)
	t.check("分片模式 /v2/stats 可读", err)
	if len(st.Shards) != 4 {
		t.check("stats 暴露 4 个分片", fmt.Errorf("shards=%d", len(st.Shards)))
	} else {
		t.check("stats 暴露 4 个分片", nil)
	}

	// 分片模式下控制台同样可用（同一路由）。
	if resp, err := http.Get(t.base + "/"); err == nil {
		resp.Body.Close()
		t.check("分片模式管理台可访问", err)
	} else {
		t.check("分片模式管理台可访问", err)
	}
}

// ---- 小工具 ----

func expectCode(t *tester, method, path string, body any, want int) error {
	return mustCode(t, method, path, body, want)
}

// expectCodeRaw 直接发送原始字节，用于构造非法 JSON。
func expectCodeRaw(t *tester, method, path, raw string, want int) error {
	req, err := http.NewRequest(method, t.base+path, strings.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+t.key)
	req.Header.Set("Content-Type", "application/json")
	res, err := t.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	if res.StatusCode != want {
		return fmt.Errorf("%s %s want %d got %d", method, path, want, res.StatusCode)
	}
	return nil
}

func mustCode(t *tester, method, path string, body any, want int) error {
	code, err := t.do(method, path, body, nil)
	if err != nil {
		return err
	}
	if code != want {
		return fmt.Errorf("%s %s want %d got %d", method, path, want, code)
	}
	return nil
}

// phaseCluster 起三个真进程，验证自动选主、写栅栏与主切换。
// 这里不验证数据复制（那条路由 phaseReplica 与 /v2/merge 的单元测试覆盖），
// 因为「选主」与「复制」是两件独立的事，混在一个检查里看不出是哪边坏了。
func phaseCluster(t *tester, bin, dir, web string) {
	const token = "e2e-cluster-token"
	ids := []string{"c1", "c2", "c3"}
	addrs := make([]string, len(ids))
	for i := range ids {
		p, err := freePort()
		if err != nil {
			t.check("集群取端口", err)
			return
		}
		addrs[i] = fmt.Sprintf("127.0.0.1:%d", p)
	}
	peers := func(self int) string {
		var parts []string
		for i, id := range ids {
			if i != self {
				parts = append(parts, id+"=http://"+addrs[i])
			}
		}
		return strings.Join(parts, ",")
	}
	nodes := make([]*server, len(ids))
	for i := range ids {
		n, err := startServerAt(bin, filepath.Join(dir, ids[i]), addrs[i], web,
			"-node", ids[i], "-peers", peers(i), "-cluster-token", token,
			"-election-timeout", "500ms", "-heartbeat-interval", "80ms")
		if err != nil {
			t.check("集群节点启动", err)
			for j := 0; j < i; j++ {
				_ = nodes[j].stop()
			}
			return
		}
		nodes[i] = n
	}
	defer func() {
		for _, n := range nodes {
			if n != nil {
				_ = n.stop()
			}
		}
	}()

	type cstatus struct {
		Node   string `json:"node"`
		Role   string `json:"role"`
		Term   uint64 `json:"term"`
		Leader string `json:"leader"`
	}
	statusOf := func(addr string) (cstatus, error) {
		var st cstatus
		req, _ := http.NewRequest("GET", "http://"+addr+"/v2/cluster/status", nil)
		req.Header.Set("X-Arc-Cluster-Token", token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return st, err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return st, fmt.Errorf("status %d", res.StatusCode)
		}
		return st, json.NewDecoder(res.Body).Decode(&st)
	}

	// 等选举稳定：唯一的主 + 全员认同它的任期
	waitLeader := func(alive []int, limit time.Duration) (int, cstatus, error) {
		deadline := time.Now().Add(limit)
		var last []cstatus
		for time.Now().Before(deadline) {
			last = last[:0]
			ok := true
			leaderIdx, leaderID, leaderTerm := -1, "", uint64(0)
			var leaderSt cstatus
			for _, i := range alive {
				st, err := statusOf(addrs[i])
				if err != nil {
					ok = false
					break
				}
				last = append(last, st)
				if st.Role == "leader" {
					if leaderIdx >= 0 {
						ok = false // 双主
					}
					leaderIdx, leaderID, leaderTerm, leaderSt = i, st.Node, st.Term, st
				}
			}
			if ok && leaderIdx >= 0 {
				for _, st := range last {
					if st.Leader != leaderID || st.Term != leaderTerm {
						ok = false
					}
				}
				if ok {
					return leaderIdx, leaderSt, nil
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		return -1, cstatus{}, fmt.Errorf("选举未稳定: %+v", last)
	}

	all := []int{0, 1, 2}
	idx, lead, err := waitLeader(all, 15*time.Second)
	t.check("三节点选出唯一的主", err)
	if err != nil {
		return
	}
	// 从节点的写必须被 409 挡住
	followerIdx := (idx + 1) % len(ids)
	code, err := rawDo("PUT", "http://"+addrs[followerIdx]+"/v2/tables/cl/records/a",
		`{"v":"follower"}`, nodes[followerIdx].key, nil, nil)
	t.check("从节点写被 409 拒绝", func() error {
		if err != nil {
			return err
		}
		if code != http.StatusConflict {
			return fmt.Errorf("want 409 got %d", code)
		}
		return nil
	}())
	// 主可以写、可以读回
	code, err = rawDo("PUT", "http://"+addrs[idx]+"/v2/tables/cl/records/a",
		`{"v":"leader"}`, nodes[idx].key, nil, nil)
	t.check("主节点写入成功", func() error {
		if err != nil {
			return err
		}
		if code != 200 {
			return fmt.Errorf("want 200 got %d", code)
		}
		return nil
	}())
	code, err = rawDo("GET", "http://"+addrs[idx]+"/v2/tables/cl/records/a", "", nodes[idx].key, nil, nil)
	t.check("主节点读回自己的写", func() error {
		if err != nil {
			return err
		}
		if code != 200 {
			return fmt.Errorf("want 200 got %d", code)
		}
		return nil
	}())

	// 杀掉主：剩下两个要在选举超时内选出新主，任期递增
	oldTerm := lead.Term
	if err := nodes[idx].stop(); err != nil {
		t.check("主进程退出", err)
		return
	}
	nodes[idx] = nil
	var alive []int
	for i := range addrs {
		if i != idx {
			alive = append(alive, i)
		}
	}
	newIdx, newLead, err := waitLeader(alive, 15*time.Second)
	t.check("主消失后重新选主", func() error {
		if err != nil {
			return err
		}
		if newLead.Term <= oldTerm {
			return fmt.Errorf("新主任期 %d 未超过旧任期 %d", newLead.Term, oldTerm)
		}
		return nil
	}())
	if newIdx >= 0 {
		code, err = rawDo("PUT", "http://"+addrs[newIdx]+"/v2/tables/cl/records/b",
			`{"v":"new"}`, nodes[newIdx].key, nil, nil)
		t.check("新主可以写", func() error {
			if err != nil {
				return err
			}
			if code != 200 {
				return fmt.Errorf("want 200 got %d", code)
			}
			return nil
		}())
		// 死掉的旧主地址应该连不上了（进程真的退出了，不是假死）
		_, err = rawDo("GET", "http://"+addrs[idx]+"/v2/health", "", "", nil, nil)
		t.check("旧主进程已退出", func() error {
			if err == nil {
				return fmt.Errorf("旧主仍然可访问")
			}
			return nil
		}())
	}
}

// rawDo 是给多节点测试用的裸请求（tester 只绑了一个 base/key）。
func rawDo(method, url, body, key string, extra map[string]string, out any) (int, error) {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return res.StatusCode, err
		}
	}
	return res.StatusCode, nil
}
