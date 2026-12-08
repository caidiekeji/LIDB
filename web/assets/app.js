/* LIDB 管理台：原生 JS，单文件路由 + /v2 接口客户端。
   契约：所有写操作都需要 Bearer API Key；Key 只存在浏览器 localStorage。 */
(function () {
  'use strict';

  var TOKEN_KEY = 'lidb_token';
  var USER_KEY = 'lidb_user';
  var state = {
    token: localStorage.getItem(TOKEN_KEY) || '',
    user: localStorage.getItem(USER_KEY) || ''
  };
  var content = document.getElementById('content');

  // ---- 基础工具 ----

  function esc(v) {
    return String(v == null ? '' : v)
      .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
  }

  function pretty(v) {
    try { return JSON.stringify(v, null, 2); } catch (e) { return String(v); }
  }

  async function api(path, options) {
    var headers = { 'Accept': 'application/json' };
    if (state.token) headers['Authorization'] = 'Bearer ' + state.token;
    var opts = Object.assign({}, options || {});
    if (opts.body && typeof opts.body !== 'string') {
      opts.body = JSON.stringify(opts.body);
      headers['Content-Type'] = 'application/json';
    }
    opts.headers = headers;
    var res = await fetch(path, opts);
    var text = await res.text();
    var data = text ? safeParse(text) : null;
    if (!res.ok) {
      var msg = data && data.error ? data.error.code + ': ' + data.error.message : 'HTTP ' + res.status;
      throw new Error(msg);
    }
    return data === null ? text : data;
  }

  function safeParse(text) {
    try { return JSON.parse(text); } catch (e) { return text; }
  }

  function notice(msg, kind) {
    var el = document.getElementById('notice');
    if (!el) return;
    el.className = 'notice' + (kind ? ' ' + kind : '');
    el.textContent = msg || '';
    el.hidden = !msg;
  }

  function page(title, sub, body) {
    content.innerHTML =
      '<h1 class="page-title">' + esc(title) + '</h1>' +
      '<p class="page-sub">' + esc(sub) + '</p>' +
      '<div class="notice" id="notice" hidden></div>' + body;
  }

  function row(label, value, mono) {
    return '<div class="kv-row"><span class="kv-key">' + esc(label) + '</span>' +
      '<span class="kv-val' + (mono ? ' mono' : '') + '">' + esc(value) + '</span></div>';
  }

  function table(headers, rows) {
    if (!rows.length) return '<p class="muted">暂无数据。</p>';
    return '<table><thead><tr>' + headers.map(function (h) { return '<th>' + esc(h) + '</th>'; }).join('') +
      '</tr></thead><tbody>' + rows.join('') + '</tbody></table>';
  }

  // ---- 视图 ----

  var views = {};

  views.overview = async function () {
    page('概览', '引擎状态、块缓存与请求计数，数据来自 GET /v2/stats。',
      '<div id="ov-body"><p class="muted">读取中…</p></div>');
    var st, health;
    try {
      health = await api('/v2/health');
      st = await api('/v2/stats');
    } catch (e) {
      notice(e.message, 'error');
      document.getElementById('ov-body').innerHTML = '<p class="muted">需要有效的 API Key 才能读取统计。</p>';
      return;
    }
    var e = st.engine || {};
    var req = st.requests || {};
    var cache = e.cache || {};
    var levels = (e.level_files || []).map(function (n, i) { return 'L' + i + '=' + n; }).join(' · ');
    var body =
      '<section class="section"><div class="section-head"><h2>引擎</h2></div>' +
      row('健康状态', health ? health.status : '-') +
      row('最后写入 ts', e.last_ts) +
      row('内存表字节', e.mem_bytes) +
      row('SST 文件', e.sst_files) +
      row('各层文件', levels || '-') +
      row('压实次数', e.compactions) +
      row('压实耗时(ms)', e.compact_ms) +
      '</section>' +
      '<section class="section"><div class="section-head"><h2>块缓存</h2></div>' +
      row('命中', cache.hits) +
      row('未命中', cache.misses) +
      row('占用字节', cache.bytes) +
      '</section>' +
      '<section class="section"><div class="section-head"><h2>接口</h2></div>' +
      row('请求总数', req.total) +
      row('读请求', req.reads) +
      row('写请求', req.writes) +
      row('错误数', req.errors) +
      row('API Key 数', st.keys) +
      '</section>' +
      (st.shards ? '<section class="section"><div class="section-head"><h2>分片</h2>' +
        '<p class="muted">各分片文件数/向量数差异过大说明路由不均。</p></div>' +
        table(['目录', 'ts', 'SST', '内存字节', '向量数', '压实'], st.shards.map(function (s) {
          return '<tr><td class="mono">' + esc(s.dir) + '</td><td>' + esc(s.last_ts) + '</td><td>' +
            esc(s.sst_files) + '</td><td>' + esc(s.mem_bytes) + '</td><td>' + esc(s.vectors) +
            '</td><td>' + esc(s.compactions) + '</td></tr>';
        })) + '</section>' : '') +
      '<section class="section"><div class="section-head"><h2>向量集合</h2></div>' +
      table(['集合', '维度', '度量', '向量数'], (st.collections || []).map(function (c) {
        return '<tr><td>' + esc(c.name) + '</td><td>' + esc(c.dim) + '</td><td>' + esc(c.metric) +
          '</td><td>' + esc(c.count) + '</td></tr>';
      })) + '</section>';
    document.getElementById('ov-body').innerHTML = body;
  };

  views.records = async function () {
    page('文档', '按表写读文档；字段等值查询走二级索引，索引可由服务端重建。',
      '<section class="section"><div class="section-head"><h2>列表 / 查询</h2>' +
      '<p class="muted">留空前缀与字段即按 id 顺序分页列出。</p></div>' +
      '<div class="row">' +
      '<input class="input-narrow" id="r-table" placeholder="表名，如 docs" value="docs">' +
      '<input class="input-narrow" id="r-prefix" placeholder="id 前缀（可选）">' +
      '<input class="input-narrow" id="r-field" placeholder="字段（可选）">' +
      '<input class="input-narrow" id="r-value" placeholder="字段值">' +
      '<input class="input-narrow" id="r-limit" placeholder="limit" value="50">' +
      '<button id="r-list">查询</button></div>' +
      '<div id="r-list-out" class="mt-16"></div></section>' +

      '<section class="section"><div class="section-head"><h2>写入</h2>' +
      '<p class="muted">PUT /v2/tables/{table}/records/{id}，请求体是任意 JSON 对象。</p></div>' +
      '<div class="row"><input class="input-narrow" id="w-table" placeholder="表名" value="docs">' +
      '<input class="input-narrow" id="w-id" placeholder="记录 id"></div>' +
      '<div class="field mt-16"><label>文档 JSON</label>' +
      '<textarea id="w-doc" rows="5">{"title":"hello","tag":"rag"}</textarea></div>' +
      '<div class="row"><button id="w-put">写入</button><button class="ghost" id="w-reindex">重建该表索引</button></div>' +
      '</section>' +

      '<section class="section"><div class="section-head"><h2>单条</h2></div>' +
      '<div class="row"><input class="input-narrow" id="o-table" placeholder="表名" value="docs">' +
      '<input class="input-narrow" id="o-id" placeholder="记录 id">' +
      '<button class="ghost" id="o-get">读取</button><button class="danger" id="o-del">删除</button></div>' +
      '<div id="o-out" class="mt-16"></div></section>');

    function out(id, html) { document.getElementById(id).innerHTML = html; }

    document.getElementById('r-list').onclick = async function () {
      var tableName = document.getElementById('r-table').value.trim();
      var q = new URLSearchParams();
      var prefix = document.getElementById('r-prefix').value.trim();
      var field = document.getElementById('r-field').value.trim();
      var value = document.getElementById('r-value').value.trim();
      var limit = document.getElementById('r-limit').value.trim();
      if (prefix) q.set('prefix', prefix);
      if (field) { q.set('field', field); q.set('value', value); }
      if (limit) q.set('limit', limit);
      try {
        var res = await api('/v2/tables/' + encodeURIComponent(tableName) + '/records?' + q.toString());
        out('r-list-out', '<p class="muted">共 ' + res.count + ' 条</p>' +
          table(['id', 'ts', 'doc'], (res.records || []).map(function (r) {
            return '<tr><td class="mono">' + esc(r.id) + '</td><td>' + esc(r.ts || '—') +
              '</td><td class="mono">' + esc(pretty(r.doc)) + '</td></tr>';
          })));
      } catch (e) { notice(e.message, 'error'); }
    };

    document.getElementById('w-put').onclick = async function () {
      var tableName = document.getElementById('w-table').value.trim();
      var id = document.getElementById('w-id').value.trim();
      var doc;
      try { doc = JSON.parse(document.getElementById('w-doc').value); }
      catch (e) { notice('文档不是合法 JSON', 'error'); return; }
      try {
        var res = await api('/v2/tables/' + encodeURIComponent(tableName) + '/records/' + encodeURIComponent(id), {
          method: 'PUT', body: doc
        });
        notice('写入成功，ts=' + res.ts, 'ok');
      } catch (e) { notice(e.message, 'error'); }
    };

    document.getElementById('w-reindex').onclick = async function () {
      var tableName = document.getElementById('w-table').value.trim();
      try {
        var res = await api('/v2/tables/' + encodeURIComponent(tableName) + '/reindex', { method: 'POST' });
        notice('索引已重建，扫描 ' + res.records + ' 条记录', 'ok');
      } catch (e) { notice(e.message, 'error'); }
    };

    document.getElementById('o-get').onclick = async function () {
      var tableName = document.getElementById('o-table').value.trim();
      var id = document.getElementById('o-id').value.trim();
      try {
        var doc = await api('/v2/tables/' + encodeURIComponent(tableName) + '/records/' + encodeURIComponent(id));
        out('o-out', '<pre class="mono">' + esc(pretty(doc)) + '</pre>');
      } catch (e) { out('o-out', ''); notice(e.message, 'error'); }
    };

    document.getElementById('o-del').onclick = async function () {
      var tableName = document.getElementById('o-table').value.trim();
      var id = document.getElementById('o-id').value.trim();
      if (!window.confirm('确认删除 ' + tableName + '/' + id + '？')) return;
      try {
        var res = await api('/v2/tables/' + encodeURIComponent(tableName) + '/records/' + encodeURIComponent(id), { method: 'DELETE' });
        notice('已删除，ts=' + res.ts, 'ok');
      } catch (e) { notice(e.message, 'error'); }
    };
  };

  views.vectors = async function () {
    page('向量', '集合、写入与 HNSW 近邻检索；度量支持 l2 与 cosine。',
      '<section class="section"><div class="section-head"><h2>集合</h2></div>' +
      '<div id="v-cols"><p class="muted">读取中…</p></div>' +
      '<div class="row mt-16"><input class="input-narrow" id="c-name" placeholder="集合名">' +
      '<input class="input-narrow" id="c-dim" placeholder="维度，如 64">' +
      '<select class="input-narrow" id="c-metric"><option value="cosine">cosine</option><option value="l2">l2</option></select>' +
      '<button id="c-create">新建</button></div></section>' +

      '<section class="section"><div class="section-head"><h2>写入向量</h2></div>' +
      '<div class="row"><input class="input-narrow" id="u-coll" placeholder="集合名">' +
      '<input class="input-narrow" id="u-id" placeholder="向量 id"></div>' +
      '<div class="field mt-16"><label>向量（逗号分隔的浮点数）</label>' +
      '<input id="u-vec" placeholder="0.1,0.2,0.3"></div>' +
      '<div class="field"><label>元数据 JSON（可选）</label>' +
      '<input id="u-meta" placeholder="{&quot;src&quot;:&quot;doc-1&quot;}"></div>' +
      '<button id="u-put">写入</button></section>' +

      '<section class="section"><div class="section-head"><h2>检索</h2></div>' +
      '<div class="row"><input class="input-narrow" id="s-coll" placeholder="集合名">' +
      '<input class="input-narrow" id="s-k" placeholder="k" value="10">' +
      '<input class="input-narrow" id="s-ef" placeholder="ef（可选）"></div>' +
      '<div class="field mt-16"><label>查询向量</label><input id="s-vec" placeholder="0.1,0.2,0.3"></div>' +
      '<button id="s-run">检索</button>' +
      '<div id="s-out" class="mt-16"></div></section>');

    function parseVec(text) {
      return text.split(/[\s,]+/).filter(Boolean).map(Number);
    }

    async function loadCollections() {
      try {
        var res = await api('/v2/collections');
        document.getElementById('v-cols').innerHTML = table(['集合', '维度', '度量', '向量数'],
          (res.collections || []).map(function (c) {
            return '<tr><td>' + esc(c.name) + '</td><td>' + esc(c.dim) + '</td><td>' + esc(c.metric) +
              '</td><td>' + esc(c.count) + '</td></tr>';
          }));
      } catch (e) { notice(e.message, 'error'); }
    }
    loadCollections();

    document.getElementById('c-create').onclick = async function () {
      var name = document.getElementById('c-name').value.trim();
      var dim = parseInt(document.getElementById('c-dim').value, 10);
      var metric = document.getElementById('c-metric').value;
      try {
        await api('/v2/collections', { method: 'POST', body: { name: name, dim: dim, metric: metric } });
        notice('集合已创建', 'ok');
        loadCollections();
      } catch (e) { notice(e.message, 'error'); }
    };

    document.getElementById('u-put').onclick = async function () {
      var coll = document.getElementById('u-coll').value.trim();
      var id = document.getElementById('u-id').value.trim();
      var body = { vector: parseVec(document.getElementById('u-vec').value) };
      var metaRaw = document.getElementById('u-meta').value.trim();
      if (metaRaw) {
        try { body.metadata = JSON.parse(metaRaw); }
        catch (e) { notice('元数据不是合法 JSON', 'error'); return; }
      }
      try {
        var res = await api('/v2/collections/' + encodeURIComponent(coll) + '/vectors/' + encodeURIComponent(id), {
          method: 'PUT', body: body
        });
        notice('已写入，ts=' + res.ts, 'ok');
        loadCollections();
      } catch (e) { notice(e.message, 'error'); }
    };

    document.getElementById('s-run').onclick = async function () {
      var coll = document.getElementById('s-coll').value.trim();
      var body = {
        vector: parseVec(document.getElementById('s-vec').value),
        k: parseInt(document.getElementById('s-k').value, 10) || 10
      };
      var ef = parseInt(document.getElementById('s-ef').value, 10);
      if (ef) body.ef = ef;
      try {
        var res = await api('/v2/collections/' + encodeURIComponent(coll) + '/search', { method: 'POST', body: body });
        document.getElementById('s-out').innerHTML =
          '<p class="muted">' + (res.hits || []).length + ' 条结果，耗时 ' + res.took_ms + ' ms</p>' +
          table(['id', 'distance', 'metadata'], (res.hits || []).map(function (h) {
            return '<tr><td class="mono">' + esc(h.id) + '</td><td>' + esc(h.distance) +
              '</td><td class="mono">' + esc(pretty(h.metadata || null)) + '</td></tr>';
          }));
      } catch (e) { notice(e.message, 'error'); }
    };
  };

  // 策略编辑：把三行输入解析成 /v2/keys 的 policy 结构。
  // 解析失败必须报错——悄悄丢掉一条规则等于给出比预期更大的权限。
  function policyLabel(k) {
    var rows = k.policy_rows || 0, cols = k.policy_cols || 0;
    if (!rows && !cols) return '-';
    return '行' + rows + '/列' + cols;
  }

  function splitRules(text) {
    return String(text || '').split(/[;\n]/).map(function (s) { return s.trim(); })
      .filter(function (s) { return s; });
  }

  // 表达式行规则：表=条件（如 docs=dept = 3 OR owner = 'me'）。
  // 与「表.列=值」的区分只看第一个 = 之前有没有点：有就是列，没有就是表。
  // 条件本身不在前端校验——执行器在服务端，前端再写一套判断只会两套规则。
  function parseRowExpr(spec) {
    var eq = spec.indexOf('=');
    if (eq <= 0) return null;
    var head = spec.slice(0, eq);
    if (head.indexOf('.') >= 0) return null;
    var table = head.trim().toLowerCase(), body = spec.slice(eq + 1).trim();
    if (!table || !body) throw new Error('表达式要写成 表=条件：' + spec);
    return { table: table, expr: body };
  }

  function parseRowRule(spec) {
    var ex = parseRowExpr(spec);
    if (ex) return ex;
    var lower = spec.toLowerCase();
    var kw = null, at = -1;
    [' not in ', ' in '].forEach(function (k) {
      if (kw) return;
      var i = lower.indexOf(k);
      if (i > 0) { kw = k.trim(); at = i; }
    });
    if (kw) {
      var left = spec.slice(0, at).trim();
      var right = spec.slice(at + kw.length + 2).trim().replace(/^\(/, '').replace(/\)$/, '');
      var lc = left.split('.');
      if (lc.length !== 2 || !lc[0] || !lc[1]) throw new Error('列要写成 表.列：' + left);
      var vals = right.split(',').map(function (v) { return v.trim(); }).filter(function (v) { return v; });
      if (!vals.length) throw new Error('至少要给一个值：' + spec);
      return { table: lc[0].toLowerCase().trim(), column: lc[1].trim(), op: kw, values: vals };
    }
    var ops = ['>=', '<=', '!=', '<>', '>', '<', '='];
    var op = null, idx = -1;
    ops.forEach(function (o) {
      if (op) return;
      var i = spec.indexOf(o);
      if (i > 0) { op = o; idx = i; }
    });
    if (!op) throw new Error('缺少比较符：' + spec + '（例：orders.amount>=1000）');
    var l = spec.slice(0, idx).trim(), r = spec.slice(idx + op.length).trim();
    var parts = l.split('.');
    if (parts.length !== 2 || !parts[0] || !parts[1]) throw new Error('列要写成 表.列：' + l);
    if (!r) throw new Error('缺少值：' + spec);
    var table = parts[0].toLowerCase().trim(), column = parts[1].trim();
    if (op === '=') {
      var list = r.split(',').map(function (v) { return v.trim(); }).filter(function (v) { return v; });
      if (!list.length) throw new Error('至少要给一个值：' + spec);
      if (list.length === 1) return { table: table, column: column, op: '=', value: list[0] };
      return { table: table, column: column, op: 'in', values: list };
    }
    if (op === '<>') op = '!=';
    return { table: table, column: column, op: op, value: r };
  }

  // normMask 在前端先把掩码算法校验一遍：服务端也会拒，但让错误停在点“签发”之前，
  // 而且这里能给出比 400 更具体的提示。规则与服务端 policy.NormalizedMask 保持一致。
  function normMask(m) {
    var s = String(m || '').toLowerCase().trim();
    if (s === '') return '';
    if (s === '***') s = 'full';
    if (s === 'full' || s === 'last4' || s === 'email' || s === 'hash') return s;
    var mm = /^(keep|tail):(\d+)$/.exec(s);
    if (mm) {
      if (+mm[2] < 1 || +mm[2] > 64) throw new Error('掩码位数要在 1..64：' + m);
      return s;
    }
    if (s.indexOf('pattern:') === 0) {
      var t = s.slice(8);
      if (!t || t.length > 64) throw new Error('掩码模板不能为空、最长 64 字符：' + m);
      if (!/^[a-z0-9x*\-_.\/: #@]+$/.test(t)) throw new Error('掩码模板只能用 x（保留）/ *（遮住）与常见分隔符：' + m);
      if (!/[x*]/.test(t)) throw new Error('掩码模板至少要有一个 x 或 *：' + m);
      return s;
    }
    throw new Error('未知掩码算法：' + m + '（full / last4 / email / hash / keep:N / tail:N / pattern:<模板>）');
  }

  function buildPolicyFromUI(rowText, hideText, maskText) {
    var pol = {};
    var rows = splitRules(rowText).map(parseRowRule);
    if (rows.length) pol.rows = rows;

    // 隐藏列按表合并；掩码列按「表 + 算法」合并——服务端按规则条数展示，
    // 一条规则里混两种算法会让人看不懂列表里的数字。
    var hide = {}, hideOrder = [];
    String(hideText || '').split(',').forEach(function (one) {
      one = one.trim();
      if (!one) return;
      var p = one.split('.');
      if (p.length !== 2 || !p[0] || !p[1]) throw new Error('隐藏列要写成 表.列：' + one);
      var t = p[0].toLowerCase().trim();
      if (!hide[t]) { hide[t] = { table: t, columns: [], mask: '' }; hideOrder.push(t); }
      hide[t].columns.push(p[1].trim());
    });
    var mask = {}, maskOrder = [];
    String(maskText || '').split(',').forEach(function (one) {
      one = one.trim();
      if (!one) return;
      var at = one.lastIndexOf('=');
      if (at <= 0 || at === one.length - 1) {
        throw new Error('掩码列要写成 表.列=算法：' + one);
      }
      var left = one.slice(0, at).trim(), m = normMask(one.slice(at + 1));
      var p = left.split('.');
      if (p.length !== 2 || !p[0] || !p[1]) throw new Error('掩码列要写成 表.列：' + left);
      var t = p[0].toLowerCase().trim(), key = t + '\u0000' + m;
      if (!mask[key]) { mask[key] = { table: t, columns: [], mask: m }; maskOrder.push(key); }
      mask[key].columns.push(p[1].trim());
    });
    var cols = hideOrder.map(function (t) { return hide[t]; })
      .concat(maskOrder.map(function (k) { return mask[k]; }));
    if (cols.length) pol.cols = cols;
    return (pol.rows || pol.cols) ? pol : null;
  }

  views.keys = async function () {
    page('密钥', '库内只保存 SHA-256 摘要，签发时明文只出现一次。作用域 read < write < admin；表白名单留空=全库，DDL 默认只给 admin。',
      '<section class="section"><div class="section-head"><h2>签发</h2></div>' +
      '<div class="row"><input class="input-narrow" id="k-name" placeholder="名称（给人看的）">' +
      '<select class="input-narrow" id="k-scope"><option value="read">read</option>' +
      '<option value="write">write</option><option value="admin">admin</option></select>' +
      '<input class="input-narrow" id="k-tables" placeholder="允许的表，逗号分隔（留空=全库）"></div>' +
      '<div class="row mt-16"><label class="muted"><input type="checkbox" id="k-ddl"> 允许 DDL</label>' +
      '<input class="input-narrow" id="k-ttl" placeholder="有效期（如 720h，留空=永久）">' +
      '<button id="k-issue">签发</button></div>' +
      '<div class="section-head mt-16"><h2>访问策略（可选）</h2></div>' +
      '<div class="row"><input id="k-row" placeholder="行规则，; 分隔：orders.tenant=acme；orders.amount>=1000；表达式写 表=条件：docs=dept = 3 OR owner = \'me\'">' +
      '</div><div class="row mt-16"><input class="input-narrow" id="k-hide" placeholder="隐藏列：orders.card_no, orders.phone">' +
      '<input class="input-narrow" id="k-mask" placeholder="掩码列：orders.card_no=last4, orders.email=email, orders.mobile=keep:3, orders.pan=pattern:xxxx-****-xxxx"></div>' +
      '<p class="muted">行规则按「与」叠加：单列比较（= != &lt; &lt;= &gt; &gt;= in / not in），或写成 表=条件 的表达式' +
      '（可跨列、可调 lower()/abs() 等函数、可带 IN (SELECT ...) 子查询）；' +
      '隐藏列在被 SELECT 时直接 403，掩码列只能原样投影、不能进 WHERE/ORDER BY/聚合。</p>' +
      '<div id="k-out" class="mt-16"></div></section>' +
      '<section class="section"><div class="section-head"><h2>现有密钥</h2></div>' +
      '<div id="k-count"><p class="muted">读取中…</p></div>' +
      '<div id="k-list" class="mt-16"></div></section>');

    async function loadKeys() {
      var list = document.getElementById('k-list');
      try {
        var res = await api('/v2/keys');
        document.getElementById('k-count').innerHTML = row('API Key 数', res.count);
        var keys = res.keys || [];
        list.innerHTML = table(['指纹', '名字', '作用域', '表', 'DDL', '策略', '属主', '过期', '操作'],
          keys.map(function (k) {
            var exp = k.expires ? new Date(k.expires * 1000).toISOString().slice(0, 10) : '永久';
            if (k.expired) exp = '已过期';
            return '<tr><td class="mono">' + esc(k.fingerprint) + '</td><td>' + esc(k.name) + '</td>' +
              '<td>' + esc(k.scope) + '</td>' +
              '<td class="mono">' + esc((k.tables && k.tables.length) ? k.tables.join(', ') : '全库') + '</td>' +
              '<td>' + (k.allow_ddl ? '是' : '') + '</td>' +
              '<td>' + esc(policyLabel(k)) + '</td>' +
              '<td>' + esc(k.owner || '') + '</td><td>' + esc(exp) + '</td>' +
              '<td><button class="ghost" data-revoke="' + esc(k.fingerprint) + '">吊销</button></td></tr>';
          }));
        Array.prototype.forEach.call(list.querySelectorAll('[data-revoke]'), function (b) {
          b.onclick = async function () {
            var fp = b.getAttribute('data-revoke');
            if (!window.confirm('吊销指纹 ' + fp + ' 的密钥？用它的一切客户端会立刻 401。')) return;
            try {
              await api('/v2/keys/' + encodeURIComponent(fp), { method: 'DELETE' });
              notice('已吊销 ' + fp);
              loadKeys();
            } catch (e) { notice(e.message, 'error'); }
          };
        });
      } catch (e) {
        list.innerHTML = '<p class="muted">需要 admin 权限：' + esc(e.message) + '</p>';
      }
    }

    document.getElementById('k-issue').onclick = async function () {
      var name = document.getElementById('k-name').value.trim() || 'console';
      var scope = document.getElementById('k-scope').value;
      var body = { name: name, scope: scope, allow_ddl: document.getElementById('k-ddl').checked };
      var tabs = document.getElementById('k-tables').value.split(',').map(function (t) {
        return t.trim();
      }).filter(function (t) { return t; });
      if (tabs.length) body.tables = tabs;
      var pol;
      try {
        pol = buildPolicyFromUI(
          document.getElementById('k-row').value,
          document.getElementById('k-hide').value,
          document.getElementById('k-mask').value);
      } catch (e) { notice(e.message, 'error'); return; }
      if (pol) body.policy = pol;
      var ttl = document.getElementById('k-ttl').value.trim();
      if (ttl) {
        var m = ttl.match(/^(\d+)([smhd])$/);
        if (!m) { notice('有效期写成 30m / 24h / 720h 这种形式', 'error'); return; }
        var mult = { s: 1, m: 60, h: 3600, d: 86400 }[m[2]];
        body.ttl_seconds = parseInt(m[1], 10) * mult;
      }
      try {
        var r = await api('/v2/keys', { method: 'POST', body: body });
        document.getElementById('k-out').innerHTML =
          '<p class="muted">新密钥（仅显示一次，请立即保存）：</p><pre class="mono">' + esc(r.key) + '</pre>' +
          row('指纹', r.fingerprint, true) + row('作用域', r.scope) +
          row('表', (r.tables && r.tables.length) ? r.tables.join(', ') : '全库') +
          row('DDL', r.allow_ddl ? '允许' : '不允许') +
          row('策略', policyLabel(r));
        loadKeys();
      } catch (e) { notice(e.message, 'error'); }
    };

    loadKeys();
  };

  views.users = async function () {
    page('账户', '账户是「人」的凭据（用户名 + 密码，可改密、可注销），API Key 是「机器」的凭据。两者并存，作用域 read < write < admin。',
      '<section class="section"><div class="section-head"><h2>我的身份</h2></div>' +
      '<div id="u-me"><p class="muted">读取中…</p></div></section>' +
      '<section class="section"><div class="section-head"><h2>改我自己的密码</h2></div>' +
      '<div class="row"><input class="input-narrow" id="u-old" type="password" placeholder="当前密码">' +
      '<input class="input-narrow" id="u-new" type="password" placeholder="新密码（≥8 位）">' +
      '<button id="u-self">改密</button></div>' +
      '<p class="muted">改密会作废该账户名下所有会话（含当前这把），需要重新登录。</p></section>' +
      '<section class="section"><div class="section-head"><h2>新建账户</h2></div>' +
      '<div class="row"><input class="input-narrow" id="u-name" placeholder="用户名">' +
      '<input class="input-narrow" id="u-pass" type="password" placeholder="初始密码（≥8 位）">' +
      '<select class="input-narrow" id="u-scope2"><option value="read">read</option>' +
      '<option value="write" selected>write</option><option value="admin">admin</option></select>' +
      '<button id="u-add">创建</button></div></section>' +
      '<section class="section"><div class="section-head"><h2>账户列表</h2></div>' +
      '<div id="u-list"><p class="muted">读取中…</p></div></section>');

    try {
      var me = await api('/v2/auth/me');
      document.getElementById('u-me').innerHTML =
        row('名称', esc(me.name)) +
        row('角色', esc(me.scope)) +
        row('类型', me.owner ? '账户登录（' + esc(me.owner) + '）' : 'API Key') +
        (me.expires_in ? row('剩余有效期', Math.max(0, Math.round(me.expires_in / 60)) + ' 分钟') : '') +
        (me.must_change ? '<p class="muted">这是管理员发的一次性密码，先在本页改密。</p>' : '');
    } catch (e) {
      document.getElementById('u-me').innerHTML = '<p class="muted">未登录或凭据无效：' + esc(e.message) + '</p>';
    }

    document.getElementById('u-self').onclick = async function () {
      var oldPw = document.getElementById('u-old').value;
      var newPw = document.getElementById('u-new').value;
      try {
        await api('/v2/auth/password', { method: 'POST', body: { old_password: oldPw, new_password: newPw } });
        state.token = '';
        localStorage.removeItem(TOKEN_KEY);
        renderAuthBar();
        notice('密码已改，旧会话全部作废，请重新登录。');
        views.users();
      } catch (e) { notice(e.message, 'error'); }
    };

    document.getElementById('u-add').onclick = async function () {
      var name = document.getElementById('u-name').value.trim();
      var pw = document.getElementById('u-pass').value;
      var scope = document.getElementById('u-scope2').value;
      try {
        await api('/v2/users', { method: 'POST', body: { username: name, password: pw, scope: scope } });
        notice('账户 ' + name + ' 已创建。');
        views.users();
      } catch (e) { notice(e.message, 'error'); }
    };

    var list = document.getElementById('u-list');
    try {
      var res = await api('/v2/users');
      list.innerHTML = '<table class="table"><thead><tr><th>用户名</th><th>角色</th><th>待改密</th><th>操作</th></tr></thead><tbody>' +
        res.users.map(function (u) {
          return '<tr><td class="mono">' + esc(u.username) + '</td><td>' + esc(u.scope) + '</td>' +
            '<td>' + (u.must_change ? '是' : '') + '</td>' +
            '<td><button class="ghost" data-reset="' + esc(u.username) + '">重置密码</button>' +
            '<button class="ghost" data-del="' + esc(u.username) + '">删除</button></td></tr>';
        }).join('') + '</tbody></table>';

      Array.prototype.forEach.call(list.querySelectorAll('[data-reset]'), function (b) {
        b.onclick = async function () {
          var pw = window.prompt('给 ' + b.getAttribute('data-reset') + ' 设置新密码（≥8 位），对方下次登录必须改：');
          if (!pw) return;
          try {
            await api('/v2/users/' + encodeURIComponent(b.getAttribute('data-reset')) + '/password',
              { method: 'POST', body: { password: pw, must_change: true } });
            notice('已重置，该账户所有会话已作废。');
          } catch (e) { notice(e.message, 'error'); }
        };
      });
      Array.prototype.forEach.call(list.querySelectorAll('[data-del]'), function (b) {
        b.onclick = async function () {
          var name = b.getAttribute('data-del');
          if (!window.confirm('删除账户 ' + name + '？它的会话会立即作废。')) return;
          try {
            await api('/v2/users/' + encodeURIComponent(name), { method: 'DELETE' });
            notice('账户 ' + name + ' 已删除。');
            views.users();
          } catch (e) { notice(e.message, 'error'); }
        };
      });
    } catch (e) {
      list.innerHTML = '<p class="muted">需要 admin 权限：' + esc(e.message) + '</p>';
    }
  };

  views.api = function () {
    page('接口', '全部接口都在 /v2 前缀下，鉴权头 Authorization: Bearer <key>。',
      '<section class="section"><div class="section-head"><h2>系统</h2></div>' +
      '<pre class="mono">GET  /v2/health       无需鉴权\nGET  /v2/stats        作用域 read\n' +
      'GET  /v2/metrics      Prometheus 文本，无需鉴权\nGET  /v2/keys         admin\nPOST /v2/keys         admin</pre></section>' +

      '<section class="section"><div class="section-head"><h2>文档</h2></div>' +
      '<pre class="mono">PUT    /v2/tables/{table}/records/{id}          write，body 为 JSON 文档\n' +
      'GET    /v2/tables/{table}/records/{id}          read，响应头 X-Arc-Ts 是当前版本\n' +
      'DELETE /v2/tables/{table}/records/{id}          write\n' +
      'GET    /v2/tables/{table}/records?prefix=&field=&value=&order=&after=&limit=   read\n' +
      'DELETE /v2/tables/{table}/records?prefix=&limit=  write，按前缀范围删，空前缀需 all=1\n' +
      'POST   /v2/tables/{table}/batch                 write，原子批写 + if 前置条件 + idem\n' +
      'GET    /v2/tables/{table}/sort-keys             read，已声明的排序字段\n' +
      'POST   /v2/tables/{table}/sort-keys             admin，声明排序字段（≤4）\n' +
      'POST   /v2/tables/{table}/reindex               admin，按记录重建字段/排序索引\n' +
      'POST   /v2/tables/{table}/verify-index?fix=1    admin，比对记录与索引，fix 时一次事务修完\n' +
      'GET    /v2/changes?since=&after=                read，增量变更流（分片模式 501）\n\n' +
      '排序：order=字段:asc|desc，字段须先用 sort-keys 声明；order=id 走主键\n' +
      '批写：idem 幂等键默认 24 小时过期，可用 idem_ttl 指定（0<小时≤30 天）\n' +
      '跨分片批写：无 if 条件时原子，提交期间持写屏障（单次读看不到中间态）\n' +
      '条件写：PUT/DELETE 加 ?if_ts=N 或 If-Match: N / If-None-Match: *\n' +
      'TTL：PUT 加 ?ttl=秒，到期后读不到，物理删除由后台清理</pre></section>' +

      '<section class="section"><div class="section-head"><h2>向量</h2></div>' +
      '<pre class="mono">POST   /v2/collections                        write\n' +
      'GET    /v2/collections                        read\n' +
      'PUT    /v2/collections/{name}/vectors/{id}    write\n' +
      'DELETE /v2/collections/{name}/vectors/{id}    write\n' +
      'POST   /v2/collections/{name}/search          read，body {"vector":[...],"k":10}\n' +
      'POST   /v2/collections/{name}/compact         admin，重建段（清墓碑与碎片）\n' +
      'GET    /v2/collections/{name}/stats           read，段数/活跃段/活条目/墓碑/段字节</pre></section>' +

      '<section class="section"><div class="section-head"><h2>集群</h2></div>' +
      '<pre class="mono">GET  /v2/cluster/status     集群密钥 X-Arc-Cluster-Token，返回角色/任期/主\n' +
      'POST /v2/cluster/vote       集群密钥，投票\n' +
      'POST /v2/cluster/heartbeat  集群密钥，主的心跳\n' +
      'POST /v2/merge              admin，对端推送变更，按 (ts,origin) LWW 合并\n\n' +
      '写栅栏：非主写请求返回 409 not_leader，响应头 X-Arc-Leader / X-Arc-Term\n' +
      '启动：LIDB -node n1 -peers \'n2=http://…,n3=http://…\' -cluster-token SECRET</pre></section>' +

      '<section class="section"><div class="section-head"><h2>curl 示例</h2></div>' +
      '<pre class="mono">' + esc(
        'curl -X PUT http://127.0.0.1:8080/v2/tables/docs/records/d1 \\\n' +
        '  -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \\\n' +
        '  -d \'{"title":"hello","tag":"rag"}\'\n\n' +
        'curl -X POST http://127.0.0.1:8080/v2/collections/demo/search \\\n' +
        '  -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \\\n' +
        '  -d \'{"vector":[0.1,0.2,0.3],"k":5}\''
      ) + '</pre>' +
      '<p class="muted">错误统一为 {"error":{"code","message"}}，code 取值 invalid_argument / not_found / conflict / unauthorized / forbidden / internal。</p>' +
      '</section>');
  };

  // ---- 路由与登录态 ----

  var routes = ['overview', 'records', 'vectors', 'keys', 'users', 'api'];

  function renderAuthBar() {
    var bar = document.getElementById('auth-bar');
    bar.innerHTML =
      '<label for="login-user">账户</label>' +
      '<input id="login-user" class="input-narrow" placeholder="用户名" value="' + esc(state.user) + '">' +
      '<input id="login-pass" class="input-narrow" type="password" placeholder="密码">' +
      '<button id="login-go">登录</button>' +
      '<button class="ghost" id="login-out">退出</button>' +
      '<span class="muted" id="auth-state">' + (state.token ? '已配置凭据' : '未登录：写操作会被拒绝') + '</span>' +
      '<label for="token-input">API Key</label>' +
      '<input id="token-input" type="password" placeholder="粘贴 Bearer Key" value="' + esc(state.token) + '">' +
      '<button id="token-save">保存</button>' +
      '<button class="ghost" id="token-clear">清除</button>';

    document.getElementById('login-go').onclick = async function () {
      var user = document.getElementById('login-user').value.trim();
      var pass = document.getElementById('login-pass').value;
      try {
        var r = await api('/v2/auth/login', { method: 'POST', body: { username: user, password: pass } });
        state.token = r.key;
        state.user = r.username;
        localStorage.setItem(TOKEN_KEY, state.token);
        localStorage.setItem(USER_KEY, state.user);
        document.getElementById('login-pass').value = '';
        renderAuthBar();
        notice(r.must_change ? '这是管理员发的一次性密码：先到「账户」页改密，其它接口暂时被拒。' :
          '已登录 ' + r.username + '（' + r.scope + '）');
        route();
      } catch (e) { notice(e.message, 'error'); }
    };
    document.getElementById('login-out').onclick = async function () {
      try { if (state.token) await api('/v2/auth/logout', { method: 'POST' }); } catch (e) { /* 过期了也算登出 */ }
      state.token = '';
      state.user = '';
      localStorage.removeItem(TOKEN_KEY);
      localStorage.removeItem(USER_KEY);
      renderAuthBar();
      notice('已退出登录。');
      route();
    };
    document.getElementById('token-save').onclick = function () {
      state.token = document.getElementById('token-input').value.trim();
      localStorage.setItem(TOKEN_KEY, state.token);
      renderAuthBar();
      route();
    };
    document.getElementById('token-clear').onclick = function () {
      state.token = '';
      state.user = '';
      localStorage.removeItem(TOKEN_KEY);
      renderAuthBar();
      route();
    };
  }

  function route() {
    var name = (location.hash.replace(/^#\//, '') || 'overview').split('?')[0];
    if (routes.indexOf(name) < 0) name = 'overview';
    Array.prototype.forEach.call(document.querySelectorAll('.nav a'), function (a) {
      a.classList.toggle('active', a.getAttribute('data-route') === name);
    });
    Promise.resolve(views[name]()).catch(function (e) {
      notice(e.message || String(e), 'error');
    });
  }

  renderAuthBar();
  // 有凭据时补一次身份回显：登录态的 token 过期了也能立刻看出来，而不是等某个请求 401。
  if (state.token) {
    api('/v2/auth/me').then(function (me) {
      var el = document.getElementById('auth-state');
      if (!el) return;
      el.textContent = '当前：' + (me.owner ? me.owner : me.name) + '（' + me.scope + '）' +
        (me.expires_in ? ' · 剩 ' + Math.max(0, Math.round(me.expires_in / 60)) + ' 分' : '');
    }).catch(function () {
      var el = document.getElementById('auth-state');
      if (el) el.textContent = '凭据无效或已过期';
    });
  }
  window.addEventListener('hashchange', route);
  route();
})();
