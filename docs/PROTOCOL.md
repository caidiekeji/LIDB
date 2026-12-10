# LIDBP 协议规范（版本 2，0.29.0 起）

版本：2（帧信封 `0x01`，协商版本 2；0.28.0 的 v1 用明文 AUTH，已废弃）
默认端口：**9719**（`-proto-addr`）
状态：已实现于 `internal/lidbproto`，Go 客户端在 `internal/lidbproto/client`，Node 客户端见 `clients/node/lidbproto.js`。

本文是**规范性文档**：实现与文档不一致时，以本文为准并修实现（或用 ADR 记录偏离）。

---

## 0. 为什么不用 HTTP，也不止于「包一层 PG」

三条事实决定了设计取舍：

1. **HTTP 的每次请求都要重新建立语义上下文**（连接复用只是 TCP 层）。一个事务 20 条语句在 HTTP 上要么开 20 个请求，要么把整段脚本塞进一个请求体——前者没有事务边界，后者丢失逐句结果与中途取消能力。
2. **PostgreSQL 线协议解决了「通用客户端能用」，但它的三条硬限制是协议结构决定的**，不是实现问题：
   - **单请求单响应**：一次只能有一个查询在飞，客户端要看结果就必须等；pipelining 只是「按顺序排队 + 服务端缓冲到 `Sync` 才发」，**结果顺序被锁死**，无法乱序回收。
   - **取消必须新开一条连接**，还要带 PID + secret key，且出于安全**服务端不回包**，客户端无法确知取消是否生效。
   - **行式结果**：`DataRow` 每行重复带列数与前缀长度，窄表勉强，宽表/大结果集开销显著。
3. **Cassandra v5 与 MongoDB 的线协议证明了更好的形状**：帧 + `stream id`（请求可乱序并发、响应按 stream 回收）、服务端主动推送（保留负/特 定 stream）、`flagBits` 的前向兼容约定（未知必报错位 vs 可忽略位）、列式 `Rows` 元数据与数据分离。

所以 本协议（v2）= **PG 的能力面（SQL、事务、prepared）+ Cassandra 的帧形状（stream 多路复用）+ MongoDB 的兼容位纪律 + LIDB 自己的东西（批处理原子提交、服务端游标、带内取消、自研 LZ 压缩）**。

**定位**（重要）：LIDBP 与 PG 端口**并存，不替代**。PG 端口负责「现有生态零改动接进来」；LIDBP 负责「LIDB 自己的客户端拿满性能与能力」。不追求协议级兼容，不模拟 `pg_catalog`。

---

## 1. 传输层

- TCP，明文（同 PG 默认行为）。**公网暴露必须由前置 TLS 终结**（nginx/caddy/tunnel），协议本身不做 TLS 握手封装，原因见 §11。
- 大端/小端：**全部小端（LE）**。
- 默认最大帧体 16 MiB（`max_frame`），超限即 `PROTOCOL` 错误并断开。
- 单连接默认最大并发 stream 64（`max_inflight`），超限回 `LIMIT` 错误但不影响其他 stream。

## 2. 帧格式

固定 **10 字节头** + 变长体 + 可选 4 字节校验尾。

```
偏移  宽度  字段        说明
 0     1    version    帧信封魔数，必须为 0x01（帧形状没变过）；不匹配 → 断开
 1     1    flags      bit0 COMPRESSED / bit1 CHECKSUM / bit2 MORE；bit3..7 必须为 0
 2     2    stream     0 = 控制通道（CANCEL 等）；1..65535 = 请求号
 4     1    opcode     见 §3
 5     1    reserved   必须为 0
 6     4    length     体长度（不含头、不含校验尾）
```

- `stream` 由**客户端分配**，同一条连接内「在飞」的 stream 号不得重复；服务端响应帧回填同一个 `stream`，**顺序不保证**。
- `stream = 0` 划给控制帧（当前只有 `CANCEL`），客户端不得用 0 发普通请求。
- `flags` 未知位（bit3..7）**必须报错**而不是忽略——宁可断开，也不能在语义不明时继续解析。新增能力走 `capabilities` 协商或 `version` 升级，不走「悄悄多一个 flag」。
- `MORE` 由服务端置位，表示「本 stream 后面还有帧」，仅作客户端增量渲染提示，不影响语义（`DONE`/`ERROR` 才是终结）。

### 2.1 校验（可选）

`flags & CHECKSUM` 置位时，体后紧跟 `u32le` CRC-32C（Castagnoli），覆盖「10 字节头 + 体」。默认关闭：TCP 已有校验和，TLS 下再算一遍是纯浪费 CPU。不安全链路可开。

### 2.2 压缩（可选，需协商）

`flags & COMPRESSED` 时体格式为 `u32le 原始长度 | 压缩数据`，算法为 LIDB 自研 LZ 块压缩（`internal/arc` 同一套编码，与存储层压实共用，无第三方依赖）。

压缩按帧独立、无跨帧状态，因此可以「只压大结果帧」：客户端/服务端约定「体 ≥ 512 字节才尝试压，压不小就别压」。是否允许压缩在 `READY.capabilities` 里协商。

## 3. 操作码

| 方向 | opcode | 名称 | 说明 |
|---|---|---|---|
| C→S | 0x01 | `HELLO` | 版本协商 + 能力交换 |
| C→S | 0x02 | `AUTH` | 用户名/密码/默认库 |
| C→S | 0x10 | `QUERY` | 直接执行 SQL（可选分页） |
| C→S | 0x11 | `PREPARE` | 预编译，返回语句句柄 |
| C→S | 0x12 | `EXECUTE` | 用句柄执行（可反复、可并发） |
| C→S | 0x13 | `BATCH` | 同一条语句 × N 组参数，单次原子提交 |
| C→S | 0x14 | `FETCH` | 从游标取下一页 |
| C→S | 0x15 | `CLOSE_CURSOR` | 关闭游标 |
| C→S | 0x16 | `PING` | 探活 |
| C→S | 0x17 | `CANCEL` | **带内**取消指定 stream（仅 stream 0） |
| C→S | 0x18 | `DEALLOCATE` | 释放语句句柄 |
| C→S | 0x20 | `SUBSCRIBE` | 变更订阅（v1 未实现，返回 UNSUPPORTED） |
| S→C | 0x80 | `ERROR` | 错误终帧 |
| S→C | 0x81 | `READY` | HELLO 响应 |
| S→C | 0x82 | `AUTH_OK` | 鉴权成功 |
| S→C | 0x90 | `ROWS_HEADER` | 结果集元数据（+ 游标号） |
| S→C | 0x91 | `ROW_BATCH` | **列式**数据块 |
| S→C | 0x92 | `DONE` | 语句结束（tag / affected） |
| S→C | 0x93 | `PREPARED` | 语句句柄 + 列描述 |
| S→C | 0x94 | `PONG` | PING 响应 |
| S→C | 0x95 | `EVENT` | 服务端推送（v1 未实现） |

`0x00–0x7F` 客户端发、`0x80–0xFF` 服务端发。收到反向 opcode 视为 `PROTOCOL` 错误。

## 4. 基础编码

- `u8/u16/u32/u64/i64`：定长小端。
- `varint`：无符号 LEB128（`binary.Uvarint`）。
- `str`：`varint 长度 + UTF-8 字节`。
- `bytes`：`varint 长度 + 原始字节`。
- 解析任何字段越界 → `PROTOCOL` 错误并关闭连接（不猜、不补零）。

## 5. 值类型

| code | 名称 | 线上编码 |
|---|---|---|
| 0x00 | `NULL` | 无字节（仅参数位置出现；列式结果里用空位图） |
| 0x01 | `INT` | `i64le` |
| 0x02 | `FLOAT` | `f64le`（IEEE-754） |
| 0x03 | `TEXT` | `bytes`（UTF-8） |
| 0x04 | `BOOL` | `u8`（0/1） |
| 0x05 | `DECIMAL` | `i64le` 未缩放整数，标度固定 **1e6**（6 位小数），与引擎 `decScale` 一致 |
| 0x06 | `JSON` | `bytes`（原始 JSON 文本） |
| 0x07 | `BYTES` | `bytes`（预留给二进制列） |

**参数**都是「`u8 类型` + 值」自描述编码；**列式结果**的类型来自 `ROWS_HEADER`，每列只写一次。

### 5.1 列式批量块（`ROW_BATCH` 体）

```
varint row_count
按列重复 col_count 次：
    bitmap  ⌈row_count/8⌉ 字节，bit=0 表示该行为 NULL
    非 NULL 行按列类型顺序紧密排列（无逐值类型前缀）
```

对 1000 行 `TEXT` 列 = 125 字节位图 + 1000 个 `varint len+bytes`；对比 PG `DataRow` 每行每列都要重复长度前缀与列数，窄列场景省一半以上。

### 5.2 DECIMAL 为什么不发字符串

引擎里 `KDec` 本来就是 `int64` 按 1e6 定点存（`internal/sqlcore/value.go`），发字符串意味着**服务端格式化 + 客户端再解析**两次无意义转换，还会丢掉「精确相等」的比较语义。发未缩放整数，客户端要显示时再除；`scale` 同时写进列描述，避免客户端硬编码。

## 6. 握手与鉴权

### 6.1 HELLO（0x01）

```
u16  proto_version     客户端最高版本，当前 2；1 = 0.28.0 的明文 AUTH，服务端回 ERROR 并断开
str  client_name       如 "lidbgo/0.29.0"
u32  capabilities      bit0 客户端支持压缩（0 表示不压）
```

### 6.2 READY（0x81）

```
u16  proto_version     服务端选定版本（=2）
str  server_version    如 "LIDB 0.29.0"
u32  capabilities      bit0 允许压缩 / bit1 支持游标 / bit2 支持 BATCH / bit3 变更订阅（v1 置 0）
u32  max_frame
u16  max_inflight
u32  max_batch         单次 BATCH 的行数上限（当前 1000，与引擎单批原子写上限一致）
```

`proto_version` 不兼容 → `ERROR(PROTOCOL, "unsupported protocol version")` 并关闭。

### 6.3 AUTH（0x02）——登录第一步

```
str username
str database            空串 = 默认库（main）
str client_nonce        64 位十六进制（32 字节随机）
```

服务端回 `AUTH_CHALLENGE`（0x83），不会因为用户名不存在而变慢或变样（见 6.6）。

### 6.4 AUTH_CHALLENGE（0x83）

```
str  salt               账户的 PBKDF2 盐（十六进制文本，引擎原样存储的那个值）
u32  iterations         迭代次数（当前 60000）
str  server_nonce       64 位十六进制
```

### 6.5 AUTH_PROOF（0x03）→ AUTH_OK（0x82）

客户端算：

```
salted      = PBKDF2-HMAC-SHA256(password_utf8, salt_ascii, iterations, 32)
client_key  = HMAC-SHA256(salted, "Client Key")
stored_key  = SHA-256(client_key)
auth_msg    = "LIDBP/2\x00" + user + "\x00" + db + "\x00" + client_nonce + "\x00"
              + server_nonce + "\x00" + salt + "\x00" + decimal(iterations)
client_sig  = HMAC-SHA256(stored_key, auth_msg)
proof       = client_key XOR client_sig
```

发 `AUTH_PROOF`：

```
str  proof              64 位十六进制（32 字节）
```

服务端用已存的 `salted` 重推 `stored_key`：`SHA-256(proof XOR client_sig)` 必须等于 `stored_key`。
通过后回 `AUTH_OK`：

```
str username
str scope               admin / write / read
str database
str server_signature    64 位十六进制；HMAC-SHA256(HMAC-SHA256(salted,"Server Key"), auth_msg)
```

客户端必须校验 `server_signature`，否则应视为连接被冒充并断开——这一步才是**双向**认证。

### 6.6 为什么是这套结构

与 PostgreSQL 的 SCRAM-SHA-256 是同一个密码学结构（RFC 5802 §3）：口令**不上线**，
服务端只存 `salted`（也就是引擎里那份 PBKDF2 输出，不需要改库），双方用挑战-应答完成认证。
两处刻意的偏离：

1. 不做 SASLprep。口令按 UTF-8 原始字节参与 PBKDF2，与建账户时一致；否则非 ASCII 口令会在
   「建账户」和「登录」两步里被规范化成两个不同的值。
2. 字段是二进制长度前缀 + 十六进制文本，不是 base64 的 SCRAM 报文体。所以这**不是**线上兼容 PG 的
   SCRAM，它是自己的协议，只是照抄了它的密码学。

攻击面与取舍：认证失败一次即 `ERROR(AUTH_FAILED, 28P01)` 并**关闭连接**（不给在线爆破留窗口）；
用户名不存在时服务端用假盐 + 随机 `salted` 照常跑完全部 HMAC，再以同一个错误失败，不泄露账户是否存在。
`scope = read` 的账户执行写语句在协议层直接拒绝（`ERROR(PERMISSION, 42501)`），不进入执行器。
明文口令 AUTH 在 0.29.0 已删除，没有回退开关。

## 7. 执行

### 7.1 QUERY（0x10）

```
u8     flags          bit0 PAGE：按 page_size 分页返回游标
str    sql
varint param_count
param_count × ( u8 type + value )
u32    page_size      仅 PAGE 有效，0 视为不分页
u32    timeout_ms     0 = 无超时；>0 = 墙钟上限（见下）
```

`timeout_ms > 0` 时的语义按语句类型分开：

- **读（SELECT 及只读的 `other`）**：可取消。扫描/连接/聚合的外层循环每页或每 N 行轮询一次取消信号，
  超时或 `CANCEL_STREAM` 到达即中止，返回 `ERROR`（`57014`，`query timeout exceeded` / `cancelled`），
  **连接保持可用**，可以继续发下一条语句。客户端看到的是「这条查询被取消」，不是「连接没了」。
- **写（INSERT/UPDATE/DELETE/DDL）**：`timeout_ms > 0` 直接返回 `ERROR`（`0A000`，
  `timeout_ms is not supported for write statements`），语句**不执行**。写路径一旦开始落记录就不能
  与取消点交错——否则「报错」与「已提交一半」会同时成立，客户端无从判断该重试还是该回滚；
  而静默忽略超时又会让人误以为写被限时。要把批量写限时，请在客户端用 ctx 或 `BEGIN/COMMIT` 切块。
  写的匹配/扫描阶段本身仍可被取消（那时尚未写入）。

`CANCEL_STREAM` 只打断读语句；对写语句它什么也不做（返回的仍是那条写语句的真实结果）。

连接级配额：单连接同时存在的游标上限 **64**、预备语句上限 **256**，超限返回
`ERROR 54000`（`too many open cursors` / `too many prepared statements`），已打开的仍然可用。

响应序列：

- 有结果集：`ROWS_HEADER` → `ROW_BATCH`* → `DONE`
- 无结果集（DDL/DML）：`DONE`
- 失败：`ERROR`（终帧）

`page_size = 0` 时全部行一次 `ROW_BATCH` 返回（受 `max_frame` 约束，超了自动降级为分页并在 `ROWS_HEADER.cursor_id` 给出游标）。`PAGE` 时服务端返回第一批 + `cursor_id`，`DONE.has_more = 1`。

### 7.2 ROWS_HEADER（0x90）

```
u32    cursor_id      0 = 无游标
varint col_count
col_count × ( str name, u8 type, u8 scale )
u64    total_rows     已知总行数（0 = 未知）
```

### 7.3 DONE（0x92）

```
str tag               与 PG 命令标签同族：SELECT 12 / INSERT 1 / OK
i64 affected
u8  has_more          1 = 游标还有数据
u8  tx_status         'I' 空闲 / 'T' 事务中 / 'E' 失败事务
```

`tx_status` 每条语句都回，客户端不必额外查——这是 HTTP 接口做不到的（HTTP 每次请求都得重新告知事务状态）。

### 7.4 PREPARE（0x11）/ PREPARED（0x93）

请求体：`str sql`。

```
u32    stmt_id         连接内唯一，服务端分配
varint param_count
param_count × u8 param_type   0x00 = ANY（不约束）
varint col_count
col_count × ( str name, u8 type, u8 scale )
```

`col_count = 0` 表示无法静态推断（JOIN/子查询等），执行时以 `ROWS_HEADER` 为准——**如实返回空，而不是编一组假列**。

**v1 实际行为（如实写，别当承诺）**：`param_count` 恒为 `0`——服务端不做参数类型的静态推断，
所以 `EXECUTE` 的每个参数都必须自带类型（§7.5）。`PREPARED` 里的列描述来自一次
`Session.Describe(sql)`（走真实解析，不是字符串猜测）。**服务端不缓存解析结果**：
字段只有 `sql` + 列描述，`EXECUTE` 时重新解析并执行。原因见 §7.5。

### 7.5 EXECUTE（0x12）

```
u32    stmt_id
u8     flags          同 QUERY
varint param_count
param_count × ( u8 type + value )
u32    page_size
u32    timeout_ms
```

体结构与 `QUERY` 后半段一致，只是把 `sql` 换成句柄。

FETCH 的响应**同样以 `ROWS_HEADER` 开头**（同一 cursor id、同一列描述、`total` 是全量行数），
之后才是 `ROW_BATCH`* 与 `DONE`。这不是冗余：FETCH 走新的 stream，若只在查询首帧带列信息，
客户端只能按「零列」解码——行数对、值全 null。

**它省什么、不省什么**：省掉每条语句的 SQL 文本（长 SQL 在回环链路上是可测的字节数与拷贝开销），
也省掉客户端的拼串/转义。**不省解析**——`sqlcore` 没有 AST 缓存，而且优化器会在执行期改写 AST
（谓词下推、连接重排），缓存 AST 需要额外保证「同一份 AST 被两个 stream 并发执行」是安全的。
这是 v1 明确的取舍：先把协议形状定对，缓存留到有 profile 支撑时再做。
所以**不要把它当 PG 那种「预编译能省解析」的性能手段**：它的价值在参数绑定（免转义、免注入面）
与列描述预取（客户端可以先建结果集）。

### 7.6 BATCH（0x13）—— 单次往返、原子提交

```
u32    stmt_id         0 表示后跟 str sql（一次性语句）
[ str  sql ]
u8     flags           bit0 保留
varint row_count
row_count × ( varint param_count, parameters... )
```

语义：**所有 row 在同一个隐式事务里顺序执行，全部成功才提交**；任意一行失败整体回滚，返回 `ERROR(SQL, ...)`，`detail` 带失败行号（0 基）。

行数上限 `max_batch`（当前 **1000**，与引擎 `engine.MaxBatchOps` 一致）。超过即 `ERROR(LIMIT, 54000)`，**服务端不会偷偷拆成多个事务**——拆了就不原子，而「原子」正是这个 opcode 的全部卖点。批量导入请按 1000 行一组调用，或改用 HTTP 的导入接口。

响应：`DONE{ tag: "BATCH <n>", affected: 总行数 }`。

为什么单独做一个 opcode 而不是让客户端发 N 条 `EXECUTE`：N 条 `EXECUTE` 在协议上允许并发，落盘就会散成 N 次批次写；`BATCH` 让服务端明确知道「这一组是一个事务单元」，可以走引擎的「一次事务写多表/多行」原子路径（`tx.commit` → `store.Batch`），中途失败不会留半个事务。

### 7.7 FETCH（0x14）/ CLOSE_CURSOR（0x15）

`FETCH`: `u32 cursor_id, u32 max_rows` → `ROW_BATCH`* + `DONE{has_more}`。
`CLOSE_CURSOR`: `u32 cursor_id` → `DONE`。连接关闭时所有游标自动释放。

游标在服务端持有完整结果（引擎的 `SELECT` 本来就先把结果收进内存），所以**分页降的是客户端内存与单帧体积，不是服务端内存**——这点写清楚，免得被当成「流式扫描」。

### 7.8 CANCEL（0x17，仅 stream 0）

```
u16 target_stream
```

返回 `DONE{tag:"CANCEL"}`（ack 在 stream 0）。

**v1 的真实语义**（不夸大）：取消在语句边界与游标分页之间生效——已进入执行器内部的语句会跑完再把结果丢弃并回 `ERROR(CANCELLED)`，不会中断正在进行的扫描。原因：`sqlcore.Exec` 目前不接 `context.Context`，扫描循环里没有检查点。这是**已知限制**，不是「已经支持硬取消」。

即便如此，它仍比 PG 强一点：**不用新开连接、不用带 secret key、有明确回执**。

### 7.9 PING（0x16）/ PONG（0x94）

`PONG` 体：`u64 server_unix_ms`。

### 7.10 DEALLOCATE（0x18）

`u32 stmt_id` → `DONE`。

## 8. 错误

`ERROR`（0x80）体：

```
u32  code
str  sqlstate          与 PG 同族编码，便于迁移与排查
str  message
str  detail            可为空
u8   tx_status
```

| code | 名称 | 含义 |
|---|---|---|
| 1 | `PROTOCOL` | 帧结构错、版本不符、未知 opcode/flag、stream 冲突 |
| 2 | `AUTH_FAILED` | 用户名或密码错（连接随即关闭） |
| 3 | `PERMISSION` | 只读账户执行写语句（`42501`） |
| 4 | `NOT_FOUND` | 句柄/游标不存在（可能已被释放） |
| 5 | `SQL` | SQL 解析或执行错误（`42601`/`42P01` 等） |
| 6 | `CONFLICT` | 事务冲突，可重试 |
| 7 | `UNSUPPORTED` | 本版本未实现（如 `SUBSCRIBE`） |
| 8 | `LIMIT` | 超过 `max_inflight` 或 `max_frame` |
| 9 | `CANCELLED` | 被 `CANCEL` 取消 |
| 10 | `INTERNAL` | 服务端内部错误（带日志相关性由 detail 携带） |

## 9. 并发与事务语义（必须读）

1. **乱序响应**：同一连接上多个 stream 的响应可以任意交错，客户端必须按 `stream` 派发，不能假设顺序。
2. **事务是连接级状态**。同一连接里同时在飞的多条语句若涉及事务，服务端**串行化**执行（保序），避免 `BEGIN` 与 `INSERT` 交错出「一半在事务里、一半不在」。
3. **非事务语句用独立会话并行执行**（每次请求一份 `sqlcore.Session`），因此 `SELECT` 之间是真并发，不会互相排队。
4. **不要在 `BEGIN`/`COMMIT` 在飞时并发发其他语句**——服务端保证不穿插，但不保证你期望的顺序。驱动应当把事务块内的语句顺序发出（所有主流驱动都是这么做的）。
5. 一条语句本身是一个原子单元；需要跨语句原子性就用 `BATCH` 或显式事务。

## 10. 前向兼容规则

- `proto_version` 只在**破坏性变更**时 +1；客户端发自己支持的最高版本，服务端回选定的版本，客户端必须按返回版本工作或断开。
- 新能力 → `capabilities` 位；老客户端不认的位会被忽略（位是「可选增强」）。
- `flags` 非零未知位 → 报错（因为 flag 影响帧解析，猜不得）。
- 新增 opcode 不需要升版本：老服务端回 `UNSUPPORTED`，老客户端不会发。

## 11. 明确不做（以及为什么）

| 不做 | 原因 |
|---|---|
| 协议内 TLS 握手 | 只做「明文 + 前置 TLS 终结」，避免自己实现 TLS 记录层。生产对外一律经反代/隧道。 |
| 兼容 PG/MySQL 客户端 | 那正是 0.11.0 删掉 `sqlwire` 的理由：半兼容 = `\d` 没结果、两套凭据、嗅探窗口。0.29.0 把「生态」那条路也去掉了：一个库一种连法，标准工具连不上是已知代价。 |
| 服务端推送 `EVENT` | v1 没有变更日志订阅的执行路径，先占位返回 `UNSUPPORTED`，不假装能订阅。 |
| 硬取消（打断正在跑的扫描） | 需要给 `sqlcore.Exec` 铺 `context` 检查点，跨执行器所有循环，属于独立工程。v1 只做边界取消，并在 §7.8 写明。 |
| 隐式事务自动 `BEGIN` | 显式优先，避免「忘了 COMMIT 导致连接泄漏锁」。 |
| 在协议层缓存解析/计划 | `sqlcore` 无 AST 缓存，优化器会改写 AST；缓存需要额外保证跨 stream 并发执行安全。见 §7.5。 |
| 在协议层施加行策略/列掩码 | **这是当前的缺口，不是设计**，见 §11.1。 |

### 11.1 已知安全边界：9719 目前绕过行策略

HTTP 入口（`/v2/sql`）给每个会话套了一层 `PolicyStore`，行策略与列掩码是在那里施加的。
`cmd/lidb` 交给 PG 网关与 LIDBP 网关的却是**未被策略包装的** `sqlcore.DB`
（`sqlcore.New(sqlcore.EngineStore{S: ds})`）。后果：

- 通过 9719 用 `write`/`admin` 账户连上来的客户端，**看不到、也拦不住行策略**；
  在 HTTP 控制台里被掩码的列，换个端口就能原样读出来。
- 这不是本协议引入的（PG 网关自 0.27.0 起即如此，现已删除）；
  但它把「策略对所有入口生效」这个默认假设打破了。

**在修好之前**：9719 只应暴露给可信网络，不要当成「带策略的入口」对外。
修法是把策略包装挪到连接建立处（按账户打开带策略的 `Session`），与连接数上限、
只读 scope 一起在握手阶段确定——这属于独立的安全工作项，不在 v1 协议范围内偷偷补。

## 12. 端口与开关

```bash
lidb -addr 0.0.0.0:9712 \        # 网页控制台（浏览器用），不是数据库连接方式
     -proto-addr 0.0.0.0:9719 \  # 唯一的数据库端口：LIDBP(v2) + 用户名密码
     -dir /data -web ./web
```

0.29.0 起只有这一个数据平面端口：PG 线协议（原 `-pg-addr` 9718）已删除，`POST /v2/sql`
只保留给网页控制台的 SQL 台（`-sql`），不再作为对外连接方式。不传 `-proto-addr` 就不监听数据库端口。
---

## 13. 实测

同机对比（当时的 `9718` PG 端口 vs `9719` LIDBP，PG 端口已在 0.29.0 删除）、客户端的并发能力差异、以及「串行往返为什么慢 40%」的原因，见 [PROTOCOL-BENCH.md](PROTOCOL-BENCH.md)。那份文档是非规范的，数字会随版本变化；本文只定义协议。
