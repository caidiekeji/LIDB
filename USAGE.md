# LIDB 使用指南（Linux / Windows / macOS）

一个二进制、一个数据目录、一个 HTTP 端口。没有外部依赖，不需要装驱动，也不需要数据库客户端。

- Linux / macOS：单个可执行文件，前台或 systemd 常驻；
- Windows：`lidb.exe`，前台窗口或注册成服务；
- 数据目录可以随手拷走（冷备），但**同一个目录同一时刻只允许一个进程打开**。

---

## 1. 一分钟跑起来

### Linux / macOS

```bash
tar -xzf lidb-0.9.0-linux-amd64.tar.gz
cd lidb-0.9.0-linux-amd64
./lidb -addr :9712 -dir ./data -web ./web
```

### Windows（PowerShell）

```powershell
Expand-Archive lidb-0.9.0-windows-amd64.zip -DestinationPath .
cd lidb-0.9.0-windows-amd64
.\lidb.exe -addr :9712 -dir .\data -web .\web
```

首次启动，日志里会打印一把 **admin Key**，只显示这一次：

```
bootstrap API key (shown once): 08f821eb1bb34fcaa98e937d0af44e38
```

浏览器打开 <http://localhost:9712>，把 Key 粘进右上「凭据」即可用工作台（对象树 / 数据网格 / SQL / 表设计器）。

> Key 存在数据目录里（只存摘要），**丢了不会重新打印**。所以第一次启动就把日志留好；
> 真丢了就用 `lidbctl` 之外的办法没戏——直接把 `data` 目录里的鉴权键删掉会连数据一起失去意义，
> 正确做法是提前把 Key 存进密钥管理或环境变量。

### 写入与查询

Linux / macOS：

```bash
export KEY=<bootstrap key>

curl -X PUT localhost:9712/v2/tables/docs/records/d1 \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"title":"hello","tag":"rag"}'

curl "localhost:9712/v2/tables/docs/records?field=tag&value=rag" \
  -H "Authorization: Bearer $KEY"
```

Windows PowerShell（`curl` 是 `Invoke-WebRequest` 的别名，参数完全不同，用下面这种写法）：

```powershell
$KEY = "<bootstrap key>"
$h = @{ Authorization = "Bearer $KEY"; "Content-Type" = "application/json" }

Invoke-RestMethod -Method Put -Uri http://localhost:9712/v2/tables/docs/records/d1 `
  -Headers $h -Body '{"title":"hello","tag":"rag"}'

Invoke-RestMethod -Uri "http://localhost:9712/v2/tables/docs/records?field=tag&value=rag" `
  -Headers $h
```

Windows 的 `curl.exe`（Win10 1803+ 自带）可以直接用 bash 那两条命令，把 `localhost:9712` 换成
`http://localhost:9712`、`$KEY` 换成 PowerShell 变量 `$env:KEY` 即可。老系统没有 `curl.exe` 时，
用上面的 `Invoke-RestMethod` 写法。

### 原子批写

`POST /v2/tables/{table}/batch` 的每条操作必须写明是 `put` 还是 `delete`
（两个都给、或都不给都会被 400 拒绝，这是故意的：不猜你的意图）。

```json
{
  "ops": [
    {"put": {"id": "o1", "doc": {"amount": 100}}},
    {"put": {"id": "o2", "doc": {"amount": 60}, "ttl": 3600}},
    {"delete": {"id": "o3"}}
  ],
  "if": [{"id": "o1", "ts": 0}],
  "idem": "retry-token-1"
}
```

PowerShell 里拼这个 body 要够深度，否则嵌套被拍平成字符串：

```powershell
$body = @{
  ops  = @(
    @{ put = @{ id = "o1"; doc = @{ amount = 100 } } }
    @{ put = @{ id = "o2"; doc = @{ amount = 60 }; ttl = 3600 } }
  )
  idem = "retry-token-1"
} | ConvertTo-Json -Depth 6 -Compress

Invoke-RestMethod -Method Post -Uri http://localhost:9712/v2/tables/orders/batch `
  -Headers $h -Body $body
```

---

## 1.8 并发写入：一条语句就是一个 CAS，冲突要重试

`UPDATE` / `DELETE` 是**乐观并发控制**：执行时按主键或索引定位到行，写回时校验这一行还是不是它读到的那个版本。版本变了就报错，不会覆盖别人的改动：

```
sql: concurrent update on "sku-1", retry the statement
```

这是有意的：宁可让你重试一次，也不把一个已提交的扣减悄悄抹掉。代价是**热点行会冲突**——几十个请求同时改同一行库存，大部分会拿到这个错误，应用层必须重试（或把库存拆成多个桶）。

三条要记住的边界：

1. **不带事务时，一条多行 `UPDATE` 可能部分生效**：改到第 3 行冲突了，前 2 行已经提交。要么加 `BEGIN … COMMIT`（写缓冲到提交时一次校验，全成或全不成），要么一次只改一行。
2. **`UPDATE … WHERE id = ?` 走主键点查**；`WHERE 普通列 = ?` 走二级索引；没有等值条件就是全表扫——表大了别这么改。
3. **单行热点更新的吞吐远低于插入**（实测单条命中行的 `UPDATE` 约 0.9ms，而并发 `INSERT` 能到 5000+/秒）。库存扣减这类场景按「分桶 + 异步合并」设计，别让全站流量抢同一行。

---

## 1.9 账户与密码：人用的凭据，以及忘记凭据怎么办

首次启动（库里还没有任何账户时）服务会在日志里打印一次性密码：

```
bootstrap admin account (shown once): username=admin password=amGN-bRLp-MSSv-mqnq
```

拿它换一把会话 token，之后照常用 `Authorization: Bearer <token>`：

```bash
curl -X POST localhost:9712/v2/auth/login \
  -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"amGN-bRLp-MSSv-mqnq"}'
# {"key":"...","username":"admin","scope":"admin","expires_at":1796804998,"must_change":false}
```

命令行两个入口（token 放 `LIDB_KEY` 里给其它命令复用）：

```bash
lidbctl login -user admin                 # 交互式输密码，打印 export LIDB_KEY=...
lidbctl passwd -old '<当前密码>'           # 改我自己的密码（会作废该账户全部会话）
lidbctl user ls                            # 账户列表（需要 admin 凭据）
lidbctl user add -name alice -scope write  # 开号
lidbctl user passwd -name alice            # 重置别人密码（对方下次登录必须先改密）
lidbctl user rm -name alice                # 删号（会话立即作废）
```

管理台右上角也有「账户 / 密码 / 登录」；`#/users` 页能看自己的身份、改密、开号、重置、删除。

### 忘记密码、或者连 admin Key 也丢了

**停服务，在数据目录上直接重置**——不需要任何凭据：

```bash
lidb -dir /var/lib/lidb -reset-admin      # 重置 admin，打印新的一次性密码
lidb -dir /var/lib/lidb -passwd alice     # 重置指定账户（从 stdin 或 LIDB_PASSWORD 读新密码）
```

为什么允许「无凭据重置」：能在这台机器上打开数据目录的人，本来就能拷走全部数据；真正的安全边界是文件系统权限，
而不是数据库自己藏一把钥匙。反过来，**线上接口永远不提供无凭据改密**，否则远程就能接管库。

几条硬规则（都是故意的）：

| 规则 | 为什么 |
|---|---|
| 会话 token 有有效期（默认 12 小时，最长 30 天） | 登录态不该是永久的；过期不续就重新登录 |
| 改密 / 删号会作废该账户**全部**会话 | 否则「改密」只是改了个字段，旧 token 还能用 |
| 管理员重置后默认「下次登录必须先改密」 | 一次性密码只能用来改密或登出，别的接口一律 403 |
| 最后一个 admin 删不掉、也降不了级 | 防止在管理台上把自己锁在门外（真锁死了走 `-reset-admin`） |
| 同一用户名 + 来源地址连续 5 次失败后退避 30 秒起（上限 5 分钟），**计数落盘** | 挡脚本爆破；只放内存的话，攻击者等到重启就清零 |
| 密码最短 10 位，禁弱口令、禁含用户名、禁连续序列 | 8 位在 2026 年等于没有密码（PBKDF2 6 万轮的离线速度已经很高） |

密码存储：PBKDF2-HMAC-SHA256，60000 轮、16 字节随机盐，库内只有盐与摘要（`#usr|<name>` 记录）。

### 1.9.1 密码与登录的硬规则（续）

密码最短 10 位，且不允许是弱口令表里的、不允许包含用户名、不允许是同一个字符重复或 `1234567890` 这种连续序列。
规则只设下限，不强制大小写与符号——那只会逼出 `Password1!`。

---

## 1.10 安全：上线前要做的、已经做到的、做不到的

这一节按「你现在该做什么」组织，不按功能列表排列。三条命令就能把最容易被扫到的口子关掉：

```bash
# 1) 进程只监听本机，前面挂 Nginx/Caddy/云负载均衡做 TLS
lidb -addr 127.0.0.1:9712 -dir /var/lib/lidb -web web

# 2) 或者让 lidb 自己终结 TLS（证书和私钥必须同时给，只给一个直接退出，不静默降级成明文）
lidb -addr 0.0.0.0:9712 -dir /var/lib/lidb -web web \
     -tls-cert /etc/lidb/fullchain.pem -tls-key /etc/lidb/privkey.pem

# 3) 给每个调用方发一把「只够它用」的 Key，而不是共用 admin
lidbctl key add -name shop-api -scope write -tables orders,order_items,products
lidbctl key add -name bi-ro    -scope read  -tables orders,order_items
```

再往下收一层——**行范围、隐藏列、掩码列**（0.18.0 的 `key add` 与 `#/keys` 页都能填）：

```bash
# 只看自己租户、金额 >= 1000、状态在集合里的行
# 一条 -row 一个条件，多个 -row 按「与」叠加（每条形如 表.列 op 值）
lidbctl key add -name shop-api -scope write -tables orders,order_items \
  -row "orders.tenant=acme" \
  -row "orders.amount>=1000" \
  -row "orders.status in (paid,refunded)"

# 隐藏列（引用即 403）与掩码列（只能原样投影）
lidbctl key add -name cs-ro -scope read -tables orders \
  -deny-col "orders.internal_note,orders.cost_price" \
  -mask-col "orders.card_no=last4" \
  -mask-col "orders.email=email"
```

规则写法的完整语义见下面「0.18.0 起」那张表：`= != < <= > >= in / not in`、缺列一律不匹配、
掩码列离开裸列投影即 403。要跨列比较、用函数、查子查询，用 0.19.0 的表达式形式
`-row-expr "orders=amount <= budget"`（见「0.19.0 起」）。

### 已经做到的（都有测试与实测）

| 能力 | 用法 | 说明 |
|---|---|---|
| TLS | `-tls-cert` / `-tls-key` | 只给一半参数会退出；日志会写清是 TLS 还是明文 |
| 表级白名单 | `lidbctl key add -tables a,b` | 留空=全库。REST 路径与 SQL 语句两条路都校验 |
| DDL 独立授权 | 默认只给 admin，`-allow-ddl` 显式开 | 一个只写业务表的 Key 再也 `DROP TABLE` 不了 |
| Key 可列可吊销 | `lidbctl key ls` / `key rm -fingerprint` | 列表只有指纹（sha256 前 12 位），明文不可找回 |
| 审计 | `lidbctl audit`、`GET /v2/audit`（admin） | 登录成败、账户与 Key 变更、DDL、被拒的越权访问；保留 2 万条，超限裁旧 |
| 指标要鉴权 | `/v2/metrics` 默认要 read Key | 确实要给 Prometheus 裸抓时用 `-metrics-public` 显式打开 |
| 安全响应头 | 默认开 | `nosniff` / `X-Frame-Options: DENY` / `Referrer-Policy: no-referrer`；接口 `no-store`，控制台有 CSP |
| 登录退避落盘 | 默认开 | 连续 5 次失败锁 30 秒起、上限 5 分钟；**重启进程不清零** |
| 密码策略 | 默认开 | 最短 10 位、弱口令表、不得含用户名、不得是连续序列 |
| 控制台 | `#/keys` 页 | 列表带指纹、策略摘要与吊销按钮；签发时可填表白名单/DDL/有效期，以及行规则、隐藏列、掩码列 |

**被拒的访问也会进审计**（`sql.denied`），所以「谁在拿越权 Key 试表」是看得见的。
审计写失败会打到 stderr，不会静默吞掉。

### 越权与绕过：这几条是专门堵过的

- `SELECT * FROM orders WHERE id IN (SELECT id FROM secrets)`、`WITH x AS (SELECT * FROM secrets) SELECT * FROM orders`
  这类把表藏在子树里的写法：鉴权按**语法树**收集表名（子查询、派生表、JOIN、CTE 展开、`INSERT … SELECT`），
  不看开头关键字。
- 外键级联：删除父行会 `ON DELETE CASCADE` 到子表，所以 `delete`/`update` 还要过一遍**级联闭包**——
  只给了 `orders` 权限的 Key 删不了会连带清空 `order_items` 的行。
- `/v2/changes` 是全库变更流，表级白名单的 Key 读不了它（否则等于全库读）。
- 会话事务（`BEGIN` + 后续语句）里每条语句都单独校验，不能靠「先 BEGIN 再写」绕。

### 0.17.0 起补齐的五项（都是破坏性变更，见本节末尾）

| 能力 | 怎么开 | 边界与取舍 |
|---|---|---|
| **静态加密** | `lidb -enc-key-file key.bin`（32 字节或 64 位 hex） | SST 数据块/索引块/布隆块、WAL 记录、MANIFEST、向量段全部落盘即密文（AES-256-GCM，每块随机 nonce，AAD 绑定文件号+偏移）。有明文目录时**拒绝启动**，必须先 `lidb -encrypt -enc-key-file key.bin` 离线迁移 |
| **行级权限** | `key add -row "orders.tenant=acme,acme-sg"` | 只支持等值（`column ∈ {values}`）。判定在 SQL 执行器的 Store 层：SELECT/JOIN/子查询/聚合/UPDATE/DELETE 都只看得见自己的行；越界写直接拒绝 |
| **列级权限** | `key add -deny-col "orders.card_no,orders.phone"` | 语句里出现被禁列即 403（含 WHERE / ORDER BY / 写入列）。`SELECT *` 不报错，但结果里没有该列（值是 null）——显式引用才会被拒 |
| **向量集合隔离** | 与 `-tables` 共用同一份白名单 | 集合名和表名同一命名空间：`-tables orders,vectors` 才能碰 `vectors` 集合；集合列表也只列出白名单内的 |
| **抗篡改审计** | `-audit-key-file audit.bin` + 可选 `-audit-mirror audit.log` | 每条审计带 `prev`/`mac`，形成 HMAC-SHA256 链；`GET /v2/audit/verify` 从头重算并指出第一处断裂。镜像文件是库外 append-only，库被清也在 |
| **认证闸门** | 始终开启，无开关 | 按来源 IP 的令牌桶（60 次/分、突发 20）+ 全进程桶（120 次/分、突发 40），在**算哈希之前**扣额度：被挡时 HTTP 返 429 `too_many_attempts` + `Retry-After`，协议层返 `53300` 并断开。理由：一次 PBKDF2 60 万轮约 0.5 s CPU，不设闸门时换用户名就能单连接烧满 CPU；这和「数据面限流」是两套东西，后者仍需 `-rate-limit` |
| **内置限流** | `-rate-limit 1200 -rate-burst 2400` | 令牌桶，per-key（按 Key 指纹，换 IP 不刷新）+ 全局，超限 429 带 `Retry-After`。默认**关闭**，因为打开会改变既有部署的时延曲线 |

### 迁移到严格启动（`-require-hardening`）

默认值仍是「只告警」，因为存量部署的密钥大概率就躺在数据目录里，一升级就起不来不是好的默认。
生产建议显式打开：`-require-hardening` 或 `LIDB_REQUIRE_HARDENING=1`。打开后有六项硬条件，
任一不满足就 `exit 1`，并在日志里列出全部不满足项（不是遇到第一个就停，省得来回试）：

| 阻断项 | 为什么是它 |
|---|---|
| fsync 开着（没设 `LIDB_FSYNC=0`） | 关掉之后「写成功」只代表进了页缓存，断电就丢，承诺没兑现 |
| 配了 `-enc-key-file` 且**不在数据目录内** | 密钥与数据同目录，拿到目录即拿到钥，静态加密等于没做 |
| 配了 `-audit-key-file` 且不在数据目录内 | 否则审计链可被重算 |
| 配了 `-audit-anchor` 且不在数据目录内 | 否则删库与删锚定能一次完成 |
| 配了 `-tls-cert/-tls-key` | 否则 Key 与数据在链路上明文 |
| 上述三个密钥/锚定文件**权限不宽于 0600** | 放在 `/etc` 下但 `chmod 644`，同机任何账户都能读走，等于形式达标 |

`-audit-mirror`、`-witness`、`-repl-token` **故意不在**阻断清单里：它们分别是异地取证、
第三方仲裁、多机复制能力，缺了不影响「这台机器上的数据是否可信」，列进去只会让单机部署
永远开不了严格模式（它们仍会出现在启动告警里）。

迁移按这五步做，全程不需要重建库：

1. `lidbctl audit anchor`（或等一轮 `-audit-anchor-interval`）把锚定写出来，确认锚定文件已存在。
2. 停服务，把 `enc.key` / `audit.key` / 锚定文件移到数据目录外（如 `/etc/lidb/`），`chmod 600`，属主改成运行 `lidb` 的账户。
3. 准备证书：`-tls-cert` / `-tls-key`；内网自签也行，但要确认客户端信任链。
4. 用新路径 + `-require-hardening` 启动。**同一把密钥换个路径不影响已加密的数据**（文件头记的是 keyID，不是路径）。
5. 抽查：读一条迁移前的记录、`GET /v2/audit/verify`、`GET /v2/audit/anchor`，都通过再撤掉旧启动参数。

演练过的结果（临时目录、自签证书、真实二进制）：存量风格（密钥在数据目录内、644、无 TLS）不带 flag
能起来并写入数据；同一套参数加 `-require-hardening` 直接 `exit 1` 并列出 6 项；把密钥移到目录外
改成 `0600` + 配上 TLS 后正常监听、迁移前写入的那行数据读回一致；仅把权限改回 `644` 又会被拒。

### 0.18.0 起：策略 v2、危险操作守卫、在线轮换、审计锚定

0.18.0 在这一层补齐的五项，语义与边界如下：

| 能力 | 怎么开 | 边界与取舍 |
|---|---|---|
| **行级策略支持范围比较** | `key add -row "orders.amount>=1000"`、`orders.status in (paid,refunded)`、`orders.tenant<>acme` | 支持 `= != < <= > >= in "not in"`。规则值是数字时按数值比（行里是 `"abc"` 判为不匹配，不会被字典序放过去）；行里**没有这一列**一律不匹配，`!=` / `not in` 也一样——否则「缺列」就成了绕过范围条件的最短路径 |
| **列级脱敏（返回掩码）** | `key add -mask-col "orders.card_no=last4"`（`full` / `last4` / `email`；0.19.0 起还有 `keep:`/`tail:`/`pattern:`/`hash`） | 掩码列只允许出现在 `SELECT` 的裸列投影里：进 `WHERE` / `JOIN ON` / `GROUP BY` / `ORDER BY` / `HAVING` / 窗口 / 聚合参数 / 二元表达式 / `UPDATE SET` / `INSERT` 列一律 403。理由很直接——`WHERE card_no='6222-1111'` 和 `ORDER BY card_no` 会把掩码列变成一台「猜真值」的机器，而返回的仍是「看起来很正常」的结果 |
| **危险操作守卫** | 默认**开**（0.19.0 起加语义层，见下一张表）；`-guard-allow "orders,order_items"` 放行指定表（支持 `sqlcheck_*` 这种后缀通配） | 认四种形态：`DROP TABLE` / 无 `WHERE` 的 `DELETE` / 无 `WHERE` 的 `UPDATE` / `ALTER TABLE … DROP COLUMN`（CTE 里的写语句也会被下沉判定）。命中就 403 `guard_blocked`，带 `X-LIDB-Danger: <表名>` 且值**等于**表名才放行一次。拒绝记 `guard.deny`、放行记 `guard.confirm`，都进审计。`DELETE /v2/tables/{t}/records?all=1` 走同一守卫 |
| **在线密钥轮换** | 启动时同时给新钥与旧钥：`-enc-key-file new.key -enc-key-old old.key` | 读路径按文件头 `keyID` 选钥，写永远用新钥。后台在 `compactMu` 下逐文件重写，最后一次 `persist` 原子换掉 MANIFEST，再删旧文件、滚新 WAL；向量段只重排「头 + 密文」封装，不重建 HNSW。**做完去掉 `-enc-key-old` 再启动一次**，旧钥才算真丢掉（带上它只是「还能读」，不会往回写） |
| **审计链外部锚定** | `-audit-anchor /var/lib/lidb/audit.anchor -audit-anchor-interval 60s` | 每轮把 `(条数, 链尾 mac)` 追加到库外文件，每行还带自己的 `prev`/`mac` 链。`GET /v2/audit/anchor` 会把锚定文件验一遍，再把审计链重算到锚定条数比对 tail。**这是唯一能抓「整链重算」的东西**：拿写权限的人把整条链重算后 `GET /v2/audit/verify` 依然 `ok:true`，锚定会报 tail 不一致 |

这两条是 0.18.0 的新语义，升级时容易踩：

- **`audit verify` 多了 `unkeyed` 与 `unverifiable` 两个字段**。`unkeyed` 是「当时没配
  `-audit-key-file`，用 SHA-256 签的历史记录」——能发现随手改，挡不住整链重算；
  `unverifiable` 是「用当前密钥算不出来」（比如库里是 HMAC 记录，这次却没给密钥）。
  后者既不算通过也不算篡改，`ok` 会是 `false` 并说明该去补哪个参数。
  记录自带 `mac_kind`，所以**给老库补上审计密钥不会把历史记录刷成「被修改」**。
- **守卫默认开**。升级后第一次跑会挡住所有不在 `-guard-allow` 里的整表操作；自动化脚本
  如果依赖 `DROP TABLE` / 清空表，要么加表名，要么在请求头带 `X-LIDB-Danger: <表名>`。

### 0.19.0 起：表达式行策略、掩码自定义、守卫语义、列归属、第三方时间戳

| 能力 | 怎么开 | 语义与边界 |
|---|---|---|
| **行级策略表达式** | `key add -row-expr "orders=dept = 3 OR lower(owner) = 'me'"`；控制台 `#/keys` 的行规则框直接写 `表=条件` | 求值走执行器本身（同一个 `eval`、同一套类型比较），所以跨列（`amount <= budget`）、函数（`lower/upper/length/trim/abs/round/coalesce/nullif/concat/substr/replace/left/right`）、`IN (SELECT …)`、关联 `EXISTS (SELECT 1 FROM acl WHERE acl.uid = orders.id)` 的语义与 SQL 里写同一句话**完全一致**。读写同一入口：读不到的行写也写不进去。缺列当 NULL（NULL 参与比较 → UNKNOWN → 不放行）。聚合/窗口/占位符在签发时直接拒（策略是逐行判定，`count(*)` 没有意义） |
| **子查询的范围** | 同上 | 策略里的子查询跑在**同一个事务快照、同一份策略**下，不会因为「策略里有子查询」就绕开策略本身（递归深度上限 8 层，超限按拒绝）。签发时若 Key 有 `-tables` 白名单，子查询点到白名单外的表会被**签发失败**挡掉，不会成为越权通道 |
| **掩码格式自定义** | `-mask-col "orders.card_no=keep:4"`、`pattern:xxxx-****-****-xxxx`、`hash`、`tail:4` | `keep:N`/`tail:N` 保留一侧 N 位、其余补 `*`，**长度保留**；值短于 N 时整串遮住（否则值越短露得越多）。`pattern:` 的 `x` 保留对应输入位、`*` 遮住、其余字面量照抄且**不消耗输入位**（`pattern:xxxx-****-****-xxxx` 对 16 位卡号输出 `6222-****-****-1111`）；输入短于模板数据位时整串遮住。`hash` 输出 `#` + sha256 前 8 字节（17 字符）：同值恒等、不可反推，用于「可比对但看不见」。位数越界、模板缺 `*`、模板全 `x` 都在签发时拒 |
| **守卫的语义级判定** | 默认开；`-guard-strict` 再加一档 | `WHERE` 会做常量折叠：`1=1`、`'a'<>'b'`、`2>1`、`NOT false`、`1=1 AND 2>1`、`id='x' OR 1=1` 全部判成**恒真**，与「无 WHERE」同档拦下。反过来，把主键钉死的条件（`id='x'`、`'x'=id`、`id IN ('a','b')`、`id='x' AND status='y'`）**直接放行**——最多动一行，没有「一把抹掉」的风险。含列、含子查询、含 `now()`/`random()` 的表达式一律不当常量（`id IS NOT NULL` 这种语义上恒真的也不冒充，猜错方向会天天误报）。`-guard-strict` 把「有 WHERE 但不限定主键」（`status='paid'`）也要求确认，适合变更窗口期 |
| **列级权限按表归属** | 无开关，默认生效 | 进 SELECT 时建作用域（表名 + 别名），列引用先按限定名找表；裸列名看当前作用域里「声明了这一列的表」有几张：恰好一张→精确判定，多张→歧义（SQL 层本来就报 ambiguous），没有 schema / 派生表 / CTE→**回退全局列名判定**（保守，不漏）。`orders JOIN customers` 里禁了 `customers.phone` 不再挡住 `o.id`，而 `c.phone` 照旧 403 |
| **第三方时间锚（RFC 3161）** | `-audit-tsa https://rfc3161.ai.moda -audit-tsa-ca /etc/ssl/certs/ca-certificates.crt` | 每次锚定都向 TSA 要一个 token，imprint 是这条锚定核心四项（条数/链尾/时间/上一条 mac）的 SHA-256，token 以 base64 追加到 `<anchor>.tsa`；`tsa_hash`/`tsa_time` 也进锚定行并被 HMAC 覆盖。`GET /v2/audit/anchor` 的 `tsa` 段会报 `checked`/`missing`/`chain_fails`/`chain_ok`/`gen_time`/`signer`：删 token、换 token、改锚定行分别是三种不同的失败原因。**TSA 打不通时锚定直接失败**（不会写出一条「看起来有时间戳」的锚定）。不给 `-audit-tsa-ca` 时只验签名自洽、明确标 `chain_ok:false` |

### 0.20.0 起：崩溃一致性、回收与背压（一次外部代码审查的全部 P0/P1）

这一版修的是「看起来能用、挂了才知道」的一类问题。对外可感知的行为变化都在下表里，
没有一条是「留待将来」。

| 项 | 改了什么 | 你现在会看到什么 |
|---|---|---|
| **选票落盘** | term 与 votedFor 写 `raft.state`（tmp→fsync→rename→fsync 目录），授票前必须落盘 | 多节点必须给 `-dir`（默认已给）；`raft.state` 损坏时**拒绝启动**。同一 term 不再可能选出两个主 |
| **WAL 半写** | 追加失败一律截断到记录起点；短写按失败处理 | 掉电后 WAL 尾巴被截断，后续追加不再错位；`wal: truncated N bytes at offset M` 会在启动日志出现一次 |
| **刷盘失败** | imm 未刷完时写请求返回 503（`backpressure`），刷盘失败进只读 + 自动重试 | 高写入压力下会看到 503 `backpressure` / `flush_pending`，**重试即可**，不会再「返回成功但丢数据」。`GET /v2/ready` 返回 503 与原因 |
| **版本与墓碑回收** | `-keep-versions 3`、`-history 24h`；最底层每分钟自回收 | 库不再只涨不跌；删掉的数据不会在更底层复活。超出窗口的历史读返回 400 `history_unavailable` |
| **跨分片批写** | 必须带 `idem` token；后台常驻补偿泵 | 不带 `idem` 的跨片 batch 直接 400；补偿未完成期间读返回 503 `tx_pending` + `Retry-After: 1` |
| **跨表原子** | 同分片走一次 `arc.Update`（真原子）；跨分片明确拒绝 | 同分片多表事务要么全成要么全不成；跨分片返回 `cross_shard_tx` |
| **隔离级别** | 分片库只支持 `READ COMMITTED` | 分片库上 `BEGIN ISOLATION LEVEL REPEATABLE READ` 直接报 `not supported on a sharded database`（此前是「接受但没真做」） |
| **写栅栏** | 下沉到写事务临界区；副本重放不受栅栏限制 | 非主节点写返回 409 `not_leader`；从节点数据仍然能收（曾经因为栅栏挡在重放路径上收不到） |
| **大表遍历** | 索引重建改流式分页，且分页同时受条数与字节预算（2MB）约束 | 百万行表重建索引不再吃 GB 内存；单页返回条数随行大小变化，调用方按 `More`/游标循环即可，功能不变 |
| **跨表事务受策略约束** | `Put`/`Batch`/`BatchMulti` 共用同一个策略校验入口 | 带行策略/列掩码的 Key 把越权写放进 `BEGIN…COMMIT` 也会被拒（此前可以绕过） |
| **越权即整笔回滚** | 策略与守卫拒绝会把事务标脏 | 事务内一次越权（403）后，`COMMIT` 返回 400 `transaction is aborted`，必须先 `ROLLBACK`；此前同一事务里先前缓冲的写照常提交 |
| **历史边界版本** | 回收按「窗口边界那一版必留」重算配额 | 长事务跨过回收窗口后的历史读要么拿到**正确**版本，要么明确 `history_unavailable`，不再返回 `key not found` 这种错答案 |
| **WAL 中段损坏** | 坏点之后仍有完整记录 → 拒绝启动（`ErrWALCorrupt`）；只有尾部残写才截断 | WAL 被外部改坏时服务**起不来**并在日志里给出坏点偏移与「人工截掉 [X,Y) 或从备份恢复」，不再静默丢已提交记录 |
| **跨片事务与改分片数** | 重放按当前路由重算；有 pending 跨片事务时 `Reshard` 返回 409 | 改分片数之后补偿重放不会再写错片；要改分片数请等补偿跑完 |
| **主节点租约** | 多数派认可数不足超过 `2×ElectionTimeout` 即下台；选举带 PreVote；状态暴露 `last_quorum`/`lease_lost`/`lease_error` | 被隔离的主节点会自己下台（不再无限期自认主）；网络抖动不会把 term 抬高 |
| **分片库变更流** | `/v2/changes` 支持分片库：`cursors`（每片水位）+ `round`（轮次快照）；带非零 `since` 直接 400 | 只读副本可以从分片库增量同步；分片库没有全局 ts，用响应里的 `cursors`/`round` 续拉 |
| **fsync 失败** | 进只读、返回 `503 wal_sync_failed`、指标 `lidb_wal_sync_fails_total` / `lidb_wal_error` | fsync 失败时会明确告知「已可见但未持久」，需要**重启**而不是重试；重启后由 WAL 回放决定真相 |

新增的观测字段（`/v2/metrics` 与 `/v2/stats`）：

- `lidb_earliest_ts`：历史回收水位。`/v2/changes?since=` 或历史读早于它 → 400 `history_unavailable`。
- `lidb_bg_error`（0/1）、`lidb_flush_fails_total`、`lidb_retained_wal`、`lidb_tx_pending`：
  对应「后台只读」「刷盘连续失败次数」「等 MANIFEST 才能删的 WAL 数」「没补完的跨片事务数」。
- `lidb_wal_sync_fails_total`、`lidb_wal_error`（0/1）：WAL fsync 失败次数与当前是否处于
  「可见但未持久」的只读状态。非零时**重启**而不是重试。
- `lidb_last_quorum_unix`（见 `/v2/cluster/state` 的 `last_quorum`）：主节点最近一次拿到多数派认可的
  时间；`lease_lost` 非零说明它当过主又因失联下台过。
  四个都非零时，先看 `GET /v2/ready` 的原因，再看这里。

一条命令看清三层一起工作：

```bash
key add -name cs-ro -scope read -tables orders   -row-expr "orders=dept = 3 OR lower(owner) = 'me'"   -mask-col "orders.card_no=pattern:xxxx-****-****-xxxx"
curl -s -H "Authorization: Bearer $K" -d '{"sql":"SELECT id,card_no FROM orders"}' $ADDR/v2/sql
# → 只有 dept=3 / owner=me 的行，卡号形如 6222-****-****-1111
```

### 0.30.0 起：PITR、全文检索、角色与 GRANT、跨分片两阶段提交

这一版补的是「电商/内容场景实际会用到、而之前只能拿外部系统拼」的四件事。
四条都有单测 + 真机端到端验证，不是接口预留。

#### 1) PITR：按提交序号回到过去某一刻

```bash
# 1. 启动时给出归档目录（必须在数据目录之外）
lidb -dir /var/lib/lidb -wal-archive /var/lib/lidb-archive ...

# 2. 基线：任意一次在线快照
lidbctl snapshot -addr https://127.0.0.1:9712 -key $ADMIN -insecure -label daily

# 3. 回到某个提交序号（序号取自 /v2/health 的 ts 或快照报告里的 shard_ts）
lidbctl pitr -base /var/lib/lidb-backups/snap-daily \
             -to /tmp/recovered -ts 62166 \
             -archive /var/lib/lidb-archive -enc-key-file /etc/lidb/enc.key
# → 恢复完成：目标序号 62166，实际应用 62166（基线 62166，读了 37 个归档文件、60858 个批次）
```

| 项 | 行为 |
|---|---|
| **语义** | 「序号 ≤ N 的批次全要，> N 的一律丢弃」。序号是**提交序号**，不是墙钟时间 |
| **归档时机** | memtable 落盘时把旧 WAL 移入归档目录（优先硬链接，跨盘回退拷贝）。归档目录在数据目录内时启动直接失败 |
| **缺口即拒绝** | 归档里缺了 base 之后、cutoff 之前的任何一段，`pitr` 直接报错退出，**不产出半成品目录** |
| **截断判定** | 因 cutoff 主动停下时不做「残尾截断」；只有真的读到坏尾巴才截断 |
| **产出可直接起服务** | 恢复目录会被 `shard.Open` 自检一遍，能打开才算成功 |

安装脚本会顺手建 `$DATA-archive`（默认 `/var/lib/lidb-archive`，属主为运行账户，700），
并把它写进 `ReadWritePaths`。

#### 2) 全文检索：`MATCH … AGAINST`

```sql
CREATE FULLTEXT INDEX ON goods (title, description);   -- 建索引时回填已有行
SELECT id, title FROM goods WHERE MATCH(title) AGAINST('华为 手机') LIMIT 20;
UPDATE goods SET title = '华为 Mate 60 手机壳' WHERE id = 'g1';  -- 旧词自动摘掉
DROP FULLTEXT INDEX ON goods (title);
```

| 项 | 行为 |
|---|---|
| **实现** | 倒排表 `__lidb_fts_idx`（键=表+列+词+主键），词表 `__lidb_fts` |
| **分词** | 中文单字 + 相邻双字，拉丁/数字按 ≥2 字符的连续串。单字母不入索引 |
| **多词** | 取**交集**（AND），最多 64 个查询词、最多取 5 万条命中 |
| **执行方式** | 执行前把 MATCH 改写成 `__lidb_id IN (…)`，仍走普通谓词与分页，代价可预期 |
| **索引维护** | 单行写、批量 INSERT、`BEGIN…COMMIT` 三条写路径都维护；更新按「删旧词、加新词」 |
| **没建索引** | `MATCH` 直接报 `no fulltext index on t(col)`，**不返回空集**（空集会被当成「没有匹配」） |

#### 3) 角色与 GRANT：权限成为库里的对象

```sql
CREATE ROLE analyst;
GRANT SELECT ON goods TO analyst;
GRANT analyst TO ops;              -- 角色继承（ops 拥有 analyst 的全部权限）
GRANT ALL ON orders TO ops;
REVOKE SELECT ON goods FROM analyst;
SHOW GRANTS FOR analyst;
```

签发 Key 时带 `roles`：`POST /v2/keys {"name":"bi","scope":"read","tables":["goods"],"roles":["analyst"]}`。
带角色的 Key 只有角色给的权限：上例里 `SELECT` 通过、`INSERT` 返回 **403**（此前是 400，
越权和写错 SQL 不是一回事，现在区分开）。`REVOKE` 立刻生效，不吃会话缓存。

| 项 | 行为 |
|---|---|
| **谁能改** | 只有 admin 身份的会话。一把 write Key 给自己 `GRANT ALL` 会 403 |
| **权限集** | `SELECT/INSERT/UPDATE/DELETE` + `DDL`（`CREATE/ALTER/DROP` 统一归 DDL），`ALL` 展开成这五项 |
| **通配** | `GRANT SELECT ON * TO r` 给全部表 |
| **兼容** | Key 不带 `roles` 时行为完全不变，仍按 Key 自己的 `scope`/`tables` 判定 |

#### 4) 跨分片写补上预提交阶段

原来的跨分片批写是「redo-only 前滚」：写协调记录 → 逐片执行 → 补幂等结果，
崩溃由协调记录重放兜住。它保证了「最终全部生效」，但**第一片已落盘、第二片才发现
『删的记录不存在 / 本节点不是主 / 文档非法』**时会留下无法撤销的半笔。

现在加了一个**不落盘的预提交阶段**（`engine.Prepare`）：逐片把整批会拒绝的条件判一遍
（主键存在性、CAS 版本、文档合法性、TTL 范围、写栅栏），任何一片不过就整笔返回错误、
**一条都没写、连协调记录都不留**；同一 token 修正后重试仍然有效。

| 项 | 前 | 后 |
|---|---|---|
| 能被判定的错误 | 可能一半已落盘 | **一条都不落盘**，错误信息带 `prepare phase` |
| 崩溃 | 协调记录重放补完 | 不变（重放补完） |
| 隔离 | 不提供（执行期间可能读到中间态） | 不提供（预提交≠隔离，条件在提交时仍可能被改） |
| undo | 没有 | 没有（进 WAL 的写只能前滚，这是设计选择） |
| 前置条件（`if`/CAS） | 跨片一律 400：条件只能在单分片内原子判定 | **支持**：条件按 key 路由到各自分片，在片内判定、随 2PC 一起成败；片间仍不隔离 |

前置条件为什么能放开：一个条件永远只指向一个 key，而 key 的分片是确定的，
所以「条件在片内原子判定」这个前提没变。以前一律拒绝的后果是 SQL 的批量
`INSERT`（每行都带「必须不存在」）在 4 分片上必然 400——跨片下单直接不可用。

### 这些边界仍然存在（都是能力本身的边界，不是刻意留白）：

- 行策略表达式是**逐行判定**：聚合（`count(*)`）、窗口函数、占位符（`$1`）在签发时被拒。
  想在策略里做「本部门平均分以上」这类**跨行**条件，正确做法是物化一张可见性表，
  再用 `IN (SELECT …)`——那样读的是明确的快照，而不是每行都重算一次聚合。
- 掩码是**展示层脱敏**，不是加密：`keep:`/`pattern:` 保留了长度与格式，本身就是信息；
  真正不可逆的需求用 `hash`。列值在库里仍是明文，磁盘上的机密性由 `-enc-key-file` 负责。
- 守卫是**防手滑**，不是权限系统：`-guard-strict` 也拦不住 `WHERE created_at > '2000-01-01'`
  这种「看起来有范围、实际全表」的条件——那要靠行策略。
- 列归属对**派生表/CTE/UNION** 的输出列一律判「未知」，回退到保守判定：这些列可能被重命名、
  被计算，猜它来自哪张基表只会给出一个看起来精确、实际错误的答案。
- 第三方时间戳**不校验 TSA 的吊销状态**（CRL/OCSP）：验签 + 链 + imprint 一致性，吊销要外部工具做。
- 策略 Key 用**单条记录** REST 端点（`/v2/tables/{t}/records/{id}`）没问题，用**列表 / 范围删除 / batch**
  端点会被 403 挡回，要求走 SQL：分页过滤后总会出现空档，宁可让调用方换通道，也不给一个看起来正常、
  实际漏行的列表。
- **分片库不支持 `REPEATABLE READ` / `SERIALIZABLE`**：多片快照不是同一时刻的，声称可重复读就是撒谎。
  要强隔离请用单分片（`-shards 1`）。跨分片**跨表**事务直接拒绝（`cross_shard_tx`），
  同分片多表事务是真原子的。
- **跨分片批写必须带 `idem`**：补偿泵靠它做幂等重放。REST 的 `/batch` 端点不带就 400。
  SQL 通道没有「一次请求」的 id，由分片层生成一次性 token（10 分钟窗口）——
  所以**跨句重试不会被去重**，与单分片模式一致；单句内部（预提交 → 两片写）仍是 2PC 原子的。
- **补偿未完成时整个集群读返回 503**：一笔卡住的跨片事务会让读不可用，直到泵补完。这是
  「明确不可用」优于「返回半成品」的直接代价；`GET /v2/ready` 与 `Shards.TxPending()` 可观测。
- **Windows 上 MANIFEST 只 fsync 文件、不 fsync 目录**：Go 标准库在 Windows 没有目录句柄刷盘的办法。
  Linux/macOS 上是完整的「文件 + 目录」双 fsync。
- **PITR 的「时间点」是提交序号，不是墙钟时间**：没做序号↔时间的映射表，
  「昨天 14:00 的数据」要自己从审计或 `/v2/health` 的 `ts` 反推序号。也没有「恢复到某张表的某一刻」，
  恢复永远是整库整片。
- **全文检索不是搜索引擎**：没有相关度排序（`MATCH` 只是布尔过滤）、没有高亮、没有同义词/停用词，
  也不能与 join/子查询同用（跨表 MATCH 直接报错）。中文用二元切分，召回靠「字」而非「词」。
- **角色是表级权限，不是行级**：行级可见性仍由 Key 的 `policy` 负责，两者叠加生效但不互相替代。
  角色不能授予「库」级（`USE db` 后的整库）权限，只能逐表或 `*`。
- **跨分片仍然没有回滚**：预提交把「可判定错误」的窗口关掉了，但进程在提交中途崩溃时
  仍会出现「部分已落盘、重启后补完」，结果一致但中间态对读者可见（有写屏障挡读）。
  跨分片 `BEGIN`…`COMMIT` 现在可用（单表多行走 2PC：预提交失败零落盘、提交成功两片都在），
  但**跨表 + 跨片**仍不原子：多表提交要后端支持 `BatchMulti`，分片库的多表批写不跨片协调，
  这种组合请在应用层拆开或用单分片。

- **历史窗口之外的读是错误而不是空结果**：`-history` 之外的 `since`、已被回收的版本，返回
  400 `history_unavailable`。想保住一段历史就把 `-history` 调大，或用 `NoteChangesCursor` 的消费者保活。

### 迁移与升级（0.16.x → 0.18.0）

```bash
# 1. 停服务，备份（这一步不能省：迁移是原地重写）
systemctl stop lidb
cp -a /var/lib/lidb /var/lib/lidb.bak-$(date +%F)

# 2. 生成密钥（32 字节随机；放库外，别和数据目录在一起）
head -c 32 /dev/urandom > /etc/lidb/enc.key && chmod 600 /etc/lidb/enc.key

# 3. 离线迁移（明文 → 密文；可重跑，中途失败直接再跑一次）
lidb -encrypt -dir /var/lib/lidb -enc-key-file /etc/lidb/enc.key

# 4. 用加密模式启动
lidb -dir /var/lib/lidb -enc-key-file /etc/lidb/enc.key -audit-key-file /etc/lidb/audit.key
```

**升级后必须重建 Key**：行/列策略是 Key 记录里的新字段，0.16.x 签发的 Key 没有策略
（等价于「不限制」）。要收窄权限就重新签发、吊销旧的。

**老文件怎么办**：0.16.x 写下的明文 SST 是 `ARCSST03`，索引/布隆块没有 flag 字节；
0.17.0 写的是 `ARCSST05`。两种都读得动（按页脚 magic 分流），所以**不加密也能直接升级**；
但新写入一律 `ARCSST05`，回退到 0.16.0 会读不了新文件（不可逆）。加密模式下遇到 `ARCSST03`
仍然拒绝并要求 `-encrypt` 迁移——「开了加密」不能有静默例外。

**0.18.0 → 0.19.0 也不需要数据迁移**：磁盘格式、Key 记录格式、锚定文件格式都没动，换二进制即可。
三点要注意：

- `-audit-tsa` 是**新参数，默认不启用**。启用后每条锚定都要联网拿 token，TSA 打不通时锚定会失败
  （不是静默跳过），长期启用请把 TSA 的可用性当成依赖；`-audit-tsa-ca` 给系统 CA 才做信任链校验。
- 守卫多了语义层判定，`WHERE 1=1` 这类以前能过的写请求现在会 403。上线前先对着自己的脚本
  自查一遍恒真条件，确属人工操作就把表加进 `-guard-allow`（或带确认头）。
  `-guard-strict` 默认关，打开后「有 WHERE 但不限定主键」也要确认。
- 列级权限改成按表归属判定，JOIN 里同名不同表的列**不再误伤**——如果过去因为误伤而放宽过策略
  （比如把某列从 `-deny-col` 里去掉），现在可以收回去。掩码新增 `keep:`/`tail:`/`pattern:`/`hash`，
  老 Key 的 `full`/`last4`/`email` 行为不变。

**0.17.0 → 0.18.0 不需要数据迁移**：磁盘格式没动，换二进制即可。两点要注意：

- 守卫默认开（见上一节），现有自动化里「整表删/改」的动作要先补 `-guard-allow` 或确认头；
- 如果想给已经在跑的库补上 `-audit-key-file`，直接加上就行：旧记录是 SHA-256 签的，
  记录格式里没有算法标记的那批会按 SHA-256 校验（计入 `unkeyed`），不会被判成篡改；
  从这版起新写入的记录带 `mac_kind`，之后就算再来回切换也能各自按自己的算法校验。

**加密迁移报告现在报「重写出的文件数」**：迁移是全库归并，14 个 SST 被合成 1 个是正常的
（旧版本这里会打印 `SST 1 个 / 0.0 MB`，字节数恒为 0，看着像数据被吃掉了）。

**在线换密钥**（0.18.0 起，不用停机）：

```bash
# 1. 生成新钥，两个都带上启动一次
head -c 32 /dev/urandom > /etc/lidb/enc.new
lidb -dir /var/lib/lidb -enc-key-file /etc/lidb/enc.new -enc-key-old /etc/lidb/enc.key

# 2. 日志出现 "key rotation done: SST N 个 …" 后，去掉 -enc-key-old 重启
#    （重启前旧钥只是「还能读」，不会再往回写）
```

轮换要能重跑：中途崩了，再带两个钥启动一次就继续；它只重写「文件头 keyID ≠ 当前钥」的文件。
一个已知的观感问题：轮换与后台压实并发时，压实可能已经把若干旧文件合并成新钥文件，
日志里的 `SST N 个` 只数这次真正重写的文件，会比目录里的文件数少——数据是对的，
判断是否轮换干净看的是「目录里还有没有别的 keyID」。

**升级后第一次 `GET /v2/audit/verify` 会看到 `legacy` 不为 0**：0.16.x 的审计记录没有
`prev`/`mac`，从这版起才开始成链，历史部分无法校验，只能如实计数。`legacy` 之后的部分
一旦出现无 MAC 记录，就会按篡改报错（删中间记录再塞一条假的走不通）。

其它破坏性变更：

- 掉了 `-enc-key-file` 的加密目录**打不开**（`key does not match the data`），备份恢复时必须带上密钥。
- 加密模式下向量段解密到匿名内存，不再是「页可回收的文件映射」：常驻内存回到按段数据量计
  （这是换取密文的代价，写进 `docs/DECISIONS.md` 的 ADR-021）。
- 集合与表共用白名单后，只给了 SQL 表名的 Key 不能再读写任意集合。
- 审计记录的排序 `ts` 从「最后一次提交的逻辑序号」改成「墙钟纳秒并强制单调」：
  旧写法在空库启动时 `ts` 恒为 0，所有审计挤在同一刻度上只按 `seq` 排，而 `seq` 每次启动的
  随机起点可能更小，重启后新记录会排到旧记录前面（生产上实测覆盖掉了一条 0.16 的记录）。
  旧记录键里的 `ts` 仍是小值，会自然排在前面，不影响顺序。

### 不放进程里的事

上面几张表里原先列着的五项（表达式行策略、掩码格式自定义、守卫语义判定、第三方时间锚、列归属解析）
在 0.19.0 已经全部实现。还留在这里的几条是**职责划分**，不是能力缺口：

| 事 | 放哪做 |
|---|---|
| WAF / IPS 规则 | 放在反代做。进程内只有限流（`-rate-limit`）与守卫，SQL 注入式的「猜列名」在策略层被挡，但通用 Web 攻击规则不属于数据库职责 |
| 备份加密的命令行工具 | 备份就是拷贝数据目录：目录已是密文（`-enc-key-file`），所以备份天然是密文，不需要单独的加密工具；代价是**密钥丢了备份就是一堆字节**，密钥必须异地保存 |
| TSA 证书吊销检查（CRL/OCSP） | 时间戳验签 + 信任链 + imprint 一致性已做；吊销状态查询需要额外的网络与缓存策略，用 `openssl ts -verify -crl_check` 这类外部工具补 |
| 跨行/聚合形态的行策略 | 策略是逐行判定，聚合与窗口在签发时被拒。跨行可见性用物化表 + `IN (SELECT …)`，见上一节 |

### Key 泄露了怎么办

```bash
lidbctl key ls                      # 找到那把的指纹
lidbctl key rm -fingerprint <前12位> # 立刻作废（下一次请求就 401）
lidbctl key prune -keep <还在用的指纹> # 或者一次性作废除保留项以外的全部
lidbctl audit -limit 50             # 看它在你发现之前干了什么
```

只存摘要意味着**泄露的 Key 无法「查回明文」**，但指纹足够定位与吊销。
如果泄露的是会话 token，改密会作废该账户全部会话；如果连 admin 都怀疑被拿走，走 `-reset-admin` 离线重置。

---

## 2. 启动参数

| 参数 | 默认 | 说明 |
|---|---|---|
| `-addr` | `:9712` | 唯一对外端口：管理台 + JSON API + SQL 通道都在上面 |
| `-dir` | `data/lidb` | 数据目录（旧版本用 `data/arcdb`，升级时用 `-dir` 指过去即可） |（Windows 写 `.\data` 或 `D:\LIDB\data`） |
| `-web` | `web` | 管理台静态目录；传空串 `""` 只开接口 |
| `-shards` | `1` | 分片数；目录里已有分片清单时以清单为准 |
| `-block-cache-mb` | `64` | 每片块缓存 |
| `-compact-mbps` | `0` | 每片压实限速（MiB/s），0 不限 |
| `-ttl-sweep` | `30s` | 过期记录清理周期，0 关闭 |
| `-vec-seg-size` | `20000` | 向量索引每段条数，越小越省内存、检索多归并几段 |
| `-node` | 空 | 集群节点 ID；空 = 单机（不选举、不加写栅栏） |
| `-peers` | 空 | 其它节点 `id=url`，逗号分隔 |
| `-cluster-token` | 空 | 集群端点共享密钥，配了 `-peers` 就必须给 |
| `-election-timeout` | `2s` | 多久没心跳开始竞选 |
| `-heartbeat-interval` | `300ms` | 主发心跳的间隔 |
| `-sql` | 开 | 在主端口上开 `POST /v2/sql` |
| `-migrate` | — | 把旧名系统表搬成 `__lidb_schema` 后退出（不监听端口，用于更名前的老目录） |
| `-reset-admin` | — | 离线把 admin 密码重置为随机值并打印一次后退出（忘记凭据时用） |
| `-passwd <用户>` | — | 离线设置指定账户的密码（stdin 或 `LIDB_PASSWORD`），改完退出 |
| `-tls-cert` | 空 | PEM 证书；与 `-tls-key` 同时给才启用 HTTPS，只给一个直接退出 |
| `-tls-key` | 空 | PEM 私钥；必须与 `-tls-cert` 成对 |
| `-metrics-public` | 关 | 让 `/v2/metrics` 免鉴权（默认要 read Key） |
| `-enc-key-file` | 空 | 静态加密密钥文件（32 字节或 64 位 hex）。给了就要求全库密文，遇到明文目录拒绝启动 |
| `-encrypt` | — | 离线把数据目录迁成密文后退出（需同时给 `-enc-key-file`，且服务已停） |
| `-audit-key-file` | 空 | 审计链的 HMAC 密钥（32 字节）。不给时退化成纯哈希链，`verify` 会报 `keyed=false` |
| `-audit-mirror` | 空 | 每条审计同时追加写的库外文件（append-only） |
| `-audit-anchor` | 空 | 审计链外部锚定文件；每轮把 (条数, 链尾) 追加进去并自带 mac 链 |
| `-audit-anchor-interval` | `60s` | 锚定间隔；链路没变化时跳过 |
| `-enc-key-old` | 空 | 在线轮换用的旧钥（只读）；必须与 `-enc-key-file` 同时给，轮换完去掉 |
| `-guard` | 开 | 危险操作守卫：`DROP TABLE` / 无 `WHERE` 的 `DELETE`/`UPDATE` / `DROP COLUMN` 需确认头 |
| `-guard-allow` | 空 | 守卫放行的表（逗号分隔，支持 `sqlcheck_*` 后缀通配） |
| `-keep-versions` | `3` | 每个 key 至少保留几个版本（最底层强制为 1）；见 ADR-034 |
| `-history` | `24h` | 历史读窗口；`0` 表示不保留历史（历史读直接报 `history_unavailable`） |
| `-rate-limit` | `0` | 单 Key 每秒请求数（0=关闭）。生产建议打开 |
| `-rate-burst` | `0` | 单 Key 突发容量；0 表示取 `2 × rate-limit` |
| `-rate-limit-global` | `0` | 全进程每秒上限；0 表示取 `20 × rate-limit` |
| `-require-hardening` | `false` | 严格启动：fsync、静态加密、审计密钥、审计锚定、TLS 任一缺失，或密钥/锚定文件落在数据目录内，就**拒绝启动**（`LIDB_REQUIRE_HARDENING=1` 等价）。生产建议开，开发机别开 |
| `-version` | — | 打印版本与平台后退出 |

**端口固定 9712**：管理台、JSON API、SQL 通道都走它。1024 以上的端口不需要 root。
真要改，只改 `-addr` 一处，再同步 systemd / `sc.exe`、防火墙、调用方 base URL。

环境变量同名可用：`ADDR`、`LIDB_DIR`、`LIDB_WEB`、`LIDB_SHARDS`、`LIDB_NODE`、`LIDB_PEERS`、
`LIDB_CLUSTER_TOKEN`、`LIDB_SQL`、`LIDB_TLS_CERT`、`LIDB_TLS_KEY`、`LIDB_METRICS_PUBLIC`、
`LIDB_FSYNC=0`（关闭默认的每提交 fsync）、`LIDB_ENC_KEY_FILE`、`LIDB_AUDIT_KEY_FILE`、`LIDB_AUDIT_MIRROR`、
`LIDB_RATE_LIMIT`、`LIDB_RATE_BURST`、`LIDB_RATE_LIMIT_GLOBAL`、
`LIDB_AUDIT_ANCHOR`、`LIDB_ENC_KEY_OLD`、`LIDB_GUARD`、`LIDB_GUARD_ALLOW`（`-audit-anchor-interval` 没有环境变量，用命令行给）。

`LIDB_FSYNC` 默认开启（每次提交都 fsync）。把它设成 `0` 会变成组提交的异步 fsync：
掉电可能丢最后几十毫秒的已确认写入，写入吞吐略升。只有在可重放的导入/压测场景才该关。

---

### 跑 SQL（自家通道，不需要任何驱动）

SQL 落在自研引擎上：表 = 文档表，列 = JSON 顶层字段，主键是 `id`。对外只有一条通道——
`POST /v2/sql`，鉴权用同一把 API Key（read / write / admin）。

```bash
# 交互式终端：\dt 列表、\d users 看结构、\q 退出
./lidbctl sql -addr http://127.0.0.1:9712 -key $KEY

# 一条语句（给脚本/CI 用）
./lidbctl sql -key $KEY -c "SELECT id, name FROM users ORDER BY id"

# 整段脚本走管道，按分号切开逐条执行，出错即停
echo "CREATE TABLE t (id TEXT PRIMARY KEY, n INT); INSERT INTO t VALUES ('a',1);" | ./lidbctl sql -key $KEY
```

```powershell
# Windows 一样
.\lidbctl.exe sql -key $KEY -c "SHOW TABLES"
```

任何能发 HTTP 的语言都能直接跑，不用装驱动：

```bash
curl -s -X POST http://127.0.0.1:9712/v2/sql \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"sql":"SELECT COUNT(*) FROM users"}'
# {"columns":["count"],"rows":[[3]],"tag":"SELECT 1","affected":0}
```

能用的语句：`CREATE TABLE`（`PRIMARY KEY`、`NOT NULL`、`DEFAULT`、`UNIQUE`、`CHECK`、`REFERENCES` 与表级多列
`FOREIGN KEY`、`ON DELETE RESTRICT/CASCADE/SET NULL/SET DEFAULT`、`DEFERRABLE INITIALLY DEFERRED`；类型
`int/float/decimal/date/timestamp/bool/text/json`）、`DROP TABLE`、`CREATE [UNIQUE] INDEX`（单列与复合）、
`ALTER TABLE`（加列/删列/改列名/改表名）、`INSERT`（多行、`INSERT … SELECT`）、`UPDATE`、`DELETE`、
`SELECT`（`WHERE` / `ORDER BY`（含序号）/ `LIMIT` / `OFFSET` / `DISTINCT` / `GROUP BY` / `HAVING` /
`COUNT·SUM·AVG·MIN·MAX` 与 `COUNT(DISTINCT …)` / `LIKE` / `IN` / `BETWEEN` / `IS [NOT] NULL` / `||` 连接）、
`INNER/LEFT/RIGHT/FULL/CROSS JOIN`、子查询（含关联）、派生表、`WITH`（含 `WITH RECURSIVE`，主体可接
`INSERT/UPDATE/DELETE`）、`UNION` / `UNION ALL`、窗口函数（含命名窗口与 `ROWS`/`RANGE` 帧、`LAG`/`LEAD`）、
`BEGIN [ISOLATION LEVEL …]` / `COMMIT` / `ROLLBACK` / `SAVEPOINT`、`ANALYZE`、`EXPLAIN`、
`SHOW TABLES`、`DESCRIBE t`。参数化用 `$1…$n`，值放 `params` 数组。

解析器、执行器、优化器都是自研的；不支持的写法直接报错，不会静默返回错结果。`UPDATE` / `DELETE`
不带 `WHERE` 也会被拒绝（要清空表请 `DROP TABLE`）。

**列表页怎么写才快**（0.23.1 起，实测 12 万行）：

- 主键有序翻页是**走的区间扫描**，毫秒级：`ORDER BY id [DESC] LIMIT n`、`WHERE id LIKE 'p:1:%' ORDER BY id [DESC] LIMIT n`、
  `WHERE id > 'last' ORDER BY id LIMIT n`。`EXPLAIN` 会显示 `PrefixScan` / `RangeScan`，看到 `SeqScan` 就是没走。
- 两类写下来不下推（结果对，但慢）：`id >= 'x'`（引擎只有前缀区间和严格大于，没有「含下界的无上界区间」）、
  `WHERE id > 'x' ORDER BY id DESC`（逆序扫描只能表达上界）。
- **按时间排序的列表，请把时间做进主键**：`post:<board>:<ts>:<seq>`、`note:<user>:<ts>:<id>`。
  这样「某个板块最新 20 条」「某个用户最近笔记」都是前缀 + 逆序，毫秒级；
  写成 `ORDER BY created_at DESC` 则是全表内存排序（12 万行约 0.44 秒，随行数线性涨）。
- `ORDER BY <非主键列>` 不做排序索引下推，原因见 README「仍不支持」——索引里同值行的次序与稳定排序不同，
  在 LIMIT 边界上会返回不同的行。

**批量写**：一条 `INSERT ... VALUES (...),(...)` 是一次原子批提交（一次网络往返、一次 ack），
不是逐行提交，且整条语句要么全生效要么全不生效。引擎单批上限 1000 行，超过会按 1000 切批，
**批与批之间不原子**——中途失败时错误信息里会写明已经提交了多少行。要严格原子就自己拆成 ≤1000 行的多条语句。

**三件必须知道的事**：

1. 一次请求只收一条语句。要跨请求的多语句事务，请求体里带同一个 `session` 字段（空闲 2 分钟回收，
   未提交的事务会回滚）；不带 `session` 时发 `BEGIN` 会明确报错，不会返回一个空转的 `BEGIN`；
2. 通道没有 TLS，Key 是明文过网的：对外请放内网、加反向代理或套隧道；
3. `ORDER BY` 的 NULL 恒排最后；DDL 在事务里隐式提交且不回滚；跨表事务不是全局原子。

---

## 2.9 Web 控制台（`-web web` 托管，工作台 + 运维视图）

浏览器打开 `http://127.0.0.1:9712/` 默认进**工作台**（对象树 / 多标签 / 数据网格 / 状态栏），形态按数据库客户端来：
左边连接与表/列，中间多标签，右边属性，底部状态栏。

**登录用账号密码**：首次进入（且本会话还没凭据）会直接弹出登录框，填用户名密码即可；右上按钮随后显示你的用户名，点它可以退出。
**API Key 是辅路**：同一个框里折着一栏「改用 API Key」，给脚本、报表、只读调用用——它不绑定登录会话，也不便于追责，
日常操作请走账号。凭据只存浏览器 localStorage，不落服务端。

工作台能直接做完日常增删改查：

| 动作 | 怎么做 |
| --- | --- |
| 建库 | 顶栏「新建库」→ 填库名（字母数字 `_` `-`，不能带点）→ 自动切到新库；也可以 `CREATE DATABASE shop` |
| 建表 | 右键库 →「新建表」→ 列网格填列 →「建表」（落在该库；默认库的表名不带前缀） |
| 看数据 | 树里点表名（或右键「浏览数据」）→ 新标签打开网格；列头带类型，主键列可点排序 |
| 改一个值 | 双击单元格 → 输入 → Enter（发 `UPDATE … WHERE 主键 = …`）；Esc 取消。无主键表自动只读 |
| 加一行 | 三个入口：工具栏蓝色「新增行」／网格末尾「+ 新增一行」／右键表「插入行」→ 表格顶部出现编辑行 → 填完 Enter 或点「保存」 |
| 删几行 | 勾选行 → 「删除行」→ 页内确认浮层 |
| 筛选 | 工具栏输入 `WHERE` 子句（如 `status = 'paid'`）→ 回车 |
| 翻页 | 底部 `\|‹ ‹ 页码 › ›\|` + 每页 50/100/200/500；底部同时显示当前 SQL、行区间与耗时 |
| 跑 SQL | 顶栏「查询」→ `Ctrl/Cmd+Enter` 执行，有选区只跑选区，可勾 `EXPLAIN` |
| 改结构 | 右键表 →「设计表」：列网格加列/删列，右侧预览 `ALTER` 序列；新建表填表名与列后「建表」 |
| 导出 | 工具栏「导出 CSV」导出当前页 |
| 删库 | 右键库 →「删除库」→ 页内确认（该库所有表与数据一起删，默认库不给删） |

删除表、删除行、执行 DDL 都走页内确认浮层（不用浏览器原生 `confirm`），确认后自动补 `X-LIDB-Danger` 头再发。

运维视图在同一页面，改 hash 即到：`#/ops/backup`、`#/ops/repl`、`#/ops/server`、`#/ops/metrics`、`#/ops/audit`、`#/ops/api`、
`#/security/keys`、`#/security/users`、`#/data/vectors`、`#/overview`；侧栏「工作台」回到 `#/wb`。

| 页面 | 能做什么 |
| --- | --- |
| 概览 | `/v2/ready` 状态、请求/读/写/错误/Key/SST/内存表计数、LSM 分层与块缓存命中、向量集合、下一步入口 |
| 安全 | API Key 签发（表白名单、DDL、有效期、行规则、隐藏列、掩码列）、列表与吊销；账户页身份、自改密码、建号、重置、删除 |
| 向量 | 集合列表、写入向量、HNSW topK 检索 |
| 备份与恢复 | 在线快照创建；历史列表（label/目录/时间/分片/文件/大小/清单状态）；逐份**校验**（真还原一遍）；**还原到新目录**并给出切换与回退命令 |
| 复制与高可用 | 本实例 HA 状态（模式/租约剩余/持有者/仲裁/自动提升）；填 repl token 后看分片 head、半同步计数、`retain_floor`、每个从库的 ts/lag/stale |
| 服务与集群 | 版本/地址/数据目录/分片/运行时长、能力开关（快照/校验/恢复/复制/SQL）、主/从/仲裁拓扑 |
| 审计 | 链校验（`/v2/audit/verify`）、手动锚定（`/v2/audit/anchor`）、记录分页（seq/actor/action/target/mac） |
| 指标 | `/v2/metrics` 的 Prometheus 文本解析成表（需 read 权限） |
| 接口 | `/v2` 契约分组与 curl 示例 |

**数据页的读写纪律**：有 schema 的 SQL 表（`SHOW TABLES` 能命中）走 SQL —— 列表是 `SELECT * FROM t ORDER BY 主键 LIMIT n OFFSET m`（底部固定显示这条 SQL），
写入是 `INSERT` 或双击单元格发 `UPDATE … WHERE 主键 = …`，删除按勾选行的主键拼 `WHERE ... OR ...`。没有 schema 的表走 `/v2/tables` REST（`prefix`/`after`/`limit`、TTL）。
**不要用 REST 往 SQL 表里写**：REST 不过 schema 与二级索引，写入后 REST 能读回、`count(*)` 会 +1，
但 `WHERE 主键 = ...` 与按主键排序都命中不到（缺列读成 NULL）。已经有这类记录时，用 `DELETE /v2/tables/{t}/records/{id}` 清掉再按 SQL 重写。

控制台的 CSP 是 `default-src 'self'`，页面上写了内联 `style=` 会被浏览器拒绝执行（console 报 violation），改样式只能落 class。

---

## 3. 从旧版（ARCDB）升级

0.10.2 起系统表从 `__arcdb_schema` 改名 `__lidb_schema`。老目录直接启也能读（读路径兜底），
但建议先跑一次迁移把它搬正，之后就不依赖兜底逻辑：

```bash
./lidb -migrate -dir /var/lib/lidb      # 幂等：第二次跑会显示 0/1
```

迁移只改系统表的名字，不动记录；跑完正常起服务，`lidbctl sql -key K -c "SHOW TABLES"` 能看到原来的表。

---

## 3. 常驻运行

### Linux：systemd

```ini
# /etc/systemd/system/lidb.service
[Unit]
Description=LIDB
After=network.target

[Service]
Type=simple
User=LIDB
ExecStart=/opt/lidb/lidb -addr 127.0.0.1:9712 -dir /var/lib/lidb -web /opt/lidb/web
Restart=on-failure
RestartSec=3
# 正常停止会走优雅停机：先关监听、再把 WAL 刷完
KillSignal=SIGTERM
LimitNOFILE=65535

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload && sudo systemctl enable --now LIDB
journalctl -u LIDB -f          # 看日志（含首次启动的 bootstrap key）
```

### 没有 systemd 的机器：`scripts/supervisor-db.sh`

单机/容器环境里常常没有 systemd，而**没人看护的进程迟早会不见了而你不知道**——
0.22.0 升级时就撞到一次：生产进程在 01:24 之后消失，`out.log` 里没有 `stopped`（不是优雅退出），
内核日志里也没有 OOM 记录，于是从「进程没了」到「人发现」之间没有任何信号。

```bash
cd /opt/lidb
setsid nohup bash scripts/supervisor-db.sh >> supervisor-db.log 2>&1 &
```

每 5 秒检查一次（`CHECK_INTERVAL` 可改），判据是「`comm=lidb` 且命令行带 `-addr 0.0.0.0:9712`」，
不匹配就调 `start.sh` 拉起来并记一行日志。两条硬规则：

- **只认精确进程名 + 参数**：`pkill -f` 会连带杀掉命令行里含同一地址的从库、甚至自己的 shell（实测踩过）；
- **进程在但 `/v2/health` 不答时只记日志、不杀**：它可能在刷盘或压实，
  杀掉一个正在做正确事情的进程是更坏的故障。

停库时先 `touch .supervisor-stop`，再停看护进程，否则它会把库立刻拉回来。

实测：`kill -9` 生产进程（pid 21775）→ 5 秒后看护拉起新进程（pid 22007）→ `/v2/health` 200。

### Windows：注册成服务

两种办法，选一个：

1. **sc.exe（系统自带）** —— `sc` 不能直接拉起普通控制台程序，需要一层包装：

   ```powershell
   sc.exe create LIDB binPath= "C:\LIDB\lidb.exe -addr :9712 -dir C:\LIDB\data -web C:\LIDB\web" start= auto
   sc.exe start LIDB
   sc.exe query LIDB
   ```

   注意 `binPath=` 后面必须有一个空格。这样起的进程在停止时是被强制终止的，
   重启后靠 WAL 恢复（LIDB 的崩溃恢复就是走这条路，数据不会坏，但最后几十毫秒的未刷盘写会丢）。

2. **NSSM**（推荐，能发 Ctrl+C，走优雅停机）：

   ```powershell
   nssm install LIDB C:\LIDB\lidb.exe
   nssm set LIDB AppParameters "-addr :9712 -dir C:\LIDB\data -web C:\LIDB\web"
   nssm set LIDB AppDirectory C:\LIDB
   nssm set LIDB Start SERVICE_AUTO_START
   nssm start LIDB
   ```

   在 NSSM 的 `Shutdown` 页把 `Ctrl+C` 勾上，停服务时就会优雅停机。

### 前台调试

```bash
./lidb -addr 127.0.0.1:8081 -dir /tmp/lidb-test -web ""   # Linux
.\lidb.exe -addr 127.0.0.1:8081 -dir .\tmp-test -web ""     # Windows
```

`-web ""` 只开接口，适合自动化测试。`Ctrl+C` 停止（两个平台都一样）。

---

## 4. 数据放在哪、怎么备份

```
data/
├── MANIFEST          当前 SST 文件清单（每次刷盘/压实后原子替换）
├── wal/              预写日志（崩溃恢复靠它）
├── *.sst             不可变数据文件
└── idx/<collection>.vec/
    ├── seg-000000.vseg   已封盘的向量段（只读）
    ├── seg-000000.tomb   该段的删除标记
    └── ids.json          段内 id → 全局 id 映射
```

分片模式则是 `data/shard-00/`、`data/shard-01/`…，每个分片一套上面的结构，
外加一个 `SHARDS` 清单（N 的唯一真相）。

**冷备**：停服务 → 整目录拷走 → 起服务。Windows 用 `robocopy` 或直接复制文件夹都行。

```bash
# Linux：停机备份 + 打时间戳
systemctl stop LIDB && tar -czf lidb-$(date +%F).tar.gz -C /var/lib LIDB && systemctl start LIDB
```

```powershell
# Windows
Stop-Service LIDB
Compress-Archive -Path C:\LIDB\data -DestinationPath C:\backup\lidb-$(Get-Date -Format yyyyMMdd).zip
Start-Service LIDB
```

### 在线快照（0.21.0 起，服务不停）

冷备要停服务，电商/论坛这类业务停不起。0.21.0 起服务端可以直接导出**一致快照**：

```bash
# 服务端开放备份入口（不配这个参数，/v2/admin/snapshot 根本不注册）
./lidb -addr :9712 -dir ./data -enc-key-file ./enc.key -backup-root /var/backups/lidb

# 客户端触发（admin key；label 只能是 [A-Za-z0-9][A-Za-z0-9._-]{0,63}，不能给路径）
curl -X POST -H "Authorization: Bearer $ADMIN_KEY" \
     -H 'Content-Type: application/json' -d '{"label":"nightly-20261210"}' \
     http://127.0.0.1:9712/v2/admin/snapshot
# → {"snapshot":{"dir":"/var/backups/lidb/snap-nightly-20261210","shards":1,
#               "shard_ts":[505690],"files":18,"bytes":34403137,"elapsed_ms":169}}

# 或者用 ctl（不用记 header）
./lidbctl snapshot -addr http://127.0.0.1:9712 -key $ADMIN_KEY -label nightly-20261210
```

快照目录里是什么：`MANIFEST` + 被它引用的那批 `*.sst` + `snapshot.json`（说明文件：分片数、
每片提交序号、文件数、字节数）。**没有 WAL**——WAL 里是快照点之后的写，带进去就不一致了。

一致性口径（这是运维必须知道的边界）：

- 单库：快照对应**一个确定的时间点**，边界等于「最后一条已全部落进 SST 的写入」的序号，
  即 `snapshot.json` 里的 `shard_ts[0]`。恢复出来的库 `last_ts` 与它完全相等。
- 分片：每片各自一个时间点，片与片之间差一次拷贝的时长。LIDB 里跨分片原子提交是被**拒绝**的
  （见 DECISIONS ADR-042），不存在「A 片已提交、B 片未提交」的中间态，所以这个差值不影响任何一笔业务。
- 快照期间**读写照常**（只挡 `lidbctl reshard` 与关库），代价是拷一份数据的时间与磁盘 IO。
- 加密库的快照仍是密文（`MANIFEST` 也是加密的），**恢复时必须给同一把 `-enc-key-file`**。

### 恢复演练（这条命令本身就是验收）

```bash
# 把快照还原到空目录、打开、逐片核对提交序号，最后打印表清单与记录数
./lidbctl snapshot-verify -from /var/backups/lidb/snap-nightly-20261210 -enc-key-file ./enc.key

# 真要恢复：停服务 → 还原 → 起服务
systemctl stop LIDB
./lidbctl restore -from /var/backups/lidb/snap-nightly-20261210 -to /var/lib/lidb/data.new -enc-key-file ./enc.key
mv /var/lib/lidb/data /var/lib/lidb/data.broken && mv /var/lib/lidb/data.new /var/lib/lidb/data
systemctl start LIDB
```

还原会做三件事：只拷 `MANIFEST`/`*.sst`（不把别人的杂物带进数据目录）、检查 `MANIFEST` 存在
（缺了报 `ErrSnapshotIncomplete`，不会给你一份空库）、再打开一次并逐片核对序号（对不上报错）。

**备份策略（RPO）**：快照是「按时刻」的，RPO 等于两次快照的间隔。业务侧要更小 RPO 就用
`/v2/changes` 增量拉到一个从库（见 §5）。不要用「拷正在写的目录」当备份——那会拷到
一半旧一半新的 SST，恢复起来是坏库。

### 结构体检（`lidbctl check`，0.22.1 起）

```bash
# 对着「线上副本」或「已停机的库」跑；不要对着正在服务的目录跑（会抢目录独占）
./lidbctl check -dir /backup/snap-health -enc-key-file ./enc.key
```

检查三件事，都是「进程照跑、接口照答，只是某些键查不到」的那类问题：

- L1 及以上**层内文件的键区间不得重叠**。读路径对 L1+ 按区间定位单个文件，
  一旦重叠就只会查到其中一个，另一份数据等于消失；
- 每个 SST 能被完整迭代，且实际首末键与 `MANIFEST` 记录一致；
- `MANIFEST` 的文件清单与层结构、目录里的文件对得上。

命令是只读的（不刷盘、不压实、不删文件），通过时打印
`结构校验通过：N 个分片，无层内重叠、无不可读文件、清单与层结构一致（耗时）`，退出码 0；
有问题逐条打印 `shard X: LY num: 原因`，退出码 1。

> 这条命令是 0.22.1 的产物：0.22.0 及更早的压实存在一个「L0 两段不相连的键区间合并后，
> 新文件把下一层中间的文件盖住」的缺陷，表现为层内区间重叠、重启后一批键查不到
> （本地复现概率约 1/40，丢 78 个键）。修复见 DECISIONS ADR-053。
> 升级到 0.22.1 后，请对一份**升级前的快照**跑一次 `check`，确认历史数据没有踩到。

**升级**：停服务 → 换新二进制 → 起服务。数据格式向后兼容；反过来的降级不保证。

---

## 5. 分片与集群

### 分片（单机多核提速）

```bash
./lidb -addr :9712 -dir ./data -shards 4
```

之后改分片数不需要重灌（服务必须先停）：

```bash
./lidbctl reshard -dir ./data -shards 8     # 4 → 8，逐片核对条数
./lidb -addr :9712 -dir ./data             # 不传 -shards，自动跟随清单
```

`lidbctl` 另外两个子命令（都要停服务）：

```bash
./lidbctl tables  -dir ./data                       # 每张表多少条、各类键数量
./lidbctl verify  -dir ./data -table orders         # 只读比对记录与索引
./lidbctl verify  -dir ./data -table orders -fix    # 顺手修掉
```

### 集群（自动选主）

> **先读这一段再看命令。** 集群模式目前只有选主，**没有数据复制**：`-peers` 之间不传 WAL、不传 SST。
> 实测三节点（leader 上写 50 条全部返回 200，`kill -9` leader，新主当选后
> `SELECT COUNT(*) FROM orders` 报 `table does not exist`）——**故障切换丢掉主上全部已确认写入**。
>
> 所以 0.21.0 起带 `-peers` 启动会**直接拒绝**，除非显式加 `-allow-no-replication` 表示
> 「我知道这不是 HA，只要自动选主」。`/v2/cluster/status` 也会固定回报
> `"replication":"none"`、`"ha_safe":false`。
>
> 要让数据真的不丢，用 **单机主库 + `replica` 从库**（见下一节），或等日志复制落地。
> 把 `-peers` 当 HA 用是这里唯一会**静默**丢数据的地方，因此做成启动即拦。

三台机器，各自一条命令，`-peers` 里排除自己（`-allow-no-replication` 为上述显式确认）：

```bash
# n1
./lidb -addr :9712 -dir /data/n1 -node n1 -cluster-token s3cret \
  -peers "n2=http://10.0.0.2:9712,n3=http://10.0.0.3:9712" -web "" \
  -allow-no-replication
```

```powershell
# Windows 节点
.\lidb.exe -addr :9712 -dir D:\n1 -node n1 -cluster-token s3cret `
  -peers "n2=http://10.0.0.2:9712,n3=http://10.0.0.3:9712" -web "" `
  -allow-no-replication
```

看谁在主：

```bash
curl -H 'X-Arc-Cluster-Token: s3cret' localhost:9712/v2/cluster/status
```

只有主能写，写从节点会得到 `409 not_leader` 与响应头 `X-Arc-Leader`。
数据复制走 `/v2/changes` 拉取或 `/v2/merge` 推送两条旁路（不是日志复制），
冲突按 `(ts, origin)` LWW 合并。**「哪个节点是主」不保证永远一致，写之前要么问状态、要么按 409 改道。**

### 日志复制：主从（0.22.0 起，真 HA）

0.22.0 起有**物理 WAL 复制**：主库按提交序号（ts）把 WAL 记录吐给从库，从库按原 ts 落盘。
从库的 `(ts, 数据)` 与主库逐条相同，所以提升（promote）之后不需要任何转换，也不需要
「先追平再切」这种靠人判断的动作。

> 与上一节 `-peers` 的区别：`-peers` 只有选主、没有复制（已做成启动即拦）。
> 与 `./replica`（旁路逻辑复制）的区别：那个按 LWW 合并、丢事务边界，只适合跨版本追平；
> 这里复制的是 WAL 本身，是给故障切换用的。

**第一步：从库先建基线。** 空目录直接拉会拒绝启动（那不是「从头复制」，而是缺一截数据）：

```bash
# 主库在线快照（服务不停，0.21.0 起）
./lidbctl snapshot -addr http://10.0.0.1:9712 -key <admin key> -label base
# 还原到从库的目录（必须为空）
./lidbctl restore -from ./snapshots/snap-base -to /data/r1
```

**第二步：主库开复制端点，从库跟随。**

```bash
# 主库：-repl-token 是复制专用密钥（不复用业务 Key：拿到它就能把全库拉走）
./lidb -addr :9712 -dir /data/n1 -repl-token <repl secret>

# 从库：只读，按主库的 ts 落盘
./lidb -addr :9713 -dir /data/r1 -replica-of http://10.0.0.1:9712        -replica-id r1 -repl-token <repl secret>
```

从库会拒绝一切本地写（`read-only replica`），只接受 apply。起步自检：本地空而主库非空 → 报错要求
先 bootstrap；本地比主库新 → 拒绝启动（它跟过别的主库）。

**第三步：想看「从库追到哪」：**

```bash
curl -H 'X-Arc-Repl-Token: <repl secret>' localhost:9712/v2/repl/status
# {"head_ts":[420],"replicas":{"r1#0":{"ts":420,"lag_secs":0,"stale":false}},
#  "retain_floor":420,"sync_need":0,"sync_active":1}
```

主库据此保留 WAL：`retain_floor` 就是「所有活跃从库确认到的最小 ts」，删 WAL 不会越过它。
从库落后超过 `-repl-stale-after`（默认 20s）就不再拖住水位——一个长期下线的从库不能让磁盘无限涨。

**第四步：半同步（`-repl-sync N`）。** 要求 N 个从库确认后才返回：

```bash
./lidb -addr :9712 -dir /data/n1 -repl-token <s> -repl-sync 1 -repl-sync-timeout 2s
```

语义必须说清：超时返回的错误是 `replica did not acknowledge the commit in time`，
**这条提交已经落盘且可读**，重试会写两次。这是半同步的固有代价——只能选「不等」（异步）
或「等到死」（可用性归零），这里选明确失败。实测（本机三节点，need=2）：
两个从库都在时写 18ms；停掉一个从库后写 2017ms 报错，且该行仍可 `SELECT` 到。

写延迟由复制端点的**长轮询**决定，不是轮询间隔：从库追平后请求挂在主库
（`-repl-hold`，默认 1s），主库下一次提交立刻返回。实测同一套配置：
没有长轮询时每笔半同步写 200ms（= 轮询间隔），有长轮询后 13ms。

`-repl-sync` 的启动闸门：主库启动时若**从未有从库注册过**槽，直接拒绝启动
（否则每笔写都会失败，和「数据库坏了」无法区分）。从库注册过但此刻离线**不会**拦住启动——
重启后从库一个轮询周期内就回来了。

**第五步：切换（主库挂了）。** 旧的从库目录里有 `replica.state` 标记，**不带 `-promote` 起主库会被拒绝**
（防双主是这类系统最贵的故障）：

```bash
# 1) 确认老主库已停（或已隔离），2) 清标记
./lidbctl promote -dir /data/r1
# 3) 起成主库（今后就是普通主库了）
./lidb -addr :9713 -dir /data/r1 -repl-token <s>
```

实测演练（9750 主 + 9751/9762 两从，各 200/51 条）：写满 → `kill -9` 主 → 从库仍可读
（53 条，含一条「未被确认但已提交」的写）→ `promote` → 新主可写且数据全在。

**参数一览**

| 参数 | 侧 | 作用 |
| --- | --- | --- |
| `-repl-token` | 两侧 | 复制端点密钥，同时是「从库认主库」的凭据 |
| `-replica-of` | 从库 | 主库 URL；设置后本地写全部拒绝 |
| `-replica-id` | 从库 | 槽名；默认取主机名，同一台机器重启后沿用自己的槽 |
| `-repl-sync` / `-repl-sync-timeout` | 主库 | 半同步的副本数 / 单次等待上限 |
| `-repl-stale-after` | 主库 | 多久没上报就不再计入 `-repl-sync`、不再拖住 WAL 水位 |
| `-repl-hold` | 主库 | 复制端点长轮询上限（决定半同步写延迟） |
| `-replica-poll` | 从库 | 空转时的轮询间隔（默认 50ms） |
| `-promote` | 主库 | 离线清掉 `replica.state`（等价 `lidbctl promote`） |

**追平吞吐（0.22.1 修的一处）**：0.22.0 从库按「每条记录一次 fsync」落盘，
实测追平只有约 1000 行/秒，而主库能写 7000+ 行/秒——落后会越追越远，从库永远回不到同步点。
0.22.1 改成**整批一次 fsync**（`applyBatch`：整批 append → 一次 `syncAt` → 整批 apply，
`afterCommit` 移到 `writeMu` 之外，否则刷盘里的 `flush` 会再抢 `writeMu` 自锁）。
实测：主库停机期间灌 60 万行，从库启动后 **4 秒追到 `ts=1229`（≈41.6 万行，约 10 万行/秒）**；
修前同样场景 84 秒只追了 8.4 万行。追平后主从 `COUNT(*)` 均 600002，抽样 20 个键逐点一致。
升级时**从库也要升到 0.22.1**，否则从库仍是旧实现（主库升级不影响从库拉取协议）。

**复制 head 与「从库领先」判定（0.22.2 修的一处 P0）**：写路径是「先写 WAL、再推进内存表水位」，
0.22.1 及以前复制端点拿内存表水位 `LastTs` 当 head，会在这个窗口里报出比 WAL 更小的 head
（实测：从库追到 `ts=199599`，主库 head 报 `199598`）。从库下一次请求 `after > head`，
被判成「本地被写过 / 属于旧主库」而**退出进程**——主库只要在持续写，从库迟早会这样死。
0.22.2 起复制端点一律用「已进 WAL 的最大序号」（`arc.DB.SubmittedTs`，`/v2/repl/status` 的
`head_ts` 也是它）；同时从库把 409 当瞬时错位重试，**持续超过 30s** 才判定为真的领先并退出。
读快照与快照边界不变，仍是内存表+SST 都有的边界。判定依据见 `docs/DECISIONS.md` ADR-055。

### 自动故障切换（`-witness` / `-auto-promote`，0.23.0 起）

人工 `lidbctl promote` 的问题不是难，而是**RTO 等于人的反应时间**。0.23.0 起把这件事交给租约仲裁：
多一个只回答「谁是主库」的独立进程，主库必须持租约才能接受写，从库在满足三个条件时自己接班。

```bash
# 第三票：独立进程，不碰数据路径（宕机只会让主库转只读，不会丢数据）
./lidbctl witness -addr 127.0.0.1:9777 -token "$(cat witness.token)" -state witness.state

# 主库：拿不到租约就拒绝启动
./lidb -addr 0.0.0.0:9712 -dir data ... -witness http://127.0.0.1:9777 -witness-token "$(cat witness.token)"

# 从库：自动接班（-backup-root 是必需的：提升后它就是主库，没有备份根就出不了快照，
# 旧主也就没法重新 bootstrap）
./lidb -addr 127.0.0.1:9713 -dir replica ... -replica-of http://127.0.0.1:9712 \
       -backup-root /data/replica-snapshots \
       -witness http://127.0.0.1:9777 -witness-token "$(cat witness.token)" -auto-promote
```

| 参数 | 谁用 | 含义 |
| --- | --- | --- |
| `-witness` / `-witness-token` | 主库、从库 | 仲裁者地址与密钥；主库缺它就没有写闸 |
| `-witness-ttl` | 主库 | 租约有效期（默认 10s，2s~60s）。续租频率是 TTL/4 |
| `-failover-after` | 从库 | 主库连续不可达多久才考虑接班（默认 30s） |
| `-max-data-loss` | 从库 | 距最近一次成功同步超过这个时间就**拒绝**接班（默认 0 = `failover-after + 2×ttl + 5s`） |
| `-backup-root` | 从库 | `-auto-promote` 时必填：提升后要能立刻 `lidbctl snapshot`，否则无法引导新从库 |
| `-force-primary` | 主库 | 忽略 `lease.lost` 标记（仅当你确定没有别的主库在跑或跑过） |

从库接班要同时满足四条，缺任何一条都保持只读——「不确定」时唯一的正确答案是不写：

1. 主库 `/v2/health` 连续失败 ≥ `-failover-after`；
2. **追平**：每个分片的本地水位等于主库水位（主库确认过的写我全都收到了）；
3. **未知窗口**：距最近一次成功同步 ≤ `-max-data-loss`（这段里主库可能写过，而我永远补不回来）；
4. **拿到租约**（证明没有别人在当主）。

第 2 条不看时间、只看水位；第 3 条看的是「最后一次成功对话」而不是「最后一条记录」——
否则主库一空闲，从库的「数据年龄」就一路变老，主库这时死掉反而被自己的判据拒绝，
演练里正是这么卡住的（ADR-057）。启动时会校验 `-failover-after + -witness-ttl ≤ -max-data-loss`，
不满足直接拒绝启动，避免配出一个永远无法接班的组合。

实战演练（本机三进程，默认 30s/10s）：

```bash
# 1) 仲裁者 + 主库 + 从库（见上），确认从库 lag 0
curl -s -H "X-Arc-Repl-Token: $TOK" http://127.0.0.1:9712/v2/repl/status

# 2) 杀主库，观察从库自己接班（约 30s + 一个探活周期）
kill -9 <主库 pid>; tail -f replica.log     # 期望：failover: PROMOTED — this instance now accepts writes

# 3) 旧主库不能悄悄回来：直接起会拒绝监听
#    refusing to become primary: ... lease is held by another node (holder ...)

# 4) 旧主库降级为从库：以新主为源
./lidbctl snapshot -addr http://127.0.0.1:9792 -key <admin key> -label after-failover
./lidbctl restore  -from snapshots/snap-after-failover -to /data/old-primary-new
./lidb -addr 127.0.0.1:9712 -dir /data/old-primary-new -replica-of http://127.0.0.1:9792 ... -auto-promote
```

主库这边是反向的 fencing：续租失败但租约还没到点，只记日志继续续；
到点仍续不上就立刻转只读并在数据目录写 `lease.lost`。这个目录之后重启会拒绝当主库
（除非仲裁者确认「上一个持有者仍是自己」，即自我之后没人拿过租约），
因为旧主要回来当主，两边各有一批对方没有的写，事后无法判定谁对。恢复方式只有一个：
以当前主库为源重新 bootstrap（`lidbctl snapshot` + `lidbctl restore`），然后带 `-replica-of` 起。

### 只读副本（旁路逻辑复制，0.19 及以前的做法）

```bash
./replica -upstream http://10.0.0.1:9712 -key <read key> -dir /data/replica -interval 2s
./replica -upstream http://10.0.0.1:9712 -key <read key> -dir /data/replica -once   # 一次性追平
```

它按 `(ts, origin)` LWW 合并、不保留事务边界，所以**不能用来做故障切换**
（切换后数据可能缺行/多行）。要 HA 用上一节的日志复制。

---

## 6. 两个平台的差异（必须知道的）

| 项 | Linux / macOS | Windows |
|---|---|---|
| 向量段文件读取 | `mmap`，页可被内核回收 | **一次性读入 Go 堆**（`mmap_other.go` 的退化实现） |
| 段式索引省内存的效果 | 成立：堆不随段数据增长 | **不成立**：段数据在堆上，等于回到「全内存」 |
| 停止信号 | `SIGINT` / `SIGTERM`，走优雅停机 | 前台 `Ctrl+C` 走优雅停机；`sc stop` 是强杀（靠 WAL 恢复，见下） |
| 删除正在使用的文件 | 允许（unlink 后句柄仍有效） | 不允许；代码里统一「先 close 再 remove」 |
| 路径 | `/var/lib/lidb` | `D:\LIDB\data`，建议**不要**放 OneDrive/网络盘 |
| 防火墙 | `ufw allow 9712` | 首次启动会弹「允许访问」；只本机用就绑 `127.0.0.1:9712` |
| 杀毒软件 | — | 实时扫描会拖慢写入，建议把数据目录加入排除项 |

如果你在 Windows 上跑**大向量集合**（几十万条以上），段式存储省内存的好处拿不到，
此时应该靠 `-shards` 分摊、或者把向量服务放在 Linux 上。这条是平台限制，不是配置问题。

### 强杀之后的向量索引：会重建，不会累积

Windows 的 `sc stop` 等价于 `TerminateProcess`，进程不会走 `Close`，段索引目录里可能是
「段文件已落盘、`ids.json` 还是旧的」这种半截状态。`ids.json` 是段内全局号到业务 id 的
唯一映射，对不上就没法用，所以启动时遇到这种情况会**丢弃全部段文件**，再按 LSM 里的向量
记录重建索引（`ids.json` 完整则直接 mmap 复用，不重建）。

这个行为在 0.9.0 里是修过的：早期版本只丢映射、留着段，结果是每次强杀重启都多留几段，
段数只增不减、检索越来越慢。现在重启多少次段数都稳定，只是第一次启动要多花一次重建的时间
（重建是顺序扫一遍该集合的向量记录，几十万条量级在秒级）。

同一份数据、同一个脚本（30 条向量、段大小 12、连续强杀重启三次）的对照结果：

| 版本 | 重启 1 次 | 2 次 | 3 次 |
|---|---|---|---|
| 修复前 | 4 段 | 6 段 | 8 段 |
| 修复后 | 2 段 | 2 段 | 2 段 |

### 实测过的组合

| 平台 | 包 | 验证内容 |
|---|---|---|
| linux/amd64 | `lidb-0.9.0-linux-amd64.tar.gz` | 单测 + `-race` + e2e 113 项、分片、集群选主、副本同步 |
| windows/amd64 | `lidb-0.9.0-windows-amd64.zip` | 真机 19 项全链路：写读 / CAS / 批写幂等 / 索引校验 / TTL / 向量多段检索 / compact / 强杀恢复 / 冷备换目录启动 |
| linux/arm64、windows/arm64、darwin/amd64、darwin/arm64 | 同名包 | 仅交叉编译通过（纯 Go 无 cgo），未做真机验证 |

需要上 ARM 或 macOS 生产环境时，先按这个顺序自检一遍再上：起服务 →
`POST /v2/tables/t/put` → `GET /v2/tables/t/keys` → `GET /v2/healthz`，三处通即基本可用。

---

## 7. 常见问题

**端口被占用**：`listen tcp :9712: bind: ...` —— 换 `-addr :8081`，或找出占用者
（Linux `ss -lntp | grep 9712`；Windows `Get-NetTCPConnection -LocalPort 9712`）。

**`bind: permission denied`（Linux）**：1024 以下端口需要 root 或 `setcap`，直接用 9712 就好。

**401 unauthorized**：Key 不对或没带 `Authorization: Bearer`。Key 只在首次启动打印一次。

**409 not_leader**：这是集群模式，你打到了从节点。看响应头 `X-Arc-Leader`，或直接读主。

**`sharded mode: N shards` 和预期不符**：目录里有 `SHARDS` 清单，以清单为准；要改就停服务跑 `lidbctl reshard`。

**重启后数据像是回退了**：检查是不是两个进程同时打开了同一个目录（LSM 单进程独占），
或者备份的是正在写的目录。

**Windows 上删不掉数据目录**：确认 LIDB 已退出（`Get-Process LIDB`），段文件是先 close 再 remove 的，
只要有句柄残留就是进程没退干净。

---

## 8. 从源码构建

```bash
go build ./...                                   # 本机
./scripts/release.sh                             # 六个平台交叉编译到 dist/（纯 Go，无需 cgo）
VERSION=1.0.0 ./scripts/release.sh               # 指定版本号
```

在 Windows 上构建：

```powershell
go build -o lidb.exe .\cmd\LIDB
go build -o lidbctl.exe .\cmd\lidbctl
go build -o replica.exe .\cmd\replica
```

要求 Go **1.23+**（`go.mod` 里写的是 `go 1.23`）。`LIDB` / `lidbctl` / `replica` 三个二进制
**零第三方依赖**：`go.mod` 里没有任何 `require`，`go list -deps ./cmd/lidb` 里没有外部模块。
