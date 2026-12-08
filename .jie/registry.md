/overview | D1=3 D2=2 D3=2 D4=1 | T0 | 引擎/缓存/请求计数
/records | D1=3 D2=2 D3=2 D4=1 | T0 | 文档列表、字段查询、写入、重建索引、单条读删
/vectors | D1=3 D2=2 D3=2 D4=1 | T0 | 集合、写入、HNSW 检索
/keys | D1=3 D2=2 D3=2 D4=1 | T0 | Key 列表（指纹/作用域/表/DDL/过期）、签发（表白名单+DDL+TTL）、按指纹吊销
/users | D1=3 D2=2 D3=2 D4=1 | T0 | 账户列表、建号、重置密码、删除；我的身份与自改密码
/api | D1=3 D2=2 D3=2 D4=1 | T0 | /v2 契约与 curl 示例
SideNav | status=locked | v:default | st:2/9
DataTable | status=locked | v:default | st:6/9
ApiClient | status=v2 | st:4/9 | /v2 + Bearer，错误取 error.code/message
AuthBar | status=v2 | st:4/9 | 账户登录（换 token）+ API Key 手填并存；token/username 存 localStorage
