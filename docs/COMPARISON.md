# 能力对标：LIDB 与 MySQL / PostgreSQL

> 2026-12-08 重写。上一版描述的是第一代「SQLite 包装」实现（`cmd/server` + `internal/store`），
> 那条线已经不在主线上；现在的 `cmd/lidb` + `internal/arc` 是自研 LSM 引擎，能力边界完全不同，
> 继续沿用旧表就是谎报。旧实现的代码还在仓库里作对照，但**不要拿旧表当现状**。

## 结论先行

**LIDB 不对标 MySQL / PostgreSQL 的服务端数据库能力。** 定位不同：

- MySQL / PostgreSQL 是通用关系数据库：SQL 优化器、存储过程、丰富索引、成熟的主从与高可用、行级权限。
- LIDB 是**单进程的 KV + 文档 + 向量库，外加一层自己的 SQL 子集**：自研 LSM 存储、二级索引、
  HNSW 向量检索、分片、只读副本与「选主 + LWW 合并」的集群模式。它面向 AI/RAG 与普通 Web 应用的中小规模数据。

下表逐项如实标注，不做「兼容 MySQL 协议」「替代 PG」之类的承诺（0.11.0 起连模拟都不做：
不再实现 PG/MySQL 线协议，`psql` / `mysql` 客户端连不上，这是有意为之）。

## 逐项对照

| 能力维度 | MySQL / PostgreSQL | LIDB 现状 | 判定 |
|---|---|---|---|
| 查询语言 | 完整 SQL：成本优化器、JOIN、子查询、窗口函数、CTE、存储过程 | **手写 SQL 子集**（`internal/sqlcore`）：DDL/INSERT/UPDATE/DELETE/ALTER TABLE、SELECT（WHERE/ORDER BY 含序号/LIMIT/OFFSET/DISTINCT/GROUP BY/HAVING/聚合/`COUNT(DISTINCT)`）、INNER/LEFT/RIGHT/FULL/CROSS JOIN（等值、谓词分阶段下推、索引驱动探测）、非关联与**关联**子查询、派生表、**CTE（`WITH`）**、**`UNION` / `UNION ALL`**、窗口函数（ROW_NUMBER/RANK/DENSE_RANK/聚合 + **LAG/LEAD** + **命名窗口** + **ROWS/RANGE 帧**）、`ANALYZE` + `EXPLAIN`，窗口帧含 `RANGE` 带偏移的值域帧，**`WITH RECURSIVE`**（迭代求值、`UNION` 去重可终止环）、**`WITH … INSERT/UPDATE/DELETE`**、`INSERT … SELECT`、`||` 连接符、外键 `DEFERRABLE INITIALLY DEFERRED`、`ON DELETE SET DEFAULT`；连接顺序由**基于代价的子集 DP** 选（`n ≤ 8`），含外连接时锁书写顺序。仍然没有：存储过程、触发器、视图、`SERIALIZABLE` 的 SSI、单分片内并行扫 | 部分达标（子集，明确报错而非静默错答） |
| 并发模型 | 多连接多会话，连接池，读写并行 | 单进程多 goroutine；MVCC 快照读不加读锁；每个分片一个写者，写入走组提交 | 部分达标。进程内并发够用，没有会话/连接概念 |
| 索引类型 | B+Tree / 哈希 / 全文 / GiST / GIN / BRIN / 空间 | 自建二级索引：字段等值、**复合（多列）等值**（落地为派生字段 + 单字段索引）、按表声明的排序索引、TTL 到期索引；无倒排、全文、空间、部分索引 | 部分达标 |
| 事务 | 多隔离级别、行级 MVCC、显式事务 | SQL 层有 BEGIN/COMMIT/ROLLBACK 与 **SAVEPOINT / RELEASE / ROLLBACK TO SAVEPOINT**；HTTP 通道带 `session` 字段时同一会话跨请求持有一个事务（空闲 2 分钟回收并回滚），不带 `session` 时发 BEGIN 明确报错；数据面有单批原子写（`batch` 全成或全败）、CAS、幂等 token、TTL；跨分片批写原子且有**单次读可见性屏障**；支持 `BEGIN ISOLATION LEVEL READ COMMITTED / REPEATABLE READ / SERIALIZABLE` 与 `SET TRANSACTION ISOLATION LEVEL`：后两者在 `BEGIN` 时定格提交序号，事务内所有读走该快照，写冲突由提交时的前置版本校验发现（性质等同 PG 的 REPEATABLE READ，**没有** SSI 谓词锁，写偏斜仍可能出现）；`READ UNCOMMITTED` 明确拒绝 | 部分达标 |
| 复制与高可用 | 原生主从/半同步/流复制、自动故障转移、读写分离 | `/v2/changes` 拉取 + `cmd/replica` 重放；`/v2/merge` 推送 + `(ts,origin)` LWW 合并；Raft 式**自动选主** + 写栅栏（非主返回 409）。**没有日志复制、没有未提交日志回滚、没有成员变更** | 部分达标：选主与收敛有，共识级复制没有 |
| 一致性 | 可串行化/可重复读等 | 单机单键强一致；副本最终一致；分区时可能双主，靠 LWW 收敛（不是线性一致） | 不达标（明确说明，不假装） |
| 向量检索 | 需扩展（pgvector 等） | 自研 HNSW（增量对齐、删除墓碑）+ 段式 mmap 存储（堆不随段数据增长）+ 分片扇出 top-k 归并 | 能力有限但可用：没有 IVF/PQ，也不承诺过滤后仍保证召回率 |
| 水平扩展 | 分片、集群、分布式事务 | 按 `(名字,id)` 哈希分片；`lidbctl reshard` 改 N 不重灌；向量检索扇出后归并；**没有分布式事务** | 部分达标 |
| 权限 | 角色、GRANT/REVOKE、行列级权限、账号体系 | 只有一套库级 API Key（`admin/write/read`，SQL 与数据面共用）+ 独立的集群共享密钥；无角色继承、无行列权限 | 部分达标 |
| 数据类型与约束 | 丰富类型、CHECK、外键级联、schema | `int/float/text/bool/json` + **定点 `decimal`（1e6 标度，运算精确）** + **`date`/`timestamp`（真校验、规范成 ISO）**；`NOT NULL` / `DEFAULT`（含 ALTER ADD COLUMN 回填）/ `UNIQUE`（含**唯一复合索引**，写入真判重）/ `CHECK` / **外键（列级与表级多列，`ON DELETE RESTRICT / CASCADE / SET NULL` 真传播）** 全部强制；`ALTER TABLE` 支持加列/删列/改列名/改表名（删主键列、删索引列等守卫明确拒绝）；无 `DEFERRABLE`、无 `ON DELETE SET DEFAULT` | 部分达标 |
| 备份/恢复 | 物理/逻辑备份、PITR | 目录级冷备；WAL + 压实保证崩溃一致性；**没有在线备份与 PITR** | 不达标 |
| 运维 | 监控视图、慢日志、在线 DDL | `/v2/stats`、`/v2/metrics`（Prometheus 文本）、`lidbctl verify`（索引校验）、`lidbctl tables` | 部分达标 |

## 明确未达项与原因

1. **SQL 层**：解析器与执行器都是手写的，本轮补上了**基于代价的连接顺序搜索**（`joinplan.go`：
   WHERE 拆合取项 → 按引用表算可达边 → `n ≤ 8` 子集 DP 选顺序 → 代价 = 行处理次数，选择率按两侧
   distinct 倒数估，无统计按 1000 行 / 10%）。计数走覆盖路径：`COUNT(*)` 按前缀数键（12 万行
   42–59 ms）、`COUNT(列)` / `COUNT(DISTINCT 列)` 在记录原始字节里精确取列（52 / 51 ms），分片间并行。
   仍然明确没有：**单分片内的并行扫**（分片之间是真并行，片内是一次顺序 LSM 扫）、**通用覆盖索引扫描**
   （`SELECT a,b` 仍要回表取整行，行存不是列存）、`SERIALIZABLE` 的 SSI 谓词锁。复杂报表仍应交给完整的
   SQL 数据库。
2. **共识级复制**：只实现了 Raft 的选举部分（任期 + 投票 + 心跳 + 写栅栏），日志复制仍是旁路拉/推。
   因此没有「未提交日志回滚」，分区恢复靠 LWW。要做真共识，得把复制、快照传输、成员变更一起做完。
3. **线性一致读**：follower 的读不保证不落后；要强一致请读主。
4. **多语句事务与隔离级别**：SQL 层带 `session` 时事务与保存点跨请求有效，但不带 `session` 就是一条语句
   一个自动事务；隔离级别已可选（`REPEATABLE READ` / `SERIALIZABLE` = 快照读 + 提交时写冲突检测），
   但没有 SSI 谓词锁，写偏斜仍可能出现；数据面的跨分片写靠「逐片提交 + 幂等重放 + 可见性屏障」，
   不是两阶段提交，两次独立读之间数据仍可被改；跨表提交中途失败会留下部分已提交的表。
5. **时钟**：合并用的 `ts` 是各节点本地时钟，没有 HLC / TrueTime 校正，时钟大幅漂移会偏向快时钟一侧。
6. **细粒度权限**：三个粗粒度作用域，不替代数据库账号体系。
7. **向量召回保证**：HNSW 是近似检索，`ef` 决定召回；段式存储让内存可控，但不改变「近似」这个前提。

## 适用与不适用

**适合**：单机或少量节点的 Web/AI 应用、RAG 的向量记忆与元数据过滤、工具型后台、
需要「一条命令起一个库、带 HTTP 接口和管理台」的场景、可以接受最终一致的中小规模多副本。

**不适合**：需要 SQL 与复杂报表、需要可串行化事务、需要跨库 JOIN、需要 PITR 与在线备份、
需要强一致多副本的核心交易库。

## 演进方向（非承诺）

- 日志复制（把复制并入选主，形成真正的共识组）、成员变更；
- 租约读 / 线性一致读；
- 在线备份与 PITR；
- 向量索引的后台自动压缩（现在靠显式 `compact`）。
