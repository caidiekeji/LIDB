# 数据库开发与实现

记录 LIDB 从「包一层 SQLite」走到「自己写存储引擎 + 向量索引」的完整过程：需求怎么变的、做了哪些取舍、格式怎么定的、踩了哪些坑、现在的真实水平在哪。

## 一、需求是怎么变过来的

第一版做的是一个轻量库：`modernc.org/sqlite` + 记录表 + 向量表（暴力检索）+ CDC + 备份 + API Key + MCP 服务端 + 管理台。功能齐，但本质是 SQLite 外壳。

随后需求被明确成三句话：

1. 面向 AI 的数据库，RAG 是其中一个需求，不是全部；
2. 同时要能撑普通 Web 应用的读写；
3. 要支持高并发，可以参考开源项目，但必须自己写引擎，不能继续包 SQLite。

第 2 条决定了不能只做向量库（Qdrant/Milvus 那类只管向量 + payload），必须有通用 KV/文档读写；第 3 条决定了写路径要顺序写、读路径不能靠全局锁；"自研"决定了 SQLite、Pebble、Badger 都只能当参照，不能当依赖。

于是定为：**LSM 存储引擎 + 自研 HNSW 向量索引 + JSON HTTP 接口**，纯 Go 标准库，零第三方依赖。

## 二、选型：为什么是 LSM

调研过的路线与结论：

| 路线 | 结论 |
|---|---|
| 继续 SQLite | 直接否掉，不满足"自研"；且单写者 + 页锁，高并发写不划算 |
| 接 pgvector | 关系 + 向量都能用，但它是 PG 的扩展，不是我们的引擎；千万级 HNSW 强依赖内存，冷缓存 QPS 掉得厉害 |
| Qdrant（Rust） | 工程上很值得学：单二进制、可分片复制、过滤强；但它是向量库，通用文档读写弱 |
| Milvus（Go+C++） | 解耦架构（etcd + 消息队列 + 对象存储），运维重量远超本项目规模 |
| Weaviate | 内置混合检索，同样偏向量优先 |
| LevelDB/RocksDB/Pebble | 同源的 LSM 设计，作为结构与工程细节的参照，不引依赖 |
| Badger | key/value 分离（value log），写放大低但空间回收复杂，本版未采用 |

结论：写多读多、以追加为主、需要范围扫描 → LSM 的形状最匹配。B 树那套页分裂与缓冲池调优，在这个场景里不是第一诉求。

## 三、工程结构

```
edge-db/                     Go module: LIDB
├── internal/arc/            自研 LSM 引擎 + HNSW（零第三方依赖）
│   ├── key.go               internalKey 与排序规则
│   ├── memtable.go          跳表
│   ├── wal.go               预写日志与截断回放
│   ├── sstable.go           数据块/索引块/布隆块/页脚 + 读写
│   ├── bloom.go             布隆过滤器
│   ├── manifest.go          MANIFEST 原子持久化
│   ├── db.go                Open/Put/Delete/WriteBatch/Get/flush/compact
│   ├── scan.go              快照与范围扫描
│   └── hnsw.go              HNSW 建图/检索/墓碑重建/落盘
├── internal/engine/         存储层：文档记录 + 向量集合 + API Key
├── internal/api2/           v2 JSON HTTP 接口
├── cmd/lidb/                新服务入口（自研引擎）
├── internal/sqlcore/        SQL 层（词法/语法/执行器）
├── internal/api2/sql.go    自家 SQL 通道：POST /v2/sql（0.11.0 起不再实现 PG/MySQL 线协议）
├── cmd/replica/             只读副本
└── ENGINE.md                引擎设计说明
```

规模：`internal/arc` 约 2100 行（含测试）、`internal/engine` 约 700 行、`internal/api2` 约 300 行。

## 四、存储引擎实现

### 4.1 键与 MVCC

内部键是 `(user string, ts uint64)`，排序规则：user 升序，同 user 下 ts 降序（新版本在前）。

每次提交分配单调递增 `ts`（`manifest.LastTs + 1`）。同一 key 的多个版本共存，读时给定快照 `ts`，取第一个 `ts <= snapshot` 的版本——这就是读视图：读不阻塞写，写不阻塞读。删除是写墓碑（`flag=0`），压实时才真正丢弃旧版本。

### 4.2 WAL

格式 `[crc32(4)][len(4)][payload]`，payload 为 `uvarint ts | uvarint 操作数 | (keyLen|key|flag|[valLen|val])*`。

回放时逐条校验长度与 CRC，遇到越界或校验失败立即截断到最后一条完整记录——崩溃只会丢掉尾部未落盘的那一截，不会把半条日志当成数据。

### 4.3 跳表 memtable

`skipMaxHeight=12`、`skipP=0.25`，`RWMutex` 保护。`get(user, ts)` 找第一个 `>= (user, ts)` 的节点，也就是该快照下最新的可见版本。`walk` 给刷盘和扫描用。

### 4.4 SSTable

```
[data block][crc] ... [index block][crc] [bloom block][crc] [footer 48B]

data block 条目: keyLen|key|ts|flag(0=del,1=put)|[valLen|val]
index 条目:     keyLen|lastKey|ts|off|size
footer:         magic "ARCSST01" + indexOff/indexLen/bloomOff/bloomLen/count
```

- 数据块 4KB，写满即刷，每块带 CRC；
- 索引块记录每块的"块末键 + 偏移 + 长度"，点查先二分索引再读一个块；
- 布隆块 10 bit/key、k=7，双 FNV-1a 哈希；**只误报不漏报**，误报最多多读一个块，漏报就会丢数据（这里踩过坑，见 6.1）；
- 页脚 48 字节固定长度，从文件尾部倒着读即可定位索引与布隆。

### 4.5 MANIFEST 与文件号

`MANIFEST` 是 JSON：`{Format, NextFile, LastTs, Levels[][]{Num,Size,Smallest,Largest}}`，写 `.tmp` → `fsync` → `rename`。

不变量：**MANIFEST 是唯一真相**。`Open` 只认登记过的 SST 文件，未登记的一律删除（崩溃残留、压实中间产物）；文件号只增不减，取 `max(manifest.NextFile, 磁盘最大号+1)`。

### 4.6 刷盘与压实时序

刷盘（`flush`）：

1. 在 `writeMu` 下原子切换 `mem → imm` 并轮换 WAL；
2. 把 `imm` 写成 L0 SSTable（fsync）；
3. 前插到 `levels[0]`，同步更新 `man.Levels[0]`；
4. 持久化 MANIFEST；
5. 最后才删除旧 WAL。

顺序是「SST 落盘 → MANIFEST 落盘 → 删 WAL」，任一步崩溃都不会丢已提交数据，最坏是重复回放，同 `ts` 幂等。

压实（`compact`）：L0 文件数 ≥ `L0Trigger`，或 L1+ 层字节数超阈值，就把整层与下一层有区间重叠的文件合并，排序去重后按层容量切分输出到下一层，最后原子替换 `levels` 与 `man.Levels` 并删除旧文件。

### 4.7 读写路径

读：`memtable → immutable → L0（逐个文件）→ L1+（先用 smallest/largest 过滤区间）`，命中即返回。

写：`writeMu` 内分配 `ts` → 追加 WAL → 插跳表 → 更新 `LastTs`；超过 `MemtableSize` 触发刷盘与压实。

### 4.8 并发模型

| 锁 | 保护对象 | 持有时长 |
|---|---|---|
| `writeMu` | ts 分配 + WAL 追加，保证提交顺序 | 一次提交 |
| `flushMu` | 同时只允许一个刷盘 | 一次刷盘 |
| `compactMu` | 同时只允许一个压实 | 一次压实 |
| `mu` (RWMutex) | `mem/imm/levels/man` 元数据 | 极短，仅切片交换 |

读者在 `mu` 读锁内对层文件 `acquire` 引用计数，读完 `release`；压实删文件只做 `unlink`，句柄要等最后一个引用释放才关闭。这样读者永远不会读到已关闭的 fd。

## 五、向量索引 HNSW

结构与 Malkov & Yashunin 论文一致：

- 第 0 层邻居上限 `m0=2M`，上层 `M`；层级按 `P(l)=exp(-l/mL)` 随机，`mL=1/ln(M)`；
- 入图：从最高层贪心下降，每层用 `efConstruction` 束搜索取候选，再用启发式选邻——候选 `c` 只有在「已选邻居里不存在比 `c` 更靠近查询点」的邻居时才保留，避免同方向堆冗余边；反向连边，邻居超限时用同一套启发式裁剪；
- 检索：上层贪心下降，第 0 层束搜索 `efSearch`，返回距离升序 top-k；
- 删除：没有原生删除，用墓碑标记，检索跳过；墓碑超过三分之一触发重建；
- 重建保 id：只重建邻接，节点 id 不变，向量表可以稳定引用 row id；
- 持久化：`SaveTo`/`LoadFrom` 单文件二进制（magic + 维度 + 参数 + 连续向量区 + 每节点分层邻接），写 tmp 再 rename。

## 六、开发中真实踩到的坑

### 6.1 布隆过滤器位数不一致 → 刷盘后全部读不到

现象：纯内存 + WAL 的用例全过；一旦刷盘或压实，`Get` 返回 `arc: key not found`，600 条数据里 578 条读不出来。

定位：单独给 SSTable 写测试，`count=200` 正确、`iterate` 能遍历 200 条，但 `bloom.mayContain("k100")=false`——索引没坏，是布隆在撒谎。

根因：建表时位数是 `n*10+64`，查询时取模基数是 `len(bits)*64`（向上取整到 64 位字），两者不等，同一个 key 哈希到不同位置，查询必然落空。布隆的"漏报"直接让 `get` 短路成 not found。

修复：建表时就把位数对齐到 64 的整数倍，让建表和查询共用同一基数。

### 6.2 测试自己的判定写错了

现象：`doc:0004` 报 not found，但它既没被删除、也不是奇数。

定位：删除集合是 `i%3==1`，判定却写成 `i%3==1 && i%2==1`，把 `4` 这类"偶数的删除键"漏判成"应该存在且是 updated"。

修复：先判定删除集合，再判 even/odd。教训是：断言要按数据生成规则写，不能按直觉写。

### 6.3 压实后读者读到已关闭的文件

现象：`-race` 不报，但高压下有 `file already closed`。

根因：压实删除旧文件时直接 `close()`，而读线程可能已经拿到该 reader 指针正在 `pread`。

修复：`sstReader` 加引用计数，读者在 `mu` 读锁内 `acquire`，读完 `release`；压实只 `unlink`，最后一个引用释放才 `Close`。

### 6.4 回放 WAL 后没落盘就删 WAL → 第二次重启丢数据

现象：重启一次数据正常，重启第二次数据消失；bootstrap key 甚至被重新签发。

根因：`Open` 回放完 WAL 就把旧 WAL 文件删了，此时数据只在内存表里，没写 SST。进程再退出一次，那批数据就彻底没了。

修复：`Open` 回放后先强制刷盘（`flush(true)`，忽略内存表阈值）→ 持久化 MANIFEST → 再删除旧 WAL。同时补 `TestRecoverySurvivesSecondRestart`：连开三次库，第二轮和第三轮都必须读到第一轮写入的数据。

### 6.5 召回率基准用错了度量

现象：cosine 集合的 recall@10 只有 6/10。

定位：引擎内部把向量归一化后按 L2 排序（等价 cosine 排序），而测试的暴力基准用的是**未归一化的点积**——模长不等时点积排序 ≠ cosine 排序，是基准错了，不是索引错了。

修复：基准改成真正的余弦相似度，recall 回到 10/10。教训：验证"近似算法"时，基准本身必须先正确。

## 七、存储层（internal/engine）

键空间：

```
d|<table>|<id>          文档记录，值为 JSON
v|<collection>|<id>     向量记录，值为 dim|float32*dim|metadata
#collections|<name>     集合元数据 {dim, metric}
#auth|<sha256>          API Key 摘要 {name, scope}
```

设计原则：**记录是真相，索引是可重建的派生结构**。

- 写向量：先写记录（进 WAL），再更新 HNSW；失败时索引落后于记录，重启会补上；
- 删向量：记录写墓碑 + 图节点打墓碑；
- 改向量：HNSW 不能原地改，旧节点打墓碑再插新节点，id 映射更新；
- 索引落盘：集合关闭或进程退出时写 `idx/<name>.hnsw` + `.ids`（节点号→记录 id）+ `.meta`（含版本号）；
- 重启：先按 `#collections|` 恢复集合，再扫记录；索引文件的 `Ts` 等于当前 `LastTs` 且 `.ids` 长度匹配就复用，否则全量重建；
- 一致性兜底：检索命中后要回读记录，记录不存在就跳过（覆盖并发删除与索引滞后的情况）。

`metric` 支持 `l2` 与 `cosine`；cosine 在写入和查询两侧都做归一化，内部统一按 L2 计算。

## 八、HTTP 接口 v2

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/v2/health` | 健康检查，返回当前 `ts` |
| GET | `/v2/stats` | 引擎统计 + 集合 + 请求计数 |
| GET | `/v2/metrics` | Prometheus 文本格式 |
| PUT | `/v2/tables/{table}/records/{id}` | 写文档（body 为任意 JSON） |
| GET | `/v2/tables/{table}/records/{id}` | 读文档 |
| DELETE | `/v2/tables/{table}/records/{id}` | 删文档 |
| GET | `/v2/tables/{table}/records?prefix=&limit=` | 按 id 前缀分页 |
| POST | `/v2/collections` | 建集合 `{name,dim,metric}` |
| GET | `/v2/collections` | 列集合 |
| PUT | `/v2/collections/{name}/vectors/{id}` | 写向量 `{vector,metadata}` |
| DELETE | `/v2/collections/{name}/vectors/{id}` | 删向量 |
| POST | `/v2/collections/{name}/search` | 检索 `{vector,k,ef}` |
| POST | `/v2/keys` | 签发 Key（admin 作用域） |

- 鉴权：`Authorization: Bearer <key>`，库内只存 SHA-256 摘要；作用域 `read < write < admin`，按方法校验；首次启动自动签发一把 admin Key 并打印一次；
- 错误结构：`{"error":{"code","message"}}`，`invalid_argument` 400、`not_found` 404、`conflict` 409、`unauthorized` 401、`forbidden` 403；
- 路由用 Go 1.22 的 `METHOD /path/{param}` 模式，不需要手写前缀解析。

## 九、实测数据

环境：2 核 / 3.9G 内存，Go 1.26，Linux；`SyncWrites=false`（不逐次 fsync）。

引擎层（`go test -bench`，并发）：

| 场景 | 结果 |
|---|---|
| `Put` 并发写 | ~4.9 µs/op，约 20 万次/秒 |
| `Get` 内存命中 | ~0.51 µs/op，约 200 万次/秒 |
| `Get` 冷读（近千个 L0 文件，最坏情形） | ~22 µs/op |

HTTP 层（3000 条 × 64 维向量，k=10，cosine）：

| 场景 | 结果 |
|---|---|
| 向量写入（8 并发） | 约 1050 条/秒 |
| 检索（单并发） | 约 2500 QPS，p50 377 µs，p99 990 µs |
| 检索（32 并发） | 约 5000 QPS，p50 5.1 ms，p99 27.6 ms |

单并发 p50 377 µs 说明服务端单次检索就是这个量级：HNSW 束搜索 + 回读记录 + 元数据。32 并发下 QPS 只翻一倍，是 2 核 CPU 打满的结果，不是锁竞争——这一点压测里已经确认（加并发后 p50 按核数线性膨胀）。

HNSW 质量：2000 条 32 维、`M=16`、`efConstruction=200`、`efSearch=64`，`recall@10 = 1.0000`（对比暴力检索）。

## 十、已知缺陷与下一步

按优先级：

1. **压实是整层合并 + 全量物化**，O(层大小) 内存与时间；上千万键会明显拖慢，需要改迭代器 k 路归并 + 按 key 区间分段压实。
2. **没有块缓存、没有压缩**，冷读每次 `pread` 数据块；加上 LRU 块缓存与 snappy/zstd 块压缩，冷读能降一个数量级。
3. **没有迭代器接口**，`Scan` 是全量物化，大范围扫描吃内存。
4. **没有 WAL 组提交**，`SyncWrites=true` 时每次提交一次 fsync，高并发小写入吞吐受限。
5. **单进程单机**，没有分片、副本、一致性协议；旧的 replica 方案仍绑在 SQLite 版上。
6. **二级索引缺失**，文档只能按主键与 id 前缀查；Web 应用要按字段过滤时还得自己扫。
7. **向量索引的重建成本**：非正常退出后会全量重建（记录是真相的代价），需要加"增量补索引"（记录里带上图节点号与索引版本）。
8. **旧控制台未迁移**：`web/` 仍调 `/v1`（SQLite 版），需要按 v2 接口重写。

## 十一、复现与操作

```bash
# 编译与测试
go build ./...
go test ./internal/arc/ ./internal/engine/ -race

# 启动（首次会打印一把 admin Key）
go run ./cmd/lidb -addr :8080 -dir data/lidb

# 建集合
curl -XPOST localhost:8080/v2/collections -H "Authorization: Bearer $KEY" \
  -d '{"name":"chunks","dim":768,"metric":"cosine"}'

# 写向量
curl -XPUT localhost:8080/v2/collections/chunks/vectors/c1 -H "Authorization: Bearer $KEY" \
  -d '{"vector":[0.1,0.2],"metadata":{"source":"a.md","chunk":3}}'

# 检索
curl -XPOST localhost:8080/v2/collections/chunks/search -H "Authorization: Bearer $KEY" \
  -d '{"vector":[0.1,0.2],"k":5}'

# 文档读写
curl -XPUT localhost:8080/v2/tables/docs/records/d1 -H "Authorization: Bearer $KEY" \
  -d '{"title":"hello"}'
curl localhost:8080/v2/tables/docs/records/d1 -H "Authorization: Bearer $KEY"
```

基准：

```bash
go test ./internal/arc/ -run XXX -bench . -benchtime=1s
```

## 十二、第二轮优化：读路径与压实（本次迭代）

第一版能跑，但读路径和压实都停在"能用"的水平：冷读每次 `pread` 一个块，范围扫描要把所有条目物化到切片，压实是整层合并且全量排序。这一轮把这三处都换成流式实现，并补上了缓存与指标。

### 12.1 块缓存

新增 `cache.go`：`(文件号, 块偏移)` → 4KB 块的 LRU，默认上限 64MB，可按 `BlockCacheSize` 配置（负数关闭）。键用结构体而不是拼接字符串，避免高频读路径上额外分配。压实删文件时调用 `cache.drop(num)`，防止陈旧块长时间占内存。

实测（20000 条 64 维向量，约 5.4MB 数据）：命中 16601 次、未命中 516 次，缓存占用 2.2MB。

### 12.2 迭代器与归并

新增 `iterator.go`：

- `memIter`：把跳表快照成切片，单表受 `MemtableSize` 限制（默认 4MB），成本有界；
- `sstIter`：逐块顺序解码，同一时刻只持有一个块，并支持 `seek`（先用索引块二分定位块，再在块内找第一个 ≥ 目标键）；
- `mergeIter`：k 路归并，最小堆里存迭代器下标，`dedupe` 控制"相同内部键只保留一份"。

`Scan` 从"汇总全部条目 → 排序 → 取版本"改成流式归并：遇到 `user >= end` 直接 break，`ts > 快照` 跳过，每个 user 只取首个可见版本。

`compact` 从"整层收集 + `sort.Slice` + 重写"改成"多个 `sstIter` → `mergeIter` → 按目标大小切分输出"，内存只跟"读块 + 输出块"有关，不再跟层大小有关。

### 12.3 压实粒度

原来 L1+ 是整层下沉，2 万键的库一次压实要重写整层。改成：

- L0 满（`L0Trigger`）→ 整层下沉，因为 L0 文件之间键区间互相重叠，不整层处理会破坏下一层的非重叠不变量；
- L1+ 超容量 → **每次只搬一个文件**，加上下一层与之区间重叠的文件做归并，输出按 `LevelSize[lvl]/4`（下限 64KB）切分。

新增 `TestIncrementalCompactionInvariants`：3000 键 + 周期删除，压实 294 次后检查 L1/L2/L3 文件两两不重叠，且每个未删除键都能读到。

### 12.4 这一轮踩的坑

**坑一：新写的 `memIter` 初始下标是 -1，`valid()` 却要求 `i >= 0`。**

现象：全部刷盘/恢复类测试同时失败，`Stats().SSTFiles` 为 0——刷盘写出了 0 个文件，数据在 `imm` 被清空时直接消失。

根因：`writeOutput` 开头调 `it.valid()`，返回 false，循环一次都不进，于是"刷盘成功但没写任何文件"。

修复：迭代器构造后下标从 0 开始，`next()` 才自增。这个 bug 又一次说明：**写路径的"零输出"必须当成错误处理**，而不是正常返回。

**坑二：点查在每个文件上做一次引用计数。**

`get` 原来对整个视图里每个 reader 做 `acquire/release`，2 万键、60 个文件时，每次点查几十个原子操作加两次切片分配。改成点查全程持 `mu` 读锁（锁只保护元数据），只有长事务式的范围扫描走 `view()` 的引用计数路径。点查从 528ns 降到 376ns，冷读（正常压实）从 5.2µs 降到 1.8µs。

**坑三：基准测试自己的键格式写错了。**

`BenchmarkScanRange` 用 `k%08d` 生成键，范围却写成 `k0010000`（7 位），扫出来 0 条。修基准时顺手发现，真正慢的原因是 `sstIter` 没有 `seek`，每次范围扫描都从每个文件的第一块开始解码——补上 `seek` 后，1000 个键的扫描从 5.98ms 降到 0.55ms。

### 12.5 优化前后对比

| 指标 | 优化前 | 优化后 |
|---|---|---|
| `Get` 冷读（近千个 L0 文件，最坏情形） | 20.4 µs/op | 8.4 µs/op |
| `Get` 冷读（正常压实，2 万键） | 5.2 µs/op | 1.8–2.3 µs/op |
| `Get` 内存命中（并发） | 528 ns/op | 376 ns/op |
| `Scan` 1000 键 | 5.98 ms | 0.55 ms |
| 压实内存占用 | 与整层大小成正比 | 与"一个读块 + 一个输出块"成正比 |
| 向量检索（HTTP，单并发） | 约 2500 QPS，p50 377 µs | 约 2850 QPS，p50 325 µs |
| 向量检索（HTTP，32 并发） | 约 5000 QPS | 约 5450 QPS |
| 向量写入（3000 条 × 64 维） | 约 1050 条/秒 | 约 1200 条/秒 |

指标现在都能从 `/v2/metrics` 拉到：`lidb_block_cache_hits_total`、`lidb_block_cache_misses_total`、`lidb_block_cache_bytes`、`lidb_compactions_total`、`lidb_compaction_millis_total`。

### 12.6 仍然没解决的问题

- 压实仍在写入线程里同步执行，没有后台线程与 IO 限速，大批量导入时会拖慢写入延迟；
- 没有块压缩，磁盘与 IO 量比 RocksDB/Pebble 高；
- 没有二级索引，按字段过滤仍要在应用层扫；
- 没有 WAL 组提交，`fsync` 模式下每次提交一次刷盘；
- 单机单进程，无分片与副本。

## 十三、第三轮：组提交与后台维护

前面两轮解决了"读得对、读得快"，但写路径还有两个结构性浪费：

1. 每次提交都在 `writeMu` 里直接 `fsync`，并发写者被串行地一次一次刷盘；
2. 刷盘与压实都在写入线程里同步执行，一次大压实会把写入延迟顶到几十毫秒。

### 13.1 WAL 组提交

WAL 的 `append` 改成只写字节并返回本条记录末尾的偏移，fsync 交给 `syncAt(target)`：

- `requestSync` 把请求入队，只有第一个请求会启动 `syncLoop`；
- `syncLoop` 一次取走整个队列，做一次 `f.Sync()`，把 `synced` 推到最后写入的偏移，再逐个唤醒；
- 等锁期间发现自己要的偏移已经被覆盖的请求直接返回，不再重复刷盘。

顺序安全性：`fsync` 覆盖调用时刻已写入的全部字节，所以把 `synced` 设成当时的 `off` 是安全的；
WAL 轮换时先 `Sync` 再 `Close`，此后到达的同步请求直接视为成功（数据此时已在 SST + MANIFEST 里）。

实测：8 写者、注入 200µs 模拟慢盘，400 次提交只触发 100 次 fsync（4 倍合并）。本机真实 fsync
约 2µs，批次窗口小，同步写基准接近 1:1；2 核、2 个并发写者时也只有约 1 倍。这是可解释的：
合批收益取决于"一次 fsync 期间能攒下多少请求"，与磁盘延迟和并发数正相关。

### 13.2 后台维护

写入路径不再直接刷盘/压实：

- 每次提交后检查内存表大小，超过阈值就 `kick()` 一个容量为 1 的信号；
- 后台 goroutine 收到信号后持 `bgMu` 依次执行 `flush` 与 `maybeCompact`，把活干到没有为止；
- 内存表涨到**两倍阈值**时，写线程同步刷一次做背压，避免后台跟不上导致内存失控；
- `WaitIdle()` 用于测试、检查点与关库前，等待后台排空并强制刷一次当前内存表；
- 关库时先 `close(stopCh)` 停后台、等 `bgWG`，再关 WAL 与 SST 句柄。

有个必须注意的语义变化：**写入返回不再意味着已经生成 SSTable**。数据在 WAL 里就是持久的，
但 `Stats().SSTFiles` 可能仍然是 0。测试里凡是要检查压实结果的地方都显式调用 `WaitIdle()`。

### 13.3 这一轮的坑

**坑一：组提交写了却测不出效果。**

第一版把 fsync 直接放在 `writeMu` 里，加了"合批队列"也一次都没合并——因为写者被 `writeMu`
串行，永远只有一个请求在队列里。把 fsync 挪到放开 `writeMu` 之后才真正生效。

**坑二：`WaitIdle` 不刷盘。**

`WaitIdle` 复用了 `flush(false)`，而 `flush` 有"内存表未达阈值就不刷"的判断，于是
`WaitIdle` 在数据量小时什么都不做，测试里 `SSTFiles` 一直是 0。检查点语义必须是"强制"的，
改成 `flush(true)`。

**坑三：异步化把测试的确定性打破了。**

原来很多测试默认"写完就有 SSTable"。异步之后这些断言随机失败。补 `WaitIdle()` 让测试显式等待，
同时把"写入返回 ≠ 已刷盘"写进文档，避免后来的人再次踩到。

### 13.4 当前状态

| 能力 | 状态 |
|---|---|
| WAL 追加 / 截断回放 / 崩溃恢复 | 完成 |
| 组提交（并发合并 fsync） | 完成，收益随并发与磁盘延迟增长 |
| 后台刷盘 + 后台压实 | 完成 |
| 写线程背压（两倍阈值同步刷盘） | 完成 |
| 块缓存 / 迭代器归并 / 单文件区间压实 | 完成 |
| 块压缩、二级索引、分片副本 | 未做 |

下一轮优先级：块压缩（降低磁盘与 IO）→ 二级索引（按字段过滤）→ 分片与只读副本。

## 十四、第四轮：收尾（MCP、控制台、整体联调）

这一轮不新增存储能力，目标是把「自研引擎」变成「能交付的东西」：上一轮还挂在旧 SQLite 后端的
MCP 服务端和控制台，以及一直没有的端到端测试。

### 14.1 MCP 服务端迁到新引擎

`cmd/mcp` 原来直接 `database/sql` 打开 SQLite，工具是 `query/execute/list_records/search_vectors/list_collections/changes`。
这些工具和新引擎的语义对不上：新引擎没有 SQL，也没有 CDC 日志。

重写后工具集按新语义设计，共 11 个：

| 类别 | 工具 |
|---|---|
| 观测 | `db_stats` |
| 文档 | `put_record`、`get_record`、`delete_record`、`list_records`、`query_records`（字段索引） |
| 向量 | `list_collections`、`create_collection`、`upsert_vector`、`search_vectors`、`delete_vector` |

协议部分保留原来的 stdio 逐行 JSON-RPC 框架：`initialize` / `notifications/*` / `ping` / `tools/list` / `tools/call`，
协议版本升到 `2025-06-18`，`tools/list` 里每个工具都带 `title`，写工具在标题里直接写「（会修改数据）」。

### 14.2 控制台按 /v2 重写

旧控制台六个菜单全部打 `/v1`，新服务上打开就是一片报错。重写按分类收成五个菜单：概览、文档、向量、密钥、接口。
设计令牌沿用 `web/assets/app.css` 的 `:root` / `[data-theme="dark"]`（`.jie/` 里登记的锚点没变），
列表用 `kv-row` 与分隔线而不是卡片堆叠，Key 存 `localStorage` 只放浏览器。

`LIDB` 增加了 `-web` 参数，把 `/v2/` 之外的所有路径交给 `http.FileServer`；目录不存在时只提供接口并打一行日志，
不会因为缺静态目录而起不来。静态响应带 `Cache-Control: no-store`——这是运维页，改动后不能拿到旧脚本。

同时删掉了检索路径上的逐请求日志：`log.Printf` 在 3000 QPS 下会把整个服务串行化，
耗时信息改由响应体 `took_ms` 与 `/v2/metrics` 的路由延迟指标暴露。

### 14.3 整体联调（tools/e2e）

写了 `tools/e2e/main.go`：真正拉起 `LIDB` 子进程（从 stderr 里抓 bootstrap key）、跑完 HTTP 全链路、
**优雅退出后用同一目录重启**、再校验数据与索引、最后跑并发读写与 MCP stdio。53 项检查。

第一次跑就抓到三个真问题，其中两个是接口语义错误：

**坑一：DELETE 不存在的对象返回 200。**

`DeleteVector` 直接 `Write` 墓碑，键不存在也照样返回成功；`DeleteRecord` 同样的毛病。
客户端把 id 拼错时会以为删掉了，这在同步链路里是隐形的数据漂移。改成先 `Get`，不存在就返回
`arc.ErrNotFound`，由 api 层映射成 404。**幂等性交给调用方决定，引擎不替客户把失败伪装成成功。**

**坑二：重复创建同名集合的语义没定清楚。**

`CreateCollection` 的实现是「同名同参数幂等返回、参数不同返回 409」——这是对的，但测试原来一律期望 409。
不是代码错，是**测试假设错**，按实现语义拆成两条断言：同参数 201、异参数 409。
这条记在这里，因为「幂等成功」和「冲突」混在一起判断，是接口设计里最容易含糊的地方。

**坑三：控制台列表的 ts 列全是空的。**

`ListRecords` 里 `Ts` 带 `omitempty` 且没有回填，前端直接渲染成空白格，看起来像渲染坏了。
这是展示层问题，改成没有 ts 时显示 `—`，不假装有值。

### 14.4 这一轮的验证结果

| 检查 | 结果 |
|---|---|
| `go build ./...` | 通过 |
| `go test ./internal/arc/ ./internal/engine/ ./internal/api2/ -race` | 通过（arc 58s） |
| `go run ./tools/e2e` | 53 项通过、0 失败 |
| 重启后数据 / 索引 / 向量 | 记录、字段索引、集合元数据、HNSW 检索全部完好 |
| 并发 200 写 × 800 读 | 无 5xx、无解析失败 |
| MCP stdio | 握手 + 4 次工具调用全部有响应 |
| 控制台五个页面 | 浏览器实测渲染正常，写文档 / 字段查询可用 |

### 14.5 没做的事（明确记录）

1. **通用块压缩（zstd/snappy）**：会把「零第三方依赖」这条约束打破，需要先拍板；现在只有块内键前缀压缩（84.9%）。
2. **分片与只读副本**：目标规模还没定。单机 2 核已经能跑 2800 QPS 单并发检索、5400 QPS@32 并发，
   在没确认「要横向扩展到多少」之前写分片等于写未来代码。`cmd/replica` 仍是旧 SQLite 版本的 CDC 副本器，不接新引擎。
3. **压实限速与优先级调度**：属于稳态运行的长尾问题，等有真实大批量导入的压测数据再做。

## 十五、第五轮：把「没做的」逐项做掉

上一轮末尾列了三个未做项和一个未同步项。这一轮逐条处置，处置结果与依据都写在这里。

### 15.1 通用块压缩：用标准库 flate，不破坏零依赖

原来的顾虑是「引 snappy/zstd 就破功」。其实标准库自带 `compress/flate`，所以约束不必让步——
真正被放弃的是「和 snappy 一样快」，而不是「零第三方依赖」。

格式：`[flag 1B][rawLen uvarint][payload]`，`flag=0` 原文、`flag=1` flate。整块（含键前缀压缩后的结果）
一起压，块头参与 CRC。三个细节是必须的：

1. **收益不到 10% 就存原文**：4KB 小块装随机内容时 flate 会略微变大，阈值让「压缩」不会变成「膨胀」；
2. **CRC 覆盖块头**：先校验再解压，被篡改的块不会喂给 flate；
3. **rawLen 有上限（64MB）**：损坏数据不会触发巨量分配。

实测：4000 条重复中文 JSON → 7.6%（含索引/布隆/页脚）；每块 500 字节且互不相同的随机值 → 100.1%（回落原文）。
`TestCompressionSurvivesReopen` 另外验证压缩 SST 重开后能原样读回。

### 15.2 压实优先级与限速

**优先级**：原来是从 L0 往上「第一个超限的层」就压。改成算每层的超限分数（`文件数/L0Trigger`、
`层字节/层阈值`），总挑分数最高的层。理由很直接：小层可能刚好超一点点，压完又超，反复压它，
而真正积压的大层一直等不到——这就是写放大失控的典型成因。

**选文件**：L1+ 原来固定挑第一个文件；改成挑与下一层重叠字节最少的文件（`leastOverlapFile`）。
重叠越少，这次压实要重写的下一层数据越少。

**限速**：`CompactBytesPerSec`（`-compact-mbps`）。按「已写字节 ÷ 速率」算出目标耗时，减去已花时间，
追不上才 sleep。写成纯函数 `paceDelay(total, rate, elapsed)`，测试用固定时延验证算术，不依赖真实时钟。
一轮压实结束后清零，避免空闲时间被攒成下一轮的带宽额度。

实测：664KB 压实输出、8MB/s 限速 → 理论 79ms、实测 75ms；同样数据不限速 74ms，限速 4MB/s 时 122ms。

### 15.3 分片（internal/shard）

形态定了：**单进程内按主键哈希分片到多个独立目录**，每片一个完整 `arc.DB` + HNSW。理由：
LSM 的三个上限（`writeMu` 串行提交、内存表 + HNSW 常驻、压实占磁盘）都能靠拆目录摊开，
而不需要引入复制协议。跨机副本另算。

路由用 FNV-1a（不用 `maphash`：它的种子随进程变化，重启后路由会漂移）。

硬约束四条，代码注释与测试都写了：
key 只落一片；列表/检索扇出全部且任一分片报错就整体报错；没有跨分片事务；集合定义不一致时直接报错。

同时把 `api2` 的依赖从 `*engine.Engine` 改成 `Store` 接口（消费方定义接口），
单库与分片共用一套路由与指标代码；分片实现额外提供 `ShardStats()`，`/v2/stats` 里多一个 `shards` 数组。

实测（2 核，2000 条 64 维，8 并发）：

| 配置 | 写 | 检索 |
|---|---|---|
| 1 分片 | 1227 条/秒 | 5165 QPS（p50 1.23ms） |
| 4 分片 | 2779 条/秒 | 2886 QPS（p50 2.51ms） |

写吞吐 ×2.3，检索反而 −44%。**这是真实的代价，不是测错**：检索本来就是并发读，扇出的 4 个分支在 2 核上
互相抢 CPU，还多了一次归并与 goroutine 同步。结论写进文档：核少、集合小用单库；核多或单集合 HNSW 吃满内存再上分片。

### 15.4 顺手抓到的两个真问题

**坑一：`DB.Put` 没有拷贝值，调用方复用缓冲区会污染已提交数据。**

`go test -race` 报的是一条真实的数据竞争：写者把 500 字节的复用缓冲区交给 `Put`，后台刷盘线程
在读同一片内存。也就是说，批量导入时复用 `[]byte` 的上层代码会悄悄写坏数据。
修法是在 `write()` 里对值做一次拷贝。代价是每次写多一次分配，换掉的是「调用方必须知道内部何时读完这片内存」
这种根本守不住的约定。这条也解释了为什么之前没暴露：所有测试都是 `[]byte("literal")`，天然不复用。

**坑二：`LIDB` 先打印「listening」再 `ListenAndServe`。**

端口被占用时会先喊「已在监听」，然后才报 bind 失败，日志会误导排查方向。
改成先 `net.Listen` 成功再打印，把监听地址换成实际绑定的 `ln.Addr()`。

### 15.5 这一轮的验证

| 检查 | 结果 |
|---|---|
| `go build ./...` | 通过 |
| `go test ./internal/{arc,engine,api2,shard} -race` | 通过（arc 约 60s） |
| `go run ./tools/e2e` | **79 项通过、0 失败**（本轮新增副本 9 项，见 §16） |
| 压缩率 / 回落 / 篡改检测 / 格式边界 | 单测覆盖 |
| 限速算术 + 端到端限速 + 相对比较 | 单测覆盖 |
| 分片路由稳定性、跨片归并、缺集合报错、重启保持路由 | 单测覆盖 |
| 控制台 | 分片模式下概览多出「分片」表，浏览器实测正常 |

### 15.6 仍未做的（诚实清单）

1. **跨机只读副本 / 复制协议**：单机分片已经能横向扩写吞吐，跨机要先定拓扑（谁选主、断网怎么办），
   不做等于不写猜测性的代码。
2. **分片再平衡**：N 写在配置里，改 N 需要重灌数据，没有迁移工具。
3. **范围删除与 TTL**：目前只有按 id 删除。
4. **压缩算法换自研 snappy 风格编码**：现在 flate 压缩率高但压实时 CPU 偏高。

## 十六、只读副本：把变更流当写请求重放

上一轮把副本列进「没做」，理由是「跨机复制要先定拓扑」。这一轮把它做出来了，但刻意只做到
**单主单副本、最终一致**：够用、可验证，且不需要选主与冲突合并这些没定下来的规则。

### 16.1 为什么重放而不是复制文件

复制 SST 文件看着省事，但副本的层结构、压实进度、HNSW 索引都得和主库逐字节对齐，否则副本自己一压实就崩。
所以走逻辑变更：上游 `/v2/changes` 给出「某 key 的最新版本」，副本调 `ApplyChange` 走引擎自己的写路径。
好处很直接：**副本不存在第二套索引逻辑**——记录、字段索引、HNSW 都是写路径顺带维护的，
副本读出来的东西和主库走的是同一份代码。

`#auth|` 与 `idx|` 被过滤掉：副本是只读节点，不该持有可写凭据；索引必须由写路径重建，复制索引键只会重复。

### 16.2 两个必踩的坑

**坑一：分页时做 ts 过滤会静默丢数据。**

第一版把 `since` 当全局水位，翻页时也按 `ts > since` 过滤。结果第一批只同步了 36/151 条：
`d-000` 的删除墓碑 ts=102（最后才发生），是第一页里 ts 最大的键，水位直接被抬到 102；
后面 60 多个 ts 在 1~100 的键全部被判定为「已同步」。**水位与游标是两件事，不能同时用于分页。**
改成：`after != ""` 时不做 ts 过滤（这一趟就是要把游标之后的键全发出去），只在每趟开始（`after == ""`）按 ts 过滤。

**坑二：用「应用条数」判断还有没有下一页。**

一批可能全是被过滤的内部键（`idx|` 成片出现），应用 0 条但后面明明还有数据。按应用条数判断会提前收工。
改成上游返回**过滤前的原始批大小** `raw_count` 与原始 `after`，副本按这个判断翻页。
这个问题只有「主库里有字段索引」时才会暴露——也就是真实场景，不是边角。

### 16.3 验证

`cmd/replica` 的测试直接起 `httptest` 主库，造 100 条记录（删 1 条）+ 50 条向量（删 1 条）+ 1 个集合，
用 `limit=37` 强制多批翻页，然后逐项对比：

| 检查 | 结果 |
|---|---|
| 记录条数、顺序、文档内容与主库一致 | 通过 |
| 字段索引在副本上重建（不是复制 idx 键） | 通过 |
| 集合维度、度量、向量数一致 | 通过 |
| 副本 HNSW 自查询 top1 命中（4 个样本） | 通过 |
| 再拉一次应用 0 条（游标正确推进） | 通过 |
| 主库新增 + 删除传播到副本 | 通过 |
| 关库重开后只同步增量（5 条，不是全量） | 通过 |
| 分片主库 `/v2/changes` 返回 501 | 通过 |

`tools/e2e` 里也加了这一段：用主库的 live 服务跑 `-once` 追平，再单独起一个服务指向副本目录，
用同一套 HTTP 接口校验记录、索引、集合与向量检索——79 项检查全绿。

### 16.4 边界（写进代码注释与文档，不靠记忆）

- 单主单副本、最终一致；没有多主合并、没有自动选主、没有断点续传之外的容错；
- 分片主库返回 501：分片之间没有全局有序的 ts，凑一个假顺序比不支持更危险；
- 副本不复制 API Key，读写权限要单独签发（通常只给 read）；
- 没有压缩传输：变更流是 base64 的原始字节，大 value 时带宽偏高（后续可加 gzip）。

## 十七、让它能装 Web 应用的数据：事务、CAS、TTL、排序与游标

上一轮回答「能不能装 Web 应用数据」时列了四个缺口。这一轮全部实现，设计写在 `STORE-DESIGN.md`，
这里记结论、踩到的坑和验证。

### 17.1 先立一个原语，不要四个补丁

四件事看着无关，其实同一个根因：**读和写不在一个临界区**。原来的写路径是「读旧值 → 算索引改动 → 提交」，
两个并发写同一 id 时都读到 V0，各自删 V0 的索引键，后提交的那次删不到前一次写的 V1 索引键——
索引里就留下指向旧值的键。这不是理论问题，是并发写同一记录时的确定性缺陷。

所以先在 `internal/arc` 加 `DB.Update(fn)`：持写锁执行 `fn`，读到的是「已提交最新状态 + 自己未提交的写」，
`fn` 返回 nil 才一次性提交（同一 ts、同一条 WAL 记录）。上限刻意压着：`Tx` 只给点查、不给 `Scan`，
因为 `fn` 期间持写锁，放个大范围扫描进来会挡住所有读；一批 ≤1000 个键。

有了它，批写、CAS、TTL 的「记录 + 元数据」一致性都变成同一条路径，不需要各写一套。

### 17.2 四项能力

- **批写** `POST /v2/tables/{t}/batch`：put/delete 混排 + `if` 前置条件 + `idem` 幂等键，全成或全败；
  分片模式下要求所有 id 同片，否则 400（跨片没有事务，拆单是更坏的选择）。
- **条件写**：`?if_ts=N` / `If-Match` / `If-None-Match: *`，GET 回 `X-Arc-Ts`，冲突 409 带 `actual_ts`。
- **TTL**：`x|<table>|<id>`（截止时间，读路径单点查）+ `e|<截止>|<table>|<id>`（时间有序的到期索引）；
  清理在 `Update` 内复核截止时间后才删，避免把刚续期的记录删掉。
- **排序索引 + 游标**：按表声明排序字段（≤4 个，默认不建，避免 32 倍写放大），
  键 `o|<table>|<field>|<enc>|<id>`，编码保证字节序即值序；`after=<id>` 游标，`next` 只在整页时给。

### 17.3 测试抓到的三个真 bug

1. **跨分片翻页提前收工**（`TestListPageAcrossShards` 拿到 21/40 条）。各分片都恰好返回 limit 条、
   又都没有下一页时，合并后总条数远超 limit，但 `More` 是按各片的标记「或」出来的 → 判定没有下一页。
   修法：`More` 必须在**截断之前**按总条数算。
2. **排序游标在错误的分片上解析**（`cursor record "p1" not found`）。游标记录只落在一个分片上，
   但扇出时每个分片都去查它，其余分片自然查不到。修法：先在全库解析出排序值，再让各片按同一个键定位
   （新增 `QueryOrderedKey`）。
3. **普通写污染变更流**。改造后每次记录写都会写一个 `x|` 墓碑（「清除 TTL」），副本测试立刻炸了：
   「重启后只同步 5 条」变成 30 条。修法：只在该记录原本有 TTL 时才写 `x|` 墓碑，并加测试钉住这条不变量。

三个都不是预判出来的，是被并发/分片/副本的测试逼出来的——这也是为什么「先写测试再声明完成」值得。

### 17.4 验证

| 检查 | 结果 |
|---|---|
| `go build ./... && go vet ./internal/... ./cmd/... ./tools/...` | 通过 |
| `go test ./internal/{arc,engine,api2,shard} ./cmd/replica -race` | 全通过（arc 约 60s） |
| `go run ./tools/e2e` | **93 项通过、0 失败**（新增 14 项：批写/CAS/翻页/排序/TTL） |
| 压测（2 核，2000 条 64 维，8 并发） | 写 1281 条/秒、检索 5756 QPS、p50 1.20ms（改造前 1227 / 5165） |

### 17.5 当时没做（已被第十八节补齐）

- **降序排序**：当时 `order=field:desc` 返回 400，因为 SST 块解码与归并都是前向的；
- **跨分片事务**：明确 400；
- **范围删除**：只有按 id 删除；
- **幂等键不过期**：`#idem|<token>` 是永久键。

## 十八、补齐四项：降序、范围删除、幂等键过期、跨分片批写

先纠正一件事：**MCP 不是这个数据库的功能**。之前把 `cmd/mcp`（11 个工具的 stdio 服务端）当产品能力来做，
是范围错误——MCP 只是我这边记录与更新文档的通道。这一轮先把 `cmd/mcp` 摘掉（备份在 `/tmp/lidb-mcp-removed/`，
仓库不是 git 仓库，只能靠备份回滚），e2e 里的 `-mcp` 与 `phaseMCP` 一并删除，README 的章节与目录树同步清理。

### 18.1 反向迭代器：降序不是加个参数

内部键顺序是「user 升序、ts 降序」，反向走一遍就是「user 降序、ts 升序」。这意味着**同一个 key 的多版本按 ts 升序到达**，
可见版本是「ts ≤ 快照的最大者」——也就是这组里**最后一个**满足条件的版本。前向迭代器遇到过期版本可以立刻跳过，
反向不行：得把它记住，等扫到更小的 ts 才知道它是不是可见版本。

所以 `internal/arc/riter.go` 定义了独立的 `riter` 接口（`valid/entry/prev/seekLast/seekEnd/err/close`），
`ScanBack` 用 `entry2` 按 user 分组、覆盖式挑选，组结束时才交给上层。三个实现：

- `memRiter`：内存表快照切片倒着走；
- `sstRiter`：把一个 4KB 块整块解码成 `[]iterEntry` 再块内倒走。不另写一套流式反向块解码——
  块只有 4KB，整块解码的代价远小于长期维护两套解码器；
- `mergeRiter`：最大堆归并。

`before` 是**开区间**上界；`prefixEnd` 在 arc 包里不存在，另写了 `prefixUpper`（全 0xff 时返回空串＝无上界）。

### 18.2 把降序推到 engine / shard / HTTP

- `engine.QueryOrderedDesc` / `QueryOrderedDescKey` / `ListPageDesc`，共用 `scanBackPage`（逆序扫键 → 读记录 → 过滤过期 → `More` 多扫一条确认）；
- 分片层用 `QueryOrderedDescKey`：反向游标记的是索引值，不能要求它落在持有记录的那个分片上；
- `mergeOrdered` 统一升/降序归并，desc 时按「排序值降序 + id 降序」比较；
- `GET .../records?order=<field>:asc|desc`，方向非法 400；`order=id` 且该表没声明同名字段时按主键排序（`id:asc` 走 `ListPage`，`id:desc` 走 `ListPageDesc`）。

### 18.3 范围删除

`engine.DeleteRange(table, idPrefix, limit)` **按原始键扫描**，不走 `ListPage`——`ListPage` 会过滤过期记录，
而范围删除恰恰要把过期未清理的也清掉，否则留下读不到又删不掉的垃圾。扫到之后在一个 `mutate` 里逐条 `Del`，
索引键由 `applyOp` 自动清理。

`DELETE /v2/tables/{t}/records?prefix=&limit=`；**空前缀必须显式 `all=1`，否则 400**（误删整表的代价太大，
不做「省略即全删」的推断）。分片模式各片各删、返回总数，`limit` 语义是「每片上限」。

### 18.4 幂等键过期

`#idem|<token>` 的值从纯 ts 改成 `<ts>|<expiry>`；`DefaultIdemTTL = 24h`，batch 的 `idem_ttl` 可指定（0<小时≤30 天，越界 400）。
`parseIdem` 兼容老格式（只有 ts 视为永不过期），升级不丢历史重试。

清理挂在 `SweepExpired` 上：按 `#idem|` 前缀**限量扫 256 个**，删除前在 `Update` 里复核「期限没变且确实过期」——
否则会把同一 token 刚重写的那条删掉。清理器的扫描不能无限制：一次清理把写路径拖住，比不清更糟。

### 18.5 跨分片原子批写

现在的准确说法是：**最终一致、不隔离**。做法是「协调记录 + 幂等重放」：

- `#tx|<id>` 存 `{id, table, token, groups:[{shard, ops}], created}`；
- 逐片调 `engines[i].Batch(table, ops, nil, txid#i, 30d)`，靠每片的幂等 token 保证重放不重复；
- 全部成功后写 `#txidem|<client token>` = `<ts>|<applied>|<expiry>`（24h），再删协调记录；
- `Shards.Open` 末尾 `recoverTx()` 扫 `#tx|` 把没提交完的补完。

为此把 `pick` 里的 FNV-1a 哈希抽成 `shardIndex(name, id)`，保证路由与分组用同一份实现（两份哈希迟早会漂）。

**带 `if` 前置条件的跨片批写直接 400**：原子不等于隔离，跨片条件无法在一次判定里成立，
假装支持就会给出「看条件成立、写完却被别人改掉」的假象。这条边界写进代码注释和接口文档，不靠记忆。

### 18.6 测试与验证

| 检查 | 结果 |
|---|---|
| `go test ./internal/{arc,engine,api2,shard} ./cmd/replica -race` | 全通过 |
| `go run ./tools/e2e` | **96 项通过、0 失败**（新增降序、主键降序、范围删除、分片跨片批写四组） |
| 新增单测 | `riter_test`（正向反转对照、游标拼回、`before` 开区间、快照隔离）、`TestOrderedDescIsReverseOfAsc`、`TestListPageDescAndCursor`、`TestDeleteRange`、`TestIdemKeyExpires`、`TestCrossShardBatch` |

本轮修掉的实现 bug（都属同一类：边界算错）：

1. `ListPageDesc` 初版在 `all` 未截断到 limit 时就返回 `More`，是上一轮跨片丢数据的同源错误；
2. `mergeOrdered` 的 desc 比较漏了 id 兜底，排序值相等时归并顺序不稳定；
3. `shard.Batch` 里「只有 if 条件、没有 op」的分片没被算进参与集合，条件被静默忽略。

### 18.7 仍然没做（这一节列的四项已在第十九节全部做完）

## 十九、把「仍然没做」的六项全部做完

上一节末尾列了六条没做的。这一轮全做了，顺序按风险决定：先做不改语义的（压缩、校验工具），
再做改并发语义的（屏障），再做改磁盘布局的（再平衡、段式索引），最后做要跨进程协作的（选主 + 合并）。

### 19.1 自研 LZ：把压实的 CPU 从 290µs 降到 5.7µs

原来 SST 块用标准库 `flate`。问题不在压缩率，在压实路径：压实要把每块解码再编码，4 KiB 块 flate 编一次约 290µs，
单核压实上限被它钉死。换成自研 LZ77（单遍哈希表，无熵编码），块头压缩标识加一个值 `2`，
**新写入一律 LZ，flate 只保留解码兼容**（老文件还能读）。

| 4 KiB 块 | 耗时 | 压缩后 |
|---|---|---|
| flate | ~290µs | 173 B |
| 自研 LZ | ~5.7µs | 284 B |

快约 50 倍、压缩率差一截，这是有意换的：这段 CPU 在压实里反复执行，多写 100 字节只发生一次。
整数压缩率仍靠键前缀压缩撑着（压测数据 12.1%）。

测试里除了 5 形状 + 300 例随机回环、9 类损坏输入拒绝、flag 断言，还加了一条**速度断言**：
LZ 必须比 flate 快，否则这次替换就没有意义。正确性测试对「慢」是无感的，这种替换必须把性能写成断言。

### 19.2 索引校验：以记录为唯一真值

`reindex` 是重建，缺的是「先看清楚差在哪再决定修不修」。`VerifyIndex(table, fix, maxIssues)` 双向比对
`idx|`（字段索引）、`o|`（排序索引）、`x|`/`e|`（TTL 两侧），差异分 8 类。默认最多收 200 条（上限 10000），
超限置 `truncated`，但**计数不受截断影响**（先数完再截列表）。`fix=1` 把所有差异合进**一次** `db.Update`。

接口 `POST /v2/tables/{t}/verify-index?fix=1&limit=`（admin），分片模式逐片校验求和，
带 fix 时持写屏障、只读持读屏障——修的过程中不该有并发写把差异重新造出来。

### 19.3 跨片批写的可见性屏障：一个 RWMutex 和两个死锁坑

上一节的准确说法是「原子但不隔离」。补法不是上全局提交点，而是一个屏障：读与单片写持 `RLock`，
跨片提交持 `Lock`，于是任一单个读操作要么看到全在、要么全不在。跨片提交本来就低频，短暂阻塞读可以接受。

坑有两个，都是 Go `RWMutex` 不允许递归读锁：

1. `pick()` 里也加了 `RLock`，写者排队时内层 `RLock` 直接死锁 → 去掉，注释写「调用方已持锁」；
2. `QueryOrdered` 取游标记录调 `s.GetRecord`，同样是嵌套 → 改用 `getRecordNoLock`。

测试 `TestCrossShardBatchVisibleAtomically`：8 个 id 跨 4 片、4 个 goroutine 反复 `ListPage`，
条数只能是 0 或 8。**做过反向验证**：临时去掉提交路径的 `Lock`，测试立刻失败（读到 2 条、6 条），
恢复后 `-count=3` 全过。并发测试不做反向验证，等于没测。

### 19.4 分片再平衡：`lidbctl reshard`

`Reshard(n)`：持写屏障 → 建 `.reshard-<ts>/` staging → 按新路由写原始键（每 1000 键一次 `WriteBatch`）→
**逐片逐类别核对「应写入数 == 实际键数」**（不一致 abort 并清理）→ 关旧引擎 → 旧目录改名 `.reshard-old-<ts>` →
staging 就位 → 写 `SHARDS` → 重开。

键分类：`d|`/`v|`/`idx|`/`o|`/`x|`/`e|` 按 `shardIndexFor` 重新路由；`#collections|`/`#sort|` 每片一份；
`#auth|`/`#idem|`/`#tx|`/`#txidem|` 只落 0 号。

`SHARDS` 清单成了 N 的唯一真相：`shard.Open` 有清单按清单（不符即报错并提示用 `lidbctl reshard`）、
有 `shard-XX` 无清单按目录数认领并补清单、根目录有 `MANIFEST` 当作旧单库布局（Count>1 报错提示迁移）。

**迁移后 ts 从 1 重新开始**，靠 ts 增量同步的副本必须全量重同步——这是它唯一真正危险的副作用，写进了文档注释。

踩过的坑：`shard.Open` 之前没对不存在的目录 `MkdirAll`，`SHARDS.tmp` 写入报 `no such file or directory`，
LIDB 直接起不来；e2e 里迁移后重启不会再打印 bootstrap key（Key 被搬走了），必须沿用迁移前那把。

### 19.5 段式向量索引：堆不随段数据增长

HNSW 全内存是硬上限（100 万 × 768 维 float32 ≈ 3 GB，还没算邻接表）。段式存储：段文件 `ARCVSG01` 定长布局
（64 B 头 + 向量区 + 每节点 2 B 元数据 + 每节点定长邻接 stride），只读 `syscall.Mmap`；
段不可改，删除用内存位图 + `.tomb` 追加；活跃段到 `SegSize`（默认 20000，`-vec-seg-size` 可调）封盘；
检索对每段各做一次束搜索再按距离归并。

`ids.json` 缺失或长度对不上时，**段和映射一起丢弃**，交给引擎按记录重建：映射是派生的，宁可重建，
不要「尽量复用」。这条是从 Windows 真机反查出来的：`sc stop` 是强杀，重启后 `ids.json` 落后于段内容，
早期实现只丢映射留着段，于是每强杀一次就多留一批没有任何 id 的段，段数单调增长、检索逐段变慢。
Linux 正常 `Close` 会写 `ids.json`，所以单测和 e2e 全绿也照样漏掉了它。

最有价值的测试不是功能测试，是内存断言：写 256000 B 段数据后堆增长必须小于向量体积一半（实测为负）。
没有这条，所谓「段式」可能只是换了个文件名。顺手修掉的真 bug：`-vec-seg-size` 只写进了引擎 Options，
而集合是按 API 传入的 `Options{}` 建的，于是这个 flag 对通过 HTTP 建的集合完全无效 —— e2e 的
「向量索引已分段」检查（segments=0）把它抓了出来。现在阈值按「集合级 > 引擎级 > 20000」取。

### 19.6 自动选主 + 冲突合并：只做选主，不做日志复制

复制已经有一条独立的路（`/v2/changes` 拉、`/v2/merge` 推）。把复制塞进选主，就要连快照传输、追赶、
成员变更一起做完，那是另一个项目。所以 `internal/cluster` 只实现 Raft 的选举部分：
任期递增 + 每任期一票 + 过半数，`POST /v2/cluster/vote`、`POST /v2/cluster/heartbeat`、`GET /v2/cluster/status`，
用**独立的集群共享密钥**（`-cluster-token`）鉴权——业务 API Key 不该具备投票权。

写栅栏：所有写接口套 `fence`，非主返回 `409 not_leader` + `X-Arc-Leader`/`X-Arc-Term`。
旧主收到更高任期（投票或心跳）立刻退位，它的写随即被拒。

冲突合并 `MergeChange(key, val, del, ts, origin)` 是 LWW：ts 大者胜 → ts 相同比 origin → 全同则墓碑胜。
水位 `#merge|<key>` = `<ts>|<origin>|d|l`，由合并路径和集群模式下的本地写维护；本地写不记水位的话，
对端一条老变更就能覆盖它。只有 `d|` 与 `v|` 参与合并，索引/鉴权/幂等键一律拒绝。

必须讲清的边界：分区时可能双主（少数派一侧的主在收到更高任期前仍自认为是主），靠 LWW 收敛；
这不是线性一致，是「有共识的选主 + 最终一致的复制」。另外 ts 是各节点本地时钟，没有 HLC 校正。

测试：3 节点唯一主、主崩溃后新主任期递增、旧主收到更高任期退位、同任期改投被拒、低任期心跳被拒、
单节点不选举直接为主、配置校验；HTTP 层覆盖从节点 409 + `X-Arc-Leader`、主写 200、`/v2/merge` 落地可读、
更老变更被拒、索引键被拒、集群端点不接受数据面 key。e2e 起三个真进程：唯一主 → 从节点 409 →
主写读 → 杀主 → 重新选主（任期递增）→ 新主可写 → 旧主进程确已退出。

### 19.7 验证

| 检查 | 结果 |
|---|---|
| `go vet ./internal/... ./cmd/... ./tools/...` | 干净 |
| `go test ./internal/{arc,engine,api2,shard,cluster} ./cmd/replica -race` | 全通过 |
| `go run ./tools/e2e -lidb -replica -lidbctl` | **113 项通过、0 失败**（96 → 113：分片迁移、向量分段/跨段/压缩、索引校验、三节点选主与切换） |
| 内存断言 | 256000 B 段数据下 Go 堆增长为负 |

### 19.8 现在真正没做的

- **日志复制**：选主有了，复制仍是两条旁路，分区恢复只靠 LWW 收敛，没有「未提交日志回滚」；
- **租约读 / 线性一致读**：follower 的读不保证不落后；
- **成员变更**：`-peers` 是静态配置，加节点要重启；
- **全局提交点**：跨片事务仍是「逐片提交 + 幂等重放 + 可见性屏障」，不是两阶段提交；
- **时钟**：合并用的 ts 是本地时钟，没有 HLC；
- **墓碑空间自动回收**：向量段要靠 `compact` 显式清理，没有后台自动触发。
