/overview | D1=3 D2=2 D3=2 D4=1 | T0 | 运行状态：ready 行 + 6 格 stats + 引擎/缓存 kv + 向量集合 + 下一步按钮组
/sql/query | D1=3 D2=2 D3=2 D4=1 | T0 | SQL 台：执行、历史回填、结果表、行数/耗时/tag
/sql/tables | D1=3 D2=2 D3=2 D4=1 | T0 | 表列表、DESCRIBE 列视图、DDL 模板、排序键、重建/校验索引、删表
/data/records | D1=3 D2=2 D3=2 D4=1 | T0 | 双路径：SQL 表走 SELECT/UPDATE/DELETE（主键游标翻页），无 schema 表走 /v2/tables（prefix/after/TTL）
/data/vectors | D1=3 D2=2 D3=2 D4=1 | T0 | 集合列表、写入、HNSW topK 检索
/security/keys | D1=3 D2=2 D3=2 D4=1 | T0 | 签发（表白名单/DDL/TTL/行规则/隐藏列/掩码列）、列表（指纹/作用域/过期）、吊销
/security/users | D1=3 D2=2 D3=2 D4=1 | T0 | 身份、自改密码、建号、重置密码、删除
/ops/backup | D1=3 D2=2 D3=2 D4=1 | T0 | 快照创建（label）与列表（文件数/字节/耗时）
/ops/repl | D1=3 D2=2 D3=2 D4=1 | T0 | repl token 门、分片 head、同步模式、从库 lag/stale
/ops/audit | D1=3 D2=2 D3=2 D4=1 | T0 | 链校验、锚定、记录分页（seq/actor/action/target/mac）
/ops/metrics | D1=3 D2=2 D3=2 D4=1 | T0 | /v2/metrics 文本解析成表
/ops/api | D1=3 D2=2 D3=2 D4=1 | T0 | /v2 契约分组 + curl 示例
legacy: #/records→/data/records #/vectors→/data/vectors #/keys→/security/keys #/users→/security/users #/api→/ops/api
SideNav | status=locked | v:2 | st:2/9（232px 固定栏、分组标签、选中蓝底 + 左 2px 标线）
DataTable | status=locked | v:2 | st:6/9（stretch/shrink 列机制、单元格 nowrap、sticky 表头）
ApiClient | status=v2 | st:4/9 | /v2 + Bearer，错误取 error.code/message
TopBar | status=v1 | st:3/9 | 面包屑 + 凭据状态点 + 凭据按钮 + 明暗切换
CredDialog | status=v1 | st:3/9 | <dialog> 双入口：账户登录换 token / API Key 手填；token+username 存 localStorage
Toast | status=v1 | st:2/9 | 右下固定提示，成功/失败两态
