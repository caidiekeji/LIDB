/**
 * Cloudflare Worker 边缘适配器（无状态薄代理）。
 *
 * 约束（见 Cloudflare Workers 限制）：Worker 内不做检索/事务/本地存储，
 * 仅把 /v1/* 请求转发到 Edge-DB 服务端；重计算留在服务端。
 *
 * wrangler 配置示例：
 *   [vars]
 *   UPSTREAM = "https://edge-db.example.com"
 *   API_KEY  = "<server-side-key>"   # 也可改为请求头透传，不落配置
 */
export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    const upstream = env.UPSTREAM.replace(/\/$/, '');
    const target = upstream + url.pathname + url.search;

    const headers = new Headers(request.headers);
    if (env.API_KEY) headers.set('X-API-Key', env.API_KEY);

    const res = await fetch(target, {
      method: request.method,
      headers,
      body: ['GET', 'HEAD'].includes(request.method) ? undefined : request.body,
    });

    const out = new Response(res.body, res);
    out.headers.set('Access-Control-Allow-Origin', '*');
    return out;
  },
};
