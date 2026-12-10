# 决策记录（ADR）

按时间倒序。每条记「问题 → 结论 → 理由 → 代价」。这里的结论都是当前代码与仓库状态，不是提案。

---

## 2026-12-09 · 账户密码与 API Key 并存，忘记凭据走离线重置

**问题**：只有 admin Key 一种凭据。Key 是机器凭据：复制到配置文件里谁都看得见、丢了没法证明「我是谁」、
改不了密码（因为根本没有密码）、也没有「退出登录」。更难受的是**忘了 Key 就彻底进不去**——
只能删库重来，这对「数据还在、人进不去」的场景是最坏的结果。

**结论**：两条凭据并存。
- 账户（`POST /v2/auth/login`，用户名 + 密码 → 带过期时间与属主的会话 token）给人用，
  支持改密、登出、管理员重置、禁用/删除；
- API Key 继续给机器用，`/v2/keys` 签发逻辑不变，存量脚本不受影响；
- 密码用 PBKDF2-HMAC-SHA256（60000 轮、16 字节随机盐），库内只存盐与摘要；
- 忘记凭据的正解是**离线重置**：`lidb -dir <目录> -reset-admin`（或 `-passwd <用户>`），不需要任何凭据；
- 会话 token 带 `Owner`，改密/删号时按属主一次性作废——否则「改密」只是改了个字段。

**理由**：能在本机打开数据目录的人，本来就有权拿走全部数据；把「离线重置」当后门是自欺，
真正的边界是文件系统权限。线上接口则相反：**绝不提供无凭据改密**，否则远程就能接管库。
另外，把「最后一个 admin 删不掉/降不了级」写成硬约束，避免人在管理台上把自己锁在门外。

**代价**：登录多一次 PBKDF2（约 60 ms/次，2 vCPU 沙箱实测量级），所以不做「每次请求都验密码」，
只验 token；`sessions` 记录多占一点存储（每把 token 两行：`#auth|` 与 `#sess|`）；
失败退避是内存态，进程重启归零（有意的：不给攻击者写入持久化锁死的机会）。

---

## 2026-12-09 · 允许删除向量集合

**问题**：集合建了就删不掉，只能删单条向量。建错名字是永久成本；更实际的是**启动代价**——
开机要按集合重建向量索引，废弃集合越多，开机越慢（实测 4.8 万条测试向量让启动从 2 秒变成 1 分半）。

**结论**：`DELETE /v2/collections/{name}`（admin）。删元数据、删该集合全部向量记录、删 `idx/<name>.vec` 目录。
语义是「整集合消失」，不提供「删一半」；删不存在的集合返回 404，不静默成功。

**理由**：可逆性决定敢不敢用。「建错就得重建整个库」会让人不敢试，而试错是这个库主要的接入方式。

**代价**：删除是大颗粒操作，误删一个生产集合就是灾难性——所以只允许 admin，且不可恢复（回收站不做，
因为向量索引的段文件与 LSM 记录分属两套结构，做成可恢复的复杂度远超收益）。

## 2026-12-09 · 许可协议选 Apache-2.0

**问题**：仓库没有 LICENSE，别人不敢用、也不能合法用。

**结论**：Apache-2.0，全文逐字取自 `https://www.apache.org/licenses/LICENSE-2.0.txt`（202 行未改），
只把附录里的 `Copyright [yyyy] [name of copyright owner]` 换成 `Copyright 2026 caidiekeji`。

**理由**：LIDB 的存储层本来就是要被嵌进别人服务里跑的形态。MIT 只给免责声明，
Apache-2.0 多出两件对使用者真正重要的东西：显式专利授权（第 3 条）与商标条款（第 6 条）。
对企业法务来说，「有专利授权」这条通常直接决定能不能过合规评审。

**代价**：用的人要保留 NOTICE / 标注修改（第 4 条）；比自己写 MIT 多一层手续。
真要更宽松可以改 MIT，README 的「许可」节已写明这条路，改的时候只需换 LICENSE + 改那一节。

---

## 2026-12-09 · 删除 v0.11.0 的 Release（tag 保留）

**问题**：v0.11.0 的 `go.mod` 把 `go` 指令写成了 1.26（当时手误），`go install` / `go build` 直接失败。

**结论**：删除 Release 记录（6 个资产一起消失），**tag 保留**。v0.11.1 起已修好，是可用版本。

**理由**：Release 的价值是「点开就能下、下来就能跑」。一个装着跑不起来的包的 Release
比 404 更费人时间——尤其对第一次接触这个项目的人。

**代价（要说清）**：`releases/download/v0.11.0/…` 这类外链会 404。评估过两条补救路径，
都不选：①按 tag 原样重建包 → 包里还是跑不起来，等于把坑重新挖一遍；②改 go.mod 重建 → 
产物与 tag 内容不一致，是另一种谎报。需要 v0.11.0 源码的人可以 checkout tag。

---

## 2026-12-09 · 用 GitHub Actions 从 tag 出包

**问题**：发行包以前是本地 `scripts/release.sh` 手搓再手工上传，容易出现「tag 打完忘了传包」
或「包里是本地改过的二进制」这类不可复现的状态。

**结论**：`.github/workflows/release.yml`，触发条件是 push `v*` tag 或手工 dispatch。
流程：checkout → setup-go 1.23 → `go test ./internal/...` → `VERSION=… ./scripts/release.sh` →
`softprops/action-gh-release` 上传 `dist/*.tar.gz`、`dist/*.zip`（`fail_on_unmatched_files: true`）。

**理由**：包必须由 tag 指向的源码构建，测试不过就不许出包。这一条把「发布」从人的记性
变成流水线的约束。

**代价**：Actions 的 `GITHUB_TOKEN` 只对同仓库有效，别处 fork 要走自己的 secret；
自动生成的 release notes 是英文且按 commit 罗列，正式说明仍需人工 PATCH 一次中文正文。

---

## 2026-12-09 · 隔离级别的边界：SERIALIZABLE 不做 SSI

**问题**：要不要宣称支持 SQL 标准的四个隔离级别。

**结论**：`READ COMMITTED`（默认，读最新已提交）、`REPEATABLE READ` / `SERIALIZABLE`
（`BEGIN` 时定格提交序号，事务内所有读走该快照，写冲突靠提交时前置版本校验发现）、
`READ UNCOMMITTED` **明确拒绝**。

**理由**：前三个能给出真实语义；`READ UNCOMMITTED` 在本引擎里无法实现（从不暴露未提交行），
假装接受就是骗人。`SERIALIZABLE` 的实际性质等同于 PG 的 `REPEATABLE READ`，
不做 SSI 谓词锁，所以写偏斜（write skew）仍可能出现——这一条写进了 README 的「仍不支持」表。

**代价**：需要严格串行化的业务要自己加锁或用单行版本条件，不能指望数据库兜住。

---

## 2026-12-09 · 计数走覆盖路径，而不是建通用覆盖索引

**问题**：`COUNT(列)` 12 万行要 410 ms，因为逐行 JSON 解码。

**结论**：`COUNT(*)` 按前缀数键；`COUNT(col)` / `COUNT(DISTINCT col)` 在记录原始字节里
精确取出该列的 JSON 值（`CountField` / `FieldValueSet`），分片间并行。410 ms → 52 ms。

**理由**：真做通用覆盖索引要维护「索引里带上投影列」的第二份数据，写放大和一致性成本都高，
而这张表是行存，`SELECT a,b` 终究要回表。只把「不需要整行」的聚合做成覆盖路径，
性价比最高，也不会给出「列存」的错觉。

**代价**：通用覆盖扫描仍然没有，写在 README 的「仍不支持」表里，不粉饰。

## 2026-12-09 · 权限收到「表 + 是否允许 DDL」，而不是只留三档作用域

**问题**：read/write/admin 三档不够表达真实需求，而且危险。实测过一个 `write` Key 能
`CREATE TABLE`(200)、`SELECT COUNT(*) FROM orders`(200)、`DROP TABLE`(200)——「只写业务表」
的凭据等于「整个库的管理员」。同时 `GET /v2/keys` 只回一个数量、没有任何吊销接口，
Key 一旦泄露只能靠停库换目录。

**结论**：`KeyMeta` 加 `Tables []string`（空=全库）与 `AllowDDL bool`；新增
`sqlcore.Analyze` 按语法树算出「这条语句碰哪些表、是不是 DDL」；`GET /v2/keys` 返回
带指纹的列表，`DELETE /v2/keys/{fingerprint}` 按指纹吊销（要求前缀唯一命中，命中多把报冲突）。

**理由**：表级是能真正落地的边界——判定发生在解析之后、执行之前，越权直接 403，不需要
在执行器里逐行判权限。按表而不是按行，是因为本子集没有会话变量与主客体抽象，
行级策略会退化成「看起来拦得住」。

**必须一起解决的三个绕过**（不做就等于白做）：
1. 表藏在子树里：`SELECT * FROM orders WHERE id IN (SELECT id FROM secrets)`、
   `WITH x AS (SELECT * FROM secrets) SELECT * FROM orders`。所以按语法树递归收集，
   覆盖子查询、派生表、JOIN、CTE 展开、`INSERT … SELECT`。
2. 外键级联：`ON DELETE CASCADE` 会在删父行时改子表。`delete`/`update` 额外校验级联闭包。
3. `/v2/changes` 是全库变更流，表级 Key 读它等于全库读。直接 403，让调用方按表读。

**代价**：给子表加表白名单是使用者的负担；`-tables` 不覆盖向量集合；行级隔离仍然没有。
这三条都写进了 USAGE 的「没做到的」，不假装做到了。

## 2026-12-09 · 审计与登录退避落在库里，而不是进程内存或 stdout

**问题**：没有审计就回答不了「谁删了那张表」；退避只在内存里，攻击者等到进程重启就清零。

**结论**：审计写 `#audit|<ts>|<seq>`（保留 2 万条，超限裁最旧），只记安全事件
（登录成败、账户/Key 增删改、DDL、被拒的越权访问），不记 SQL 参数值；登录失败计数写
`#lock|<用户名|来源地址>`，成功后删除，启动时清掉过期记录。

**理由**：写进同一份存储意味着备份即带走审计，不需要额外部署；键按 `(ts,seq)` 排序，
倒序扫描天然是「最近在前」。裁剪用「每 256 条检查一次」，避免审计自己变成写放大。

**代价**：审计能被拿到磁盘/root 的人删改（没有签名链、没有 WORM），且 2 万条上限意味着
高频拒绝会挤掉旧记录。要合规必须同时往外部 SIEM 复制一份，这条写在文档里。

## 2026-12-09 · TLS 只接受「证书+私钥成对」，单给一个直接退出

**问题**：一个「开了 HTTPS」的误会比明文更危险——用户以为在加密，实际在裸奔。

**结论**：`-tls-cert` 与 `-tls-key` 必须同时给；只给一个在**打开数据目录之前**就 fatal 退出；
日志明确打印 `TLS on` 或 `plaintext: put a TLS terminator in front`。客户端 `lidbctl`
加 `-cacert`（自签 CA）与 `-insecure`（明确标注代价）。

**理由**：自签证书在内网自建里极常见，如果 CLI 不能连，用户只能关掉 TLS 或退回明文。

**代价**：没有自动 ACME、没有证书热加载，换证书要重启。

## 2026-12-09 · 五项「没做到的」一次补齐（0.17.0，破坏性）

上一版把五件事明确写成了「不做」。这一版把它们全部落地，并且接受破坏兼容：
旧库要迁移、旧 Key 要重签、加密后内存曲线变差。

### 1）静态加密：块级，而不是文件级

**做法**：SST 数据块、索引块、布隆块、WAL 记录、MANIFEST、向量段全部 AES-256-GCM。
每个块随机 12 字节 nonce，**AAD = 文件号 + 块偏移**。

**为什么 AAD 要绑文件与偏移**：只加密不绑位置，攻击者可以把 A 文件的密文块贴到 B 文件、
或把块 3 的密文搬到块 7——GCM 照样解得开。绑上之后这类搬移全部认证失败。

**为什么索引块与布隆块也要加密**：索引里是每个块的 last key（表名 + 文档 id），
布隆是 key 的位图。只加密数据块而让索引裸着，等于把「库里有哪些 id」印在盘上。

**为什么 MANIFEST 也要加密**：它存每个文件的 `smallest`/`largest`，那就是数据的首尾主键。

**为什么必须离线迁移**：重写 SST、换 WAL、改 MANIFEST 三步之间任何一步被打断，
目录都会同时有明文和密文。离线 + 幂等重跑（SST 先写新文件再切 MANIFEST，旧文件在切换成功后才删）
比在线双写状态机风险低一个数量级。`lidb -encrypt` 可重复执行。

**密钥从哪来**：`-enc-key-file` 或 `LIDB_ENC_KEY_FILE`，不接受命令行明文（会进 ps 和历史）。
文件里 64 个 hex 或 32 字节原始内容都行。每个文件头写 8 字节 keyID（sha256 前 8 字节），
密钥不对时在**打开阶段**就报 `key does not match the data`，不会等到查询时才炸。

### 2）行/列权限：落在 Store 层，不落在语法树

**做法**：把执行器的 Store 包一层 `PolicyStore`。读时按 `column ∈ {values}` 过滤行、
删掉禁止列；写时校验行键在策略内、且不写禁止列；策略表禁止 `DeleteAll`。

**为什么不注入 WHERE**：注入要按每种语法各写一遍（SELECT、JOIN 的每一侧、子查询、
聚合、UPDATE/DELETE、CTE、UNION），漏一处就是静默越权。Store 是所有这些路径的唯一汇合点，
在这一层过滤，上层无论拼出什么语句都只看得见自己的行。

**为什么行级只做等值**：`amount < 1000`、函数、子查询这类策略无法证明「真的拦得住」，
只能拼出一堆看起来对的谓词。等值是能写测试、能证明的最小集。

**列级为什么是「列名出现即拒绝」**：精确归属要做完整名字解析（别名、派生表、CTE 列重命名），
漏判的代价是静默越权。误伤是可见的（换别名/改列名），代价不对等，所以选严的那边。

**REST 的取舍**：单条记录端点按策略精确判定（别人的行返回 404，不泄漏存在性）；
列表 / 范围删除 / batch 端点对策略 Key 直接 403，要求走 SQL。原因是分页过滤后会留空档，
与其给一个「看起来正常、实际漏行」的列表，不如明确要求换通道。

### 3）向量集合与表共用白名单

集合名与 SQL 表名进同一个命名空间。集合的读、写、搜、统计、删除、创建全部校验；
`GET /v2/collections` 也按白名单过滤（列表本身就是「库里有啥」的清单）。

### 4）审计链：prev + mac

每条审计带 `prev`（上一条的 mac）与 `mac`。给了 `-audit-key-file` 用 HMAC-SHA256：
没有密钥就算拿到 root 也重算不出合法链；没给就退化成 SHA-256 链，`verify` 会明确报
`keyed=false`——这点必须让调用方看见，不能含糊成「已防篡改」。

**链尾单独存一份**（`#auditmeta|tail`）是为了重启后接着写，而不是为了校验：
校验永远遍历全链重算，否则改掉这一个键就能让链看着是好的。

**裁剪与链头**：保留 2 万条意味着最旧记录会被删，链头 `prev` 指向已删记录。
`verify` 用 `head_trimmed` 明确报告这件事，避免「链完整」被读成「从建库起一条没丢」。

**库外镜像**（`-audit-mirror`）：append-only 文件 + 每条 fsync。库被清空时它还在，
这是「改库即改审计」的唯一破法。

### 5）内置限流：令牌桶，per-key + 全局

按 Key 指纹计桶（换 IP 不刷新额度），没有 Key 时按来源 IP（覆盖登录等匿名面）。
超限 429 + `Retry-After`。默认**关闭**：打开会改变既有部署的时延曲线，应当由运维显式决定。

### 代价（明确写下来）

- 加密后向量段解密到匿名内存，不再是「页可回收的文件映射」：常驻内存回到按段数据量计。
  换掉的是 0.13 那版省内存的优化，这是密文的直接代价。
- 加密下每次块读多一次 GCM 解密（约 1–2 GB/s 量级），压实与刷盘也多一次加密。
  延迟基准的实测数字在同版本 Release 正文里。
- 没有在线密钥轮换：换密钥 = 再跑一次离线迁移。（0.18.0 起补上了，见 ADR-025。）
- 升级必须重签 Key：行/列策略是新字段，旧 Key 等价于「不限制」。

### ADR-022：老格式只能读、新格式升 magic —— 以及审计为何要给「旧记录」留一个位置

**背景**：0.17.0 给 SST 的索引块/布隆块各加了 1 字节加密 flag，但明文文件仍写 `ARCSST03`。
上线实测立刻炸：生产库（0.16.0 写的 13 个 SST）打开时报
`open engine: sst-000250.sst: index: unknown meta flag 160` —— 老文件的索引块没有 flag 字节，
内容首字节被当成 flag 解码。同理，0.16.0 的审计记录没有 `prev`/`mac`，
新版的链校验把它们判成「本条内容与 mac 不匹配」，生产库第一次 verify 就是红的。

**决定**：

1. 明文格式也升 magic（`ARCSST05`），按页脚 magic 分流读取：`ARCSST03` 走「meta 无 flag」的老路径，
   `ARCSST04` 走加密路径，`ARCSST05` 走新明文路径。写入只写 05/04，不做「双写」。
2. 加密模式下遇到 `ARCSST03` 仍然拒绝启动，要求 `lidb -encrypt`：一旦允许「加密模式静默读明文」，
   「开启了加密」就变成一句谎话。
3. 审计的记录分两种状态，verify 必须区分：`legacy`（无 mac，只允许出现在链头之前）与
   `head_trimmed`（`AuditKeep` 裁剪导致链头指针断裂）。`legacy` 之后任何一条无 MAC 记录仍按篡改报错。
4. 审计的排序 `ts` 改用墙钟纳秒并强制单调（`#auditmeta|ts` 记录尾值）。原来的 `db.LastTs()` 在空库启动时
   恒为 0，键只靠 `seq` 排，而 `seq` 起点是启动时刻的随机尾数——重启后新键可能排到旧键前面。
   生产上已经发生过一次：一条 0.16 的记录被 0.17 的第一条记录按键覆盖。

**代价**：

- 升级是单向的：0.16.0 读不了 `ARCSST05`。要回退只有备份一条路——所以升级流程里备份不是可选步骤。
- 老 SST 一直按老路径读，直到被压实重写。也就是说「库里有两种块布局」会持续一段时间，
  能读的代码路径必须保留（`legacy_test.go` 把这件事钉住）。
- 审计 `ts` 的语义变了（从逻辑序号变成纳秒时间戳）。它只用于排序，`ListAudit` 展示用 `time` 字段，
  但任何自己解析 `#audit|` 键的外部脚本都得跟着改。

### ADR-023：策略从「等值」扩到比较，但列掩码只给裸列投影

**背景**：0.17.0 的行级策略只有等值、列级只有「隐藏」。真实场景最先撞上的两件事：
「只看本月订单」（`created_at >= …` 或 `amount >= 1000`）和「卡号要给客服看后四位」。

**决定**：

1. 行规则加 `Op`/`Value`，支持 `= != < <= > >= in / not in`；`Op` 为空仍按 0.17 的等值语义读，
   老 Key 不需要重签。规则值是数字时按数值比较——否则 `"abc" >= "1000"` 会在字典序下被放行。
2. **缺列一律不匹配**，`!=` 与 `not in` 也一样。反过来（缺列即通过）是最常见的越权写法：
   攻击者只要让那一列不存在，范围条件就形同虚设。
3. 列掩码（`full` / `last4` / `email`）只允许出现在 `SELECT` 的裸列投影。
   出现在 `WHERE` / `JOIN ON` / `GROUP BY` / `ORDER BY` / `HAVING` / 窗口 / 聚合参数 / 二元表达式 /
   `UPDATE SET` / `INSERT` 列一律 403。`SUM(card_no)`、`ORDER BY card_no` 本身不泄漏值，
   但能把掩码列变成逐位试错的探测器，返回的还是「看起来很正常」的结果——这种错答案比报错危险得多。
4. 签发时校验策略（`ValidatePolicy`），认不出的 `op` / `mask` 直接让签发失败。
   静默丢掉一条规则等于给了一把比预期权限更大的 Key。

**代价**：

- 复杂条件（跨列、函数、子查询）仍然不支持，需要建视图或窄表。
- 掩码格式只有三种；自定义正则等于把「掩码」变成「部分泄漏」，边界说不清就没做。
- 掩码列的 `NOT NULL`/`ORDER BY` 诉求会被 403 挡回，调用方要自己改成对非掩码列排序。

### ADR-024：危险操作守卫默认开，且只认语法形态

**背景**：0.17.0 的「没做到的」里写着「防合法但危险的操作：admin 仍然能删表」。
真实事故里更常见的是**有权限**的人手滑：`DELETE FROM orders` 少写一个 `WHERE`。

**决定**：

1. 认四种形态：`DROP TABLE`、无 `WHERE` 的 `DELETE`、无 `WHERE` 的 `UPDATE`、
   `ALTER TABLE … DROP COLUMN`；CTE 里的写语句下沉到 `Body` 后判定。
2. 默认**开**（`-guard`，`LIDB_GUARD`）。默认关等于「这个能力不存在」；
   被挡的人会看到明确的 403 `guard_blocked` 与处理办法，不是静默失败。
3. 确认方式是一次性的请求头 `X-LIDB-Danger: <表名>`，值必须**等于**表名：
   抄一个固定值就能绕过的确认不算确认。
4. 守卫排在权限校验之后：先答「这把 Key 有没有资格」，再答「这条语句会不会一把抹掉整张表」。
   顺序反过来会把「没权限」报成「危险」，误导排查。
5. 拒绝写 `guard.deny`、放行写 `guard.confirm`。守卫本身不能成为「看不见的操作」。
6. `-guard-allow` 支持后缀通配（`sqlcheck_*`），给验收脚本与运维脚本留明确出口。

**代价**：

- 只按语法判，不看执行计划：`DELETE FROM t WHERE 1=1` 与 `WHERE id='x'` 在语法上一样，
  前者拦不住。这是守卫，不是权限系统。**（0.19.0 已补上语义层：常量折叠判恒真、主键等值放行，
  见 ADR-028；本条只作为 0.18.0 的历史记录保留）**
- 默认开会改变既有自动化脚本的行为（第一次升级会被 403 挡一下），必须写进升级说明。

### ADR-025：在线轮换用「双钥 ring + 逐文件重写」，锚定只写本地文件

**背景**：加密上线后第一个被问的问题是「密钥泄露了怎么换」。离线迁移要给安全事件排一个停机窗口，
而换密钥恰恰是最等不起的事。

**决定**：

1. 启动时同时给新钥与旧钥，`cipherBox` 变成「当前钥 + 若干只读旧钥」的 ring；读路径按文件头
   `keyID` 选钥，写永远用新钥。所有打开路径（SST/WAL/MANIFEST/向量段）都改成按 keyID pick，
   选中的 box 存进 reader——否则轮换后的块读会拿错钥。
2. 轮换在 `compactMu` 下进行，与压实互斥：两边都在重写文件并改 MANIFEST，并发就是互相覆盖。
   逐文件重写 → **一次 `persist` 原子替换** levels/manifest → 删旧文件 → 滚新 WAL。
   任何一步崩了，重跑即可：没被 MANIFEST 引用的新文件是垃圾，旧文件还在。
3. 向量段只重排「头 + 密文」封装，不重建 HNSW：图不变，召回不变。已打开的旧段 mmap 会继续用旧
   inode 到进程退出（数据正确，内存仍占），这一点写进文档而不是假装不存在。
4. 审计锚定只写本地 append-only 文件，每行自带 `prev`/`mac` 链。要防「连锚定文件一起改」需要
   外部不可变存储（S3 Object Lock、TSA），这一版没做——但「锚定文件被改」至少能被它自己的链抓到。
   **（0.19.0 已接入 RFC 3161 第三方时间戳，见 ADR-030）**
5. 审计与锚定都记录 `mac_kind`（`hmac-sha256` / `sha256`），校验按记录自己的算法走；
   无标记的历史记录两种算法都试，算不出来的报 `unverifiable` 而不是「被修改」。
   这一条是被生产打出来的：给一个跑了很久的库补上 `-audit-key-file`，全部历史记录当场
   被判成「内容与 mac 不匹配」，一次正常的安全加固变成了「审计链被篡改」的假警报。

**代价**：

- 轮换期间磁盘会短暂出现「旧文件 + 新文件」两份，最坏情况约等于数据目录大小。
- 轮换的报告只数「这次真正重写的文件」；与压实并发时压实已经把若干旧文件合并成新钥文件，
  报告数字会比目录里的文件数少。判断轮换干净看的是「有没有别的 keyID 残留」。
- `-enc-key-old` 必须与 `-enc-key-file` 同时给，只给旧钥直接 `log.Fatalf`：那等于用一把
  「只读钥」启动一个还会写新数据的库。

### ADR-026：行策略表达式复用执行器本身，不写第二套求值器

**背景**：0.18.0 的行策略只能做单列比较。真正要表达的是「本部门或本人」「金额不超过该行预算」
「在有权限的项目里」——这些是跨列比较、函数、子查询。再写一个「策略专用表达式求值器」意味着
同一句话在策略层和 SQL 层有两套语义，两边差一点点就是静默越权。

**决定**：

1. 策略存的是**字符串**（`RowRule.Expr`），不是编译产物：Key 记录要能跨版本读，
   存 AST 等于把内部结构变成磁盘格式。
2. 求值时用执行器自己的 `eval`：同一个 `evalBinary`/`evalFunc`/`evalScalar`，类型比较、
   NULL 语义、字符串/数字混比规则与 SQL 里写同一句话完全一致。执行器新增 16 个标量函数
   （`lower/upper/length/trim/abs/round/coalesce/nullif/concat/substr/replace/left/right` 等），
   策略与查询共用，不存在「策略里有、SQL 里没有」的函数。
3. **失败即拒绝**：表达式解析失败、缺列、类型不可比、子查询出错，一律当「这一行不可见」，
   而不是「跳过这条规则」。`policy.AllowsRow` 遇到 Expr 规则返回 false 就是这条 fail-closed 的落点。
4. 子查询按 `Session.compilePolicyExpr` 编译后在同一事务快照、同一份策略下执行：
   否则「策略里的子查询」会变成一条绕过策略的侧信道（`IN (SELECT id FROM secrets)` 里
   `secrets` 若自己也带策略，必须照样受限）。递归深度上限 8，超限拒绝。
5. 签发期静态检查（`api2.checkPolicyExprs`）：顶层必须是布尔、不得有占位符/聚合、
   子查询的表必须在 Key 的 `-tables` 白名单内、表达式不得引用**同一条策略里被隐藏或掩码的列**
   （否则策略能把被禁列的真值暴露成「可见/不可见」的一比特信道）。

**代价**：

- 策略是逐行判定，聚合与窗口天然不适用（签发时拒绝）。跨行可见性必须物化成表再 `IN (SELECT …)`。
- 每行多一次表达式求值，带子查询的规则在大表扫描上是实打实的额外开销；命中索引时无感。
- 策略在 Key 上是字符串，所以语法错误只能在签发时或首次求值时暴露——签发时就解析一遍，
  把错误提前到签发。

### ADR-027：掩码是「格式保留的部分遮蔽」，`pattern:` 里字面量不消耗输入位

**背景**：只有 `full`/`last4`/`email` 时，`6222-1111-2222-3333` 这类卡号只能全遮或只留 4 位，
而业务要的是「看起来还是卡号」。用正则替换看似通用，实际把「掩码」变成「不可预测的部分泄漏」：
正则写错一位，整段真值就出去了。

**决定**：

1. 只提供四种可审计的构造：`keep:N`（保头）、`tail:N`（保尾）、`pattern:<模板>`、`hash`。
   `full`/`last4`/`email` 是它们的简写，行为不变。
2. `pattern:` 的语义用一句话钉死：**`x` 占一个输入位并保留、`*` 占一个输入位并遮蔽、
   其余字符是字面量且不消耗输入位**。所以 `pattern:xxxx-****-****-xxxx` 对 16 位输入输出
   `6222-****-****-1111`——分割符照抄，输入位恰好 16 个。这条规则在测试里逐位断言。
3. 边界一律往「遮得多」的方向：输入短于模板数据位 → 整串遮蔽（否则值越短露得越多）；
   输入长于模板 → 剩余部分全部补 `*`（不能被「尾巴」漏出去）；`keep:N` 的 N 大于长度 → 整串遮蔽。
4. 输出**长度不小于输入**。长度本身就是信息，`keep:4` 对 9 位值输出 `6222*****`（9 字符），
   不会缩成 4 个字符让人一看就知道原值多长。
5. `hash` 输出 `#` + sha256 前 8 字节十六进制：同值恒等（可比对、可做等值聚合）、
   不可反推、长度与原值无关。这是唯一「看起来不像原值」的选项。
6. 签发期校验：N 超出 1..64、模板不含 `*`（全 `x` 等于不遮）、模板为空，全部拒绝。

**代价**：

- `keep:`/`pattern:` 保留长度与格式，本质是**部分泄漏**：知道自己是 `6222` 开头的人，
  看输出就知道真值。需要不可逆就用 `hash`。
- 掩码只作用于返回值，库里仍是明文；静态机密性靠 `-enc-key-file`。
- 模板的「字面量不消耗输入位」是自定义约定，与正则的 `\d` 语义不同——文档和 CLI 帮助都写明，
  避免有人按正则直觉写模板。

### ADR-028：守卫做常量折叠判「恒真」，`strict` 是第二档而不是默认

**背景**：ADR-024 记的代价是「`DELETE FROM t WHERE 1=1` 与 `WHERE id='x'` 语法上一样，前者拦不住」。
这是可以判的：`1=1` 在语法上是常量表达式，折叠后恒真；`id='x'` 折叠不了，且钉住了主键。

**决定**：

1. 三级判定：`LevelWhole`（整表：`DROP TABLE`、无 `WHERE`、`WHERE` 折叠为恒真）、
   `LevelWide`（有 `WHERE` 但不足以限定到单行）、`LevelEmpty`（`WHERE false`，不会动任何行）。
2. `alwaysTrue` 递归折叠：`AND` 两侧都恒真才恒真，`OR` 任一侧恒真即恒真，`NOT` 取反，
   比较两个常量按 SQL 三值逻辑判（`NULL = NULL` 是 UNKNOWN，不恒真）。
   `isConstTrue` 只认字面量、参数缺失时的 `TRUE`/`FALSE` 与常量表达式——**含列、含子查询、
   含 `now()`/`random()`/`current_*` 的一律不当常量**（`id IS NOT NULL` 语义上恒真但需要 schema
   才知道，猜错方向会天天误报，宁可不判）。
3. `pinnedByID`：`id = <常量>`、`<常量> = id`、`id IN (<全常量>)`，且在 `AND` 链的任一侧即可
   （`id='x' AND status='y'` 仍是最多一行）。`OR`/`NOT` 下的主键条件**不算**钉死——
   `id='x' OR 1=1` 必须拦住，这是同一个函数里最容易被写错的地方，单测专门覆盖。
4. `-guard-strict` 默认 **false**：`WHERE status='paid'` 是正常的批量更新，默认要求确认头会把
   所有运维脚本打断；`LevelWide` 默认放行但**记审计**，需要更紧的窗口期再打开 strict。
5. 拒绝文案区分「would affect the whole table」与「may affect many rows」：前者是「这条一定会
   抹掉整表」，后者是「没限定主键，可能很多行」。含糊的文案会让运维不敢确认。

**代价**：

- 守卫是**防手滑**，不是权限系统：`WHERE created_at > '2000-01-01'` 看起来有范围、实际全表，
  常量折叠判不出来（时间是常量，但语义需要数据分布）。真正的边界要靠行策略。
- 主键识别依赖 `id` 这一约定（表的主键列名），不是从 schema 读主键：DDL 层没有把主键
  写进表元数据的稳定位置。这属于「能判的判、判不了的按严处理」，不影响安全性方向。
- 折叠在每次写语句上跑一遍语法树，成本可忽略（写语句不是热点）。

### ADR-029：列级权限按作用域解析归属，判不了就回退到全局列名

**背景**：ADR 之前列级判定是「语句里出现这个列名就拒绝」。`orders JOIN customers` 上禁了
`customers.phone`，`SELECT o.id, c.name` 会被误伤——因为 `id` 也是 `customers` 的列名。
误伤是「可见的」，但用户的对策是放宽策略，最后变成漏判。这比误伤本身更糟。

**决定**：

1. 新增 `sqlcore.ColumnRefsScoped`：遍历语句时维护作用域栈（表名 + 别名），每条列引用先按
   限定名（`c.phone`）解析到具体表；裸列名在当前作用域里看「声明了这一列的表」有几张。
2. 三态：`Exact`（唯一归属，按归属判定）、`Inexact`（判不了）、无命中。`Inexact` 的三种来源：
   别名歧义（同名表/同别名）、派生表与 CTE 的输出列、UNION 合并后的列、没有 schema 的裸语句。
3. `Inexact` 时**回退到全局列名求交**（保守：只要有任何一张表声明了这个列名且被禁，就拒绝）。
   方向必须是「宁可误伤」，因为另一侧是漏判。
4. 不做「猜」：派生表里 `SELECT id AS x` 的 `x` 不追到基表 `id`。追踪别名链要处理重命名、
   表达式、嵌套子查询，猜错的后果是「看起来精确、实际错误」，比保守判定更危险。

**代价**：

- 别名解析依赖语句里真的有 `FROM`/`JOIN` 子句；`INSERT INTO t (cols) VALUES (…)` 的列是
  插入目标列，按目标表判定（已单列处理）。
- 派生表/CTE/UNION 仍然保守，这些场景下同名不同表依旧可能误伤——但这是「判不了」的诚实结果，
  不是设计取舍。要精确就给基表加显式别名并用限定名引用。
- 每个语句多一次作用域遍历（只走列引用，不建全量 AST 副本），对执行时间无可见影响。

### ADR-030：RFC 3161 用标准库手写 DER/CMS，不做「自签时间戳」

**背景**：本地锚定只能证明「锚定文件没被单独改」。能连锚定文件一起重写的人，仍然可以伪造
一条自洽的时间线。要外部不可变时间，只有第三方时间戳（RFC 3161）。引入依赖违背「零依赖」，
用自签证书签时间戳则等于没有第三方——时间还是自己说的。

**决定**：

1. `internal/engine/tsa.go` 纯标准库实现：DER 编解码（`derTLV`/`derSeq`/`derSet`/`marshalOID`/
   `decodeOID`…）、`TimeStampReq` 构造、`TimeStampResp` 解析（`PKIStatus` 0/1 放行）、
   `SignedData` 里的 `signedAttrs` 重编码为 `SET` 后做 RSA PKCS#1 v1.5 / ECDSA 验签、
   `TSTInfo` 解析（imprint 算法与摘要比对、`genTime`）。
2. imprint 的对象是**锚定核心四项**（条数、链尾 mac、时间、上一条 mac）的规范化字节，
   不是整行：整行里含 `tsa_hash` 自己，会自指。
3. 写顺序：**先写 `.tsa` 再写锚定行**。反过来会出现「锚定行声称有时间戳、token 还没落盘」的
   窗口，崩在这里就永久缺一条 token；先写 token 最坏是多一个孤儿 token（校验时按行索引，孤儿不影响）。
4. TSA 不可达 → 锚定**失败**并记 stderr/审计，不写一条「没有时间戳但看起来正常」的锚定。
   静默降级会让「有 TSA」和「没配 TSA」在报告里长得一样。
5. `-audit-tsa-ca` 决定是否做信任链：给了就 `x509.Verify` 全链校验（必须 `ExtKeyUsageTimeStamping`，
   TSA 证书没有 ServerAuth），不给就只验签名自洽并在报告里标 `chain_ok:false`。
   报告把 `missing`（token 丢了）与 `chain_fails`（CA 不对）分成两个字段——实测中这两种混在一起
   排查了半天。
6. 不校验 CRL/OCSP：吊销查询需要额外的网络与缓存策略，用 `openssl ts -verify -crl_check` 补。

**代价**：

- 手写 DER 极易错（第一次把 `messageImprint` 长度算成 51，TSA 直接 400）。所以验收不只跑自己的
  解析器：把 token 包成 `TimeStampResp` 用 `openssl ts -reply -text` 打印 Message data，
  与本地 `sha256(anchorCore)` 逐字节比对；再用 `openssl cms -verify` 独立验一遍签名。
- 锚定与 TSA 变成强耦合：启用后 TSA 挂了库还能读写，但锚定停摆。这是「不静默降级」的直接代价。
- token 以 base64 行追加在 `<anchor>.tsa`，与锚定行按顺序对应；手工删行会导致错位，
  所以校验按 `tsa_hash` 索引而不是按行号。

### ADR-031：Raft 的 term 与投票必须「先落盘、再回话」，且落盘失败不授票

**背景**：审查报告指出选票只在内存里，`HandleVote` 回完 200 就算数。进程重启后 term 归零、
votedFor 清空，同一 term 可以投第二票——两个节点各自以为拿到多数，同一个 term 选出两个主。
这是 Raft 里唯一一条「挂了就永久不一致」的规则（Ongaro & Ousterhout, ATC'14, §5.4.2：
*persistent state must be updated on stable storage before responding to RPCs*）。

**决定**：

1. `internal/cluster/state.go`：`persistentState{Term, VotedFor}` 单独一个文件（`raft.state`），
   写入走 `tmp → write → fsync → rename → fsync(dir)`。rename 是原子的，目录 fsync 保证
   目录项本身掉电后还在（只 fsync 文件不 fsync 父目录，掉电可能回到「文件不存在」）。
2. `Config.StatePath`：多节点模式不给路径直接报错，不提供「无持久化的选举」这种降级。
   单机模式（不选举）不需要它。
3. `stepDownLocked` 返回 error：降级要改 term，就必须先把新 term 落盘；落盘失败只能把错误
   抛给调用方，不能「内存改了、磁盘没改」。
4. `HandleVote` 顺序固定为 `校验 → 落盘 → 改内存 → 回 200`。同一候选人在同一 term 重复请求
   返回已投的票（幂等），否则网络重传会把自己打成拒绝。落盘失败回 500 且不授票。
5. `runElection` 里自投也要落盘：自投同样消耗一个 term 的投票资格。
6. 启动时 `loadState` 读不出来（损坏、半写）就拒绝启动并报 `ErrNoStatePath` / 解析错误：
   term 不可信的多节点实例比不启动更危险。

**代价**：

- 每次授票多两次 fsync（文件 + 目录）。选举是低频事件（秒级），代价可以忽略；
  心跳不落盘，所以稳态没有额外开销。
- `raft.state` 与数据目录同机：换机器要连它一起搬，否则新机器会从 term=0 重新开始。

### ADR-032：WAL 半写截断到记录起点，MANIFEST 换完要 fsync 目录

**背景**：WAL 追加一半掉电，恢复时解析到半条记录。原实现把这段残缺尾巴当成「记录结束」，
后续追加会接在半条记录后面，整段 WAL 从那一刻起全部错位。MANIFEST 用 rename 替换，
但在 Windows 与某些文件系统上，rename 之后目录项没有 fsync 就掉电，可能回到旧文件或丢文件。

**决定**：

1. `wal.append` 记下 `start = w.off`；写失败（短写、`io.ErrShortWrite`、磁盘错）一律
   `Truncate(start)` 并把 `w.off` 回退到 `start`。**失败就当作这条记录从未出现**，
   而不是留一条长度对、内容缺的记录让恢复去猜。
2. 短写单独判：`n < len(buf)` 且没有 error 也算失败（`io.ErrShortWrite`）。
3. `manifest.persist`：`tmp → fsync → rename` 之后补 `syncDir(dir)`；Windows 上 `syncDir`
   直接返回 nil（`FlushFileBuffers` 对目录句柄不适用，Go 标准库也没有对应 syscall），
   这一条在 Windows 上是已知的能力边界，写在 USAGE 里而不是假装做了。
4. 测试用 `wal.writeHook` 注入「写到一半失败」，断言重启后能读到失败前的全部记录、
   且后续追加不再错位。

**代价**：

- 每条 WAL 记录失败都要 Truncate，Truncate 本身也可能失败——那说明磁盘已经不可信，
  此时置 `bgErr` 并把库切到只读（见 ADR-033），不重试写。
- 目录 fsync 在部分网络文件系统上很慢（NFS），这是正确性的必要开销。

### ADR-033：刷盘失败 → 背压 + 只读，不做「假成功」

**背景**：原 `flush` 在 imm（不可变 memtable）非空、正在刷盘的窗口里直接 `return nil`。
调用方（`Update`/`write`）据此认为数据已经落到 SST，实际上还在内存里；紧接着 `oldWal`
被关掉删掉，崩溃后这段数据永久丢失。这是审查报告里比「丢数据」更糟的一条：**它返回成功**。

**决定**：

1. 新增 `ErrBackpressure` / `ErrFlushPending`：imm 存在且还没刷完时，写请求**明确失败**
   并带退避（200ms 起翻倍，封顶 5s），而不是排队等（排队会让上层以为写成功了）。
2. `admitWriteLocked` 同时接进 `write()` 与 `Update()`：最初只接了 `write()`，
   SQL 的 `Update` 路径不受背压，实测仍然能在刷盘失败后继续写——这是必须两条入口都接的原因。
3. `flushImm` 失败置 `bgErr` + 退避 + `scheduleRetry`；`bgErr` 非空时所有写拒绝，
   读继续（读的是已落盘数据，不能因为写不进去就把库锁死）。
4. `oldWal` 不立即关删，先进 `retainWAL`，等 MANIFEST 成功记录新 SST 之后才关。
   顺序反了就是「SST 还没进 MANIFEST、WAL 已经没了」。
5. 可观测：`Stats` 增 `BgErr`/`FlushFails`/`CompactErr`/`RetainWAL`；`DB.Ready()` /
   `Engine.Ready()` / `Shards.Ready()`；`GET /v2/ready` 返回 503 + 原因，
   与 `/v2/metrics` 的「还在跑」区分开——负载均衡要的是「能不能收写」，不是「进程活着」。
6. `fail()` 把 `ErrBackpressure`/`ErrFlushPending`/`bgErr` 映射成 503（可重试），
   不映射成 500（客户端会当成永久错误）。

**代价**：

- 写入方必须处理 503 并重试；这对「一次写不成就丢」的脚本是行为变化。
- 刷盘持续失败时库进入「只读」而不是「继续接受写」：可用性换一致性，方向与 RocksDB 的
  `bg_error` 处理一致。

### ADR-034：版本与墓碑回收——三个开关，缺一个就会「删了又活」或「永远收不掉」

**背景**：MVCC 只增不减：每个 key 的每个版本都留在 SST 里，墓碑永远不丢。长时间跑下来
磁盘只涨不跌，而且「删掉的数据」在更底层复活（旧版本没有墓碑压着，扫到就出来了）。

**决定**（`internal/arc/gc.go`，参数 `-keep-versions` 默认 3、`-history` 默认 24h）：

1. **保留窗口**：数据版本 `ts < Cut` 且该 key 已经见过 `Keep` 个更新的版本才丢；
   最底层（Bottom）`Keep` 强为 1。`-history 0` 表示不保留历史（`-1`），
   `-history 24h` 是默认：`GET /v2/changes?since=` 与历史读要在这个窗口内可用。
2. **墓碑**：`Bottom && ts <= Cut` 才丢。非最底层丢墓碑，会让更底层的旧值重新可见。
3. **删掉的数据不复活**：同一次压实里，若某 key 的墓碑被丢弃，`seen == 0`（后面没有更新版本）
   时把该 key 后续所有版本一并标 `dead` 丢弃。只丢墓碑不丢后面的旧版本，等于把人删掉的数据还回去。
4. **在途消费者钉住回收**：`NoteChangesCursor(who, ts)` 记 10 分钟有效的增量消费者水位，
   `cut = min(时间窗口换算的 ts, 消费者水位)`。`Engine.Export` 自动登记。没有这一条，
   正在追 `/v2/changes` 的消费者会拿到 400 `history_unavailable`——把回收做成「把读者踢掉」。
5. **最底层自回收**：普通压实不再碰最底层文件（否则每次压实都要重写全库），
   改由 `compactBottom` 每分钟一次原地重写最底层，把该丢的墓碑/旧版本真正抹掉。
   `compactTo` 支持 `target == lvl` 的原地重写，替换时必须整层替换
   （`d.levels[lvl] = append(kept, newFiles...)`），否则旧文件被删但仍在层里 → 「file already closed」。
6. **切分点在「写当前行之前」判断**：`if w != nil && key != last && w.off+len >= target { finish() }`。
   写成「写完再判断」时，`finish()` 用 `last` 当 largest，会把下一个 key 写进当前 SST 的边界，
   重开后随机丢 key（实测 `TestReopenAfterCompaction` k00571 lost）。同一个 key 的多个版本
   必须落在同一个 SST 里，否则版本顺序在跨文件时不再单调。
7. **历史可用性显式报错**：`manifest.EarliestTs` 持久化；`Snapshot.checkHistory()` 在
   Get/Scan/GetVersioned 检查 `ts < earliest` → `ErrHistoryUnavailable`；
   `GET /v2/changes?since=` 越界返回 400 `history_unavailable`，不再静默少数据。
8. **`reclaimPointLocked` 用 `cut < EarliestTs` 判「无进展」**：用 `<=` 会让新下沉的墓碑
   永远等不到下一次回收（实测踩过）。

**代价**：

- 最底层每分钟一次全量重写：大库上这一分钟会有持续的写放大。用「只重写含墓碑/过期版本的文件」
  可以更省，但要维护每个文件的墓碑计数，收益不如先做对。
- `-history` 窗口之外的读会报错：这是把「静默返回少一条」换成「明确告诉你不可用」，
  调用方需要处理这个 400。

### ADR-035：跨分片批写强制幂等 token + 常驻补偿泵；未完成期读阻塞

**背景**：跨分片批写在「第一片已提交、第二片失败」后，原实现只在启动时 `recoverTx` 重试一次，
失败就 `log.Fatal`。进程一起就死，等于整个库因为一笔半成品交易不可用；不重试则永远缺一半。

**决定**：

1. **`#tx|` 记录 + 强制 `idem`**：跨分片批写必须带幂等 token（空 → `ErrInvalid`，文案说明为什么）。
   没有 token 就没有「重放安全」，补偿泵重放会写出重复行。
2. `txIDFromToken(token) = sha256(token)[:16]`：重放的键固定，重复执行覆盖同一条记录。
3. 启动时 `recoverTx` 失败**不再致命**：置 `pending` 交给常驻泵。`startPump` 在 `Open` 里拉起、
   `Close` 先停泵。退避 500ms 起翻倍封顶 10s，有活干 50ms、空闲 2s。
4. **未完成期读阻塞**：`awaitTx()` 接进 14 个读路径（GetRecord/GetRecordAt/ListRecords/
   QueryByField/ListPage*/QueryOrdered*/Count*/SearchVectors）。`pending == 0` 时零成本（一个原子读）。
   读到半成品然后报「查不到」比直接告诉你「有笔事务没完成」更糟。
5. `Shards.Ready()` 里 `pending > 0` 返回 `ErrTxPending`；`/v2/ready` 503 + `Retry-After: 1`；
   `Shards.TxPending()` 供观测。

**代价**：

- 跨分片批写的调用方必须生成 token 并保证重试时用同一个（否则重放不幂等）。
- 一笔卡住的事务会让整个分片集群的读返回 503，直到泵把它补完或人工介入。方向是
  「宁可明确不可用，也不返回半成品数据」。

### ADR-036：跨表原子只做「同分片单事务」，跨分片明确拒绝；RR/串行化在分片库不支持

**背景**：审查报告认为「跨表原子必须 2PC」。这个判断不对：单分片内所有表共用一个 `arc.DB`
（同一个 WAL、同一个版本号），一次 `arc.Update` 就是真原子，不需要 2PC。真正做不到的是
**跨分片**——那需要跨节点提交协议与崩溃恢复，不是这一版能正确交付的东西。

**决定**：

1. `engine.TableOp{Table, Op, Expect}` + `Engine.BatchMulti`：一次 `arc.Update` 覆盖多表，
   逐条 `condActual` 校验 `Expect`（CAS），任何一条不满足整笔回滚。
2. `shard.BatchMulti` 按 `shardIndex` 分组：落单分片 → 委托该分片 `engine.BatchMulti`（真原子）；
   跨分片 → 返回 `ErrCrossShardTx`，**明确拒绝**，不做「逐片提交 + 事后补偿」那种半原子。
3. `sqlcore` 的跨表事务优先走 `BatchMulti`；兜底分支返回明确错误而不是逐表 `Batch` 静默降级。
   `PolicyStore` 显式转发 `BatchMulti`/`SnapshotConsistent`（内嵌接口不会提升这两个方法，
   漏了会让带策略的会话「看起来支持、实际降级」）。
4. `Engine.SnapshotConsistent()=true`、`Shards.SnapshotConsistent()=false`；`beginTx` 在
   REPEATABLE READ / SERIALIZABLE 时先问一致性，分片库直接报
   `not supported on a sharded database`。分片库的多片快照不是同一时刻的，声称 RR 就是撒谎。

**代价**：

- 分片库上 `REPEATABLE READ` / `SERIALIZABLE` 不可用（`READ COMMITTED` 可用），跨分片跨表事务
  不可用。这两条写进 USAGE 的「边界」里，并在错误码上区分开（400/409 而不是 500）。
- 要真跨分片原子，需要的是「单分片改名册 + 两阶段提交 + 决议持久化」，属于下一个版本的工作量。

### ADR-037：读路径不产生写、写栅栏落在事务临界区、大表遍历一律流式

**背景**：三个中低风险项，共同点是「小表看不出问题、大表或高并发下才爆」。

**决定**：

1. **读不写**：`KeyInfo` 原先在过期判定时顺手 `Put` 一个墓碑（读操作产生写，读鉴权失败还会
   把 memtable 填满）。改为只判不写；`IssueSessionKey` 写 `#auth` 与 TTL 元数据，
   `SweepExpired` 按 `#auth` 分支把 `#auth|`、`#sess|owner|hash` 与两份元数据一起删。
   测试断言「过期后连续 5 次 `KeyInfo` 不产生任何写入，`LastTs` 不变」。
2. **写栅栏下沉**：`engine.SetWriteGuard` 在 `mutateG`/`BatchMulti` 的 `arc.Update` 闭包首行
   检查（已在 arc 写锁内），`Shards.SetWriteGuard` 广播到各分片，`api2` 映射
   `ErrNotLeader` → 409 `not_leader`。栅栏**只有这一处**：`arc.Options.WriteGuard` 曾有同名字段
   且只在 arc 自己的测试里被设置，生产代码零引用——复审时删除（见 ADR-037a）。
   关键细节：**副本重放（`ApplyChange`）必须走非栅栏路径**，否则从节点永远收不到主的数据
   （实测 merge 报 "this node is not the leader"）。
3. **返回拷贝**：`Snapshot.GetVersioned` 与 `sstReader.getV` 返回 `append([]byte(nil), v...)`。
   块缓存里的切片外泄会给调用方一个「下次压实就变」的缓冲区。
4. **流式遍历**：`scanPrefixStream`（每页 N 条，下一页从 `lastKey+"\x00"` 起）替换
   `Scan(prefix, end, 0)`。用在 `restoreCollection`（向量集合重建）与 `ReindexTable`
   （二级索引重建）。`ReindexTable` 不再攒整表文档，只留「目标索引键集合」，
   最后用 `WriteBatchNils` 一次事务提交（原子，不出现「新键已写、旧键还在」的重复窗口）。
   测试用 `debug.SetGCPercent(10)` + 采样堆峰值证明：1000 行 × 32KB（整表 32MB）的表重建
   期间峰值增长远小于整表正文；把分页换回只按条数的 `ListPage`，同一条用例稳定失败
   （+45MB）。只按条数分页挡不住大正文表，这一层由 ADR-039 的字节预算补上。

**代价**：

- `-1` 关闭块缓存后重建索引会明显变慢（每次都要从磁盘解块）。
- 已知内存下限：`restoreCollection` 仍持有「存活 id 集合」（短字符串），百万级约几十 MB；
  要再省就得把 IDs 也流式化，收益递减。

### ADR-038：跨表事务必须同样过策略；语句在执行器之前被拒也要标脏事务

**背景**（复审发现，0.20.0 内部）：`PolicyStore` 给单表写包了行/列策略校验，而跨表事务的
`BatchMulti` 直接透传到底层——两条 INSERT 放进同一个 `BEGIN…COMMIT`，就绕开了单表写要过的
`Put`/`Batch` 校验。这不是「校验覆盖不全」，是**换了一条提交路径就把安全边界跳过了**。

同一轮还发现事务语义分裂：行策略拒绝发生在 SQL 执行器里（语句报错 → 事务 `failed`），
而列策略与 DDL 守卫拒绝发生在 api2 的 `guardSQL`（语句没进执行器）→ 事务不知道自己该失败，
同一事务里先前的写照常 COMMIT。实测：写 `note` 成功、写被禁列 `card_no` 得到 403、
`COMMIT` 返回 200 且 `note` 已落库。

**决定**：

1. `CheckWrite(table, id, doc)` 成为策略校验的**唯一入口**（`doc==nil` 表示删除，先 `Get`
   确认这行可见再判行策略），`Put`/`Batch`/`BatchMulti` 全部复用它，不允许任何写入路径自带一套。
2. `BatchMulti` **先判能力、再校验**。原来把「策略拒绝」报成 `supported=false` + `err`，
   而 `sqlcore/tx.go` 的 commit 先看 `supported` 再谈 `err`，于是错误被吞、落到逐表兜底分支
   ——校验写了但等于没写。commit 与 BatchMulti 两端都改成「错误优先」。
3. `Session.write` 在**进事务缓冲之前**校验：越权 INSERT 必须当场失败，不能先回成功、
   到 COMMIT 才失败（调用方可能已经把「插入成功」写进业务日志）。
4. api2 的两条拒绝路径（`guardSQL`、`guardDanger`）在返回 403 前调用 `Session.Abort()`，
   把事务标脏：与 SQL 层报错同义——后续语句拒绝、COMMIT 报错、只能 ROLLBACK。
   语义取「整笔回滚」而不是「语句级拒绝」，因为调用方拿到的只有 403，无法判断前面几条是否已生效。

**代价**：事务里一次越权尝试会让整笔作废，调用方必须重做（PG 的行为也是这样）。

**测试**：`TestBatchMultiHonorsRowPolicy`、`TestBatchMultiHonorsColumnPolicy`（后者第一条写
合规列、第二条写掩码列，断言 INSERT 报错 + COMMIT 失败 + 表里无数据）、
`TestAbortMarksTransactionFailed`；真机 9724 上按行策略/列策略/DDL 守卫三组各跑一遍
「越权即整笔回滚」，并验证纯合规事务仍能提交。

### ADR-039：分页必须按字节限流，且预算要传到库层

**背景**（复审发现，0.20.0 内部）：`ReindexTable` 用 `ListPage(…, 1000)` 翻页，页大小只受
条数约束。1000 行 × 32KB 正文就是一页 32MB；实测整表 32MB 的表重建期间堆峰值 +45MB。
更关键的是 `Snapshot.Scan` 在返回前就 `append([]byte(nil), e.v...)` 逐条复制 value，
所以在 engine 层「拿到结果再截断」根本来不及——内存已经分配完了。

**决定**：

1. `Snapshot.ScanBudget(start, end, limit, maxBytes)`：库层边归并边累计 value 字节，
   到预算就收尾；**至少返回一条**，否则调用方没有推进游标、会死循环。`Scan` 委托
   `ScanBudget(…, 0)`，语义不变。
2. `Engine.listPageBudget(table, after, limit, maxBytes)`：条数与字节双重约束，
   预算按「已用字节」逐轮透传给 `ScanBudget`。`ReindexTable` 用 2MB 预算。
3. 用户 API 的 `ListPage` 仍只按条数（`limit` 是调用方明确要的条数，缩小它会改变契约），
   所以这条只覆盖管理类全表遍历；服务端的响应聚合仍需调用方按 `limit` 自行控制。

**代价**：一页返回的行数变得不确定（大行更少），依赖「一次拿满 1000 条」的管理代码需要按
`More`/游标循环，不能假设页大小。`ReindexTable` 已经是循环写法。

**测试**：`TestListPageBudgetByBytes`（预算 64KB、每行 8KB → 一页最多 8 行，且翻页能读全 40 行）；
`TestReindexTableStreamingMemory` 加反向验证——把分页换回 `ListPage`、或把 `ScanBudget`
换回 `Scan`（预算不传库层），用例都稳定失败。

### ADR-040：回收必须留下历史窗口边界那一版

**背景**（外部审计 P0）：`writeOutputGC` 的丢弃规则是「从最新往下数，超过 `Keep` 就丢」。
`Keep` 的含义本来是「每个窗口之外的老版本各留几份」，实现却把 `ts >= Cut` 的新版本也计入配额，
于是只要新版本够多，**最新一个 `ts < Cut` 的版本（边界版本）就会被丢掉**。而 `EarliestTs`
被置为 `Cut`，读路径只拦 `ts < EarliestTs`，`ts == EarliestTs` 的读被放行、却恰好需要那个
已被丢掉的版本 → 返回 `arc: key not found`。

这是**错答案而不是报错**：没有 `history_unavailable`，调用方拿到的是「这个键不存在」。
实测（`Window=200ms`、`Keep=3`）：ts=1 写 v1，ts=10/11/12 写 v2/v3/v4，`EarliestTs=9`，
`read at ts=9` 返回 key not found（期望 v1）。触发条件是「长事务 + 热点键」，
不需要窗口跑满 24 小时——1 小时前开的事务、键在这期间被改 3 次就能踩中。

**决定**：

1. 配额只数 `ts < Cut` 的已保留版本（`oldSeen`），`quota = keep - 1`（`keep<1` 时按 1）——
   留下边界版本，其余按配额丢。
2. 边界版本存在时，`EarliestTs` 才能推进到 `Cut`；边界版本就是 `ts == EarliestTs` 的那一版，
   读路径的「`ts < EarliestTs` 才拒绝」与本条正好对齐。

**代价**：每个键在窗口外最少保留 1 个版本（而不是 0 个），空间略增；这是让历史读语义成立的
最低成本。

**测试**：`TestReclaimKeepsHistoryBoundaryVersion`——手工注入 `tsSample{Ts:9}` 把 Cut 钉在 9，
断言 `EarliestTs()==9`、`NewSnapshotAt(9)` 返回 v5、`NewSnapshotAt(4)` 报 `ErrHistoryUnavailable`；
反向验证（改回 `seen >= keep`）稳定失败。

### ADR-041：WAL 中段损坏拒绝启动，只有尾部残写才截断

**背景**（外部审计 P1）：`replayWAL` 遇到坏记录就 `break`，之后无条件
`os.Truncate(path, good)`。于是**中段**损坏被当成「上次写到一半崩了」，坏点之后所有已提交
记录被静默删掉，且没有任何日志。实测：第 2 条记录翻 1 个字节后 `Open` 成功、
`lastTs` 从 3 变成 1、两条已提交记录消失，日志里一句话都没有。

**决定**：

1. 回放遇到坏记录时先记原因（`short`/`crc`/`decode`），再用 `hasIntactRecordAfter`
   从坏点往后逐字节滑动探测：要求长度合法 + CRC 通过 + `decodeBatch` 成功
   （加密库先解密再验，因为 CRC 覆盖的是密文）。
2. 坏点之后**存在**完整记录 → 中段损坏，返回 `ErrWALCorrupt` 拒绝启动，错误文案给出坏点与
   后续完整记录的偏移，指明「备份后人工截掉 [X,Y) 或从备份恢复」。
3. 坏点之后**没有**完整记录 → 尾部残写，截断；CRC/decode 失败留一行日志（该条提交可能已丢失），
   `short`（写到一半）静默。
4. 新增包级 `var logf = log.Printf`，让测试可以断言「确实留了痕」。

**取舍**：中段损坏不再「自动修复」。自动截断会静默吞掉已提交数据，而数据库没有资格替用户
决定「这几条记录不重要」——宁可拒绝启动、把选择权交给人。

**测试**：`TestWALMidFileCorruptionRefusesStartup`（翻第 2 条 1 字节 → `ErrWALCorrupt` 且文件
大小不变）、`TestWALTailChecksumFailureIsLogged`（只坏最后一条 → 截断到 ts=1 且日志有输出）；
既有 `TestWALPartialWriteIsTruncated`、`TestWALReplayTruncatesTailOnly` 保持通过。反向验证
（把「坏点之后有完整记录」的条件短路成 false）失败。

### ADR-042：跨片事务重放按当前路由重算，pending 期间拒绝 Reshard

**背景**（外部审计 P1）：`txRecord.Groups[].Shard` 存的是**分片编号**，`applyTxRecord` 直接
`s.engines[g.Shard].Batch(...)`。而 `Reshard` 会改变 `shardIndexFor` 的映射：pending 期间
改分片数，补偿重放就写到「读路径不会去查」的片上——`GetRecord` 查不到，pending 已清零、
`/v2/ready` 转绿，数据静默错位。

**决定**：

1. `txGroup.Shard` 只保留做「读旧记录」的兼容（`json:"shard,omitempty"`，注释写明重放一律
   按当前路由重算），`batchCrossShard` 不再写片号。
2. `applyTxRecord` 把全部 group 的 Ops 摊平，按 `shardIndex(table, id)` **重新分桶**，
   排序后逐片 `Batch`，幂等键带上分片序号（`rec.ID+"#"+i`）。
3. `Reshard` 在持有屏障写锁后检查 `TxPending()`：还有未补完的跨片事务就返回
   `engine.ErrConflict`，要求等补偿完成（或先修好故障分片）。

**代价**：分片数改动的窗口更窄（必须没有 in-flight 跨片事务）。这是正确的代价：错位数据比
「改分片要等一下」严重得多。

**测试**：`TestTxReplayFollowsCurrentRoutingAfterReshard`（构造旧格式记录 → `Reshard(3)` →
重放后 `GetRecord` 能读到且值正确，并断言落在新路由的片上）、
`TestReshardRefusesWhileTxPending`（`setPending(1)` 后 Reshard 报 `ErrConflict`、分片数不变）。
反向验证（改回 `rec.Groups[0].Shard`）失败并复现「key not found」。

### ADR-043：主节点必须有租约与预投票，失联即下台

**背景**（外部审计 P1）：`loop()` 的 leader 分支每 tick 只刷新 `lastHeartbeat` 并广播心跳，
`broadcastHeartbeat` 内部 `_ = ok`，从不统计有多少节点认这个任期；`IsLeader()` 只看 `role`。
被网络隔离的主节点会无限期自认主——写进来、单边提交、与多数派分叉。

**决定**：

1. **租约**：`broadcastHeartbeat(term)` 返回「认可本任期的节点数（含自己）」。达到多数派就刷新
   `lastQuorumAt`；否则超过 `LeaseTimeout`（默认 `2 × ElectionTimeout`）就 `resignLocked`。
   任期不变（不是 `stepDown`），内存先置 follower、清 leader，再尽力落盘；**落盘失败也要下台**
   ——继续当主的风险远大于「重启后可能又以为自己是主」。
2. **预投票（PreVote）**：`runElection` 分两阶段——先用 `term+1` 收集预投票（不推进 term、
   不落盘），拿不到多数就重置计时器返回；拿到多数才推进 term、落盘自投、正式拉票。
   预投票分支**不改任何状态**，且刻意不看 `votedFor`：按 `votedFor` 拒绝会让「主崩溃后残存的
   两个节点」互相拒绝，永远选不出新主（实测 `TestLeaderFailoverAfterCrash` 超时）。
3. **选举截止时间与 `lastHeartbeat` 分离**：新增 `electionDeadline` 与
   `resetElectionTimerLocked()`。原来 `runElection` 一开头就写 `lastHeartbeat`，节点会把自己
   算成「刚收到心跳」而拒绝别人的预投票。
4. `Status` 暴露 `last_quorum`/`lease_lost`/`lease_error`，运维能区分「从没当过主」和「当过又丢了」。

**测试**：`TestLeaderResignsWithoutQuorum`（选出主后关掉另两个 → `!IsLeader()`、
`LeaseLost>0`、`LeaseErr!=""`）、`TestIsolatedNodeDoesNotInflateTerm`（两个不可达 peers，
600ms 后 `!IsLeader()` 且 `Term()<=1`）。反向验证：租约条件短路、预投票短路，两个用例分别失败。

### ADR-044：分片库的变更流用「每片游标 + 轮次快照」，拒绝全局 since

**背景**（外部审计 P2）：分片模式下 `/v2/changes` 固定返回 501，副本无法从分片库增量同步，
而文档没声明。根因不是「没实现」而是**语义不成立**：各分片的 ts 空间独立，一个全局 `since`
会把 ts 落后的分片整个滤掉——给出去的就是漏数据的增量流。

**决定**：

1. `Shards.Export(after, limit, cursors, round)`：
   - `cursors[i]` = 第 i 片已同步到的 ts；
   - `after == ""` 时快照各片 `LastTs` 作为本轮 `round`（客户端回传同长度 `round` 则沿用）；
   - 每片 `e.Export(cursors[i], after, limit)`，合并后按 Key 升序，`RawCount` 是截断前总数；
   - `MaxTs` 返回 0——分片库没有全局 ts，绝不给出一个会被当成推进依据的值。
2. HTTP 层：`cursors`/`round` 用 `"i:ts,i:ts"` 形式传递，响应带 `sharded:true`。
   带非零 `since` 且没带 `cursors` 的请求**直接 400**，错误文案让调用方改用游标：
   静默给一份漏数据的结果，比拒绝更糟。
3. 轮次语义：`after` 从空扫到末尾（`raw_count < limit`）才算一轮结束，此时 cursors 整体推进到
   `round`；轮次中途只翻 key 游标、不推进 ts，避免「ts 更大但 key 更小」的更新被漏掉。
4. `cmd/replica` 的 state 增加 `cursors`/`round`，按上述语义推进；单库模式行为不变。

**代价**：分片库的副本同步协议多两个字段，且首轮必然全量；`since` 语义在分片库不可用
（明确报错，不再静默 501）。轮次结束前副本可能多次读到同一个键的不同版本，这是幂等应用的前提。

**测试**：`TestReplicaSyncsFromShardedUpstream`（60 条 + limit 23 → 多批多轮收敛，增量后再同步、
总数正确且 cursors 已推进）、`TestShardedChangesRejectsGlobalSince`（`since=42` → 400，`since=0` → 200）。

### ADR-045：fsync 失败即进只读，并把二义性说清楚

**背景**（外部审计 P2）：`commit` 里 `w.syncAt(target)` 失败只把错误返回给调用方，数据已经
`applyOps` 进内存表（对读可见），`bgErr` 没设，后续写入照常接受。调用方看到错误会以为
「这条没写进去」，可它已经能被读到；继续写又让「哪些提交真的落了盘」彻底无法界定。

**决定**：

1. fsync 失败 → 置 `syncErr`、`syncFails++`，返回 `ErrWALSyncFailed`，错误文案写明
   「this commit is visible to readers but not confirmed durable; the engine now rejects
   writes until restart」。调用方至少知道自己在二义状态里。
2. `admitWriteLocked` 检查 `syncErr` → 拒绝写；`Ready()` 返回它（`/v2/ready` 503）；
   api2 映射成 `503 storage` 类的 `wal_sync_failed`。
3. **不自动恢复**：一次 fsync 失败之后文件状态不可知，重启靠 WAL 回放决定真相。
   「盘恢复了就继续写」会把不可知区间留在库里。
4. 指标：`Stats().SyncErr`/`SyncFails` → `/v2/metrics` 输出
   `lidb_wal_sync_fails_total`、`lidb_wal_error`，`/v2/stats` 输出 `wal_error`/`wal_sync_fails`。

**代价**：一次 fsync 抖动就要重启（运维成本）。用「重启」换「提交持久性可界定」，
在数据库里没有第二种选择；代价靠指标与错误文案让运维一眼看出该做什么。

**测试**：`TestWALSyncFailureMakesWritesAmbiguousThenReadOnly`（注入 fsync 失败 → 返回
`ErrWALSyncFailed` 且错误文案含 visible/durable；读得到新值（二义性被钉住）；清掉注入后仍拒写；
`Ready`/`Stats` 反映只读；重启后恢复可写）。反向验证（短路 `admitWriteLocked` 的检查）失败。

---

## ADR-046：在线一致快照用「刷盘边界」当时间点，WAL 不进快照

**背景**：三类业务（电商、论坛、在线笔记）都是 7×24，冷备要停服务等于不可用。
0.20.0 的备份口径是「停服务拷目录」，运维只能在夜里做，RPO 也说不清。

**做法**：`arc.DB.SnapshotTo(dst)` 导出 `MANIFEST` + 它引用的那批不可变 SST。

**关键决定**：

1. **停写一小段拿边界**：持 `flushMu` + `writeMu`，把积压的 `imm` 逐个刷掉，再换下 `mem`
   刷掉，然后取 `lastFlushedTs` 当快照点。停写时长 = 刷一两次内存表（实测生产库 169ms 全程，
   其中停写占比极小），换来的是边界**精确**等于「最后一条已全部落进 SST 的写入」。
2. **WAL 不进快照**。WAL 里是快照点之后的写，带进去就是「新旧混合」的库。
   代价是快照内容只到边界，边界之后的写不在里面——这正是「按时刻备份」的定义。
3. **`MANIFEST` 按快照内容重新生成，不照抄**。源库 `MANIFEST` 的 `LastTs` 是滚动前进的写时钟，
   直接拷过去会让副本**自称**包含还没写入的行（实测：副本 `last_ts=212`，内容只到 211）。
   生成版本把 `LastTs` 钉在边界上，副本的「自称」与「实物」一致。
4. **先读 `lastFlushedTs` 而不是 `man.LastTs`**：后者在复制 SST 的整个过程中还在前进。
5. **目标目录必须为空**（`ErrSnapshotDestNotEmpty`）。覆盖一份旧备份等于同时毁掉新旧两份。

**踩到的坑（都留了测试）**：
- 一次 `flush(true)` 只处理一张内存表。进来时 `imm` 非空的话它先刷 `imm`，`mem` 里更新的写
  仍只在 WAL —— 边界会停在旧值上。实测漏了 shard 0 的 43 条写（副本自称 ts=2、活库 45）。
  修法是循环刷到 `imm == nil && mem.size() == 0`，并且整段持 `writeMu`，让写不进来插队。
- 分片备份不能套用单库的目录形状：生产库是「旧布局」（单库直接开在根目录），
  若快照写成 `shard-00/`，恢复出来的是一份**空库**而不是报错。所以布局由快照目录本身决定
  （有 `shard-00/` 才是分片），并用「每片序号必须相等」把它锁死。

**分片的一致性口径**：逐片一个时间点，全库不同一瞬。安全的前提是跨分片原子提交被拒绝
（ADR-042），因此不存在被切一半的事务。**若将来引入跨分片事务，必须改成全局停写**——
注释与本节都留在这里。

**测试**：`internal/arc/snapshot_test.go`（往返、写负载下的边界、非空目标拒绝、缺 MANIFEST、
加密副本不泄明文且换钥打不开）；`internal/shard/snapshot_test.go`（3 片往返、写负载下
「边界前的写一条不少」、旧布局不产生 `shard-00/`）。

---

## ADR-047：集群模式无复制，默认拒绝启动

**事实**（读代码 + 真机实测）：`internal/cluster` 只有 vote/heartbeat/status 与 `/v2/merge`
接收端，**没有任何推送方**；`-peers` 之间不传 WAL、不传 SST。实测三节点 9740-9742：
leader 上写 50 条全部 200，两个 follower `last_ts` 仍为 2、`sst=0`；`kill -9` leader 后
n3 当选，**50 条已确认写入 100% 丢失**，新主 `SELECT COUNT(*)` 报 `table does not exist`。

**决定**：`-peers` 非空且未给 `-allow-no-replication` 时**拒绝启动**，`log.Fatalf` 里写清
「会丢主上全部已确认写入（实测 50/50）」「这个模式只适合手动切换的热备」「要真备库用
单机主库 + replica」。`/v2/cluster/status` 固定回报 `"replication":"none"`、`"ha_safe":false`。

**为什么是拒绝启动而不是打日志**：丢数据这件事必须「响」。会自动选主的集群最容易被当成 HA
直接上生产，而它的失败形态恰好是静默的（新主起来了、还能写、只是数据没了）。宁可不启动。

**代价**：升级到 0.21.0 的既有集群部署必须加一个参数才能起。这是有意的：让人在加参数那一刻
读到这句话。

## ADR-048：复制用物理 WAL，不用 LWW 合并（0.22.0）

**背景**：0.21.0 把「`-peers` 没有数据复制」做成了启动即拦，缺口变成「要有真的复制」。
仓库里已有两条旁路：`/v2/changes`（拉）+ `/v2/merge`（推），冲突按 `(ts, origin)` LWW 合并。

**决策**：新增 WAL 流复制，从库按主库的 ts **严格连续**落盘；不复用 LWW 合并。

**依据**：
- LWW 合并依赖各节点墙钟，且合并是**按键**的、不是按提交的。一次跨表事务推到从库只能逐条落，
  中间态可见；故障切换时「哪些事务完整」无法界定。
- 物理复制的不变式只有一句：**从库的 (ts, 数据) 与主库逐条相同**。因此提升之后不需要转换、
  不需要「先追平再切」的人工判断——这正是 HA 想要的。
- 代价：从库的格式必须与主库同版本（跨大版本升级仍要用 `./replica` 的逻辑复制）。这个代价可以接受：
  HA 的前提本来就是同构。

**契约（写在 `internal/arc/repl.go` 文件头，也是错误语义的来源）**：
- 主库按 ts 升序吐记录，每条 = 一次提交；
- 从库应用必须 `ts == LastTs+1`，否则 `ErrReplGap`，**绝不跳过去接着应用**；
- 从库拒绝本地写（`ErrReadOnlyReplica`），apply 路径绕开这道闸；
- 拉不到（那段 WAL 已被回收）返回 410，从库视为致命并退出，要求重新 bootstrap。

**被这条决策否掉的替代方案**：
- 「让从库只读 + 定时全量快照」：切换时最多丢一个快照间隔，且每次快照是 O(数据量)。
- 「同步写 + 广播推送」：主库要维护 N 个长连接与背压，故障域从「从库」扩大成「主库的写路径」。

## ADR-049：复制槽与 WAL 保留（0.22.0）

**问题**：主库什么时候可以删旧 WAL？
**决策**：每个从库一个槽（`id -> {ts, seen}`），落盘 `repl.slots`；`Floor()` = 活跃槽的最小 ts；
删 WAL 只在「文件内的最大 ts <= Floor」时发生。分片模式取所有片的最小值。

**依据**：
- 槽不落盘，主库重启就会把从库还要的段删掉 → 从库只能重建（原本几分钟的落后变成一次全量）。
- `Floor()` 只算活跃槽（`-repl-stale-after` 内上报过）：否则一个退役/长期离线的从库会把 WAL
  永久钉住，磁盘写满是**必然**的（不是可能）。
- 判断按文件内最大 ts、不做段内精确裁剪：宁可多留一段（多占磁盘），也不让从库报 gap。

**实现过程中被实测揪出来的两个反向 bug**（都在提交前修掉，并留了回归测试）：
1. `floor == 0`（**没有**任何槽）时被判成「全都留着」——语义正好反了。
   结果：不开复制的实例 WAL 永不回收。修法是 `mustRetainWAL(maxTs, floor) = floor > 0 && maxTs > floor`，
   并用 `TestWALReclaimedWithoutSlots`（400 条写完，WAL 文件 ≤ 2 个）钉住。
2. 事务路径（`Update`，也就是 SQL 写走的路径）漏调 `SyncAck`：半同步对 SQL 写**完全无效**。
   修法是把 `SyncAck` 加到 `Update` 的提交尾部，与 `write()` 同一文案；
   `TestSyncAckBlocksCommit` 先用 `PutRecord`（事务路径）验证写会被挡住。

## ADR-050：半同步的失败语义是「明确失败」，不是阻塞或降级（0.22.0）

**决策**：`-repl-sync N` 时，提交在本地持久化之后等 N 个副本确认，超时（`-repl-sync-timeout`）
返回 `ErrReplicaAckTimeout`，错误文案明确写出「这条提交已持久化且可读，重试会写两次」。

**依据**：
- 三个选项里，「等到死」让可用性归零（从库挂了主库也不能写，等于退化成一个更差的单机）；
  「超时后静默按异步继续」是**降级且沉默**——调用方以为数据在两个节点上，其实只有一个。
- 剩下唯一诚实的选项：把「没确认」这件事报出来，让调用方自己决定（重试前先查
  `/v2/repl/status`，或按幂等键去重）。

**代价与缓解**：写延迟从 ~1ms 涨到「一次往返」。缓解手段是复制端点的长轮询
（`-repl-hold`，默认 1s）：从库追平后请求挂在主库，下一次提交立刻返回。
实测同一套配置，长轮询关闭时每笔半同步写 200ms（=从库轮询间隔），打开后 13ms。

**启动闸门**：`-repl-sync N` 且**从未有从库注册过槽**时拒绝启动。
判据用 `Registered()` 而不是 `Active()`：主库停机超过 `-repl-stale-after` 后重启，
从库此刻必然还没连上，用 `Active()` 会把正常重启锁死（闸门自己变成故障）。

## ADR-051：从库身份标记与 promote（0.22.0）

**决策**：从库启动时在数据目录写 `replica.state`；没有 `-replica-of` 也没有 `-promote` 时，
只要这个文件存在就**拒绝启动**。`lidbctl promote -dir` 先抢一次独占打开（确认没有进程在服务），
再删标记。

**依据**：双主（两侧各写一份）是这类系统最贵的故障：事后无法自动合并，只能选一侧丢数据。
把它做成启动即拦，成本是一行命令，收益是「不可能因为忘记参数而双写」。
`promote` 先抢独占的原因：直接删文件等于允许「老主库还在写、新主库已经接管」。

## ADR-052：从库落盘按「批」而不是按「条」，但一条都不跳过（0.22.1）

**问题**：0.22.0 的 `ApplyReplicated` 对每条复制记录单独 `syncAt`。功能正确，吞吐错得离谱：
实测从库追平约 1000 行/秒，主库能写 7000+ 行/秒，落后时越追越远，从库永远回不到同步点——
这不是「慢」，而是「这个从库永远不会变成可切换的主库」。

**决策**：一次拉取到的整批记录，先整批 append 到 WAL，再**一次** `syncAt`，然后整批 apply 到内存表。
`applyBatch(recs)` 只做持锁部分，返回 `(lastTs, total, err)`；`afterCommit` 放到 `writeMu`
之外调用。

**依据**：fsync 的成本是一次磁盘/页缓存屏障，与这批多大几乎无关；组提交在写路径上已经这么做了
（`write()` 放开 `writeMu` 后才 `syncAt`，让别人的提交被同一次 fsync 覆盖），复制路径没有理由例外。
「批内一次 fsync」不改变持久化语义：这批任何一条落盘就整批落盘，崩溃后要么全有要么全无，
而主库的复制端点按 ts 连续吐记录，从库按 ts 严格连续落盘，语义不变。

**踩到的坑（已修，回归测试 `TestApplyReplicatedIsBatched`）**：改成批 fsync 后立刻出现自死锁——
持 `writeMu` 时调 `afterCommit`，而 `afterCommit` 在内存表超过 2× 阈值时会**同步** flush，
`flush` 第一步就要 `writeMu`。测试挂住 600s，goroutine dump 才定位。修法是把持锁部分
（append + fsync + apply）与提交后动作（`afterCommit`）分开，后者在锁外调用。

**实测**：主库停机期间灌 60 万行（1000 批、6.8s、`head=1229`），从库启动后 4 秒追到 `ts=1229`
（≈41.6 万行，约 10 万行/秒）；修前同样场景 84 秒只追 8.4 万行。主从 `COUNT(*)` 均 600002，
抽样 20 个键逐点一致。

## ADR-053：压实的下一层必须做「区间闭包」，否则层内会出现区间重叠（0.22.1）

**问题**：`TestReopenAfterCompaction` 约 1/40 概率在重启后丢 78～92 个键（`-race` 下 1/12～1/25）。
现场：`Close` 之前读全部正常，重开后 L1 同时存在 `64[k00000..k00799]` 与
`39[k00400..k00475] … 59[k00704..k00761]` —— **同一层内键区间重叠**。

**根因**：L0 下沉时只挑「与某个 input 文件相交」的下一层文件参与归并。
L0 里两个文件的键区间可以不连续（实测 `63=[k00000..k00350]` 与 `61=[k00762..k00799]`），
而下一层恰好在 `[k00400..k00761]` 上有若干文件。三段互不相交，于是那几个文件没进 overlaps；
可是归并输出的新文件首末键从 k00000 跨到 k00799，**键区间把下一层中间那几个文件整个盖住**。
读路径对 L1+ 假定层内不重叠（按区间定位单个文件），一重叠就只查到其中一个，另一份数据等于消失。

**决策**：`overlappingClosure(inputs, next)`：先取与 inputs 相交的下一层文件，
再把被这段键区间「夹住」的文件一并纳入，直到区间不再扩张。输出的键全在 `[lo,hi]` 内，
未参与的文件都在 `[lo,hi]` 之外，层内因此保持不重叠。RocksDB 的 Compaction 同样把
`input_level+1` 的全部重叠文件算作 inputs，理由一致。

**为什么不选「输出按下一层文件边界切分」**：切分能少写一些数据，但要维护「切分点」这一份额外状态，
而 `writeOutputGC` 目前是纯流式的（一个输出块一个读块）。既然重叠文件本来就要重写，
闭包把写放大控制在「被夹住的那几个文件」，代价可接受，正确性只需一条不变量。

**验证**：修复后 `TestReopenAfterCompaction` + `TestCompactionKeepsLevelsDisjoint` 连跑 300 次 0 失败；
新增 `TestCompactionKeepsLevelsDisjoint` 在 `Close` 前就断言层内不重叠，避免只能靠「重启后丢键」发现。

## ADR-054：快照的边界与清单必须在同一次持锁窗口内取（0.22.1）

**问题**：`TestShardSnapshotUnderWriteLoad` 偶发失败（1/10～1/25），表现为「快照标签 ts=N，
但 ts≤N 的写一条都没有」——快照目录里一个 SST 都没有，`MANIFEST` 却写 `last_ts=4`。

**根因**（两条，都在快照路径）：
- 边界取在**放开 `writeMu` 之后**，且 `lastFlushedTs==0` 时回退到 `man.LastTs`（写入口时钟）。
  写者会在这两步之间继续提交：刷盘完成时 `ts=0`，读边界时 `ts=4`，于是空副本自称包含到 4。
- 文件清单只冻住了文件号，`MANIFEST` 却在复制完之后重新读一次 `d.man`。复制期间写路径
  在内存表涨到 2× 阈值时会**自己同步 flush**（`afterCommit → flush`，不持 `bgMu`），
  于是出现「`MANIFEST` 引用了没复制的文件」，恢复时报 `open sst-XXXXXX.sst: no such file or directory`。

**决策**：
- 刷盘循环结束后**仍持 `writeMu`** 时一次性取出 `lastFlushedTs` 与整份 `manifest` 副本，
  之后只认这份冻结副本（复制文件与写 `MANIFEST` 都用它）；
- 去掉 `man.LastTs` 回退。`lastFlushedTs==0` 且 `man.LastTs>0` 时**直接报错**
  （`no write has reached an SSTable`），不生成一个自称最新、实际什么都没有的副本。

**依据**：快照是备份，唯一可验证的承诺是「标签 ts 及之前的数据，在副本里一条不少」。
边界一旦取自写入口时钟，这个承诺就不成立，而失败方式是「备份看起来成功」。

**顺带修的竞争**：`WaitIdle()` 里裸读 `d.bgErr`（`flushImm` 在持锁状态下写它），
`-race` 判为真实数据竞争，改为持 `d.mu` 读。

## ADR-055：复制端点的 head 必须是「已进 WAL 的水位」，从库对 ahead 只容忍瞬时错位（0.22.2）

**问题**：0.22.1 定稿二进制做追平压测（本机主 9780 / 从 9781），主库连灌 15 万行时从库退出：

```
replica: shard 0 applied 36 record(s) up to ts=199599 (primary head 199598)
replica stopped: primary refused: {"error":"replica is ahead of primary","primary_ts":199598,"replica_ts":199599}
```

**根因**：`arc.DB.write()` 的顺序是 `w.append(ts)` → `applyOps()`（内部才写 `man.LastTs = ts`）。
`LastTs()` 返回 `man.LastTs`，所以「记录已经进 WAL、能被 `WALSince` 读到、能被从库应用」
与「head 反映它」之间存在一个窗口。复制端点用 `LastTs` 当 head 判 `after > head`，
从库恰好在这个窗口里请求，就会被判定为「领先主库」——而 409 在从库侧是 fatal。
写入速率越高窗口越密，因此**主库持续写入时从库必然会被自己的复制流踢死**，
这不是偶发，是拓扑里潜伏的定时炸弹。

**决策**：
- `arc.DB` 增加复制水位 `submitted`（原子量）：`write()` 在 `w.append` 成功后立刻推进，
  `applyBatch`（从库应用）在整批 append 后推进，`Open` 回放 WAL 后按最大 ts 初始化；
  新增 `SubmittedTs() = max(submitted, LastTs)`。
- **凡是要和 WAL 比对的判断都用它**：`/v2/repl/wal` 的 ahead 判定、`/v2/repl/status` 的
  `head_ts`、从库启动自检的 probe。`replSource` 接口方法名由 `LastTs` 改为 `HeadTs`，
  让「这里要的不是读快照时钟」在类型层面就写死，避免下一个人又接回 `LastTs`。
- **读快照与快照边界不动**：它们要的是「内存表和 SST 里都有的边界」，用 `SubmittedTs`
  会让快照标签比内容新，正是 ADR-054 修掉的那类「备份看起来成功」。
- 从库侧把 409 从 fatal 改成 `aheadErr`：200ms 退避重试，持续超过 `replAheadGrace=30s`
  才升级为致命（真正的「这块盘属于另一个主库 / 被本地写过」）。启动自检的
  `local > head` 保持立即拒绝——那是静态判定，不是追平中的水位错位。

**为什么两端都改**：主库修掉的是根因，但任何一端升级不同步（滚动升级期间必然存在）
都会让旧主库继续误报；从库容错让「一次错位」不再等于「进程退出」。两处都改才是
用户要的「万无一失」，只改一处等于把可用性押在版本一致上。

**验证**：`TestSubmittedTsCoversWAL`（40 批 × 100 键 × 4KB 把 applyOps 拷贝窗口拉长，
观测线程只认 `WALSince` 真实可见的 ts，断言 `SubmittedTs()` 永不落后）；全量
`go test ./internal/... ./cmd/...`、`-race`（arc/repl/api2/shard/lidb）全绿；
压测复跑见交付报告。

## ADR-056：自动故障切换用租约仲裁（第三票），不用「ping 不通就提升」（0.23.0）

**问题**：0.22.x 的 HA 是「主 + 从 + 人工 `promote`」，RTO 等于人的反应时间。
从库自己判断不了两件完全不同的事：主库死了（应该接班），还是我和主库之间网断了（接班就是双写）。

**备选与取舍**：
- **Raft 选主**：两节点时多数派 = 2/2，任一节点故障就写不可用。它解决的是分布式一致，
  而这里要解决的是防脑裂；用错的工具会拿可用性换一个已经有的性质。
- **心跳超时自提升**：无法区分分区与宕机，必然双写，直接排除。
- **租约仲裁（采纳）**：引入一个独立小进程 `lidbctl witness`，只维护「谁是主库、到几点」。
  它在 TTL 内保证唯一持有者；TTL 一到旧主必须自己停写。这给出的正是唯一需要的不变量——
  「任何时刻最多一个节点接受写」，且不牺牲可用性（仲裁者不参与数据路径，挂掉只会让主库转只读）。

**机制**：
1. 主库启动必须先拿到租约（拿不到就 `log.Fatalf`，附「仲裁者没起 / 别人是主库」两条处置）。
   运行中每 TTL/4 续租；连续失败但**本地未到到期时间**只记日志（一次抖动不该停写）；
   到点仍续不上 → `SetReadOnly(true)` + 写 `lease.lost` 标记，**本进程不再自动要回租约**。
2. 从库 `-auto-promote`：主库 `/v2/health` 连续不可达 ≥ `-failover-after`（默认 30s）
   → 检查 RPO 闸门（见 ADR-057：所有分片追平主库水位，且最近一次成功同步 ≤ `-max-data-loss`）
   → 向仲裁者取租约 → 再查一次闸门与探活 → 清 `replica.state`、写 `promote.state`、解除只读。
3. 失租后的旧主重启：`lease.lost` 存在时默认**拒绝当主库**，除非仲裁者持久化的
   「上一个持有者」仍是自己（说明自我之后没人拿过租约，那段时间不可能有第二个主库），
   或运维显式给 `-force-primary`。

**为什么旧主不能自动要回租约**：它丢租约通常意味着从库已经提升并写过；
旧主要回来当主，两侧各有一批对方没有的写，事后无法判定谁对。恢复只有一条路：
以新主为源重新 bootstrap。这条规则写在代码里（丢租约即返回、不再重试），不靠文档。

**已知边界（说清楚而不是藏起来）**：
- 租约语义天然有一个「TTL 内旧主仍以为自己是主」的窗口。本实现把它压到
  「最后一次续租成功 + TTL」，并靠 TTL/4 的续租频率把正常抖动挡在外面；这不是零窗口，
  任何租约方案（etcd/Chubby 同理）都不是零窗口。
- 仲裁者与主库同机部署时，机器整体故障等于三者全灭，谈不上 HA；跨进程 HA 是本机能做到的上限。
- 提升后的新主没有已注册的从库（旧主需要重新 bootstrap 才能跟），这段窗口内写入是异步的。

## ADR-057：RPO 闸门用「追平 + 最近同步时间」，不用「最后一条记录有多久」；`-auto-promote` 强制 `-backup-root`（0.23.0）

**问题**：ADR-056 的第一版闸门问的是「本地最后一条记录应用了多久」，同 `-max-data-loss` 比。
本机三进程演练直接把它暴露了：主库写完后空闲 26 秒，`kill -9` 主库，从库拿到租约却报
`refusing to promote — local data is 20s old (limit 20s)`，**一条写都没丢，却被自己的判据永久锁死**。
生产上这等于「夜里没人写，主库挂了就永远起不来」，必须运维手工 `-force-primary`——这不是 HA。

**根因**：「最后一条记录被应用的时间」度量的是**主库的忙闲**，不是**我有没有漏数据**。
主库空闲时它一路变老，而漏没漏数据与忙闲无关。

**改成两条直接对应风险的问题**：
1. **追平**：每个分片 `local ts == primary head ts`。落后就说明主库确认过的写我还没拿到，
   接班等于永久丢，无条件拒绝（这条与时间无关，永远成立）。
2. **未知窗口**：距最后一次成功同步 ≤ `-max-data-loss`。断联太久说明「这段里主库可能写过、
   而我永远补不回来」，这时宁可停下来叫人，也不能悄悄少一段。

**配套的两处硬约束**（不留给配置自己犯错）：
- `-max-data-loss` 默认 0 = 自动 `failover-after + 2×witness-ttl + 5s`；启动时校验
  `failover-after + witness-ttl ≤ max-data-loss`，否则 `log.Fatalf`。原因是这两个时钟必须相容：
  取租约本身要等 TTL 过期，若窗口比「发现 + 等租约」还短，配置就是自己的死结。
- `-auto-promote` 必须同时给 `-backup-root`。演练踩到：提升后的新主没配备份根，`/v2/admin/snapshot`
  路由不注册，于是**连一份能让旧主重新 bootstrap 的快照都拿不出来**，集群只能停在单节点。

**验证**（`/tmp/drill1`，主 9791 / 从 9792 / 仲裁者 9790，默认 TTL 10s、`-failover-after 30s`）：
- 空闲回归：从库静置 6s（超过 4s 上限）后杀主库仍提升（`TestAutoPromoteWorksWhenPrimaryWasIdle`，8.03s PASS）。
- 第一次切换：`kill -9` 主库 → 31 秒后从库接受写，`PROMOTED ... lease "drill/127.0.0.1:9792"`；
  死前最后一条 `o25` 与新写 `promote_probe` 均在新主可读 → RPO = 0。
- 旧主重启：`refusing to become primary: ... lease is held by another node (holder drill/127.0.0.1:9792)`，
  退出码 0 前即拒绝监听，双写不可能。
- 反向切换：以新主为源 `snapshot + restore` 让旧主成为从库，追平 `ts=51` 后杀掉新主，
  32 秒后旧主提升，`o25 / w3 / probe2` 全在 → 角色可以反复互换，每次都不丢数据。

## ADR-058：生产拓扑定稿——单机仲裁者 + 主库 `-witness` + 从库 `-auto-promote` + 半同步开；并说清它到底防住了什么（0.23.0）

**这是对 0.22.2 交付报告 §7 三条未闭环的正式拍板**（用户把决策权交过来，就不再问）：

**1. 生产是否部署仲裁者**：部署。`lidbctl witness -addr 127.0.0.1:9777`，独立进程、不碰数据路径，
token 在 `witness.token`（0600），状态在 `witness.state`。主库带 `-witness`，从库带
`-witness -auto-promote -backup-root replica-snapshots -replica-poll 10ms`。
看护进程从「只看数据库」扩到「数据库 + 仲裁者」两个进程，判据同样是进程名 + 命令行，
不模糊匹配（`pkill -f` 会顺手杀掉从库，历史上踩过）。

**2. 生产是否开半同步**：开，`-repl-sync 1 -repl-sync-timeout 2s`。理由是风险方向不同：
异步下主库崩溃丢的是「最后 50ms 内已确认的写」——对电商订单、论坛帖子就是「用户看到成功、
实际没了」；半同步下丢的是「可用性」，即从库挂掉时写请求在 2s 后报错。前者是不可修复的数据
损坏，后者是可见、可等待、可切换的故障。**数据安全优先于写可用性**，所以选半同步。
超时语义（已在 `Slots.Wait` 注释里写死）：报错但这条提交**已经落盘且可读**，
调用方不能当「写失败」重试（会写两次）——这是半同步的固有代价，不是实现缺陷。

实测（2 vCPU 沙箱，单库 12.4 万行，含审计链，2026-12-10 05:19–05:21）：
- 单行写（顺序 20 次取均值）：异步 29ms/op → 半同步 43ms/op（`-replica-poll 10ms`；默认 50ms 时 74ms）。
- 多行 INSERT（一条语句 100 行、主键唯一、连发 5 条共 500 行）：
  异步 412ms → 1212 行/秒；半同步 24880ms → **20 行/秒**。
  根因（`internal/sqlcore/exec.go` 的 `insert`）：`INSERT ... VALUES (...),(...)` 是**逐行**
  `s.write()`，不在事务里，于是每行一个独立提交；异步下组提交把这些提交的 fsync 合并掉（0.8ms/行），
  半同步下每个提交都要等一次「提交→从库应用→确认」往返（约 50ms/行），合计一次语句 38 倍差距。
  正确修法是把多行 INSERT 包进一个隐式事务（一次提交、一次确认），但那会同时改变
  「部分行失败时前面已插入的行是否保留」这一语义，需要配套改断言，属于独立变更，不塞进本轮。
  业务主路径是单行写（订单/帖子/笔记），受影响的是批量导入：导入期间以异步模式跑即可，
  这不是静默降级——`/v2/repl/status` 的 `sync_need` 会显示 0，日志也会打印当时的模式。

**3. 单机拓扑到底防住了什么、没防住什么**（不夸大）：
- 防住：主库**进程**崩溃/OOM/被误杀/坏版本回滚 → 30 秒后从库自动接班并接受写，
  旧主重启被租约拒绝（演练实测 31s / 32s 两次互换，RPO=0）。
- 没防住：整机宕机（仲裁者、主、从同机，机器没了就是全没）。真正的跨机 HA 需要
  仲裁者在第三台机器上、主从分布在不同机器——这是部署形态问题，不是代码问题，
  代码已经支持（`-witness` 填别人的地址即可）。
- 没防住：网络分区期间「主库仍能连客户端、但连不上仲裁者」时主库会自己转只读
  （这是对的：不写胜过写脏），此时写入不可用，直到分区恢复。

**验证**（生产 9712/9713，2026-12-10 05:15–05:18）：
`/v2/ready` ts=508304（升级前后序号连续，数据 14 表 123888 行不变）、
`/v2/audit/verify` `ok=true checked=1333`、`/v2/repl/status` `lag 0` + `sync_active=1`、
`lidbctl snapshot health-023`（19 文件 32.9MB/1389ms）+ `lidbctl check` 1.179s 通过、
仲裁者 GET 显示 holder 为生产主库。


## ADR-059：SQL 列表页性能——排序键预计算 + 主键区间下推（0.23.1）

**背景**：0.23.0 上线后在生产库（14 表 12.4 万行）实测「能不能上线」时发现，
最普通的列表查询慢到不可用：`SELECT id FROM benchn ORDER BY k DESC LIMIT 20` **10.19s**，
`... ORDER BY id DESC LIMIT 20` **6.05s**，而同表 `count(*)` 只要 99ms。三类目标业务
（电商订单列表、论坛帖子列表、笔记列表）的首页都是「按某列倒序取 N 条」，这个形状不能上线。

**根因一：比较器里做整行反序列化**。`internal/sqlcore/exec.go` 的 `sortRowsTyped` 把
「取第 i 个排序键」写成 `sc.typedVals(doc)`——每次比较都 `json.Unmarshal` 整行；
`sort.SliceStable` 在 12 万行上是 O(n log n)≈200 万次比较，等于 400 万次解码。
修法：排序前把每行的排序键算一次存成 `entry{idx, key}`，比较只比已算好的值（只排行
会让后面的下标错位，所以回写时按 idx）；新增 `sortKeyVals` 只对 ORDER BY 用到的列做
`fromJSON`（decimal 仍按列类型还原，避免浮点/大整数比错）。
实测：`ORDER BY id DESC LIMIT 20` 6053ms→**717ms**，`ORDER BY k DESC` 10192ms→**437ms**。

**根因二：SQL 层从来没接上引擎已有的区间扫描**。引擎 `ListPage(table, idPrefix, after, limit)`
一直支持按主键前缀取一页（REST 游标列表在用），`ListPageDesc(table, idPrefix, before, limit)`
也早就实现了逆序翻页；SQL 层一律传空串、然后全表扫再排序。
修法：`EngineStore.ScanPagePrefix` / `ScanPagePrefixDesc` + `Session.pkPrefixPlan` 判定，
命中时跳过 `sortRowsTyped`/`sliceRows`。判定条件全部是「能证明等价」的：
单表、非聚合/GROUP BY/DISTINCT、不在事务与快照读里（事务内的写只在 overlay，前缀扫看不到）、
有 LIMIT、ORDER BY 为空或只有主键（升降序皆可）、WHERE 全为主键条件。

**下推边界（宁可慢，不许错）**：
- `id >= 'x'` **不下推**。引擎只有 `idPrefix`（前缀区间）和 `after`（严格大于）两种下界，
  没有「包含下界 + 无上界」。实测硬塞进 idPrefix 会把结果截成「以该值开头」那一小段：
  `id >= 'b109990' LIMIT 5` 只回 1 行。所以 `>=` 一律走原路径（818ms，结果正确 5 行）。
- `ORDER BY id DESC` 只在**纯前缀**时下推；`id > 'x' ORDER BY id DESC` 需要双向区间，
  逆序扫描只能表达上界，退回原路径。
- `ORDER BY <非主键列>` 不下推排序索引（见下）。

**EXPLAIN 必须和执行一致**。第一版只在执行器里加了下推，EXPLAIN 仍打印 `Sort + SeqScan`，
运维看到会以为「这张表缺索引」。现在 `pkPrefixPlan` 是执行器与 EXPLAIN 共用的**唯一**判定，
且把「底层 store 是否支持逆序扫描」也纳入（否则 memStore 场景下计划又说谎）。
EXPLAIN 现在输出 `PrefixScan t ON id prefix="p:1:" — 引擎按主键顺序取一页（无全表扫、无排序）`、
`RangeScan t ON id > "b100"`、`RangeScan t ON id（整表主键区间） — 引擎按主键逆序取一页`。
回归 `TestExplainReflectsPkPrefixPushdown` 断言「命中时说 PrefixScan 且不出现 Sort/SeqScan」、
「不命中时说 SeqScan+Sort」、「store 不支持降序时不许谎报」。

**为什么不把 `ORDER BY k`（已声明排序键的列）也下推成排序索引扫描**：
引擎 `QueryOrderedDesc` 能按排序索引翻页，但索引里的次序是「排序值 + id」，
同值的行按 id 升序，逆序扫描时同值行变成 id 降序；而内存排序是稳定排序、同值行保持
主键升序。ORDER BY 只约束了排序列，同值次序不确定，两种次序在 LIMIT 边界上会给出
**不同的行**——分页时表现为某条记录既出现又消失。PG 也只在排序列唯一时才稳定，
但这里没有唯一性约束可依赖，所以不做：0.45s 的慢是可接受的，错行不可接受。
需要这种查询达到索引级速度时，正解是把序做成主键的一部分（如 `post:<board>:<ts>:<seq>`），
那时走的是已经下推的主键区间扫描。

**实测（12 万行 benchn，单机，3 次取后两次）**：
| 查询 | 修前 | 修后 |
|---|---|---|
| `ORDER BY id DESC LIMIT 20` | 6053ms | **2.0ms** |
| `ORDER BY id LIMIT 20` | — | **1.5ms** |
| `WHERE id LIKE 'b10%' ORDER BY id LIMIT 20` | 419ms | **1.9ms** |
| `WHERE id LIKE 'b10%' ORDER BY id DESC LIMIT 20` | — | **1.9ms** |
| `WHERE id > 'b100' ORDER BY id LIMIT 20` | — | **1.2ms** |
| `ORDER BY k DESC LIMIT 20`（非主键列） | 10192ms | **437ms** |
| `count(*)` | 99ms | 61ms |

正确性：`TestPkPrefixListMatchesFullScan` 对拍 15 种形状（含 4 种必须不许下推的：
`>=`、DESC+下界、非主键条件、无 LIMIT、count）结果逐行一致；
`TestPkPrefixListDoesNotScanWholeTable` 断言 `LIMIT 5` 时触碰行数 ≤10；
`SELECT ... ORDER BY id DESC LIMIT 3 OFFSET 2` 实测回 `b99997,b99996,b99995`（OFFSET 语义正确）。

## ADR-060：多行 INSERT 一次原子批提交（0.23.2）

**背景**：0.23.0 开半同步后实测，`INSERT ... VALUES (...),(...)` 一条 100 行只有 **20 行/秒**
（异步模式 1212 行/秒，差 60 倍）。根因不在复制，在写路径：`insert` 循环里逐行 `s.write()`，
每行都是一次独立提交，半同步下每行都要等一次「提交→从库应用→确认」往返。

**修法**：非事务场景下先把所有行算好、校验完（类型/DEFAULT/NOT NULL/UNIQUE/CHECK/外键/主键是否已存在/
批内重复），收集成 `[]WriteOp`，然后一次 `store.Batch` → 引擎 `mutate` 的单个 arc 事务。
一次提交、一次 ack。

**语义变化（这是变好，但要说清楚）**：以前第 3 行冲突时前 2 行已经落盘（一条语句写一半，
PG 里不会这样）；现在整条语句要么全生效、要么全不生效。批内两行同主键由 SQL 层自己拦
（引擎的批内检查看不到还没落盘的键），报 `duplicate key value violates unique constraint`。

**引擎单批上限 `MaxBatchOps=1000`**：超过 1000 行按 1000 切批。批与批之间不原子——
中途失败时错误里**明确写出「已经提交了多少行」**，不让调用方以为整条语句回滚了。
要严格控制原子性的场景，请自己拆成 ≤1000 行的多条语句。

**事务内保持逐行写**：事务里后面的行必须能看到前面的行（自引用插入、以及「同一事务里重复插同一条
要当场报错」依赖 overlay 里已有的写），所以 `s.tx != nil` 时仍走原来的逐行路径。

**新增断言**（`internal/sqlcore/insert_batch_test.go`）：
- `TestMultiRowInsertIsOneBatch`：50 行 INSERT 只发生 1 次 Batch、0 次单行 Put；
- `TestMultiRowInsertIsAtomicOnConflict`：批里第 3 行撞已有主键 → 整批 0 行；
- `TestMultiRowInsertRejectsDuplicateInsideBatch`：批内两行同主键 → 报错且 0 行；
- `TestMultiRowInsertValidatesBeforeCommit`：校验失败不落半行；
- `TestMultiRowInsertInTxSeesEarlierRows`：事务内两行写入后本事务可见 2 行，再插同一条当场报错，
  ROLLBACK 后 0 行。

## ADR-061：自研原生连接协议 LIDBP/1（0.28.0）

**问题**：HTTP 的每次请求都要重建语义上下文（20 条语句的事务 = 20 个请求或一整段脚本）；
PG 端口解决了「生态零改动接入」，但 PG v3 的三条限制是**协议结构决定的**，不是实现问题：

1. 一条连接一次只能有一个查询在飞；pipelining 只是按序排队 + 服务端缓冲到 `Sync`，
   结果顺序被锁死，无法乱序回收；
2. `CancelRequest` 必须**新开一条连接**、带 PID + secret key，且服务端不回包，
   客户端无法确知取消是否生效；
3. 行式 `DataRow` 每行每列重复前缀长度，宽表/大结果集是纯开销。

**决定**：新增独立协议与独立端口（`-proto-addr`，默认 9719），与 PG 端口**并存不互替**。
不追求兼容任何现有客户端——要生态走 9718，要能力和自家客户端走 9719。
半兼容（嗅探 + 只做一半）已被 0.11.0 删除过一次，这是同一条判断的延续。

**形状的选择（都有出处，不是拍脑袋）**：

| 选择 | 出处 | 理由 |
|---|---|---|
| 帧 = 10 字节头 + 变长体 + 可选 CRC32C 尾 | Cassandra v5 的外层帧 | 头足够小（比 PG 的 5 字节多，换来 stream 与 flags），校验可选 |
| `stream` 多路复用、响应可乱序 | Cassandra envelope / MongoDB `requestID`+`responseTo` | 一条连接并发多查询，客户端按 stream 派发 |
| `flags` 未知位一律报错 | MongoDB `flagBits` 的前 16 位约定 | flag 影响帧解析，猜不得；新能力走 `capabilities` 或版本号 |
| 列式 `ROW_BATCH` + 空位图 | Cassandra Rows（元数据与数据分离） | 窄列场景省一半以上字节；DECIMAL 发 int64 定点，不经字符串 |
| `BATCH` 单 opcode + 单次原子提交 | 本项目 0.23.2 的多行 INSERT 原子批 | 「这一组是一个事务单元」必须让服务端知道，否则落盘散成 N 次批写 |
| 取消走带内控制帧（stream 0） | PG `CancelRequest` 的反面 | 不用新开连接、不用 secret key、有明确回执 |
| 压缩按帧可选、压不小就不压 | 本项目的自研 LZ（`internal/arc`） | 回环链路上压缩只花 CPU；跨机器才值 |

**明确不做**（写进 PROTOCOL.md §11，避免以后被当成「忘了做」）：
协议内 TLS 握手（前置终结）、兼容 PG/MySQL 客户端、`SUBSCRIBE` 服务端推送（v1 返回 `UNSUPPORTED`）、
硬取消（执行器还没铺 `context`）、隐式事务。

**关键实现点**：

- **非事务语句用独立 `sqlcore.Session` 并行执行**，事务语句才拿连接级 `txMu` 串行——
  否则两个 stream 的写会在事务缓冲里交错出「一半在事务里」。
- **`BATCH` 的改写快路径**（`fastBatchSQL`）：单行参数化 INSERT 改写成多行 VALUES，
  一次解析 + 一次原子批写。第一版逐行 Exec 实测比 PG 慢一倍（1000 行 39ms vs 20ms），
  改写后追平（30ms vs 31ms）。改写只认「列清单 + 纯 `$n` 列表」这一种形状，
  表达式/子查询/`ON CONFLICT`/已是多值一律不改写；失败时重放逐行执行以拿到「第几行」。
- **响应帧合并 flush**：`ROWS_HEADER + N×ROW_BATCH + DONE` 一次 `writeAll` 写完，
  省掉逐帧系统调用（串行点查里这是纯损耗）。

**实测（同机、同进程、同引擎，客户端 Go 对 Go）**：32 路并发 × 20 次点查 17–36ms vs 228–246ms
（**快 7–12 倍**）；串行 `SELECT 1` 39µs vs 27µs（**慢约 40%**，多出来的是三次 goroutine 跳转：
服务端读循环→工作 goroutine→客户端 demux→调用方）；批量与全表扫描在噪声内持平。
数据与解释见 `docs/PROTOCOL-BENCH.md`。**串行劣势是结构的代价，不是没调**：
「可乱序回收 + 可带内取消」就要求读循环与执行分离。

**已知可优化项（没做）**：空闲时内联执行（省两次跳转，预计回到 30µs）。
不做是因为读循环被占住就收不到 `CANCEL`，而 v1 的取消本来只在语句边界生效——
这件事应当和「把 `context` 铺进执行器」一起做。

**验收**：`lidbproto` 13 条测试（含 `-race`）——握手/错密码不泄露账户存在性/类型与 NULL 位图/
prepared 复用与释放/批处理原子回滚与行号定位/超限拒绝且不落半批/游标三页/40 goroutine 并发
不串台/连续取消后连接仍可用/压缩还原/只读账户 42501/事务跨 stream/**畸形帧直接断开**。
另有 3 条 `fastBatchSQL` 用例（1 组必须匹配 + 9 组必须不匹配）。
跨语言：`clients/node/lidbproto.js`（零依赖，按规范独立实现）跑通建表/批量/游标/并发/回滚。

## ADR-062：数据库只开一个口，认证改成 SCRAM（0.29.0）

**背景**：0.28.0 同时存在三条客户端面入口——9712 的 `POST /v2/sql`、9718 的 PG v3 线协议、
9719 的 LIDBP/1。同一个库有三种连法，凭据两套（API Key 与用户名密码），
行策略只覆盖 HTTP 一条。这是设计失误，不是特性：**同一件事只该有一条路**。

**决定**：

1. **删除 PG 线协议**（`internal/pgwire`、`-pg-addr` 9718）。它存在的理由（"现有生态零改动接进来"）
   与"一个库一种连法"直接冲突，按后者取舍。代价如实写：psql / DBeaver / psycopg2 / node-postgres
   都连不上了，驱动只能用本仓库的 Go / Node 客户端，或者照 `docs/PROTOCOL.md` 自己写。
2. **LIDBP 是唯一的数据平面**（协议版本升到 2：帧头首字节随之从 0x01 变成 0x02，老客户端在首帧就被明确拒绝，不会收到含糊的 "malformed AUTH"）：TCP、一个端口、用户名 + 密码，和 PG 5432 / MySQL 3306 同形状。
3. **`POST /v2/sql` 降为控制台内部接口**：网页控制台是浏览器，不会说 LIDBP，它需要一个后端；
   这个接口只为它存在，`-sql` 开关可关，不再作为对外连接方式写进文档。
   `lidbctl sql` 属于同一层（运维面，走登录态/Key，经过危险守卫），不是数据面客户端。
4. **认证从明文口令 AUTH 换成 SCRAM 结构**：`AUTH → AUTH_CHALLENGE → AUTH_PROOF → AUTH_OK`，
   口令不上线，双向认证（客户端必须校验 `ServerSignature`）。明文 AUTH 直接删除，不留回退开关——

**为什么不兼容 PG 的 SCRAM 报文**：引擎里存的就是 `PBKDF2-HMAC-SHA256(password, salt, 60000, 32)`，
它恰好等于 SCRAM 的 `SaltedPassword`，所以密码学部分可以零改动复用（不改库、不加列）。
但 REPORT 体（base64 + SASLprep + `n,,`）是 PG 特有的封装，抄它没有收益：我们不做 SASLprep
（口令按 UTF-8 原始字节，与建账户一致），字段用二进制长度前缀 + 十六进制。**照抄的是密码学结构，不是报文格式**，
文档里不许写成"兼容 PG 的 SCRAM"。

**顺带修掉的真 bug（0.28.0 遗留）**：stream 释放时机早于响应 flush，客户端收到 `DONE` 立刻复用同一
stream id 会被判成"already in flight"。修法是 `outFrame` 带 `release` 回调，在**持写锁、flush 之前**执行，
保证"释放后新请求的响应必须排在本次 flush 之后"。回归用例 `TestStreamReuseImmediately`
（原始字节、紧邻复用 stream 1 共 500 次）：回退修复必挂（`read header: EOF`），修复后绿。

**已知遗留（未做，不许假装做了）**：

- 行策略/列掩码仍只施加在 HTTP 入口，9719 拿到的是裸 `Session`。修法是把策略包装挪到连接建立处。
- 危险操作守卫（`sqlcore.Danger`）只在 api2 里拦，9719 上 `DROP TABLE` 直接执行。协议需要一个
  "已确认"字段才能真正对齐，属于下一版。
- `lidbctl sql` 仍走 HTTP（运维面），跨平台安装包里的 CLI 与数据面客户端是两种东西。

**验收**：`go test ./... -count=1` 全绿（pgwire 包随删除消失）；`go test ./lidbproto/ -race` 绿；
新增 SCRAM 用例 5 条（结构自证 / 线上握手 / 失败断连 / 无 AUTH 的 PROOF / Go 客户端全链路）；
Node 客户端（`node:crypto` 的 `pbkdf2Sync`）跑通建表/批量/游标/并发/回滚，说明规范能被第三方独立实现。
