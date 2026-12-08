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
