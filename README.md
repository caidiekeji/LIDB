# LIDB

自研数据库：**LSM 存储引擎 + HNSW 向量索引**，纯 Go 标准库实现，不依赖 SQLite 或任何第三方存储库。
面向 AI / RAG 与普通 Web 应用：同一套接口既能存 JSON 文档，也能存向量并按近邻检索。
凭据有两条路：给人用的**账户 + 密码**（登录换会话 token、可改密可注销、忘了能离线重置），
和给机器用的 **API Key**。

- 引擎设计与实测数字：[ENGINE.md](docs/ENGINE.md)
- 完整开发过程（需求演变、磁盘格式、踩过的坑、瓶颈清单）：[DATABASE-DEV.md](docs/DATABASE-DEV.md)
- 目标架构与选型依据：[DESIGN-RAG.md](docs/DESIGN-RAG.md) · 与 MySQL / PostgreSQL 的差距：[COMPARISON.md](docs/COMPARISON.md)

> **关于更名**：本项目的旧名是 ARCDB，0.10.2 起统一叫 **LIDB**（模块 `github.com/caidiekeji/LIDB`、
> 二进制 `lidb` / `lidbctl`、环境变量前缀 `LIDB_`、默认数据目录 `data/lidb`、SQL 系统表 `__lidb_schema`）。
> 旧库升级只跑一条命令：`lidb -migrate -dir <旧目录>`（把 `__arcdb_schema` 的记录搬成新名，幂等）。

## 安装

三种方式，从易到难：

```bash
# 1) 下载发行包（linux/darwin/windows × amd64/arm64，另有 linux/armv7 给 32 位 ARM 设备；解压即用，不需要 Go）
#    https://github.com/caidiekeji/LIDB/releases
#    一条命令装成服务（在解压出来的目录里跑，脚本认包内的二进制）：
#    sudo PREFIX=/opt/lidb DATA=/var/lib/lidb ETC=/etc/lidb PORT=9712 PROTO=9729 bash ./install.sh

# 2) 用 Go 直接装（需要 Go 1.23+）
go install github.com/caidiekeji/LIDB/cmd/lidb@latest
go install github.com/caidiekeji/LIDB/cmd/lidbctl@latest

# 3) 从仓库构建（零第三方依赖，不需要 cgo 和任何数据库客户端库；Go 1.23+）
git clone https://github.com/caidiekeji/LIDB.git && cd LIDB && go build ./... && ./lidb -version
```

装完的验证：`lidb -version` 打印 `LIDB <版本> <os>/<arch>`，`lidbctl version` 打印 `LIDB ctl ...`。

### 首次启动会打印两套凭据（都只打印一次）

```
bootstrap API key (shown once): <控制台 / HTTP 用的 API Key>
bootstrap admin account (shown once): username=admin password=<数据库账号密码>
```

这两套不是一回事，别混：

- `/v2/*`（建表、读写记录、发 Key、跑 SQL）用 **API Key**，请求头 `Authorization: Bearer <key>`；
- 数据面 LIDBP（`-proto-addr`，install.sh 默认给 `:9729`）用**用户名 + 密码**，认证是 SCRAM，口令不上线。

在哪看，三种安装方式分别应对：

- `deploy/install.sh`：安装结束把两条直接列出来，**同时写到 `<ETC>/initial-credentials.txt`（0600 root）**——
  终端滚没了、CI 里装的、远程会话断了的，都能从文件里捞回来；存进密码管理器后删掉它。
- 发行包解压直接跑、`go install`、从仓库构建：就在当前终端输出里（也可 `grep -a bootstrap` 日志）。
- **重装/升级不会重印、也不会重置**：库里已有账户和 Key 时只提示"本次不重印"，凭据文件不被覆盖。

忘了也不要紧——能碰到数据目录就有权恢复：停掉服务后
`lidb -dir <数据目录> -reset-admin` 会生成新密码并打印，同时撤销该账号所有会话（只改密码用 `-passwd <用户名>`）。

### 装完五步就能用

```bash
CTL="/opt/lidb/bin/lidbctl -addr https://127.0.0.1:9712 -cacert /etc/lidb/tls.crt -key <API Key>"

# 1) 探活
curl -sk https://127.0.0.1:9712/v2/health

# 2) 给业务单独签一把只读限表 Key（别把 admin Key 直接塞给应用）
$CTL key add -name web -scope read -tables orders -ttl 720h

# 3) 跑一条 SQL（建表必须声明主键）
$CTL sql -c "CREATE TABLE orders (id TEXT PRIMARY KEY, amount INT)"
$CTL sql -c "INSERT INTO orders (id, amount) VALUES ('o1', 100)"
$CTL sql -c "SELECT * FROM orders"

# 4) 改掉 admin 初始密码（它以明文留在凭据文件和系统日志里）
$CTL user passwd -name admin

# 5) 客户端：Node 见 clients/node/README.md；其它语言实现 LIDBP/1，或直接打 /v2/sql
```

## 快速开始

```bash
go build ./...
go run ./cmd/lidb -addr :9712 -dir data/lidb -web web
# 分片模式（4 个独立目录，写吞吐约 2.3 倍，检索会因扇出变慢）
go run ./cmd/lidb -addr :9712 -dir data/lidb -shards 4 -web web
```

**程序连库有两条路**，都要求凭据，没有匿名入口：

- **LIDBP 线协议**（`-proto-addr`，如 `:9729`）：一个地址 + 用户名 + 密码，SCRAM 认证，口令不上线，
  单连接多路复用（默认 64 条并发）。高吞吐、长连接场景走这条。
- **HTTPS 上的 `POST /v2/sql`**（9712，默认开，`-sql=false` 可关）：API Key + JSON，
  适合能过网关、不方便开裸 TCP 的场合，也是网页控制台 SQL 台的底座。

9712 的其它 `/v2/*` 是管理面：建表、按 id 读写记录、发 Key、管账户、审计。

| 参数 | 默认 | 说明 |
|---|---|---|
| `-dir` | `data/lidb` | 数据目录；分片模式下每片是 `dir/shard-00…` |
| `-shards` | `1` | 分片数，环境变量 `LIDB_SHARDS` |
| `-block-cache-mb` | `64` | 每个分片的块缓存 |
| `-compact-mbps` | `0` | 每个分片的压实限速（MiB/s），0 不限速 |
| `-ttl-sweep` | `30s` | 过期记录清理周期，0 关闭（到期后读不到，但物理删除靠它） |
| `-vec-seg-size` | `20000` | 向量索引每段多少条；越小段越多、常驻内存越低、检索要多归并几段 |
| `-node` | 空 | 集群节点 ID；为空是单机（不跑选举、不加写栅栏） |
| `-peers` | 空 | 其它节点，`id=url` 逗号分隔，如 `n2=http://10.0.0.2:8081` |
| `-cluster-token` | 空 | 集群端点（投票/心跳/状态）的共享密钥，配了 `-peers` 就必须给 |
| `-election-timeout` | `2s` | 多久没收到主的心跳就开始竞选 |
| `-heartbeat-interval` | `300ms` | 主发心跳的间隔 |
| `-proto-addr` | 空 | LIDBP 线协议端口（v2，用户名 + 密码，SCRAM）；`deploy/install.sh` 默认给 `:9729`，空=不开 |
| `-sql` | 开 | 服务 9712 上的 `POST /v2/sql`（Key 鉴权）；`-sql=false` 关闭，只留 LIDBP |
| `-migrate` | — | 只做一件事：把旧名的系统表搬成 `__lidb_schema` 后退出（不监听端口） |
| `-web` | `web` | 管理台静态目录，空字符串则只提供接口 |
| `LIDB_FSYNC=0` | 开 | 每次提交都 fsync；设为 `0` 关闭（压测/一次性导入），断电会丢最后一段提交 |

首次启动会在日志里打印两样东西（都只显示一次）：一把 **admin API Key**，和一个 **admin 账户密码**。
- 机器接入：把 Key 放进 `Authorization: Bearer <key>`；
- 人用管理台：浏览器打开 `http://localhost:9712`，顶栏用**用户名 + 密码**登录（不用再记 Key），
  `#/users` 页可以改密、开号、重置、删除；
- **忘了密码或丢了 Key**：停服务后 `lidb -dir <数据目录> -reset-admin` 会重置并打印新密码，
  不需要任何凭据（`lidb -passwd <用户>` 重置指定账户）。详见 [USAGE.md](USAGE.md#19-账户与密码人用的凭据以及忘记凭据怎么办)。

```bash
export KEY=<bootstrap key>
curl -X PUT localhost:9712/v2/tables/docs/records/d1 \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"title":"hello","tag":"rag"}'

curl -X POST localhost:9712/v2/collections/demo/search \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"vector":[0.1,0.2,0.3],"k":5}'
```

### 常见坑（都来自真机实测，装之前先扫一眼）

- **建表必须有主键**：`CREATE TABLE t (a INT, b TEXT)` 报 `primary key "id" is not a declared column`，
  要写成 `a INT PRIMARY KEY`（不声明时它默认找 `id` 列）。
- **`scope` 只接受 `read` / `write` / `admin`**：写 `ro`、`rw` 会 400 `bad scope`。
- **危险语句要显式确认**：`DROP TABLE` / `TRUNCATE` / `ALTER ... DROP COLUMN` 默认 403 `guard_blocked`，
  加请求头 `X-LIDB-Danger: <表名>` 才放行；`DELETE FROM t`（不带 WHERE）是 SQL 层直接拒绝，带这个头也不行。
- **`rows` 是数组的数组**（按 `columns` 顺序对齐），不是对象数组——和 pg/mysql2 不一样。
- **9712 默认是自签证书**：`curl -k`、`lidbctl -cacert /etc/lidb/tls.crt`、Node 用 `NODE_EXTRA_CA_CERTS`。
- **Node 原生协议里 INT 是 BigInt**，不能直接 `JSON.stringify`；`Conn.dial({ intsAsNumbers: true })`
  会在安全范围内转 Number（超 2^53 仍保留 BigInt）。见 [clients/node/README.md](clients/node/README.md)。
- **9729 没有 TLS**：只在内网/本机开，对外只暴露 9712。
- **`-reset-admin` 是离线命令**：必须先停服务，否则打不开数据目录。

同步写默认开启（每次提交都 fsync）。`LIDB_FSYNC=0` 关闭它，吞吐略升但断电/内核崩溃会丢最后一段已确认的提交；启动时会打印安全基线告警。

## 测试

```bash
# 单元 + 竞态
go test ./internal/arc/ ./internal/engine/ ./internal/api2/ ./internal/shard/ ./internal/cluster/ -race

# 整体联调：真拉进程 → 全链路 → 重启校验 → 并发校验 → 事务/分页/TTL → 副本 → 分片 → 改分片数 → 三节点选主
go build -o /tmp/lidb ./cmd/lidb && go build -o /tmp/replica ./cmd/replica && go build -o /tmp/lidbctl ./cmd/lidbctl
go run ./tools/e2e -lidb /tmp/lidb -replica /tmp/replica -lidbctl /tmp/lidbctl -web web

# 自家 SQL 通道验收（只用 Python 标准库，不需要任何数据库驱动）
LIDB_KEY=<admin key> python3 scripts/sqlcheck/httpcheck.py    # 228 项（含 CTE/UNION/窗口/外键级联/ALTER/会话事务）

# 压测（写 + 检索混合）
go run ./tools/loadgen -url http://127.0.0.1:9712 -token $KEY -n 3000 -dim 64 -q 1000 -c 8
```

实测数字（2 vCPU / 4G 沙箱，单进程单分片，同一台机器上跑客户端，非调优后的峰值）：

| 场景 | 结果 |
|---|---|
| 主键点查（`WHERE id = ?`） | 9,042 QPS @ c=1；18,778 @ c=8；19,761 @ c=32，p99 7.43 ms |
| 单条 `INSERT` | 7,701 QPS @ c=1；11,715 @ c=16 |
| `kill -9` 后恢复 | 2 秒重启，11.8 万行压测数据 + 97 行业务数据零丢失（WAL 回放） |
| 全表 `COUNT(*)`（12 万行） | **42–59 ms**（原先 1,680 ms）：根因是每行都做一次 TTL 点查，改成先探测「表有没有 TTL」再决定要不要逐行过期检查，并把计数下沉到引擎按前缀数键、多分片并行求和 |
| 全表 `COUNT(列)`（12 万行） | **52 ms**（原先 410 ms）：不再逐行 JSON 解码，改成在记录原始字节里精确匹配 `"col":`（覆盖索引式计数），多分片并行求和 |
| 全表 `COUNT(DISTINCT 列)`（12 万行，1000 个不同取值） | **51 ms**：同上，跨分片合并取值集合后去重 |
| 列表页 `ORDER BY id DESC LIMIT 20`（12 万行） | **2.0 ms**（原先 6,053 ms）：主键逆序区间扫，不再全表扫 + 排序 |
| 列表页 `WHERE id LIKE 'p:1:%' ORDER BY id LIMIT 20`（12 万行） | **1.9 ms**（原先 419 ms）：`LIKE` 固定前缀下推成引擎 `idPrefix` |
| 列表页 `ORDER BY <非主键列> DESC LIMIT 20`（12 万行） | **437 ms**（原先 10,192 ms）：排序键只算一次，不再每次比较都整行反序列化 |
| 多行 `INSERT`（100 行/条） | 半同步下 **一次提交一次 ack**（原先逐行提交，每行等一次往返）；一条语句整条原子，不再写一半 |

## HTTP 接口（`Authorization: Bearer <key>`）

| 方法 | 路径 | 作用域 | 说明 |
|---|---|---|---|
| GET | `/v2/health` | 无 | 健康检查 |
| GET | `/v2/stats` | read | 引擎统计、缓存命中、请求计数、集合列表 |
| GET | `/v2/metrics` | read | Prometheus 文本；默认要 Key，`-metrics-public` 可放开 |
| GET/POST | `/v2/keys` | admin | 列表（指纹/作用域/表/DDL/过期，不含明文） / 签发（可带 `tables`、`allow_ddl`、`ttl_seconds`） |
| DELETE | `/v2/keys/{fingerprint}` | admin | 按指纹吊销，下一次请求即 401 |
| GET | `/v2/audit?limit=&since=` | admin | 审计：登录成败、账户与 Key 变更、DDL、被拒的越权访问 |
| GET | `/v2/locks` | admin | 当前被登录退避锁住的键与剩余秒数 |
| PUT/GET/DELETE | `/v2/tables/{table}/records/{id}` | write/read/write | 单条文档读写删 |
| GET | `/v2/tables/{table}/records?prefix=&field=&value=&order=&after=&limit=` | read | 前缀/等值/排序三种列表，均支持游标翻页 |
| DELETE | `/v2/tables/{table}/records?prefix=&limit=` | write | 按前缀范围删除（空前缀需 `all=1`，防误删整表） |
| POST | `/v2/tables/{table}/reindex` | admin | 按当前记录重建该表字段索引 |
| POST/GET | `/v2/collections` | write/read | 创建 / 列出向量集合 |
| PUT/DELETE | `/v2/collections/{name}/vectors/{id}` | write | 写入 / 删除向量 |
| POST | `/v2/tables/{table}/batch` | write | 原子批写：`{"ops":[…],"if":[…],"idem":"token","idem_ttl":小时}`，全成或全败 |
| GET/POST | `/v2/tables/{table}/sort-keys` | read/admin | 声明排序字段（最多 4 个），声明后需 reindex 历史数据 |
| POST | `/v2/collections/{name}/search` | read | HNSW 最近邻检索，`{"vector":[...],"k":10,"ef":64}` |
| POST | `/v2/tables/{table}/verify-index?fix=1&limit=` | admin | 比对记录与字段索引、排序索引、TTL 两侧的派生键；`fix=1` 一次事务修完 |
| POST | `/v2/collections/{name}/compact` | admin | 重建向量段（清墓碑与碎片），返回活条目与统计 |
| GET | `/v2/collections/{name}/stats` | read | 段数、活跃段大小、活条目、墓碑、段字节 |
| GET | `/v2/changes?since=&after=&limit=` | read | 增量变更流（含墓碑），供只读副本拉取；分片模式按片导出 |
| GET | `/v2/repl/wal?replica=&shard=&after=&applied=&limit=` | repl token | 主库吐 WAL 记录（长轮询；410=段已回收，409=从库领先） |
| GET | `/v2/repl/status` | repl token | 各从库追到哪、槽水位、半同步需求 |
| POST | `/v2/merge` | admin | 对端推送变更，按 `(ts,origin)` LWW 合并（集群内复制用） |
| POST | `/v2/cluster/vote` · `/v2/cluster/heartbeat` · `GET /v2/cluster/status` | 集群密钥 | 选主用；不接受数据面 API Key |

批写的 body 里，每条操作必须明确是写还是删（`put` / `delete` 二选一，同时给会被 400 拒绝）：

```json
{
  "ops": [
    {"put": {"id": "o1", "doc": {"amount": 100, "status": "open"}}},
    {"put": {"id": "o2", "doc": {"amount": 60}, "ttl": 3600}},
    {"delete": {"id": "o3"}}
  ],
  "if": [{"id": "o1", "ts": 0}],
  "idem": "retry-token-1",
  "idem_ttl": 2
}
```

`if` 里的 `ts: 0` 表示「必须不存在」，`ts: N` 表示「当前版本必须等于 N」（N 从 `GET` 的 `X-Arc-Ts` 拿）。

单条记录接口的附加参数（都是可选的）：

- `PUT .../records/{id}?ttl=秒`——到期后读不到（由后台清理物理删除）；
  覆盖写不带 `ttl` 等于**清除**过期时间（整篇替换语义），想续期就把 `ttl` 再带上；
- `PUT/DELETE ...?if_ts=N`、`If-Match: N`、`If-None-Match: *`——条件写，冲突返回 409 且带 `actual_ts`；
- `GET` 响应带 `X-Arc-Ts`，就是下一次条件写的期望值；
- `GET .../records?after=<id>&limit=N`——游标翻页，响应里的 `next` 只在还有下一页时出现；
- `?field=&value=` 等值查询；`?order=<field>:asc|desc` 按声明字段升/降序，
  未声明同名字段时 `order=id` 按主键排序；
- `DELETE .../records?prefix=<p>&limit=N` 按前缀范围删，`all=1` 才能删空前缀（整表）。

`/v2/stats` 在分片模式下会额外返回 `shards` 数组（每片的目录、ts、SST 文件数、向量数、压实次数），
用于发现路由不均。

错误统一为 `{"error":{"code","message"}}`；`code` 取值 `invalid_argument`(400) / `not_found`(404) / `conflict`(409) /
`not_leader`(409，集群模式下本节点不是主，响应头带 `X-Arc-Leader` / `X-Arc-Term`) / `unauthorized`(401) /
`forbidden`(403) / `not_implemented`(501) / `internal`(500)。
删除不存在的记录或向量返回 404，不做静默成功。

## 原生协议 LIDBP/1（0.28.0 起，0.29.0 起是唯一的数据平面）

LIDB 的数据库连接只有这一种形态：**TCP + 一个端口 + 用户名密码**（SCRAM，口令不上线），
与 PG、MySQL 同类。PG 线协议在 0.27.0 短暂存在过一版，0.29.0 已删除——一个库只留一种连法。
它要解决的是 PG 协议的三个硬限制：一条连接一次只能一个查询在飞、取消要另开一条连接且没有回执、结果是行式的：

| 能力 | LIDBP(v2) | PG 线协议 |
|---|---|---|
| 一条连接并发多查询（`stream` 多路复用，响应可乱序） | 是 | 否（要开 N 条连接） |
| 一次往返提交 N 行且原子 | `BATCH`（≤1000 行） | 只能拼多值 INSERT 文本 |
| 结果编码 | 列式批量 + 二进制（DECIMAL 发 int64 定点，不丢精度） | 行式文本/二进制 |
| 服务端游标 | 有（`QueryPage` / `FETCH`） | 不支持 |
| 取消 | 带内 `CANCEL`，有回执 | 另开连接 + secret key，无回执 |
| 压缩 | 按帧可选，复用自研 LZ（压不小就不压） | 无 |
| 现有客户端 | 本仓库的 Go / Node 客户端、`lidbctl sql` | 已删除（0.29.0） |

代价要写清楚：**标准工具连不上**（psql、DBeaver、各类 PG 驱动都不行），驱动得用本仓库的，
或者照 `docs/PROTOCOL.md` 自己实现一个——协议 200 行就能写完，`clients/node/lidbproto.js` 是现成样例。

规范在 [docs/PROTOCOL.md](docs/PROTOCOL.md)（帧格式、opcode、类型编码、并发与事务语义、明确不做什么），
同机实测对比在 [docs/PROTOCOL-BENCH.md](docs/PROTOCOL-BENCH.md)：**32 路并发快 7–12 倍，串行单发慢约 40%**
（多出来的开销是「可乱序回收 + 可取消」要付的调度成本）。

```bash
./lidb -addr :9712 -proto-addr :9719 -dir data/lidb -web web
```

Go：

```go
import "github.com/caidiekeji/LIDB/lidbproto"

c, err := lidbproto.Dial(lidbproto.Options{
    Addr: "127.0.0.1:9719", User: "admin", Password: pw, Compress: true,
})
defer c.Close()

res, err := c.Query(ctx, "SELECT id, v FROM users WHERE age > $1", lidbproto.Int(18))
for _, row := range res.Rows {          // 列式批量解出来仍是普通的 [][]Value
    fmt.Println(row[0].S, row[1].I)
}

// 一次往返写入并原子提交（任何一行失败整批回滚）
n, err := c.Batch(ctx, "INSERT INTO t (id,v) VALUES ($1,$2)", [][]lidbproto.Value{
    {lidbproto.Text("a"), lidbproto.Int(1)},
    {lidbproto.Text("b"), lidbproto.Int(2)},
})
```

Node（零依赖）：

```js
const { Conn } = require('./clients/node/lidbproto')
const c = await Conn.dial({ host: '127.0.0.1', port: 9719, user: 'admin', password: pw })
const r = await c.query('SELECT id, name FROM users WHERE age > $1', [18])
console.log(r.rows)
await c.batch('INSERT INTO t (id,v) VALUES ($1,$2)', [['a', 1], ['b', 2]])
```

边界（都在规范里写清了，不在这里含糊）：明文传输（公网必须前置 TLS）、`SUBSCRIBE` 未实现、
取消只能在语句边界生效（执行器还没铺 `context`）、`BATCH` 单次上限 1000 行（与引擎单批原子写上限一致）。

**一处必须知道的安全边界**：行策略与列掩码目前只在 HTTP 入口（`/v2/sql`）施加，
**9719 拿到的也是未套策略的 DB 句柄**——用 `write`/`admin` 账户从这里连进来，
能绕过在控制台里配置的行策略直接读到原始数据。这不是 LIDBP 引入的（PG 端口自 0.27.0 起如此），
但意味着**这个端口只能暴露给可信网络**，不要当成「带策略的入口」。详见 `docs/PROTOCOL.md` §11.1。

## SQL：一个端口，用户名 + 密码

SQL 执行器在 `internal/sqlcore`，跑在自研引擎之上：**表 = 文档表，列 = JSON 顶层字段，主键是 `id` 列**。
程序连库只有一条路——`-proto-addr` 上的 **LIDBP**：TCP 线协议、一个端口、用户名 + 密码，
和 PostgreSQL 的 5432、MySQL 的 3306 是同一个形状。`POST /v2/sql` 与 PG 线协议都不再是对外连接方式
（前者只剩给网页控制台里的 SQL 台用）。

```bash
# 启动：数据库端口 + 控制台端口
./lidb -addr :9712 -proto-addr :9719 -dir data/lidb -web web

# 命令行交互式（运维面：走控制台端口 + admin Key，不是数据面连接）
lidbctl sql -key $KEY            # \dt 列表 · \d users 看结构 · \q 退出
lidbctl sql -key $KEY -c "SELECT 1"

# 任意语言：连 127.0.0.1:9719，说 LIDBP（Go 客户端见 lidbproto/，Node 见 clients/node）
```

```go
conn, err := lidbproto.Dial(lidbproto.Options{
    Addr: "127.0.0.1:9719", User: "admin", Password: os.Getenv("LIDB_PASSWORD"), Database: "main",
})
res, err := conn.Query(ctx, "SELECT id, name FROM users WHERE age > $1", sqlcore.IntVal(18))
```

认证是 SCRAM 结构：口令不上线，服务端只存 PBKDF2 输出，双方用挑战-应答互证。
详见 [`docs/PROTOCOL.md`](docs/PROTOCOL.md) §6。

`lidbctl sql` 与网页控制台是**同一层东西**：给人用的运维面，鉴权用登录态/Key，会经过危险操作守卫。
程序连库请用 9719（LIDBP），那条路上没有危险守卫，DDL 会直接执行。

文件 `README` 下面这段是**控制台内部接口**的说明，保留是为了维护控制台，不是给应用连库用的：

```bash
# 仅当你在改控制台本身时才会用到（-sql 默认开，只服务于 /web 里的 SQL 台）
curl -s -X POST http://127.0.0.1:9712/v2/sql \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"sql":"SELECT id, name FROM users ORDER BY id"}'
```

支持的语句：`CREATE TABLE`、`DROP TABLE`、`CREATE [UNIQUE] INDEX`（单列与复合）、**`ALTER TABLE`（加列/删列/改列名/改表名）**、
`INSERT`（多行、支持 `DEFAULT`、**`INSERT … SELECT`**）、`UPDATE`、`DELETE`、`SELECT`、
`WITH`（CTE，**含 `WITH RECURSIVE`，主体可以是 `INSERT` / `UPDATE` / `DELETE`**）、`UNION` / `UNION ALL`、
`BEGIN [ISOLATION LEVEL …]` / `COMMIT` / `ROLLBACK` / `SET TRANSACTION ISOLATION LEVEL …` /
**`SAVEPOINT` / `RELEASE` / `ROLLBACK TO SAVEPOINT`**、
`ANALYZE`、`EXPLAIN`，以及自省命令 `SHOW TABLES` / `DESCRIBE t`（`DESC t`、`SHOW COLUMNS FROM t` 等价）。

**多库（0.26.0 起）**：`CREATE DATABASE` / `DROP DATABASE` / `SHOW DATABASES` / `USE db` / `SHOW TABLES FROM db`，
表名支持 `db.table` 限定。库不是物理对象，而是**表名前缀**：`shop` 库的 `orders` 表在存储里就叫 `shop.orders`，
所以建库不搬数据、删库只删这个前缀下的表，引擎、复制、分片、审计全都不用改。默认库 `main` 的表名不带前缀——
0.26.0 之前建的表原地就是 `main` 的，一个字节都不用迁移。`db.table` 里 `.` 是分隔符，因此表名与库名本身不允许带点。
外键只连**本库**的表（`REFERENCES 父表(列)` 按当前库解析，也可以显式写 `REFERENCES shop.cat(id)`）；0.26.1 修掉了「非默认库里建外键会落到默认库找同名表」的 bug——默认库恰好有同名表时它会被静默连上，没有就直接报 `unknown table`。

关系能力（都能在业务查询里直接用，不是解析完就丢）：

| 能力 | 说明 |
|---|---|
| 类型系统 | `int`、`float`、`text`、`bool`、`json`、**`decimal`**（定点，1e6 标度，加减乘除与 SUM/AVG 精确到 6 位）、**`date` / `timestamp`**（真校验：`2026-02-30` 直接报错，值规范化成 ISO 文本） |
| 表达式 | 算术与比较、`LIKE` / `IN` / `BETWEEN` / `IS [NOT] NULL`、**`||` 字符串连接**（任一侧为 NULL 结果为 NULL，与 SQL 标准一致）、**`CASE WHEN … THEN … [ELSE] END`（搜索形与 `CASE x WHEN v` 简易形，只求值命中分支）**、**`LIKE … ESCAPE 'c'`**（转义符须单字符；不写则反斜杠不是转义符，与标准一致）、`$1` 参数占位，**`LIMIT $1 OFFSET $1` 参数化分页** |
| 约束 | `PRIMARY KEY`、`NOT NULL`、**`DEFAULT`**（INSERT 缺列时补值，`ALTER ADD COLUMN` 回填存量行）、`UNIQUE`、**`CREATE UNIQUE INDEX`（含复合，写入时真判重）**、`CHECK (expr)`（按行求值）、`REFERENCES 父表(列)` 与**表级多列外键 `FOREIGN KEY (a,b) REFERENCES t(x,y)`**，`ON DELETE RESTRICT / CASCADE / SET NULL / SET DEFAULT` 都会真的沿外键图传播（默认值指回被删行时当场报错，不会写出悬空引用）、**`DEFERRABLE INITIALLY DEFERRED`**（延迟到 `COMMIT` 统一验，先插子行后插父行能过；自动提交下仍立即检查，与 PG 一致） |
| 连接 | `INNER` / `LEFT` / **`RIGHT` / `FULL` / `CROSS`** JOIN，可连续多表；`ON` 为等值条件的 `AND` 组合；**外连接按书写顺序执行**（换序会改变语义，EXPLAIN 里会写明） |
| 子查询 | `IN` / `EXISTS` / 标量子查询，**非关联的一次算完，关联的逐行绑定外层值**（按外层键值缓存，重复键不重算；内外层同名列不会串味） |
| CTE / 集合 | `WITH a AS (...), b AS (...)`（物化成会话内临时表，被引用两次也只算一次）、**`WITH RECURSIVE`**（`base UNION [ALL] 递归段`，工作表现在 + 迭代求值，`UNION` 去重可终止环，轮次上限 1000、行数上限 20 万，超了明确报错而不是卡死）、**`WITH … INSERT/UPDATE/DELETE`**（CTE 在 DML 的子查询里可见）、`UNION` / `UNION ALL`（列数校验、链上出现一次非 `ALL` 就整体去重、末尾 `ORDER BY` 可用序号） |
| 窗口函数 | `ROW_NUMBER / RANK / DENSE_RANK / COUNT / SUM / AVG / MIN / MAX / LAG / LEAD`，支持 `PARTITION BY`、**命名窗口 `WINDOW w AS (...)` + `OVER w`**、**`ROWS` / `RANGE` 帧**（`RANGE` 支持带偏移的值域帧：`RANGE BETWEEN 5000 PRECEDING AND CURRENT ROW`，降序时偏移方向跟着翻转；多列/文本排序键没有可定义的加减，明确报错），累计帧走前缀和 |
| 分组 | `GROUP BY <列>` + `HAVING`（可含聚合）、`COUNT(DISTINCT col)`、**`GROUP_CONCAT(col[, 'sep'])` 与 `GROUP_CONCAT(DISTINCT col)`（空集返回 NULL）**，`ORDER BY` 支持别名、限定名与数字序号。`GROUP BY` 只接受列名——表达式/别名/序号明确不支持 |
| 写入冲突 | `INSERT … ON CONFLICT [(主键)] DO NOTHING` / `DO UPDATE SET …[WHERE …]`（`SET`/`WHERE` 里的列引用指向旧行）；冲突目标只支持主键，写别的唯一索引直接报错。**KV 接口不能写 SQL 表**：对建过 schema 的表 `PUT/DELETE /v2/tables/{t}/records/{id}` 返回 409 `sql_managed_table`（两边共用主键空间，KV 整份覆盖会把 schema 的列吃掉，0.30.3 起直接拦掉） |
| 隔离级别 | `BEGIN ISOLATION LEVEL READ COMMITTED / REPEATABLE READ / SERIALIZABLE`、`SET TRANSACTION ISOLATION LEVEL …`。`REPEATABLE READ` / `SERIALIZABLE` 在 `BEGIN` 时定格一个提交序号，事务内所有读（点查、全表扫、索引扫、TTL 判定）都看这个视图；写冲突靠提交时的前置版本校验发现。`READ UNCOMMITTED` 明确拒绝——本引擎从不暴露未提交行，假装支持才是骗人 |
| 计数与扫描 | `COUNT(*)` 按前缀数键（不解码文档）；`COUNT(列)` / `COUNT(DISTINCT 列)` 在记录原始字节里精确取列（覆盖索引式计数）；翻页、索引查询、计数都在**分片间并行**。单分片内仍是单线程顺序扫，这是 LSM 的读路径决定的 |
| 优化器 | 真有一个**基于代价的连接顺序搜索**：`joinplan.go` 把 WHERE 拆成合取项、按引用表算可达边，`n ≤ 8` 时用子集 DP 枚举连接顺序，代价模型是「行处理次数」（全表扫=行数、主键点查=1/行、索引等值、哈希建表+探测+输出，选择率取两侧 distinct 倒数较大者，无统计时按 1000 行 / 10%）；>8 张表退回书写顺序；**含外连接时锁死书写顺序**；`ANALYZE` 采到的行数与 distinct 数会进入代价 |
| 执行计划 | `EXPLAIN <stmt>` 打印**真实会走的那条路径**：`JoinOrder (a → b → c) cost=… 已按代价重排/书写顺序已是最优/含外连接保持书写顺序`、每一步用 `IndexJoin` / `HashJoin` / `SeqScan` / `Filter`、窗口与 UNION/WITH 分段，没有统计时显示 `est=?` 而不编数字 |

举一段真实输出（本机实例，`examples/demo-db.sql` 已执行过 `ANALYZE`）：

```sql
EXPLAIN SELECT c.name, SUM(o.total_amount)
FROM orders o JOIN customers c ON o.user_id = c.id
WHERE c.level = 'gold' GROUP BY c.name;
```
```
HashAggregate (group by c.name)
  JoinOrder (o → c) cost=474 — 书写顺序已是最优
    IndexJoin (INNER) ON o.user_id = c.id — 按 c 主键探测 (est=450 cost=462)
      SeqScan orders AS o (est=12)
      IndexScan c ON id (逐行点查)
      Filter c.level = 'gold'
```

三表以上的顺序由 DP 选：把 `orders o JOIN employees e JOIN departments d` 写反了，计划里能直接看到
`JoinOrder (o → e → d) cost=14 — 已按代价重排（书写顺序不是最优）`；而一旦有 `LEFT/RIGHT/FULL`，
就会写 `保持书写顺序（含外连接，换序会改变语义）`——这两句都不是装饰，是执行器真的这么走。

统计信息的用法也说清楚：`ANALYZE` 采行数 + 每列 distinct 数，选择率按 `1/distinct` 估，
没有统计的表按 1000 行兜底。所以「小表驱动大表」这类判断在没 ANALYZE 时可能不准——
这不是猜，是显式兜底，EXPLAIN 里 `est=?` 就是提示你该 ANALYZE 了。

**事务要跨请求就必须带 `session`**（HTTP 本身无状态，假装有事务才是骗人）：

```bash
curl -s -X POST http://127.0.0.1:9712/v2/sql -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"sql":"BEGIN","session":"order-42"}'
# …同一个 session 里 INSERT / SAVEPOINT sp1 / ROLLBACK TO SAVEPOINT sp1 / COMMIT
```

同一 `session` 名的多次请求共用一个连接级会话，空闲 2 分钟自动回收（未提交的事务回滚）；
不带 `session` 的请求仍是「一条语句一个自动事务」，此时发 `BEGIN` 会明确报错，而不是回一个
`BEGIN` 却什么都没开。

**这一版主动砍掉了 PG/MySQL 线协议**（0.11.0 起）：不实现别人的报文，也就不承诺别人的语义与元数据，
不再有「连上了但 `\d` 没结果」「两套凭据」这类夹生状态。要跨语言就发 HTTP，要命令行就用 `lidbctl sql`。

如实标注还差什么（都是明确报错或明确不承诺，不是静默算错）：

| 仍不支持 | 现状 |
|---|---|
| 单分片内的并行扫 | 分片之间是真并行（每片一个 goroutine，结果归并），但一个分片内部是一次顺序 LSM 扫。做片内并行要按 SST 文件切分并保证跨文件一致性，收益在 12 万行量级不明显，没做 |
| `ORDER BY <非主键列>` 的索引下推 | 声明了排序键（`CREATE INDEX`）的表，引擎能按排序索引翻页，但 SQL 层不下推：索引里同值的行按 id 升序、逆序扫变成 id 降序，而内存排序是稳定排序、同值保持 id 升序，两种次序在 `LIMIT` 边界上会返回不同的行（分页时表现为某条记录既出现又消失）。宁可 12 万行 437 ms 的内存排序，也不给会错行的快路径。需要索引级速度时把序做成主键的一部分（`post:<board>:<ts>:<seq>`），走的就是已经下推的主键区间扫 |
| 通用覆盖索引扫描 | 只有「计数」这类聚合能只读索引/字节而不解码文档；`SELECT a, b FROM t WHERE c = …` 仍要回表取整行（这是行存，不是列存） |
| `DEFERRABLE` 的完整语义 | 只覆盖外键的子行检查；不支持 `SET CONSTRAINTS DEFERRED/IMMEDIATE` 运行时切换，也没有「父行删除延后判定」 |
| 真正的 `SERIALIZABLE` | 现在是「快照读 + 提交时写冲突检测」（等价于 PG 的 REPEATABLE READ）。没做 SSI 谓词锁，**写偏斜（write skew）这类异常仍可能出现**——需要严格串行化时请自己加锁或用单行版本条件 |
| CTE 内部再写 CTE / DML 改 CTE | CTE 是查询期临时结果，对它 `INSERT/UPDATE/DELETE` 明确报错；`WITH` 里套 `WITH` 可以，但被引用的 CTE 只读 |
| 递归 CTE 的多分支与 `SEARCH/CYCLE` 子句 | 支持 `base UNION [ALL] 单段递归`；多段递归会按顺序各跑一遍，`SEARCH` / `CYCLE` 明确不支持 |

语义边界（都是明确的取舍，不是没做完）：

| 边界 | 说明 |
|---|---|
| 事务范围 | 带 `session` 才跨请求；跨分片/跨表的提交不是全局原子（逐表批写，中途失败会留下部分已提交的表） |
| `ORDER BY` 的 NULL 位置 | 恒排在最后 |
| DDL 在事务里 | 隐式提交且 `ROLLBACK` 不回滚（LSM 上做可回滚 DDL 代价过大，不制造假象） |
| 默认值的回填 | `ALTER ADD COLUMN … DEFAULT x` 会重写存量行；表很大时这是一次全表写，心里要有数 |
| 凭据 | 只有 API Key 一套（read / write / admin 三种作用域），SQL 与数据面共用 |

验收脚本：`scripts/sqlcheck/httpcheck.py`（只用标准库，228 项，含只读 Key/表级 Key/行级策略的权限边界、行范围比较与**表达式策略（跨列/函数/子查询）**、
列掩码与**掩码格式自定义（keep:N / pattern: / hash）**、列级权限的**按表归属判定（JOIN 同名列不误伤）**、
危险操作守卫的拒绝与确认头（含**`WHERE 1=1` 这类恒真条件与「主键等值」的语义判定**）、审计链校验、外部锚定与**RFC 3161 第三方时间戳**、
CTE/递归 CTE/UNION/窗口帧/外键级联/ALTER/会话事务/隔离级别）。

## 分片

`-shards N` 把逻辑库按 `FNV-1a(名字 + id) % N` 切到 N 个独立目录，每片一个完整的 LSM + HNSW：

- 记录与向量的读写只落一个分片；
- 列表、字段查询扇出全部分片后按 id 归并，limit 在归并后生效；
- 向量检索扇出全部分片各取 top-k，再按距离归并出全局 top-k；
- 任一分片报错就整体报错，不会用部分结果冒充成功；
- 跨分片批写：一次 batch 里的 id 可以落在不同分片，逐片提交 + 幂等 token 重放；提交期间持**写屏障**，
  所以任一单个读操作看不到半个事务（原子且单次读不可见中间态，但仍不是 MVCC）；
  带 `if` 前置条件的跨片批写直接 400（跨片条件无法在一次判定里成立）；
- 改分片数不需要重灌：`lidbctl reshard -dir <目录> -shards <N>`，`SHARDS` 清单是 N 的唯一真相，
  重启自动跟随清单；迁移后 ts 从 1 重新开始，靠 ts 增量同步的副本必须全量重同步；
- API Key 只存在 0 号分片。

实测（2 核、2000 条 64 维、8 并发）：1 分片 1227 写/秒 + 5165 检索 QPS；4 分片 2779 写/秒 + 2886 检索 QPS。
分片换来写并行，代价是检索扇出在多核不足时更慢——按机器核数和集合规模选，不要默认开。

## 时间点恢复（PITR，0.30.0 起）

```bash
lidb -dir /var/lib/lidb -wal-archive /var/lib/lidb-archive ...   # 归档目录必须在数据目录之外
lidbctl snapshot -addr https://127.0.0.1:9712 -key $ADMIN -insecure -label daily
lidbctl pitr -base <快照目录> -to /tmp/recovered -ts <提交序号> -archive <归档目录> -enc-key-file enc.key
```

回到「提交序号 ≤ N」那一刻，>N 的写入丢弃；归档有缺口就报错退出，不产出半成品目录。
序号不是墙钟时间，需要自己从审计或 `/v2/health` 反推。

## 全文检索（0.30.0 起）

```sql
CREATE FULLTEXT INDEX ON goods (title, description);
SELECT id FROM goods WHERE MATCH(title) AGAINST('华为 手机') LIMIT 20;
```

倒排表实现，中文二元切分，多词取交集；单行写、批量 INSERT、事务提交三条路径都会维护索引。
没有相关度排序，不能与 join 同用——它是过滤器，不是搜索引擎。

## 角色与 GRANT（0.30.0 起）

```sql
CREATE ROLE analyst;  GRANT SELECT ON goods TO analyst;  GRANT analyst TO ops;
```

只有 admin 能改；签发 Key 时带 `roles` 即按角色判权，越权返回 403，`REVOKE` 立刻生效。

## 结构体检：`lidbctl check`（0.22.1 起）

```bash
go run ./cmd/lidbctl check -dir ./snapshots/snap-base -enc-key-file ./enc.key
```

只读校验「L1+ 层内键区间不重叠」「每个 SST 可完整迭代且首末键与 `MANIFEST` 一致」
「`MANIFEST` 与层结构对得上」。这类问题不会报错，只会让某些键**查不到**——
0.22.0 及更早的压实就踩过（见 DECISIONS ADR-053），所以升级后请对一份旧快照跑一次。

## 日志复制：主从（0.22.0 起，可做故障切换）

```bash
# 1) 从库先建基线（空目录直接拉会拒绝启动：那不是从头复制，而是缺一截）
go run ./cmd/lidbctl snapshot -addr http://10.0.0.1:9712 -key $ADMIN_KEY -label base
go run ./cmd/lidbctl restore -from ./snapshots/snap-base -to /data/r1

# 2) 主库开复制端点，从库按主库的 ts 落盘
go run ./cmd/lidb -addr :9712 -dir /data/n1 -repl-token $REPL_TOKEN
go run ./cmd/lidb -addr :9713 -dir /data/r1 -replica-of http://10.0.0.1:9712 \
       -replica-id r1 -repl-token $REPL_TOKEN

# 3) 主库挂了：从库清标记、接管（不带 -promote 起主库会被拒，防双主）
go run ./cmd/lidbctl promote -dir /data/r1
go run ./cmd/lidb -addr :9713 -dir /data/r1 -repl-token $REPL_TOKEN
```

复制的是 WAL 本身：从库按 `ts == LastTs+1` **严格连续**应用（缺一段就报 gap 退出，绝不跳过去），
拒绝本地写，所以从库的 `(ts, 数据)` 与主库逐条相同——提升后不需要转换。主库按每个从库的
复制槽保留 WAL，从库落后超过 `-repl-stale-after` 就不再拖住水位。

从库按**整批一次 fsync** 落盘（0.22.1 起）：0.22.0 的逐条 fsync 把追平吞吐压在约 1000 行/秒
（主库 7000+ 行/秒），落后时永远追不上；现在是 10 万行/秒量级（60 万行 4 秒追平）。

复制端点报的 head 是「已进 WAL 的最大序号」（0.22.2 起，`SubmittedTs`），不是内存表水位：
用后者会落在「WAL 已有记录、内存表还没应用」的窗口里，把正在追平的从库判成「领先主库」
并让它退出（实测从库在 `ts=199599` 被 `head=199598` 踢掉）。从库侧对这类错位也有 30s 宽限。

`-repl-sync N` 打开半同步：本地持久化之后等 N 个副本确认，超时返回
`replica did not acknowledge the commit in time`——**这条提交已落盘且可读，重试会写两次**。
写延迟靠复制端点的长轮询压到一次往返（实测 13ms，不开长轮询是 200ms = 轮询间隔）。

实测（本机三节点）：`kill -9` 主库后从库读得到全部 53 条（含一条未 ack 但已提交的写），
`promote` 后新主可写且 `SUM(v)=3559` 不变；`-repl-sync 2` 下停掉一个从库，写 2017ms 报错、
该行仍可读。细节与参数表见 `USAGE.md` §5。

## 自动故障切换：租约仲裁（0.23.0 起）

主库必须持有一份**有期限的租约**才接受写；租约由一个独立的 `lidbctl witness` 进程发放。
从库在主库持续不可达、且自己数据足够新时，**赢得租约**才接班。三件事分开保证：

- 防双写：仲裁者在 TTL 内只认一个持有者；旧主续不上租约，到点自己转只读并落 `lease.lost` 标记。
- 防丢数据：RPO 闸门看两件事——每个分片**追平主库水位**（主库确认过的写一条不少）、
  且**最近一次成功同步**不超过 `-max-data-loss`（默认 `failover-after + 2×ttl + 5s`，未知窗口）。
  判据不看「最后一条记录有多久」，否则主库一空闲就永远切换不了。
- 有据可查：主库转只读、从库接班都写日志与标记文件（`lease.lost` / `promote.state`）。

不做「ping 不通就提升」：那分不清「主库死了」和「网断了」，后者提升就是双写。
也不用 Raft：两节点时多数派是 2/2，任一节点故障就写不可用——那是拿可用性换一个本来就要的性质。
本机实测（`/tmp/drill1`，主 9791 / 从 9792 / 仲裁者 9790）：`kill -9` 主库后 31 秒从库接受写、
死前最后一条记录仍在；旧主库重启被 `lease is held by another node` 拒绝；反向再切一次 32 秒，
数据两侧一致——角色可反复互换且不丢写。

细节与已知边界见 `docs/DECISIONS.md` ADR-056 / ADR-057，操作与演练脚本见 `USAGE.md` §5。

## 只读副本（旁路逻辑复制，不能用于故障切换）

```bash
# 一次性追平（初始化 / cron）
go run ./cmd/replica -upstream http://127.0.0.1:9712 -key $KEY -dir data/replica -once

# 常驻轮询
go run ./cmd/replica -upstream http://127.0.0.1:9712 -key $KEY -dir data/replica -interval 2s
```

副本按 `/v2/changes` 拉「每键最新版本」并重放进本地引擎：记录、字段索引、HNSW 全部由引擎自己重建，
不需要第二套索引逻辑；墓碑也在流里，删除会传播。checkpoint 存 `_replica.state`，重启从断点继续。

边界：这条链路是「拉」、按 `(ts, origin)` LWW 合并，**不保留事务边界**，最终一致、不含共识；
分片主库的变更流从 0.20.0 起按片导出（不是 501）；副本不复制 API Key，需要单独签发（通常只给 read）。
要故障切换请用上一节的日志复制。

## 集群：自动选主 + 冲突合并

三个节点互相投票选一个主，只有主能写。写请求打到从节点会拿到 `409 not_leader`，
响应头 `X-Arc-Leader` 告诉你该找谁（负载均衡可以据此改道或直接返回重定向信息）。

```bash
# n1 上（n2/n3 同理，-peers 里排除自己）
go run ./cmd/lidb -addr :8081 -dir data/n1 -node n1 -cluster-token s3cret \
  -peers "n2=http://10.0.0.2:8081,n3=http://10.0.0.3:8081" -web ""

# 看角色与任期（集群密钥，不是数据面 Key）
curl -H 'X-Arc-Cluster-Token: s3cret' localhost:8081/v2/cluster/status
```

- 选举是 Raft 的选举部分：任期递增 + 每任期一票 + 过半数，心跳 300ms、超时 2s（可调）；
- **不做日志复制**：数据复制仍走 `/v2/changes` 拉取或 `POST /v2/merge` 推送两条旁路；
- 冲突按 LWW 合并：`ts` 大者胜 → `ts` 相同比 `origin` → 全同则墓碑胜（删除是终止状态）；
  只有记录与向量参与合并，索引/鉴权/幂等键一律拒绝（派生结构由本地写路径重建）；
- 集群端点用独立的 `-cluster-token`，不复用数据面 API Key：业务凭据不该带投票权；
- 边界：分区时可能出现双主（少数派一侧的主在收到更高任期前仍自认为是主），靠 LWW 收敛；
  follower 的读不保证不落后（要强一致读主）；`-peers` 是静态配置，加节点要重启。

单节点（不传 `-peers`）不跑选举，直接是主——单机部署不会被自己的栅栏挡住。

## 控制台

`web/` 是原生 HTML/CSS/JS（零构建、零依赖），由 `LIDB -web web` 同端口托管。控制台分两种形态，同一页面按 hash 切换：

- 空 hash 或 `#/wb` → **工作台**：对象树 + 多标签 + 数据网格 + 状态栏，按数据库客户端的用法走。
- `#/ops/*`、`#/security/*` 等 → **运维视图**：备份、复制、审计、指标、接口、密钥、账户，密度与工作台一致。

**凭据以账号密码为主，API Key 为辅**。打开控制台若没有凭据，会直接把登录框摆出来（一个浏览器会话弹一次）：填用户名密码即可，
身份可追、能带角色与库级权限、退出即作废会话。API Key 收在登录框下方的折叠区里，用于脚本、报表与只读接入——
它不绑定人会话，人手一把不好追责，丢了只能吊销重签。

**9712 是数据端口**（和 MySQL 的 `3306` 同级）：业务、SQL 客户端、控制台打的是同一个口，控制台只是这个口下的静态目录。

工作台（0.25.0 起）：

- **对象树**：连接 → **库** → 表 / 系统表 → 列。库行右侧标表数与「默认」；右键库可以新建表、删除库（默认库不可删）。点 `▸` 展开拉 `DESCRIBE`，列右侧直接标类型，主键带锁形图标。顶部搜索框按表名或列名过滤，命中在别的库时自动展开那个库。右键菜单：浏览数据、查看结构、设计表、插入行、新建查询、复制表名、删除表。
- **库**：顶栏「新建库」建库后直接切过去；建表、建查询、树的选择都按当前库走，状态栏始终显示当前库名。数据页发的 SQL 用全名（`SELECT * FROM shop.orders`），所以标签、网格、导出文件都能分清是哪个库的表。
- **多标签**：可同时开多个对象，标签右键支持关闭 / 关闭其他 / 关闭全部。
- **数据网格**：行号列 + 列头附类型 + 主键排序指示；**双击单元格改值**（发 `UPDATE … WHERE 主键 = …`，无主键表自动只读）；新增行有三个入口（工具栏蓝色「新增行」、滚到网格末尾点「+ 新增一行」、右键表「插入行」），都是表格顶部出一行内联编辑行，Enter 保存、勾选删除、写 `WHERE` 子句筛选、导出当前页 CSV；底部固定一条「当前 SQL + 行区间 + 分页器 + 每页条数 + 耗时」。
- **SQL 编辑器**：行号槽，`Ctrl/Cmd+Enter` 执行，有选区只跑选区，`EXPLAIN` 开关，结果集复用同一套网格。
- **表设计器**：已有表按列网格列出（列名 / 类型 / 非空 / 主键 / 默认值），加列删列实时生成 `ALTER` 序列并在右侧预览；新建表填表名与列后一键 `CREATE TABLE`。改列类型不提供——引擎没有 `MODIFY COLUMN`，需要重建表，界面上直说。
- **属性栏**（右侧）：表名 / 列数 / 主键 / 当前页区间 / 查询耗时 / 列清单；没开对象时显示连接版本、目录、分片、HA 模式与租约剩余。
- **状态栏**（底部）：连接状态、地址、版本、表数、当前对象行区间与耗时、HA 模式与租约。

破坏性操作（删表、删行、执行 DDL）走页内确认浮层，确认后按需补 `X-LIDB-Danger` 头再发给服务端——不用浏览器原生 `confirm`，也不用回 CLI 手动重发。

运维视图（原 15 视图收口）：概览 / 备份与恢复 / 复制与高可用 / 服务与集群 / 指标 / 审计 / 接口 / API 密钥 / 账户与角色 / 向量集合。

**备份不再是「只能 CLI」**：

| 端点 | 做什么 |
| --- | --- |
| `GET /v2/admin/snapshots` | 遍历 `-backup-root` 的 `snap-*`，按磁盘实际统计 files/bytes，附快照清单自校验结果 |
| `POST /v2/admin/snapshot/verify` | 还原到临时目录、真读一遍、删掉临时目录；返回表数与记录数（「这份备份现在能不能读出来」） |
| `POST /v2/admin/restore` | 还原到 `-restore-root/<name>`，返回停服/换目录/回退的命令；同名目录 409，不覆盖 |
| `GET /v2/server/info` | 版本、地址、数据目录、分片、启动时间、能力开关（快照/校验/恢复/复制/SQL） |
| `GET /v2/ha/status` | 模式（lease/replica/election/standalone）、租约剩余、持有者、仲裁、复制令牌 |

恢复不做就地覆盖：进程正打开自己的目录，就地写会把服务写坏。所以产出**新目录 + 可复制执行的切换命令**，
切过去和回退都只是一次 `mv`。

**一条运维纪律**：控制台的数据页对「有 schema 的 SQL 表」走 SQL 读写，对「没有 schema 的表」走
`/v2/tables` REST。用 REST 往 SQL 表的记录里写，不走 schema 与二级索引——`REST` 能读回、`count(*)` 会 +1，
但 `WHERE 主键 = ...` 与按主键排序都命中不到（缺列读成 NULL）。要改 SQL 表的数据，用 SQL 台或控制台数据页。

设计令牌在 `web/assets/app.css` 的 `:root` 与 `[data-theme="dark"]`；前端设计规则与历史索引放在本地记忆层（不入库）。
浏览器 CSP 是 `default-src 'self'`，页面上不能写内联 `style=`，样式只能落 class。

## 安全

默认姿态是**可信内网 + 少数运维**，不是「直接挂公网」。要对外提供服务，按下面这套做：

```bash
lidb -addr 127.0.0.1:9712 -dir /var/lib/lidb -web web     # 只监听本机，前面挂反代做 TLS
# 或者自己终结 TLS（两个参数必须成对，只给一个直接退出，不静默降级成明文）
lidb -addr 0.0.0.0:9712 -dir /var/lib/lidb -web web -tls-cert cert.pem -tls-key key.pem
```

**最小权限发 Key**（这是 0.16.0 的核心变化）：

```bash
lidbctl key add -name shop-api -scope write -tables orders,order_items,products
lidbctl key add -name bi-ro    -scope read  -tables orders,order_items
lidbctl key ls                 # 指纹、作用域、表、DDL、过期
lidbctl key rm -fingerprint <前12位>
lidbctl audit -limit 50        # 谁改了什么、谁被拒了
```

| 能力 | 状态 |
|---|---|
| TLS 监听 | 有（`-tls-cert` / `-tls-key`） |
| 表级白名单 + DDL 独立授权 | 有；SQL 按语法树收集表名，子查询/CTE/JOIN/`INSERT…SELECT` 都覆盖 |
| 外键级联不越权 | 有；`delete`/`update` 会校验级联闭包 |
| Key 可列可吊销 | 有；只存 sha256 摘要，按指纹吊销 |
| 审计 | 有；2 万条上限，超限裁旧；写失败打 stderr；HMAC 链防篡改 |
| 登录退避 | 有；落盘，重启不清零 |
| 密码策略 | 有；最短 10 位、禁弱口令、禁含用户名、禁连续序列 |
| 安全响应头 | 有；`nosniff` / `DENY` / `no-referrer` / 接口 `no-store` / 控制台 CSP |
| 静态加密 | 有；`-enc-key-file` 让 SST 块/索引/布隆、WAL、MANIFEST、向量段全变密文（AES-256-GCM，块级 AAD 防搬移）；旧库要 `lidb -encrypt` 离线迁移 |
| 行级 / 列级权限 | 有；Key 上带 `row`（等值 + `= != < <= > >= in / not in`，或 `-row-expr "表=条件"` 的**表达式**：跨列、`lower()`/`abs()` 等函数、`IN (SELECT …)` 与关联 `EXISTS`）与 `deny-col`（隐藏）/ `mask-col`（`full`/`last4`/`email`/`hash`/`keep:N`/`tail:N`/`pattern:xxxx-****-xxxx`），落在 SQL 执行器的 Store 层，JOIN/子查询/聚合/UPDATE 全部受限；掩码列离开裸列投影即 403；列级拒绝**按表归属精确判定**，JOIN 里同名但不同表的列不再误伤 |
| 向量集合隔离 | 有；集合名与表名共用 `-tables` 白名单（含列表过滤与创建校验） |
| 抗篡改审计 | 有；每条记录带 `prev`/`mac` 的 HMAC 链（记录自带 `mac_kind`，补上密钥不会把历史记录判成篡改），`GET /v2/audit/verify` 指出第一处断裂；`-audit-mirror` 库外镜像；`-audit-anchor` 把链尾锚到库外，「整链重算」也能被发现 |
| 请求限流 | 有；令牌桶 per-key + 全局，超限 429 + `Retry-After`（默认关闭，`-rate-limit` 打开） |
| 认证闸门 | 有且**始终开启**；按来源 IP 60 次/分 + 全局 120 次/分，在 PBKDF2 之前扣额度，挡住的登录返 429/`53300`。防止「换用户名」把 60 万轮哈希变成 CPU 放大器 |
| 严格启动 | 有；`-require-hardening`（或 `LIDB_REQUIRE_HARDENING=1`）要求 fsync + 静态加密 + 审计密钥 + 审计锚定 + TLS 全部就位且密钥/锚定不在数据目录内，否则拒绝启动。默认关，避免把现有小部署直接锁死 |
| WAF | **没有**；放在反代做（限流已在进程内解决，规则类拦截仍需 WAF） |
| 密钥轮换 | 有（0.18.0）；`-enc-key-file new -enc-key-old old` 在线逐文件重写、原子换 MANIFEST、滚 WAL；去掉旧钥重启即丢弃 |
| 危险操作守卫 | 有（0.18.0 起默认开，0.19.0 加语义级判定）；`DROP TABLE` / 无 `WHERE` 或 **`WHERE` 恒真（`1=1`、`'a'<>'b'`、`id='x' OR 1=1`）** 的 `DELETE`/`UPDATE` / `DROP COLUMN` 需 `X-LIDB-Danger: <表名>` 确认头；把主键钉死的条件（`id='x'`、`id IN (…)`）直接放行；`-guard-strict` 连「条件不限定主键」也要求确认；`-guard-allow` 按表放行 |
| 第三方时间锚 | 有（0.19.0）；`-audit-tsa <RFC3161 URL>` 让每条锚定都拿到 TSA 签名，token 存 `<anchor>.tsa`，imprint 覆盖锚定内容；`-audit-tsa-ca` 给 CA 才做信任链校验（不给就只验签名并在报告里标 `chain_ok:false`） |

细节与「Key 泄露怎么办」的处置流程见 `USAGE.md` 的「1.10 安全」。

## 目录结构

```
cmd/lidb/main.go          LIDB 服务入口（HTTP + 管理台静态页，优雅停机）
cmd/replica/main.go       只读副本：拉 /v2/changes 并重放，带 checkpoint
cmd/lidbctl/main.go        运维工具：reshard（改分片数）/ verify（索引校验）/ tables（每表记录数）
docs/STORE-DESIGN.md      事务/CAS/TTL/排序索引的设计与风险清单
internal/arc/             自研 LSM 引擎：WAL、跳表、SSTable、布隆、MANIFEST、压实、块缓存、HNSW
internal/engine/          存储层：文档记录、字段二级索引、向量集合、API Key 鉴权
internal/shard/           分片层：按 (名字,id) 哈希路由、跨片归并与检索扇出
internal/api2/            /v2 HTTP 契约、指标与处理器（依赖 Store 接口，单库/分片共用）
internal/cluster/         自动选主：任期 + 投票 + 心跳 + 写栅栏（不含日志复制）
tools/e2e/main.go         整体联调测试（含重启与并发校验）
tools/loadgen/main.go     写 + 检索压测客户端
web/                      管理台静态产物（原生零依赖）
edge/worker.js            Cloudflare Worker 薄代理（转发 /v2）
internal/sqlcore/         SQL 层：词法/语法/执行器，直接跑在引擎/分片之上
scripts/sqlcheck/         自家 SQL 通道验收脚本（httpcheck.py，标准库实现）
tools/legacyfixture/      造一个更名前的库目录，用来验 `-migrate`
```

## 依赖与「不是什么」

`go.mod` 里没有任何 `require`：整个仓库只用 Go 标准库。**没有嵌入 SQLite，也没有嵌入 PostgreSQL / MySQL**
——`internal/sqlcore` 的 SQL 层（词法、语法树、执行器）是手写的，数据全部落在自研的 LSM 引擎上。
连接方式只有一种（自研 LIDBP，协议版本 2），客户端自己实现——从引擎到执行器到协议全在自己这套里，
不包别人的数据库，也不假装兼容别人的协议（PG 网关在 0.29.0 已删除，理由见 ADR-062）。

第一版那套 `modernc.org/sqlite` 包装（`/v1` 接口、行级 CDC、备份）已在 0.10.0 里删除：
它只是对照用的旧实现，留着会让人误以为这个项目在包别人的数据库。

## 其它文档

| 文件 | 内容 |
|---|---|
| `USAGE.md` | 安装、启动、HTTP 接口、SQL 用法（面向使用者） |
| [`docs/SQL-SUPPORT.md`](docs/SQL-SUPPORT.md) | **SQL 支持矩阵**：逐条写清能跑 / 不能跑、报什么错、以及 KV 与 SQL 的边界 |
| `docs/PLAN.md` / `docs/DATABASE-DEV.md` | 目标与取舍、完整开发过程（需求演变、磁盘格式、踩过的坑） |
| `docs/PROTOCOL.md` | LIDBP/1 线协议规范；`docs/PROTOCOL-BENCH.md` 是与 PG 线协议的实测对照 |
| `docs/COMPARISON.md` | 与成熟数据库的逐项对照，含「明确未达项与原因」 |
| `docs/DECISIONS.md` | 决策记录：许可、发布、隔离级别、覆盖路径等取舍的理由与代价 |
| `docs/SCENARIOS.md` | 场景适配边界：适配什么、为什么做、为什么不做什么、判断依据与准入清单 |
| `docs/ENGINE.md` / `docs/STORE-DESIGN.md` / `docs/DESIGN-RAG.md` | 存储引擎、LSM 与向量检索的设计 |

## 许可

Apache License 2.0（见 `LICENSE`）。选它而不是 MIT 的原因很具体：这是要被别人嵌进自己服务里的存储层，
Apache-2.0 里带**显式专利授权**与商标条款，MIT 只有一句免责——被大公司法务审的时候差别很大。
代价是义务也更多（保留 NOTICE、标注修改），如果你只是想随便抄一段代码，MIT 会更省事，那就自己换掉 `LICENSE`。

## 开发规则

- 不谎报、不猜测：不确定的技术点先查证官方文档 / 源码，再写码。
- 最小代码量，不写用不上的代码；表名与集合名走白名单校验，输入在边界处校验。
- 前端按菜单分类分页，少卡片多留白，原生零依赖。
- 数据正确性优先于吞吐：默认 `fsync` 落盘；`LIDB_FSYNC=0` 时写入返回只代表「已进 WAL」，要落盘得靠 `WaitIdle()`。
- `Put` 会拷贝值：调用方可以放心复用写入缓冲区；内存表不再持有外部内存。
