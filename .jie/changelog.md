2026-12-10 0.20.0 对抗性复审（对自己的产物再查一遍）修掉 4 项，每项都有「修复前实测 → 修复 → 反向验证」：
① P0 跨表事务绕过策略：`PolicyStore.BatchMulti` 直接透传底层 `Store.BatchMulti`，`Put`/`Batch` 走的行规则与列拒绝全被跳过。抽出唯一入口 `CheckWrite(table,id,doc)`（doc==nil 表示删除，先 `Get` 确认这行可见再判行策略），`Put`/`Batch`/`BatchMulti` 复用；`BatchMulti` 改「先判能力再校验」（原来把策略拒绝报成 `supported=false`+err，而 commit 先看 supported → 错误被吞、落回逐表兜底，校验等于没写）；`commit` 与 `BatchMulti` 两端都改错误优先
② 事务语义分裂：`guardSQL`/`guardDanger` 在 api2 层返回 403 时事务没标脏，实测「写 note 200 → 写被禁列 403 → COMMIT 200 且 note 落库」。新增 `Session.Abort()` + `App.abortSession`，两条 403 路径返回前把事务标脏；语义取「整笔回滚」（调用方只拿到 403，无法判断前面几条是否生效）
③ 分页只按条数：`Snapshot.Scan` 在库层就逐条复制 value，「拿到结果再截断」来不及。新增 `ScanBudget(start,end,limit,maxBytes)`（至少返回一条，否则调用方无法推进游标）、`listPageBudget` 条数与字节双约束、`ReindexTable` 2MB 预算
④ `arc.Options.WriteGuard` 是死代码：删除字段与 `internal/arc/guard_test.go`，测试迁到 `internal/engine/guard_test.go`（`TestWriteGuardCoversAllWritePaths`、`TestWriteGuardDoesNotBlockReplicaApply`）
2026-12-10 0.20.0 又一轮外部审计（1 P0 + 3 P1 + 2 P2）全部修完，6/6 带测试与反向验证：
① P0 回收丢掉「历史窗口边界那一版」：`writeOutputGC` 用「从最新往下数超过 Keep 就丢」，把 ts>=Cut 的新版本也计入配额，边界版本（最新一个 ts<Cut）被丢；而 `EarliestTs=Cut`、读路径只拦 ts<EarliestTs，于是 ts==EarliestTs 的读被放行却需要那个已丢的版本 → 返回 `arc: key not found`（**错答案而不是报错**）。实测 Window=200ms/Keep=3、ts=1 写 v1、ts=10/11/12 写 v2/v3/v4、EarliestTs=9，read at 9 返回 key not found（期望 v1）。修：配额只数 ts<Cut 的已保留版本（`oldSeen`），`quota=keep-1`（下限 1），边界版本必留；测试 `TestReclaimKeepsHistoryBoundaryVersion`
② P1 跨片事务 pending 期间 Reshard 数据错位：`txGroup.Shard` 存分片编号、`applyTxRecord` 直接 `engines[g.Shard].Batch`，改分片数后写到「读路径不会去查」的片，pending 清零、`/v2/ready` 转绿、`GetRecord` 查不到。修：`Shard` 只留兼容读（omitempty+注释），重放把全部 Ops 摊平按当前 `shardIndex` 重新分桶、排序后逐片写（幂等键带片序号）；`Reshard` 持屏障写锁后 `TxPending()>0` 直接 `ErrConflict` 拒绝；测试 `TestTxReplayFollowsCurrentRoutingAfterReshard`、`TestReshardRefusesWhileTxPending`
③ P1 主节点无多数派自检：`broadcastHeartbeat` 内部 `_ = ok` 从不统计，`IsLeader()` 只看 role，被隔离的主无限期自认主。修：`broadcastHeartbeat` 返回认可数（含自己），不足多数派超过 `LeaseTimeout`（默认 2×ElectionTimeout）就 `resignLocked`（任期不变、内存先下台、落盘失败也下台）；加 PreVote 两阶段选举（预投票不推进 term、不改状态、刻意不看 votedFor——按它拒绝会让主崩溃后残存两节点永远选不出主，实测 `TestLeaderFailoverAfterCrash` 超时）；`electionDeadline` 与 `lastHeartbeat` 分离（原来 `runElection` 一开头就写 lastHeartbeat，节点把自己算成刚收到心跳而拒绝别人预投票）；Status 暴露 `last_quorum`/`lease_lost`/`lease_error`；测试 `TestLeaderResignsWithoutQuorum`、`TestIsolatedNodeDoesNotInflateTerm`
④ P1 WAL 中段损坏被当尾部残写静默截断：`replayWAL` 遇坏记录就 break 后无条件 `Truncate(path,good)`，实测第 2 条翻 1 字节 → Open 成功、lastTs 3→1、两条已提交记录消失且无日志。修：新增 `ErrWALCorrupt` 与 `hasIntactRecordAfter`（逐字节滑动，要求长度合法+CRC+decodeBatch 成功；加密库先按 `encAAD` 解密再验，因为 CRC 覆盖密文），坏点之后仍有完整记录 → 拒绝启动并给出「人工截掉 [X,Y) 或从备份恢复」；仅尾部 CRC/decode 失败留日志（`var logf = log.Printf` 可被测试替换）后截断，short 静默；测试 `TestWALMidFileCorruptionRefusesStartup`、`TestWALTailChecksumFailureIsLogged`
⑤ P2 分片模式 `/v2/changes` 固定 501：根因是语义不成立（各片 ts 独立，全局 since 会把 ts 落后的分片整片滤掉），不是没实现。修：`Shards.Export(after,limit,cursors,round)` 每片按自己的游标导出、合并后按 Key 排序、`RawCount` 为截断前总数、`MaxTs` 返回 0；`after==""` 时快照各片 LastTs 作为本轮 round；HTTP 层 `cursors`/`round` 用 `i:ts` 形式，带非零 `since` 且无 cursors 直接 400（不静默给漏数据的流）；`cmd/replica` state 加 `cursors`/`round`，一轮扫完（raw_count<limit）才把游标推进到 round，中途只翻 key 游标；测试 `TestReplicaSyncsFromShardedUpstream`（60 条+limit 23 多批多轮收敛、增量再同步、cursors 已推进）、`TestShardedChangesRejectsGlobalSince`
⑥ P2 fsync 失败返回错误但数据已可见且继续可写：`syncAt` 失败只返回错误，数据已进内存表（对读可见），`bgErr` 没设、后续写照常收。修：置 `syncErr`/`syncFails`，返回 `ErrWALSyncFailed` 并在文案里写明「visible to readers but not confirmed durable」，`admitWriteLocked` 与 `Ready()` 检查它（`/v2/ready` 503），api2 映射 `503 wal_sync_failed`；不自动恢复（一次失败后果不确定，重启靠 WAL 回放决定真相）；指标 `lidb_wal_sync_fails_total`/`lidb_wal_error`，集群模式另加 `lidb_is_leader`/`lidb_term`/`lidb_lease_lost_total`/`lidb_last_quorum_unix`；测试 `TestWALSyncFailureMakesWritesAmbiguousThenReadOnly`（把「失败但可见」这个二义性用测试钉住，且断言清掉注入后仍拒写、重启后恢复）
2026-12-09 0.20.0 外部审查的 4 个 P0 + 1 个 P1 + 中低风险项全部落地，每条都带可复现测试：
① 选票落盘（`raft.state`，tmp→fsync→rename→fsync 目录；授票前必落盘、落盘失败不授票、自投也落盘；同时修掉两节点选举 livelock——jitter 每 tick 重抽等于取最小值）；
② WAL 半写截断到记录起点、短写按失败处理，MANIFEST rename 后 fsync 目录；
③ 刷盘失败不再假成功：imm 未刷完返回 503 背压（`write()` 与 `Update()` 两条入口都接）、`bgErr` 进只读 + 退避重试、`oldWal` 进 `retainWAL` 等 MANIFEST 成功才关、新增 `/v2/ready`；
④ 版本与墓碑回收（`-keep-versions 3`、`-history 24h`、消费者水位、最底层每分钟自回收、`EarliestTs` 持久化 + 400 `history_unavailable`）；
⑤ 跨分片批写强制 `idem` + 常驻补偿泵 + `pending` 挡读（14 个读路径 `awaitTx`）；
⑥ 跨表原子：同分片一次 `arc.Update` 真原子、跨分片明确拒绝，分片库拒绝 RR/串行化；
⑦ 中低风险：过期 Key 读路径不再写、写栅栏下沉到写事务临界区（副本重放走非栅栏路径）、`GetVersioned` 返回拷贝、索引/向量集合重建改流式（`debug.SetGCPercent(10)` 采样堆峰值证明：3000 行×8KB 表重建峰值 <12MB，把 `recs` 加回去即 32MB 失败）
2026-12-09 0.15.1 修「并发 UPDATE 丢更新」：写前置条件原先取「写前重读的最新版本」，把读值→写回之间别人提交的那次扣减覆盖掉了（50 并发 `UPDATE n=n-1`，成功 259 次、库里只减 72）。改为取「算值所依据的那一版」——扫描接口（`arc.KV`/`engine.Record`）把版本号带出来，`UPDATE`/`DELETE`/`ALTER`/外键级联统一用 `casTs` 做 CAS；同时 `WHERE id=? AND 其他条件` 能走主键点查，不再退化成全表扫
2026-12-09 0.15.0 账户与密码：`#usr|<name>` 存 PBKDF2-HMAC-SHA256(60000 轮, 16B 盐) 摘要，`POST /v2/auth/login` 换带过期时间与属主的会话 token（复用 #auth| 鉴权路径，Owner 用于改密时批量作废），新增 /v2/auth/{me,password,logout} 与 /v2/users 全套；离线恢复 `lidb -reset-admin` / `-passwd <user>` 不需要凭据；登录失败按「用户名+来源」指数退避；最后一个 admin 删不掉也降不了级；API Key 路径原样保留
2026-12-09 0.15.0 管理台 AuthBar 增加「账户登录/退出」：用户名密码换会话 token（POST /v2/auth/login），保留原 API Key 手填行与 #token-input/#token-save/#token-clear 三个 id 不动；右上角回显当前身份与剩余有效期；新增 /users 页（我的身份、自改密码、建号、重置密码、删除）。auth-bar 加 flex-wrap 应对元素变多
2026-12-09 0.14.1 重启后主动推进压实：`Open` 末尾补 `kick()`——此前只在启动时拉起 maintenance，而 `afterCommit` 只在 memtable 攒满 4MB 时才踢一次，所以「重启前已攒够 L0 文件、重启后写入量不足一个 memtable」时压实永不触发；实测 L0=9 时全表扫描 0.35s→7.8s、`SUM` 8.1s、`GROUP BY` 6.0s，重启后压实回到 L0=0 即恢复。新增 `internal/arc/reopen_compact_test.go` 做因果验证（装 kick：L0 6→0；去掉 kick：5 秒仍是 6）
2026-12-09 0.14.0 递归 CTE：`WITH RECURSIVE t(n) AS (base UNION [ALL] 递归段) …` 按「工作表现在 + 迭代求值」跑——每轮把上一轮新行物化成该 CTE 的内容喂给递归段，`UNION` 去重可终止环，轮次上限 1000、总行数上限 20 万，超了明确报错不卡死；自引用但没写 RECURSIVE 会提示而不是当成普通 CTE
2026-12-09 0.14.0 CTE 主体放开成 DML：`WITH … INSERT/UPDATE/DELETE`（CTE 在 DML 的子查询里可见）；顺带补上 `INSERT … SELECT`（含 UNION / 带 WITH 的源），以及 UPDATE/DELETE 的 WHERE 里带子查询（原先直接「cannot evaluate expression」）
2026-12-09 0.14.0 RANGE 值域帧：`RANGE BETWEEN n PRECEDING/FOLLOWING ...` 按排序键的值域取帧（并列行整组进出，降序时偏移方向跟着翻转）；多列/文本排序键无可定义加减，明确报错。实测 d01 薪资 18000/21000/23000/26000/42000，`RANGE 4000 PRECEDING` 给出 18000/39000/44000/49000/42000，与逐行手算一致
2026-12-09 0.14.0 约束补全：`ON DELETE SET DEFAULT`（子表键取自己的外键列、无 DEFAULT 置 NULL、NOT NULL 无默认报错、默认值指回被删行当场报错）；外键 `DEFERRABLE INITIALLY DEFERRED` 延迟到 COMMIT 统一验（事务里记表名，提交前全扫一遍校验，自动提交下仍立即检查）；列约束改成任意顺序解析，`COLLATE` / `AUTO_INCREMENT` 明确拒绝
2026-12-09 0.14.0 隔离级别：`BEGIN [ISOLATION LEVEL READ COMMITTED|REPEATABLE READ|SERIALIZABLE]`、`SET TRANSACTION ISOLATION LEVEL …`；RR/串行化在 BEGIN 时定格提交序号，读（点查/全表扫/索引扫/TTL 判定）全走该快照——arc 加 `NewSnapshotAt`、engine 加 `GetRecordAt/ListPageAt/QueryFieldPageAt/expiredAt`、shard 加并行 At 版本；`READ UNCOMMITTED` 明确拒绝
2026-12-09 0.14.0 覆盖计数与并行：`COUNT(列)` / `COUNT(DISTINCT 列)` 不再解码文档，在记录原始字节里精确截取该列的 JSON 值（修掉「同一取值因后续字段不同被当成两个」的坑），分片间并行求和；12 万行 `COUNT(v)` 410ms → 52ms、`COUNT(DISTINCT k)` 51ms
2026-12-09 0.14.0 解析器/求值补齐：`||` 字符串连接（优先级低于 + -、高于比较，NULL 传染）；`WITH RECURSIVE` 里对 CTE 做 `COUNT(*)` 不再被「引擎计数快路径」截胡（CTE 不是物理表，返回 0 是错的）
2026-12-09 0.13.0 连接顺序真优化：新增 `internal/sqlcore/joinplan.go`——把 WHERE 拆成合取项、按引用表算可达边，`n ≤ 8` 用子集 DP 枚举连接顺序，代价模型是「行处理次数」（全表扫=行数、主键点查=1/行、索引等值、哈希建表+探测+输出，选择率取两侧 distinct 倒数较大者，无统计按 1000 行/10%）；>8 表退回书写顺序；含外连接时锁书写顺序。EXPLAIN 增 JoinOrder + cost + 三种说明（已重排/已最优/外连接保持）
2026-12-09 0.13.0 CTE 与集合操作：`WITH a AS (...), b AS (...) …` 物化成会话内临时表（被引用两次只算一次、可链式引用、可再 JOIN；`WITH RECURSIVE` 与 CTE 上做 DML 明确报错）；`UNION` / `UNION ALL` 统一入口 `runQuery`，列数校验、链上出现一次非 ALL 就整体去重、末尾 ORDER BY 支持列名与序号
2026-12-09 0.13.0 关联子查询：新增 `correlate.go`，内层引用外层列时包成闭包，逐行把外层列绑成常量后走正常执行器，按外层键值缓存；`ClosureExpr.Outer` 让谓词下推看得到外层依赖。修掉「内外层同名列被一起替换成常量」的真 bug（`x.dept_id = e.dept_id` 曾整体变成 `'d1'='d1'`，结果是全表计数）——现在只替换外层那一侧
2026-12-09 0.13.0 窗口函数补全：命名窗口 `WINDOW w AS (...)` + `OVER w`（未定义报错）、`ROWS` 帧全支持、`RANGE` 帧（无偏移边界，带偏移明确报错）、`LAG/LEAD`（含 offset 与 default）、`COUNT(DISTINCT)`；累计帧改前缀和 O(n)，`peers` 处理并列组
2026-12-09 0.13.0 连接与约束：`RIGHT` / `FULL` / `CROSS JOIN`（哈希路径用 matched[] 补未匹配行，CROSS 有行数保护）；表级多列外键 `FOREIGN KEY (a,b) REFERENCES t(x,y)`，`ON DELETE RESTRICT / CASCADE / SET NULL` 沿外键图递归传播（深度上限 32 防环，改父键也传播）；`CREATE UNIQUE INDEX` 单列/复合都真判重（存量校验 + 写入强制），复合唯一索引用 `Schema.UniqueIdx`
2026-12-09 0.13.0 ALTER TABLE：ADD / DROP / RENAME COLUMN、RENAME TO；`DEFAULT` 补齐（INSERT 缺列按默认值补、ALTER ADD COLUMN 回填存量行）；删主键列/索引列/被外键引用列/被 CHECK 引用列明确拒绝，表非空加 NOT NULL 无默认值拒绝
2026-12-09 0.13.0 保存点与会话事务：`SAVEPOINT / RELEASE / ROLLBACK TO SAVEPOINT` 落进写缓冲；`/v2/sql` 新增 `session` 字段——同一会话名跨请求共用一个连接级会话，事务与保存点才真的有效，空闲 2 分钟回收并回滚；不带 session 时发 BEGIN 直接报错（原先会回一个 BEGIN 却什么都没开，属于谎报）
2026-12-09 0.13.0 修 4 个真 bug：① 每行 TTL 点查导致全表 COUNT 1.68s → 先探 TTL 再逐行检查 + 引擎按前缀数键 + 多分片并行求和，12 万行降到 42–59ms；② 外连接把 WHERE 谓词下推到基础扫描，`FULL JOIN … WHERE e.id IS NULL` 会漏掉所有被补空的行 → 含外连接时谓词一律放到连接之后；③ 空串连接键直接打到引擎报 `bad table or id` → 当匹配不到处理；④ JOIN+GROUP BY 的 `ORDER BY t.col` 被拒（`p.name` 认不出来）→ 先剥限定名再比，限定名必须是本查询的表
2026-12-09 0.13.0 许可与发布口径：加 Apache-2.0 LICENSE（专利授权 + 商标条款，比 MIT 更适合被嵌入的存储层）；release.sh 修 `os` 变量截取与默认版本号（改读 VERSION 文件），包内附 LICENSE；httpcheck 从 35 项扩到 94 项（CTE/UNION/关联子查询/窗口帧/命名窗口/LAG/外连接/CROSS/多列外键级联/唯一复合索引/ALTER/会话事务/EXPLAIN 代价）
2026-12-09 0.12.0 关系能力补齐：JOIN（INNER/LEFT、多表、谓词分阶段下推）、非关联子查询（IN/EXISTS/标量）、派生表、窗口函数（ROW_NUMBER/RANK/DENSE_RANK + 聚合窗口含累计帧）、HAVING、多列（复合）索引（派生字段 + 单字段索引，超长键写入即报错）
2026-12-09 0.12.0 约束真正强制：NOT NULL / UNIQUE（唯一列自动建索引、事务内也判重）/ CHECK（按行求值）/ REFERENCES 外键（RESTRICT，删父行与改被引用键都反查子表）；DESCRIBE 增 constraints 列（PRI/UNI/NN/CHECK/FK->t.c）
2026-12-09 0.12.0 类型系统：DECIMAL 变定点（1e6 标度，加减乘除与 SUM/AVG 精确，文档以定点串落盘、读回按列类型还原，避免 float64 末位误差）；DATE/TIMESTAMP 真校验并规范成 ISO（2026-02-30 直接报错）
2026-12-09 0.12.0 计划与统计：ANALYZE 采集行数+各列 distinct，EXPLAIN 打印真实执行路径（扫描方式/连接算法/谓词下推到哪层，无统计显示 est=?），连接按目标列选主键/二级索引逐行探测或右表建哈希
2026-12-07 首启：六菜单管理台 + 自研 md 编辑器；token 入 app.css；组件登记 locked
2026-12-07 +tables:SQL 执行入口；向量/记录表单校验与错误提示；排除 sqlite_sequence 计数
2026-12-07 移除 MdEditor 组件与 md.js；/docs 改静态说明；+scope 选择；概览接入 metrics
2026-12-08 /v1→/v2 全量改写：5 菜单（概览/文档/向量/密钥/接口）；ApiClient 升 v2（Bearer）；新增 AuthBar、kv-row、notice、--color-ok；删除 SQL 入口
2026-12-08 概览新增「分片」表（st.shards：目录/ts/SST/内存/向量数/压实），分片模式下自查路由不均
2026-12-08 概览分片表补空值处理（无分片时不渲染表）；记录表 ts 空值显示为 —
2026-12-08 接口页补 batch/sort-keys/changes 与 if_ts/ttl 说明（与后端契约同步）
2026-12-08 接口页补 desc 排序、范围删除（prefix/all=1）、idem_ttl 与跨片批写边界；后端摘除 MCP（非产品功能）
2026-12-08 接口页补 verify-index、collections compact/stats；跨片批写措辞改为「持写屏障」；新增「集群」分节（status/vote/heartbeat/merge + 409 not_leader + 启动参数）
2026-12-08 接口页集群启动示例去掉尖括号占位（innerHTML 会吞掉 <secret>），改为 SECRET
2026-12-08 修崩溃重启向量段泄漏：ids.json 不可用时连段一起丢弃（原先只丢映射），engine 按记录重建；补 3 条测试（含连续重启段数不增长）
2026-12-08 Windows 反向验证：修复前强杀重启段数 2→4→6→8，修复后稳定 2；USAGE.md 补强杀后索引重建说明、实测矩阵（linux/windows 已验证、arm64/darwin 仅编译）；源码构建改 Go 1.23+ 与零依赖口径
2026-12-08 补 SQL 层（internal/sqlcore，手写词法/语法/执行器）+ PG v3 与 MySQL 协议网关（internal/sqlwire）；LIDB 新增 -pg/-mysql/-sql-user/-sql-password；表=文档表、列=JSON 顶层字段、schema 存 __lidb_schema
2026-12-08 PG 协议四个坑：认证通过须补 AuthenticationOk、CommandComplete tag 要 NUL 结尾、dataRow 判 KBool、DDL 事务内改隐式提交 + BEGIN 幂等；UPDATE/DELETE 版本号改用 freshTs（扫描记录无 Ts，0 被当成「必须不存在」）
2026-12-08 MySQL 协议：握手包写完必须立即 Flush（否则客户端直接超时）、handshake 用 defer flush 兜住 OK 包；SET autocommit 真解析并在服务端隐式开事务（否则 rollback 静默失效）；预处理语句回二进制行 + 缓存参数类型
2026-12-08 真驱动验证入仓 scripts/sqlcheck/：psycopg2 18/18、pymysql 17/17、mysql-connector prepared 6/6；README/ENGINE/USAGE 补 SQL 章节、参数表、语义差异表
2026-12-08 删掉第一代 SQLite 包装实现（cmd/server、internal/{store,auth,api}）：go.mod 现在没有任何 require，仓库只用标准库；README 增加「依赖与不是什么」澄清未嵌入 PG/MySQL
2026-12-08 修 MySQL 认证绕过：errPacket 返回的是写包错误，认证失败时 return 它得到 nil，未认证连接仍能执行命令；改为回 ERR 后返回 errMySQLAuth 并断开，补 TestMySQLRejectsWrongPassword
2026-12-08 端口统一为 9712：新增 internal/sqlwire/mux.go 单端口协议复用（HTTP / PG / MySQL 靠「谁先开口」区分，MySQL 用 300ms 探测窗口）；-addr 默认 :9712，新增 -sql 开关，-pg/-mysql 降级为可选的额外专用端口
2026-12-08 新增自家连接通道 POST /v2/sql（HTTP + API Key，按语句种类分 read/write 权限）与 lidbctl sql 子命令；查询结果的 affected 归 0，不再把行数当影响行数
2026-12-08 单端口踩坑：嗅探用 Peek 后必须把同一个 bufio 交给处理器（HTTP 包 prefixConn），且单连接 listener 的第二次 Accept 要等连接 Close 再返回 EOF，否则客户端收到空响应
2026-12-08 更名 LIDB：module arcdb→lidb、二进制 arcd→lidb / arcctl→lidbctl、环境变量 ARCDB_*→LIDB_*、默认 SQL 用户 arc→lidb、系统表 __arcdb_schema→__lidb_schema（读时按旧名兜底并写回）；-dir 默认 data/lidb，旧目录用 -dir 指定即可
2026-12-08 修压实限速误伤前台刷盘：writeOutput 之前对刷盘也调 throttle 且计入 CompactOut，导致写请求被限速、压实字节数虚高；改为只有后台压实计入
2026-12-08 修两个测试自身的缺陷：TestIncrementalCompactionInvariants 只浅拷贝 levels 会读到压实中间态（改锁内深拷贝）；TestElectionPicksSingleLeader 拿旧快照比新状态会假失败（改为验「同一时刻只有一个主且全员认同」并加 300ms 稳定性观察）
2026-12-08 0.10.3 修两个真驱动暴露的缺陷：① 数字字面量不接受指数形式（1.5e0 / 1e3），pymysql 把 float 参数写成 1.5e0 导致参数化插入直接 1064——词法补指数；② 「列不存在」被当成「表不存在」，PG 一律回 42P01、MySQL 一律回 1146——sqlcore 改为带类型错误 ErrNoTable/ErrNoColumn，协议层分别映射 42P01/42703 与 1146/1054；sqlcheck 增加未知表与 float 参数用例（PG 20/20、MySQL 20/20）
2026-08-12 0.11.0 断掉 PG/MySQL 兼容：删掉 internal/sqlwire（PG v3 / MySQL / 单端口嗅探）与 -pg/-mysql/-sql-user/-sql-password，9712 只说 HTTP；SQL 只剩 POST /v2/sql（API Key 鉴权，read 作用域只读）。理由：半兼容带来「连上了但 \d 没结果」「两套凭据」「嗅探窗口」这类夹生状态，要么完整兼容要么不做
2026-08-12 0.11.0 补 SQL 自省：SHOW TABLES（过滤系统表新旧两个名字）、DESCRIBE t / DESC t / SHOW COLUMNS FROM t 回 column/type/key/index
2026-08-12 0.11.0 lidbctl sql 升级成真终端：-c 单条、管道跑脚本（按分号切，字符串内分号不切）、终端进交互式（\dt / \d 表 / \? / \q，多行直到分号，Ctrl-C 清缓冲）
2026-08-12 0.11.0 旧库迁移落到命令：lidb -migrate 把 __arcdb_schema 的记录搬进 __lidb_schema（幂等、不签发 Key、不起监听）；tools/legacyfixture 造真旧库用于验证，实测迁移后表可见、数据可读、二次运行 0/1
2026-08-12 0.11.0 定位并修掉发布脚本的 rm 失败：项目目录在 FUSE 上，删运行中的二进制会留 .fuse* 占位（EBUSY），rmdir 报 Directory not empty；改为只清同版本产物 + 显式删占位 + 删不掉就失败说明原因，不静默跳过
2026-08-12 0.11.0 module 改为 github.com/caidiekeji/LIDB（支持 go install），scripts/sqlcheck 换成 httpcheck.py（标准库 35 项），README/USAGE/ENGINE/COMPARISON 全部改成自家通道口径，示例端口统一 9712
2026-08-12 0.11.1 go.mod 的 go 指令从 1.26.0 降到 1.23（代码只用到 1.23 的 http 路由模式），`go install` 不再要求最新工具链；版本号在 go install 场景从模块信息取，不再显示 dev
2026-08-12 0.11.1 Windows 实机验证（GitHub Release 包直下）：版本串、建表/插入/排序、SHOW TABLES、DESCRIBE、只读 Key 写被拒 403、/v2/sql 返回 LIDB 0.11.1 全部通过
2026-08-12 推送到 github.com/caidiekeji/LIDB：module 路径即仓库路径（go install @v0.11.1 实测可用，含 goproxy.cn + sumdb 默认流程），Release 挂六平台包
2026-12-09 web(demo): SQL 示例补 6 个入口（CTE / UNION / 关联子查询 / LAG+ROWS 帧 / FULL JOIN 双向补空 / EXPLAIN 连接顺序与代价），沿用既有 chip 与设计令牌，未新增组件
2026-12-09 0.16.0 安全加固：TLS（-tls-cert/-tls-key 成对，单给退出）、Key 表级白名单与 DDL 独立授权、Key 列表/指纹吊销、审计（2 万条）、metrics 要 Key、登录退避落盘、密码最短 10 位、安全响应头；控制台密钥页加列表与吊销，沿用既有 table/kv-row/ghost，未新增组件与令牌
2026-12-09 0.17.0 静态加密：新增 internal/arc/crypt.go（AES-256-GCM，每块随机 nonce，AAD 绑文件号+块偏移）；SST 块/索引/布隆加密（blockAES=3、metaAES=1、magic ARCSST04 + keyID）、WAL 换成 wal-*.enc（头部 ARCSWAL1+keyID，记录 AAD 用 WAL 号——这里踩过坑：用 numFromPath 只认 sst-*.sst 会对 WAL 返回 0，重启回放必失败，已加 TestEncryptedWALReplay）、MANIFEST 加密（ARCMNF01）、向量段整段加密（ARCVSG02，解密到匿名内存，放弃文件 mmap 的页可回收）
2026-12-09 0.17.0 离线迁移：lidb -encrypt -enc-key-file 把明文库原地升级（重写 SST→切 MANIFEST→删旧文件→换加密 WAL，幂等可重跑），加密模式遇到明文文件拒绝启动；Engine.MigrateEncrypt 与 arc.MigrateEncrypt 两条入口，迁移会顺手重加密 idx/*.vec/seg-*.vseg
2026-12-09 0.17.0 行/列权限：新增 internal/policy（Key 上的 rows 等值规则与 cols 拒绝规则）、internal/sqlcore/policy.go（PolicyStore 包在 Store 外：读过滤行+裁列、写校验行键与禁列、策略表禁 DeleteAll、分页过滤后继续翻页凑满）、sqlcore.ColumnRefs（列级拒绝靠语句里出现列名判定，保守但不漏）
2026-12-09 0.17.0 策略的 HTTP 面：单条记录读写按策略精确判定（别人的行 404 不泄漏存在性、越界写 403），列表/范围删除/batch 对策略 Key 明确 403 要求走 SQL；sqlExec 把策略拒绝映射成 403（原来一律 400）；会话池按「session 名+策略指纹」隔离，避免跨权限共用事务
2026-12-09 0.17.0 集合隔离：/v2/collections/{name} 与 SQL 表共用 -tables 白名单（doAuth 判 {name}），建集合也校验名字，GET /v2/collections 按白名单过滤
2026-12-09 0.17.0 抗篡改审计：AuditEntry 加 prev/mac，HMAC-SHA256 链（-audit-key-file；无密钥退化为 SHA-256 链并在 verify 报 keyed=false），链尾单独存 #auditmeta|tail 供重启续写，GET /v2/audit/verify 从头重算并指出第一处断裂、head_trimmed 标出裁剪，-audit-mirror 提供库外 append-only 镜像
2026-12-09 0.17.0 内置限流：令牌桶 per-key（按指纹，换 IP 不刷新）+ 全局，429 带 Retry-After，默认关闭（-rate-limit/-rate-burst/-rate-limit-global）
2026-12-09 0.17.0 实测：加密实例重启后数据完整、磁盘无明文（卡号与租户名都搜不到）、无密钥/错密钥拒绝启动、明文库被加密模式拒绝并要求 -encrypt、迁移幂等；行/列策略 8 条 SQL 路径全部符合预期；审计链 keyed=true 校验通过；限流 burst 20 下第 30 次 429；httpcheck 164 项 0 失败
2026-12-09 0.17.0 修升级即崩：明文 SST 升到 ARCSST05（索引/布隆块带 flag），ARCSST03 按 magic 走「meta 无 flag」老路径只读兼容——生产库 13 个 0.16 的 SST 打开时报 index: unknown meta flag 160，整个库起不来；补 legacy_test.go 钉住老格式与「加密模式遇老明文拒绝」
2026-12-09 0.17.0 修审计 verify 的两个误报：0.16 记录无 prev/mac 时报 legacy 计数而不是「内容被改」；AuditKeep 裁剪后链头断裂报 head_trimmed 而不是篡改。链中间出现无 MAC 记录仍按篡改拒绝
2026-12-09 0.17.0 修审计排序键：ts 从 db.LastTs() 改成墙钟纳秒+强制单调（#auditmeta|ts 存尾值），否则空库启动时 ts 恒 0、只靠随机起点的 seq 排，重启后新记录会排到旧记录前面（生产上已覆盖掉一条 0.16 记录）
2026-12-09 0.17.0 生产 9712 升到 0.17.0 实测：0.16 明文库直接打开、13 个老 SST 全部可读、业务表与 Key 正常；httpcheck 164 项 0 失败；审计 verify checked=243 legacy=166 ok=true；加密实例（9714，带 audit key + mirror）同样 164 项 0 失败、verify keyed=true legacy=0、镜像最后一条 prev 与 tail 一致
2026-12-09 0.18.0 策略 v2：RowRule 加 Op/Value（= != < <= > >= in / not in，空 Op 兼容 0.17 等值），规则值为数字按数值比、行值非数字判不匹配；缺列一律不匹配（含 != / not in）；ColRule 加 Mask（full/last4/email）；Apply 取代 Strip（隐藏删字段、掩码换值、解析不了的 doc 返回 {}）；新增 MaskedColumns/MasksFor/CheckWrite，签发前 ValidatePolicy（未知 op/mask 直接失败而不是静默丢规则）
2026-12-09 0.18.0 掩码语义边界：sqlcore.MaskedMisuse 判「掩码列离开裸列投影」——WHERE/JOIN ON/GROUP BY/ORDER BY/HAVING/窗口/聚合参数/二元表达式/UPDATE SET/INSERT 列一律 403，否则 SUM(card_no)、ORDER BY card_no 会给出看起来正常的错答案；api2 guardSQL 接入
2026-12-09 0.18.0 危险操作守卫：sqlcore.InspectDanger 认 drop-table/delete-all/update-all/drop-column（CTE 里的写语句下沉判定），MatchTable 支持后缀通配；api2.WithGuard 拒绝返回 403 guard_blocked 并写审计 guard.deny，X-LIDB-Danger 值等于表名才放行并写 guard.confirm；默认开（-guard），-guard-allow 放行指定表；REST DELETE .../records?all=1 走同一守卫；守卫排在权限校验之后
2026-12-09 0.18.0 在线密钥轮换：cipherBox 变「当前钥 + 只读旧钥 ring」（withOldKeys/pick/hasOld），全部读路径从「keyID 不等就报错」改成按 keyID pick 并把选中的 box 存进 reader；arc.Rotate 在 compactMu 下逐文件重写→一次 persist 原子换 MANIFEST→删旧文件→滚 WAL→向量段只重排封装不重建 HNSW；engine.RotateKey/shard 透传；-enc-key-old（必须与 -enc-key-file 同时给，否则启动即 Fatalf）
2026-12-09 0.18.0 审计链外部锚定：AnchorRecord 只存 (条数, 链尾, mac)，StartAuditAnchor 定期追加、链路无变化时跳过；AnchorAudit 拒绝锚定已坏的链；VerifyAnchor 先验锚定文件自己的 prev/mac 链，再把审计链重算到锚定条数比 tail——这是唯一能抓「整链重算」的手段；GET/POST /v2/audit/anchor
2026-12-09 0.18.0 控制台 #/keys：签发区新增行规则/隐藏列/掩码列三行输入与说明（行规则按「与」叠加、只支持单列比较；隐藏列 SELECT 即 403；掩码列只能原样投影），列表加「策略」列，签发结果加「策略 行N/列N」
2026-12-09 0.18.0 修「补上审计密钥 = 整条链被判篡改」：AuditEntry/AnchorRecord 加 mac_kind，校验按记录自带的算法走，无标记的历史记录两种算法都试；新增 verify 的 unkeyed（SHA-256 记录条数，防不住整链重算）与 unverifiable（当前密钥算不出来，既不通过也不算篡改）。生产实测：给 0.17 库加 -audit-key-file 后 verify ok=true、legacy=166、unkeyed=256、unverifiable=0
2026-12-09 0.18.0 修迁移报告的数字：MigrateEncrypt 报的是「重写出的文件数与字节数」，不再是「迁移后目录里的密文 SST 数 + 恒为 0 的字节数」——14 个 SST 归并成 1 个时原来会打印「SST 1 个 / 0.0 MB」，看着像数据被吃掉了
2026-12-09 0.18.0 实测（临时实例 9718/9719，加密 + 审计 + 锚定 + 守卫）：httpcheck 178 项 0 失败；在线轮换用第三把钥把 2 个 SST 重写、目录里三个文件 keyID 全为新钥、旧钥 keyID 无残留、只带新钥重启后 46 行数据完整；不完整确认头（值不等于表名）被拒；锚定写一条后 verify ok
2026-12-09 0.18.0 生产 9712：备份 data.bak-018 → 生成 enc.key → 停服 → 换 0.18.0 二进制 → lidb -encrypt 原地迁移（14 个 SST 归并成 1 个，34MB）→ 带 -enc-key-file/-audit-key-file/-audit-anchor 启动；14 张表 123888 行与明文副本逐一比对一致；磁盘上 orders/payments/customers/benchn 命中 0 次（明文备份 sst 命中 125 次）；错密钥副本拒绝启动（key does not match the data: MANIFEST）；httpcheck 178 项 0 失败；audit verify ok=true、anchor verify ok=true
2026-12-09 0.19.0 行策略支持表达式：`-row-expr "表=条件"`（控制台行规则框直接写 `表=条件`），求值复用执行器同一个 eval，所以跨列（amount <= budget）、函数（lower/upper/length/trim/abs/round/coalesce/nullif/concat/substr/replace/left/right 等 16 个，同一批函数 SQL 也能用）、`IN (SELECT …)`、关联 `EXISTS` 的语义与 SQL 里写同一句完全一致；子查询跑在同一事务快照与同一份策略下（maxPolicyDepth=8 防递归），fail-closed：解析失败/缺列/类型不可比一律当这行不可见。签发期拒非布尔顶层、占位符、聚合，并检查子查询表在白名单内、表达式不得引用同策略被隐藏/掩码的列（否则策略成了 1 bit 信道）
2026-12-09 0.19.0 掩码格式自定义：新增 `keep:N` / `tail:N` / `pattern:<模板>` / `hash`（`full`/`last4`/`email` 保留为简写）。`pattern:` 钉死语义——`x` 占一个输入位并保留、`*` 占一个输入位并遮蔽、其余字符是字面量不消耗输入位，所以 `pattern:xxxx-****-****-xxxx` 对 16 位卡号输出 `6222-****-****-1111`；输入短于模板数据位整串遮（否则值越短露得越多）、超长部分补 `*`、输出长度不小于输入；`hash` 输出 `#`+sha256 前 8 字节（同值恒等、不可反推）。签发期拒 N 越界(1..64)、模板缺 `*`、空模板。CLI 与 Web 均接入
2026-12-09 0.19.0 守卫升级到语义级：新增 LevelWhole/LevelWide/LevelEmpty 与 alwaysTrue 常量折叠，`WHERE 1=1`、`'a'<>'b'`、`1=1 AND 2>1`、`id='x' OR 1=1`、`UPDATE … WHERE 2>1` 全部判恒真与「无 WHERE」同档拦下；pinnedByID 识别 `id=<常量>` / `id IN (<全常量>)` 且只在 AND 链生效（`id='x' OR 1=1` 照样拦），这类「最多一行」的语句直接放行。新增 `-guard-strict`（默认关）把「有 WHERE 但不限定主键」也要求确认。拒绝文案区分「would affect the whole table」与「may affect many rows」
2026-12-09 0.19.0 列级权限按表归属精确判定：新增 sqlcore.ColumnRefsScoped（作用域栈 + 别名解析），限定名按归属表判、裸列名在作用域内唯一归属才精确，歧义/派生表/CTE/UNION/无 schema 回退全局列名求交（保守不漏）。`orders JOIN customers` 上禁 `customers.phone` 不再误伤 `o.id`，而 `c.phone` 照旧 403——0.18 的对策是放宽策略，那才是真漏判
2026-12-09 0.19.0 第三方时间锚（RFC 3161，纯标准库约 700 行）：`-audit-tsa` 给每条锚定拿 TSA 签名，imprint 覆盖锚定核心四项（条数/链尾/时间/上一条 mac，不含 tsa_hash 自身以免自指），token 以 base64 追加到 `<anchor>.tsa`；`-audit-tsa-ca` 做全链校验（必须 ExtKeyUsageTimeStamping，TSA 证书没有 ServerAuth）、不给就只验签名并标 chain_ok:false。先写 .tsa 再写锚定行（最坏多一个孤儿 token，不会出现「声称有时间戳却没 token」）。TSA 不可达时锚定失败而非静默跳过。`GET /v2/audit/anchor` 的 tsa 段分报 checked/missing/chain_fails/chain_ok/gen_time/signer
2026-12-09 0.19.0 实测（临时实例 9718 接真实 TSA https://rfc3161.ai.moda + 系统 CA，9719 开 -guard-strict）：keep:4 → `6222*****`、pattern 对 9 位值 → 整串遮、hash → `#`+16 hex；恒真五条 403、`WHERE id='x'` 200、`WHERE status='nobody'` 默认 200、strict 下 `status='paid'` 403；表达式策略 OR/函数、amount<=budget、dept IN (SELECT)、关联 EXISTS 过滤正确且写越界 403；JOIN 不误伤 + 裸列精确 + 歧义拒绝；锚定 tsa{enabled:true,checked:3,missing:0,chain_fails:0,chain_ok:true,signer:"CN=DigiCert SHA256 RSA4096 Timestamp Responder 2026 1,…"}，删 token → missing=1 且 ok=false，改 tsa_time → bad_line 锚定被改动
2026-12-09 0.19.0 openssl 独立交叉验证：token 包成 TimeStampResp 后 `openssl ts -reply -text` 打印的 Message data 与本地 sha256(anchorCore) 逐字节一致；`openssl cms -verify -noverify` → CMS Verification successful；`openssl pkcs7 -print_certs` 显示链 DigiCert TimeStamp Responder 2026 1 → Trusted G4 TimeStamping CA1 → Trusted Root G4
2026-12-09 0.19.0 实测中被撞出并修掉三个真问题：x509.Verify 未传 Intermediates → unknown authority；未指定 KeyUsages ExtKeyUsageTimeStamping → incompatible key usage；链失败原先混进 missing，改为独立 chain_fails + chain_error，报告能区分「token 丢了」与「CA 不对」
2026-12-09 0.19.0 httpcheck 扩到 228 项（新增掩码 keep/pattern/hash 与两个非法掩码 400、守卫恒真 5 条 403 与主键等值 200 与 wide 默认 200、表达式策略 OR/函数/跨列/子查询/关联 EXISTS/非布尔 400/聚合 400/白名单外 400/引用被隐藏列 400、列归属 JOIN 不误伤/裸列精确/歧义拒绝/限定名精确、时间锚按 tsa.enabled 条件校验），在 9718 上连跑两轮 228/0
2026-12-09 0.19.0 生产 9712 升级：备份 data.bak-019 / audit.anchor.bak-018 → 停服 → 换 0.19.0 二进制（旧存为 lidb-0.18.0.bak）→ start.sh 补 -audit-tsa https://rfc3161.ai.moda -audit-tsa-ca /etc/ssl/certs/ca-certificates.crt -audit-tsa-timeout 20s 启动；14 张表 123888 行与升级前逐表一致；audit verify ok=true；锚定 11 条、新锚定 tsa{checked:2,missing:0,chain_fails:0,chain_ok:true,signer:DigiCert SHA256 RSA4096 Timestamp Responder 2026 1}；httpcheck 228 项 0 失败（未开 TSA 时该 3 项打印 SKIP，计 225 项）
