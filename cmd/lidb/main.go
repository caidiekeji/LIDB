package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/caidiekeji/LIDB/internal/api2"
	"github.com/caidiekeji/LIDB/internal/cluster"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/shard"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// Version 由构建脚本用 -ldflags "-X main.Version=..." 注入。
// 走 `go install ...@vX.Y.Z` 时没有 ldflags，这里从模块信息里取版本，
// 否则用户装完看到的永远是 "dev"。
var Version = "dev"

// version 返回给人看的版本号。发行包用 ldflags 注入 Version；
// 走 `go install ...@vX.Y.Z` 时没有 ldflags，就从模块信息里取，
// 否则用户装完永远看到 "dev"。
func version() string {
	if Version != "" && Version != "dev" {
		return Version
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return strings.TrimPrefix(v, "v")
		}
	}
	return "dev"
}

func main() {
	showVersion := flag.Bool("version", false, "print version and platform, then exit")
	addr := flag.String("addr", envOr("ADDR", ":9712"), "listen address (default :9712, HTTP + SQL 共用)")
	dir := flag.String("dir", envOr("LIDB_DIR", filepath.Join("data", "lidb")), "database directory")
	webDir := flag.String("web", envOr("LIDB_WEB", "web"), "console static directory (empty disables)")
	shards := flag.Int("shards", envInt("LIDB_SHARDS", 1), "number of shards (1 = single engine)")
	cacheMB := flag.Int64("block-cache-mb", 64, "block cache size per shard in MiB")
	compactMBps := flag.Int64("compact-mbps", 0, "compaction write rate limit per shard in MiB/s (0 = unlimited)")
	ttlSweep := flag.Duration("ttl-sweep", 30*time.Second, "expired-record sweep interval (0 = disabled)")
	vecSeg := flag.Int("vec-seg-size", 20000, "vectors per sealed segment (smaller = more segments, less resident memory)")
	nodeID := flag.String("node", envOr("LIDB_NODE", ""), "cluster node id (empty = standalone, no election)")
	peersFlag := flag.String("peers", envOr("LIDB_PEERS", ""), `other nodes as id=url pairs, comma separated (e.g. "n2=http://10.0.0.2:8081,n3=http://10.0.0.3:8081")`)
	clusterTok := flag.String("cluster-token", envOr("LIDB_CLUSTER_TOKEN", ""), "shared secret for cluster endpoints (vote/heartbeat/status)")
	electionTO := flag.Duration("election-timeout", 2*time.Second, "leader heartbeat timeout before starting an election")
	heartbeatIv := flag.Duration("heartbeat-interval", 300*time.Millisecond, "leader heartbeat interval")
	sqlOn := flag.Bool("sql", envBool("LIDB_SQL", true), "serve POST /v2/sql on the main port (default on)")
	migrate := flag.Bool("migrate", false, "rewrite the pre-rename schema table and exit (old data dir, no server)")
	flag.Parse()
	if *showVersion {
		fmt.Printf("LIDB %s %s/%s (%s)\n", version(), runtime.GOOS, runtime.GOARCH, runtime.Version())
		return
	}
	// -shards 只在显式传了的时候才作为「期望值」校验；没传时以目录里的清单为准。
	shardsExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "shards" {
			shardsExplicit = true
		}
	})

	engOpts := engine.Options{
		Dir:                *dir,
		NodeID:             *nodeID,
		SyncWrites:         os.Getenv("LIDB_FSYNC") == "1",
		BlockCacheSize:     *cacheMB << 20,
		CompactBytesPerSec: *compactMBps << 20,
		TTLSweepInterval:   *ttlSweep,
		VecSegSize:         *vecSeg,
	}

	// 单库与分片共用同一套接口层：Store 接口让 api2 不需要知道有没有分片。
	var store api2.Store
	var closet func() error
	// 目录已有分片清单时一律走分片布局（哪怕清单是 1）：清单是 N 的唯一真相。
	manifest := shard.ManifestCount(*dir)
	if manifest < 0 {
		log.Fatalf("分片清单损坏，请检查 %s/SHARDS", *dir)
	}
	if manifest > 0 || *shards > 1 {
		count := 0 // 0 = 跟随清单
		if shardsExplicit {
			count = *shards
		}
		sh, err := shard.Open(shard.Options{Dir: *dir, Count: count, Engine: engOpts})
		if err != nil {
			log.Fatalf("open shards: %v", err)
		}
		store, closet = sh, sh.Close
		log.Printf("sharded mode: %d shards under %s", sh.Len(), *dir)
	} else {
		eng, err := engine.Open(engOpts)
		if err != nil {
			log.Fatalf("open engine: %v", err)
		}
		store, closet = eng, eng.Close
	}
	defer closet()

	// -migrate 不签发 Key：迁移不该把「首次启动」的副作用带上
	if !*migrate {
		bootstrapKey(store)
	}

	// 集群模式：配了 -node 才跑选主。node 身份也要下发到存储层，
	// 否则合并水位不写，对端一条老变更就能覆盖本节点刚写的记录。
	var coord *cluster.Coordinator
	if *nodeID != "" {
		peers, err := parsePeers(*peersFlag)
		if err != nil {
			log.Fatalf("bad -peers: %v", err)
		}
		if len(peers) > 0 && *clusterTok == "" {
			log.Fatalf("-cluster-token is required when -peers is set")
		}
		coord, err = cluster.New(cluster.Config{
			NodeID:            *nodeID,
			Peers:             peers,
			Token:             *clusterTok,
			ElectionTimeout:   *electionTO,
			HeartbeatInterval: *heartbeatIv,
		})
		if err != nil {
			log.Fatalf("cluster: %v", err)
		}
		if setter, ok := store.(interface{ SetNodeID(string) }); ok {
			setter.SetNodeID(*nodeID)
		}
		coord.Start()
		defer coord.Stop()
		log.Printf("cluster mode: node %s, %d peers, election timeout %s", *nodeID, len(peers), *electionTO)
	}

	// SQL 通道与 HTTP 共用同一份数据。引擎和分片都实现了 DocStore，这里按能力断言，
	// 拿不到就明确报错，不静默跳过。
	var sqlDB *sqlcore.DB
	if *sqlOn || *migrate {
		ds, ok := store.(sqlcore.DocStore)
		if !ok {
			log.Fatalf("SQL is not supported on this store type %T", store)
		}
		sqlDB = sqlcore.New(sqlcore.EngineStore{S: ds})
		// SELECT version() 报真实构建版本，和 -version 口径一致
		if v := version(); v != "dev" {
			sqlcore.Version = "LIDB " + v
		}
	}

	// -migrate：只做一件事——把更名前的系统表搬成新名，然后退出。不起监听。
	if *migrate {
		moved, total, err := sqlcore.MigrateLegacy(sqlDB.Store())
		if err != nil {
			log.Fatalf("migrate: %v", err)
		}
		log.Printf("migrate done: %d/%d schema rows moved to %s (dir=%s)", moved, total, "__lidb_schema", *dir)
		return
	}
	if *sqlOn {
		log.Printf("SQL enabled on %s: POST /v2/sql (API key auth)", *addr)
	}

	app := api2.New(store).WithCluster(coord)
	if sqlDB != nil {
		app = app.WithSQL(sqlDB) // POST /v2/sql：不装驱动也能跑 SQL 的自家通道
	}
	server := &http.Server{
		Addr:              *addr,
		Handler:           routes(app.Routes(), *webDir),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 先 Listen 再打印：端口被占用时不该先喊「已在监听」。
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("listen %s: %v", *addr, err)
	}
	log.Printf("lidb listening on %s (dir=%s)", ln.Addr(), *dir)
	go func() {
		if err := server.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("serve: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
	log.Printf("lidb stopped")
}

// routes 把 /v2 接口与管理台静态页挂在同一个端口上：接口走内层 mux，其余交给文件服务。
func routes(api http.Handler, webDir string) http.Handler {
	root := http.NewServeMux()
	root.Handle("/v2/", api)
	if webDir == "" {
		return root
	}
	if st, err := os.Stat(webDir); err != nil || !st.IsDir() {
		log.Printf("console directory %q not found, serving API only", webDir)
		return root
	}
	files := http.FileServer(http.Dir(webDir))
	root.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 管理台是本地运维页，禁用缓存避免改动后仍加载旧脚本。
		w.Header().Set("Cache-Control", "no-store")
		files.ServeHTTP(w, r)
	}))
	return root
}

// bootstrapKey 在库内无 Key 时签发一把 admin Key 并打印一次（库内只存摘要）。
func bootstrapKey(s api2.Store) {
	n, err := s.KeyCount()
	if err != nil {
		log.Fatalf("count keys: %v", err)
	}
	if n > 0 {
		return
	}
	tok, err := s.IssueKey("bootstrap", engine.ScopeAdmin)
	if err != nil {
		log.Fatalf("issue key: %v", err)
	}
	log.Printf("bootstrap API key (shown once): %s", tok)
}

// parsePeers 解析 `id=url,id=url`。空串表示单节点（无对手，永远是主）。
func parsePeers(s string) (map[string]string, error) {
	out := map[string]string{}
	s = strings.TrimSpace(s)
	if s == "" {
		return out, nil
	}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, url, ok := strings.Cut(part, "=")
		if !ok || id == "" || url == "" {
			return nil, fmt.Errorf("want id=url, got %q", part)
		}
		out[id] = url
	}
	return out, nil
}

// envBool 读布尔环境变量：on/off、true/false、1/0 都认，其它值保持默认。
func envBool(k string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(k))) {
	case "1", "true", "on", "yes":
		return true
	case "0", "false", "off", "no":
		return false
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
