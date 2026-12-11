# SQL 支持矩阵

这份文档只写**实测通过**的东西，以及**明确不支持**的东西。写法沿用「能跑 / 不能跑 + 报什么错」，
不写「计划支持」。最后更新：0.30.3（每一项都在本机实例上用 HTTP `/v2/sql` 与 `go test ./internal/sqlcore` 跑过）。

## 1. 语句

| 语句 | 状态 | 备注 |
|---|---|---|
| `CREATE TABLE [IF NOT EXISTS]` | ✅ | **必须声明主键**，否则报 `primary key "id" is not a declared column` |
| `CREATE DATABASE` / `DROP DATABASE` / `USE` / `SHOW DATABASES` | ✅ | 库是表名前缀，不搬数据 |
| `ALTER TABLE ADD COLUMN` / `DROP COLUMN` / `RENAME COLUMN` | ✅ | `DROP COLUMN` 需要 danger 头 |
| `CREATE INDEX` / `CREATE UNIQUE INDEX`（含复合） | ✅ | 唯一索引写入时真判重 |
| `INSERT ... VALUES`（多行） | ✅ | 一条语句一批提交，批内同主键自己拦 |
| `INSERT ... SELECT` | ✅ | |
| `INSERT ... ON CONFLICT [(pk)] DO NOTHING` | ✅ 0.30.3 | 跳过不计入 affected |
| `INSERT ... ON CONFLICT [(pk)] DO UPDATE SET ... [WHERE ...]` | ✅ 0.30.3 | `SET` 与 `WHERE` 里的列引用指向**旧行** |
| `UPDATE ... SET ... WHERE` | ✅ | 无 `WHERE` 直接拒绝 |
| `DELETE FROM ... WHERE` | ✅ | 无 `WHERE` 拒绝（`DROP TABLE` 才是清表） |
| `SELECT`（JOIN / 子查询 / CTE / 窗口 / UNION） | ✅ | 见第 3 节 |
| `EXPLAIN` / `ANALYZE` / `SHOW TABLES` / `DESCRIBE` | ✅ | `EXPLAIN` 打印真实会走的路径 |
| `GRANT` / `REVOKE`（角色） | ✅ | 0.30.0 |
| `BEGIN` / `COMMIT` / `ROLLBACK` | ✅ | 隔离级别见 README |

## 2. 表达式与函数

| 能力 | 状态 | 备注 |
|---|---|---|
| 算术 / 比较 / `AND` `OR` `NOT` | ✅ | |
| `LIKE` / `NOT LIKE`（`%` `_`） | ✅ | |
| `LIKE ... ESCAPE 'c'` | ✅ 0.30.3 | 转义符必须**单字符**；不写 ESCAPE 时反斜杠不是转义符（SQL 标准如此） |
| `CASE WHEN ... THEN ... [ELSE ...] END` | ✅ 0.30.3 | 搜索形与 `CASE x WHEN v` 简易形都支持；只求值命中分支（`ELSE 1/0` 不会炸） |
| `CASE` 参与聚合（`SUM(CASE ...)`、`COUNT(CASE ...)`） | ✅ 0.30.3 | |
| `IN` / `BETWEEN` / `IS [NOT] NULL` | ✅ | |
| `||` 字符串连接 | ✅ | 任一侧 NULL 结果为 NULL |
| `$n` / `?` 参数 | ✅ | |
| `LIMIT $1` / `OFFSET $1` 参数化 | ✅ 0.30.3 | 必须是非负整数；负数 / NULL / 文本 明确报错 |
| 标量函数 | ✅ 24 个名字 | `lower upper length char_length trim ltrim rtrim abs round substr substring replace left right concat coalesce nullif now current_date current_timestamp date version current_schema current_database`；类型转换用 `x::type` 或 `CAST`。这里就是全部，没有 `SHOW FUNCTIONS` |
| `IFNULL` | ❌ | 用 `COALESCE(a,b)` |
| `GROUP_CONCAT(col)` / `GROUP_CONCAT(col, 'sep')` / `GROUP_CONCAT(DISTINCT col)` | ✅ 0.30.3 | 空集返回 NULL（与 MySQL/SQLite 一致） |

## 3. 查询形态

| 能力 | 状态 | 备注 |
|---|---|---|
| `INNER` / `LEFT` / `RIGHT` / `FULL` / `CROSS JOIN` | ✅ | 外连接按书写顺序执行 |
| 关联 / 非关联子查询、`EXISTS`、标量子查询 | ✅ | |
| `WITH` / `WITH RECURSIVE` / `WITH ... INSERT/UPDATE/DELETE` | ✅ | |
| `UNION` / `UNION ALL` | ✅ | |
| 窗口函数（`ROW_NUMBER` `RANK` `LAG` `LEAD` 等 + 帧） | ✅ | |
| `GROUP BY <列>` + `HAVING` | ✅ | |
| `GROUP BY <表达式>` / 别名 / 序号（`GROUP BY 1`） | ❌ | 只能写列名。要按表达式分组，先在 SELECT 里算成列或用子查询 |
| `ORDER BY` 别名 / 限定名 / 数字序号 | ✅ | |
| `COUNT(*)` 快路径、`COUNT(DISTINCT)` | ✅ | |
| 一条请求里多条语句（`;` 分隔） | ❌ | 一个请求一条语句：参数绑定与错误定位都按单语句设计。批量请在客户端循环或包在事务里 |

## 4. 边界与已知差异

- **一个请求一条语句**。多语句会得到 `unexpected "..." after statement`——这是设计取舍，不是解析 bug。
- **`GROUP BY` 只接受列名**；`GROUP BY k`（k 是别名）报 `column "k" does not exist`。
- **`ON CONFLICT` 目标只能是主键**。写别的唯一索引会报
  `ON CONFLICT target must be the primary key "id"`——宁可报错，不猜冲突语义。
- **`REPLACE INTO` / `INSERT OR REPLACE`** 不支持，用 `ON CONFLICT DO UPDATE`。
- **KV 接口不能写 SQL 表**：`PUT/DELETE /v2/tables/{t}/records/{id}` 对建过 schema 的表返回 **409 `sql_managed_table`**。
  原因见下一条。
- **KV 与 SQL 共用一个主键空间**：SQL 行是「按 schema 把列拼成的 JSON」。0.30.2 之前对同主键做 KV PUT 会整份覆盖，
  schema 列的列全变 NULL 且不报错（数据被静默吃掉）。0.30.3 起 KV 侧直接拦掉，纯 KV 表（没建过 schema）不受影响。
- **SQL 读 KV 写进来的行**：能扫到（`COUNT(*)` 会计入），但列读出来是 NULL——那些文档没有 schema 的列。别混用。

## 5. 自查命令

```bash
# 语法是否被接受（不会写数据）
curl -sk https://127.0.0.1:9712/v2/sql -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' -d '{"sql":"EXPLAIN SELECT CASE WHEN 1=1 THEN 1 END"}'
```

矩阵之外的东西先按「不支持」对待，再用 `EXPLAIN` 或一条最小 SQL 验证，不要照文档假设。
