'use strict';
// LIDBP/1 Node 客户端冒烟脚本：建表 → 参数化写 → 原子批处理 → 查询 → 游标分页 → 取消。
// 用法：node clients/node/demo.js [host] [port] [user] [password]

const { Conn } = require('./lidbproto');

async function main() {
  const [, , host = '127.0.0.1', port = '9729', user = 'admin', password = 'devpass123'] = process.argv;
  const c = await Conn.dial({ host, port: Number(port), user, password, clientName: 'lidbjs-demo' });
  console.log('已连接:', c.serverVersion, '| scope =', c.scope, '| max_inflight =', c.maxInflight);

  await c.exec('DROP TABLE IF EXISTS demo');
  await c.exec('CREATE TABLE demo (id TEXT PRIMARY KEY, name TEXT, v INT)');

  const rows = [];
  for (let i = 0; i < 300; i++) rows.push([`d${String(i).padStart(3, '0')}`, `名字${i}`, i]);
  const affected = await c.batch('INSERT INTO demo (id, name, v) VALUES ($1,$2,$3)', rows);
  console.log('批量写入:', affected, '行（一次往返、一次原子提交）');

  const one = await c.query('SELECT id, name, v FROM demo WHERE id = $1', ['d123']);
  console.log('参数化查询:', one.rows[0]);

  const page = await c.queryPage('SELECT id, v FROM demo', [], 100);
  let total = page.rows.length;
  console.log('首页:', page.rows.length, '行, cursor =', page.cursor, 'more =', page.more);
  while (page.more) {
    const f = await page.fetch(100);
    total += f.rows.length;
    console.log('  翻页 +', f.rows.length, 'more =', f.more);
    page.more = f.more;
  }
  console.log('游标合计:', total, '行');

  // 并发：50 个查询同时压在同一条连接上（响应会乱序回来）
  const t0 = Date.now();
  await Promise.all(Array.from({ length: 50 }, (_, i) =>
    c.query('SELECT v FROM demo WHERE id = $1', [`d${String(i * 6 % 300).padStart(3, '0')}`])
  ));
  console.log('并发 50 条查询耗时:', Date.now() - t0, 'ms');

  // 原子性：第 3 行撞主键 → 整批回滚
  try {
    await c.batch('INSERT INTO demo (id, name, v) VALUES ($1,$2,$3)', [
      ['n1', 'a', 1], ['n2', 'b', 2], ['d000', 'dup', 3],
    ]);
    console.log('批量写入未按预期失败');
  } catch (e) {
    console.log('批量回滚:', e.state, '|', e.message, '|', e.detail);
  }
  const cnt = await c.query('SELECT COUNT(*) FROM demo');
  console.log('回滚后总行数:', cnt.rows[0][0], '(应仍为 300)');

  c.close();
}

main().catch((e) => { console.error('失败:', e); process.exit(1); });