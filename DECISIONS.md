# 决策记录（ADR）

按时间倒序。每条记「问题 → 结论 → 理由 → 代价」。这里的结论都是当前代码与仓库状态，不是提案。

---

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
