# Edge-DB · 面向 AI / RAG / Web 高并发场景的架构设计

> 状态：方案设计稿（待确认引擎与规模后再落地代码）。
> 目标：支撑 AI 应用与 RAG 知识库的 Web 数据库服务——文档切片入库、向量相似度检索、元数据过滤、取回原文片段，并在服务层支持水平扩展与高并发检索。

## 1. 目标与非目标

### 1.1 本期目标

- RAG 数据模型：集合（collection）内存储向量点（point），每个点带向量、原文切片文本、来源与元数据。
- 检索链路：查询向量 + 元数据过滤 → 相似度 top-k → 返回带原文与元数据的结果。
- 服务层无状态：HTTP API 即全部接入面，可多实例水平扩展（MCP 不在这套服务里，它只是文档记录通道）。
- 存储可插拔：定义统一 `VectorStore` 接口，开发态用内存/轻量实现跑通，生产态切换成熟引擎。
- 可观测：检索/写入吞吐、延迟、错误率、批量大小、缓存命中纳入指标。

> 状态注记（2026-12-08 更新）：这份文档的「非目标」是当时（第一轮选型）的边界，后来被推翻了——
> 自研引擎、HNSW、分片、段式向量索引、自动选主都已落地，见 `ENGINE.md` §16 与 `DATABASE-DEV.md` 第十九节。
> 下面这段保留原文，是为了留下「当时为什么这么定」的记录，不是当前能力清单。

### 1.2 明确非目标（本轮不承诺）

- 不自研生产级 ANN 引擎（HNSW/LSM/分片复制）。向量索引能力由后端成熟引擎提供；内存实现仅用于开发与测试，不承诺高并发吞吐。
- 不做分布式多主、跨库事务、自动故障转移。
- 不在本沙箱内实测分布式集群（环境为 2 核 / 3.9G、无 Docker、无外部数据库进程）。
- 不把现有 SQLite 单写者底座伪装成高并发引擎；高并发上限由所选后端引擎决定。

## 2. 选型对照（证据分级：T1 官方文档 / T2 公开评测）

| 维度 | Qdrant | Postgres + pgvector | Milvus | 现状 SQLite 暴力扫描 |
|---|---|---|---|---|
| 定位 | 专用向量检索引擎，HNSW + 强 payload 过滤 | 关系库扩展，关系与向量一体 | 分布式云原生，亿级 | 嵌入式单文件，单写者 |
| 并发模型 | 单二进制可分片/复制；Rust 高负载可靠 | 受 Postgres 连接与缓冲池约束 | 接入/协调/worker/存储解耦，独立扩缩 | 单写连接 + FIFO 队列 |
| ANN 索引 | HNSW | HNSW / IVFFlat；维度上限 2000 | IVF / HNSW / DiskANN / GPU-IVF | 无，全量精排 |
| 实用规模 | 单节点 1 亿级向量 | 千万级以下更稳妥；HNSW 强依赖内存 | 亿级 | 万级以内演示 |
| 混合检索 | 内置稀疏 + 稠密 | 依赖 ts_rank + pgvector | 内置稀疏 + 稠密 | 无 |
| 运维成本 | 中（单服务） | 低（已有 Postgres 则复用） | 高（etcd + 消息队列 + 对象存储） | 极低 |
| Go 接入 | 官方 `github.com/qdrant/go-client`（gRPC/REST） | `jackc/pgx` + pgvector 类型 | 官方 Go SDK | 现有 `modernc.org/sqlite` |
| 主要风险 | 开源版扩副本需手动分片 | 冷缓存 QPS 骤降；频繁更新产生死元组；UPDATE 变慢 | 组件多、状态服务多 | 单写者、无 ANN、不可高并发 |

### 2.1 推荐路线

**可插拔适配器为骨架**：服务层只依赖 `VectorStore` 接口；默认提供内存实现（开发/测试），预留 Qdrant 与 pgvector 适配器。
- 若已有 Postgres 且数据量在千万级内、关系数据与向量需一体 → pgvector 适配器。
- 若以向量检索与过滤为核心、追求低延迟 p99 → Qdrant 适配器。
- 仅当明确进入亿级/分布式规模 → 评估 Milvus，不在本期骨架内硬接。

> 选型证据来源见 `PLAN.md` 调研段与文末参考链接；具体版本行为以落地时官方文档为准，不凭记忆固化参数。

## 3. 目标架构分层

```
┌─────────────────────────────────────────────────────────┐
│  接入层  HTTP REST  ·  Worker 代理                        │
├─────────────────────────────────────────────────────────┤
│  服务层（无状态，可水平扩展）                              │
│  鉴权/作用域 · RAG 编排 · 批量写入 · 检索缓存 · 限流 · 指标 │
├─────────────────────────────────────────────────────────┤
│  存储抽象层  VectorStore 接口（集合 / 点 / 检索 / 过滤）    │
├──────────────┬───────────────┬──────────────┬─────────────┤
│  memory 实现 │  sqlite 现状  │  qdrant 适配 │ pgvector 适配│
│  (开发/测试) │  (兼容保留)   │  (生产预留)  │  (生产预留)  │
└──────────────┴───────────────┴──────────────┴─────────────┘
```

- 服务层不直接拼引擎专有 SQL/SDK 调用；引擎差异收敛在适配器内。
- 业务关系数据（文档来源、切片归属、后续用户/会话/权限）是否与向量同库存放，取决于 §6 模型选择，接口层不耦合。

## 4. 存储抽象契约（草案，落地时对照真实 SDK 校验）

```go
// Point 是一个向量点：向量 + 原文切片 + 来源与元数据。
type Point struct {
    ID       string         `json:"id"`
    Vector   []float64      `json:"vector"`
    Text     string         `json:"text,omitempty"`     // RAG 取回的原文切片
    Source   string         `json:"source,omitempty"`   // 文档/URL 等来源标识
    Metadata map[string]any `json:"metadata,omitempty"`
}

// SearchResult 是一条命中结果。
type SearchResult struct {
    Point
    Score float64 `json:"score"`
}

// VectorStore 统一存储抽象；所有后端实现此接口。
type VectorStore interface {
    // Upsert 批量写入或更新点（单集合内幂等，按 point.ID）。
    Upsert(ctx context.Context, collection string, points []Point) error
    // Search 按查询向量检索 top-k，支持元数据等值过滤。
    Search(ctx context.Context, collection string, query []float64, topK int, filter map[string]any) ([]SearchResult, error)
    // Delete 按点 ID 删除。
    Delete(ctx context.Context, collection string, ids []string) error
    // Collections 列出集合及其维度、度量。
    Collections(ctx context.Context) ([]CollectionInfo, error)
}

type CollectionInfo struct {
    Name   string `json:"name"`
    Dim    int    `json:"dim"`
    Metric string `json:"metric"`
}
```

契约约束：
- 度量统一 `cosine` / `euclidean`；适配器内部映射到引擎距离语义（相似度越大越相关 / 距离越小越相关）。
- 过滤仅支持等值匹配（key=value）；复杂表达式下推留待引擎适配器扩展，不在服务层伪造。
- 批量为一等公民：写入走 `Upsert` 批，禁止点级循环往返。
- 错误分类：参数错误、集合不存在、引擎不可用三类；服务层映射到统一错误结构。

## 5. RAG 检索链路

1. 接入层收到检索请求（查询向量，或待嵌入的文本——嵌入由外部模型完成，服务层不内置 embedding 模型）。
2. 服务层校验作用域、参数（维度、topK 上限、过滤字段白名单）。
3. 检索缓存：相同集合 + 查询向量近似 + 过滤条件的结果可短时缓存；缓存键不含敏感明文。
4. 调用 `VectorStore.Search` 取 top-k 候选。
5. 返回 `[]SearchResult`（向量分数 + 原文切片 + 来源 + 元数据）；重排（rerank）作为可选后置步骤，不在本期默认实现。

写入链路：切片文本 → 外部嵌入得向量 → 组装 `Point` → 批量 `Upsert` → 记录 CDC/审计（可选）。

## 6. 数据模型待确认项

| 选项 | 说明 | 影响 |
|---|---|---|
| 一体 | 文档块、来源、元数据、向量同库存放 | 取回一次完成；受所选引擎关系能力约束 |
| 分离 | 向量库只做检索，关系数据另存 | 检索命中 ID 后回关系库取原文；两次读取 |
| 最小 RAG | 仅文档块 + 元数据 + 向量；用户/会话/权限后补 | 本轮骨架范围 |

> 该选择直接影响适配器是否需要承载关系字段，需在落地前确认。

## 7. 高并发设计（服务层职责 vs 引擎职责）

### 7.1 服务层可独立做到的

- **无状态多实例**：会话/鉴权状态不存进程内存，实例前置于负载均衡即可水平扩检索。
- **连接池**：到后端引擎的连接池上限、超时、空闲回收；外部调用强制超时。
- **批量与流水线**：写入合并批处理；检索并发受信号量/限流约束，防止压垮后端。
- **检索缓存**：热点查询结果短 TTL 缓存，降低重复 ANN 计算。
- **指标**：请求量、检索/写入 QPS、延迟分位、错误率、缓存命中、批量大小；现有 `/v1/metrics` 扩展。
- **背压与容错**：引擎不可用时快速失败并返回明确错误；重试仅在幂等（upsert/查询）前提下进行，带退避与上限。

### 7.2 必须依赖后端引擎的（服务层无法补齐）

- ANN 索引吞吐与低延迟、分片复制、读副本扩展、向量内存占用管理。
- 高并发下的索引一致性、增量索引维护、过滤下推效率。

### 7.3 诚实边界

- 内存 / SQLite 实现只用于开发与测试，**不能作为高并发生产后端**。
- 任何 QPS / 延迟承诺必须基于选定引擎的实测基准；本沙箱不具备分布式压测条件，文档不写虚构性能数字。

## 8. 从现状迁移的建议顺序（最小步骤，可回退）

1. 抽象 `VectorStore` 接口，把现有 SQLite 向量读写收敛为一个适配器实现，行为保持兼容。
2. 新增内存实现用于测试；服务处理器依赖接口而非具体实现。
3. 扩展 `Point/Result` 携带 `Text/Source`，补 RAG 取回原文的写入与返回字段。
4. 补批量检索/写入的服务层封装、缓存与限流扩展点、指标项。
5. 确认引擎与规模后，再实现 Qdrant 或 pgvector 适配器（对照官方 SDK 真实签名编码）。
6. 关系模型、多租户/权限、重排、混合检索作为后续迭代。

## 9. 风险与待确认决策

| 风险/待定 | 处理 |
|---|---|
| 后端引擎未定 | 接口先行；适配器按 §2 对照选择，不在服务层锁死专有能力 |
| 规模未定 | 先按可扩展预留；ANN 吞吐与容量数字待实测后写入文档 |
| 关系/向量模型未定 | §6 三选一确认后再定表结构与回读路径 |
| 嵌入来源 | 服务层不内置 embedding；约定外部传入向量，预留文本→向量的接入钩子 |
| 现有 SQLite 单写者 | 保留为兼容适配器；生产高并发流量不路由到该实现 |

## 10. 参考来源

- Qdrant 官方接口与 Go 客户端：https://qdrant.tech/documentation/interfaces/ ；https://pkg.go.dev/github.com/qdrant/go-client
- 向量库架构对比（Milvus/Qdrant/Weaviate/pgvector）：https://infra.bea.ai/guide/apps-agents/rag-infrastructure/vector-db-for-rag/ ；https://chat2db.ai/resources/blog/milvus-vs-weaviate-vs-qdrant
- pgvector 内存与并发上限：https://clickhouse.com/ja/resources/engineering/scale-vector-search-postgres ；https://aws.amazon.com/blogs/database/scale-pgvector-with-binary-quantization-on-amazon-aurora-postgresql/
- 分布式向量库扩展悖论评测：https://arxiv.org/pdf/2606.08950
