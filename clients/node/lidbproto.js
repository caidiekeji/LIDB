'use strict';
// LIDBP/1 的 Node 客户端（零依赖，只用 net）。
//
// 存在的意义不是「多一个客户端」，而是**验证规范真的能独立实现**：
// 如果一个协议只有作者自己的 Go 代码能解析，那它不是协议，是私有格式。
// 这个文件完全按 docs/PROTOCOL.md 写，没有参考 internal/lidbproto 的实现细节。

const net = require('net');
const crypto = require('crypto');

const WIRE = 0x01;      // 帧信封格式（帧头首字节魔数），帧形状没变过
const VERSION = 0x02;   // 协议语义版本（HELLO 里协商）：v2 = SCRAM 认证
const FLAG_COMPRESSED = 0x01;
const FLAG_CHECKSUM = 0x02;
const FLAG_MORE = 0x04;

const OP = {
  HELLO: 0x01, AUTH: 0x02, AUTH_PROOF: 0x03,
  QUERY: 0x10, PREPARE: 0x11, EXECUTE: 0x12, BATCH: 0x13,
  FETCH: 0x14, CLOSE_CURSOR: 0x15, PING: 0x16, CANCEL: 0x17, DEALLOCATE: 0x18,
  ERROR: 0x80, READY: 0x81, AUTH_OK: 0x82, AUTH_CHALLENGE: 0x83,
  ROWS_HEADER: 0x90, ROW_BATCH: 0x91, DONE: 0x92, PREPARED: 0x93, PONG: 0x94,
};

const T = { NULL: 0, INT: 1, FLOAT: 2, TEXT: 3, BOOL: 4, DECIMAL: 5, JSON: 6, BYTES: 7 };

class LidbError extends Error {
  constructor(code, state, message, detail) {
    super(message);
    this.name = 'LidbError';
    this.code = code;
    this.state = state;
    this.detail = detail;
  }
  get retryable() { return this.code === 6; }
}

// ---------- 编码 ----------
class Enc {
  constructor() { this.bufs = []; }
  u8(v) { const b = Buffer.allocUnsafe(1); b.writeUInt8(v & 0xff); this.bufs.push(b); return this; }
  u16(v) { const b = Buffer.allocUnsafe(2); b.writeUInt16LE(v & 0xffff); this.bufs.push(b); return this; }
  u32(v) { const b = Buffer.allocUnsafe(4); b.writeUInt32LE(v >>> 0); this.bufs.push(b); return this; }
  i64(v) {
    const b = Buffer.allocUnsafe(8);
    b.writeBigInt64LE(BigInt(v));
    this.bufs.push(b); return this;
  }
  f64(v) { const b = Buffer.allocUnsafe(8); b.writeDoubleLE(v); this.bufs.push(b); return this; }
  varint(v) {
    let n = BigInt(v);
    const out = [];
    do {
      let byte = Number(n & 0x7fn);
      n >>= 7n;
      if (n > 0n) byte |= 0x80;
      out.push(byte);
    } while (n > 0n);
    this.bufs.push(Buffer.from(out));
    return this;
  }
  str(s) { const b = Buffer.from(String(s), 'utf8'); this.varint(b.length); this.bufs.push(b); return this; }
  body() { return Buffer.concat(this.bufs); }
}

class Dec {
  constructor(buf) { this.b = buf; this.i = 0; }
  need(n) { if (this.i + n > this.b.length) throw new Error('lidbp: 帧体被截断'); }
  u8() { this.need(1); return this.b.readUInt8(this.i++); }
  u16() { this.need(2); const v = this.b.readUInt16LE(this.i); this.i += 2; return v; }
  u32() { this.need(4); const v = this.b.readUInt32LE(this.i); this.i += 4; return v; }
  i64() { this.need(8); const v = this.b.readBigInt64LE(this.i); this.i += 8; return v; }
  f64() { this.need(8); const v = this.b.readDoubleLE(this.i); this.i += 8; return v; }
  varint() {
    let shift = 0n, out = 0n;
    for (;;) {
      this.need(1);
      const byte = this.b.readUInt8(this.i++);
      out |= BigInt(byte & 0x7f) << shift;
      if ((byte & 0x80) === 0) return out;
      shift += 7n;
    }
  }
  blob() { const n = Number(this.varint()); this.need(n); const p = this.b.subarray(this.i, this.i + n); this.i += n; return p; }
  str() { return this.blob().toString('utf8'); }
}

// ---------- 帧 ----------
function frame(op, stream, body, flags) {
  const h = Buffer.allocUnsafe(10);
  h.writeUInt8(WIRE, 0);
  h.writeUInt8((flags || 0) & 0xff, 1);
  h.writeUInt16LE(stream, 2);
  h.writeUInt8(op, 4);
  h.writeUInt8(0, 5);
  h.writeUInt32LE(body.length, 6);
  return Buffer.concat([h, body]);
}

class Conn {
  constructor(sock) {
    this.sock = sock;
    this.pending = new Map();
    this.buf = Buffer.alloc(0);
    this.free = [];
    this.serverVersion = '';
    this.capabilities = 0;
    this.maxInflight = 0;
    this.scope = '';
    this.intsAsNumbers = false;
    this.closed = false;
    sock.on('data', (d) => this._onData(d));
    sock.on('close', () => { this.closed = true; this._failAll(new Error('lidbp: 连接已关闭')); });
    sock.on('error', (e) => this._failAll(e));
  }

  static dial(opts) {
    return new Promise((resolve, reject) => {
      const sock = net.connect({ host: opts.host || '127.0.0.1', port: opts.port || 9719 });
      sock.setNoDelay(true);
      sock.once('error', reject);
      sock.once('connect', async () => {
        sock.removeListener('error', reject);
        const c = new Conn(sock);
        try {
          await c._handshake(opts);
          // INT 默认走 BigInt（i64 全精度）。但 BigInt 不能直接 JSON.stringify，
          // Web 后端拿到 SELECT COUNT(*) 后一序列化就 TypeError——那不该由每个使用者
          // 自己撞一次。给一个显式开关：安全范围内的整数转 Number，超范围仍留 BigInt。
          c.intsAsNumbers = !!opts.intsAsNumbers;
          resolve(c);
        } catch (e) {
          sock.destroy();
          reject(e);
        }
      });
    });
  }

  async _handshake(opts) {
    const e = new Enc();
    e.u16(VERSION).str(opts.clientName || 'lidbjs').u32(0); // 不声明压缩：这个客户端没实现 LZ
    this.sock.write(frame(OP.HELLO, 1, e.body()));
    const ready = await this._await(1);
    if (ready.op === OP.ERROR) throw ready.err;
    const d = new Dec(ready.body);
    const ver = d.u16();
    this.serverVersion = d.str();
    this.capabilities = d.u32();
    this.maxFrame = d.u32();
    this.maxInflight = d.u16();
    this.maxBatch = d.u32();
    if (ver !== VERSION) throw new Error(`lidbp: 服务端协议版本 ${ver}，客户端说 ${VERSION}`);

    for (let i = 1; i <= this.maxInflight; i++) this.free.push(i);

    // SCRAM：口令不上线。与服务端共享的是推导出来的密钥，不是密码本身。
    const user = opts.user || '';
    const db = opts.database || '';
    const clientNonce = crypto.randomBytes(32).toString('hex');
    const a = new Enc();
    a.str(user).str(db).str(clientNonce);
    this.sock.write(frame(OP.AUTH, 2, a.body()));
    const ch = await this._await(2);
    if (ch.op === OP.ERROR) throw ch.err;
    if (ch.op !== OP.AUTH_CHALLENGE) throw new Error(`lidbp: 期望 AUTH_CHALLENGE，收到 0x${ch.op.toString(16)}`);
    const cd = new Dec(ch.body);
    const salt = cd.str();
    const iter = cd.u32();
    const serverNonce = cd.str();
    if (!salt || !iter || iter > 10000000) throw new Error('lidbp: 服务端的 SCRAM 挑战不可用');

    // 引擎里存的就是 PBKDF2-HMAC-SHA256 的输出，所以这里算的 salted 与服务端存的同一个值。
    const salted = crypto.pbkdf2Sync(String(opts.password || ''), salt, iter, 32, 'sha256');
    const clientKey = crypto.createHmac('sha256', salted).update('Client Key').digest();
    const storedKey = crypto.createHash('sha256').update(clientKey).digest();
    const authMsg = Buffer.from(
      `LIDBP/2\x00${user}\x00${db}\x00${clientNonce}\x00${serverNonce}\x00${salt}\x00${iter}`, 'utf8');
    const clientSig = crypto.createHmac('sha256', storedKey).update(authMsg).digest();
    const proof = Buffer.alloc(32);
    for (let i = 0; i < 32; i++) proof[i] = clientKey[i] ^ clientSig[i];
    const serverKey = crypto.createHmac('sha256', salted).update('Server Key').digest();
    const wantSig = crypto.createHmac('sha256', serverKey).update(authMsg).digest('hex');

    const p = new Enc();
    p.str(proof.toString('hex')); // 线上一律十六进制，避免二进制塞进变长字符串字段
    this.sock.write(frame(OP.AUTH_PROOF, 3, p.body()));
    const ok = await this._await(3);
    if (ok.op === OP.ERROR) throw ok.err;
    if (ok.op !== OP.AUTH_OK) throw new Error(`lidbp: 期望 AUTH_OK，收到 0x${ok.op.toString(16)}`);
    const ad = new Dec(ok.body);
    ad.str();
    this.scope = ad.str();
    this.database = ad.str();
    const sig = ad.str();
    if (sig !== wantSig) throw new Error('lidbp: 服务端的 ServerSignature 不符，可能是冒充者');
  }

  _await(stream) {
    return new Promise((res, rej) => this.pending.set(stream, { res, rej, acc: null }));
  }

  _onData(chunk) {
    this.buf = this.buf.length ? Buffer.concat([this.buf, chunk]) : chunk;
    for (;;) {
      if (this.buf.length < 10) return;
      if (this.buf.readUInt8(0) !== WIRE) { this.sock.destroy(); return; }
      const flags = this.buf.readUInt8(1);
      const stream = this.buf.readUInt16LE(2);
      const op = this.buf.readUInt8(4);
      const len = this.buf.readUInt32LE(6);
      let total = 10 + len;
      if (flags & FLAG_CHECKSUM) total += 4;
      if (this.buf.length < total) return;
      const body = this.buf.subarray(10, 10 + len);
      this.buf = this.buf.subarray(total);
      this._onFrame({ op, stream, flags, body });
    }
  }

  _onFrame(f) {
    const p = this.pending.get(f.stream);
    if (!p) return; // 已放弃的请求，丢弃迟到的帧
    switch (f.op) {
      case OP.ROWS_HEADER: {
        const d = new Dec(f.body);
        const cursor = d.u32();
        const n = Number(d.varint());
        const cols = [];
        for (let i = 0; i < n; i++) cols.push({ name: d.str(), type: d.u8(), scale: d.u8() });
        const total = d.varint();
        p.acc = { cursor, cols, total, rows: [] };
        return;
      }
      case OP.ROW_BATCH: {
        if (!p.acc) p.acc = { cursor: 0, cols: [], total: 0n, rows: [] };
        p.acc.rows.push(...decodeBatch(f.body, p.acc.cols, this.intsAsNumbers));
        return;
      }
      case OP.DONE: {
        const d = new Dec(f.body);
        const tag = d.str();
        const raw = d.i64();
        const affected = this.intsAsNumbers ? toSafeNumber(raw) : raw;
        const more = d.u8() !== 0;
        const tx = d.u8();
        this._release(f.stream);
        p.res({ op: f.op, tag, affected, more, tx, ...(p.acc || { rows: [], cols: [], cursor: 0 }) });
        return;
      }
      case OP.ERROR: {
        const d = new Dec(f.body);
        const code = d.u32();
        const state = d.str();
        const message = d.str();
        const detail = d.str();
        const tx = d.u8();
        this._release(f.stream);
        p.res({ op: f.op, err: new LidbError(code, state, message, detail) });
        return;
      }
      default: {
        this._release(f.stream);
        p.res({ op: f.op, body: f.body });
      }
    }
  }

  _release(stream) {
    if (this.pending.delete(stream)) this.free.push(stream);
  }

  _failAll(err) {
    for (const [, p] of this.pending) p.res({ op: OP.ERROR, err });
    this.pending.clear();
    this.free = [];
  }

  async _send(op, enc, opts = {}) {
    if (this.closed) throw new Error('lidbp: 连接已关闭');
    if (this.free.length === 0) throw new Error('lidbp: 并发请求已满（max_inflight）');
    const stream = this.free.pop();
    const p = this._await(stream);
    this.sock.write(frame(op, stream, enc ? enc.body() : Buffer.alloc(0)));
    return { stream, p };
  }

  async query(sql, params = []) {
    const e = new Enc();
    e.u8(0).str(sql);
    writeParams(e, params);
    e.u32(0).u32(0);
    const { p } = await this._send(OP.QUERY, e);
    const r = await p;
    if (r.err) throw r.err;
    return { columns: (r.cols || []).map((c) => c.name), rows: r.rows || [], tag: r.tag, affected: Number(r.affected) };
  }

  async queryPage(sql, params = [], pageSize = 100) {
    const e = new Enc();
    e.u8(1).str(sql);
    writeParams(e, params);
    e.u32(pageSize).u32(0);
    const { p } = await this._send(OP.QUERY, e);
    const r = await p;
    if (r.err) throw r.err;
    return {
      columns: (r.cols || []).map((c) => c.name),
      rows: r.rows || [],
      cursor: r.cursor,
      more: r.more,
      fetch: async (n) => {
        const f = new Enc();
        f.u32(r.cursor).u32(n);
        const { p: fp } = await this._send(OP.FETCH, f);
        const fr = await fp;
        if (fr.err) throw fr.err;
        return { rows: fr.rows || [], more: fr.more };
      },
    };
  }

  async exec(sql, params = []) {
    const r = await this.query(sql, params);
    return { tag: r.tag, affected: r.affected };
  }

  // 一次往返、原子提交：任何一行失败，整批回滚。
  async batch(sql, rowsSets) {
    const e = new Enc();
    e.u32(0).str(sql).u8(0);
    e.varint(rowsSets.length);
    for (const set of rowsSets) {
      e.varint(set.length);
      writeParams(e, set, true);
    }
    const { p } = await this._send(OP.BATCH, e);
    const r = await p;
    if (r.err) throw r.err;
    return Number(r.affected);
  }

  async ping() {
    const { p } = await this._send(OP.PING, null);
    const r = await p;
    if (r.err) throw r.err;
    return true; // PONG 体是 u64 服务端毫秒时间戳，这里不解析（客户端时钟与服务端无意义对齐）
  }

  close() {
    this.closed = true;
    this.sock.destroy();
  }
}

function writeParams(e, params, skipCount) {
  if (!skipCount) e.varint(params.length);
  for (const v of params) {
    if (v === null || v === undefined) { e.u8(T.NULL); continue; }
    if (typeof v === 'boolean') { e.u8(T.BOOL).u8(v ? 1 : 0); continue; }
    if (typeof v === 'bigint') { e.u8(T.INT).i64(v); continue; }
    if (typeof v === 'number') {
      if (Number.isInteger(v) && Math.abs(v) < Number.MAX_SAFE_INTEGER) e.u8(T.INT).i64(v);
      else e.u8(T.FLOAT).f64(v);
      continue;
    }
    if (typeof v === 'object' && !Buffer.isBuffer(v)) { e.u8(T.JSON).str(JSON.stringify(v)); continue; }
    e.u8(T.TEXT).str(v);
  }
}

// 安全范围内的整数转 Number，超出 2^53 保留 BigInt（不静默丢精度）。
function toSafeNumber(v) {
  return v <= Number.MAX_SAFE_INTEGER && v >= Number.MIN_SAFE_INTEGER ? Number(v) : v;
}

function decodeBatch(body, cols, intsAsNumbers) {
  const d = new Dec(body);
  const n = Number(d.varint());
  const rows = new Array(n);
  for (let i = 0; i < n; i++) rows[i] = new Array(cols.length).fill(null);
  const bitmapBytes = Math.ceil(n / 8);
  for (let ci = 0; ci < cols.length; ci++) {
    d.need(bitmapBytes);
    const bitmap = d.b.subarray(d.i, d.i + bitmapBytes);
    d.i += bitmapBytes;
    const t = cols[ci].type;
    for (let r = 0; r < n; r++) {
      if ((bitmap[r >> 3] & (1 << (r & 7))) === 0) continue;
      switch (t) {
        case T.INT: {
          const v = d.i64();
          rows[r][ci] = intsAsNumbers ? toSafeNumber(v) : v;
          break;
        }
        case T.DECIMAL: rows[r][ci] = Number(d.i64()) / 1e6; break;
        case T.FLOAT: rows[r][ci] = d.f64(); break;
        case T.BOOL: rows[r][ci] = d.u8() !== 0; break;
        case T.JSON: rows[r][ci] = JSON.parse(d.str()); break;
        default: rows[r][ci] = d.str();
      }
    }
  }
  return rows;
}

module.exports = { Conn, LidbError, OP, T };