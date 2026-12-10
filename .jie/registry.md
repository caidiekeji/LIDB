/overview | D1=3 D2=2 D3=2 D4=1 | T0 | 运行状态：ready 行 + 6 格 stats + 引擎/缓存 kv + 向量集合 + 下一步按钮组
/sql/query | D1=3 D2=2 D3=2 D4=1 | T0 | SQL 台：执行、历史回填、结果表、行数/耗时/tag
/sql/tables | D1=3 D2=2 D3=2 D4=1 | T0 | 表列表、DESCRIBE 列视图、DDL 模板、排序键、重建/校验索引、删表
/data/records | D1=3 D2=2 D3=2 D4=1 | T0 | 双路径：SQL 表走 SELECT/UPDATE/DELETE（主键游标翻页）+ 按列生成表单（类型定控件、主键/必填标记、存在即 UPDATE），无 schema 表走 /v2/tables（prefix/after/TTL）
/data/vectors | D1=3 D2=2 D3=2 D4=1 | T0 | 集合列表、写入、HNSW topK 检索
/security/keys | D1=3 D2=2 D3=2 D4=1 | T0 | 签发（表白名单/DDL/TTL/行规则/隐藏列/掩码列）、列表（指纹/作用域/过期）、吊销
/security/users | D1=3 D2=2 D3=2 D4=1 | T0 | 身份、自改密码、建号、重置密码、删除
/ops/backup | D1=3 D2=2 D3=2 D4=1 | T0 | 快照创建 + 服务端扫盘列表（label/目录/时间/分片/文件/大小/清单状态）+ 逐份校验（真还原一遍）+ 还原到新目录并给切换命令
/ops/repl | D1=3 D2=2 D3=2 D4=1 | T0 | 上半 HA 状态（模式/租约剩余/持有者/仲裁/自动提升），下半 repl token 门、分片 head、同步模式、从库 lag/stale
/ops/audit | D1=3 D2=2 D3=2 D4=1 | T0 | 链校验、锚定、记录分页（seq/actor/action/target/mac）
/ops/metrics | D1=3 D2=2 D3=2 D4=1 | T0 | /v2/metrics 文本解析成表
/ops/api | D1=3 D2=2 D3=2 D4=1 | T0 | /v2 契约分组 + curl 示例
/sql/designer | D1=3 D2=2 D3=2 D4=1 | T0 | 新建表列编辑器 + 实时 DDL 预览、加列/删列/改列名/建索引/改表名、删表危险区（守卫拦截后可带 X-LIDB-Danger 确认重发）
/ops/server | D1=3 D2=2 D3=2 D4=1 | T0 | /v2/server/info 能力开关 + 主/从/仲裁拓扑（拓扑节点用 .topo .node，dim 表示未确认）
/wb (工作台) | D1=4 D2=3 D3=1 D4=1 | T0 | 对象树 232px（表/系统表分组、twisty 懒加载列 + 类型 + 主键锁、搜索 220ms debounce、右键 6 项）+ 多标签（data/query/design/struct，右键关闭其他/全部）+ 数据网格（行号列、sticky 表头、双击改值、新增行、勾选删除、WHERE 筛选、CSV、50–500 分页、footer 真实 SQL）+ 右侧属性栏 + 底部状态栏
/wb/data | D1=4 D2=3 D3=1 D4=1 | T0 | 数据网格页：SELECT … ORDER BY 主键 LIMIT n OFFSET m，双击单元格 UPDATE … WHERE 主键=，无主键表只读
/wb/query | D1=4 D2=3 D3=1 D4=1 | T0 | SQL 编辑器：gutter、Ctrl/Cmd+Enter、选区执行、EXPLAIN、结果复用网格
/wb/design | D1=4 D2=3 D3=1 D4=1 | T0 | 表设计器：列网格（列名/类型/非空/主键/默认值）+ 实时 ALTER 预览 + 新建表 CREATE TABLE；不支持改列类型（引擎无 MODIFY）
/wb/struct | D1=4 D2=3 D3=1 D4=1 | T0 | 表结构页：列/类型/键/索引/约束 + 主键推断
legacy: #/records→/data/records #/vectors→/data/vectors #/keys→/security/keys #/users→/security/users #/api→/ops/api
SideNav | status=locked | v:2 | st:2/9（232px 固定栏、分组标签、选中蓝底 + 左 2px 标线）
DataTable | status=locked | v:2 | st:6/9（stretch/shrink 列机制、单元格 nowrap、sticky 表头）
ApiClient | status=v2 | st:4/9 | /v2 + Bearer，错误取 error.code/message
TopBar | status=v1 | st:3/9 | 面包屑 + 凭据状态点 + 凭据按钮 + 明暗切换
CredDialog | status=locked | v:2 | st:5/9 | <dialog> 账号密码为主（登录/退出）+ API Key 折叠次入口（details.cred-more）；无凭据本会话首次自动弹；token+username 存 localStorage；变更后 dispatch lidb:cred-changed
Toast | status=v1 | st:2/9 | 右下固定提示，成功/失败两态
WorkbenchShell | status=locked | v:1 | st:5/9（body.wb-mode 三栏 flex + [hidden] 兜底，双壳共享 cred-dlg/toast-host）
ObjectTree | status=locked | v:1 | st:5/9（232px、twisty 懒加载、搜索 debounce、右键菜单定位用 CSSOM style 不用内联 style）
TabBar | status=locked | v:1 | st:4/9（30px 高，四类 tab，同 type+table 合并，右键批量关）
DataGrid | status=locked | v:1 | st:6/9（width:100% + th width:1% min-width:min-content + filler 吸收空白；sticky thead 与行号列）
SqlEditor | status=v1 | st:4/9 | gutter + textarea 同步滚动、Ctrl/Cmd+Enter、选区执行
Designer | status=v1 | st:4/9 | 列网格 table.des-g 固定布局、rename 与 drop 互斥、data-bound 防重绑
Inspector | status=v1 | st:3/9 | 右侧属性栏：表属性/列清单/连接与 HA
StatusBar | status=v1 | st:3/9 | 连接、地址、版本、表数、行区间、耗时、HA 租约
