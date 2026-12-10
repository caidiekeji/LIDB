# Edge-DB 功能方案与架构规划（历史草案）

> **注意**：本文是 0.x 早期（旧名 Edge-DB）的方案与调研记录，里面的目录结构、接口路径（`/v1/query`）
> 与当前实现不一致（现为 `/v2/*`、`internal/sqlcore` + `internal/arc`）。保留它是为了追溯"为什么这么选"，
> 不要按这里的目录树理解现在的代码；现行结构见 `README.md` 的「目录结构」。

> 目标：面向 Web 应用、桌面/软件、AI 项目、边缘服务（Cloudflare Workers）四类场景的轻量数据库服务。
> 原则：最小代码量、无冗余；不懂先查证；问题不回避、不降级；前端按菜单分类、少卡片多留白、原生零依赖。

## 1. 调研结论（证据分级：T3 官方文档 / T2 公开资料）

### 1.1 候选底座对比

| 项目 | 模型/语言 | 优势 | 已知问题（来源） |
|---|---|---|---|
| SQLite | 嵌入式 C，单文件 | 零配置、低资源、边缘事实标准 | 单写者；文件锁非公平、无 FIFO 队列，忙时 p99 尾部放大；WAL 仍单写者；page 粒度日志放大；跨网络文件系统锁不可靠；无原生向量/网络服务 <RichMediaReference>["https://www.sqlite.org/forum/info/3fe1aa5b4d192110?t=c","https://www.gauravsarma.com/posts/2026-05-12_where-sqlite-gives-up","https://c13n.club/blog/2026-07-17/index.pdf","https://www.vldb.org/pvldb/vol15/p2402-nam.pdf"]</RichMediaReference> |
| libSQL / Turso | SQLite fork（C）→ Turso 为 Rust 重写，MIT | SQLite 方言兼容、嵌入式副本、MVCC、原生向量、CDC 逻辑变更流 | libSQL 继承物理页复制，本地/远端漂移后常需整库重下；并发写仅 Turso 引擎支持；Rust 工具链在本环境不可用 <RichMediaReference>["https://turso.tech/blog/turso-sync-local-first-sqlite-with-push-and-pull","https://turso.tech/what-is-turso","https://docs.turso.tech/sdk/rust/reference.md"]</RichMediaReference> |
| LanceDB | 嵌入式向量库，Apache-2.0 | 列式 Lance 格式、RAG 友好 | PQ 有损压缩需 refine 换召回；索引需显式构建，新插入在建索引前只能线性扫描；嵌入式无内置多租户 ACL <RichMediaReference>["https://docs.lancedb.com/faq/faq-oss","https://aiwiki.ai/wiki/lancedb"]</RichMediaReference> |
| Qdrant | client-server，Rust，HNSW | 成熟向量检索、过滤 | HNSW 构建随规模非线性变慢；client-server 运维重；OSS 默认不强制 strict mode <RichMediaReference>["https://qdrant.tech/documentation/overview/","https://qdrant.tech/articles/dedicated-vector-search/"]</RichMediaReference> |
| DuckDB VSS | 进程内列存 OLAP | 分析+本地 ANN | 嵌入式分析模型，非高并发 OLTP <RichMediaReference>["https://slothlabs.org/rag-course/en/ref/panorama-bases-de-datos/"]</RichMediaReference> |
| 托管边缘库 D1 / KV / DO | Cloudflare 绑定 | 免运维 | D1 单主、异步只读副本、10GB 上限、锁定 Workers；KV 最终一致、单 key 1 写/秒；DO 单线程 actor <RichMediaReference>["https://developers.cloudflare.com/d1/","https://www.syntaqx.com/books/hosting-and-cloud/serverless-and-edge-databases","https://www.sitepoint.com/sqlite-edge-production-readiness-2026/"]</RichMediaReference> |

### 1.2 边缘运行约束（Cloudflare Workers）

- Worker 内仅能 `fetch` 出站调用；免费档 50 子请求/请求、并发出站 6；CPU 受限；运行时无状态 <RichMediaReference>["https://developers.cloudflare.com/workers/platform/limits/#worker-size","https://developers.cloudflare.com/workers/platform/changelog/historical-changelog/"]</RichMediaReference>。
- 结论：边缘端只做**无状态薄代理/缓存**，重计算（查询、向量检索、事务）留在服务端；API 必须与平台无关，避免绑定 D1/KV。

### 1.3 环境事实（已实测）

- 可用运行时：Node 22.23.4、Python 3.12.11、Go 1.23.0；**无 Rust 工具链**。
- Go 模块代理可达（goproxy.cn）；`modernc.org/sqlite` 为纯 Go 的 SQLite 移植（无 CGO），可交叉编译为单二进制。

## 2. 选型决策

| 维度 | 决策 | 依据 |
|---|---|---|
| 存储引擎 | `modernc.org/sqlite`（纯 Go 移植 SQLite，BSD-3） | 环境无 Rust；纯 Go 可编单二进制；SQLite 嵌入式/边缘语义成熟；避免 CGO 编译链 |
| 后端语言 | Go 1.23，标准库 `net/http`，最小第三方依赖 | 单二进制部署、并发模型清晰、依赖少 |
| 前端 | 原生 HTML/CSS/JS，无构建链 | 最小代码量、可直接静态托管 |
| 边缘适配 | 独立 Cloudflare Worker 薄代理脚本，调用平台无关 HTTP API | 符合 Worker 无状态/子请求约束，不绑定托管库 |
| 向量检索 | 内置向量集合 + 距离函数（余弦/欧氏），元数据过滤下推；首期暴力扫描，预留 IVF/HNSW 扩展点 | 规避 LanceDB「新插入不可检索」问题；ANN 索引列为后续迭代 |

> 可替换性：引擎接口在 `internal/store` 抽象，后续可替换为 libSQL/Turso 或自研 LSM，上层 API 不变。

## 3. 开源已知问题 → 本项目优化映射

| # | 开源问题 | 本项目处理 |
|---|---|---|
| 1 | SQLite 单写者、忙等非公平、无排队 | 服务端单写连接 + FIFO 写队列；写超时明确返回 409；读连接与写连接分离；busy 退避重试 |
| 2 | WAL/锁竞争、长事务阻塞 | 强制 WAL；`busy_timeout` 有界；短事务约束；检查点策略可配；连接池化 |
| 3 | 无原生向量，扩展割裂 | 内置向量表与距离函数；插入即可检索；元数据过滤在 SQL 层下推 |
| 4 | 复制基于物理页，漂移后整库重下 | 内置行级 CDC 变更日志（逻辑 after-image），支撑同步/审计，不依赖物理页 |
| 5 | 嵌入式无多租户/ACL | 库级 API Key 中间件，边界处校验；请求不越权访问 |
| 6 | 备份靠文件拷贝 | 在线一致性快照导出（SQLite backup 语义），可恢复 |
| 7 | 边缘平台锁定 | HTTP API 平台无关；Worker 适配器独立；本地/自托管/边缘同一接口 |
| 8 | 向量库索引构建滞后 | 写入即入可检索集合；索引为异步增强，不阻塞写入与首期检索 |

## 4. 架构与模块

```
edge-db/
├── cmd/server/main.go          # 进程入口：加载配置、启动 HTTP、优雅停机
├── cmd/replica/main.go        # CDC 增量副本同步器
├── internal/
│   ├── store/                 # 引擎抽象：连接、WAL、迁移、写队列、CDC、快照、向量距离、回放
│   ├── auth/                  # API Key 校验与作用域授权中间件
│   └── api/                   # HTTP 路由、请求/响应契约、错误码、指标
├── edge/worker.js             # Cloudflare Worker 薄代理（无状态）
├── web/                       # 前端管理台（静态，原生零依赖）
│   └── assets/{app.css,app.js}
```

### 4.1 后端 API 契约（平台无关 JSON）

| 方法 | 路径 | 用途 | 场景 |
|---|---|---|---|
| GET | `/health` | 健康检查、版本 | 运维/探活 |
| POST | `/v1/auth/keys` | 签发/校验 API Key（管理面） | 多租户 |
| POST | `/v1/query` | 只读 SQL（参数化，禁多语句写） | Web/软件/AI |
| POST | `/v1/execute` | 写 SQL（经 FIFO 写队列，参数化） | Web/软件 |
| GET/POST/DELETE | `/v1/records/{table}` | 记录 CRUD 与列表（分页/过滤） | Web |
| POST | `/v1/vectors/{collection}/upsert` | 写入向量 + 元数据 | AI/RAG |
| POST | `/v1/vectors/{collection}/search` | 向量检索（top-k + 元数据过滤） | AI/RAG |
| GET | `/v1/changes?since=<id>` | 拉取行级 CDC 日志 | 同步/审计/边缘 |
| GET | `/v1/backup` | 在线一致性快照下载 | 备份 |

**契约规则**：入参/出参 JSON；错误码统一 `{error:{code,message}}`；时间带时区；分页 `limit/cursor`；SQL 全部参数化，禁止字符串拼接。

### 4.2 内部数据表（自描述元数据）

- `meta_keys`：API Key、作用域、创建时间。
- `meta_tables`：用户表元信息。
- `meta_vectors`：向量集合定义（维度、距离度量）。
- `vec_<collection>`：向量行：`id, vector(JSON), metadata(JSON, 可过滤), created_at, updated_at`。
- `meta_cdc`：`id, op(INSERT/UPDATE/DELETE), table, key, after(JSON), ts`。

### 4.3 并发与一致性

- 写：单一写连接，FIFO 队列串行化；乐观冲突检测（行版本）；冲突返回 409 由调用方重试。
- 读：只读连接，快照隔离语义；读不阻塞写。
- CDC：写事务内同记录变更日志，保证日志与数据同事务落库。
- 快照：一致性导出，不阻塞在线读写。

## 5. 前端规划（前端杰约束）

### 5.1 菜单分类（页面隔离，不堆积）

| 菜单 | 路由 | 内容 |
|---|---|---|
| 概览 | `#/overview` | 库状态、连接/写队列指标、容量、最近变更 |
| 数据表 | `#/tables` | 表列表、记录浏览、分页/过滤、行编辑 |
| 向量库 | `#/vectors` | 集合管理、向量写入、检索测试 |
| API 与边缘 | `#/edge` | API Key 管理、接口示例、Worker 适配器配置片段 |
| 文档 | `#/docs` | 接口与能力静态说明（无编辑器） |
| 设置 | `#/settings` | 引擎参数、WAL/检查点、备份入口 |

### 5.2 视觉规则

- 少卡片、多留白；层级靠间距与分隔线，不靠堆叠阴影。
- 单一强调色；圆角 ≤3 档；字号 6 级内；暗色主题全量重映射。
- Token 三层：Primitive → Semantic → Component；组件代码只引用语义/组件 Token。
- 前端六菜单静态台，原生 HTML/CSS/JS 零依赖；暗色主题全量重映射；`prefers-reduced-motion` 降级。

## 6. 范围裁剪（MVP 优先，最小可运行）

**本期交付**：
1. Go 服务编译运行，健康检查 + 元数据/记录/向量/CDC/备份 API 通。
2. API Key 鉴权中间件。
3. 前端六菜单静态台（原生零依赖，不含 Markdown 编辑器）。
4. Worker 薄代理脚本 + 配置说明。
5. 后端最小测试：记录 CRUD、向量检索 top-k、CDC 顺序、写冲突返回 409。
6. 第二轮增强：批量记录/向量写入、进程指标端点、Key 作用域授权、CDC 单向副本同步。

> 修订（2026-12-08）：MCP stdio 服务端不是数据库功能，`cmd/mcp` 已摘除；MCP 只用于我记录与更新文档。

> 状态注记（2026-12-08 更新）：下面这张「显式不做」清单是首期计划时的取舍，现在前两项已做完
> （水平分片 `internal/shard` + 自动选主 `internal/cluster`），ANN 索引也已是自研 HNSW + 段式存储。
> 保留原文作为决策记录；当前能力见 `ENGINE.md` §16。

**显式不做（避免过度设计，列入后续）**：
- 分布式多主复制、水平分片；
- HNSW/IVF ANN 索引（预留扩展点，首期暴力扫描 + 元数据过滤）；
- 复杂 SQL 优化器、跨库 JOIN 编排；
- 真实嵌入式 Rust 引擎重写。

## 7. 风险与验证

| 风险 | 处理 | 验证 |
|---|---|---|
| 纯 Go SQLite 与 C 版行为差异 | 仅用稳定子集（WAL/JSON/backup）；关键路径测试 | 集成测试覆盖 CRUD/CDC/快照 |
| 向量暴力扫描规模上限 | 文档标注适用规模；接口预留索引开关 | 检索 top-k 正确性测试 |
| Worker 子请求/CPU 限制 | 边缘仅代理，不做检索 | 适配器代码静态审查：无循环、无本地重计算 |
| 鉴权绕过 | 中间件在路由边界统一拦截 | 未带/错带 Key 返回 401 测试 |

## 8. 验收清单

- [ ] `go build ./...` 通过；服务启动后 `/health` 返回 200。
- [ ] 记录增删改查、向量 upsert/search、CDC 拉取、快照导出均有测试通过。
- [ ] 未鉴权请求 401；写冲突 409；错误响应统一结构。
- [ ] 前端六菜单可切换；文档页为静态说明；暗色主题正常。
- [ ] 无裸色值/裸 px/裸时长泄漏到组件层；无冗余死代码。
