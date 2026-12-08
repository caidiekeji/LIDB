#!/usr/bin/env python3
"""在真实实例上量 SQL 通道的吞吐与尾延迟：点查 / 索引查询 / 更新 / 插入 / 热点行。

为什么单独一个脚本：README 和 release note 里的数字必须能被别人复现，
不能只写「很快」。它只用标准库，一个进程内 16 条 keep-alive 连接。

用法：
  LIDB_ADDR=http://127.0.0.1:9712 LIDB_KEY=<admin key> python3 scripts/sqlcheck/sql_latency.py
"""
import http.client
import json
import os
import threading
import time
import urllib.parse

ADDR = os.environ.get("LIDB_ADDR", "http://127.0.0.1:9712").rstrip("/")
KEY = os.environ.get("LIDB_KEY", "")
WORKERS = int(os.environ.get("LIDB_BENCH_WORKERS", "16"))
u = urllib.parse.urlparse(ADDR)
HOST, PORT = u.hostname, u.port or 80


def conn():
    return http.client.HTTPConnection(HOST, PORT, timeout=60)


def call(c, stmt):
    c.request("POST", "/v2/sql", json.dumps({"sql": stmt}),
              {"Content-Type": "application/json", "Authorization": "Bearer " + KEY})
    r = c.getresponse()
    body = r.read()
    if r.status != 200:
        raise RuntimeError(body[:200])
    return json.loads(body)


def prep(stmt):
    c = conn()
    try:
        return call(c, stmt)
    finally:
        c.close()


def bench(name, total, sqlf, expect_rows=None):
    lat, errs, hit = [], [0], [0]
    lock = threading.Lock()
    per = total // WORKERS

    def worker(k):
        c = conn()
        local, lhit = [], 0
        try:
            for i in range(per):
                idx = k * per + i
                t0 = time.time()
                try:
                    res = call(c, sqlf(idx))
                    if res.get("affected") or res.get("rows"):
                        lhit += 1
                except Exception:
                    with lock:
                        errs[0] += 1
                local.append((time.time() - t0) * 1000)
        finally:
            c.close()
        with lock:
            lat.extend(local)
            hit[0] += lhit

    ts = [threading.Thread(target=worker, args=(k,)) for k in range(WORKERS)]
    t0 = time.time()
    for t in ts:
        t.start()
    for t in ts:
        t.join()
    dur = time.time() - t0
    lat.sort()
    print("%-24s %7.0f qps | p50 %6.1fms p95 %7.1fms | 命中 %d/%d 错误 %d"
          % (name, (per * WORKERS) / dur, lat[len(lat) // 2], lat[int(len(lat) * 0.95)],
             hit[0], per * WORKERS, errs[0]))


def main():
    if not KEY:
        raise SystemExit("LIDB_KEY 必需")
    prep("DROP TABLE IF EXISTS latency_item")
    prep("""CREATE TABLE latency_item (id VARCHAR(32) PRIMARY KEY, title VARCHAR(64) NOT NULL,
  price DECIMAL(12,2) NOT NULL, cat VARCHAR(16), stock INT NOT NULL)""")
    rows = ",".join("('i%04d','商品%d',%d.00,'c%d',1000)" % (i, i, 10 + i % 90, i % 5) for i in range(1000))
    prep("INSERT INTO latency_item (id,title,price,cat,stock) VALUES " + rows)

    bench("主键点查", 2000, lambda i: "SELECT id,title,price FROM latency_item WHERE id='i%04d'" % (i % 1000))
    bench("索引等值(200行)", 1000, lambda i: "SELECT COUNT(*) FROM latency_item WHERE cat='c%d'" % (i % 5))
    bench("更新不同行", 1000, lambda i: "UPDATE latency_item SET stock = stock - 1 WHERE id='i%04d' AND stock > 0" % (i % 1000))
    bench("插入新行", 1000, lambda i: "INSERT INTO latency_item (id,title,price,cat,stock) VALUES ('n%05d','新增',9.90,'c1',10)" % i)
    bench("同一行热点扣减", 400, lambda i: "UPDATE latency_item SET stock = stock - 1 WHERE id='i0000' AND stock > 0")
    prep("DROP TABLE IF EXISTS latency_item")


if __name__ == "__main__":
    main()
