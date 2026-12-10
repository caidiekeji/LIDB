package main

import (
	"crypto/tls"
	"crypto/x509"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/shard"
)

// 备份相关的三个子命令。
//
// 为什么分成在线/离线两种入口：在线入口是给定时任务用的（服务不停），
// 离线入口是给「库已经起不来、但备份还在」这种场景用的——那时候 HTTP 已经没了，
// 只剩一把目录。两个入口产出的目录结构完全一致，所以恢复脚本永远只有一份。

func runSnapshot(args []string) int {
	fs := flag.NewFlagSet("snapshot", flag.ExitOnError)
	dir := fs.String("dir", "", "离线：数据库目录（必须先停服务）")
	to := fs.String("to", "", "离线：快照写到这个空目录")
	addr := fs.String("addr", "", "在线：服务地址，例如 http://127.0.0.1:9712")
	key := fs.String("key", os.Getenv("LIDB_KEY"), "在线：admin API Key（默认取 $LIDB_KEY）")
	label := fs.String("label", "", "在线：快照标签（默认按 UTC 时间生成）")
	encKey := fs.String("enc-key-file", "", "离线：数据目录的加密密钥文件")
	cacheMB := fs.Int64("block-cache-mb", 64, "离线：块缓存（MiB）")
	cacert := fs.String("cacert", "", "在线：追加信任的自签 CA（PEM）")
	insecure := fs.Bool("insecure", false, "在线：跳过服务端证书校验（仅限本机调试）")
	_ = fs.Parse(args)

	if *addr != "" {
		return snapshotOnline(*addr, *key, *label, *cacert, *insecure)
	}
	if *dir == "" || *to == "" {
		fmt.Fprintln(os.Stderr, "snapshot 需要 -dir 与 -to（离线），或 -addr（在线）")
		return 2
	}
	opts, err := offlineOpts(*dir, *encKey, *cacheMB)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	sh, err := shard.Open(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开失败（服务是否还在跑？）: %v\n", err)
		return 1
	}
	begin := time.Now()
	m, err := sh.SnapshotTo(*to)
	sh.Close()
	if err != nil {
		fmt.Fprintf(os.Stderr, "快照失败: %v\n", err)
		return 1
	}
	printSnapshot(m, time.Since(begin))
	return 0
}

func snapshotOnline(addr, key, label, cacert string, insecure bool) int {
	if key == "" {
		fmt.Fprintln(os.Stderr, "在线快照需要 admin key（-key 或 $LIDB_KEY）")
		return 2
	}
	body := []byte("{}")
	if label != "" {
		b, _ := json.Marshal(map[string]string{"label": label})
		body = b
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(addr, "/")+"/v2/admin/snapshot", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	// 自建内网几乎都是自签证书，127.0.0.1 又通常不在 SAN 里；不给这两个开关，
	// 在线快照在真实部署上根本跑不起来（只能手工 curl）。
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if insecure || cacert != "" {
		cfg := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: insecure}
		if cacert != "" {
			pool, perr := x509.SystemCertPool()
			if perr != nil {
				pool = x509.NewCertPool()
			}
			pem, rerr := os.ReadFile(cacert)
			if rerr != nil {
				fmt.Fprintf(os.Stderr, "读 CA 失败: %v\n", rerr)
				return 1
			}
			if !pool.AppendCertsFromPEM(pem) {
				fmt.Fprintf(os.Stderr, "CA 文件里没有可用证书: %s\n", cacert)
				return 1
			}
			cfg.RootCAs = pool
		}
		tr.TLSClientConfig = cfg
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "请求失败: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	var out struct {
		Snapshot struct {
			Dir       string    `json:"dir"`
			Shards    int       `json:"shards"`
			ShardTs   []uint64  `json:"shard_ts"`
			Files     int       `json:"files"`
			Bytes     int64     `json:"bytes"`
			CreatedAt time.Time `json:"created_at"`
			ElapsedMS int64     `json:"elapsed_ms"`
			Note      string    `json:"note"`
		} `json:"snapshot"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		fmt.Fprintf(os.Stderr, "HTTP %d，响应不是 JSON: %v\n", resp.StatusCode, err)
		return 1
	}
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "HTTP %d: %s\n", resp.StatusCode, out.Error)
		return 1
	}
	// 服务端返回目录而不是内容：备份落在服务端磁盘上，这里只报告位置与规模。
	fmt.Printf("快照完成 %s\n", out.Snapshot.Dir)
	fmt.Printf("分片 %d，提交序号 %v，文件 %d，%s，耗时 %dms\n",
		out.Snapshot.Shards, out.Snapshot.ShardTs, out.Snapshot.Files,
		humanBytes(out.Snapshot.Bytes), out.Snapshot.ElapsedMS)
	if out.Snapshot.Note != "" {
		fmt.Printf("代价：%s\n", out.Snapshot.Note)
	}
	return 0
}

func runRestore(args []string) int {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	from := fs.String("from", "", "快照目录")
	to := fs.String("to", "", "还原目标目录（必须为空或不存在）")
	encKey := fs.String("enc-key-file", "", "原数据目录的加密密钥文件（加密库必须给，否则打开验证会失败）")
	cacheMB := fs.Int64("block-cache-mb", 64, "块缓存（MiB）")
	_ = fs.Parse(args)
	if *from == "" || *to == "" {
		fmt.Fprintln(os.Stderr, "restore 需要 -from 与 -to")
		return 2
	}
	opts, err := offlineOpts(*to, *encKey, *cacheMB)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	begin := time.Now()
	m, err := shard.RestoreTo(*from, *to, opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "还原失败: %v\n", err)
		return 1
	}
	fmt.Printf("还原完成 → %s（已打开验证通过）\n", *to)
	printSnapshot(m, time.Since(begin))
	return 0
}

// runSnapshotVerify 做「能恢复」这件事的实证：把快照还原到临时目录、打开、逐片核对序号与表数。
// 只读快照本身是不够的——坏备份最典型的形状是「文件都在、打开就报错」。
func runSnapshotVerify(args []string) int {
	fs := flag.NewFlagSet("snapshot-verify", flag.ExitOnError)
	from := fs.String("from", "", "快照目录")
	encKey := fs.String("enc-key-file", "", "数据目录的加密密钥文件")
	cacheMB := fs.Int64("block-cache-mb", 64, "块缓存（MiB）")
	workDir := fs.String("work-dir", "", "还原验证用的临时目录（默认在快照旁边建，验完删除）")
	_ = fs.Parse(args)
	if *from == "" {
		fmt.Fprintln(os.Stderr, "snapshot-verify 需要 -from")
		return 2
	}
	m, err := arc.ReadSnapshotManifest(*from)
	if err != nil {
		fmt.Fprintf(os.Stderr, "快照不可用: %v\n", err)
		return 1
	}
	tmp := *workDir
	if tmp == "" {
		tmp = filepath.Join(filepath.Dir(filepath.Clean(*from)), ".verify-"+filepath.Base(filepath.Clean(*from)))
		_ = os.RemoveAll(tmp)
		defer os.RemoveAll(tmp)
	}
	opts, err := offlineOpts(tmp, *encKey, *cacheMB)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	if _, err := shard.RestoreTo(*from, tmp, opts); err != nil {
		fmt.Fprintf(os.Stderr, "快照无法还原: %v\n", err)
		return 1
	}
	opts.Dir = tmp
	sh, err := shard.Open(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "还原副本打开失败: %v\n", err)
		return 1
	}
	tables, terr := sh.Tables()
	sh.Close()
	if terr != nil {
		fmt.Fprintf(os.Stderr, "读取表清单失败: %v\n", terr)
		return 1
	}
	var total int
	for _, tb := range tables {
		fmt.Printf("%-32s 记录 %7d\n", tb.Table, tb.Records)
		total += tb.Records
	}
	fmt.Printf("快照可用：分片 %d，提交序号 %v，文件 %d，%s，表 %d，记录合计 %d\n",
		m.Shards, m.ShardTs, m.Files, humanBytes(m.Bytes), len(tables), total)
	return 0
}

func offlineOpts(dir, encKey string, cacheMB int64) (shard.Options, error) {
	opts := shard.Options{
		Dir:    dir,
		Engine: engine.Options{BlockCacheSize: cacheMB << 20},
	}
	if encKey != "" {
		k, err := arc.LoadKeyFile(encKey)
		if err != nil {
			return opts, fmt.Errorf("读取加密密钥失败: %w", err)
		}
		opts.Engine.EncryptionKey = k
	}
	return opts, nil
}

func printSnapshot(m arc.SnapshotManifest, elapsed time.Duration) {
	fmt.Printf("快照目录 %s\n", m.Dir)
	fmt.Printf("分片 %d，提交序号 %v，文件 %d，%s，耗时 %s\n",
		m.Shards, m.ShardTs, m.Files, humanBytes(m.Bytes), elapsed.Round(time.Millisecond))
	if m.Note != "" {
		fmt.Printf("代价：%s\n", m.Note)
	}
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// runPromote 把「曾经跟随别人的目录」提升为主库。
//
// 它只做一件事：删掉 replica.state。真正的写权限来自「启动时不带 -replica-of」，
// 所以这里必须先确认服务已停——lsm 是单进程独占的，能打开目录就说明没人占着。
// 打不开 = 服务还在跑，此时不能动标记（改了也不生效，还会让人以为已经切换了）。
func runPromote(args []string) int {
	fs := flag.NewFlagSet("promote", flag.ExitOnError)
	dir := fs.String("dir", "", "数据库目录")
	force := fs.Bool("force", false, "标记文件不存在时也返回成功")
	_ = fs.Parse(args)
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "promote 需要 -dir")
		return 2
	}
	mark := filepath.Join(*dir, "replica.state")
	b, err := os.ReadFile(mark)
	if err != nil {
		if os.IsNotExist(err) {
			if *force {
				fmt.Println("（没有从库标记，这个目录本来就是主库）")
				return 0
			}
			fmt.Fprintf(os.Stderr, "%s 不存在：这个目录不是从库，无需 promote\n", mark)
			return 1
		}
		fmt.Fprintf(os.Stderr, "读取标记失败: %v\n", err)
		return 1
	}
	// 用「能不能拿到独占」判断服务是否还在跑：Open 会创建新 WAL 并做回放，
	// 对一个正在被别的进程打开的目录，这本身就是错的。
	opts, err := offlineOpts(*dir, "", 8)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	sh, err := shard.Open(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "目录打不开（服务是否还在跑？先停掉再 promote）: %v\n", err)
		return 1
	}
	_ = sh.Close()
	if err := os.Remove(mark); err != nil {
		fmt.Fprintf(os.Stderr, "删除标记失败: %v\n", err)
		return 1
	}
	fmt.Printf("已提升为主库：%s\n", *dir)
	fmt.Printf("原从属信息：%s\n", strings.TrimSpace(string(b)))
	fmt.Println("现在可以不带 -replica-of 启动（-promote 也已不再需要）。")
	fmt.Println("提醒：确认老主库已停止并且不会再启动，否则两侧会各写一份。")
	return 0
}
