#!/usr/bin/env python3
"""LIDB 自家 SQL 通道的验收脚本：只用标准库，不需要任何数据库驱动。

覆盖：建表/插入/查询/聚合/排序/类型、SHOW TABLES 与 DESCRIBE 自省、错误分类、
只读 Key 与表级 Key 的权限边界（含子查询夹带、DDL 授权、吊销后失效、指标鉴权、审计）；
关系能力（CTE/UNION/关联子查询/窗口与帧/命名窗口/LAG-LEAD/
RIGHT-FULL-CROSS/多列外键与级联/ALTER TABLE/唯一复合索引/代价优化器与 EXPLAIN）；
以及会话事务（带 session 字段时 BEGIN/SAVEPOINT/ROLLBACK TO 跨请求有效）。

用法：
  LIDB_ADDR=http://127.0.0.1:9712 LIDB_KEY=<admin key> python3 scripts/sqlcheck/httpcheck.py
"""
import json
import os
import urllib.error
import urllib.request

ADDR = os.environ.get("LIDB_ADDR", "http://127.0.0.1:9712").rstrip("/")
KEY = os.environ.get("LIDB_KEY", "")
READ_KEY = os.environ.get("LIDB_READ_KEY", "")

passed = failed = 0


def check(name, cond, detail=""):
    global passed, failed
    if cond:
        passed += 1
        print(f"PASS  {name}" + (f"  {detail}" if detail else ""))
    else:
        failed += 1
        print(f"FAIL  {name}  {detail}")


def sql(statement, params=None, key=None, session=None):
    """返回 (结果字典, 错误信息)。HTTP 200 才有结果，其余都是错误。

    session：同一会话名的多次调用共用一个连接级会话，事务/保存点才跨请求有效。
    """
    body = {"sql": statement}
    if params is not None:
        body["params"] = params
    if session:
        body["session"] = session
    req = urllib.request.Request(
        ADDR + "/v2/sql",
        data=json.dumps(body).encode(),
        headers={"Authorization": "Bearer " + (key or KEY), "Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            return json.loads(resp.read()), None
    except urllib.error.HTTPError as e:
        raw = e.read().decode()
        try:
            return None, json.loads(raw)["error"]["message"]
        except Exception:
            return None, f"{e.code} {raw}"
    except urllib.error.URLError as e:
        raise SystemExit(f"连不上 {ADDR}：{e}")


def ok(name, statement, params=None, session=None):
    res, err = sql(statement, params, session=session)
    check(name, err is None, err or "")
    return res


# ---- 基本 CRUD ----
ok("建表", "CREATE TABLE sqlcheck_users (id TEXT PRIMARY KEY, name TEXT, age INT, score DOUBLE, active BOOL)")
r = ok("参数化插入", "INSERT INTO sqlcheck_users (id,name,age,score,active) VALUES ($1,$2,$3,$4,$5)",
       ["u1", "alice", 30, 88.5, True])
check("插入 tag", r and r["tag"].startswith("INSERT"), str(r and r["tag"]))
for row in [["u2", "bob", 25, 72.0, False], ["u3", "carol", 35, 91.25, True]]:
    ok("插入 " + row[0], "INSERT INTO sqlcheck_users (id,name,age,score,active) VALUES ($1,$2,$3,$4,$5)", row)

r = ok("查询排序", "SELECT id, name, age FROM sqlcheck_users ORDER BY age")
check("排序结果", r and [x[0] for x in r["rows"]] == ["u2", "u1", "u3"], str(r and r["rows"]))
r = ok("聚合", "SELECT COUNT(*), SUM(age), AVG(score) FROM sqlcheck_users")
check("聚合值", r and r["rows"][0][0] == 3 and r["rows"][0][1] == 90, str(r and r["rows"]))

r = ok("float 参数", "SELECT $1", [1.5])
check("float 参数回读", r and abs(r["rows"][0][0] - 1.5) < 1e-9, str(r and r["rows"]))

r = ok("WHERE + LIKE", "SELECT id FROM sqlcheck_users WHERE name LIKE $1", ["a%"])
check("LIKE 结果", r and r["rows"] == [["u1"]], str(r and r["rows"]))

# ---- 自省：SHOW TABLES / DESCRIBE ----
r = ok("SHOW TABLES", "SHOW TABLES")
names = [x[0] for x in (r or {}).get("rows", [])]
check("表清单含 sqlcheck_users 且不含系统表", "sqlcheck_users" in names and not any(n.startswith("__") for n in names), str(names))

r = ok("DESCRIBE", "DESCRIBE sqlcheck_users")
cols = [x[0] for x in (r or {}).get("rows", [])]
check("DESCRIBE 列齐全", cols == ["id", "name", "age", "score", "active"], str(cols))
check("DESCRIBE 标出主键", r and r["rows"][0][2] == "PRI", str(r and r["rows"][0]))

# ---- 错误分类 ----
_, err = sql("SELECT nope FROM sqlcheck_users")
check("未知列报错", err is not None and "does not exist" in err, str(err))
_, err = sql("SELECT id FROM no_such_table")
check("未知表报错", err is not None and "does not exist" in err and "no_such_table" in err, str(err))
_, err = sql("INSERT INTO sqlcheck_users (id,name) VALUES ('u1','dup')")
check("主键冲突报错", err is not None and "duplicate key" in err, str(err))
_, err = sql("DELETE FROM sqlcheck_users")
check("无 WHERE 的 DELETE 被拒", err is not None and "WHERE" in err, str(err))

# ---- 类型与 NULL ----
ok("插入 NULL", "INSERT INTO sqlcheck_users (id,name,age) VALUES ('n1','nullage',NULL)")
r = ok("IS NULL", "SELECT id FROM sqlcheck_users WHERE age IS NULL")
check("IS NULL 命中", r and r["rows"] == [["n1"]], str(r and r["rows"]))
r = ok("NULL 参与比较为空", "SELECT COUNT(*) FROM sqlcheck_users WHERE age > 0")
check("NULL 不参与计数", r and r["rows"][0][0] == 3, str(r and r["rows"]))

# ---- 更新与删除 ----
r = ok("更新", "UPDATE sqlcheck_users SET age = 31 WHERE id = 'u1'")
check("更新行数", r is not None and r.get("affected", 0) in (0, 1), str(r))
r = ok("删除", "DELETE FROM sqlcheck_users WHERE id = 'n1'")
check("删除后计数", ok("计数", "SELECT COUNT(*) FROM sqlcheck_users")["rows"][0][0] == 3)

# ---- 关系能力：CTE / UNION / 子查询 / 窗口 / 外键 / ALTER ----
ok("建部门表", "CREATE TABLE sqlcheck_dept (id TEXT PRIMARY KEY, name TEXT NOT NULL, parent_id TEXT)")
ok("建员工表", "CREATE TABLE sqlcheck_emp (id TEXT PRIMARY KEY, name TEXT NOT NULL, dept_id TEXT, salary INT)")
ok("插入部门", "INSERT INTO sqlcheck_dept (id,name,parent_id) VALUES ('d1','技术部',''),('d2','平台组','d1'),('d3','市场部','')")
ok("插入员工", "INSERT INTO sqlcheck_emp (id,name,dept_id,salary) VALUES "
   "('e1','张三','d1',30000),('e2','李四','d1',28000),('e3','王五','d2',26000),('e4','赵六','d3',20000)")

r = ok("CTE", "WITH cnt AS (SELECT dept_id, COUNT(*) n FROM sqlcheck_emp GROUP BY dept_id) "
     "SELECT c.dept_id, c.n FROM cnt c WHERE c.n >= 2 ORDER BY c.dept_id")
check("CTE 结果", r and r["rows"] == [["d1", 2]], str(r and r["rows"]))

r = ok("UNION", "SELECT dept_id FROM sqlcheck_emp UNION SELECT id FROM sqlcheck_dept")
check("UNION 去重", r and len(r["rows"]) == len({x[0] for x in r["rows"]}), str(r and r["rows"]))

r = ok("COUNT(DISTINCT)", "SELECT COUNT(DISTINCT dept_id) FROM sqlcheck_emp")
check("COUNT(DISTINCT) 值", r and r["rows"][0][0] == 3, str(r and r["rows"]))

r = ok("关联子查询", "SELECT e.name, (SELECT COUNT(*) FROM sqlcheck_emp x WHERE x.dept_id = e.dept_id) peers "
     "FROM sqlcheck_emp e WHERE e.id = 'e1'")
check("关联子查询按行求值", r and r["rows"][0][1] == 2, str(r and r["rows"]))

r = ok("LAG/LEAD", "SELECT name, LAG(salary) OVER (PARTITION BY dept_id ORDER BY salary DESC) prev "
     "FROM sqlcheck_emp WHERE dept_id = 'd1' ORDER BY salary DESC")
check("LAG 首行为 NULL", r and r["rows"][0][1] is None and r["rows"][1][1] == 30000, str(r and r["rows"]))

r = ok("命名窗口 + ROWS 帧", "SELECT name, SUM(salary) OVER w run FROM sqlcheck_emp "
     "WHERE dept_id = 'd1' WINDOW w AS (PARTITION BY dept_id ORDER BY salary DESC "
     "ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) ORDER BY salary DESC")
check("累计和", r and [x[1] for x in r["rows"]] == [30000, 58000], str(r and r["rows"]))

r = ok("RIGHT JOIN", "SELECT d.name, e.name FROM sqlcheck_emp e RIGHT JOIN sqlcheck_dept d ON d.id = e.dept_id "
     "WHERE d.id = 'd3'")
check("RIGHT JOIN 保留右表", r and r["rows"] == [["市场部", "赵六"]], str(r and r["rows"]))

r = ok("FULL JOIN", "SELECT d.id FROM sqlcheck_emp e FULL JOIN sqlcheck_dept d ON d.id = e.dept_id "
     "WHERE e.id IS NULL ORDER BY d.id")
check("FULL JOIN 补空行", r and r["rows"] == [], str(r and r["rows"]))

r = ok("CROSS JOIN", "SELECT COUNT(*) FROM sqlcheck_dept a CROSS JOIN sqlcheck_dept b")
check("CROSS JOIN 行数", r and r["rows"][0][0] == 9, str(r and r["rows"]))

r = ok("EXPLAIN 带代价与顺序", "EXPLAIN SELECT e.name, d.name FROM sqlcheck_emp e JOIN sqlcheck_dept d ON d.id = e.dept_id")
plan = "\n".join(x[0] for x in (r or {}).get("rows", []))
check("EXPLAIN 含 JoinOrder/cost", "JoinOrder" in plan and "cost=" in plan, plan[:200])

# 多列外键与级联
ok("建租户表", "CREATE TABLE sqlcheck_acc (id TEXT PRIMARY KEY, tenant TEXT NOT NULL)")
ok("唯一复合索引", "CREATE UNIQUE INDEX sqlcheck_acc_t ON sqlcheck_acc (tenant, id)")
ok("建子表（级联）", "CREATE TABLE sqlcheck_post (id TEXT PRIMARY KEY, tenant TEXT NOT NULL, acc TEXT NOT NULL, "
   "CONSTRAINT sqlcheck_post_fk FOREIGN KEY (tenant, acc) REFERENCES sqlcheck_acc (tenant, id) ON DELETE CASCADE)")
ok("插入租户", "INSERT INTO sqlcheck_acc (id,tenant) VALUES ('a1','t1')")
ok("插入子行", "INSERT INTO sqlcheck_post (id,tenant,acc) VALUES ('p1','t1','a1')")
_, err = sql("INSERT INTO sqlcheck_post (id,tenant,acc) VALUES ('p2','t2','a1')")
check("复合外键不匹配被拒", err is not None and "foreign key" in err, str(err))
_, err = sql("INSERT INTO sqlcheck_acc (id,tenant) VALUES ('a1','t9')")
check("唯一复合索引生效", err is not None and "unique" in err, str(err))
r = ok("级联删除", "DELETE FROM sqlcheck_acc WHERE id = 'a1'")
r = ok("级联后子表为空", "SELECT COUNT(*) FROM sqlcheck_post")
check("CASCADE 删掉了子行", r and r["rows"][0][0] == 0, str(r and r["rows"]))

# ALTER TABLE
ok("加列带默认值", "ALTER TABLE sqlcheck_emp ADD COLUMN level INT DEFAULT 1 NOT NULL")
r = ok("存量行已回填默认值", "SELECT level FROM sqlcheck_emp WHERE id = 'e1'")
check("DEFAULT 回填", r and r["rows"][0][0] == 1, str(r and r["rows"]))
ok("改列名", "ALTER TABLE sqlcheck_emp RENAME COLUMN salary TO pay")
r = ok("改列名后仍可查", "SELECT pay FROM sqlcheck_emp WHERE id = 'e1'")
check("RENAME 生效", r and r["rows"][0][0] == 30000, str(r and r["rows"]))
ok("删列", "ALTER TABLE sqlcheck_emp DROP COLUMN level")
_, err = sql("SELECT level FROM sqlcheck_emp")
check("删列后不可查", err is not None, str(err))
_, err = sql("ALTER TABLE sqlcheck_emp DROP COLUMN id")
check("删主键列被拒", err is not None and "primary key" in err, str(err))

# ---- 会话事务与保存点 ----
_, err = sql("BEGIN")
check("无 session 的 BEGIN 被拒", err is not None and "session" in err, str(err))
ok("会话 BEGIN", "BEGIN", session="sqlcheck-tx")
ok("会话写入 A", "INSERT INTO sqlcheck_dept (id,name,parent_id) VALUES ('t1','临时A','')", session="sqlcheck-tx")
ok("会话 SAVEPOINT", "SAVEPOINT sp1", session="sqlcheck-tx")
ok("会话写入 B", "INSERT INTO sqlcheck_dept (id,name,parent_id) VALUES ('t2','临时B','')", session="sqlcheck-tx")
ok("会话 ROLLBACK TO", "ROLLBACK TO SAVEPOINT sp1", session="sqlcheck-tx")
ok("会话 COMMIT", "COMMIT", session="sqlcheck-tx")
r = ok("保存点回滚生效", "SELECT id FROM sqlcheck_dept WHERE id IN ('t1','t2') ORDER BY id")
check("只留下保存点之前的那行", r and r["rows"] == [["t1"]], str(r and r["rows"]))
ok("再开事务", "BEGIN", session="sqlcheck-tx2")
ok("写入 C", "INSERT INTO sqlcheck_dept (id,name,parent_id) VALUES ('t3','临时C','')", session="sqlcheck-tx2")
ok("整体回滚", "ROLLBACK", session="sqlcheck-tx2")
r = ok("回滚后不残留", "SELECT COUNT(*) FROM sqlcheck_dept WHERE id = 't3'")
check("ROLLBACK 生效", r and r["rows"][0][0] == 0, str(r and r["rows"]))

# ---- 递归 CTE / WITH + DML / 隔离级别 / RANGE 偏移帧 / 连接符 ----
ok("建树表", "CREATE TABLE sqlcheck_tree (id TEXT PRIMARY KEY, up TEXT)")
ok("写树", "INSERT INTO sqlcheck_tree (id,up) VALUES ('1',''), ('2','1'), ('3','2'), ('4','3')")
r = ok("递归 CTE 向上爬",
       "WITH RECURSIVE walk(id) AS (SELECT '4' UNION ALL SELECT t.up FROM sqlcheck_tree t JOIN walk w ON t.id = w.id WHERE t.up <> '') "
       "SELECT id FROM walk ORDER BY id")
check("递归结果 4 层", r and r["rows"] == [["1"], ["2"], ["3"], ["4"]], str(r and r["rows"]))
r = ok("递归 CTE 计数",
       "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 10) SELECT COUNT(*) FROM n")
check("递归出 10 行", r and r["rows"][0][0] == 10, str(r and r["rows"]))
ok("建副本表", "CREATE TABLE sqlcheck_tree2 (id TEXT PRIMARY KEY)")
r = ok("WITH + INSERT SELECT",
       "WITH RECURSIVE walk(id) AS (SELECT '4' UNION ALL SELECT t.up FROM sqlcheck_tree t JOIN walk w ON t.id = w.id WHERE t.up <> '') "
       "INSERT INTO sqlcheck_tree2 (id) SELECT id FROM walk")
check("插了 4 行", r and r["affected"] == 4, str(r))
r = ok("计数副本", "SELECT COUNT(*) FROM sqlcheck_tree2")
check("副本 4 行", r and r["rows"][0][0] == 4, str(r and r["rows"]))
ok("WITH + DELETE",
   "WITH gone AS (SELECT id FROM sqlcheck_tree2 WHERE id = '1') DELETE FROM sqlcheck_tree2 WHERE id IN (SELECT id FROM gone)")
r = ok("删除生效", "SELECT COUNT(*) FROM sqlcheck_tree2")
check("副本剩 3 行", r and r["rows"][0][0] == 3, str(r and r["rows"]))

# 隔离级别：可重复读看到的是事务开始时的快照
ok("隔离会话 BEGIN", "BEGIN ISOLATION LEVEL REPEATABLE READ", session="sqlcheck-iso")
r = ok("快照内首读", "SELECT COUNT(*) FROM sqlcheck_tree2", session="sqlcheck-iso")
before = r["rows"][0][0] if r else -1
ok("外部插入", "INSERT INTO sqlcheck_tree2 (id) VALUES ('9')")
r = ok("快照内再读", "SELECT COUNT(*) FROM sqlcheck_tree2", session="sqlcheck-iso")
check("可重复读：两次一致", r and r["rows"][0][0] == before, f"before={before} now={r and r['rows']}")
ok("隔离会话 COMMIT", "COMMIT", session="sqlcheck-iso")
r = ok("提交后读最新", "SELECT COUNT(*) FROM sqlcheck_tree2")
check("提交后能看到新行", r and r["rows"][0][0] == before + 1, str(r and r["rows"]))
_, err = sql("BEGIN ISOLATION LEVEL READ UNCOMMITTED", session="sqlcheck-iso2")
check("READ UNCOMMITTED 被拒", err is not None and "UNCOMMITTED" in err.upper(), str(err))
ok("SET TRANSACTION ISOLATION", "SET TRANSACTION ISOLATION LEVEL SERIALIZABLE", session="sqlcheck-iso3")

# RANGE 偏移帧：值域窗口，与 ROWS 的行走窗口不同
ok("建薪表", "CREATE TABLE sqlcheck_pay (id TEXT PRIMARY KEY, s INT)")
ok("写薪", "INSERT INTO sqlcheck_pay (id,s) VALUES ('a',100), ('b',200), ('c',300), ('d',1000)")
r = ok("RANGE 100 PRECEDING",
       "SELECT s, SUM(s) OVER (ORDER BY s RANGE BETWEEN 100 PRECEDING AND CURRENT ROW) AS w FROM sqlcheck_pay ORDER BY s")
check("值域帧结果", r and r["rows"] == [[100, 100], [200, 300], [300, 500], [1000, 1000]],
      str(r and r["rows"]))
r = ok("ROWS 1 PRECEDING 对照",
       "SELECT s, SUM(s) OVER (ORDER BY s ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) AS w FROM sqlcheck_pay ORDER BY s")
check("行走帧结果", r and r["rows"] == [[100, 100], [200, 300], [300, 500], [1000, 1300]],
      str(r and r["rows"]))

# 字符串连接
r = ok("连接符", "SELECT 'a' || 'b' AS c, NULL || 'x' AS d")
check("连接符结果", r and r["rows"] == [["ab", None]], str(r and r["rows"]))

# COUNT(列) / COUNT(DISTINCT 列) 快路径与真实结果一致
r = ok("COUNT 列", "SELECT COUNT(*) a, COUNT(up) b, COUNT(DISTINCT up) c FROM sqlcheck_tree")
# up 上有一行是空串（不是 NULL），所以 COUNT(up)=4、去重后仍是 4 个不同取值
check("COUNT 列计数正确", r and r["rows"] == [[4, 4, 4]], str(r and r["rows"]))

ok("清理 sqlcheck_tree", "DROP TABLE sqlcheck_tree")
ok("清理 sqlcheck_tree2", "DROP TABLE sqlcheck_tree2")
ok("清理 sqlcheck_pay", "DROP TABLE sqlcheck_pay")

# ---- 只读 Key 不能写 ----
if READ_KEY:
    _, err = sql("INSERT INTO sqlcheck_users (id) VALUES ('ro')", key=READ_KEY)
    check("只读 Key 写被拒", err is not None, str(err))
    r, err = sql("SELECT COUNT(*) FROM sqlcheck_users", key=READ_KEY)
    check("只读 Key 能读", err is None and r["rows"][0][0] == 3, str(err))
else:
    print("SKIP  只读 Key 用例（未设置 LIDB_READ_KEY）")

# ---- 安全边界（0.16.0）：表级白名单 / DDL 独立授权 / Key 吊销 / 指标鉴权 / 审计 ----
def http(method, path, body=None, key=None, headers=None):  # noqa: D401
    """普通 JSON 请求：返回 (状态码, 解析后的 body 或原文)。"""
    data = json.dumps(body).encode() if body is not None else None
    hdrs = {"Authorization": "Bearer " + (key or KEY), "Content-Type": "application/json"}
    if headers:
        hdrs.update(headers)
    req = urllib.request.Request(ADDR + path, data=data, method=method, headers=hdrs)
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            raw = resp.read()
            try:
                return resp.status, json.loads(raw or b"{}")
            except ValueError:
                return resp.status, raw.decode(errors="replace")
    except urllib.error.HTTPError as e:
        raw = e.read().decode()
        try:
            return e.code, json.loads(raw)
        except Exception:
            return e.code, raw

ok("安全：建白名单表", "CREATE TABLE sqlcheck_sec (id TEXT PRIMARY KEY, n INT)")
ok("安全：建越权表", "CREATE TABLE sqlcheck_secret (id TEXT PRIMARY KEY, n INT)")
ok("安全：写入秘密表数据", "INSERT INTO sqlcheck_secret (id,n) VALUES ('s1', 42)")
try:
    code, issued = http("POST", "/v2/keys", {"name": "httpcheck-scoped", "scope": "write", "tables": ["sqlcheck_sec"]})
    check("安全：签发表级 write Key", code == 201 and issued.get("tables") == ["sqlcheck_sec"], f"{code} {issued}")
    skey = issued.get("key", "")
    code, body = http("POST", "/v2/sql", {"sql": "DROP TABLE sqlcheck_secret"}, skey)
    check("安全：write Key 无 DDL", code == 403, f"{code} {body}")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT * FROM sqlcheck_secret"}, skey)
    check("安全：表级 Key 越权读被拒", code == 403, f"{code} {body}")
    code, body = http("POST", "/v2/sql",
                      {"sql": "SELECT * FROM sqlcheck_sec WHERE id IN (SELECT id FROM sqlcheck_secret)"}, skey)
    check("安全：子查询夹带被拒", code == 403, f"{code} {body}")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT COUNT(*) FROM sqlcheck_sec"}, skey)
    check("安全：白名单内可读", code == 200, f"{code} {body}")
    code, body = http("GET", "/v2/changes?limit=5", None, skey)
    check("安全：全库变更流对表级 Key 关闭", code == 403, f"{code}")
    code, lst = http("GET", "/v2/keys")
    fps = [k["fingerprint"] for k in lst.get("keys", []) if k.get("name") == "httpcheck-scoped"]
    check("安全：密钥列表带指纹", code == 200 and len(fps) == 1, f"{code} {fps}")
    if fps:
        code, _ = http("DELETE", "/v2/keys/" + fps[0])
        check("安全：按指纹吊销", code == 200, str(code))
        code, body = http("POST", "/v2/sql", {"sql": "SELECT COUNT(*) FROM sqlcheck_sec"}, skey)
        check("安全：吊销后立刻失效", code == 401, f"{code}")
finally:
    pass

# 不带任何 Authorization 头去拿指标：默认必须 401（-metrics-public 时才放开）
try:
    with urllib.request.urlopen(ADDR + "/v2/metrics", timeout=30) as resp:
        anon = resp.status
except urllib.error.HTTPError as e:
    anon = e.code
check("安全：/v2/metrics 默认要 Key", anon == 401, str(anon))
code, body = http("GET", "/v2/audit?limit=20")
entries = body.get("entries", []) if isinstance(body, dict) else []
check("安全：审计有记录", code == 200 and any(e.get("action") == "key.issue" for e in entries),
      f"{code} n={len(entries)}")

# ---------- 0.17.0：行/列策略、审计链、集合隔离 ----------
ok("策略：建表", "CREATE TABLE sqlcheck_rows (id TEXT PRIMARY KEY, tenant TEXT, card_no TEXT, n INT)")
ok("策略：写 acme 行", "INSERT INTO sqlcheck_rows (id,tenant,card_no,n) VALUES ('r-a1','acme','6222-1111',1)")
ok("策略：写 beta 行", "INSERT INTO sqlcheck_rows (id,tenant,card_no,n) VALUES ('r-b1','beta','6222-2222',2)")
try:
    code, issued = http("POST", "/v2/keys", {
        "name": "httpcheck-policy", "scope": "write", "tables": ["sqlcheck_rows"],
        "policy": {
            "rows": [{"table": "sqlcheck_rows", "column": "tenant", "values": ["acme"]}],
            "cols": [{"table": "sqlcheck_rows", "columns": ["card_no"]}],
        },
    })
    check("策略：签发带行/列策略的 Key", code == 201 and issued.get("policy"), f"{code} {issued}")
    pkey = issued.get("key", "")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT id,tenant FROM sqlcheck_rows"}, pkey)
    rows = body.get("rows", []) if isinstance(body, dict) else []
    check("策略：只能读到自己的行", code == 200 and len(rows) == 1 and rows[0][1] == "acme", f"{code} {body}")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT id FROM sqlcheck_rows WHERE id='r-b1'"}, pkey)
    check("策略：点名别人的行也读不到", code == 200 and body.get("rows") == [], f"{code} {body}")
    code, _ = http("POST", "/v2/sql", {"sql": "SELECT card_no FROM sqlcheck_rows"}, pkey)
    check("策略：被禁列直接拒绝", code == 403, str(code))
    code, _ = http("POST", "/v2/sql",
                   {"sql": "INSERT INTO sqlcheck_rows (id,tenant,n) VALUES ('r-x','beta',9)"}, pkey)
    check("策略：写到别的租户被拒", code == 403, str(code))
    code, _ = http("POST", "/v2/sql", {"sql": "UPDATE sqlcheck_rows SET tenant='beta' WHERE id='r-a1'"}, pkey)
    check("策略：改行逃逸被拒", code == 403, str(code))
    code, body = http("POST", "/v2/sql", {"sql": "DELETE FROM sqlcheck_rows WHERE id='r-b1'"}, pkey)
    check("策略：删不到别人的行", code == 200 and body.get("affected") == 0, f"{code} {body}")
    code, _ = http("GET", "/v2/tables/sqlcheck_rows/records?limit=5", None, pkey)
    check("策略：列表端点要求走 SQL", code == 403, str(code))
    code, _ = http("GET", "/v2/tables/sqlcheck_rows/records/r-b1", None, pkey)
    check("策略：别人的记录 404", code == 404, str(code))

    # ---- 0.18.0：范围规则 ----
    code, issued = http("POST", "/v2/keys", {
        "name": "httpcheck-range", "scope": "write", "tables": ["sqlcheck_rows"],
        "policy": {"rows": [{"table": "sqlcheck_rows", "column": "n", "op": ">=", "value": "2"}]},
    })
    check("策略v2：签发范围规则 Key", code == 201, f"{code} {issued}")
    rkey = issued.get("key", "")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT id,n FROM sqlcheck_rows"}, rkey)
    rows = body.get("rows", []) if isinstance(body, dict) else []
    check("策略v2：范围规则只放行 n>=2", code == 200 and len(rows) == 1 and rows[0][1] == 2,
          f"{code} {body}")
    code, _ = http("POST", "/v2/sql",
                   {"sql": "INSERT INTO sqlcheck_rows (id,tenant,n) VALUES ('r-x2','acme',1)"}, rkey)
    check("策略v2：范围外写入被拒", code == 403, str(code))

    # ---- 0.18.0：列掩码 ----
    code, issued = http("POST", "/v2/keys", {
        "name": "httpcheck-mask", "scope": "read", "tables": ["sqlcheck_rows"],
        "policy": {"cols": [{"table": "sqlcheck_rows", "columns": ["card_no"], "mask": "last4"}]},
    })
    check("策略v2：签发掩码 Key", code == 201, f"{code} {issued}")
    mkey = issued.get("key", "")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT id,card_no FROM sqlcheck_rows WHERE id='r-a1'"}, mkey)
    rows = body.get("rows", []) if isinstance(body, dict) else []
    check("策略v2：掩码列返回值是掩码", code == 200 and rows and rows[0][1] == "****1111",
          f"{code} {body}")
    code, _ = http("POST", "/v2/sql", {"sql": "SELECT id FROM sqlcheck_rows WHERE card_no='6222-1111'"}, mkey)
    check("策略v2：掩码列进 WHERE 被拒", code == 403, str(code))
    code, _ = http("POST", "/v2/sql", {"sql": "SELECT COUNT(card_no) FROM sqlcheck_rows"}, mkey)
    check("策略v2：掩码列进聚合被拒", code == 403, str(code))

    # ---- 0.18.0：危险操作守卫（表名不在 -guard-allow 里）----
    ok("守卫：建探针表", "CREATE TABLE guard_probe (id TEXT PRIMARY KEY)")
    code, body = http("POST", "/v2/sql", {"sql": "DROP TABLE guard_probe"})
    check("守卫：DROP TABLE 默认被拒", code == 403 and "dangerous statement" in str(body), f"{code} {body}")
    code, _ = http("POST", "/v2/sql", {"sql": "DELETE FROM guard_probe"})
    check("守卫：无 WHERE 的 DELETE 被拒", code == 403, str(code))
    code, body = http("POST", "/v2/sql", {"sql": "DROP TABLE guard_probe"},
                      headers={"X-LIDB-Danger": "guard_probe"})
    check("守卫：带确认头放行一次", code == 200, f"{code} {body}")
    code, body = http("POST", "/v2/sql", {"sql": "DROP TABLE guard_probe"},
                      headers={"X-LIDB-Danger": "another_table"})
    check("守卫：确认头值必须等于表名", code == 403, f"{code} {body}")

    # ---- 0.18.0：审计链锚定 ----
    code, anch = http("POST", "/v2/audit/anchor")
    check("审计锚定：写一条", code == 200 and anch.get("tail"), f"{code} {anch}")
    code, av = http("GET", "/v2/audit/anchor")
    check("审计锚定：校验通过", code == 200 and av.get("ok") is True, f"{code} {av}")
    code, chk = http("GET", "/v2/audit/verify")
    check("审计链：校验通过", code == 200 and chk.get("ok") is True, f"{code} {chk}")
    # 老库升上来时有一批 0.16.x 的无 MAC 记录：必须如实报成 legacy，而不是当成篡改。
    check("审计链：旧格式记录单独计数", code == 200 and isinstance(chk.get("legacy"), int)
          and isinstance(chk.get("keyed"), bool), f"{code} {chk}")
    # ---- 0.19.0：掩码格式自定义（keep:N / pattern: / hash）----
    code, issued = http("POST", "/v2/keys", {
        "name": "httpcheck-keep", "scope": "read", "tables": ["sqlcheck_rows"],
        "policy": {"cols": [{"table": "sqlcheck_rows", "columns": ["card_no"], "mask": "keep:4"}]},
    })
    check("掩码格式：签发 keep:4 Key", code == 201, f"{code} {issued}")
    kkey = issued.get("key", "")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT card_no FROM sqlcheck_rows WHERE id='r-a1'"}, kkey)
    rows = body.get("rows", []) if isinstance(body, dict) else []
    check("掩码格式：keep:4 保留前 4 位、长度不变（6222-1111 → 6222*****）",
          code == 200 and rows and rows[0][0] == "6222*****", f"{code} {body}")
    code, issued = http("POST", "/v2/keys", {
        "name": "httpcheck-pattern", "scope": "read", "tables": ["sqlcheck_rows"],
        "policy": {"cols": [{"table": "sqlcheck_rows", "columns": ["card_no"],
                             "mask": "pattern:xxxx-****-****-xxxx"}]},
    })
    check("掩码格式：签发 pattern Key", code == 201, f"{code} {issued}")
    pkey2 = issued.get("key", "")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT card_no FROM sqlcheck_rows WHERE id='r-a1'"}, pkey2)
    rows = body.get("rows", []) if isinstance(body, dict) else []
    check("掩码格式：输入短于模板数据位时整串遮住（9 位 < 16 位 → *********）",
          code == 200 and rows and rows[0][0] == "*********", f"{code} {body}")
    code, issued = http("POST", "/v2/keys", {
        "name": "httpcheck-hash", "scope": "read", "tables": ["sqlcheck_rows"],
        "policy": {"cols": [{"table": "sqlcheck_rows", "columns": ["card_no"], "mask": "hash"}]},
    })
    hkey = issued.get("key", "") if code == 201 else ""
    code, body = http("POST", "/v2/sql",
                      {"sql": "SELECT card_no FROM sqlcheck_rows WHERE id IN ('r-a1','r-b1') ORDER BY id"}, hkey)
    rows = body.get("rows", []) if isinstance(body, dict) else []
    check("掩码格式：hash 输出 #+16 位十六进制且同值可比对",
          code == 200 and len(rows) == 2 and all(str(r[0]).startswith("#") and len(str(r[0])) == 17
                                                 for r in rows) and rows[0][0] != rows[1][0],
          f"{code} {body}")
    code, _ = http("POST", "/v2/keys", {
        "name": "httpcheck-badmask", "scope": "read",
        "policy": {"cols": [{"table": "sqlcheck_rows", "columns": ["card_no"], "mask": "keep:0"}]},
    })
    check("掩码格式：越界位数签发被拒", code == 400, str(code))
    code, _ = http("POST", "/v2/keys", {
        "name": "httpcheck-badmask2", "scope": "read",
        "policy": {"cols": [{"table": "sqlcheck_rows", "columns": ["card_no"], "mask": "pattern:xxxx"}]},
    })
    check("掩码格式：没有 * 的模板签发被拒", code == 400, str(code))

    # ---- 0.19.0：守卫的语义级判定（`WHERE 1=1` 与主键等值）----
    ok("守卫语义：建表", "CREATE TABLE guard_sem (id TEXT PRIMARY KEY, status TEXT)")
    ok("守卫语义：写一行", "INSERT INTO guard_sem (id,status) VALUES ('g1','paid')")
    for name, stmt in [
        ("守卫语义：WHERE 1=1 视为整表", "DELETE FROM guard_sem WHERE 1=1"),
        ("守卫语义：常量比较恒真", "DELETE FROM guard_sem WHERE 'a'<>'b'"),
        ("守卫语义：AND 链恒真", "DELETE FROM guard_sem WHERE 1=1 AND 2>1"),
        ("守卫语义：OR 一侧恒真", "DELETE FROM guard_sem WHERE id='g1' OR 1=1"),
        ("守卫语义：UPDATE 恒真", "UPDATE guard_sem SET status='x' WHERE 2>1"),
    ]:
        code, body = http("POST", "/v2/sql", {"sql": stmt})
        check(name, code == 403 and "dangerous statement" in str(body), f"{code} {body}")
    code, body = http("POST", "/v2/sql", {"sql": "DELETE FROM guard_sem WHERE id='nope'"})
    check("守卫语义：主键等值放行（最多动一行）", code == 200, f"{code} {body}")
    code, body = http("POST", "/v2/sql", {"sql": "DELETE FROM guard_sem WHERE status='nobody'"})
    check("守卫语义：条件不限定主键默认放行（非 strict）", code == 200, f"{code} {body}")
    code, _ = http("POST", "/v2/sql", {"sql": "DROP TABLE guard_sem"},
                   headers={"X-LIDB-Danger": "guard_sem"})
    check("守卫语义：清理探针表", code == 200, str(code))

    # ---- 0.19.0：行策略表达式（跨列 / 函数 / 子查询）----
    ok("行表达式：建表", "CREATE TABLE sqlcheck_expr (id TEXT PRIMARY KEY, dept INT, owner TEXT, "
                        "amount INT, budget INT, status TEXT)")
    ok("行表达式：建部门表", "CREATE TABLE sqlcheck_expr_ok (id TEXT PRIMARY KEY, dept INT)")
    for stmt in [
        "INSERT INTO sqlcheck_expr (id,dept,owner,amount,budget,status) VALUES ('e1',3,'me',100,500,'PAID')",
        "INSERT INTO sqlcheck_expr (id,dept,owner,amount,budget,status) VALUES ('e2',3,'you',900,500,'draft')",
        "INSERT INTO sqlcheck_expr (id,dept,owner,amount,budget,status) VALUES ('e3',4,'me',100,500,'paid')",
        "INSERT INTO sqlcheck_expr (id,dept,owner,amount,budget,status) VALUES ('e4',5,'x',100,50,'paid')",
        "INSERT INTO sqlcheck_expr_ok (id,dept) VALUES ('k1',3)",
    ]:
        ok("行表达式：准备数据", stmt)

    def expr_key(name, expr, tables=None):
        pol = {"rows": [{"table": "sqlcheck_expr", "expr": expr}]}
        body = {"name": name, "scope": "write", "policy": pol}
        if tables:
            body["tables"] = tables
        code, issued = http("POST", "/v2/keys", body)
        return code, issued.get("key", "") if code == 201 else "", issued

    code, ekey, issued = expr_key("httpcheck-expr", "dept = 3 OR lower(owner) = 'me'")
    check("行表达式：签发（OR + 函数）", code == 201, f"{code} {issued}")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT id FROM sqlcheck_expr ORDER BY id"}, ekey)
    rows = [r[0] for r in body.get("rows", [])] if isinstance(body, dict) else []
    check("行表达式：dept=3 或 owner=me（e1,e2,e3）", code == 200 and rows == ["e1", "e2", "e3"],
          f"{code} {body}")
    code, _ = http("POST", "/v2/sql",
                   {"sql": "INSERT INTO sqlcheck_expr (id,dept,owner) VALUES ('e9',9,'z')"}, ekey)
    check("行表达式：写越界被拒", code == 403, str(code))

    code, ckey, issued = expr_key("httpcheck-expr-cross", "amount <= budget")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT id FROM sqlcheck_expr ORDER BY id"}, ckey)
    rows = [r[0] for r in body.get("rows", [])] if isinstance(body, dict) else []
    check("行表达式：跨列比较（amount<=budget → e1,e3）", code == 200 and rows == ["e1", "e3"],
          f"{code} {body}")

    code, skey, issued = expr_key("httpcheck-expr-sub", "dept IN (SELECT dept FROM sqlcheck_expr_ok)")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT id FROM sqlcheck_expr ORDER BY id"}, skey)
    rows = [r[0] for r in body.get("rows", [])] if isinstance(body, dict) else []
    check("行表达式：不关联子查询（dept IN (SELECT ...) → e1,e2）", code == 200 and rows == ["e1", "e2"],
          f"{code} {body}")

    code, xkey, issued = expr_key(
        "httpcheck-expr-corr",
        "EXISTS (SELECT 1 FROM sqlcheck_expr_ok WHERE sqlcheck_expr_ok.dept = sqlcheck_expr.dept)")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT id FROM sqlcheck_expr ORDER BY id"}, xkey)
    rows = [r[0] for r in body.get("rows", [])] if isinstance(body, dict) else []
    check("行表达式：关联 EXISTS 按行求值（→ e1,e2）", code == 200 and rows == ["e1", "e2"],
          f"{code} {body}")

    code, _ = http("POST", "/v2/keys", {
        "name": "httpcheck-expr-nobool", "scope": "read",
        "policy": {"rows": [{"table": "sqlcheck_expr", "expr": "1"}]},
    })
    check("行表达式：非布尔条件签发被拒", code == 400, str(code))
    code, _ = http("POST", "/v2/keys", {
        "name": "httpcheck-expr-agg", "scope": "read",
        "policy": {"rows": [{"table": "sqlcheck_expr", "expr": "count(*) > 0"}]},
    })
    check("行表达式：聚合函数签发被拒", code == 400, str(code))
    code, _ = http("POST", "/v2/keys", {
        "name": "httpcheck-expr-scope", "scope": "read", "tables": ["sqlcheck_expr"],
        "policy": {"rows": [{"table": "sqlcheck_expr", "expr": "dept IN (SELECT dept FROM sqlcheck_expr_ok)"}]},
    })
    check("行表达式：子查询读表白名单外的表签发被拒", code == 400, str(code))
    code, _ = http("POST", "/v2/keys", {
        "name": "httpcheck-expr-hidden", "scope": "read",
        "policy": {
            "rows": [{"table": "sqlcheck_expr", "expr": "owner = 'me'"}],
            "cols": [{"table": "sqlcheck_expr", "columns": ["owner"]}],
        },
    })
    check("行表达式：引用同策略里被隐藏的列签发被拒", code == 400, str(code))

    # ---- 0.19.0：列级权限按表归属（JOIN 同名列不再误伤）----
    ok("列归属：建订单表", "CREATE TABLE sqlcheck_ord (id TEXT PRIMARY KEY, customer_id TEXT, status TEXT)")
    ok("列归属：建客户表", "CREATE TABLE sqlcheck_cus (id TEXT PRIMARY KEY, name TEXT, phone TEXT)")
    ok("列归属：写客户", "INSERT INTO sqlcheck_cus (id,name,phone) VALUES ('c1','Ann','13800000001')")
    ok("列归属：写订单", "INSERT INTO sqlcheck_ord (id,customer_id,status) VALUES ('o1','c1','paid')")

    def deny_key(name, deny):
        code, issued = http("POST", "/v2/keys", {
            "name": name, "scope": "read",
            "policy": {"cols": [{"table": "sqlcheck_cus", "columns": [deny]}]},
        })
        return code, issued.get("key", ""), issued

    code, jkey, issued = deny_key("httpcheck-colscope", "phone")
    check("列归属：签发 deny phone 的 Key", code == 201, f"{code} {issued}")
    code, body = http("POST", "/v2/sql",
                      {"sql": "SELECT o.id, c.name FROM sqlcheck_ord o JOIN sqlcheck_cus c "
                              "ON o.customer_id = c.id"}, jkey)
    check("列归属：JOIN 用两边同名列 id 不再被误伤", code == 200 and body.get("rows") == [["o1", "Ann"]],
          f"{code} {body}")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT phone FROM sqlcheck_cus"}, jkey)
    check("列归属：单表裸列精确命中被禁表", code == 403, f"{code} {body}")
    code, body = http("POST", "/v2/sql",
                      {"sql": "SELECT id FROM sqlcheck_ord o JOIN sqlcheck_cus c ON o.customer_id = c.id"}, jkey)
    check("列归属：JOIN 里裸 id 有歧义时拒绝（SQL 层先报 ambiguous）", code in (400, 403), f"{code} {body}")
    code, body = http("POST", "/v2/sql", {"sql": "SELECT c.phone FROM sqlcheck_cus c"}, jkey)
    check("列归属：限定名精确命中", code == 403 and "phone" in str(body), f"{code} {body}")

    # ---- 0.19.0：第三方时间锚（只在服务端启用 -audit-tsa 时才校验）----
    code, av2 = http("GET", "/v2/audit/anchor")
    tsa = (av2.get("tsa") or {}) if isinstance(av2, dict) else {}
    if tsa.get("enabled"):
        check("时间锚：锚定带第三方时间戳", tsa.get("checked", 0) > 0 and tsa.get("missing", 0) == 0, str(tsa))
        check("时间锚：时间戳 genTime 已记录", int(tsa.get("gen_time") or 0) > 0, str(tsa))
        check("时间锚：签名者证书可读", bool(tsa.get("signer")), str(tsa))
        if av2.get("ok"):
            print(f"INFO  时间锚：链校验 chain_ok={tsa.get('chain_ok')}")
    else:
        print("SKIP  时间锚：本实例未启用 -audit-tsa")

    code, _ = http("POST", "/v2/collections", {"name": "sqlcheck_vec", "dim": 4, "metric": "l2"}, pkey)
    check("集合：白名单外创建被拒", code == 403, str(code))
    code, lst = http("GET", "/v2/keys")
    fps = [k["fingerprint"] for k in lst.get("keys", []) if k.get("name") == "httpcheck-policy"]
    if fps:
        code, _ = http("DELETE", "/v2/keys/" + fps[0])
        check("策略：吊销", code == 200, str(code))
    # 这个脚本自己签发过的所有 Key 都收掉：留着会让下一次跑的「密钥数量/名单」断言受污染。
    code, lst = http("GET", "/v2/keys")
    for k in lst.get("keys", []):
        if str(k.get("name", "")).startswith("httpcheck-"):
            http("DELETE", "/v2/keys/" + k["fingerprint"])
finally:
    pass

for t in ["sqlcheck_post", "sqlcheck_acc", "sqlcheck_emp", "sqlcheck_dept", "sqlcheck_rows",
          "sqlcheck_expr", "sqlcheck_expr_ok", "sqlcheck_ord", "sqlcheck_cus"]:
    ok("清理 " + t, "DROP TABLE " + t)
ok("清理", "DROP TABLE sqlcheck_users")
ok("清理 sqlcheck_sec", "DROP TABLE sqlcheck_sec")
ok("清理 sqlcheck_secret", "DROP TABLE sqlcheck_secret")
print(f"\n{passed} 项通过，{failed} 项失败")
raise SystemExit(1 if failed else 0)
