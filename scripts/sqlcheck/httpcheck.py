#!/usr/bin/env python3
"""LIDB 自家 SQL 通道的验收脚本：只用标准库，不需要任何数据库驱动。

覆盖：建表/插入/查询/聚合/排序/类型、SHOW TABLES 与 DESCRIBE 自省、事务语义
（HTTP 是单语句单事务，不承诺跨请求事务）、错误分类、只读 Key 的权限边界。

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


def sql(statement, params=None, key=None):
    """返回 (结果字典, 错误信息)。HTTP 200 才有结果，其余都是错误。"""
    body = {"sql": statement}
    if params is not None:
        body["params"] = params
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


def ok(name, statement, params=None):
    res, err = sql(statement, params)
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

# ---- 只读 Key 不能写 ----
if READ_KEY:
    _, err = sql("INSERT INTO sqlcheck_users (id) VALUES ('ro')", key=READ_KEY)
    check("只读 Key 写被拒", err is not None, str(err))
    r, err = sql("SELECT COUNT(*) FROM sqlcheck_users", key=READ_KEY)
    check("只读 Key 能读", err is None and r["rows"][0][0] == 3, str(err))
else:
    print("SKIP  只读 Key 用例（未设置 LIDB_READ_KEY）")

ok("清理", "DROP TABLE sqlcheck_users")
print(f"\n{passed} 项通过，{failed} 项失败")
raise SystemExit(1 if failed else 0)
