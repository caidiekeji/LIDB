package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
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
	"github.com/caidiekeji/LIDB/internal/arc"
	"github.com/caidiekeji/LIDB/internal/cluster"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/repl"
	"github.com/caidiekeji/LIDB/internal/shard"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
	"github.com/caidiekeji/LIDB/internal/witness"
	"github.com/caidiekeji/LIDB/lidbproto"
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
	replToken := flag.String("repl-token", os.Getenv("LIDB_REPL_TOKEN"), "shared secret for the replication endpoints (/v2/repl/*); empty = replication endpoint not served")
	replSync := flag.Int("repl-sync", envInt("LIDB_REPL_SYNC", 0), "synchronous replication: require N replicas to have applied each commit before returning (0 = async)")
	replSyncTO := flag.Duration("repl-sync-timeout", 2*time.Second, "how long a commit waits for replica acknowledgement before returning an error")
	replHold := flag.Duration("repl-hold", time.Second, "how long /v2/repl/wal parks a replica that is already caught up (long poll); this is what keeps synchronous write latency near a round trip instead of a poll interval (0 = return immediately)")
	replicaPoll := flag.Duration("replica-poll", 50*time.Millisecond, "replica: idle delay between polls when nothing was applied (0 = tight loop)")
	replStale := flag.Duration("repl-stale-after", 20*time.Second, "a replica that has not polled for this long stops counting toward -repl-sync")
	replicaOf := flag.String("replica-of", envOr("LIDB_REPLICA_OF", ""), "primary URL; this instance becomes a read-only replica that follows it")
	replicaID := flag.String("replica-id", envOr("LIDB_REPLICA_ID", hostnameOr("replica")), "identity of this replica (used for its replication slot)")
	promote := flag.Bool("promote", false, "offline: clear the replica marker so this dir can serve as a primary (stop the old primary first!)")
	witnessURL := flag.String("witness", envOr("LIDB_WITNESS", ""), "arbitration service URL (lidbctl witness); with it, this instance must hold a lease to accept writes")
	witnessToken := flag.String("witness-token", os.Getenv("LIDB_WITNESS_TOKEN"), "shared secret for -witness")
	witnessTTL := flag.Duration("witness-ttl", 10*time.Second, "lease validity; a primary that cannot renew before it expires stops accepting writes")
	witnessHolder := flag.String("witness-holder", envOr("LIDB_WITNESS_HOLDER", ""), "name of this instance in the lease (default: hostname/addr; must be unique per node)")
	autoPromote := flag.Bool("auto-promote", envBool("LIDB_AUTO_PROMOTE", false), "replica: promote itself to primary when the upstream stays unreachable and it can win the lease")
	failoverAfter := flag.Duration("failover-after", 30*time.Second, "replica: how long the upstream must stay unreachable before -auto-promote acts")
	maxDataLoss := flag.Duration("max-data-loss", 0, "replica: refuse -auto-promote if the replica has not confirmed a sync with the primary for this long (0 = auto: failover-after + 2*witness-ttl + 5s)")
	forcePrimary := flag.Bool("force-primary", false, "ignore a lease.lost marker (only when you are certain no other primary runs)")
	allowNoRepl := flag.Bool("allow-no-replication", envBool("LIDB_ALLOW_NO_REPLICATION", false),
		"cluster mode has election but NOT data replication; without this flag -peers refuses to start")
	electionTO := flag.Duration("election-timeout", 2*time.Second, "leader heartbeat timeout before starting an election")
	heartbeatIv := flag.Duration("heartbeat-interval", 300*time.Millisecond, "leader heartbeat interval")
	sqlOn := flag.Bool("sql", envBool("LIDB_SQL", true), "serve POST /v2/sql on the main port (default on)")
	// PostgreSQL v3 线协议监听地址。空=关闭。故意用独立端口而不是在主端口嗅探：
	// 嗅探会给每个连接加一个「等客户端先说话」的窗口，也会让 HTTP 行为对不明客户端不确定。
	// LIDB 原生协议 LIDBP/1 监听地址（见 docs/PROTOCOL.md）。同样独立端口、默认关闭。
	// 与 PG 端口并存：PG 管生态兼容，LIDBP 管自家客户端的能力（多路复用/列式批量/原子批处理/游标/带内取消）。
	protoAddr := flag.String("proto-addr", envOr("PROTO_ADDR", ""), "LIDBP/1 native protocol listen address (empty = off)")
	migrate := flag.Bool("migrate", false, "rewrite the pre-rename schema table and exit (old data dir, no server)")
	resetAdmin := flag.Bool("reset-admin", false, "offline: create/reset the admin account with a random password and exit (no server, use when the admin credentials are lost)")
	passwdUser := flag.String("passwd", "", "offline: set the password of this account (reads the new password from stdin or LIDB_PASSWORD) and exit")
	tlsCert := flag.String("tls-cert", envOr("LIDB_TLS_CERT", ""), "PEM certificate file; with -tls-key the listener serves HTTPS only")
	requireHardening := flag.Bool("require-hardening", os.Getenv("LIDB_REQUIRE_HARDENING") == "1",
		"refuse to start unless fsync/at-rest encryption/audit key+anchor/TLS are all in place and key files live outside the data dir")
	tlsKey := flag.String("tls-key", envOr("LIDB_TLS_KEY", ""), "PEM private key file; must be given together with -tls-cert")
	walArchive := flag.String("wal-archive", envOr("LIDB_WAL_ARCHIVE", ""), "把轮转前的 WAL 归档到这里（PITR 用；必须在数据目录之外，如 /var/lib/lidb-archive）")
	backupRoot := flag.String("backup-root", envOr("LIDB_BACKUP_ROOT", ""), "directory that online snapshots are written under (empty = POST /v2/admin/snapshot not served)")
	restoreRoot := flag.String("restore-root", envOr("LIDB_RESTORE_ROOT", ""), "directory that restores (POST /v2/admin/restore) write new data dirs into (empty = restore endpoint not served; verify still works)")
	metricsPublic := flag.Bool("metrics-public", envBool("LIDB_METRICS_PUBLIC", false), "serve /v2/metrics without an API key (default off: metrics need a read key)")
	encKeyFile := flag.String("enc-key-file", envOr("LIDB_ENC_KEY_FILE", ""), "32-byte (or 64-hex) key file; encrypts SST/WAL/vector segments at rest")
	auditKeyFile := flag.String("audit-key-file", envOr("LIDB_AUDIT_KEY_FILE", ""), "HMAC key for the tamper-evident audit chain (32 bytes / 64 hex, keep it outside the data dir)")
	auditMirror := flag.String("audit-mirror", envOr("LIDB_AUDIT_MIRROR", ""), "append-only file that mirrors every audit record (kept outside the data dir)")
	auditAnchor := flag.String("audit-anchor", envOr("LIDB_AUDIT_ANCHOR", ""), "append-only file outside the data dir; the audit chain tail is anchored here so a full chain rewrite is detectable")
	anchorIv := flag.Duration("audit-anchor-interval", 60*time.Second, "how often to anchor the audit tail (0 = only with POST /v2/audit/anchor)")
	auditTSA := flag.String("audit-tsa", envOr("LIDB_AUDIT_TSA", ""), "RFC 3161 timestamp authority URL (e.g. https://freetsa.org/tsr); every anchor gets a third-party signature")
	auditTSACA := flag.String("audit-tsa-ca", envOr("LIDB_AUDIT_TSA_CA", ""), "PEM file with the CA that signs the TSA response; without it the timestamp signature is checked but not chained to a trust root")
	auditTSATimeout := flag.Duration("audit-tsa-timeout", 15*time.Second, "timeout for one timestamp request")
	ratePerSec := flag.Float64("rate-limit", envFloat("LIDB_RATE_LIMIT", 0), "per-key requests per second (0 = disabled; enable this in production)")
	rateBurst := flag.Int("rate-burst", envInt("LIDB_RATE_BURST", 0), "per-key burst capacity (0 = 2x rate-limit)")
	globalPerSec := flag.Float64("rate-limit-global", envFloat("LIDB_RATE_LIMIT_GLOBAL", 0), "process-wide requests per second (0 = 20x per-key)")
	encryptDir := flag.Bool("encrypt", false, "offline: migrate the data dir to encrypted-at-rest with -enc-key-file, then exit (stop the server first)")
	guardOn := flag.Bool("guard", envBool("LIDB_GUARD", true), "block whole-table statements (DROP TABLE / DELETE without WHERE / UPDATE without WHERE / ALTER DROP COLUMN) unless confirmed")
	guardStrict := flag.Bool("guard-strict", envBool("LIDB_GUARD_STRICT", false), "also block UPDATE/DELETE whose WHERE does not pin the primary key (e.g. WHERE status='x')")
	guardAllow := flag.String("guard-allow", envOr("LIDB_GUARD_ALLOW", ""), `tables exempt from -guard, comma separated (supports trailing *, e.g. "sqlcheck_*")`)
	keepVersions := flag.Int("keep-versions", envInt("LIDB_KEEP_VERSIONS", 3), "versions kept per key after compaction (1 = newest only; time travel needs > 1)")
	historyWindow := flag.Duration("history", 24*time.Hour, "how long historical versions stay readable; 0 disables time travel entirely")
	encKeyOld := flag.String("enc-key-old", envOr("LIDB_ENC_KEY_OLD", ""), "old key file kept for reading only; with -enc-key-file the data is rotated to the new key online")
	flag.Parse()
	if *showVersion {
		fmt.Printf("LIDB %s %s/%s (%s)\n", version(), runtime.GOOS, runtime.GOARCH, runtime.Version())
		return
	}
	// TLS 只接受「证书和私钥都给」或者「都不给」：只给一个就退出，
	// 绝不静默降级成明文 —— 用户以为开了 HTTPS 而实际是 http 是最坏的结果。
	// 这项检查放在开库之前：参数不对就不该碰数据目录（更不该顺手 bootstrap 出一个新库）。
	if (*tlsCert == "") != (*tlsKey == "") {
		log.Fatalf("-tls-cert and -tls-key must be given together (got cert=%q key=%q)", *tlsCert, *tlsKey)
	}
	if *tlsCert != "" {
		if _, err := os.Stat(*tlsCert); err != nil {
			log.Fatalf("tls cert: %v", err)
		}
		if _, err := os.Stat(*tlsKey); err != nil {
			log.Fatalf("tls key: %v", err)
		}
	}

	// -shards 只在显式传了的时候才作为「期望值」校验；没传时以目录里的清单为准。
	shardsExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "shards" {
			shardsExplicit = true
		}
	})

	// 静态加密的密钥只从文件/环境变量来，不接受命令行明文：命令行会进 ps 与 shell history。
	var encKey []byte
	if *encKeyFile != "" {
		k, err := arc.LoadKeyFile(*encKeyFile)
		if err != nil {
			log.Fatalf("enc key: %v", err)
		}
		encKey = k
	}
	if *encryptDir {
		if encKey == nil {
			log.Fatalf("-encrypt requires -enc-key-file (the key must exist before migration)")
		}
		// 离线迁移必须在服务停止时进行：确认没人监听同一目录没有可靠办法，
		// 所以这里只做一件事——把库文件转成密文，然后退出。
		rep, err := engine.MigrateEncrypt(*dir, encKey)
		if err != nil {
			log.Fatalf("加密迁移失败（数据未丢失，修复后可重跑）：%v", err)
		}
		log.Printf("加密迁移完成：%s", rep)
		return
	}

	// 旧钥只用于读（在线轮换）：既不能单独启动，也不能与 -enc-key-file 缺省同时出现。
	var encOldKeys [][]byte
	if *encKeyOld != "" {
		if encKey == nil {
			log.Fatalf("-enc-key-old requires -enc-key-file (the new key decides what gets written)")
		}
		k, err := arc.LoadKeyFile(*encKeyOld)
		if err != nil {
			log.Fatalf("enc old key: %v", err)
		}
		encOldKeys = append(encOldKeys, k)
	}

	var auditKey []byte
	if *auditKeyFile != "" {
		k, err := arc.LoadKeyFile(*auditKeyFile)
		if err != nil {
			log.Fatalf("audit key: %v", err)
		}
		auditKey = k
	}

	// 租约仲裁（0.23.0）：主库必须持租约才接受写；从库在 -auto-promote 下靠租约提升。
	// 组合不合法的都当场拒绝，不做「先跑起来再说」。
	if *autoPromote && (*replicaOf == "" || *witnessURL == "") {
		log.Fatalf("-auto-promote needs both -replica-of and -witness: without the second vote a replica " +
			"cannot tell 「the primary died」 from 「the network split」, and promoting on a split means two writers")
	}
	if *autoPromote && *backupRoot == "" {
		log.Fatalf("-auto-promote needs -backup-root: a replica that promotes becomes the primary, and without a " +
			"backup root it cannot serve a snapshot — then no new replica can be bootstrapped and you are back to a " +
			"single node with no way out (this is exactly what a drill hit)")
	}
	if *witnessURL != "" && *nodeID != "" {
		log.Fatalf("-witness and -node are two different topologies (lease arbitration vs election); pick one")
	}
	var leaseCfg failoverCfg
	if *witnessURL != "" {
		holder := *witnessHolder
		if holder == "" {
			holder = hostnameOr("lidb") + "/" + *addr
		}
		leaseCfg = failoverCfg{
			dir: *dir, upstream: *replicaOf, witnessURL: *witnessURL, witnessToken: *witnessToken,
			holder: holder, ttl: *witnessTTL, after: *failoverAfter, maxDataLoss: *maxDataLoss,
		}
		if *witnessTTL < 2*time.Second || *witnessTTL > 60*time.Second {
			log.Fatalf("-witness-ttl must be 2s..60s (a short lease causes needless step-downs, a long one widens the stale-primary window)")
		}
		if *autoPromote {
			// 未知窗口必须盖得住「主库失联→才发现→租约过期→我拿到租约」这一整段，
			// 否则算出来的配置是自己的死结：每次都先把窗口走超，再以「数据不新鲜」拒绝接班。
			if leaseCfg.maxDataLoss <= 0 {
				leaseCfg.maxDataLoss = *failoverAfter + 2**witnessTTL + 5*time.Second
			}
			if *failoverAfter+*witnessTTL > leaseCfg.maxDataLoss {
				log.Fatalf("-failover-after (%s) + -witness-ttl (%s) exceeds -max-data-loss (%s): "+
					"the replica could never legally promote (by the time it wins the lease the data would already look stale). "+
					"Raise -max-data-loss or lower the two timers",
					*failoverAfter, *witnessTTL, leaseCfg.maxDataLoss)
			}
			log.Printf("auto-promote: max data-loss window %s (failover-after %s + 2×ttl %s + 5s)",
				leaseCfg.maxDataLoss, *failoverAfter, *witnessTTL)
		}
		if *replicaOf == "" {
			// 上次丢过租约的目录，重启不许悄悄回来当主库：可能已经有别的节点提升并写过。
			// 唯一安全的例外是仲裁者确认「自我之后没有别人拿过租约」。
			if _, statErr := os.Stat(filepath.Join(*dir, leaseLostMark)); statErr == nil {
				if !*forcePrimary {
					if err := leaseResumeSafe(leaseCfg); err != nil {
						log.Fatalf("refusing to start as primary: %s exists (%v)\n"+
							"This node lost its lease earlier, so another node may have been promoted and accepted writes.\n"+
							"Re-bootstrap it as a replica (lidbctl snapshot on the current primary + lidbctl restore here),\n"+
							"or restart with -force-primary if you are certain no other primary is (or was) running.\n",
							filepath.Join(*dir, leaseLostMark), err)
					}
					log.Printf("lease.lost marker present but the arbiter confirms no one else took the lease; resuming as primary")
					_ = os.Remove(filepath.Join(*dir, leaseLostMark))
				} else {
					log.Printf("-force-primary: ignoring %s", leaseLostMark)
					_ = os.Remove(filepath.Join(*dir, leaseLostMark))
				}
			}
			if *replSync > 0 {
				log.Printf("note: -repl-sync %d with -witness: after a failover the promoted node has no registered replica "+
					"until the old primary rejoins, so writes there are asynchronous until it does", *replSync)
			}
		}
	}

	// 从库标记：一个曾经跟随别人的目录，不允许悄悄变成主库。
	// 「两个主」是这类系统最贵的故障（双写之后没有任何一侧的数据是完整的），
	// 所以把它做成启动即拦，而不是靠文档叮嘱。
	replicaMark := filepath.Join(*dir, "replica.state")
	if _, statErr := os.Stat(replicaMark); statErr == nil {
		if *replicaOf != "" && *promote {
			log.Fatalf("-promote and -replica-of are mutually exclusive")
		}
		if *replicaOf == "" && !*promote {
			log.Fatalf(`refusing to start: %s exists, so this directory was a replica.
Starting it as a primary without -promote risks two writers on the same dataset
(the old primary may still be alive). Confirm the old primary is stopped, then:
  lidbctl promote -dir %s      # or restart with -promote
`, replicaMark, *dir)
		}
		if *promote {
			if err := os.Remove(replicaMark); err != nil {
				log.Fatalf("promote: %v", err)
			}
			log.Printf("promote: replica marker cleared, this instance now accepts writes")
		}
	}
	if *replicaOf != "" {
		b, _ := json.Marshal(map[string]any{
			"upstream": *replicaOf, "id": *replicaID, "since": time.Now().UTC(),
		})
		if err := os.WriteFile(replicaMark, b, 0o600); err != nil {
			log.Fatalf("replica marker: %v", err)
		}
	}

	// 复制槽要在 Open 之前准备好：Open 内部就会刷盘并决定删不删旧 WAL，
	// 这时候必须已经知道从库追到哪了，否则重启瞬间就把从库要的段落删掉。
	var slots *repl.Slots
	if *replToken != "" || *replicaOf != "" {
		s, err := repl.Open(filepath.Join(*dir, "repl.slots"), *replSync, *replSyncTO, *replStale)
		if err != nil {
			log.Fatalf("replication slots: %v", err)
		}
		slots = s
		if *replSync > 0 && *replicaOf == "" && slots.Registered() == 0 {
			log.Fatalf(`refusing to start: -repl-sync %d but no replica has ever registered.
Every write would fail with "replica did not acknowledge" until a replica connects,
which is indistinguishable from "the database is broken". Start the replica first,
then the primary; or run without -repl-sync until it has caught up.
(A registered but currently offline replica does NOT block startup: after a primary
restart the replica reconnects within one poll interval, and only writes during that
window can race the acknowledgement.)`, *replSync)
		}
	}

	if *walArchive != "" {
		absDir, _ := filepath.Abs(*dir)
		absArch, _ := filepath.Abs(*walArchive)
		if absArch == absDir || strings.HasPrefix(absArch+string(filepath.Separator), absDir+string(filepath.Separator)) {
			log.Fatalf("-wal-archive 不能放在数据目录里（%s 在 %s 之下）：目录一旦损坏或被清理，归档会跟着一起丢", absArch, absDir)
		}
	}
	engOpts := engine.Options{
		Dir:      *dir,
		AuditKey: auditKey,
		NodeID:   *nodeID,
		// 默认开 fsync：不开时进程崩溃/断电会丢掉「已提交」的写，WAL 只保证进程内顺序。
		// 只有显式 LIDB_FSYNC=0 才关（压测/一次性导入），关掉时下面会打警告。
		SyncWrites:         os.Getenv("LIDB_FSYNC") != "0",
		BlockCacheSize:     *cacheMB << 20,
		CompactBytesPerSec: *compactMBps << 20,
		TTLSweepInterval:   *ttlSweep,
		VecSegSize:         *vecSeg,
		EncryptionKey:      encKey,
		EncryptionOldKeys:  encOldKeys,
		WALArchiveDir:      *walArchive,
		KeepVersions:       *keepVersions,
		HistoryWindow:      historyDuration(*historyWindow),
		ReadOnlyReplica:    *replicaOf != "",
	}
	if slots != nil {
		engOpts.ReplRetain = slots.Floor
		if *replSync > 0 && *replicaOf == "" {
			engOpts.SyncAck = slots.Wait
		}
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

	// 离线账户操作：不监听端口，改完就退出。
	// 这是「忘记凭据」的正解——能碰到数据目录的人本来就有全部数据，
	// 本机重置不降低安全性；而在线「忘了就无解」是不可接受的。
	if *resetAdmin || *passwdUser != "" {
		accountOp(store, *resetAdmin, *passwdUser)
		return
	}

	// 从库不能签发凭据：它的写入口是关的，凭据要从主库复制过来。
	// -migrate 不签发 Key：迁移不该把「首次启动」的副作用带上
	if !*migrate && *replicaOf == "" {
		bootstrapKey(store)
		bootstrapAdmin(store)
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
		// 硬闸门：多节点模式目前只有选主，没有日志复制。
		//
		// 实测（三节点 9740-9742，leader 上写 50 条全部 200 确认，
		// kill -9 掉 leader，新主当选后 SELECT COUNT(*) 报 table does not exist）：
		// 故障切换会丢掉主上**全部已确认写入**。把它当 HA 用就是静默丢数据，
		// 这比起不来严重得多，所以默认拒绝启动，要用人必须显式承认。
		if len(peers) > 0 && !*allowNoRepl {
			log.Fatalf(`refusing to start: -peers takes part in election but does NOT replicate data.
Failover to another node LOSES EVERY WRITE the old leader had acknowledged (measured: 50/50 rows gone).
What this mode is actually good for: a hot standby that starts empty, manual switchover, no data guarantee.
For a real standby run a single-node primary plus a replica over /v2/changes (docs/USAGE.md → 备份与恢复).
If you accept the data loss and only want automatic leader election, restart with -allow-no-replication.`)
		}
		coord, err = cluster.New(cluster.Config{
			NodeID:            *nodeID,
			Peers:             peers,
			Token:             *clusterTok,
			ElectionTimeout:   *electionTO,
			HeartbeatInterval: *heartbeatIv,
			// term/votedFor 必须落盘，否则重启后同一任期能投第二票（双主）。
			// 放在数据目录里：它与「这个节点的身份」同生命周期。
			StatePath: filepath.Join(*dir, "raft.state"),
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
		if len(peers) > 0 {
			log.Printf("WARNING: cluster mode has NO data replication (replication=none). " +
				"A failover loses every write the previous leader acknowledged. " +
				"This node is allowed to run only because -allow-no-replication was given.")
		}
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
		// SELECT version() 报真实构建版本，和 -version 口径一致（dev 构建就老实说 dev）
		sqlcore.Version = "LIDB " + version()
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

	// 审计镜像：库外 append-only 文件。库被清空时它还在，这是「改库即改审计」的唯一破法。
	if *auditMirror != "" {
		mf, err := os.OpenFile(*auditMirror, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			log.Fatalf("audit mirror: %v", err)
		}
		defer mf.Close()
		setSink := func(fn func(engine.AuditEntry)) {
			if s, ok := store.(interface{ SetAuditSink(func(engine.AuditEntry)) }); ok {
				s.SetAuditSink(fn)
			} else {
				// 拿不到入口就别假装挂上了：镜像静默失效比没有镜像更危险。
				log.Fatalf("audit mirror: store %T does not support an audit sink", store)
			}
		}
		setSink(func(en engine.AuditEntry) {
			line, err := json.Marshal(en)
			if err != nil {
				fmt.Fprintf(os.Stderr, "lidb: audit mirror encode failed: %v\n", err)
				return
			}
			if _, err := mf.Write(append(line, '\n')); err != nil {
				fmt.Fprintf(os.Stderr, "lidb: audit mirror write failed: %v\n", err)
				return
			}
			_ = mf.Sync() // 审计镜像不 fsync 就等于「可能少一条」，而少的那条永远是关键的那条
		})
		log.Printf("audit mirror: %s", *auditMirror)
	}

	startedAt := time.Now()
	// keeper 在下面（Listen 之后）才赋值：WithHA 的闭包捕获的是变量本身，
	// 所以控制台在启动早期问到的状态就是「还没拿到租约」，而不是一个空指针。
	var keeper *witness.Keeper
	app := api2.New(store).WithCluster(coord).WithMetricsPublic(*metricsPublic).WithBackupRoot(*backupRoot)
	app = app.WithServerInfo(api2.ServerInfo{
		Version: version(), Addr: *addr, Dir: *dir, Shards: func() int {
			if sh, ok := store.(interface{ Len() int }); ok {
				return sh.Len()
			}
			return 1
		}(),
		StartedAt: startedAt,
	})
	// 恢复能力：用「和本进程一样的打开参数」去还原一份副本，然后把表清单读出来。
	// 这是唯一能证明备份可用的方式——只数文件证明不了「打开不报错」。
	if *backupRoot != "" {
		restorer := func(from, to string) (api2.RestoreResult, error) {
			opts := shard.Options{Dir: to, Count: 0, Engine: engOpts}
			opts.Engine.Dir = to
			opts.Engine.ReadOnlyReplica = false
			opts.Engine.SyncAck = nil
			opts.Engine.ReplRetain = nil
			m, err := shard.RestoreTo(from, to, opts)
			if err != nil {
				return api2.RestoreResult{}, err
			}
			opts.Engine.Dir = to
			sh, err := shard.Open(opts)
			if err != nil {
				return api2.RestoreResult{}, err
			}
			tables, terr := sh.Tables()
			sh.Close()
			if terr != nil {
				return api2.RestoreResult{}, terr
			}
			res := api2.RestoreResult{Shards: m.Shards, ShardTs: m.ShardTs, Files: m.Files, Bytes: m.Bytes}
			for _, t := range tables {
				res.Tables = append(res.Tables, api2.TableCount{Table: t.Table, Records: t.Records})
				res.Records += t.Records
			}
			return res, nil
		}
		app = app.WithRestoreRoot(*restoreRoot, restorer)
	}
	app = app.WithHA(func() any {
		base := map[string]any{
			"dir": *dir, "addr": *addr, "shards": func() int {
				if sh, ok := store.(interface{ Len() int }); ok {
					return sh.Len()
				}
				return 1
			}(),
			"replication_token": *replToken != "",
			"witness":           *witnessURL,
		}
		if *replicaOf != "" {
			base["mode"] = "replica"
			base["upstream"] = *replicaOf
			base["replica_id"] = *replicaID
			base["auto_promote"] = *autoPromote
			base["promote_after_secs"] = int(failoverAfter.Seconds())
			return base
		}
		if keeper == nil {
			if *nodeID != "" {
				base["mode"] = "election"
				base["node"] = *nodeID
			} else {
				base["mode"] = "standalone"
			}
			return base
		}
		exp, lost := keeper.Snapshot()
		base["mode"] = "lease"
		base["holder"] = leaseCfg.holder
		base["witness_ttl_secs"] = int(witnessTTL.Seconds())
		base["lease_expires"] = exp
		base["lease_remaining_secs"] = int(time.Until(exp).Seconds())
		base["lease_lost"] = lost
		return base
	})
	if *replToken != "" {
		if slots == nil {
			log.Fatalf("-repl-token without a slot file: internal wiring error")
		}
		app = app.WithReplication(*replToken, slots).WithReplicaHold(*replHold)
	}
	if *ratePerSec > 0 {
		burst := *rateBurst
		if burst <= 0 {
			burst = int(*ratePerSec * 2)
		}
		gps := *globalPerSec
		if gps <= 0 {
			gps = *ratePerSec * 20
		}
		app = app.WithRateLimit(api2.RateLimitConfig{
			PerKeyPerSec: *ratePerSec, PerKeyBurst: burst,
			GlobalPerSec: gps, GlobalBurst: int(gps * 2),
		})
		log.Printf("rate limit: %v req/s per key (burst %d), %v req/s global", *ratePerSec, burst, gps)
	}
	if sqlDB != nil {
		app = app.WithSQL(sqlDB) // POST /v2/sql：不装驱动也能跑 SQL 的自家通道
	}
	// 唯一的数据库接入端口：LIDBP/1。一个端口、用户名 + 密码，口令不上线（SCRAM），
	// 不再并行提供 PG 线协议或 HTTP SQL —— 同一件事只留一条路。
	if sqlDB != nil && *protoAddr != "" {
		// 认证走 SCRAM：只交出「验证明所需的最小材料」，口令不上线。
		credSrc, ok := store.(interface {
			ScramCredentials(string) (string, int, []byte, string, bool, bool)
		})
		if !ok {
			log.Fatalf("-proto-addr: 当前存储不支持 SCRAM 凭据导出")
		}
		pln, err := net.Listen("tcp", *protoAddr)
		if err != nil {
			log.Fatalf("-proto-addr listen %s: %v", *protoAddr, err)
		}
		psrv := &lidbproto.Server{
			DB: sqlDB,
			Creds: func(u string) (string, int, []byte, string, bool) {
				salt, iter, salted, scope, _, ok := credSrc.ScramCredentials(u)
				return salt, iter, salted, scope, ok
			},
			Compress: true,
			Logf:     log.Printf,
		}
		go func() {
			log.Printf("LIDBP/1 native protocol on %s (stream multiplexing, columnar batches)", *protoAddr)
			if err := psrv.Serve(pln); err != nil {
				log.Printf("lidbproto: %v", err)
			}
		}()
	}
	if *auditAnchor != "" {
		if setter, ok := store.(interface{ SetAuditAnchor(string) }); ok {
			setter.SetAuditAnchor(*auditAnchor)
			log.Printf("audit anchor: %s (every %v)", *auditAnchor, *anchorIv)
			if starter, ok := store.(interface{ StartAuditAnchor(time.Duration) }); ok {
				starter.StartAuditAnchor(*anchorIv)
			}
		}
	}

	if *auditTSA != "" {
		if *auditAnchor == "" {
			log.Printf("audit tsa: -audit-tsa needs -audit-anchor (there is nothing to timestamp); ignoring")
		} else if cfg, ok := store.(interface {
			SetAuditTSA(string, *x509.CertPool, time.Duration)
		}); ok {
			var roots *x509.CertPool
			if *auditTSACA != "" {
				r, err := engine.LoadTSARoots(*auditTSACA)
				if err != nil {
					log.Fatalf("audit tsa: %v", err)
				}
				roots = r
			}
			cfg.SetAuditTSA(*auditTSA, roots, *auditTSATimeout)
			if roots == nil {
				log.Printf("audit tsa: %s (signature checked, chain NOT verified: pass -audit-tsa-ca to pin the CA)", *auditTSA)
			} else {
				log.Printf("audit tsa: %s (chain verified against %s)", *auditTSA, *auditTSACA)
			}
		}
	}

	if *guardOn {
		var allow []string
		for _, t := range strings.Split(*guardAllow, ",") {
			if t = strings.TrimSpace(t); t != "" {
				allow = append(allow, t)
			}
		}
		app = app.WithGuard(api2.GuardConfig{Enabled: true, Allow: allow, Strict: *guardStrict})
		if *guardStrict {
			log.Printf("danger guard strict: UPDATE / DELETE whose WHERE does not pin the primary key also need confirmation")
		}
		log.Printf("danger guard on: DROP TABLE / whole-table UPDATE / DELETE / ALTER DROP COLUMN need confirmation"+
			" (allow: %s)", strings.Join(allow, ","))
	} else {
		log.Printf("danger guard OFF: whole-table statements run without confirmation")
	}
	// 在线密钥轮换：给了 -enc-key-old 就说明「新钥已在用，旧数据还没搬完」。
	// 后台跑，服务照常可用；崩溃/重启后重跑即可（每个文件是原子替换，MANIFEST 始终自洽）。
	if len(encOldKeys) > 0 {
		go func() {
			rot, ok := store.(interface {
				RotateKey() (arc.RotateReport, error)
			})
			if !ok {
				log.Printf("key rotation: this build has no rotator for the current store")
				return
			}
			rep, err := rot.RotateKey()
			if err != nil {
				log.Printf("key rotation failed (still serving with old+new keys, rerun to continue): %v", err)
				return
			}
			log.Printf("key rotation done: %s — restart without -enc-key-old to drop the old key", rep)
		}()
		log.Printf("key rotation started in background (old key is read-only)")
	}

	// 启动时清掉早已过期的登录退避记录，键空间不留垃圾。
	if pruner, ok := store.(interface{ PruneLocks() int }); ok {
		if n := pruner.PruneLocks(); n > 0 {
			log.Printf("pruned %d expired login-throttle entries", n)
		}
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
	if *witnessURL != "" && *replicaOf == "" {
		keeper = &witness.Keeper{C: leaseCfg.client(), Logf: log.Printf}
		leaseGuard(ctx, store, leaseCfg, keeper)
	}
	if *replicaOf != "" {
		if *nodeID != "" {
			log.Fatalf("-replica-of and -node cannot be combined: election and physical replication are two different topologies, " +
				"and running both means two writers on one dataset")
		}
		watch := &replWatch{}
		replicaCtx, cancelReplica := context.WithCancel(ctx)
		go func() {
			if err := runReplica(replicaCtx, store, *replicaOf, *replToken, *replicaID, *replicaPoll, watch); err != nil {
				// 追不上就退出：从库带着旧数据继续对外服务，比不服务危险得多。
				if replicaCtx.Err() != nil {
					return // 自提升主动取消的，不是故障
				}
				log.Fatalf("replica stopped: %v", err)
			}
		}()
		if *autoPromote {
			go runFailover(ctx, store, watch, leaseCfg, cancelReplica)
			log.Printf("auto-promote: watching %s (promote after %s down, must be caught up and synced within %s, lease %q)",
				*replicaOf, *failoverAfter, leaseCfg.maxDataLoss, leaseCfg.holder)
		}
		log.Printf("replica mode: following %s as %s (local writes disabled)", *replicaOf, *replicaID)
	}
	defer stop()

	base := baselineOpts{
		Dir:          *dir,
		EncKeyFile:   *encKeyFile,
		AuditKeyFile: *auditKeyFile,
		AuditAnchor:  *auditAnchor,
		AuditMirror:  *auditMirror,
		ReplToken:    *replToken,
		Witness:      *witnessURL,
		SyncWrites:   os.Getenv("LIDB_FSYNC") != "0",
		TLS:          *tlsCert != "",
	}
	log.Printf("%s", formatFindings(base))
	if *requireHardening {
		if bad := securityBlockers(base); len(bad) > 0 {
			log.Fatalf("refusing to start (-require-hardening): %v — fix these, or drop the flag if this instance is intentionally degraded (a laptop/dev box)", bad)
		}
	}

	// 先 Listen 再打印：端口被占用时不该先喊「已在监听」。
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("listen %s: %v", *addr, err)
	}
	if *tlsCert != "" {
		log.Printf("lidb listening on %s (dir=%s, TLS on)", ln.Addr(), *dir)
	} else {
		log.Printf("lidb listening on %s (dir=%s, plaintext: put a TLS terminator in front before exposing it)", ln.Addr(), *dir)
	}
	go func() {
		var err error
		if *tlsCert != "" {
			err = server.ServeTLS(ln, *tlsCert, *tlsKey)
		} else {
			err = server.Serve(ln)
		}
		if err != nil && err != http.ErrServerClosed {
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
	// 控制台同样要安全头（尤其 CSP）：api2 的中间件只覆盖 /v2/。
	return api2.SecurityHeaders(root)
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

// hostnameOr 给 replica-id 一个稳定的默认值：同一台机器重启后沿用同一个槽，
// 否则每次重启都多一个僵尸槽，把 WAL 保留水位越压越老。
func hostnameOr(def string) string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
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

func envFloat(k string, def float64) float64 {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil {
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

// 生成一次性密码用的字符集：去掉了 0/O/o、1/l/I 这类看着像的字符，
// 因为这东西是要人抄到登录框里的，不是要人用哈希算的。
const pwAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"

func randomPassword(groups, size int) string {
	buf := make([]byte, groups*size)
	if _, err := rand.Read(buf); err != nil {
		log.Fatalf("rand: %v", err)
	}
	var b strings.Builder
	for i := range buf {
		if i > 0 && i%size == 0 {
			b.WriteByte('-')
		}
		b.WriteByte(pwAlphabet[int(buf[i])%len(pwAlphabet)])
	}
	return b.String()
}

// bootstrapAdmin 在库内还没有账户时建 admin 并打印一次性密码。
// 与 bootstrapKey 并存：存量部署的脚本用的是 Key，不打断它们。
func bootstrapAdmin(s api2.Store) {
	n, err := s.UserCount()
	if err != nil {
		log.Fatalf("count users: %v", err)
	}
	if n > 0 {
		return
	}
	pw := randomPassword(4, 4)
	if err := s.CreateUser("admin", pw, engine.ScopeAdmin); err != nil {
		log.Fatalf("create admin: %v", err)
	}
	log.Printf("bootstrap admin account (shown once): username=admin password=%s", pw)
	log.Printf("  登录取 token: curl -X POST <addr>/v2/auth/login -d '{\"username\":\"admin\",\"password\":\"<上面的密码>\"}'")
	log.Printf("  忘了密码也不用慌：停服务后 lidb -dir <dir> -reset-admin 会重置并打印新密码")
}

// accountOp 处理 -reset-admin / -passwd：改完密码、作废旧会话就退出。
func accountOp(s api2.Store, reset bool, user string) {
	if reset {
		user = "admin"
	}
	if user == "" {
		log.Fatalf("-passwd needs a username")
	}
	pw := os.Getenv("LIDB_PASSWORD")
	if pw == "" && reset {
		// 重置走随机密码：人已经慌了，别再让他想一个。
		pw = randomPassword(4, 4)
	}
	if pw == "" {
		log.Printf("reading new password for %q from stdin...", user)
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			log.Fatalf("read password: %v", err)
		}
		pw = strings.TrimRight(line, "\r\n")
	}
	if pw == "" {
		log.Fatalf("empty password refused")
	}
	exists := false
	if us, err := s.ListUsers(); err == nil {
		for _, u := range us {
			if u.Username == user {
				exists = true
				break
			}
		}
	}
	if exists {
		if err := s.SetUserPassword(user, pw, reset); err != nil {
			log.Fatalf("set password: %v", err)
		}
		log.Printf("password updated for %q; all sessions of this account are revoked", user)
	} else {
		scope := engine.ScopeWrite
		if user == "admin" {
			scope = engine.ScopeAdmin
		}
		if err := s.CreateUser(user, pw, scope); err != nil {
			log.Fatalf("create user: %v", err)
		}
		log.Printf("account %q created with scope %s", user, scope)
	}
	if reset {
		log.Printf("new password for %q: %s", user, pw)
		log.Printf("  （-reset-admin 会同时把该账户标记为「下次登录必须改密」）")
	}
}

// historyDuration 把 0 映射成「不保留历史」。
// arc.Options 用「负数 = 关闭」区分「未配置（默认 24h）」和「明确关闭」，
// 命令行上写 -history 0 更自然，这里做一次转换。
func historyDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return -1
	}
	return d
}
