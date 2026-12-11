'use strict';
// LIDB 的 HTTP 客户端（零依赖，Node 18+ 自带 fetch）。
//
// 为什么用它而不是原生协议：HTTP 侧有 TLS、有标准的 Bearer 认证、能穿任何网关；
// 原生协议（clients/node/lidbproto.js）更快但没有 TLS，只适合本机/可信内网。
//
// 用法：
//   const { Lidb } = require('./lidb-http');
//   const db = new Lidb({ base: 'https://db.internal:9712', key: process.env.LIDB_KEY });
//   const { rows, columns } = await db.query('SELECT id FROM orders WHERE id = $1', ['o1']);
//   await db.tx(async (t) => { await t.exec('INSERT ...', [...]); }, { session: 'order-42' });

class LidbError extends Error {
  constructor(status, code, message, body) {
    super(message || `LIDB ${status}`);
    this.name = 'LidbError';
    this.status = status;
    this.code = code;
    this.body = body;
  }
  // 这些是「重试可能成功」的：限流、网关错误、服务端 5xx。
  get retryable() {
    return this.status === 429 || this.status === 502 || this.status === 503 || this.status === 504 || this.status >= 500;
  }
  // 这些是「调用方写错了/没权限」，重试没用。
  get fatal() {
    return this.status === 400 || this.status === 401 || this.status === 403 || this.status === 409 || this.status === 413;
  }
}

class Lidb {
  constructor({ base, key, token, timeoutMs = 30000, retries = 2, session } = {}) {
    if (!base) throw new Error('Lidb: base is required');
    this.base = base.replace(/\/+$/, '');
    this.key = key || token || '';
    this.timeoutMs = timeoutMs;
    this.retries = retries;
    this.session = session; // 默认会话名（事务跨请求时用）
  }

  // 用用户名密码换一把会话 token（默认 12 小时），之后照常当 key 用。
  static async login(base, username, password, opts = {}) {
    const db = new Lidb({ base, ...opts });
    const r = await db._request('POST', '/v2/auth/login', { username, password });
    return new Lidb({ base, key: r.key, ...opts });
  }

  withSession(session) {
    return new Lidb({ base: this.base, key: this.key, timeoutMs: this.timeoutMs, retries: this.retries, session });
  }

  async _request(method, path, body, { extraHeaders = {}, noRetry = false, danger } = {}) {
    let attempt = 0;
    for (;;) {
      const ac = new AbortController();
      const timer = setTimeout(() => ac.abort(), this.timeoutMs);
      let resp;
      try {
        resp = await fetch(this.base + path, {
          method,
          headers: {
            Authorization: `Bearer ${this.key}`,
            ...(body === undefined ? {} : { 'Content-Type': 'application/json' }),
            // 危险语句（DROP TABLE / TRUNCATE / ALTER DROP COLUMN）要显式带上表名才放行，
            // 服务端 -guard 默认开；不传就是 403 guard_blocked。
            // 注意：`DELETE FROM t` 不带 WHERE 是 SQL 层直接拒绝，带这个头也不放行。
            ...(danger ? { 'X-LIDB-Danger': danger } : {}),
            ...extraHeaders,
          },
          body: body === undefined ? undefined : JSON.stringify(body),
          signal: ac.signal,
        });
      } finally {
        clearTimeout(timer);
      }
      const text = await resp.text();
      let parsed;
      try { parsed = text ? JSON.parse(text) : {}; } catch { parsed = { raw: text }; }

      if (resp.ok) return parsed;

      const err = new LidbError(resp.status, parsed?.error?.code || '', parsed?.error?.message || parsed?.error || text, parsed);
      // 只重试「幂等且可重试」的：GET、SQL 查询、限流。写语句不自动重试——重放一次就是两条订单。
      const idempotent = method === 'GET' || (body && typeof body.sql === 'string' && /^\s*(select|with\s+\w+\s+as\s*\()/i.test(body.sql));
      if (!noRetry && err.retryable && idempotent && attempt < this.retries) {
        const wait = Number(resp.headers.get('Retry-After') || 0) * 1000 || 200 * (attempt + 1);
        await new Promise((r) => setTimeout(r, wait));
        attempt++;
        continue;
      }
      throw err;
    }
  }

  // query 只跑查询；写语句请用 exec（语义上区分，避免把写当查询重试）。
  async query(sql, params = [], opts = {}) {
    return this._request('POST', '/v2/sql', { sql, params, session: opts.session || this.session });
  }

  // danger：危险语句（DROP TABLE / TRUNCATE / 无 WHERE 的 DELETE）需要显式给出表名
  // 才放行，例如 exec('DROP TABLE t', [], { danger: 't' })。
  async exec(sql, params = [], opts = {}) {
    const r = await this._request('POST', '/v2/sql', { sql, params, session: opts.session || this.session }, { noRetry: true, danger: opts.danger });
    return { tag: r.tag, affected: r.affected };
  }

  // batch：一次往返把多组参数写进去（服务端单批原子，全成或全败）。
  // 注意这是 SQL 的多行 VALUES 拼接，不是协议级 batch；行数大时把 values 分块。
  async insertBatch(sql, rowsSets, { chunk = 500 } = {}) {
    let affected = 0;
    for (let i = 0; i < rowsSets.length; i += chunk) {
      const part = rowsSets.slice(i, i + chunk);
      const placeholders = part
        .map((_, ri) => '(' + part[ri].map((_, ci) => `$${ri * part[ri].length + ci + 1}`).join(',') + ')')
        .join(',');
      const params = part.flat();
      const r = await this.exec(`${sql} VALUES ${placeholders}`, params);
      affected += r.affected || 0;
    }
    return affected;
  }

  // tx：给一个会话名，把 BEGIN/COMMIT/ROLLBACK 包起来。
  // 会话名必须唯一（例如 `order-${orderId}`），否则两个请求会共享同一个事务。
  async tx(fn, { session } = {}) {
    const sid = session || `tx-${Math.random().toString(36).slice(2)}`;
    const t = this.withSession(sid);
    await t.exec('BEGIN');
    try {
      const out = await fn(t);
      await t.exec('COMMIT');
      return out;
    } catch (e) {
      try { await t.exec('ROLLBACK'); } catch { /* 连接已断时忽略 */ }
      throw e;
    }
  }

  // 键值面：不走 SQL，适合直接按 id 存取文档。
  async put(table, id, doc) { return this._request('PUT', `/v2/tables/${table}/records/${encodeURIComponent(id)}`, doc, { noRetry: true }); }
  async get(table, id) { return this._request('GET', `/v2/tables/${table}/records/${encodeURIComponent(id)}`); }
  async del(table, id) { return this._request('DELETE', `/v2/tables/${table}/records/${encodeURIComponent(id)}`, undefined, { noRetry: true }); }
  async list(table, { limit = 100, after = '', order = '' } = {}) {
    const q = new URLSearchParams({ limit: String(limit) });
    if (after) q.set('after', after);
    if (order) q.set('order', order);
    return this._request('GET', `/v2/tables/${table}/records?${q}`);
  }

  async health() { return this._request('GET', '/v2/health'); }
}

module.exports = { Lidb, LidbError };
