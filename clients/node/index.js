'use strict';
// LIDB Node 客户端的统一入口。两个客户端是两套语义，别混：
//   Lidb —— HTTP/JSON，走 9712，API Key 鉴权，有 TLS，适合网站后端。
//   Conn —— LIDBP/1 原生协议，走 9729，用户名+密码（SCRAM），无 TLS，单连接多路复用，适合内部服务与压测。
//
// 两个 LidbError 不是同一个类（HTTP 侧看 status，原生侧看 code），所以分开导出，
// 不合并成一个名字——合并会让 catch 里的判断在另一个协议上静默失效。

const http = require('./lidb-http');
const proto = require('./lidbproto');

module.exports = {
  Lidb: http.Lidb,
  LidbError: http.LidbError,        // HTTP 侧：有 status / code / retryable / fatal
  Conn: proto.Conn,
  ProtoError: proto.LidbError,      // 原生侧：有 code（6 可重试）/ state / detail
  OP: proto.OP,
  T: proto.T,
};
