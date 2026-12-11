# LIDB Node 客户端

零依赖，只用 Node 内置模块（`fetch` / `net` / `crypto`），要求 Node 18+。两个入口，按场景选：

| | `Lidb`（HTTP/JSON） | `Conn`（LIDBP/1 原生协议） |
|---|---|---|
| 端口 | 9712（HTTPS，自签证书常见） | 9729（裸 TCP，无 TLS） |
| 鉴权 | API Key，`Authorization: Bearer` | 用户名 + 密码（SCRAM，口令不上线） |
| 权限 | 可限表、只读/读写、可过期、可吊销，可加行/列策略 | 账号本身的作用域（read/write/admin），整库 |
| 适合 | 网站后端、Serverless、内网 API | 内部服务、批处理、压测 |

## 安装

三选一：

```bash
# 1) 直接装这个目录（本地路径 / tarball 都行）
npm install /path/to/LIDB/clients/node

# 2) 只用 HTTP 客户端：把 lidb-http.js 拷进项目，require 相对路径即可

# 3) 未来的 npm 包名（发布后）
npm install lidb-client
```

> 项目 `package.json` 里有 `"type": "module"` 时，拷单个 `.js` 文件会被当成 ESM，`require` 报
> `require is not defined in ES module scope`。改名 `.cjs`，或用 `npm install` 的方式（本包自带
> `"type": "commonjs"`，不受宿主影响）。

## HTTP（推荐给网站）

```js
const { Lidb, LidbError } = require('lidb-client');   // 或 require('./lidb-http')

const db = new Lidb({
  base: process.env.LIDB_BASE,     // https://127.0.0.1:9712
  key: process.env.LIDB_KEY,       // 用 lidbctl key add 签发的业务 Key，别用 admin
  timeoutMs: 5000,
  retries: 2,
});

// 读
const { columns, rows } = await db.query(
  'SELECT id, amount FROM shop_orders WHERE id = $1', ['o1']);
// rows 是「数组的数组」，按 columns 顺序对齐（不是对象数组，和 pg/mysql2 不一样）
const orders = rows.map((r) => Object.fromEntries(columns.map((c, i) => [c, r[i]])));

// 写（不自动重试：重放一次就是两条订单）
await db.exec('INSERT INTO shop_orders (id, amount) VALUES ($1,$2)', ['o1', 100]);

// 事务：session 名必须唯一，否则两个请求共享同一个事务
await db.tx(async (t) => {
  await t.exec('INSERT INTO shop_orders (id, amount) VALUES ($1,$2)', ['o2', 60]);
  return t.query('SELECT COUNT(*) AS c FROM shop_orders');   // 事务内能读到自己没提交的写
}, { session: 'order-o2' });

// 批量（拼多行 VALUES，单批原子）
await db.insertBatch('INSERT INTO shop_orders (id, amount)', [['b1', 1], ['b2', 2]]);

// 键值面（不走 SQL）
await db.put('kv', 'k1', { v: 1 });
await db.get('kv', 'k1');
await db.list('kv', { limit: 100 });

// 危险语句（DROP TABLE / TRUNCATE / ALTER DROP COLUMN）要显式给表名，否则 403 guard_blocked
await db.exec('DROP TABLE shop_orders', [], { danger: 'shop_orders' });
```

自签证书（服务端默认用自签）：

```bash
NODE_EXTRA_CA_CERTS=/etc/lidb/tls.crt node app.js
```

## 原生协议（高吞吐）

```js
const { Conn } = require('lidb-client');

const c = await Conn.dial({
  host: '127.0.0.1', port: 9729,
  user: 'admin', password: process.env.LIDB_PASSWORD,
  clientName: 'my-service',
  intsAsNumbers: true,   // 见下：不加这个，INT 是 BigInt
});

const { rows } = await c.query('SELECT COUNT(*) AS c FROM t');
await c.exec('INSERT INTO t (id) VALUES ($1)', ['x']);
c.close();
```

`intsAsNumbers` 说明：LIDBP 的 INT 是 i64 全精度，默认解码成 **BigInt**，而 BigInt 不能直接
`JSON.stringify`（会 `TypeError: Do not know how to serialize a BigInt`）。传 `intsAsNumbers: true`
后，2^53 以内的整数转 `Number`，超出范围仍保留 `BigInt`（不静默丢精度）。不想开这个开关也行，
在出口自己转：`JSON.stringify(v, (k, x) => typeof x === 'bigint' ? Number(x) : x)`。

单连接上限 `c.maxInflight`（默认 64）条并发，响应乱序回来，直接 `Promise.all` 即可，不要每请求 dial。

## 示例

`demo.js` 是原生命令行演示：

```bash
node clients/node/demo.js 127.0.0.1 9729 admin '你的密码'
```

## 注意

- 建表必须声明主键（`id TEXT PRIMARY KEY`），否则报 `primary key "id" is not a declared column`。
- `scope` 只接受 `read`/`write`/`admin`。
- 9729 无 TLS，只在内网开；对外只开 9712。
- `DELETE FROM t`（不带 `WHERE`）是 SQL 层的拒绝（`DELETE without WHERE is refused`），带 `danger`
  也不放行；要清空整表用 `DROP TABLE t`（带 `danger`）再重建，或用 `DELETE ... WHERE <主键>`。
- 超过 2^53 的整数在 JS 里**字面量**就已经失真，要写 `9007199254740993n`（BigInt）或走字符串，
  客户端按 BigInt 编码成 INT；读出时按 `intsAsNumbers` 决定 Number 还是 BigInt。
