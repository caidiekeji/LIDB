/* LIDB 管理台：原生 JS，单文件路由 + /v2 客户端。
   5 组导航（概览 / SQL / 数据 / 安全 / 运维），组内二级 tab。
   契约：写操作一律 Bearer Key；凭据只存浏览器 localStorage。
   所有接口路径与字段以 internal/api2 路由表为准，前端不自造端点。 */
(function () {
  'use strict';

  var TOKEN_KEY = 'lidb_token';
  var USER_KEY = 'lidb_user';
  var REPL_KEY = 'lidb_repl_tok';
  var SQLH_KEY = 'lidb_sql_hist';
  var THEME_KEY = 'lidb_theme';

  var state = {
    token: localStorage.getItem(TOKEN_KEY) || '',
    user: localStorage.getItem(USER_KEY) || '',
    replToken: sessionStorage.getItem(REPL_KEY) || '',
    me: null
  };

  var content = document.getElementById('content');

  // ---------- 基础工具 ----------

  function $(sel) { return document.querySelector(sel); }
  function $all(sel) { return Array.prototype.slice.call(document.querySelectorAll(sel)); }

  function esc(v) {
    return String(v == null ? '' : v)
      .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
  }

  function pretty(v) {
    try { return JSON.stringify(v, null, 2); } catch (e) { return String(v); }
  }

  function safeParse(text) {
    try { return JSON.parse(text); } catch (e) { return text; }
  }

  function errText(data, status) {
    var e = data && data.error;
    if (e && typeof e === 'object') return (e.code ? e.code + ': ' : '') + (e.message || '');
    if (typeof e === 'string') return e;
    return 'HTTP ' + status;
  }

  async function api(path, options) {
    var headers = { 'Accept': 'application/json' };
    if (state.token) headers['Authorization'] = 'Bearer ' + state.token;
    var opts = Object.assign({}, options || {});
    if (opts.headers) { Object.assign(headers, opts.headers); delete opts.headers; }
    if (opts.body && typeof opts.body !== 'string') {
      opts.body = JSON.stringify(opts.body);
      headers['Content-Type'] = 'application/json';
    }
    opts.headers = headers;
    var res;
    try {
      res = await fetch(path, opts);
    } catch (e) {
      throw new Error('连不上服务：' + e.message);
    }
    var text = await res.text();
    var data = text ? safeParse(text) : null;
    if (!res.ok) {
      var err = new Error(errText(data, res.status));
      err.status = res.status;
      err.data = data;
      throw err;
    }
    return data === null ? text : data;
  }

  // 原始文本端点（/v2/metrics 是 Prometheus 文本，不是 JSON）
  async function apiText(path, options) {
    var headers = {};
    if (state.token) headers['Authorization'] = 'Bearer ' + state.token;
    var opts = Object.assign({ headers: headers }, options || {});
    var res = await fetch(path, opts);
    var text = await res.text();
    if (!res.ok) {
      var err = new Error(errText(safeParse(text), res.status));
      err.status = res.status;
      throw err;
    }
    return text;
  }

  function notice(msg, kind) {
    var el = document.getElementById('notice');
    if (!el) return;
    el.className = 'notice' + (kind ? ' ' + kind : '');
    el.textContent = msg || '';
    el.hidden = !msg;
    if (msg) el.scrollIntoView({ block: 'nearest' });
  }

  var toastTimer = null;
  function toast(msg, kind) {
    var host = document.getElementById('toast-host');
    host.innerHTML = '<div class="toast ' + (kind || '') + '">' + esc(msg) + '</div>';
    if (toastTimer) clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { host.innerHTML = ''; }, 3600);
  }

  function fmtBytes(n) {
    if (n == null) return '—';
    var u = ['B', 'KB', 'MB', 'GB', 'TB'], i = 0, v = Number(n);
    while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
    return (i === 0 ? v : v.toFixed(1)) + ' ' + u[i];
  }

  function fmtNum(n) {
    if (n == null || n === '') return '—';
    return Number(n).toLocaleString('en-US');
  }

  function shortTime(v) {
    if (!v) return '—';
    var d = (typeof v === 'number') ? new Date(v) : new Date(String(v));
    if (isNaN(d.getTime())) return String(v);
    var p = function (x) { return x < 10 ? '0' + x : '' + x; };
    return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' +
      p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds());
  }

  function kv(label, value, mono) {
    return '<div class="kv-row"><span class="kv-key">' + esc(label) + '</span>' +
      '<span class="kv-val' + (mono ? ' mono' : '') + '">' +
      (value == null || value === '' ? '—' : esc(value)) + '</span></div>';
  }

  function table(headers, rows, opts) {
    var o = opts || {};
    if (!rows.length) return '<p class="empty">' + esc(o.empty || '暂无数据。') + '</p>';
    // stretch 指定「吃掉剩余宽度」的列，其余列收缩到内容宽度。
    // 不指定就按浏览器默认铺满——列一多默认布局会把每列都拉宽，长文本列反而最窄。
    var stretch = o.stretch;
    if (stretch == null) stretch = [];
    if (!Array.isArray(stretch)) stretch = [stretch];
    var h = headers.map(function (x, i) {
      var label = typeof x === 'string' ? x : x.label;
      var cls = typeof x === 'string' ? '' : (x.cls || '');
      if (stretch.length) cls = (cls + ' ' + (stretch.indexOf(i) >= 0 ? 'stretch' : 'shrink')).trim();
      return '<th class="' + cls + '">' + esc(label) + '</th>';
    }).join('');
    return '<div class="tw' + (o.tall ? ' tall' : '') + '"><table><thead><tr>' + h +
      '</tr></thead><tbody>' + rows.join('') + '</tbody></table></div>';
  }

  function pill(text, kind) {
    return '<span class="pill' + (kind ? ' ' + kind : '') + '">' + esc(text) + '</span>';
  }

  function dot(kind, label) {
    return '<span class="dot' + (kind ? ' ' + kind : '') + '"></span>' + esc(label || '');
  }

  function statCell(k, v, unit) {
    return '<div class="stat"><div class="k">' + esc(k) + '</div><div class="v">' + esc(v == null ? '—' : v) +
      (unit ? '<small>' + esc(unit) + '</small>' : '') + '</div></div>';
  }

  function bind(id, ev, fn) {
    var el = document.getElementById(id);
    if (el) el.addEventListener(ev, fn);
    return el;
  }

  function val(id) {
    var el = document.getElementById(id);
    return el ? el.value.trim() : '';
  }

  async function sqlExec(q, session, params) {
    var body = { sql: q };
    if (session) body.session = session;
    if (params && params.length) body.params = params;
    return api('/v2/sql', { method: 'POST', body: body });
  }

  // SQL 结果集渲染：有列出表格，无列报影响行数（DDL/DML 的真实反馈）
  function renderResult(res, withCount) {
    if (!res) return '<p class="empty">无返回。</p>';
    var cols = res.columns || [];
    if (!cols.length) {
      var bits = [];
      if (res.tag) bits.push(esc(res.tag));
      if (res.affected != null) bits.push('影响 ' + res.affected + ' 行');
      return '<p class="muted">' + (bits.join(' · ') || '语句已执行') + '</p>';
    }
    var rows = (res.rows || []).map(function (r) {
      return '<tr>' + r.map(function (c) {
        var s = c === null || c === undefined ? '' : (typeof c === 'object' ? pretty(c) : String(c));
        return '<td class="mono wrap">' + esc(s.length > 400 ? s.slice(0, 400) + '…' : s) + '</td>';
      }).join('') + '</tr>';
    });
    return (withCount === false ? '' : '<p class="muted">' + rows.length + ' 行</p>') +
      table(cols, rows, { empty: '结果集为空。', tall: true });
  }

  // ---------- 导航与元信息 ----------

  // 图标：Feather（MIT，见 assets/icons.svg 头注释）。外部 sprite + <use>，
  // CSP default-src 'self' 允许同源引用；不写内联 style，尺寸走 .ic 类。
  function ic(name, cls) {
    return '<svg class="ic' + (cls ? ' ' + cls : '') + '" aria-hidden="true"><use href="assets/icons.svg#i-' + name + '"></use></svg>';
  }

  var NAV = [
    { g: 'overview', label: '概览', subs: [['overview', '运行状态']] },
    { g: 'sql', label: 'SQL 与表', subs: [['query', '查询台'], ['tables', '表结构'], ['designer', '表设计器']] },
    { g: 'data', label: '数据', subs: [['records', '记录'], ['vectors', '向量']] },
    { g: 'security', label: '安全', subs: [['keys', 'API 密钥'], ['users', '账户']] },
    { g: 'ops', label: '运维', subs: [['backup', '备份与恢复'], ['repl', '复制与高可用'], ['audit', '审计'], ['metrics', '指标'], ['server', '服务与集群'], ['api', '接口']] }
  ];

  var META = {
    'overview': { title: '运行状态', sub: '引擎、缓存、请求与集合概况；顶部状态取自 <code>/v2/ready</code>，就绪探针失败会直接显示原因。' },
    'sql/query': { title: 'SQL 查询台', sub: '走 <code>POST /v2/sql</code>；事务要带会话名，<code>BEGIN</code> / <code>COMMIT</code> 才会跨请求有效。' },
    'sql/tables': { title: '表结构', sub: '表清单来自 <code>SHOW TABLES</code>，结构来自 <code>DESCRIBE</code>；DDL 与索引维护都在服务端执行。' },
    'sql/designer': { title: '表设计器', sub: '把建表、加列、删列、改列名、改表名、建索引做成表单；右边实时给出将要执行的 DDL，执行前可逐字核对。' },
    'data/records': { title: '记录', sub: 'SQL 表按列读写（列、约束与索引都由引擎维护），没有 schema 的 REST 表按 JSON 文档读写。' },
    'data/vectors': { title: '向量', sub: '集合、写入与 HNSW 近邻检索；度量支持 cosine 与 l2。' },
    'security/keys': { title: 'API 密钥', sub: '库内只存 SHA-256 摘要，明文只在签发时出现一次。作用域 read &lt; write &lt; admin。' },
    'security/users': { title: '账户', sub: '账户是「人」的凭据；API Key 是「机器」的凭据。改密会作废该账户全部会话。' },
    'ops/backup': { title: '备份与恢复', sub: '列表、校验、恢复三条链路都走服务端自己读磁盘：<code>/v2/admin/snapshots</code> 列表，<code>snapshot/verify</code> 真还原一遍，<code>restore</code> 产出可控切换的新目录。' },
    'ops/repl': { title: '复制与高可用', sub: '上半是实例自己的 HA 状态（<code>/v2/ha/status</code>：租约、仲裁、哨兵），下半是各从库追到哪个 ts（<code>/v2/repl/status</code>，认复制令牌）。' },
    'ops/audit': { title: '审计', sub: '链式审计：<code>verify</code> 校验链自洽，<code>anchor</code> 校验链没被整条重算。' },
    'ops/metrics': { title: '指标', sub: 'Prometheus 文本格式，<code>GET /v2/metrics</code>；默认需要 read 权限的 Key。' },
    'ops/server': { title: '服务与集群', sub: '实例参数、能力开关与主/从/仲裁拓扑。<code>9712</code> 就是唯一的数据端口（类比 MySQL 的 3306），控制台只是同端口下的静态目录。' },
    'ops/api': { title: '接口', sub: '全部端点都在 <code>/v2</code> 前缀下，鉴权头 <code>Authorization: Bearer &lt;key&gt;</code>。' }
  };

  // 旧收藏夹里的 #/records 这类地址仍然要能用
  var LEGACY = {
    overview: 'overview', records: 'data/records', vectors: 'data/vectors',
    keys: 'security/keys', users: 'security/users', api: 'ops/api'
  };

  function currentPath() {
    var raw = location.hash.replace(/^#\/?/, '');
    if (!raw) return 'overview';
    if (LEGACY[raw]) return LEGACY[raw];
    var parts = raw.split('?')[0].split('/');
    var g = parts[0], s = parts[1];
    var group = NAV.filter(function (n) { return n.g === g; })[0];
    if (!group) return 'overview';
    if (group.g === 'overview') return 'overview';
    var subs = group.subs.map(function (x) { return x[0]; });
    if (subs.indexOf(s) < 0) s = subs[0];
    return g + '/' + s;
  }

  function navOf(key) {
    if (key === 'overview') return { group: NAV[0], sub: 'overview' };
    var p = key.split('/');
    var group = NAV.filter(function (n) { return n.g === p[0]; })[0] || NAV[0];
    return { group: group, sub: p[1] };
  }

  function renderTabs(group, sub) {
    if (!group.subs || group.subs.length < 2) return '';
    return '<div class="tabs">' + group.subs.map(function (x) {
      var href = '#/' + group.g + '/' + x[0];
      return '<a href="' + href + '" class="' + (x[0] === sub ? 'active' : '') + '">' + esc(x[1]) + '</a>';
    }).join('') + '</div>';
  }

  function shell(key) {
    // META 漏一条会让整页空白且没有提示，兜底成「未登记」，缺的是文案不是功能
    var meta = META[key] || { title: key, sub: '这个页面还没登记标题与说明。' };
    var nav = navOf(key);
    content.innerHTML =
      '<div class="page-head"><div><h1 class="page-title">' + esc(meta.title) + '</h1>' +
      '<p class="page-sub">' + meta.sub + '</p></div><div class="row" id="page-actions"></div></div>' +
      renderTabs(nav.group, nav.sub) +
      '<div class="notice" id="notice" hidden></div>' +
      '<div id="view-body"></div>';
  }

  // ---------- 视图 ----------

  var views = {};

  views.overview = async function () {
    var body = $('#view-body');
    body.innerHTML = '<p class="empty">读取中…</p>';
    var health = null, readyErr = null, st = null;
    try { health = await api('/v2/health'); } catch (e) { /* 健康端点免鉴权，失败就是真的连不上 */ }
    try {
      var res = await fetch('/v2/ready');
      var txt = await res.text();
      var j = safeParse(txt);
      if (!res.ok) readyErr = errText(j, res.status);
      else health = j;
    } catch (e) { readyErr = e.message; }
    try {
      st = await api('/v2/stats');
    } catch (e) {
      body.innerHTML = '<div class="notice error">' + esc(e.message) + '</div>' +
        '<p class="empty">统计接口需要 read 权限的 Key：点右上角「凭据」填入。</p>';
      return;
    }

    var e = st.engine || {};
    var req = st.requests || {};
    var cache = e.cache || {};
    var levels = (e.level_files || []).map(function (n, i) { return 'L' + i + '=' + n; }).join(' · ');
    var head = readyErr
      ? '<div class="notice warn">就绪探针失败：' + esc(readyErr) + '</div>'
      : '<p class="muted mt-8">' + dot('ok', 'ready') + ' 数据 ts <span class="num">' + esc(health && health.ts) + '</span>' +
        (health && health.time ? ' · ' + esc(shortTime(health.time)) : '') + '</p>';

    body.innerHTML = head +
      '<section class="section"><div class="stats">' +
      statCell('请求总数', fmtNum(req.total)) +
      statCell('读 / 写', fmtNum(req.reads) + ' / ' + fmtNum(req.writes)) +
      statCell('错误数', fmtNum(req.errors)) +
      statCell('API Key', fmtNum(st.keys)) +
      statCell('SST 文件', fmtNum(e.sst_files)) +
      statCell('内存表', fmtBytes(e.mem_bytes)) +
      '</div></section>' +

      '<section class="section"><div class="section-head"><h2>引擎</h2>' +
      '<p>ts 是最后写入的逻辑时间戳；压实次数与耗时只累计本进程启动以来。</p></div>' +
      kv('最后写入 ts', e.last_ts, true) +
      kv('各层文件', levels || '—', true) +
      kv('压实次数', e.compactions) +
      kv('压实耗时', (e.compact_ms || 0) + ' ms') +
      '</section>' +

      '<section class="section"><div class="section-head"><h2>块缓存</h2></div>' +
      kv('命中 / 未命中', fmtNum(cache.hits) + ' / ' + fmtNum(cache.misses)) +
      kv('占用', fmtBytes(cache.bytes)) +
      '</section>' +

      (st.shards ? '<section class="section"><div class="section-head"><h2>分片</h2>' +
        '<p>各分片文件数/向量数差异过大说明路由不均。</p></div>' +
        table(['目录', 'ts', 'SST', { label: '内存', cls: 'num' }, { label: '向量', cls: 'num' }, { label: '压实', cls: 'num' }],
          st.shards.map(function (s) {
            return '<tr><td class="mono">' + esc(s.dir) + '</td><td class="num">' + esc(s.last_ts) + '</td>' +
              '<td class="num">' + esc(s.sst_files) + '</td><td class="num">' + esc(fmtBytes(s.mem_bytes)) + '</td>' +
              '<td class="num">' + esc(fmtNum(s.vectors)) + '</td><td class="num">' + esc(s.compactions) + '</td></tr>';
          })) + '</section>' : '') +

      '<section class="section"><div class="section-head"><h2>向量集合</h2></div>' +
      table(['集合', '维度', '度量', { label: '向量数', cls: 'num' }], (st.collections || []).map(function (c) {
        return '<tr><td class="mono">' + esc(c.name) + '</td><td>' + esc(c.dim) + '</td><td>' + esc(c.metric) +
          '</td><td class="num">' + esc(fmtNum(c.count)) + '</td></tr>';
      }), { empty: '还没有集合。到「数据 → 向量」新建。' }) + '</section>' +

      '<section class="section"><div class="section-head"><h2>下一步</h2></div>' +
      '<div class="row">' +
      '<a class="btn ghost" href="#/sql/query">执行 SQL</a>' +
      '<a class="btn ghost" href="#/sql/tables">看表结构</a>' +
      '<a class="btn ghost" href="#/ops/audit">校验审计链</a>' +
      '<a class="btn ghost" href="#/ops/backup">出一份快照</a>' +
      '</div></section>';
  };

  // ---------- SQL 查询台 ----------

  function sqlHistory() {
    try { return JSON.parse(localStorage.getItem(SQLH_KEY) || '[]'); } catch (e) { return []; }
  }

  function pushHistory(q) {
    var h = sqlHistory().filter(function (x) { return x !== q; });
    h.unshift(q);
    localStorage.setItem(SQLH_KEY, JSON.stringify(h.slice(0, 12)));
  }

  views['sql/query'] = function () {
    var body = $('#view-body');
    var last = sqlHistory()[0] || 'SELECT 1 AS ok';
    body.innerHTML =
      '<section class="section">' +
      '<textarea class="editor" id="q-sql" spellcheck="false" placeholder="SELECT * FROM orders ORDER BY id DESC LIMIT 20">' + esc(last) + '</textarea>' +
      '<div class="bar mt-16">' +
      '<div class="f"><label for="q-session">会话名（事务用，可空）</label><input id="q-session" class="mono w140" placeholder="如 tx1"></div>' +
      '<div class="f grow200"><label for="q-params">参数 JSON（可选）</label><input id="q-params" class="mono" placeholder="[1, &quot;a&quot;]"></div>' +
      '<button id="q-run">执行</button>' +
      '<button class="ghost" id="q-explain">EXPLAIN</button>' +
      '<span class="muted pb7">Ctrl / ⌘ + Enter</span>' +
      '</div>' +
      '<div id="q-out" class="mt-16"></div>' +
      '</section>' +

      '<section class="section"><div class="section-head"><h2>最近执行</h2>' +
      '<p>只存在本机浏览器；点一条回填编辑器。</p></div>' +
      '<div id="q-hist"></div></section>';

    function paintHist() {
      var h = sqlHistory();
      $('#q-hist').innerHTML = h.length
        ? '<div class="tlist">' + h.map(function (q, i) {
          return '<button data-h="' + i + '" class="mono">' + esc(q.replace(/\s+/g, ' ').slice(0, 120)) + '</button>';
        }).join('') + '</div>'
        : '<p class="empty">还没有执行记录。</p>';
      $all('#q-hist [data-h]').forEach(function (b) {
        b.onclick = function () { $('#q-sql').value = sqlHistory()[+b.getAttribute('data-h')]; };
      });
    }

    async function run(explain) {
      var q = $('#q-sql').value.trim();
      if (!q) { notice('先写一条语句', 'error'); return; }
      var params = null;
      var raw = val('q-params');
      if (raw) {
        try { params = JSON.parse(raw); }
        catch (e) { notice('参数不是合法 JSON 数组', 'error'); return; }
        if (!Array.isArray(params)) { notice('参数必须是 JSON 数组', 'error'); return; }
      }
      if (explain && !/^explain\b/i.test(q)) q = 'EXPLAIN ' + q;
      var t0 = performance.now();
      $('#q-out').innerHTML = '<p class="empty">执行中…</p>';
      try {
        var res = await sqlExec(q, val('q-session'), params);
        var ms = Math.round(performance.now() - t0);
        var rows = (res.columns || []).length ? (res.rows || []).length : null;
        $('#q-out').innerHTML =
          '<p class="muted">' + (rows != null ? rows + ' 行 · ' : '') + ms + ' ms' +
          (res.tag ? ' · <span class="mono">' + esc(res.tag) + '</span>' : '') + '</p>' +
          renderResult(res, false);
        if (!explain) { pushHistory($('#q-sql').value.trim()); paintHist(); }
        notice('');
      } catch (e) {
        $('#q-out').innerHTML = '';
        notice(e.message, 'error');
      }
    }

    bind('q-run', 'click', function () { run(false); });
    bind('q-explain', 'click', function () { run(true); });
    bind('q-sql', 'keydown', function (ev) {
      if ((ev.ctrlKey || ev.metaKey) && ev.key === 'Enter') { ev.preventDefault(); run(false); }
    });
    paintHist();
  };

  // ---------- 表结构 ----------

  var tableState = { name: '' };

  views['sql/tables'] = async function () {
    var body = $('#view-body');
    body.innerHTML =
      '<div class="split">' +
      '<div><div class="section-head"><h2>表</h2></div><div id="t-list" class="tlist"><p class="empty pad12">读取中…</p></div>' +
      '<div class="mt-16"><button class="ghost sm" id="t-refresh">刷新</button></div></div>' +
      '<div id="t-detail"><p class="empty">左边选一张表。</p></div>' +
      '</div>' +
      '<hr class="hr">' +
      '<section class="section"><div class="section-head"><h2>DDL</h2>' +
      '<p>建表 / 改表 / 建索引 / 删表都在这里发；DDL 会写进审计链（action=ddl）。</p></div>' +
      '<textarea class="editor editor-short" id="t-ddl" spellcheck="false">CREATE TABLE demo (\n  id TEXT PRIMARY KEY,\n  title TEXT NOT NULL,\n  created_at INTEGER\n)</textarea>' +
      '<div class="row mt-16"><button id="t-run">执行 DDL</button>' +
      '<button class="ghost" id="t-template">清空并写模板</button>' +
      '<span class="muted" id="t-ddlinfo"></span></div>' +
      '<div id="t-ddlout" class="mt-16"></div></section>';

    async function loadTables(select) {
      var list = $('#t-list');
      try {
        var res = await sqlExec('SHOW TABLES');
        var names = (res.rows || []).map(function (r) { return r[0]; });
        if (!names.length) { list.innerHTML = '<p class="empty pad12">还没有用户表。</p>'; return; }
        list.innerHTML = names.map(function (n) {
          return '<button data-t="' + esc(n) + '" class="' + (n === select ? 'active' : '') + '">' + esc(n) + '</button>';
        }).join('');
        $all('#t-list [data-t]').forEach(function (b) {
          b.onclick = function () { showTable(b.getAttribute('data-t')); };
        });
        showTable(select || tableState.name || names[0]);
      } catch (e) {
        list.innerHTML = '<p class="empty pad12">' + esc(e.message) + '</p>';
      }
    }

    async function showTable(name) {
      tableState.name = name;
      $all('#t-list [data-t]').forEach(function (b) {
        b.classList.toggle('active', b.getAttribute('data-t') === name);
      });
      var detail = $('#t-detail');
      detail.innerHTML = '<p class="empty">读取 ' + esc(name) + ' 结构…</p>';
      try {
        var d = await sqlExec('DESCRIBE ' + name);
        var cols = d.columns || [];
        var rows = (d.rows || []).map(function (r) {
          var o = {};
          cols.forEach(function (c, i) { o[c] = r[i]; });
          var key = o.key === 'PRI' ? pill('PRI', 'info') : '';
          return '<tr><td class="mono">' + esc(o.column) + '</td><td class="mono">' + esc(o.type) + '</td>' +
            '<td>' + key + '</td><td class="mono">' + esc(o.index || '') + '</td>' +
            '<td class="mono">' + esc(o.constraints || '') + '</td></tr>';
        });
        detail.innerHTML =
          '<div class="page-head mb12"><div><h2 class="page-title h15">' + esc(name) + '</h2>' +
          '<p class="page-sub">' + rows.length + ' 列</p></div>' +
          '<div class="row">' +
          '<a class="btn ghost sm" href="#/data/records">看记录</a>' +
          '<button class="ghost sm" id="t-sortkeys">排序键</button>' +
          '<button class="ghost sm" id="t-reindex">重建索引</button>' +
          '<button class="ghost sm" id="t-verify">校验索引</button>' +
          '<button class="danger sm" id="t-drop">删除表</button>' +
          '</div></div>' +
          table(['列', '类型', '主键', '索引', '约束'], rows) +
          '<div id="t-opout" class="mt-16"></div>';

        bind('t-reindex', 'click', async function () {
          if (!window.confirm('重建 ' + name + ' 的字段索引与排序索引？会扫全表。')) return;
          try {
            var r = await api('/v2/tables/' + encodeURIComponent(name) + '/reindex', { method: 'POST' });
            toast('索引已重建，扫描 ' + r.records + ' 条', 'ok');
            $('#t-opout').innerHTML = '<pre class="mono">' + esc(pretty(r)) + '</pre>';
          } catch (e) { notice(e.message, 'error'); }
        });

        bind('t-verify', 'click', async function () {
          try {
            var r = await api('/v2/tables/' + encodeURIComponent(name) + '/verify-index?fix=1', { method: 'POST' });
            var bad = (r.missing || 0) + (r.dangling || 0);
            toast(bad ? '发现 ' + bad + ' 处索引不一致，已修 ' + (r.fixed || 0) + ' 处'
              : '索引与记录一致', bad ? 'error' : 'ok');
            $('#t-opout').innerHTML = '<pre class="mono">' + esc(pretty(r)) + '</pre>';
          } catch (e) { notice(e.message, 'error'); }
        });

        bind('t-sortkeys', 'click', async function () {
          try {
            var r = await api('/v2/tables/' + encodeURIComponent(name) + '/sort-keys');
            var cur = (r.sort_keys || r.fields || r.keys || []);
            var next = window.prompt('已声明的排序键：' + (cur.length ? cur.join(', ') : '（无）') +
              '\n输入新的排序键（逗号分隔，≤4，留空=不改）：', cur.join(','));
            if (next === null) return;
            var keys = next.split(',').map(function (s) { return s.trim(); }).filter(Boolean);
            if (!keys.length) return;
            await api('/v2/tables/' + encodeURIComponent(name) + '/sort-keys', { method: 'POST', body: { fields: keys } });
            toast('排序键已更新：' + keys.join(', '), 'ok');
          } catch (e) { notice(e.message, 'error'); }
        });

        bind('t-drop', 'click', async function () {
          var typed = window.prompt('删除表会连同全部记录一起消失，且不可回滚。\n输入表名 ' + name + ' 确认：');
          if (typed !== name) { if (typed !== null) toast('表名不一致，已取消', 'error'); return; }
          try {
            await sqlExec('DROP TABLE ' + name);
            toast('表 ' + name + ' 已删除', 'ok');
            tableState.name = '';
            $('#t-detail').innerHTML = '<p class="empty">表已删除。</p>';
            loadTables('');
          } catch (e) { notice(e.message, 'error'); }
        });
      } catch (e) {
        detail.innerHTML = '<p class="empty">' + esc(e.message) + '</p>';
      }
    }

    bind('t-refresh', 'click', function () { loadTables(tableState.name); });
    bind('t-run', 'click', async function () {
      var q = $('#t-ddl').value.trim();
      if (!q) { notice('先写 DDL', 'error'); return; }
      try {
        var t0 = performance.now();
        var r = await sqlExec(q);
        var ms = Math.round(performance.now() - t0);
        $('#t-ddlout').innerHTML = '<p class="muted">' + ms + ' ms</p>' + renderResult(r);
        notice('');
        toast('已执行', 'ok');
        loadTables(tableState.name);
      } catch (e) {
        $('#t-ddlout').innerHTML = '';
        notice(e.message, 'error');
      }
    });
    bind('t-template', 'click', function () {
      $('#t-ddl').value = 'CREATE TABLE demo (\n  id TEXT PRIMARY KEY,\n  title TEXT NOT NULL,\n  created_at INTEGER\n)';
    });

    loadTables('');
  };

  // ---------- 文档 ----------

  // ---------- 表设计器 ----------
  //
  // 只拼本引擎真支持的 DDL（internal/sqlcore 解析器为准）：
  //   CREATE TABLE t (col TYPE [PRIMARY KEY|NOT NULL|DEFAULT x], ...)
  //   ALTER TABLE t ADD COLUMN c TYPE [DEFAULT x] [NOT NULL]
  //   ALTER TABLE t RENAME COLUMN a TO b / DROP COLUMN c / RENAME TO t2
  //   CREATE INDEX name ON t (c1, c2)
  // 不支持的类型/动作一律不放进下拉框，免得生成本地解析不了的语句。

  var DESIGN_TYPES = ['TEXT', 'INT', 'BIGINT', 'DOUBLE', 'BOOLEAN', 'JSON', 'TIMESTAMP', 'DATE', 'NUMERIC'];

  var dsn = {
    rows: [{ name: 'id', type: 'TEXT', pk: true, nn: false, def: '' },
      { name: 'created_at', type: 'BIGINT', pk: false, nn: false, def: '' }],
    table: '',
    op: 'add',
    cols: [],
    sel: ''
  };

  // 标识符白名单：DDL 是拼字符串执行的，列名/表名不校验就等于开了注入
  function dsnId(s) { return /^[A-Za-z_][A-Za-z0-9_]{0,63}$/.test(String(s || '').trim()) ? String(s).trim() : ''; }

  function dsnDefault(v) {
    var s = String(v == null ? '' : v).trim();
    if (!s) return '';
    return ' DEFAULT ' + s;
  }

  function dsnCreateSQL() {
    var seen = {}, parts = [];
    dsn.rows.forEach(function (r) {
      var n = dsnId(r.name);
      if (!n || seen[n]) return;
      seen[n] = 1;
      var one = n + ' ' + r.type;
      if (r.pk) one += ' PRIMARY KEY';
      else if (r.nn) one += ' NOT NULL';
      one += dsnDefault(r.def);
      parts.push(one);
    });
    var t = dsnId(dsn.table);
    if (!t || !parts.length) return '';
    return 'CREATE TABLE ' + t + ' (\n  ' + parts.join(',\n  ') + '\n)';
  }

  views['sql/designer'] = async function () {
    var body = $('#view-body');
    body.innerHTML =
      '<section class="section"><div class="section-head"><h2>' + ic('plus') + '新建表</h2>' +
      '<p>一行一列，主键列自动 NOT NULL。默认值原样拼进 DDL：字符串自己带单引号（<code>\'x\'</code>），数字直接写。</p></div>' +
      '<div class="bar"><div class="f"><label for="d-name">表名</label>' +
      '<input id="d-name" class="mono w180" placeholder="tickets" autocomplete="off"></div>' +
      '<button class="ghost" id="d-add">' + ic('plus') + '加一列</button>' +
      '<button class="ghost" id="d-reset">' + ic('refresh') + '重置</button></div>' +
      '<div class="colrow dsn-head"><span>列名</span><span>类型</span><span>主键</span><span>非空</span><span>默认值</span><span></span></div>' +
      '<div id="d-rows"></div>' +
      '<div class="dsn-preview"><div class="sub-head">将要执行的 DDL</div><pre class="mono" id="d-sql"></pre></div>' +
      '<div class="row mt-16"><button id="d-run">' + ic('play') + '执行建表</button>' +
      '<span class="muted" id="d-info"></span></div>' +
      '<div id="d-out" class="mt-16"></div></section>' +

      '<section class="section"><div class="section-head"><h2>' + ic('sliders') + '改现有表</h2>' +
      '<p>加列 / 删列 / 改列名 / 建索引 / 改表名。主键列不允许删；给非空表加 NOT NULL 列必须同时给默认值，引擎会拒。</p></div>' +
      '<div class="bar">' +
      '<div class="f"><label for="d-t">表</label><select id="d-t" class="mono w180"></select></div>' +
      '<div class="f"><label for="d-op">操作</label><select id="d-op">' +
      '<option value="add">加列</option><option value="drop">删列</option>' +
      '<option value="rename">改列名</option><option value="index">建索引</option>' +
      '<option value="rtable">改表名</option></select></div>' +
      '<button class="ghost" id="d-reload">' + ic('refresh') + '刷新结构</button></div>' +
      '<div id="d-cols" class="mt-16"></div>' +
      '<div class="bar mt-16" id="d-params"></div>' +
      '<div class="dsn-preview"><div class="sub-head">将要执行的 DDL</div><pre class="mono" id="d-asql"></pre></div>' +
      '<div class="row mt-16"><button id="d-arun">' + ic('play') + '执行</button>' +
      '<span class="muted" id="d-ainfo"></span></div>' +
      '<div id="d-aout" class="mt-16"></div></section>' +

      '<section class="section"><div class="section-head"><h2>' + ic('alert-triangle') + '危险区</h2>' +
      '<p>删表会连记录、索引一起消失，不可回滚（审计记 action=ddl）。真要做可回滚，先去<a href="#/ops/backup">备份与恢复</a>出一份快照。</p></div>' +
      '<div class="bar"><div class="f"><label for="d-dt">照抄表名确认</label>' +
      '<input id="d-dt" class="mono w180" placeholder="和左边选中表一致" autocomplete="off"></div>' +
      '<button class="danger" id="d-drop">' + ic('trash') + '删除表</button></div></section>';

    // 引擎的危险操作守卫会拦 delete-all / drop-table / drop-column。
    // 那是设计好的二次确认，不是失败：确认后用 X-LIDB-Danger 头重发一次。
    async function runDDL(q, dangerTable) {
      try {
        return await sqlExec(q);
      } catch (e) {
        var code = e.data && e.data.error && e.data.error.code;
        if (code !== 'guard_blocked') throw e;
        if (!window.confirm('危险操作守卫拦下了这条语句：\n' + e.message + '\n\n确认执行？会带 X-LIDB-Danger 头重发一次。')) throw e;
        return api('/v2/sql', { method: 'POST', body: { sql: q }, headers: { 'X-LIDB-Danger': dangerTable } });
      }
    }

    // ---- 建表区 ----
    function drawRows() {
      var host = $('#d-rows');
      host.innerHTML = dsn.rows.map(function (r, i) {
        return '<div class="colrow dsn-row">' +
          '<input class="mono" data-i="' + i + '" data-f="name" value="' + esc(r.name) + '" placeholder="列名" autocomplete="off">' +
          '<select data-i="' + i + '" data-f="type">' + DESIGN_TYPES.map(function (t) {
            return '<option value="' + t + '"' + (t === r.type ? ' selected' : '') + '>' + t + '</option>';
          }).join('') + '</select>' +
          '<label class="chk"><input type="checkbox" data-i="' + i + '" data-f="pk"' + (r.pk ? ' checked' : '') + '>主键</label>' +
          '<label class="chk"><input type="checkbox" data-i="' + i + '" data-f="nn"' + (r.nn ? ' checked' : '') + '>非空</label>' +
          '<input class="mono" data-i="' + i + '" data-f="def" value="' + esc(r.def) + '" placeholder="默认值" autocomplete="off">' +
          '<button class="rowbtn" data-del="' + i + '" title="删掉这一列">' + ic('close') + '</button>' +
          '</div>';
      }).join('');
      syncSql();
    }

    function syncSql() {
      var q = dsnCreateSQL();
      $('#d-sql').textContent = q || '—— 填表名和至少一个合法列名（字母或下划线开头）——';
      var pkN = dsn.rows.filter(function (r) { return r.pk && dsnId(r.name); }).length;
      $('#d-info').textContent = pkN > 1 ? '只能有一个主键列' : '';
    }

    $('#d-rows').addEventListener('input', function (ev) {
      var t = ev.target, i = +t.getAttribute('data-i'), f = t.getAttribute('data-f');
      if (isNaN(i) || !f || !dsn.rows[i]) return;
      dsn.rows[i][f] = (f === 'pk' || f === 'nn') ? t.checked : t.value;
      if (f === 'pk' && t.checked) {           // 主键单选：勾一个，其余取消
        dsn.rows.forEach(function (r, j) { if (j !== i) r.pk = false; });
        drawRows();
        return;
      }
      syncSql();
    });
    $('#d-rows').addEventListener('change', function (ev) {
      if (ev.target.tagName === 'SELECT') ev.target.dispatchEvent(new Event('input', { bubbles: true }));
    });
    $('#d-rows').addEventListener('click', function (ev) {
      var b = ev.target.closest ? ev.target.closest('[data-del]') : null;
      if (!b) return;
      var i = +b.getAttribute('data-del');
      if (dsn.rows.length <= 1) { toast('至少留一列', 'error'); return; }
      dsn.rows.splice(i, 1);
      drawRows();
    });

    bind('d-name', 'input', function () { dsn.table = $('#d-name').value; syncSql(); });
    bind('d-add', 'click', function () { dsn.rows.push({ name: '', type: 'TEXT', pk: false, nn: false, def: '' }); drawRows(); });
    bind('d-reset', 'click', function () {
      dsn.rows = [{ name: 'id', type: 'TEXT', pk: true, nn: false, def: '' }];
      dsn.table = ''; $('#d-name').value = ''; drawRows();
    });
    bind('d-run', 'click', async function () {
      var q = dsnCreateSQL();
      if (!q) { notice('DDL 还不完整：表名或列名不合法', 'error'); return; }
      if (dsn.rows.filter(function (r) { return r.pk; }).length > 1) { notice('只能有一个主键列', 'error'); return; }
      try {
        var t0 = performance.now();
        var r = await runDDL(q, dsn.table);
        var ms = Math.round(performance.now() - t0);
        $('#d-out').innerHTML = '<div class="notice ok">建表完成 · ' + ms + ' ms</div>' + renderResult(r);
        toast('表 ' + dsn.table + ' 已创建', 'ok');
        notice('');
        tableCache.schema = {};
        loadTables();
      } catch (e) {
        $('#d-out').innerHTML = '';
        notice(e.message, 'error');
      }
    });

    // ---- 改表区 ----
    function colsTable() {
      if (!dsn.cols.length) return '<p class="empty">这张表还没有列。</p>';
      return table(['列', '类型', '主键', '索引', '约束'], dsn.cols.map(function (c) {
        return '<tr><td class="mono">' + esc(c.column) + '</td><td class="mono">' + esc(c.type) + '</td>' +
          '<td>' + (c.key === 'PRI' ? pill('PRI', 'info') : '') + '</td>' +
          '<td class="mono">' + esc(c.index || '') + '</td>' +
          '<td class="mono">' + esc(c.constraints || '') + '</td></tr>';
      }));
    }

    function drawParams() {
      var op = dsn.op, host = $('#d-params');
      var colOpts = dsn.cols.map(function (c) {
        return '<option value="' + esc(c.column) + '">' + esc(c.column) + '</option>';
      }).join('');
      if (op === 'add') {
        host.innerHTML =
          '<div class="f"><label for="d-cn">列名</label><input id="d-cn" class="mono w150" autocomplete="off"></div>' +
          '<div class="f"><label for="d-ct">类型</label><select id="d-ct" class="mono w130">' +
          DESIGN_TYPES.map(function (t) { return '<option value="' + t + '"' + (t === 'TEXT' ? ' selected' : '') + '>' + t + '</option>'; }).join('') + '</select></div>' +
          '<div class="f"><label for="d-cd">默认值</label><input id="d-cd" class="mono w130" placeholder="可空" autocomplete="off"></div>' +
          '<label class="chk"><input type="checkbox" id="d-cnn">非空</label>';
      } else if (op === 'drop') {
        host.innerHTML = '<div class="f"><label for="d-dc">删掉哪列</label><select id="d-dc" class="mono w180">' + colOpts + '</select></div>';
      } else if (op === 'rename') {
        host.innerHTML = '<div class="f"><label for="d-rc">原列名</label><select id="d-rc" class="mono w180">' + colOpts + '</select></div>' +
          '<div class="f"><label for="d-rn">新列名</label><input id="d-rn" class="mono w150" autocomplete="off"></div>';
      } else if (op === 'index') {
        host.innerHTML = '<div class="f"><label for="d-in">索引名</label><input id="d-in" class="mono w150" placeholder="留空自动命名" autocomplete="off"></div>' +
          '<div class="f"><label for="d-ic">列（逗号分隔）</label><input id="d-ic" class="mono w220" placeholder="a,b" autocomplete="off"></div>';
      } else {
        host.innerHTML = '<div class="f"><label for="d-tn">新表名</label><input id="d-tn" class="mono w180" autocomplete="off"></div>';
      }
      host.oninput = syncASql;
      host.onchange = syncASql;
      syncASql();
    }

    function alterSQL() {
      var t = dsnId(dsn.sel), op = dsn.op;
      if (!t) return '';
      var g = function (id) { var el = document.getElementById(id); return el ? el.value.trim() : ''; };
      if (op === 'add') {
        var c = dsnId(g('d-cn'));
        if (!c) return '';
        return 'ALTER TABLE ' + t + ' ADD COLUMN ' + c + ' ' + g('d-ct') +
          dsnDefault(g('d-cd')) + (document.getElementById('d-cnn').checked ? ' NOT NULL' : '');
      }
      if (op === 'drop') {
        var dc = dsnId(g('d-dc'));
        return dc ? 'ALTER TABLE ' + t + ' DROP COLUMN ' + dc : '';
      }
      if (op === 'rename') {
        var rc = dsnId(g('d-rc')), rn = dsnId(g('d-rn'));
        return rc && rn ? 'ALTER TABLE ' + t + ' RENAME COLUMN ' + rc + ' TO ' + rn : '';
      }
      if (op === 'index') {
        var cols = g('d-ic').split(',').map(dsnId).filter(Boolean);
        if (!cols.length) return '';
        var name = dsnId(g('d-in'));
        return 'CREATE INDEX ' + (name ? name + ' ' : '') + 'ON ' + t + ' (' + cols.join(', ') + ')';
      }
      var tn = dsnId(g('d-tn'));
      return tn ? 'ALTER TABLE ' + t + ' RENAME TO ' + tn : '';
    }

    function syncASql() {
      var q = alterSQL();
      $('#d-asql').textContent = q || '—— 填完参数这里会给出完整语句 ——';
    }

    function fillTableSelect() {
      return sqlExec('SHOW TABLES').then(function (r) {
        var names = (r.rows || []).map(function (x) { return x[0]; });
        var sel = $('#d-t');
        sel.innerHTML = names.map(function (n) {
          return '<option value="' + esc(n) + '"' + (n === (dsn.sel || tableState.name) ? ' selected' : '') + '>' + esc(n) + '</option>';
        }).join('');
        if (!names.length) { $('#d-cols').innerHTML = '<p class="empty">还没有表，先用上面「新建表」建一张。</p>'; return; }
        dsn.sel = sel.value;
        return loadCols();
      });
    }

    function loadCols() {
      if (!dsn.sel) return Promise.resolve();
      return sqlExec('DESCRIBE ' + dsn.sel).then(function (d) {
        var cols = d.columns || [];
        dsn.cols = (d.rows || []).map(function (r) {
          var o = {};
          cols.forEach(function (c, i) { o[c] = r[i]; });
          return o;
        });
        $('#d-cols').innerHTML = '<div class="sub-head">' + esc(dsn.sel) + ' · ' + dsn.cols.length + ' 列</div>' + colsTable();
        drawParams();
      }).catch(function (e) {
        $('#d-cols').innerHTML = '<div class="notice error">' + esc(e.message) + '</div>';
      });
    }

    $('#d-t').onchange = function () { dsn.sel = $('#d-t').value; loadCols(); };
    $('#d-op').onchange = function () { dsn.op = $('#d-op').value; drawParams(); };
    bind('d-reload', 'click', function () { loadCols(); toast('结构已刷新', 'ok'); });

    bind('d-arun', 'click', async function () {
      var q = alterSQL();
      if (!q) { notice('参数不全：表名或列名不合法', 'error'); return; }
      if (dsn.op === 'drop' && !window.confirm('删列会丢掉该列所有值，执行 ' + q + '？')) return;
      try {
        var t0 = performance.now();
        var r = await runDDL(q, dsn.sel);
        var ms = Math.round(performance.now() - t0);
        $('#d-aout').innerHTML = '<div class="notice ok">已执行 · ' + ms + ' ms</div>' +
          '<pre class="mono">' + esc(q) + '</pre>' + renderResult(r);
        toast('改表完成', 'ok');
        notice('');
        tableCache.schema = {};
        if (dsn.op === 'rtable') { dsn.sel = dsnId($('#d-tn').value); }
        await fillTableSelect();
      } catch (e) {
        $('#d-aout').innerHTML = '';
        notice(e.message, 'error');
      }
    });

    bind('d-drop', 'click', async function () {
      var want = dsnId($('#d-dt').value);
      if (!want) { notice('先照抄表名再点删除', 'error'); return; }
      try {
        await runDDL('DROP TABLE ' + want, want);
        toast('表 ' + want + ' 已删除', 'ok');
        tableCache.schema = {};
        $('#d-dt').value = '';
        dsn.sel = '';
        await fillTableSelect();
      } catch (e) { notice(e.message, 'error'); }
    });

    function loadTables() { return fillTableSelect(); }

    $('#d-name').value = dsn.table;
    drawRows();
    drawParams();
    await fillTableSelect();
    // 浏览器的表单恢复会在脚本跑完之后把上次输入塞回来：以输入框为准再同步一次，
    // 否则会出现「框里写着表名、DDL 却说没填」这种自相矛盾的界面
    setTimeout(function () {
      var el = $('#d-name');
      if (!el) return;
      var v = el.value.trim();
      if (v !== dsn.table) { dsn.table = v; syncSql(); }
    }, 150);
  };

  // ---------- 文档 ----------
  //
  // 两条路径必须分开，因为存储语义不同：
  //   - SQL 表（SHOW TABLES 里能列出来的）：记录有 schema、索引、约束。读写一律走 SQL，
  //     否则 REST 写入的文档没有列，SQL 侧会读成 NULL，WHERE 也命不中索引（实测过）。
  //   - REST 原生表（没有 SQL schema 的表）：只有 id + JSON 文档，走 /v2/tables 端点。

  var tableCache = { names: [], schema: {} };

  function sqlLit(v) {
    if (v === null || v === undefined) return 'NULL';
    if (typeof v === 'number' && isFinite(v)) return String(v);
    if (typeof v === 'boolean') return v ? 'TRUE' : 'FALSE';
    var text = (typeof v === 'object') ? JSON.stringify(v) : String(v);
    return "'" + text.replace(/'/g, "''") + "'";
  }

  async function sqlSchema(name) {
    if (tableCache.schema[name]) return tableCache.schema[name];
    var d = await sqlExec('DESCRIBE ' + name);
    var cols = d.columns || [];
    var rows = (d.rows || []).map(function (r) {
      var o = {};
      cols.forEach(function (c, i) { o[c] = r[i]; });
      return o;
    });
    var pk = 'id';
    rows.forEach(function (r) { if (r.key === 'PRI') pk = r.column; });
    var sc = { pk: pk, cols: rows.map(function (r) { return r.column; }) };
    tableCache.schema[name] = sc;
    return sc;
  }

  function isSqlTable(name) {
    return tableCache.names.indexOf(name) >= 0;
  }

  views['data/records'] = async function () {
    var body = $('#view-body');
    body.innerHTML =
      '<section class="section">' +
      '<div class="bar">' +
      '<div class="f"><label for="r-table">表</label><input id="r-table" class="mono w170" list="r-tables" placeholder="orders"><datalist id="r-tables"></datalist></div>' +
      '<div class="f"><label for="r-prefix">id 前缀</label><input id="r-prefix" class="mono w130" placeholder="可选"></div>' +
      '<div class="f"><label for="r-order">排序</label><input id="r-order" class="mono w130" placeholder="id:desc"></div>' +
      '<div class="f"><label for="r-limit">limit</label><input id="r-limit" value="50" class="w84"></div>' +
      '<button id="r-go">查询</button>' +
      '<button class="ghost" id="r-more" disabled>下一段</button>' +
      '</div>' +
      '<p class="muted mt-8" id="r-mode"></p>' +
      '<div id="r-out" class="mt-16"><p class="empty">选一张表后查询。</p></div>' +
      '</section>' +

      '<section class="section"><div class="section-head"><h2>' + ic('edit') + '写入 / 编辑</h2>' +
      '<p id="w-hint">SQL 表按列填：主键已存在就是 UPDATE，否则 INSERT。REST 表没有 schema，用下面「高级：整条 JSON」。</p></div>' +
      '<div class="bar">' +
      '<div class="f"><label for="w-table">表</label><input id="w-table" class="mono w170"></div>' +
      '<div class="f"><label for="w-id">主键 / id</label><input id="w-id" class="mono w170" placeholder="o013"></div>' +
      '<div class="f"><label for="w-ttl">TTL 秒（仅 REST）</label><input id="w-ttl" class="w96" placeholder="可选"></div>' +
      '<button class="ghost" id="w-form">' + ic('grid') + '按列填</button>' +
      '<button id="w-put">' + ic('save') + '保存</button>' +
      '<button class="danger" id="w-del">' + ic('trash') + '删除该条</button>' +
      '</div>' +
      '<div id="w-fields" class="wform mt-16"><p class="empty">选一张表，这里会按它的列生成表单。</p></div>' +
      '<details class="mt-16"><summary class="muted">高级：整条 JSON</summary>' +
      '<div class="field mt-8"><textarea id="w-doc" class="mono" rows="5">{"title":"hello","tag":"rag"}</textarea></div>' +
      '</details>' +
      '<div id="w-out"></div></section>' +

      '<section class="section"><div class="section-head"><h2>单条</h2>' +
      '<p>点表格里的「查看」把服务端返回的完整内容贴在下面。</p></div>' +
      '<div id="r-detail"><p class="empty">还没有选中记录。</p></div></section>';

    var lastCursor = '';

    // 列定义缓存：DESCRIBE 的 type 是引擎规范化后的名字（text/int/decimal/bool/json…）
    var colCache = {};
    var wFormTable = '';
    async function describeCols(name) {
      if (colCache[name]) return colCache[name];
      var d = await sqlExec('DESCRIBE ' + name);
      var cs = d.columns || [];
      var rows = (d.rows || []).map(function (r) {
        var o = {};
        cs.forEach(function (c, i) { o[c] = r[i]; });
        return o;
      });
      colCache[name] = rows;
      return rows;
    }

    // 表单输入 → 引擎类型；转不成就在 errs 里说清楚是哪一列，不静默塞字符串
    function coerce(col, t, raw) {
      var k = String(t || '').toLowerCase();
      if (/^(int|bigint|smallint|serial)$/.test(k)) {
        if (!/^-?\d+$/.test(raw)) throw new Error(col + ' 要整数');
        return Number(raw);
      }
      if (/^(double|real|float|decimal|numeric|money)$/.test(k)) {
        if (!/^-?\d+(\.\d+)?([eE][-+]?\d+)?$/.test(raw)) throw new Error(col + ' 要数字');
        return Number(raw);
      }
      if (/^(bool|boolean)$/.test(k)) return raw === 'true';
      if (/^(json|jsonb)$/.test(k)) { try { return JSON.parse(raw); } catch (e) { return raw; } }
      return raw;
    }

    function wField(c) {
      var t = String(c.type || '').toLowerCase();
      var need = String(c.constraints || '').indexOf('NN') >= 0 || c.key === 'PRI';
      var attr = 'class="' + (t === 'json' || t === 'jsonb' ? 'mono' : 'mono') + '" data-col="' + esc(c.column) +
        '" data-type="' + esc(t) + '"';
      var label = '<label>' + esc(c.column) + ' <span class="muted">' + esc(c.type) + '</span>' +
        (c.key === 'PRI' ? pill('PRI', 'info') : '') + (need ? pill('必填', 'warn') : '') + '</label>';
      var body;
      if (/^(bool|boolean)$/.test(t)) {
        body = '<select ' + attr + '><option value="">—</option><option value="true">true</option><option value="false">false</option></select>';
      } else if (/^(json|jsonb)$/.test(t)) {
        body = '<textarea rows="2" ' + attr + ' placeholder="JSON"></textarea>';
      } else {
        body = '<input ' + attr + ' autocomplete="off" placeholder="' +
          (need ? '必填' : '留空=NULL') + '">';
      }
      return '<div class="wfield" data-for="' + esc(c.column) + '">' + label + body + '</div>';
    }

    // preset: 已有记录（编辑时），把服务端值填回表单
    async function renderWForm(name, preset) {
      var host = $('#w-fields');
      if (!host) return;
      if (!name) { host.innerHTML = '<p class="empty">先选表。</p>'; return; }
      if (!isSqlTable(name)) {
        host.innerHTML = '<p class="muted">REST 表没有列定义，写入请用下面「高级：整条 JSON」。</p>';
        return;
      }
      try {
        var cols = await describeCols(name);
        if (!cols.length) { host.innerHTML = '<p class="empty">这张表没有列。</p>'; return; }
        wFormTable = name;
        host.innerHTML = cols.map(wField).join('');
        if (preset) {
          cols.forEach(function (c) {
            var el = host.querySelector('[data-col="' + c.column.replace(/"/g, '\\"') + '"]');
            if (!el) return;
            var v = preset[c.column];
            if (v === null || v === undefined) return;
            el.value = typeof v === 'object' ? JSON.stringify(v) : String(v);
          });
        }
      } catch (e) {
        host.innerHTML = '<div class="notice error">' + esc(e.message) + '</div>';
      }
    }

    function formDoc() {
      var doc = {}, errs = [];
      $all('#w-fields [data-col]').forEach(function (el) {
        var raw = el.value;
        if (raw === '') return;
        try { doc[el.getAttribute('data-col')] = coerce(el.getAttribute('data-col'), el.getAttribute('data-type'), raw); }
        catch (e) { errs.push(e.message); }
      });
      return { doc: doc, errs: errs };
    }

    async function fillTables() {
      try {
        var r = await sqlExec('SHOW TABLES');
        tableCache.names = (r.rows || []).map(function (x) { return x[0]; });
        $('#r-tables').innerHTML = tableCache.names.map(function (n) {
          return '<option value="' + esc(n) + '">';
        }).join('');
        if (!val('r-table') && tableCache.names.length) {
          $('#r-table').value = tableCache.names[0];
          $('#w-table').value = tableCache.names[0];
        }
      } catch (e) { /* 没 read 权限也可以手填表名走 REST 路径 */ }
    }

    function docBrief(doc) {
      var s;
      try { s = JSON.stringify(doc); } catch (e) { s = String(doc); }
      s = s || '';
      return s.length > 180 ? s.slice(0, 180) + '…' : s;
    }

    // 按列渲染一行 SQL 结果；操作按钮挂在主键值上
    function sqlRow(cells, cols, pkVal) {
      return '<tr>' + cells.map(function (c) {
        var s = c === null ? 'NULL' : (typeof c === 'object' ? JSON.stringify(c) : String(c));
        var cls = 'mono' + (c === null ? ' muted' : '');
        return '<td class="' + cls + '">' + esc(s.length > 240 ? s.slice(0, 240) + '…' : s) + '</td>';
      }).join('') +
        '<td class="nowrap"><button class="rowbtn" data-view="' + esc(pkVal) + '">查看</button> ' +
        '<button class="rowbtn" data-edit="' + esc(pkVal) + '">编辑</button> ' +
        '<button class="rowbtn" data-del="' + esc(pkVal) + '">删除</button></td></tr>';
    }

    function bindRowActions(name, isSql, pk, after) {
      $all('#r-out [data-view]').forEach(function (b) {
        b.onclick = async function () {
          var id = b.getAttribute('data-view');
          try {
            var one;
            if (isSql) {
              var r = await sqlExec('SELECT * FROM ' + name + ' WHERE ' + pk + ' = ' + sqlLit(id) + ' LIMIT 1');
              one = { columns: r.columns, rows: r.rows };
            } else {
              one = await api('/v2/tables/' + encodeURIComponent(name) + '/records/' + encodeURIComponent(id));
            }
            $('#r-detail').innerHTML = '<p class="muted mono">' + esc(name + ' / ' + id) + '</p>' +
              '<pre class="mono">' + esc(pretty(one)) + '</pre>';
          } catch (e) { notice(e.message, 'error'); }
        };
      });
      $all('#r-out [data-edit]').forEach(function (b) {
        b.onclick = async function () {
          var id = b.getAttribute('data-edit');
          $('#w-table').value = name;
          $('#w-id').value = id;
          var obj = {};
          try {
            if (isSql) {
              var r = await sqlExec('SELECT * FROM ' + name + ' WHERE ' + pk + ' = ' + sqlLit(id) + ' LIMIT 1');
              var row = (r.rows || [])[0] || [];
              (r.columns || []).forEach(function (c, i) { obj[c] = row[i]; });
            } else {
              var rec = (after.records || []).filter(function (x) { return x.id === id; })[0];
              obj = rec ? rec.doc : {};
            }
            $('#w-doc').value = pretty(obj);
            await renderWForm(name, obj);
          } catch (e) { notice(e.message, 'error'); }
          var host = $('#w-fields');
          (host && host.querySelector('[data-col]') ? host : $('#w-doc')).scrollIntoView({ block: 'center' });
        };
      });
      $all('#r-out [data-del]').forEach(function (b) {
        b.onclick = async function () {
          var id = b.getAttribute('data-del');
          if (!window.confirm('删除 ' + name + ' / ' + id + '？不可回滚。')) return;
          try {
            if (isSql) {
              var r = await sqlExec('DELETE FROM ' + name + ' WHERE ' + pk + ' = ' + sqlLit(id));
              toast('已删除 ' + (r.affected || 0) + ' 行', 'ok');
            } else {
              var rr = await api('/v2/tables/' + encodeURIComponent(name) + '/records/' + encodeURIComponent(id), { method: 'DELETE' });
              toast('已删除，ts=' + rr.ts, 'ok');
            }
            load('');
          } catch (e) { notice(e.message, 'error'); }
        };
      });
    }

    async function load(after) {
      var name = val('r-table');
      if (!name) { notice('先填表名', 'error'); return; }
      $('#w-table').value = name;
      if (wFormTable !== name) renderWForm(name, null);
      var out = $('#r-out');
      out.innerHTML = '<p class="empty">读取中…</p>';
      var isSql = isSqlTable(name);
      try {
        if (isSql) {
          var sc = await sqlSchema(name);
          var limit = parseInt(val('r-limit'), 10) || 50;
          var order = val('r-order');           // 形如 id:desc / status:asc
          var field = sc.pk, desc = order === '' ? false : /:desc$/.test(order);
          if (order) {
            field = order.split(':')[0] || sc.pk;
            if (/:asc$/.test(order)) desc = false;
          }
          var where = [];
          var prefix = val('r-prefix');
          if (prefix) where.push(field + " LIKE " + sqlLit(prefix + '%'));
          // 游标只对主键排序有意义：非主键排序时 LIMIT 边界与主键无关，不能拿 pk 当游标
          var cursorOK = field === sc.pk;
          if (after && cursorOK) where.push(field + (desc ? ' < ' : ' > ') + sqlLit(after));
          var q = 'SELECT * FROM ' + name +
            (where.length ? ' WHERE ' + where.join(' AND ') : '') +
            ' ORDER BY ' + field + (desc ? ' DESC' : ' ASC') +
            ' LIMIT ' + limit;
          var t0 = performance.now();
          var r = await sqlExec(q);
          var cols = r.columns || [];
          var rows = (r.rows || []).map(function (cells) {
            var pkVal = '';
            cols.forEach(function (c, i) { if (c === sc.pk) pkVal = cells[i]; });
            return sqlRow(cells, cols, pkVal);
          });
          var ms = Math.round(performance.now() - t0);
          $('#r-mode').innerHTML = 'SQL 表 · 主键 <code>' + esc(sc.pk) + '</code> · ' +
            (cursorOK ? '可按主键翻页' : '按非主键列排序时不支持翻页，请用 SQL 台加条件') +
            ' · ' + ms + ' ms';
          out.innerHTML = '<p class="muted">' + rows.length + ' 行' + (rows.length === limit ? '（可能还有更多）' : '') + '</p>' +
            table(cols.concat(['操作']), rows, { tall: true, empty: '这张表还没有记录。' });
          lastCursor = rows.length ? (function () {
            var cells = (r.rows || [])[rows.length - 1] || [];
            var v = '';
            cols.forEach(function (c, i) { if (c === sc.pk) v = cells[i]; });
            return v;
          })() : '';
          $('#r-more').disabled = !cursorOK || rows.length < limit;
          $('#r-more').onclick = function () { if (lastCursor) load(lastCursor); };
          bindRowActions(name, true, sc.pk, r);
        } else {
          var qs = new URLSearchParams();
          if (val('r-prefix')) qs.set('prefix', val('r-prefix'));
          if (val('r-order')) qs.set('order', val('r-order'));
          qs.set('limit', val('r-limit') || '50');
          if (after) qs.set('after', after);
          var res = await api('/v2/tables/' + encodeURIComponent(name) + '/records?' + qs.toString());
          var recs = res.records || [];
          $('#r-mode').innerHTML = 'REST 表（无 SQL schema）· 走 <code>/v2/tables</code>';
          var trs = recs.map(function (x) {
            return '<tr><td class="mono nowrap">' + esc(x.id) + '</td>' +
              '<td class="num nowrap">' + esc(x.ts || '—') + '</td>' +
              '<td><span class="doc">' + esc(docBrief(x.doc)) + '</span></td>' +
              '<td class="nowrap"><button class="rowbtn" data-view="' + esc(x.id) + '">查看</button> ' +
              '<button class="rowbtn" data-edit="' + esc(x.id) + '">编辑</button> ' +
              '<button class="rowbtn" data-del="' + esc(x.id) + '">删除</button></td></tr>';
          });
          out.innerHTML = '<p class="muted">' + recs.length + ' 条' + (res.has_more ? '（还有更多）' : '') + '</p>' +
            table(['id', { label: 'ts', cls: 'num' }, '文档', '操作'], trs, { tall: true, stretch: 2, empty: '这张表还没有记录。' });
          $('#r-more').disabled = !res.has_more;
          $('#r-more').onclick = function () { if (res.next) load(res.next); };
          bindRowActions(name, false, 'id', res);
        }
        notice('');
      } catch (e) {
        out.innerHTML = '<div class="notice error">' + esc(e.message) + '</div>';
        if (!isSql) {
          out.innerHTML += '<p class="empty">带行/列策略的 Key 访问 REST 列表会被拒（policy_requires_sql），改到 SQL 台用 SELECT。</p>';
        }
      }
    }

    bind('r-go', 'click', function () { load(''); });

    bind('w-form', 'click', function () {
      var name = val('w-table') || val('r-table');
      if (!name) { notice('先填表名', 'error'); return; }
      renderWForm(name, null).then(function () { toast('表单已按列重建', 'ok'); });
    });

    bind('w-table', 'change', function () {
      var name = val('w-table');
      if (name && name !== wFormTable) renderWForm(name, null);
    });

    bind('w-put', 'click', async function () {
      var name = val('w-table') || val('r-table');
      var id = val('w-id');
      if (!name) { notice('填表名', 'error'); return; }
      var doc;
      var fieldHost = $('#w-fields');
      var useForm = isSqlTable(name) && fieldHost && fieldHost.querySelector('[data-col]');
      if (useForm) {
        var fd = formDoc();
        if (fd.errs.length) { notice(fd.errs.join('；'), 'error'); return; }
        if (!Object.keys(fd.doc).length) { notice('表单还是空的，填至少一列', 'error'); return; }
        doc = fd.doc;
      } else {
        try { doc = JSON.parse($('#w-doc').value); }
        catch (e) { notice('文档不是合法 JSON', 'error'); return; }
      }
      try {
        if (isSqlTable(name)) {
          var sc = await sqlSchema(name);
          var cols = [], vals = [];
          Object.keys(doc).forEach(function (k) {
            if (k === sc.pk) return;             // 主键单独处理，避免与 id 输入框冲突
            cols.push(k); vals.push(sqlLit(doc[k]));
          });
          var pkVal = doc[sc.pk] != null ? doc[sc.pk] : id;
          if (!pkVal) { notice('SQL 表要给主键值（填 JSON 里的 ' + sc.pk + ' 或用 id 输入框）', 'error'); return; }
          var exists = await sqlExec('SELECT ' + sc.pk + ' FROM ' + name + ' WHERE ' + sc.pk + ' = ' + sqlLit(pkVal) + ' LIMIT 1');
          var existsRow = (exists.rows || []).length > 0;
          var r;
          if (existsRow) {
            if (!cols.length) { notice('没有要更新的列', 'error'); return; }
            var sets = cols.map(function (c, i) { return c + ' = ' + vals[i]; });
            r = await sqlExec('UPDATE ' + name + ' SET ' + sets.join(', ') + ' WHERE ' + sc.pk + ' = ' + sqlLit(pkVal));
            toast('已更新 ' + (r.affected || 0) + ' 行', 'ok');
          } else {
            if (cols.indexOf(sc.pk) < 0) { cols.unshift(sc.pk); vals.unshift(sqlLit(pkVal)); }
            r = await sqlExec('INSERT INTO ' + name + ' (' + cols.join(', ') + ') VALUES (' + vals.join(', ') + ')');
            toast('已插入 ' + (r.affected || 1) + ' 行', 'ok');
          }
          $('#w-out').innerHTML = '<p class="muted mono">' + esc(r.tag || '已执行') +
            (r.affected != null ? ' · 影响 ' + r.affected + ' 行' : '') + '</p>';
        } else {
          if (!id) { notice('REST 表要填 id', 'error'); return; }
          var qs = new URLSearchParams();
          if (val('w-ttl')) qs.set('ttl', val('w-ttl'));
          var rr = await api('/v2/tables/' + encodeURIComponent(name) + '/records/' + encodeURIComponent(id) +
            (qs.toString() ? '?' + qs.toString() : ''), { method: 'PUT', body: doc });
          toast('写入成功，ts=' + rr.ts, 'ok');
          $('#w-out').innerHTML = '<pre class="mono">' + esc(pretty(rr)) + '</pre>';
        }
        if (name === val('r-table')) load('');
      } catch (e) { notice(e.message, 'error'); }
    });

    bind('w-del', 'click', async function () {
      var name = val('w-table') || val('r-table');
      var id = val('w-id');
      if (!name || !id) { notice('表和主键都要填', 'error'); return; }
      if (!window.confirm('删除 ' + name + ' / ' + id + '？不可回滚。')) return;
      try {
        if (isSqlTable(name)) {
          var sc = await sqlSchema(name);
          var r = await sqlExec('DELETE FROM ' + name + ' WHERE ' + sc.pk + ' = ' + sqlLit(id));
          toast('已删除 ' + (r.affected || 0) + ' 行', 'ok');
        } else {
          var rr = await api('/v2/tables/' + encodeURIComponent(name) + '/records/' + encodeURIComponent(id), { method: 'DELETE' });
          toast('已删除，ts=' + rr.ts, 'ok');
        }
        load('');
      } catch (e) { notice(e.message, 'error'); }
    });

    await fillTables();
    if (val('r-table')) load('');
    renderWForm(val('w-table'), null);
  };

  // ---------- 向量 ----------

  views['data/vectors'] = function () {
    var body = $('#view-body');
    body.innerHTML =
      '<section class="section"><div class="section-head"><h2>集合</h2>' +
      '<p>段数与墓碑长期不降说明该 compact 了；compact 会重建段并清掉已删条目。</p></div>' +
      '<div id="v-cols"><p class="empty">读取中…</p></div>' +
      '<div class="bar mt-16">' +
      '<div class="f"><label for="c-name">集合名</label><input id="c-name" class="mono w150" placeholder="demo"></div>' +
      '<div class="f"><label for="c-dim">维度</label><input class="w84" id="c-dim" placeholder="64"></div>' +
      '<div class="f"><label for="c-metric">度量</label><select class="w110" id="c-metric"><option value="cosine">cosine</option><option value="l2">l2</option></select></div>' +
      '<button id="c-create">新建</button>' +
      '</div></section>' +

      '<section class="section"><div class="section-head"><h2>写入 / 删除</h2></div>' +
      '<div class="bar">' +
      '<div class="f"><label for="u-coll">集合</label><input id="u-coll" class="mono w150"></div>' +
      '<div class="f"><label for="u-id">向量 id</label><input id="u-id" class="mono w150"></div>' +
      '<button id="u-put">写入</button><button class="danger" id="u-del">删除</button>' +
      '</div>' +
      '<div class="field mt-16"><label for="u-vec">向量（逗号或空格分隔）</label><input id="u-vec" class="mono" placeholder="0.1,0.2,0.3"></div>' +
      '<div class="field"><label for="u-meta">元数据 JSON（可选）</label><input id="u-meta" class="mono" placeholder="{&quot;src&quot;:&quot;doc-1&quot;}"></div>' +
      '</section>' +

      '<section class="section"><div class="section-head"><h2>检索</h2></div>' +
      '<div class="bar">' +
      '<div class="f"><label for="s-coll">集合</label><input id="s-coll" class="mono w150"></div>' +
      '<div class="f"><label for="s-k">k</label><input class="w80" id="s-k" value="10"></div>' +
      '<div class="f"><label for="s-ef">ef（可选）</label><input class="w100" id="s-ef" placeholder="默认"></div>' +
      '<button id="s-run">检索</button>' +
      '</div>' +
      '<div class="field mt-16"><label for="s-vec">查询向量</label><input id="s-vec" class="mono" placeholder="0.1,0.2,0.3"></div>' +
      '<div id="s-out" class="mt-16"></div></section>';

    function parseVec(text) {
      return String(text || '').split(/[\s,]+/).filter(Boolean).map(Number);
    }

    async function loadCollections() {
      var host = $('#v-cols');
      try {
        var res = await api('/v2/collections');
        var cols = res.collections || [];
        host.innerHTML = table(['集合', '维度', '度量', { label: '向量数', cls: 'num' }, '操作'],
          cols.map(function (c) {
            return '<tr><td class="mono">' + esc(c.name) + '</td><td class="num">' + esc(c.dim) + '</td>' +
              '<td>' + esc(c.metric) + '</td><td class="num">' + esc(fmtNum(c.count)) + '</td>' +
              '<td class="nowrap"><button class="rowbtn" data-stats="' + esc(c.name) + '">统计</button> ' +
              '<button class="rowbtn" data-compact="' + esc(c.name) + '">compact</button></td></tr>';
          }), { empty: '还没有集合。' });
        $all('#v-cols [data-stats]').forEach(function (b) {
          b.onclick = async function () {
            var n = b.getAttribute('data-stats');
            try {
              var s = await api('/v2/collections/' + encodeURIComponent(n) + '/stats');
              toast('段 ' + (s.segments != null ? s.segments : '?') + ' · 活条目 ' + (s.live != null ? s.live : '?'), 'ok');
              alert(pretty(s));
            } catch (e) { notice(e.message, 'error'); }
          };
        });
        $all('#v-cols [data-compact]').forEach(function (b) {
          b.onclick = async function () {
            var n = b.getAttribute('data-compact');
            if (!window.confirm('重建集合 ' + n + ' 的段？检索期间会有短暂重建开销。')) return;
            try {
              await api('/v2/collections/' + encodeURIComponent(n) + '/compact', { method: 'POST' });
              toast('已 compact', 'ok');
              loadCollections();
            } catch (e) { notice(e.message, 'error'); }
          };
        });
      } catch (e) {
        host.innerHTML = '<div class="notice error">' + esc(e.message) + '</div>';
      }
    }

    bind('c-create', 'click', async function () {
      var name = val('c-name'), dim = parseInt(val('c-dim'), 10);
      if (!name || !dim) { notice('集合名与维度都要填', 'error'); return; }
      try {
        await api('/v2/collections', { method: 'POST', body: { name: name, dim: dim, metric: val('c-metric') } });
        toast('集合已创建', 'ok');
        $('#u-coll').value = name; $('#s-coll').value = name;
        loadCollections();
      } catch (e) { notice(e.message, 'error'); }
    });

    bind('u-put', 'click', async function () {
      var coll = val('u-coll'), id = val('u-id');
      if (!coll || !id) { notice('集合与 id 都要填', 'error'); return; }
      var v = parseVec(val('u-vec'));
      if (!v.length) { notice('向量不能为空', 'error'); return; }
      var b = { vector: v };
      var meta = val('u-meta');
      if (meta) {
        try { b.metadata = JSON.parse(meta); }
        catch (e) { notice('元数据不是合法 JSON', 'error'); return; }
      }
      try {
        var r = await api('/v2/collections/' + encodeURIComponent(coll) + '/vectors/' + encodeURIComponent(id),
          { method: 'PUT', body: b });
        toast('已写入，ts=' + r.ts, 'ok');
        loadCollections();
      } catch (e) { notice(e.message, 'error'); }
    });

    bind('u-del', 'click', async function () {
      var coll = val('u-coll'), id = val('u-id');
      if (!coll || !id) { notice('集合与 id 都要填', 'error'); return; }
      if (!window.confirm('删除向量 ' + coll + ' / ' + id + '？')) return;
      try {
        await api('/v2/collections/' + encodeURIComponent(coll) + '/vectors/' + encodeURIComponent(id), { method: 'DELETE' });
        toast('已删除', 'ok');
        loadCollections();
      } catch (e) { notice(e.message, 'error'); }
    });

    bind('s-run', 'click', async function () {
      var coll = val('s-coll');
      if (!coll) { notice('填集合名', 'error'); return; }
      var b = { vector: parseVec(val('s-vec')), k: parseInt(val('s-k'), 10) || 10 };
      var ef = parseInt(val('s-ef'), 10);
      if (ef) b.ef = ef;
      try {
        var res = await api('/v2/collections/' + encodeURIComponent(coll) + '/search', { method: 'POST', body: b });
        var hits = res.hits || [];
        $('#s-out').innerHTML = '<p class="muted">' + hits.length + ' 条结果，耗时 ' + esc(res.took_ms) + ' ms</p>' +
          table(['id', { label: 'distance', cls: 'num' }, 'metadata'], hits.map(function (h) {
            return '<tr><td class="mono">' + esc(h.id) + '</td><td class="num">' + esc(h.distance) +
              '</td><td class="mono wrap">' + esc(JSON.stringify(h.metadata || null)) + '</td></tr>';
          }), { empty: '没有命中。' });
      } catch (e) { notice(e.message, 'error'); }
    });

    loadCollections();
  };

  // ---------- 密钥 ----------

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

  views['security/keys'] = function () {
    var body = $('#view-body');
    body.innerHTML =
      '<section class="section"><div class="section-head"><h2>签发</h2>' +
      '<p>表白名单留空 = 全库；DDL 默认只给 admin，勾了才给这把 Key 建表/删表的权限。</p></div>' +
      '<div class="bar">' +
      '<div class="f"><label for="k-name">名称</label><input class="w150" id="k-name" placeholder="console"></div>' +
      '<div class="f"><label for="k-scope">作用域</label><select class="w110" id="k-scope">' +
      '<option value="read">read</option><option value="write">write</option><option value="admin">admin</option></select></div>' +
      '<div class="f"><label for="k-tables">允许的表</label><input id="k-tables" class="mono w220" placeholder="逗号分隔，留空=全库"></div>' +
      '<div class="f"><label for="k-ttl">有效期</label><input class="w100" id="k-ttl" placeholder="720h"></div>' +
      '<label class="pb8"><input type="checkbox" id="k-ddl"> 允许 DDL</label>' +
      '<button id="k-issue">签发</button>' +
      '</div>' +
      '<div class="sub-head">访问策略（可选）</div>' +
      '<div class="field"><label for="k-row">行规则（; 分隔）</label>' +
      '<input id="k-row" class="mono" placeholder="orders.tenant=acme; orders.amount>=1000; docs=dept = 3 OR owner = \'me\'"></div>' +
      '<div class="field"><label for="k-hide">隐藏列（选中即 403）</label>' +
      '<input id="k-hide" class="mono" placeholder="orders.card_no, orders.phone"></div>' +
      '<div class="field"><label for="k-mask">掩码列（只能原样投影）</label>' +
      '<input id="k-mask" class="mono" placeholder="orders.card_no=last4, orders.email=email, orders.mobile=keep:3"></div>' +
      '<p class="muted">行规则按「与」叠加；表达式写 <code>表=条件</code>，可跨列、可调函数、可带 IN (SELECT ...)。' +
      '掩码算法：full / last4 / email / hash / keep:N / tail:N / pattern:xxxx-****。</p>' +
      '<div id="k-out" class="mt-16"></div></section>' +

      '<section class="section"><div class="section-head"><h2>现有密钥</h2></div>' +
      '<div class="stats" id="k-count"><div class="stat"><div class="k">API Key</div><div class="v">—</div></div></div>' +
      '<div id="k-list" class="mt-16"></div></section>';

    async function loadKeys() {
      var list = $('#k-list');
      try {
        var res = await api('/v2/keys');
        $('#k-count').innerHTML = statCell('API Key', fmtNum(res.count)) +
          statCell('管理员 Key', fmtNum((res.keys || []).filter(function (k) { return k.scope === 'admin'; }).length)) +
          statCell('带策略', fmtNum((res.keys || []).filter(function (k) { return k.policy_rows || k.policy_cols; }).length));
        var keys = res.keys || [];
        list.innerHTML = table(['指纹', '名字', '作用域', '表', 'DDL', '策略', '属主', '过期', '操作'],
          keys.map(function (k) {
            var exp = k.expires ? new Date(k.expires * 1000).toISOString().slice(0, 10) : '永久';
            if (k.expired) exp = '已过期';
            return '<tr><td class="mono nowrap">' + esc(k.fingerprint) + '</td><td>' + esc(k.name) + '</td>' +
              '<td>' + pill(k.scope, k.scope === 'admin' ? 'info' : '') + '</td>' +
              '<td class="mono">' + esc((k.tables && k.tables.length) ? k.tables.join(', ') : '全库') + '</td>' +
              '<td>' + (k.allow_ddl ? '是' : '') + '</td>' +
              '<td>' + esc(policyLabel(k)) + '</td>' +
              '<td>' + esc(k.owner || '') + '</td>' +
              '<td class="nowrap">' + (k.expired ? pill(exp, 'warn') : esc(exp)) + '</td>' +
              '<td><button class="rowbtn" data-revoke="' + esc(k.fingerprint) + '">吊销</button></td></tr>';
          }), { stretch: 3, empty: '还没有密钥。' });
        $all('#k-list [data-revoke]').forEach(function (b) {
          b.onclick = async function () {
            var fp = b.getAttribute('data-revoke');
            if (!window.confirm('吊销指纹 ' + fp + ' 的密钥？用它的一切客户端会立刻 401。')) return;
            try {
              await api('/v2/keys/' + encodeURIComponent(fp), { method: 'DELETE' });
              toast('已吊销 ' + fp, 'ok');
              loadKeys();
            } catch (e) { notice(e.message, 'error'); }
          };
        });
      } catch (e) {
        list.innerHTML = '<div class="notice error">需要 admin 权限：' + esc(e.message) + '</div>';
      }
    }

    bind('k-issue', 'click', async function () {
      var name = val('k-name') || 'console';
      var b = { name: name, scope: val('k-scope'), allow_ddl: $('#k-ddl').checked };
      var tabs = val('k-tables').split(',').map(function (t) { return t.trim(); }).filter(Boolean);
      if (tabs.length) b.tables = tabs;
      var pol;
      try {
        pol = buildPolicyFromUI(val('k-row'), val('k-hide'), val('k-mask'));
      } catch (e) { notice(e.message, 'error'); return; }
      if (pol) b.policy = pol;
      var ttl = val('k-ttl');
      if (ttl) {
        var m = ttl.match(/^(\d+)([smhd])$/);
        if (!m) { notice('有效期写成 30m / 24h / 720h 这种形式', 'error'); return; }
        var mult = { s: 1, m: 60, h: 3600, d: 86400 }[m[2]];
        b.ttl_seconds = parseInt(m[1], 10) * mult;
      }
      try {
        var r = await api('/v2/keys', { method: 'POST', body: b });
        $('#k-out').innerHTML =
          '<div class="notice ok">新密钥只在这一次返回，关掉就找不回来。</div>' +
          '<pre class="mono">' + esc(r.key) + '</pre>' +
          kv('指纹', r.fingerprint, true) + kv('作用域', r.scope) +
          kv('表', (r.tables && r.tables.length) ? r.tables.join(', ') : '全库') +
          kv('DDL', r.allow_ddl ? '允许' : '不允许') +
          kv('策略', policyLabel(r));
        loadKeys();
      } catch (e) { notice(e.message, 'error'); }
    });

    loadKeys();
  };

  // ---------- 账户 ----------

  views['security/users'] = async function () {
    var body = $('#view-body');
    body.innerHTML =
      '<section class="section"><div class="section-head"><h2>当前身份</h2></div>' +
      '<div id="u-me"><p class="empty">读取中…</p></div></section>' +

      '<section class="section"><div class="section-head"><h2>改我自己的密码</h2>' +
      '<p>改密会作废该账户名下所有会话（含当前这把），改完要重新登录。</p></div>' +
      '<div class="bar">' +
      '<div class="f"><label for="u-old">当前密码</label><input class="input-narrow" id="u-old" type="password"></div>' +
      '<div class="f"><label for="u-new">新密码（≥8 位）</label><input class="input-narrow" id="u-new" type="password"></div>' +
      '<button id="u-self">改密</button>' +
      '</div></section>' +

      '<section class="section"><div class="section-head"><h2>新建账户</h2>' +
      '<p>新建的账户用一次性密码，对方首次登录后必须先改密，其它接口在改密前被拒。</p></div>' +
      '<div class="bar">' +
      '<div class="f"><label for="u-name">用户名</label><input class="input-narrow w150" id="u-name"></div>' +
      '<div class="f"><label for="u-pass">初始密码</label><input class="input-narrow" id="u-pass" type="password"></div>' +
      '<div class="f"><label for="u-scope2">作用域</label><select class="w110" id="u-scope2">' +
      '<option value="read">read</option><option value="write" selected>write</option><option value="admin">admin</option></select></div>' +
      '<button id="u-add">创建</button>' +
      '</div></section>' +

      '<section class="section"><div class="section-head"><h2>账户列表</h2></div>' +
      '<div id="u-list"><p class="empty">读取中…</p></div></section>';

    try {
      var me = await api('/v2/auth/me');
      state.me = me;
      renderCred();
      $('#u-me').innerHTML =
        kv('名称', me.name) + kv('角色', me.scope) +
        kv('类型', me.owner ? '账户登录（' + me.owner + '）' : 'API Key') +
        (me.expires_in ? kv('剩余有效期', Math.max(0, Math.round(me.expires_in / 60)) + ' 分钟') : '') +
        (me.must_change ? '<div class="notice warn">这是管理员发的一次性密码，先在本页改密。</div>' : '');
    } catch (e) {
      $('#u-me').innerHTML = '<p class="empty">未登录或凭据无效：' + esc(e.message) + '</p>';
    }

    bind('u-self', 'click', async function () {
      try {
        await api('/v2/auth/password', { method: 'POST', body: { old_password: $('#u-old').value, new_password: $('#u-new').value } });
        state.token = '';
        localStorage.removeItem(TOKEN_KEY);
        renderCred();
        toast('密码已改，旧会话全部作废，请重新登录', 'ok');
        views['security/users']();
      } catch (e) { notice(e.message, 'error'); }
    });

    bind('u-add', 'click', async function () {
      var name = val('u-name'), pw = $('#u-pass').value;
      try {
        await api('/v2/users', { method: 'POST', body: { username: name, password: pw, scope: val('u-scope2') } });
        toast('账户 ' + name + ' 已创建', 'ok');
        views['security/users']();
      } catch (e) { notice(e.message, 'error'); }
    });

    var list = $('#u-list');
    try {
      var res = await api('/v2/users');
      list.innerHTML = table(['用户名', '角色', '待改密', '操作'], (res.users || []).map(function (u) {
        return '<tr><td class="mono">' + esc(u.username) + '</td>' +
          '<td>' + pill(u.scope, u.scope === 'admin' ? 'info' : '') + '</td>' +
          '<td>' + (u.must_change ? pill('是', 'warn') : '') + '</td>' +
          '<td class="nowrap"><button class="rowbtn" data-reset="' + esc(u.username) + '">重置密码</button> ' +
          '<button class="rowbtn" data-del="' + esc(u.username) + '">删除</button></td></tr>';
      }), { empty: '还没有账户。' });

      $all('#u-list [data-reset]').forEach(function (b) {
        b.onclick = async function () {
          var name = b.getAttribute('data-reset');
          var pw = window.prompt('给 ' + name + ' 设置新密码（≥8 位），对方下次登录必须改：');
          if (!pw) return;
          try {
            await api('/v2/users/' + encodeURIComponent(name) + '/password',
              { method: 'POST', body: { password: pw, must_change: true } });
            toast('已重置，该账户所有会话已作废', 'ok');
          } catch (e) { notice(e.message, 'error'); }
        };
      });
      $all('#u-list [data-del]').forEach(function (b) {
        b.onclick = async function () {
          var name = b.getAttribute('data-del');
          if (!window.confirm('删除账户 ' + name + '？它的会话会立即作废。')) return;
          try {
            await api('/v2/users/' + encodeURIComponent(name), { method: 'DELETE' });
            toast('账户 ' + name + ' 已删除', 'ok');
            views['security/users']();
          } catch (e) { notice(e.message, 'error'); }
        };
      });
    } catch (e) {
      list.innerHTML = '<div class="notice error">需要 admin 权限：' + esc(e.message) + '</div>';
    }
  };

  // ---------- 备份与恢复 ----------
  //
  // 三条链路都真在服务端跑：
  //   GET  /v2/admin/snapshots      遍历 -backup-root，磁盘统计大小（不猜）
  //   POST /v2/admin/snapshot/verify 还原到临时目录、真读一遍、删掉临时目录
  //   POST /v2/admin/restore         还原到 -restore-root/<name>，产出切换命令
  // 恢复不做就地覆盖：进程正打开自己的目录，就地写会把服务写坏。产出新目录 + 命令，
  // 让「切过去」和「回退」都只是 mv 一次。

  views['ops/backup'] = function () {
    var body = $('#view-body');
    body.innerHTML =
      '<section class="section"><div class="section-head"><h2>' + ic('camera') + '出一份快照</h2>' +
      '<p>在线快照不阻塞写入；label 只允许字母数字与 <code>.</code> <code>_</code> <code>-</code>，同名目录已存在时服务端拒绝覆盖。</p></div>' +
      '<div class="bar">' +
      '<div class="f"><label for="b-label">label</label><input id="b-label" class="mono w220" placeholder="留空=UTC 时间戳" autocomplete="off"></div>' +
      '<button id="b-run">' + ic('camera') + '创建快照</button>' +
      '<button class="ghost" id="b-refresh">' + ic('refresh') + '刷新列表</button>' +
      '</div>' +
      '<div id="b-out" class="mt-16"></div></section>' +

      '<section class="section"><div class="section-head"><h2>' + ic('history') + '历史快照</h2>' +
      '<p>列表由服务端遍历 <code>-backup-root</code> 得出，大小按磁盘实际文件统计。<code>valid</code> 只是快照清单自校验，' +
      '要确认「这份备份真能读出来」必须跑一次校验。</p></div>' +
      '<div id="b-list"><p class="empty pad12">读取中…</p></div>' +
      '<div id="b-vout" class="mt-16"></div></section>' +

      '<section class="section"><div class="section-head"><h2>' + ic('download') + '恢复</h2>' +
      '<p>恢复把快照还原到 <strong>新目录</strong>，不动正在服务的目录，最后把切换与回退命令给你。' +
      '整个过程只读旧目录，写失败会删掉半成品，不会留下半个库。</p></div>' +
      '<div class="bar">' +
      '<div class="f"><label for="b-rlabel">快照 label</label><input id="b-rlabel" class="mono w220" placeholder="选中行点「恢复」自动填" autocomplete="off"></div>' +
      '<div class="f"><label for="b-rname">新目录名</label><input id="b-rname" class="mono w220" placeholder="restore-001" autocomplete="off"></div>' +
      '<button id="b-restore">' + ic('download') + '执行恢复</button>' +
      '</div>' +
      '<p class="muted mt-8">目录建在服务端 <code>-restore-root</code> 下；同名存在返回 409，不覆盖既有数据。' +
      '还原出来的库保留原加密属性，起服要带同一个 <code>-enc-key-file</code>。</p>' +
      '<div id="b-rout" class="mt-16"></div></section>';

    function statsRow(list, root) {
      var total = 0, lastTs = 0;
      list.forEach(function (x) {
        total += x.bytes || 0;
        var t = new Date(String(x.created_at || '')).getTime();
        if (t > lastTs) lastTs = t;
      });
      return '<div class="runline">' +
        '<div class="item"><span class="k">快照数</span><b>' + list.length + '</b></div>' +
        '<div class="item"><span class="k">合计占用</span><b>' + fmtBytes(total) + '</b></div>' +
        '<div class="item"><span class="k">最新</span><b>' + (lastTs ? esc(shortTime(lastTs)) : '—') + '</b></div>' +
        '<div class="item"><span class="k">根目录</span><span class="mono muted">' + esc(root || '—') + '</span></div>' +
        '</div>';
    }

    async function loadList() {
      var host = $('#b-list');
      host.innerHTML = '<p class="empty pad12">读取中…</p>';
      $('#b-vout').innerHTML = '';
      try {
        var r = await api('/v2/admin/snapshots');
        var list = r.snapshots || [];
        if (!list.length) {
          host.innerHTML = '<p class="empty pad12">还没有快照。上面创建第一份。</p>';
          return;
        }
        var rows = list.map(function (x) {
          return '<tr>' +
            '<td class="mono nowrap">' + esc(x.label) + '</td>' +
            '<td class="mono nowrap muted">' + esc(x.name) + '</td>' +
            '<td class="nowrap">' + esc(shortTime(x.created_at)) + '</td>' +
            '<td class="num">' + esc(x.shards) + '</td>' +
            '<td class="num">' + fmtNum(x.files) + '</td>' +
            '<td class="num">' + fmtBytes(x.bytes) + '</td>' +
            '<td class="mono">' + esc((x.shard_ts || []).join(',')) + '</td>' +
            '<td>' + (x.valid ? pill('清单完整', 'ok') : pill('清单异常', 'err')) + '</td>' +
            '<td class="nowrap">' +
            '<button class="rowbtn" data-verify="' + esc(x.label) + '">' + ic('check') + '校验</button> ' +
            '<button class="rowbtn" data-restore="' + esc(x.label) + '">' + ic('download') + '恢复</button>' +
            '</td></tr>';
        });
        host.innerHTML = statsRow(list, r.root) +
          table(['label', '目录', '创建时间', { label: '分片', cls: 'num' }, { label: '文件', cls: 'num' },
            { label: '大小', cls: 'num' }, '分片 ts', '状态', '操作'], rows, { stretch: 1 });

        $all('#b-list [data-verify]').forEach(function (b) {
          b.onclick = function () { verify(b.getAttribute('data-verify')); };
        });
        $all('#b-list [data-restore]').forEach(function (b) {
          b.onclick = function () {
            var label = b.getAttribute('data-restore');
            $('#b-rlabel').value = label;
            if (!$('#b-rname').value) {
              var d = new Date(), p = function (n) { return n < 10 ? '0' + n : '' + n; };
              $('#b-rname').value = 'restore-' + label.replace(/[^A-Za-z0-9_.-]/g, '') + '-' +
                d.getFullYear() + p(d.getMonth() + 1) + p(d.getDate());
            }
            $('#b-rlabel').scrollIntoView({ block: 'center' });
            toast('已填入恢复表单，确认目录名后再执行', 'ok');
          };
        });
      } catch (e) {
        host.innerHTML = '<div class="notice error">' + esc(e.message) + '</div>' +
          '<p class="muted">这个端点需要 admin 作用域的 Key，且服务端启动时要带 <code>-backup-root</code>。</p>';
      }
    }

    async function verify(label) {
      var out = $('#b-vout');
      out.innerHTML = '<p class="empty">正在把 ' + esc(label) + ' 还原到临时目录并真读一遍…大库要几十秒。</p>';
      var t0 = performance.now();
      try {
        var r = await api('/v2/admin/snapshot/verify', { method: 'POST', body: { label: label } });
        var total = (r.tables || []).reduce(function (a, x) { return a + (x.records || 0); }, 0);
        out.innerHTML =
          '<div class="notice ok">' + esc(label) + ' 校验通过：' + (r.tables || []).length + ' 张表、' +
          fmtNum(r.records != null ? r.records : total) + ' 条记录、' + fmtNum(r.elapsed_ms) + ' ms' +
          (r.work_dir_removed ? '，临时目录已删除' : '') + '</div>' +
          '<div class="runline">' +
          '<div class="item"><span class="k">分片</span><b>' + esc(r.shards) + '</b></div>' +
          '<div class="item"><span class="k">文件</span><b>' + fmtNum(r.files) + '</b></div>' +
          '<div class="item"><span class="k">大小</span><b>' + fmtBytes(r.bytes) + '</b></div>' +
          '<div class="item"><span class="k">分片 ts</span><b class="mono">' + esc((r.shard_ts || []).join(',')) + '</b></div>' +
          '<div class="item"><span class="k">页面往返</span><b>' + Math.round(performance.now() - t0) + ' ms</b></div>' +
          '</div>' +
          table(['表', { label: '记录', cls: 'num' }], (r.tables || []).map(function (x) {
            return '<tr><td class="mono">' + esc(x.table) + '</td><td class="num">' + fmtNum(x.records) + '</td></tr>';
          }), { stretch: 0 });
        out.scrollIntoView({ block: 'nearest' });
        toast('校验通过', 'ok');
        return r;
      } catch (e) {
        out.innerHTML = '<div class="notice error">校验失败：' + esc(e.message) + '</div>' +
          '<p class="muted">校验失败说明这份快照现在读不出来，别拿它做恢复源；换上一份再试。</p>';
        return null;
      }
    }

    bind('b-run', 'click', async function () {
      var label = val('b-label');
      $('#b-out').innerHTML = '<p class="empty">创建中…大库可能要几十秒。</p>';
      try {
        var r = await api('/v2/admin/snapshot', { method: 'POST', body: label ? { label: label } : {} });
        var sn = r.snapshot || r;
        $('#b-out').innerHTML =
          '<div class="notice ok">快照完成：' + esc(sn.dir || sn.name || '') + '</div>' +
          '<div class="stats">' +
          statCell('分片', fmtNum(sn.shards)) +
          statCell('文件', fmtNum(sn.files)) +
          statCell('大小', fmtBytes(sn.bytes)) +
          statCell('耗时', fmtNum(sn.elapsed_ms), 'ms') +
          '</div>' +
          kv('目录', sn.dir, true) + kv('分片 ts', JSON.stringify(sn.shard_ts), true);
        toast('快照已生成', 'ok');
        $('#b-label').value = '';
        loadList();
      } catch (e) {
        $('#b-out').innerHTML = '';
        notice(e.message, 'error');
      }
    });

    bind('b-refresh', 'click', function () { loadList(); });

    bind('b-restore', 'click', async function () {
      var label = val('b-rlabel'), name = val('b-rname');
      if (!label || !name) { notice('label 和新目录名都要填', 'error'); return; }
      var btn = $('#b-restore');
      btn.disabled = true;
      var out = $('#b-rout');
      out.innerHTML = '<p class="empty">恢复中…按快照大小几十秒到几分钟，别关页面。</p>';
      try {
        var r = await api('/v2/admin/restore', { method: 'POST', body: { label: label, name: name } });
        var rs = r.restore || {};
        var total = (rs.tables || []).reduce(function (a, x) { return a + (x.records || 0); }, 0);
        out.innerHTML =
          '<div class="notice ok">已还原：' + (rs.tables || []).length + ' 张表、' +
          fmtNum(rs.records != null ? rs.records : total) + ' 条记录 · ' + fmtNum(rs.elapsed_ms) + ' ms</div>' +
          kv('目标目录', rs.dir, true) +
          kv('分片 ts', JSON.stringify(rs.shard_ts || []), true) +
          '<div class="sub-head">切过去 / 回退，各一步</div>' +
          '<ol class="steps">' + (r.next_steps || []).map(function (s) {
            return '<li><code>' + esc(s) + '</code></li>';
          }).join('') + '</ol>' +
          table(['表', { label: '记录', cls: 'num' }], (rs.tables || []).map(function (x) {
            return '<tr><td class="mono">' + esc(x.table) + '</td><td class="num">' + fmtNum(x.records) + '</td></tr>';
          }), { stretch: 0 });
        toast('恢复完成，按上面的步骤切换', 'ok');
        loadList();
      } catch (e) {
        var hint = '';
        if (e.status === 409) hint = '这个名字的目录已经存在，换一个名字（旧的没被动）。';
        if (e.status === 404) hint = '服务端没配 -restore-root，或这个快照不在 -backup-root 里。';
        out.innerHTML = '<div class="notice error">' + esc(e.message) + (hint ? ' — ' + esc(hint) : '') + '</div>';
      } finally {
        btn.disabled = false;
      }
    });

    loadList();
  };

  // ---------- 复制 ----------

  views['ops/repl'] = function () {
    var body = $('#view-body');
    body.innerHTML =
      '<section class="section"><div class="section-head"><h2>' + ic('git-branch') + '本实例的高可用状态</h2>' +
      '<p>来自 <code>GET /v2/ha/status</code>（admin）。<code>mode</code> 说明这台实例靠什么定主：' +
      '<code>lease</code> 持租约可写 / <code>replica</code> 从库只读 / <code>election</code> 多主选举 / <code>standalone</code> 单机。</p></div>' +
      '<div class="row"><button class="ghost sm" id="ha-refresh">' + ic('refresh') + '刷新</button>' +
      '<span class="muted" id="ha-at"></span></div>' +
      '<div id="ha-out" class="mt-16"><p class="empty">读取中…</p></div></section>' +

      '<section class="section"><div class="section-head"><h2>' + ic('server') + '复制状态</h2>' +
      '<p>这个端点认 <code>X-Arc-Repl-Token</code>，不认业务 Key；令牌只存本标签页的 sessionStorage。</p></div>' +
      '<div class="bar">' +
      '<div class="f grow260"><label for="rp-token">复制令牌</label>' +
      '<input id="rp-token" type="password" class="mono" placeholder="与主库 -repl-token 一致"></div>' +
      '<button id="rp-save">记住</button><button id="rp-go">查询</button>' +
      '</div>' +
      '<div id="rp-out" class="mt-16"></div></section>' +

      '<section class="section"><div class="section-head"><h2>字段含义</h2></div>' +
      kv('head_ts', '每个分片当前可复制的最高 ts') +
      kv('sync_need / sync_active', '半同步要求几个确认 / 当前几个从库在确认') +
      kv('retain_floor', 'WAL 保留水位；从库低于它会追不上，只能重做基线') +
      kv('replicas[].lag_secs', '距该从库最后一次确认过去的秒数') +
      '<div class="notice warn mt-16">写超时 ≠ 写失败：半同步超时返回错误时那条已经落盘，重试会写两次，要重试必须带 idem。</div></section>';

    $('#rp-token').value = state.replToken;

    // HA 状态：mode 决定这台实例能不能写，租约剩余秒数是最该盯的数
    var MODE_LABEL = { lease: '租约持有（可写）', replica: '从库（只读跟随）', election: '多主选举', standalone: '单机（无仲裁）' };
    async function loadHA() {
      var out = $('#ha-out');
      try {
        var h = await api('/v2/ha/status');
        var mode = h.mode || '';
        var rem = h.lease_remaining_secs;
        var lost = !!h.lease_lost;
        var leasePill;
        if (lost) leasePill = pill('已丢失 · 拒写', 'err');
        else if (rem == null) leasePill = pill('无租约', 'warn');
        else leasePill = pill('剩 ' + rem + 's', rem <= 3 ? 'warn' : 'ok');
        out.innerHTML =
          '<div class="runline">' +
          '<div class="item"><span class="k">模式</span><b>' + esc(MODE_LABEL[mode] || mode || '—') + '</b></div>' +
          '<div class="item"><span class="k">租约</span>' + leasePill + '</div>' +
          '<div class="item"><span class="k">租约有效期</span><b>' + (h.witness_ttl_secs ? h.witness_ttl_secs + 's' : '—') + '</b></div>' +
          '<div class="item"><span class="k">仲裁</span><span class="mono">' + esc(h.witness || '未配置') + '</span></div>' +
          '<div class="item"><span class="k">分片</span><b>' + esc(h.shards) + '</b></div>' +
          '<div class="item"><span class="k">复制令牌</span>' + (h.replication_token ? pill('已启用', 'ok') : pill('未配置', 'warn')) + '</div>' +
          '</div>' +
          '<div class="kv-grid mt-16">' +
          kv('监听地址', h.addr, true) + kv('数据目录', h.dir, true) +
          kv('租约持有者', h.holder || '—', true) +
          kv('租约到期', h.lease_expires ? shortTime(h.lease_expires) : '—') +
          kv('上游主库', h.upstream || '—（本实例不跟随别人）', true) +
          kv('复制 ID', h.replica_id || '—') +
          kv('自动提升', h.auto_promote ? '开：滞后 ' + (h.promote_after_secs || 0) + 's 触发' : '关') +
          '</div>' +
          (lost ? '<div class="notice error mt-16">租约已丢：这台实例现在拒写。先确认仲裁进程活着（<code>lidbctl witness</code>），' +
            '不要直接重启主库硬顶——那样会出现两个都能写的节点。</div>' : '');
        $('#ha-at').textContent = '更新于 ' + shortTime(Date.now());
      } catch (e) {
        var hint = '';
        if (e.status === 404) hint = '老版本没有这个端点，换 0.24.0 及以上的二进制。';
        if (e.status === 403 || e.status === 401) hint = '需要 admin 作用域的 Key。';
        out.innerHTML = '<div class="notice error">' + esc(e.message) + (hint ? ' — ' + esc(hint) : '') + '</div>';
      }
    }
    bind('ha-refresh', 'click', loadHA);
    loadHA();

    bind('rp-save', 'click', function () {
      state.replToken = $('#rp-token').value.trim();
      sessionStorage.setItem(REPL_KEY, state.replToken);
      toast('令牌已记住（仅本标签页）', 'ok');
    });

    bind('rp-go', 'click', async function () {
      var tok = $('#rp-token').value.trim();
      if (!tok) { notice('先填复制令牌', 'error'); return; }
      state.replToken = tok;
      sessionStorage.setItem(REPL_KEY, tok);
      var out = $('#rp-out');
      out.innerHTML = '<p class="empty">读取中…</p>';
      try {
        var r = await api('/v2/repl/status', { headers: { 'X-Arc-Repl-Token': tok } });
        var heads = r.head_ts || [];
        var reps = Object.keys(r.replicas || {}).map(function (id) {
          var v = r.replicas[id];
          return { id: id, ts: v.ts, lag: v.lag_secs, stale: v.stale, seen: v.seen };
        });
        out.innerHTML =
          '<div class="stats">' +
          statCell('分片', fmtNum(r.shards)) +
          statCell('半同步需要', fmtNum(r.sync_need)) +
          statCell('活跃确认', fmtNum(r.sync_active)) +
          statCell('保留水位', fmtNum(r.retain_floor)) +
          '</div>' +
          '<div class="sub-head">分片水位</div>' +
          table(['分片', { label: 'head_ts', cls: 'num' }], heads.map(function (h, i) {
            return '<tr><td class="mono">' + i + '</td><td class="num">' + esc(h) + '</td></tr>';
          })) +
          '<div class="sub-head">从库</div>' +
          table(['从库', { label: '已确认 ts', cls: 'num' }, { label: '滞后', cls: 'num' }, '状态', '最后确认'],
            reps.map(function (x) {
              return '<tr><td class="mono">' + esc(x.id) + '</td><td class="num">' + esc(x.ts) + '</td>' +
                '<td class="num">' + esc(x.lag) + 's</td>' +
                '<td>' + (x.stale ? pill('滞后', 'warn') : pill('跟随中', 'ok')) + '</td>' +
                '<td class="nowrap">' + esc(shortTime(x.seen)) + '</td></tr>';
            }), { empty: '还没有从库向主库确认过。' });
      } catch (e) {
        var hint = '';
        if (e.status === 401) hint = '令牌不对，或主库启动时没配 -repl-token。';
        if (e.status === 404) hint = '这台实例没开复制端点（未配 -repl-token）。';
        out.innerHTML = '<div class="notice error">' + esc(e.message) + (hint ? ' — ' + esc(hint) : '') + '</div>';
      }
    });

    if (state.replToken) {
      setTimeout(function () { var b = document.getElementById('rp-go'); if (b) b.click(); }, 60);
    }
  };

  // ---------- 审计 ----------

  views['ops/audit'] = async function () {
    var body = $('#view-body');
    body.innerHTML =
      '<section class="section"><div class="section-head"><h2>链校验</h2>' +
      '<p>verify 从头重算 MAC 链，能发现「改了一条」；anchor 用库外锚定比对链尾，能发现「整条重算」。</p></div>' +
      '<div class="bar">' +
      '<button id="a-verify">校验链</button>' +
      '<button class="ghost" id="a-anchor-check">校验锚定</button>' +
      '<button class="ghost" id="a-anchor-now">立即锚定</button>' +
      '</div>' +
      '<div id="a-report" class="mt-16"></div></section>' +

      '<section class="section"><div class="section-head"><h2>审计记录</h2></div>' +
      '<div class="bar">' +
      '<div class="f"><label for="a-limit">条数</label><input class="w90" id="a-limit" value="200"></div>' +
      '<div class="f"><label for="a-since">since seq</label><input id="a-since" class="mono w120" placeholder="0"></div>' +
      '<div class="f grow200"><label for="a-filter">本地过滤（动作 / 目标 / 人）</label>' +
      '<input id="a-filter" class="mono" placeholder="ddl"></div>' +
      '<button id="a-load">读取</button>' +
      '</div>' +
      '<div id="a-total" class="muted mt-16"></div>' +
      '<div id="a-list"><p class="empty">读取中…</p></div></section>';

    var cache = [];

    var lastTotal = 0;

    function paint(list) {
      var kw = val('a-filter').toLowerCase();
      var rows = list.filter(function (x) {
        if (!kw) return true;
        return [x.action, x.target, x.actor, x.result, x.detail].join(' ').toLowerCase().indexOf(kw) >= 0;
      }).map(function (x) {
        var kind = x.result === 'ok' ? 'ok' : (x.result === 'denied' ? 'warn' : 'err');
        return '<tr><td class="num">' + esc(x.seq) + '</td>' +
          '<td class="nowrap">' + esc(shortTime(x.time)) + '</td>' +
          '<td class="mono">' + esc(x.actor) + '</td>' +
          '<td class="mono">' + esc(x.action) + '</td>' +
          '<td class="mono">' + esc(x.target || '') + '</td>' +
          '<td>' + pill(x.result, kind) + '</td>' +
          '<td class="mono wrap detail" title="' + esc(x.detail || '') + '">' + esc(x.detail || '') + '</td>' +
          '<td class="mono nowrap">' + esc(x.remote || '') + '</td></tr>';
      });
      $('#a-total').textContent = (lastTotal ? '服务端共 ' + fmtNum(lastTotal) + ' 条 · ' : '') +
        (kw ? '匹配 ' + rows.length + ' / 本页 ' + list.length + ' 条' : '本页 ' + list.length + ' 条');
      $('#a-list').innerHTML = table([{ label: 'seq', cls: 'num' }, '时间', '操作者', '动作', '目标', '结果', '详情', '来源'], rows,
          { tall: true, stretch: 6, empty: '没有匹配的审计记录。' });
    }

    async function loadAudit() {
      try {
        var q = new URLSearchParams();
        if (val('a-limit')) q.set('limit', val('a-limit'));
        if (val('a-since')) q.set('since', val('a-since'));
        var r = await api('/v2/audit?' + q.toString());
        cache = r.entries || [];
        lastTotal = r.total || 0;
        paint(cache);
      } catch (e) {
        $('#a-list').innerHTML = '<div class="notice error">' + esc(e.message) + '</div>';
      }
    }

    bind('a-load', 'click', loadAudit);
    bind('a-filter', 'input', function () { paint(cache); });

    bind('a-verify', 'click', async function () {
      try {
        var r = await api('/v2/audit/verify');
        var ok = r.ok;
        $('#a-report').innerHTML =
          '<div class="notice ' + (ok ? 'ok' : 'error') + '">' +
          (ok ? '链自洽：校验 ' + r.checked + ' 条' : '链断了：第 ' + r.first_bad_seq + ' 条（' + esc(r.bad_reason || '') + '）') +
          '</div>' +
          '<div class="stats">' +
          statCell('校验条数', fmtNum(r.checked)) +
          statCell('带密钥', r.keyed ? '是' : '否') +
          statCell('无密钥条数', fmtNum(r.unkeyed)) +
          statCell('不可校验', fmtNum(r.unverifiable)) +
          '</div>' +
          (r.keyed ? '' : '<div class="notice warn mt-16">当前是纯 SHA-256 链：能发现随手改，挡不住有写权限的人整链重算。</div>') +
          (r.head_trimmed ? '<div class="notice warn mt-16">链头已被裁剪，最旧记录不在文件里（属于正常轮转）。</div>' : '');
        loadAudit();
      } catch (e) { notice(e.message, 'error'); }
    });

    bind('a-anchor-check', 'click', async function () {
      try {
        var r = await api('/v2/audit/anchor');
        $('#a-report').innerHTML =
          '<div class="notice ' + (r.ok ? 'ok' : 'error') + '">' +
          (r.ok ? '锚定一致：' + r.anchors + ' 条锚定，最近覆盖 ' + r.checked + ' 条'
            : '锚定不一致：' + esc(r.reason || '链尾与锚定不符')) +
          '</div>' +
          kv('锚定里的链尾', r.anchor_tail, true) +
          kv('当前链尾', r.now_tail, true) +
          kv('不可校验锚定', r.unverifiable);
      } catch (e) { notice(e.message, 'error'); }
    });

    bind('a-anchor-now', 'click', async function () {
      try {
        var r = await api('/v2/audit/anchor', { method: 'POST' });
        toast('已锚定 ' + (r.checked || 0) + ' 条', 'ok');
        $('#a-report').innerHTML = '<pre class="mono">' + esc(pretty(r)) + '</pre>';
        loadAudit();
      } catch (e) { notice(e.message, 'error'); }
    });

    loadAudit();
  };

  // ---------- 指标 ----------

  function parseMetrics(text) {
    var out = [];
    String(text || '').split('\n').forEach(function (line) {
      line = line.trim();
      if (!line || line.charAt(0) === '#') return;
      var m = /^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{[^}]*\})?\s+(.+)$/.exec(line);
      if (m) out.push({ name: m[1], labels: m[2] || '', value: m[3].trim() });
    });
    return out;
  }

  views['ops/metrics'] = function () {
    var body = $('#view-body');
    body.innerHTML =
      '<section class="section"><div class="bar">' +
      '<div class="f grow220"><label for="m-filter">过滤指标名</label>' +
      '<input id="m-filter" class="mono" placeholder="lidb_"></div>' +
      '<button id="m-load">刷新</button>' +
      '</div><div id="m-out" class="mt-16"><p class="empty">点刷新拉取。</p></div></section>' +
      '<section class="section"><div class="section-head"><h2>原始文本</h2></div>' +
      '<details><summary class="muted">展开 /metrics 原文</summary><div id="m-raw" class="mt-16"></div></details></section>';

    var cache = [];

    function paint() {
      var kw = val('m-filter').toLowerCase();
      var rows = cache.filter(function (x) {
        return !kw || x.name.toLowerCase().indexOf(kw) >= 0;
      }).map(function (x) {
        return '<tr><td class="mono">' + esc(x.name) + '</td>' +
          '<td class="mono">' + esc(x.labels) + '</td>' +
          '<td class="num mono">' + esc(x.value) + '</td></tr>';
      });
      $('#m-out').innerHTML = '<p class="muted">' + rows.length + ' 条指标</p>' +
        table(['指标', '标签', { label: '值', cls: 'num' }], rows, { tall: true, stretch: 1, empty: '没有匹配的指标。' });
    }

    bind('m-filter', 'input', paint);
    bind('m-load', 'click', async function () {
      try {
        var text = await apiText('/v2/metrics');
        cache = parseMetrics(text);
        $('#m-raw').innerHTML = '<pre class="mono">' + esc(text.slice(0, 20000)) + '</pre>';
        paint();
      } catch (e) {
        $('#m-out').innerHTML = '<div class="notice error">' + esc(e.message) +
          '</div><p class="empty">指标端点默认要 read 权限；服务端也可能用 -metrics-public=false 关掉免鉴权。</p>';
      }
    });
    $('#m-load').click();
  };

  // ---------- 接口清单 ----------

  views['ops/api'] = function () {
    var body = $('#view-body');
    function block(title, text, hint) {
      return '<section class="section"><div class="section-head"><h2>' + esc(title) + '</h2>' +
        (hint ? '<p>' + hint + '</p>' : '') + '</div><pre class="mono">' + esc(text) + '</pre></section>';
    }
    body.innerHTML =
      block('系统', [
        'GET  /v2/health        无需鉴权，进程活着就 200',
        'GET  /v2/ready         就绪探针，刷盘/MANIFEST 有问题时 503 + 原因',
        'GET  /v2/stats         read，引擎/缓存/请求/分片/集合计数',
        'GET  /v2/metrics       Prometheus 文本，默认 read',
        'GET  /v2/locks         admin，当前会话锁'
      ].join('\n')) +

      block('SQL', [
        'POST /v2/sql           body {"sql","params","session"}',
        '                       不带 session：一条语句一个自动事务，BEGIN/COMMIT 直接报错',
        '                       带 session：同名会话复用连接级事务，空闲 2 分钟回收',
        '返回 {"columns","rows","tag","affected"}；有列时 affected=0（查询不是影响行数）'
      ].join('\n'), '语句支持 SELECT/INSERT/UPDATE/DELETE/CREATE/ALTER/DROP/SHOW/DESCRIBE/ANALYZE/EXPLAIN。') +

      block('文档', [
        'PUT    /v2/tables/{t}/records/{id}                write，body 为 JSON 文档',
        'GET    /v2/tables/{t}/records/{id}                read，X-Arc-Ts 是当前版本',
        'DELETE /v2/tables/{t}/records/{id}                write',
        'GET    /v2/tables/{t}/records?prefix=&order=&after=&limit=&field=&value=   read',
        'DELETE /v2/tables/{t}/records?prefix=&limit=      write，空前缀删整表必须带 all=1',
        'POST   /v2/tables/{t}/batch                       write，原子批写 + if 前置条件 + idem',
        'GET    /v2/tables/{t}/sort-keys                   read，已声明的排序字段',
        'POST   /v2/tables/{t}/sort-keys                   admin，body {"fields":[...]}（≤4）',
        'POST   /v2/tables/{t}/reindex                     admin，按记录重建字段/排序索引',
        'POST   /v2/tables/{t}/verify-index?fix=1          admin，比对记录与索引并在一次事务里修',
        'GET    /v2/changes?since=&after=                  read，增量变更流（分片模式 501）'
      ].join('\n'), '排序：<code>order=field:asc|desc</code>，字段须先声明；<code>order=id</code> 走主键。条件写：<code>?if_ts=N</code> / <code>If-Match</code> / <code>If-None-Match: *</code>；TTL：<code>?ttl=秒</code>。') +

      block('向量', [
        'POST   /v2/collections                            write',
        'GET    /v2/collections                            read',
        'PUT    /v2/collections/{name}/vectors/{id}        write',
        'DELETE /v2/collections/{name}/vectors/{id}        write',
        'POST   /v2/collections/{name}/search              read，body {"vector":[...],"k":10,"ef":?}',
        'GET    /v2/collections/{name}/stats               read，段数/活条目/墓碑/字节',
        'POST   /v2/collections/{name}/compact             admin，重建段'
      ].join('\n')) +

      block('安全与审计', [
        'GET/POST /v2/keys                  admin，列表 / 签发（body 含 scope/tables/allow_ddl/ttl_seconds/policy）',
        'DELETE   /v2/keys/{fingerprint}    admin，按指纹吊销',
        'GET/POST /v2/users                 admin，列表 / 建号',
        'PATCH    /v2/users/{name}          admin，改作用域等属性',
        'DELETE   /v2/users/{name}          admin，删号（会话立即作废）',
        'POST     /v2/users/{name}/password admin，重置密码（可要求下次改密）',
        'POST     /v2/auth/login            body {"username","password"} → {"key","username","scope"}',
        'POST     /v2/auth/logout           作废当前会话',
        'POST     /v2/auth/password         改自己的密码（作废该账户全部会话）',
        'GET      /v2/auth/me               当前身份',
        'GET      /v2/audit?limit=&since=   admin，审计记录',
        'GET      /v2/audit/verify          admin，重算链，返回第一处断裂',
        'GET      /v2/audit/anchor          admin，库外锚定校验',
        'POST     /v2/audit/anchor          admin，立刻锚定一次'
      ].join('\n')) +

      block('运维', [
        'POST /v2/admin/snapshot         admin，body {"label":?}，写入 -backup-root/snap-<label>',
        'GET  /v2/admin/snapshots        admin，遍历 -backup-root 下的 snap-*，按磁盘统计 files/bytes',
        'POST /v2/admin/snapshot/verify  admin，body {"label"}，还原到临时目录真读一遍，读完删掉',
        'POST /v2/admin/restore          admin，body {"label","name"}，还原到 -restore-root/<name>，返回切换步骤',
        'GET  /v2/server/info            read，版本/地址/数据目录/分片/启动时间/能力开关',
        'GET  /v2/ha/status              admin，模式（lease/replica/election/standalone）/租约/持有者/仲裁',
        'GET  /v2/repl/status            X-Arc-Repl-Token，分片 head/半同步/从库游标',
        'GET  /v2/repl/wal               X-Arc-Repl-Token，拉 WAL 片段（从库用）',
        'GET  /v2/cluster/status         X-Arc-Cluster-Token，仅多主集群模式注册',
        'POST /v2/cluster/vote           集群密钥，投票',
        'POST /v2/cluster/heartbeat      集群密钥，主的心跳',
        'POST /v2/merge                  admin，对端推变更，按 (ts,origin) LWW 合并'
      ].join('\n')) +

      block('curl 示例', [
        'curl -X POST http://127.0.0.1:9712/v2/sql \\',
        '  -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \\',
        "  -d '{\"sql\":\"SELECT id, status FROM orders ORDER BY id DESC LIMIT 5\"}'",
        '',
        'curl -X PUT http://127.0.0.1:9712/v2/tables/docs/records/d1 \\',
        '  -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \\',
        "  -d '{\"title\":\"hello\",\"tag\":\"rag\"}'"
      ].join('\n'), '错误统一为 <code>{"error":{"code","message"}}</code>；code 取值 invalid_argument / not_found / conflict / unauthorized / forbidden / internal / sql_error。') +

      '<section class="section"><div class="section-head"><h2>列表参数的真实语义</h2></div>' +
      kv('next', '是最后一条的 id，直接当下一次请求的 after 用') +
      kv('has_more', '是否还有下一段；false 时 next 不返回') +
      kv('policy_requires_sql', '带行/列策略的 Key 调 REST 列表端点会 403，必须走 SQL') +
      '</section>';
  };

  // ---------- 服务与集群 ----------

  function fmtUptime(sec) {
    if (sec == null) return '—';
    var s = Math.max(0, Math.floor(sec));
    var d = Math.floor(s / 86400); s -= d * 86400;
    var h = Math.floor(s / 3600); s -= h * 3600;
    var m = Math.floor(s / 60); s -= m * 60;
    if (d) return d + ' 天 ' + h + ' 小时';
    if (h) return h + ' 小时 ' + m + ' 分';
    if (m) return m + ' 分 ' + s + ' 秒';
    return s + ' 秒';
  }

  views['ops/server'] = async function () {
    var body = $('#view-body');
    body.innerHTML =
      '<section class="section"><div class="section-head"><h2>' + ic('server') + '实例</h2>' +
      '<p>来自 <code>GET /v2/server/info</code>。下面每个开关都是服务端按自己的启动参数回答的，不是页面猜的。</p></div>' +
      '<div id="sv-info"><p class="empty pad12">读取中…</p></div></section>' +

      '<section class="section"><div class="section-head"><h2>' + ic('git-branch') + '拓扑</h2>' +
      '<p><code>9712</code> 就是数据端口（和 MySQL 的 <code>3306</code> 同级）：业务、SQL 客户端、控制台都打这一个口，' +
      '控制台只是同端口下的静态目录，不是另一个「控制台端口」。</p></div>' +
      '<div id="sv-topo" class="mt-16"><p class="empty">读取中…</p></div></section>' +

      '<section class="section"><div class="section-head"><h2>' + ic('layers') + '能力与路径</h2>' +
      '<p>缺哪个开关，就是启动参数没配那一项——不是页面没做。</p></div>' +
      '<div id="sv-cap"></div></section>';

    var info = null, ha = null, reps = [];
    try { info = await api('/v2/server/info'); } catch (e) {
      $('#sv-info').innerHTML = '<div class="notice error">' + esc(e.message) + '</div>';
    }
    try { ha = await api('/v2/ha/status'); } catch (e) { /* 老版本没有这个端点，拓扑里就只画本实例 */ }
    if (state.replToken) {
      try {
        var rs = await api('/v2/repl/status', { headers: { 'X-Arc-Repl-Token': state.replToken } });
        reps = Object.keys(rs.replicas || {}).map(function (id) {
          var v = rs.replicas[id];
          return { id: id, ts: v.ts, lag: v.lag_secs, stale: v.stale };
        });
      } catch (e) { /* 令牌不对就不画从库，不编造 */ }
    }

    if (info) {
      $('#sv-info').innerHTML =
        '<div class="stats">' +
        statCell('版本', info.version || 'dev') +
        statCell('已运行', fmtUptime(info.uptime_secs)) +
        statCell('分片', fmtNum(info.shards)) +
        statCell('启动于', shortTime(info.started_at)) +
        '</div>' +
        '<div class="kv-grid mt-16">' +
        kv('监听地址', info.addr, true) +
        kv('数据目录', info.dir, true) +
        kv('备份根目录', info.backup_root || '未配置（快照不可用）', true) +
        kv('恢复根目录', info.restore_root || '未配置（恢复不可用）', true) +
        '</div>';

      var caps = [
        ['在线快照与列表', info.snapshot], ['快照校验', info.verify], ['控制台恢复', info.restore],
        ['物理复制', info.replication], ['SQL 通道', info.sql]
      ];
      $('#sv-cap').innerHTML = '<div class="runline">' + caps.map(function (c) {
        return '<div class="item"><span class="k">' + esc(c[0]) + '</span>' +
          (c[1] ? pill('可用', 'ok') : pill('未配置', 'warn')) + '</div>';
      }).join('') + '</div>' +
        '<p class="muted mt-8">对应启动参数：<code>-backup-root</code>（快照与列表）、<code>-restore-root</code>（恢复与校验）、' +
        '<code>-repl-token</code>（复制）、<code>-witness</code>（租约仲裁）。</p>';
    }

    // 拓扑只画服务端真报出来的东西：本实例、确认过的从库、配了的仲裁
    var modeTxt = '';
    if (ha) {
      modeTxt = { lease: '租约持有 · 可写', replica: '从库 · 只读', election: '多主选举', standalone: '单机' }[ha.mode] || ha.mode;
    }
    var topo = [];
    topo.push('<div class="node"><div class="nk">' + ic('database') + '本实例（主端口）</div>' +
      '<div class="nv mono">' + esc(info ? info.addr : '—') + '</div>' +
      '<div class="muted">' + esc(modeTxt || '状态未知') + '</div>' +
      (ha && ha.lease_remaining_secs != null
        ? '<div class="mt-8">租约剩余 <b>' + ha.lease_remaining_secs + 's</b></div>' : '') + '</div>');
    if (reps.length) {
      topo.push('<div class="arrow">' + ic('repeat') + '</div>');
      reps.forEach(function (r) {
        topo.push('<div class="node"><div class="nk">' + ic('hard-drive') + '从库</div>' +
          '<div class="nv mono">' + esc(r.id) + '</div>' +
          '<div>' + (r.stale ? pill('滞后', 'warn') : pill('跟随中', 'ok')) +
          ' <span class="muted">lag ' + esc(r.lag) + 's</span></div>' +
          '<div class="muted mt-8">已确认 ts ' + esc(r.ts) + '</div></div>');
      });
    } else {
      topo.push('<div class="arrow">' + ic('repeat') + '</div>' +
        '<div class="node dim"><div class="nk">' + ic('hard-drive') + '从库</div>' +
        '<div class="muted">' + (state.replToken
          ? '暂无从库确认（或令牌不对）'
          : '去<a href="#/ops/repl">复制与高可用</a>填一次复制令牌，这里就会画出从库') + '</div></div>');
    }
    if (ha && ha.witness) {
      topo.push('<div class="arrow">' + ic('shield') + '</div>');
      topo.push('<div class="node"><div class="nk">' + ic('clock') + '租约仲裁</div>' +
        '<div class="nv mono">' + esc(ha.witness) + '</div>' +
        '<div class="muted">有效期 ' + esc(ha.witness_ttl_secs || 0) + 's · 到期未续即拒写</div></div>');
    }
    $('#sv-topo').innerHTML = '<div class="topo">' + topo.join('') + '</div>';
  };

  // ---------- 凭据面板 ----------

  function credChanged() {
    try { window.dispatchEvent(new CustomEvent('lidb:cred-changed')); } catch (e) { /* 老浏览器忽略 */ }
  }

  function renderCred() {
    // 账号密码是主入口：有用户名才叫「已登录」，只有裸 Key 时单独说清楚
    var who = state.me ? (state.me.owner || state.me.name || '') : state.user;
    var wbUser = document.getElementById('wb-user');
    var wbCred = document.getElementById('wb-cred');
    if (wbUser) wbUser.textContent = state.token ? (who || 'Key') : '登录';
    if (wbCred) wbCred.setAttribute('title', !state.token ? '账户登录'
      : (state.user ? '已登录：' + (who || state.user) : 'API Key 接入（身份 ' + (who || '未知') + '）'));
    var el = document.getElementById('cred-state');
    if (!el) return;
    if (!state.token) { el.innerHTML = dot('idle', '未登录'); return; }
    if (state.user || who) {
      el.innerHTML = dot('ok', (who || '已登录') + (state.me && state.me.scope ? ' · ' + state.me.scope : ''));
    } else {
      el.innerHTML = dot('ok', 'API Key 接入');
    }
  }

  function openCred() {
    var d = document.getElementById('cred-dlg');
    document.getElementById('login-user').value = state.user || '';
    document.getElementById('token-input').value = state.token || '';
    // 只拿 Key 没账号：把「改用 API Key」这一段展开，让用户看得见自己当前用的是哪种
    var more = document.getElementById('cred-more');
    if (more) more.open = !!state.token && !state.user;
    if (d.showModal) d.showModal(); else d.setAttribute('open', '');
    if (!state.token) {
      var u = document.getElementById('login-user');
      if (u) setTimeout(function () { u.focus(); }, 30);
    }
  }

  function loadMe() {
    if (!state.token) return;
    api('/v2/auth/me').then(function (me) {
      state.me = me;
      renderCred();
    }).catch(function () {
      state.me = null;
      var el = document.getElementById('cred-state');
      if (el) el.innerHTML = dot('err', '凭据无效或已过期');
    });
  }

  bind('btn-cred', 'click', openCred);

  bind('login-go', 'click', async function () {
    var user = val('login-user'), pass = document.getElementById('login-pass').value;
    try {
      var r = await api('/v2/auth/login', { method: 'POST', body: { username: user, password: pass } });
      state.token = r.key;
      state.user = r.username;
      localStorage.setItem(TOKEN_KEY, state.token);
      localStorage.setItem(USER_KEY, state.user);
      document.getElementById('login-pass').value = '';
      document.getElementById('cred-dlg').close();
      toast(r.must_change ? '一次性密码：先去「账户」改密' : '已登录 ' + r.username, 'ok');
      loadMe();
      credChanged();
      route();
    } catch (e) { toast(e.message, 'error'); }
  });

  bind('login-out', 'click', async function () {
    try { if (state.token) await api('/v2/auth/logout', { method: 'POST' }); } catch (e) { /* 过期也算登出 */ }
    state.token = ''; state.user = ''; state.me = null;
    localStorage.removeItem(TOKEN_KEY);
    localStorage.removeItem(USER_KEY);
    document.getElementById('cred-dlg').close();
    renderCred();
    credChanged();
    toast('已退出', 'ok');
    route();
  });

  bind('token-save', 'click', function () {
    state.token = val('token-input');
    state.user = '';
    localStorage.setItem(TOKEN_KEY, state.token);
    localStorage.removeItem(USER_KEY);
    document.getElementById('cred-dlg').close();
    renderCred();
    loadMe();
    toast('已用 API Key 接入（脚本 / 只读场景）', 'ok');
    credChanged();
    route();
  });

  bind('token-clear', 'click', function () {
    state.token = ''; state.user = ''; state.me = null;
    localStorage.removeItem(TOKEN_KEY);
    localStorage.removeItem(USER_KEY);
    document.getElementById('cred-dlg').close();
    renderCred();
    credChanged();
    route();
  });

  // ---------- 主题 ----------

  function applyTheme(t) {
    var dark = t === 'dark';
    document.documentElement.setAttribute('data-theme', dark ? 'dark' : 'light');
    localStorage.setItem(THEME_KEY, t);
    // 按钮里已经是 <svg><use>，只换 href；写 textContent 会把图标整个冲掉
    var use = document.querySelector('#theme-ic use');
    if (use) use.setAttribute('href', 'assets/icons.svg#i-' + (dark ? 'sun' : 'moon'));
    var b = document.getElementById('btn-theme');
    if (b) b.setAttribute('aria-label', dark ? '切到亮色' : '切到暗色');
  }

  bind('btn-theme', 'click', function () {
    applyTheme(document.documentElement.getAttribute('data-theme') === 'dark' ? 'light' : 'dark');
  });

  // ---------- 路由 ----------

  function route() {
    var key = currentPath();
    var nav = navOf(key);
    $all('#nav a').forEach(function (a) {
      a.classList.toggle('active', a.getAttribute('data-group') === nav.group.g);
    });
    var subLabel = '';
    if (nav.group.subs) {
      nav.group.subs.forEach(function (x) { if (x[0] === nav.sub) subLabel = x[1]; });
    }
    var where = document.getElementById('where');
    where.innerHTML = esc(nav.group.label) + (subLabel && nav.group.subs.length > 1 ? ' / <b>' + esc(subLabel) + '</b>' : '');
    document.title = 'LIDB · ' + (META[key] ? META[key].title : '管理台');
    shell(key);
    if (!views[key]) { $('#view-body').innerHTML = '<p class="empty">没有这个页面。</p>'; return; }
    if (!state.token) { $('#view-body').innerHTML = '<p class="empty">未登录：点右上「凭据」用账号密码登录。</p>'; return; }
    Promise.resolve(views[key]()).catch(function (e) {
      notice(e.message || String(e), 'error');
    });
  }

  // 侧栏版本徽标：优先用 /v2/server/info 的 version（进程自报），拿不到再退回 health 的时间戳
  var verH = { 'Accept': 'application/json' };
  if (state.token) verH['Authorization'] = 'Bearer ' + state.token;
  if (!state.token) { var bv = document.getElementById('brand-ver'); if (bv) bv.textContent = ''; }
  (state.token ? fetch('/v2/server/info', { headers: verH }) : Promise.resolve(null)).then(function (r) { return r && r.ok ? r.json() : null; }).then(function (i) {
    var el = document.getElementById('brand-ver');
    if (el && i && i.version) { el.textContent = 'v' + i.version; return; }
    return fetch('/v2/health').then(function (r) { return r.json(); }).then(function (h) {
      var e2 = document.getElementById('brand-ver');
      if (e2 && h && h.ts != null) e2.textContent = 'ts ' + h.ts;
    });
  }).catch(function () {
    var el = document.getElementById('brand-ver');
    if (el) el.textContent = '未连接';
  });

  applyTheme(localStorage.getItem(THEME_KEY) || 'light');
  renderCred();
  // 没有凭据就直接把登录框摆出来（客户端也是先连再干活），一个会话只弹一次
  if (!state.token) {
    try {
      if (!sessionStorage.getItem('lidb_cred_prompted')) {
        sessionStorage.setItem('lidb_cred_prompted', '1');
        setTimeout(openCred, 120);
      }
    } catch (e) { /* 隐私模式忽略 */ }
  }
  loadMe();
  window.addEventListener('hashchange', route);
  route();
})();
