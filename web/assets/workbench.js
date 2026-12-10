/* LIDB 工作台 —— 专业客户端形态（对象树 / 多标签 / 数据网格 / SQL 编辑器 / 表设计器 / 属性栏 / 状态栏）
   与 app.js 的分工：本文件负责 #wb-shell；app.js 继续负责 #app-shell（备份、复制、审计、指标、接口、密钥）。
   hash 以 #/wb 开头（或空）→ 工作台，其余交给旧壳。 */
(function () {
  'use strict';

  var wb = document.getElementById('wb-shell');
  if (!wb) return;

  var appShell = document.getElementById('app-shell');
  var TOKEN_KEY = 'lidb_token';
  var THEME_KEY = 'lidb_theme';
  var CURDB_KEY = 'lidb_curdb';

  function $(s, r) { return (r || document).querySelector(s); }
  function $$(s, r) { return Array.prototype.slice.call((r || document).querySelectorAll(s)); }
  function esc(v) {
    return String(v == null ? '' : v).replace(/[&<>"']/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
    });
  }
  function ic(n, cls) { return '<svg class="ic' + (cls ? ' ' + cls : '') + '"><use href="#i-' + n + '"></use></svg>'; }
  function now() { return (window.performance && performance.now) ? performance.now() : Date.now(); }
  function fmt(n) { return n == null ? '—' : String(n).replace(/\B(?=(\d{3})+(?!\d))/g, ','); }
  function bytes(n) {
    if (n == null) return '—';
    var u = ['B', 'KB', 'MB', 'GB', 'TB'], i = 0, v = n;
    while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
    return (i === 0 ? v : v.toFixed(1)) + ' ' + u[i];
  }

  function token() { try { return localStorage.getItem(TOKEN_KEY) || ''; } catch (e) { return ''; } }

  function api(method, path, body, extra) {
    var h = { 'Accept': 'application/json' };
    var tk = token();
    if (tk) h['Authorization'] = 'Bearer ' + tk;
    if (body !== undefined && body !== null) h['Content-Type'] = 'application/json';
    if (extra) Object.keys(extra).forEach(function (k) { h[k] = extra[k]; });
    return fetch(path, { method: method, headers: h, body: body == null ? undefined : JSON.stringify(body) })
      .then(function (res) {
        return res.text().then(function (txt) {
          var d = null;
          try { d = txt ? JSON.parse(txt) : null; } catch (e) { d = null; }
          if (!res.ok) {
            var msg = '';
            if (d && d.error) msg = typeof d.error === 'string' ? d.error : (d.error.message || JSON.stringify(d.error));
            if (!msg) msg = (txt || ('HTTP ' + res.status));
            var err = new Error(msg); err.status = res.status; err.body = d; throw err;
          }
          return d;
        });
      });
  }
  function sql(q) { return api('POST', '/v2/sql', { sql: q }); }

  function toast(msg, kind) {
    var host = document.getElementById('toast-host');
    if (!host) { return; }
    var el = document.createElement('div');
    el.className = 'toast' + (kind ? ' ' + kind : '');
    el.textContent = msg;
    host.appendChild(el);
    setTimeout(function () { if (el.parentNode) { el.parentNode.removeChild(el); } }, kind === 'error' ? 6000 : 2600);
  }

  function ask(msg, okLabel) {
    return new Promise(function (resolve) {
      var wrap = document.createElement('div');
      wrap.className = 'wbc-wrap';
      wrap.innerHTML = '<div class="wbc"><div class="wbc-msg"></div>'
        + '<div class="wbc-btns"><button class="wbtn" data-no>取消</button>'
        + '<button class="wbtn pri" data-yes></button></div></div>';
      wrap.querySelector('.wbc-msg').textContent = msg;
      wrap.querySelector('[data-yes]').textContent = okLabel || '确定';
      wrap.addEventListener('click', function (e) {
        if (e.target === wrap || (e.target.closest && e.target.closest('[data-no]'))) {
          wrap.remove(); resolve(false);
        } else if (e.target.closest && e.target.closest('[data-yes]')) {
          wrap.remove(); resolve(true);
        }
      });
      document.body.appendChild(wrap);
      var y = wrap.querySelector('[data-yes]');
      if (y) y.focus();
    });
  }

  /* ---------------- 库与表名 ---------------- */
  // 全名规则：默认库不带前缀。这样老库里的 14 张表仍是 orders，不需要任何迁移，
  // 而新库的表一眼能看出归属（shop.orders）。
  function fullOf(db, t) { return (!db || db === 'main' || t.indexOf('.') > 0) ? t : db + '.' + t; }
  function dbOf(full) { var i = full.indexOf('.'); return i > 0 ? full.slice(0, i) : 'main'; }
  function shortOf(full) { var i = full.indexOf('.'); return i > 0 ? full.slice(i + 1) : full; }
  function isSysTable(t) { return t.indexOf('__') === 0; }

  // 带库的 SQL：库名只走 SHOW/DESCRIBE 这类按库定位的语句，其余语句用全名表名。
  function sqlIn(db, q) { return api('POST', '/v2/sql', { sql: q, db: db }); }

  // 需要用户填一个名字（建库）时的浮层。不用 window.prompt：它会把整个页面卡住，
  // 自动化与真实用户都会被它挡住（confirm 已经踩过这个坑）。
  function askText(msg, def, okLabel, placeholder) {
    return new Promise(function (resolve) {
      var wrap = document.createElement('div');
      wrap.className = 'wbc-wrap';
      wrap.innerHTML = '<div class="wbc"><div class="wbc-msg"></div>'
        + '<input class="wbtn-input" spellcheck="false" autocomplete="off">'
        + '<div class="wbc-btns"><button class="wbtn" data-no>取消</button>'
        + '<button class="wbtn pri" data-yes></button></div></div>';
      wrap.querySelector('.wbc-msg').textContent = msg;
      wrap.querySelector('[data-yes]').textContent = okLabel || '确定';
      var input = wrap.querySelector('.wbtn-input');
      input.value = def || '';
      input.placeholder = placeholder || '';
      var done = function (v) { wrap.remove(); resolve(v); };
      wrap.addEventListener('click', function (e) {
        if (e.target === wrap || (e.target.closest && e.target.closest('[data-no]'))) { done(null); }
        else if (e.target.closest && e.target.closest('[data-yes]')) {
          var v = input.value.trim();
          if (!v) { input.focus(); return; }
          done(v);
        }
      });
      input.addEventListener('keydown', function (e) {
        if (e.key === 'Enter') { e.preventDefault(); var v = input.value.trim(); if (v) done(v); }
        else if (e.key === 'Escape') { e.preventDefault(); done(null); }
      });
      document.body.appendChild(wrap);
      input.focus();
      input.select();
    });
  }

  /* ---------------- 状态 ---------------- */
  var S = {
    // dbs 是库清单（/v2/databases），tabTables 是「库名 → 库内表名」，cur 是当前库。
    // table 在全代码里一律是**全名**（shop.orders）；默认库的表不加前缀（orders）。
    dbs: [], tabTables: {}, cur: 'main',
    tables: [], sys: [], filter: '', sel: null,
    cols: {}, open: { 'd:main': true },
    tabs: [], activeId: null, seq: 0,
    info: null, ha: null, snap: null, ok: false, host: location.host
  };

  var TYPES = ['text', 'int', 'bigint', 'smallint', 'decimal', 'float', 'double', 'bool', 'date', 'timestamp', 'time', 'json', 'jsonb', 'uuid', 'bytea'];

  function tabById(id) { for (var i = 0; i < S.tabs.length; i++) { if (S.tabs[i].id === id) { return S.tabs[i]; } } return null; }
  function activeTab() { return tabById(S.activeId); }
  function paneOf(t) { return document.getElementById('pane-' + t.id); }

  /* ---------------- 元数据 ---------------- */
  function colsOf(table) {
    if (S.cols[table]) return Promise.resolve(S.cols[table]);
    return sql('DESCRIBE ' + table).then(function (d) {
      var cols = (d.rows || []).map(function (r) {
        return { column: r[0], type: r[1] || 'text', key: r[2] || '', index: r[3] || '', constraints: r[4] || '' };
      });
      S.cols[table] = cols;
      return cols;
    });
  }

  function colMeta(tab, name) {
    var list = tab.cols || [];
    for (var i = 0; i < list.length; i++) { if (list[i].column === name) { return list[i]; } }
    return { column: name, type: 'text' };
  }
  function isNumType(t) { return /^(int|int2|int4|int8|bigint|smallint|serial|bigserial|float|float4|float8|double|real|numeric|decimal|money)$/i.test(t || ''); }
  function isBoolType(t) { return /^bool/i.test(t || ''); }

  function lit(v, type) {
    if (v === null || v === undefined) return 'NULL';
    if (isNumType(type)) {
      var s = String(v).trim();
      return (s === '' || isNaN(Number(s))) ? 'NULL' : s;
    }
    if (isBoolType(type)) {
      var b = String(v).trim().toLowerCase();
      return (b === '1' || b === 'true' || b === 't' || b === 'yes') ? 'true' : 'false';
    }
    return "'" + String(v).replace(/'/g, "''") + "'";
  }

  /* ---------------- 对象树 ---------------- */
  var treeEl = document.getElementById('wb-tree');

  function token() {
    try { return localStorage.getItem('lidb_token') || ''; } catch (e) { return ''; }
  }

  // 没凭据时服务端只回 "missing or invalid API key"，照着显示等于骂用户；这里翻成人话
  function treeErrText(e) {
    var msg = (e && e.message) || String(e);
    if (!token() || /API key|unauthor/i.test(msg)) return '未登录：点右上「登录」用账号密码连接';
    return msg;
  }

  function loadDBs() {
    return api('GET', '/v2/databases').then(function (d) {
      S.dbs = (d.databases || []).map(function (x) {
        return { name: x.name, tables: x.tables, def: !!x['default'] };
      });
      if (!S.dbs.length) { S.dbs = [{ name: 'main', tables: 0, def: true }]; }
      if (!S.dbs.some(function (x) { return x.name === S.cur; })) {
        var d0 = S.dbs.filter(function (x) { return x.def; })[0] || S.dbs[0];
        S.cur = d0.name;
      }
      return S.dbs;
    });
  }

  function loadTablesOf(db) {
    return sqlIn(db, 'SHOW TABLES').then(function (d) {
      S.tabTables[db] = (d.rows || []).map(function (r) { return r[0]; }).filter(Boolean).sort();
      return S.tabTables[db];
    });
  }

  function refreshTree() {
    return loadDBs().then(function (dbs) {
      // 库通常个位数，一次刷新把所有库的表都拉齐，比「点开才拉」更可预期：
      // 表数徽标与展开后的行数不会对不上。
      return Promise.all(dbs.map(function (d) {
        return loadTablesOf(d.name).catch(function () { return []; });
      })).then(function () {
        S.ok = true;
        var cur = S.tabTables[S.cur] || [];
        S.tables = cur.filter(function (t) { return !isSysTable(t); });
        S.sys = cur.filter(isSysTable);
        renderTree();
        renderStatus();
        return S.tables.length;
      });
    }).catch(function (e) {
      S.ok = false;
      treeEl.innerHTML = '<div class="tree-empty">' + esc(treeErrText(e)) + '</div>';
      renderStatus();
    });
  }

  function treeRow(o) {
    var cls = 'tn-row lv' + o.lv + (o.sel ? ' sel' : '');
    var tw = o.tw === false ? '<span class="twisty none"></span>'
      : '<span class="twisty' + (o.open ? ' open' : '') + '"' + (o.twKey ? ' data-tw="' + esc(o.twKey) + '"' : '') + '></span>';
    var attrs = '';
    if (o.db) attrs += ' data-db="' + esc(o.db) + '"';
    if (o.table) attrs += ' data-t="' + esc(o.table) + '"';
    if (o.col) attrs += ' data-col="' + esc(o.col) + '"';
    if (o.act) attrs += ' data-act="' + esc(o.act) + '"';
    var right = o.right ? '<span class="cnt">' + esc(o.right) + '</span>' : '';
    return '<div class="' + cls + '"' + attrs + '>' + tw + (o.icon ? ic(o.icon) : '') + '<span class="lb">' + esc(o.label) + '</span>' + right + '</div>';
  }

  function renderTree() {
    var q = (S.filter || '').trim().toLowerCase();
    var match = function (db, t) {
      if (!q) return true;
      if (t.toLowerCase().indexOf(q) >= 0) return true;
      var cols = S.cols[fullOf(db, t)] || [];
      return cols.some(function (c) { return c.column.toLowerCase().indexOf(q) >= 0; });
    };
    var h = '';
    h += treeRow({ lv: 0, icon: 'database', label: 'lidb', open: true, tw: false, act: 'conn', right: location.port || '' });
    var totalShown = 0;
    S.dbs.forEach(function (db) {
      var all = S.tabTables[db.name] || [];
      var user = all.filter(function (t) { return !isSysTable(t); });
      var sys = all.filter(isSysTable);
      var shown = user.filter(function (t) { return match(db.name, t); });
      // 搜索命中在别的库里时把它展开：否则用户会以为「没有这个表」
      var open = q ? (shown.length > 0 || S.open['d:' + db.name]) : !!S.open['d:' + db.name];
      totalShown += shown.length;
      h += treeRow({
        lv: 1, icon: 'database', label: db.name, db: db.name, act: 'db',
        open: open, twKey: 'd:' + db.name, sel: S.cur === db.name,
        right: user.length + (db.def ? ' · 默认' : '')
      });
      if (!open) return;
      if (!all.length) {
        h += '<div class="tree-empty ind">空库：右键「新建表」</div>';
        return;
      }
      shown.forEach(function (t) {
        var full = fullOf(db.name, t);
        var topen = !!S.open['t:' + full];
        h += treeRow({ lv: 2, icon: 'table', label: t, table: full, act: 'data', open: topen, twKey: 't:' + full, sel: S.sel === full });
        if (topen && S.cols[full]) {
          S.cols[full].forEach(function (c) {
            h += treeRow({ lv: 3, icon: c.key === 'PRI' ? 'lock' : 'hash', label: c.column, table: full, col: c.column, tw: false, right: c.type });
          });
        }
      });
      if (sys.length) {
        h += '<div class="tree-h ind">' + ic('server') + '系统<span class="cnt">' + sys.length + '</span></div>';
        sys.forEach(function (t) {
          var full = fullOf(db.name, t);
          var topen = !!S.open['t:' + full];
          h += treeRow({ lv: 2, icon: 'server', label: t, table: full, act: 'data', open: topen, twKey: 't:' + full, sel: S.sel === full });
          if (topen && S.cols[full]) {
            S.cols[full].forEach(function (c) {
              h += treeRow({ lv: 3, icon: 'hash', label: c.column, table: full, col: c.column, tw: false, right: c.type });
            });
          }
        });
      }
    });
    if (q && totalShown === 0) h += '<div class="tree-empty">没有匹配的对象</div>';
    treeEl.innerHTML = h;
    var miss = Object.keys(S.open).filter(function (k) {
      return k.indexOf('t:') === 0 && S.open[k] && !S.cols[k.slice(2)];
    });
    if (miss.length) {
      Promise.all(miss.map(function (k) { return colsOf(k.slice(2)).catch(function () { return null; }); }))
        .then(function () { renderTree(); });
    }
  }

  treeEl.addEventListener('click', function (e) {
    var tw = e.target.closest('[data-tw]');
    if (tw) {
      var key = tw.getAttribute('data-tw');
      if (key.indexOf('t:') === 0) {
        var t = key.slice(2);
        if (S.open[key] && S.cols[t]) { S.open[key] = false; renderTree(); return; }
        S.open[key] = true;
        if (!S.cols[t]) { colsOf(t).then(renderTree, function (er) { toast(er.message, 'error'); }); }
        else { renderTree(); }
      } else {
        S.open[key] = !S.open[key];
        // 展开库时顺手把它设为当前库：接下来「新建表」落在哪一库，取决于这里
        if (S.open[key] && key.indexOf('d:') === 0) { setCurDB(key.slice(2)); }
        renderTree();
      }
      return;
    }
    var row = e.target.closest('.tn-row');
    if (!row) return;
    var db = row.getAttribute('data-db');
    var t2 = row.getAttribute('data-t');
    var col = row.getAttribute('data-col');
    if (col) { openStruct(t2, col); return; }
    if (t2) { S.sel = t2; setCurDB(dbOf(t2)); renderTree(); openData(t2); return; }
    if (db) { setCurDB(db); S.open['d:' + db] = true; renderTree(); refreshAside(activeTab()); }
  });

  function setCurDB(db) {
    if (!db || S.cur === db) return;
    S.cur = db;
    try { localStorage.setItem(CURDB_KEY, db); } catch (e) { /* ignore */ }
    var cur = S.tabTables[db] || [];
    S.tables = cur.filter(function (t) { return !isSysTable(t); });
    S.sys = cur.filter(isSysTable);
    renderStatus();
  }

  treeEl.addEventListener('contextmenu', function (e) {
    var row = e.target.closest('.tn-row');
    if (!row) return;
    var dbAttr = row.getAttribute('data-db');
    var t = row.getAttribute('data-t');
    if (dbAttr && !t) {
      e.preventDefault();
      var isDef = (S.dbs.filter(function (x) { return x.name === dbAttr; })[0] || {}).def;
      setCurDB(dbAttr);
      renderTree();
      var items = [
        { label: '新建表', icon: 'plus', fn: function () { openDesign(null, dbAttr); } },
        { label: '新建查询', icon: 'terminal', fn: function () { openQuery('SELECT * FROM ' + fullOf(dbAttr, (S.tabTables[dbAttr] || [])[0] || '') + ' LIMIT 100;', dbAttr); } },
        { label: '刷新', icon: 'refresh', fn: function () { refreshTree(); } },
        { sep: true },
        { label: '复制库名', icon: 'copy', fn: function () { copyText(dbAttr); } }
      ];
      if (!isDef) {
        items.push({ sep: true });
        items.push({ label: '删除库', icon: 'trash', dan: true, fn: function () { dropDatabase(dbAttr); } });
      }
      showMenu(e.clientX, e.clientY, items);
      return;
    }
    if (!t) {
      e.preventDefault();
      showMenu(e.clientX, e.clientY, [
        { label: '新建数据库', icon: 'database', fn: newDatabase },
        { label: '新建表', icon: 'plus', fn: function () { openDesign(null, S.cur); } },
        { label: '新建查询', icon: 'terminal', fn: function () { openQuery('', S.cur); } },
        { sep: true },
        { label: '刷新', icon: 'refresh', fn: function () { S.cols = {}; refreshTree(); } }
      ]);
      return;
    }
    e.preventDefault();
    var col = row.getAttribute('data-col');
    if (col) {
      showMenu(e.clientX, e.clientY, [
        { label: '查看结构', icon: 'table', fn: function () { openStruct(t, col); } },
        { label: '复制列名', icon: 'copy', fn: function () { copyText(col); } }
      ]);
      return;
    }
    showMenu(e.clientX, e.clientY, [
      { label: '浏览数据', icon: 'grid', fn: function () { S.sel = t; renderTree(); openData(t); } },
      { label: '查看结构', icon: 'list', fn: function () { S.sel = t; renderTree(); openStruct(t); } },
      { label: '设计表', icon: 'wrench', fn: function () { S.sel = t; renderTree(); openDesign(t); } },
      { label: '插入行', icon: 'plus', fn: function () { S.sel = t; renderTree(); startNewRow(t); } },
      { label: '新建查询', icon: 'terminal', fn: function () { openQuery('SELECT * FROM ' + t + ' LIMIT 100;'); } },
      { sep: true },
      { label: '复制表名', icon: 'copy', fn: function () { copyText(t); } },
      { label: '删除表', icon: 'trash', dan: true, fn: function () { dropTable(t); } }
    ]);
  });

  function copyText(s) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(s).then(function () { toast('已复制 ' + s); }, function () { toast('复制失败', 'error'); });
    } else { toast('浏览器不允许写剪贴板', 'error'); }
  }

  async function dropTable(t) {
    if (!(await ask('删除表 ' + t + '？\n该操作不可回滚。', '删除表'))) return;
    var done = function () {
      toast('已删除 ' + t);
      delete S.cols[t];
      var tb = S.tabs.filter(function (x) { return x.table === t; })[0];
      if (tb) closeTab(tb.id);
      refreshTree();
    };
    // 浮层已经把「删表不可回滚」问过一次，直接把确认头带上：
    // 否则先发一次必然被守卫拒的请求，console 里那条 403 会被当成真故障
    api('POST', '/v2/sql', { sql: 'DROP TABLE ' + t }, { 'X-LIDB-Danger': t })
      .then(done)
      .catch(function (e) { toast(e.message, 'error'); });
  }

  async function dropDatabase(db) {
    if (!(await ask('删除数据库 ' + db + '？\n该库下所有表与其中的数据都会被删除，不可回滚。', '删除库'))) return;
    var q = 'DROP DATABASE ' + db;
    var done = function () {
      toast('已删除数据库 ' + db);
      S.open['d:' + db] = false;
      if (S.cur === db) { S.cur = 'main'; }
      S.tabs.slice().forEach(function (t) { if (t.table && dbOf(t.table) === db) { closeTab(t.id); } });
      refreshTree();
    };
    // 同上：浮层里已确认过删库，确认头一次带上
    api('POST', '/v2/sql', { sql: q }, { 'X-LIDB-Danger': db }).then(done)
      .catch(function (e) { toast(e.message, 'error'); });
  }

  function newDatabase() {
    askText('新建数据库：库是表的容器，库内表在 SQL 里写成 db.表名（如 shop.orders）', '', '创建', '如 shop').then(function (name) {
      if (!name) return;
      if (name === 'main') { toast('main 是默认库，不能新建', 'error'); return; }
      api('POST', '/v2/databases', { name: name }).then(function () {
        toast('已创建数据库 ' + name);
        S.cur = name;
        S.open['d:' + name] = true;
        return refreshTree();
      }).catch(function (e) { toast(e.message, 'error'); });
    });
  }

  /* ---------------- 右键菜单 ---------------- */
  var menuEl = document.getElementById('wb-menu');
  function hideMenu() { if (menuEl) { menuEl.hidden = true; menuEl.innerHTML = ''; } }
  function showMenu(x, y, items) {
    if (!menuEl) return;
    var h = '';
    items.forEach(function (it, i) {
      if (it.sep) { h += '<div class="msep"></div>'; return; }
      h += '<div class="mi' + (it.dan ? ' dan' : '') + '" data-i="' + i + '">' + (it.icon ? ic(it.icon) : '') + '<span>' + esc(it.label) + '</span></div>';
    });
    menuEl.innerHTML = h;
    menuEl.hidden = false;
    var w = menuEl.offsetWidth, hh = menuEl.offsetHeight;
    var left = Math.min(x, window.innerWidth - w - 6);
    var top = Math.min(y, window.innerHeight - hh - 6);
    menuEl.style.left = left + 'px';
    menuEl.style.top = top + 'px';
    menuEl.onclick = function (e) {
      var mi = e.target.closest('.mi');
      if (!mi) return;
      var it = items[+mi.getAttribute('data-i')];
      hideMenu();
      if (it && it.fn) it.fn();
    };
  }
  document.addEventListener('mousedown', function (e) {
    if (menuEl && !menuEl.hidden && !e.target.closest('#wb-menu')) hideMenu();
  });
  document.addEventListener('keydown', function (e) { if (e.key === 'Escape') hideMenu(); });

  /* ---------------- 标签 ---------------- */
  function renderTabs() {
    var h = '';
    S.tabs.forEach(function (t) {
      h += '<div class="wb-tab' + (t.id === S.activeId ? ' active' : '') + '" data-tab="' + t.id + '" title="' + esc(t.title || t.label) + '">'
        + ic(t.icon || 'table') + '<span class="lb">' + esc(t.label) + '</span>'
        + '<button class="x" data-close="' + t.id + '">×</button></div>';
    });
    if (!S.tabs.length) {
      h = '<div class="wb-tab active"><span class="lb">起始页</span></div>';
    }
    document.getElementById('wb-tabs').innerHTML = h;
  }

  function syncPanes() {
    var host = document.getElementById('wb-panes');
    S.tabs.forEach(function (t) {
      if (!document.getElementById('pane-' + t.id)) {
        var d = document.createElement('div');
        d.className = 'wb-pane';
        d.id = 'pane-' + t.id;
        host.appendChild(d);
      }
    });
    $$('.wb-pane', host).forEach(function (p) {
      var on = p.id === 'pane-' + S.activeId;
      p.classList.toggle('active', on);
    });
  }

  function openTab(o) {
    var same = null;
    S.tabs.forEach(function (t) {
      if (t.type === o.type && (t.table || '') === (o.table || '') && t.type !== 'query') { same = t; }
    });
    if (same) { activateTab(same.id); return same; }
    var t = {
      id: 't' + (++S.seq), type: o.type, table: o.table || '',
      label: o.label || o.table || '查询', title: o.title || '',
      icon: o.icon || 'table', isNew: !!o.isNew,
      st: { offset: 0, limit: 100, where: '', sort: null, sel: {}, newRow: false }
    };
    S.tabs.push(t);
    renderTabs(); syncPanes(); mountTab(t);
    S.activeId = t.id;
    renderTabs(); syncPanes();
    refreshAside(t); renderStatus();
    return t;
  }

  function activateTab(id) {
    S.activeId = id;
    renderTabs(); syncPanes();
    var t = tabById(id);
    if (t && t.type === 'data' && !t.loaded) { loadRows(t); }
    refreshAside(t);
    renderStatus();
    var ta = t && $('[data-role=sql]', paneOf(t));
    if (ta) ta.focus();
  }

  function closeTab(id) {
    var i = -1;
    S.tabs.forEach(function (t, k) { if (t.id === id) i = k; });
    if (i < 0) return;
    S.tabs.splice(i, 1);
    var pane = document.getElementById('pane-' + id);
    if (pane && pane.parentNode) pane.parentNode.removeChild(pane);
    if (S.activeId === id) {
      var next = S.tabs[Math.min(i, S.tabs.length - 1)];
      S.activeId = next ? next.id : null;
    }
    renderTabs(); syncPanes(); refreshAside(activeTab()); renderStatus();
  }

  document.getElementById('wb-tabs').addEventListener('contextmenu', function (e) {
    var el = e.target.closest('[data-tab]');
    if (!el) return;
    e.preventDefault();
    var id = el.getAttribute('data-tab');
    showMenu(e.clientX, e.clientY, [
      { label: '关闭', icon: 'close', fn: function () { closeTab(id); } },
      { label: '关闭其他', icon: 'close', fn: function () { S.tabs.slice().forEach(function (t) { if (t.id !== id) closeTab(t.id); }); } },
      { label: '关闭全部', icon: 'close', fn: function () { S.tabs.slice().forEach(function (t) { closeTab(t.id); }); } }
    ]);
  });

  document.getElementById('wb-tabs').addEventListener('click', function (e) {
    var x = e.target.closest('[data-close]');
    if (x) { closeTab(x.getAttribute('data-close')); return; }
    var tab = e.target.closest('[data-tab]');
    if (tab) activateTab(tab.getAttribute('data-tab'));
  });

  function mountTab(t) {
    if (t.type === 'data') mountData(t);
    else if (t.type === 'query') mountQuery(t);
    else if (t.type === 'design') mountDesign(t);
    else if (t.type === 'struct') mountStruct(t);
  }

  /* ---------------- 公共：工具条按钮 ---------------- */
  function btn(a, icon, label, cls) {
    return '<button class="tb' + (cls ? ' ' + cls : '') + '" data-a="' + a + '">'
      + ic(icon) + '<span>' + label + '</span></button>';
  }

  /* ---------------- 数据视图 ---------------- */
  function openData(table) { openTab({ type: 'data', table: table, label: table, icon: 'table' }); }

  function mountData(tab) {
    var p = paneOf(tab);
    var pkHint = '';
    p.innerHTML =
      '<div class="ptool">'
      + btn('reload', 'refresh', '刷新')
      + btn('add', 'plus', '新增行', 'pri')
      + btn('del', 'trash', '删除行')
      + '<span class="sep"></span>'
      + '<input class="where" data-role="where" placeholder="WHERE 子句，回车应用" value="" spellcheck="false" autocomplete="off">'
      + btn('where', 'filter', '筛选')
      + btn('clearw', 'close', '清除')
      + '<span class="sep"></span>'
      + btn('export', 'download', '导出 CSV')
      + '<span class="grow"></span><span class="hint" data-role="hint"></span>'
      + '</div>'
      + '<div class="grid-wrap" data-role="grid"><div class="dg-empty">载入中…</div></div>'
      + '<div class="dg-foot" data-role="foot"></div>';
    bindData(p, tab);
    loadRows(tab);
    return pkHint;
  }

  function loadRows(tab) {
    var p = paneOf(tab);
    if (!p) return;
    var grid = $('[data-role=grid]', p);
    if (grid) grid.innerHTML = '<div class="dg-empty">载入中…</div>';
    colsOf(tab.table).then(function (cols) {
      tab.cols = cols;
      tab.pk = cols.filter(function (c) { return c.key === 'PRI'; }).map(function (c) { return c.column; });
      var ord = '';
      if (tab.st.sort) ord = tab.st.sort.col + (tab.st.sort.dir === 'desc' ? ' DESC' : ' ASC');
      else if (tab.pk.length) ord = tab.pk.join(', ');
      var q = 'SELECT * FROM ' + tab.table
        + (tab.st.where ? ' WHERE ' + tab.st.where : '')
        + (ord ? ' ORDER BY ' + ord : '')
        + ' LIMIT ' + tab.st.limit + ' OFFSET ' + tab.st.offset;
      tab.lastSQL = q;
      var t0 = now();
      return sql(q).then(function (d) {
        tab.ms = Math.round(now() - t0);
        tab.rows = d.rows || [];
        tab.columns = d.columns || [];
        tab.loaded = true;
        // 无主键：列头不可点排序（保证翻页稳定），但展示列类型
        var hint = $('[data-role=hint]', p);
        if (hint) hint.textContent = tab.pk.length ? '双击单元格改值' : '无主键：只读，可用 SQL 页修改';
        if (tab.pk.length && !tab.st.sort) tab.st.sort = { col: tab.pk[0], dir: 'asc' };
        return countRows(tab);
      }).then(function (n) {
        tab.total = n;
        renderGrid(tab);
        renderFoot(tab);
        refreshAside(tab);
        renderStatus();
      });
    }).catch(function (e) {
      if (grid) grid.innerHTML = '<div class="dg-empty">' + esc(e.message) + '</div>';
      renderFoot(tab, e);
    });
  }

  function countRows(tab) {
    if (tab.totalCache && tab.totalCache.where === tab.st.where) return Promise.resolve(tab.totalCache.n);
    var q = 'SELECT COUNT(*) AS n FROM ' + tab.table + (tab.st.where ? ' WHERE ' + tab.st.where : '');
    return sql(q).then(function (d) {
      var n = (d.rows && d.rows[0]) ? d.rows[0][0] : null;
      tab.totalCache = { where: tab.st.where, n: n };
      return n;
    }).catch(function () { return null; });
  }

  function renderGrid(tab) {
    var p = paneOf(tab);
    if (!p) return;
    var grid = $('[data-role=grid]', p);
    if (!grid) return;
    if (!tab.columns || !tab.columns.length) { grid.innerHTML = '<div class="dg-empty">无列</div>'; return; }
    var h = '<table class="dg"><thead><tr><th class="ck"><input type="checkbox" data-role="all"></th><th class="rn">#</th>';
    tab.columns.forEach(function (c) {
      var meta = colMeta(tab, c);
      var sk = '';
      if (tab.st.sort && tab.st.sort.col === c) sk = ' <span class="sk">' + (tab.st.sort.dir === 'desc' ? '▼' : '▲') + '</span>';
      h += '<th class="sortable" data-sort="' + esc(c) + '" title="' + esc(c + ' · ' + (meta.type || '')) + '">' + esc(c) + sk + '<span class="t">' + esc(meta.type || '') + '</span></th>';
    });
    h += '<th class="filler"></th></tr></thead><tbody>';
    if (tab.st.newRow) h += newRowHTML(tab);
    (tab.rows || []).forEach(function (row, i) {
      var on = !!tab.st.sel[i];
      h += '<tr' + (on ? ' class="sel"' : '') + ' data-row="' + i + '">';
      h += '<td class="ck"><input type="checkbox" data-sel="' + i + '"' + (on ? ' checked' : '') + '></td>';
      h += '<td class="rn">' + (tab.st.offset + i + 1) + '</td>';
      tab.columns.forEach(function (c, j) {
        var v = row[j];
        var cls = v === null ? 'null-c' : (isNumType(colMeta(tab, c).type) ? 'num' : '');
        h += '<td class="' + cls + '" data-r="' + i + '" data-c="' + j + '" title="' + esc(v === null ? 'NULL' : v) + '">'
          + (v === null ? '<span class="null">NULL</span>' : esc(v)) + '</td>';
      });
      h += '<td class="filler"></td></tr>';
    });
    if (!tab.st.newRow) {
      h += '<tr class="dg-add" data-addrow="1"><td class="ck"></td><td class="rn">+</td>'
        + '<td class="addcell" colspan="' + (tab.columns.length + 1) + '">新增一行</td></tr>';
    }
    h += '</tbody></table>';
    grid.innerHTML = h;
    grid.scrollTop = 0;
  }

  function newRowHTML(tab) {
    var h = '<tr class="sel" data-newrow="1"><td class="ck"></td><td class="rn">+</td>';
    tab.columns.forEach(function (c, j) {
      var meta = colMeta(tab, c);
      h += '<td class="edit"><input type="text" data-nv="' + j + '" placeholder="' + esc((meta.type || 'text') + (meta.key === 'PRI' ? ' · PK' : '')) + '"></td>';
    });
    return h + '<td class="filler"></td></tr>';
  }

  function renderFoot(tab, err) {
    var p = paneOf(tab);
    if (!p) return;
    var foot = $('[data-role=foot]', p);
    if (!foot) return;
    if (err) { foot.innerHTML = '<span class="sql">' + esc(err.message) + '</span>'; return; }
    var off = tab.st.offset, lim = tab.st.limit, rows = (tab.rows || []).length;
    var total = tab.total;
    var from = rows ? off + 1 : 0, to = off + rows;
    var last = total ? Math.ceil(total / lim) : null;
    var page = Math.floor(off / lim) + 1;
    var canPrev = off > 0, canNext = rows >= lim;
    var h = '<span class="sql" title="' + esc(tab.lastSQL || '') + '">' + esc(tab.lastSQL || '') + '</span>';
    if (tab.st.newRow) {
      h += '<button class="wbtn pri" data-a="savenew">保存 (Enter)</button><button class="wbtn" data-a="cancelnew">取消</button>';
    }
    h += '<span class="rows">' + (rows ? (from + '–' + to) : '0') + (total != null ? ' / ' + fmt(total) : '') + '</span>';
    h += '<span class="pg">'
      + '<button data-a="first"' + (canPrev ? '' : ' disabled') + '>|‹</button>'
      + '<button data-a="prev"' + (canPrev ? '' : ' disabled') + '>‹</button>'
      + '<span class="rows">' + page + (last ? ' / ' + last : '') + '</span>'
      + '<button data-a="next"' + (canNext ? '' : ' disabled') + '>›</button>'
      + '<button data-a="last"' + (last ? '' : ' disabled') + '>›|</button>'
      + '</span>'
      + '<select data-role="lim">' + [50, 100, 200, 500].map(function (n) {
        return '<option value="' + n + '"' + (n === lim ? ' selected' : '') + '>' + n + '</option>';
      }).join('') + '</select>'
      + '<span class="rows">' + (tab.ms != null ? tab.ms + ' ms' : '') + '</span>';
    foot.innerHTML = h;
  }

  function bindData(p, tab) {
    p.addEventListener('click', function (e) {
      var b = e.target.closest('[data-a]');
      if (b) { actData(tab, b.getAttribute('data-a')); return; }
      var th = e.target.closest('th[data-sort]');
      if (th) { sortBy(tab, th.getAttribute('data-sort')); return; }
      if (e.target.closest('tr[data-addrow]')) { actData(tab, 'add'); }
    });
    p.addEventListener('change', function (e) {
      var el = e.target;
      if (el.matches('[data-sel]')) {
        var k = el.getAttribute('data-sel');
        if (el.checked) tab.st.sel[k] = true; else delete tab.st.sel[k];
        var tr = el.closest('tr');
        if (tr) tr.classList.toggle('sel', el.checked);
      } else if (el.matches('[data-role=all]')) {
        var on = el.checked;
        tab.st.sel = {};
        $$('tbody input[data-sel]', p).forEach(function (cb) {
          cb.checked = on;
          var k2 = cb.getAttribute('data-sel');
          if (on) tab.st.sel[k2] = true;
          var tr2 = cb.closest('tr');
          if (tr2) tr2.classList.toggle('sel', on);
        });
      } else if (el.matches('[data-role=lim]')) {
        tab.st.limit = +el.value;
        tab.st.offset = 0;
        tab.st.sel = {};
        loadRows(tab);
      }
    });
    p.addEventListener('dblclick', function (e) {
      var td = e.target.closest('td[data-r]');
      if (td) beginEdit(tab, td);
    });
    p.addEventListener('keydown', function (e) {
      if (e.target.matches('[data-role=where]') && e.key === 'Enter') { applyWhere(tab); }
      else if (e.target.matches('[data-nv]') && e.key === 'Enter') { saveNew(tab); }
      else if (e.key === 'Escape' && tab.st.newRow) { tab.st.newRow = false; renderGrid(tab); renderFoot(tab); }
    });
  }

  // 从对象树右键「插入行」进来：可能还没开这个表的数据页，先把页开出来并等结构就绪
  function startNewRow(table) {
    var t = dataTabOf(table);
    if (!t) {
      openData(table);
      t = dataTabOf(table);
    }
    if (!t) { toast('打开数据页失败', 'error'); return; }
    activateTab(t.id);
    var go = function () { actData(t, 'add'); };
    if (t.pk && t.pk.length) { go(); return; }
    colsOf(table).then(function (cols) {
      t.cols = cols;
      t.pk = cols.filter(function (c) { return c.key === 'PRI'; }).map(function (c) { return c.column; });
      go();
    }).catch(function (e) { toast(e.message || String(e), 'error'); });
  }

  function dataTabOf(table) {
    return S.tabs.filter(function (x) { return x.type === 'data' && x.table === table; })[0];
  }

  function actData(tab, a) {
    var p = paneOf(tab);
    if (a === 'reload') { tab.st.sel = {}; loadRows(tab); return; }
    if (a === 'add') {
      if (!tab.pk.length) { toast('该表无主键，不支持内联新增', 'error'); return; }
      tab.st.newRow = true;
      renderGrid(tab); renderFoot(tab);
      var first = $('[data-nv="0"]', p);
      if (first) first.focus();
      return;
    }
    if (a === 'del') { delRows(tab); return; }
    if (a === 'where') { applyWhere(tab); return; }
    if (a === 'clearw') {
      tab.st.where = ''; tab.st.offset = 0; tab.st.sel = {};
      var w = $('[data-role=where]', p); if (w) w.value = '';
      loadRows(tab);
      return;
    }
    if (a === 'export') { exportCSV(tab); return; }
    if (a === 'savenew') { saveNew(tab); return; }
    if (a === 'cancelnew') { tab.st.newRow = false; renderGrid(tab); renderFoot(tab); return; }
    if (a === 'first') { tab.st.offset = 0; tab.st.sel = {}; loadRows(tab); return; }
    if (a === 'prev') { tab.st.offset = Math.max(0, tab.st.offset - tab.st.limit); tab.st.sel = {}; loadRows(tab); return; }
    if (a === 'next') { tab.st.offset += tab.st.limit; tab.st.sel = {}; loadRows(tab); return; }
    if (a === 'last') {
      if (!tab.total) return;
      tab.st.offset = Math.max(0, Math.floor((tab.total - 1) / tab.st.limit) * tab.st.limit);
      tab.st.sel = {};
      loadRows(tab);
    }
  }

  function applyWhere(tab) {
    var p = paneOf(tab);
    var w = $('[data-role=where]', p);
    tab.st.where = w ? w.value.trim() : '';
    tab.st.offset = 0;
    tab.st.sel = {};
    tab.totalCache = null;
    loadRows(tab);
  }

  function sortBy(tab, col) {
    if (!tab.pk.length) { toast('该表无主键，翻页无法稳定排序', 'error'); return; }
    if (tab.st.sort && tab.st.sort.col === col) {
      tab.st.sort = { col: col, dir: tab.st.sort.dir === 'asc' ? 'desc' : 'asc' };
    } else {
      tab.st.sort = { col: col, dir: 'asc' };
    }
    tab.st.offset = 0;
    tab.st.sel = {};
    loadRows(tab);
  }

  /* 单元格内联编辑：双击 → input → Enter 提交 */
  function beginEdit(tab, td) {
    if (!tab.pk.length) { toast('该表无主键，无法定位行，不能内联编辑', 'error'); return; }
    if (td.classList.contains('edit')) return;
    var i = +td.getAttribute('data-r'), j = +td.getAttribute('data-c');
    var col = tab.columns[j];
    var v = tab.rows[i][j];
    var old = td.innerHTML;
    td.classList.add('edit');
    td.innerHTML = '<input type="text" data-edit="1" value="' + esc(v === null ? '' : v) + '">';
    var inp = td.querySelector('input');
    inp.focus(); inp.select();
    inp.addEventListener('keydown', function (ev) {
      if (ev.key === 'Escape') { td.classList.remove('edit'); td.innerHTML = old; }
      else if (ev.key === 'Enter') { ev.preventDefault(); commitEdit(tab, td, i, j, inp.value, old); }
    });
  }

  function commitEdit(tab, td, i, j, val, old) {
    var p = paneOf(tab);
    var col = tab.columns[j];
    var type = colMeta(tab, col).type;
    var row = tab.rows[i];
    var set = col + ' = ' + lit(val, type);
    var where = tab.pk.map(function (k) {
      var idx = tab.columns.indexOf(k);
      return k + ' = ' + lit(row[idx], colMeta(tab, k).type);
    }).join(' AND ');
    sql('UPDATE ' + tab.table + ' SET ' + set + ' WHERE ' + where).then(function (d) {
      var n = d && d.affected != null ? d.affected : 1;
      if (!n) { toast('没有匹配行，未修改', 'error'); td.classList.remove('edit'); td.innerHTML = old; return; }
      tab.rows[i][j] = (val === '' && (isNumType(type) || isBoolType(type))) ? null : (isNumType(type) ? Number(val) : val);
      renderGrid(tab);
      toast('已更新 ' + col + ' · ' + where);
    }).catch(function (e) {
      toast(e.message, 'error');
      td.classList.remove('edit');
      td.innerHTML = old;
    });
  }

  function saveNew(tab) {
    var p = paneOf(tab);
    var inputs = $$('[data-nv]', p);
    var cols = [], vals = [];
    inputs.forEach(function (inp) {
      var v = inp.value;
      if (v === '') return;
      var j = +inp.getAttribute('data-nv');
      var c = tab.columns[j];
      cols.push(c);
      vals.push(lit(v, colMeta(tab, c).type));
    });
    if (!cols.length) { toast('至少填一列', 'error'); return; }
    var q = 'INSERT INTO ' + tab.table + ' (' + cols.join(', ') + ') VALUES (' + vals.join(', ') + ')';
    sql(q).then(function () {
      toast('已插入 · ' + cols.length + ' 列');
      tab.st.newRow = false;
      tab.totalCache = null;
      loadRows(tab);
    }).catch(function (e) { toast(e.message, 'error'); });
  }

  function delRows(tab) {
    var keys = Object.keys(tab.st.sel);
    if (!keys.length) { toast('先勾选要删除的行', 'error'); return; }
    if (!tab.pk.length) { toast('该表无主键，无法安全删除', 'error'); return; }
    var conds = keys.map(function (k) {
      var row = tab.rows[+k];
      return '(' + tab.pk.map(function (pk) {
        var idx = tab.columns.indexOf(pk);
        return pk + ' = ' + lit(row[idx], colMeta(tab, pk).type);
      }).join(' AND ') + ')';
    });
    var q = 'DELETE FROM ' + tab.table + ' WHERE ' + conds.join(' OR ');
    ask('删除 ' + keys.length + ' 行？\n\n' + q, '删除').then(function (ok) {
      if (!ok) return;
      sql(q).then(function (d) {
        toast('已删除 ' + (d && d.affected != null ? d.affected : keys.length) + ' 行');
        tab.st.sel = {};
        tab.totalCache = null;
        loadRows(tab);
      }).catch(function (e) { toast(e.message, 'error'); });
    });
  }

  function exportCSV(tab) {
    var rows = [tab.columns.slice()];
    (tab.rows || []).forEach(function (r) { rows.push(r); });
    var csv = rows.map(function (r) {
      return r.map(function (v) {
        if (v === null) return '';
        var s = String(v);
        return /[",\n]/.test(s) ? '"' + s.replace(/"/g, '""') + '"' : s;
      }).join(',');
    }).join('\r\n');
    var blob = new Blob(['\ufeff' + csv], { type: 'text/csv;charset=utf-8' });
    var a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = tab.table + '-' + new Date().toISOString().slice(0, 10) + '.csv';
    document.body.appendChild(a);
    a.click();
    setTimeout(function () { URL.revokeObjectURL(a.href); a.remove(); }, 1000);
    toast('已导出 ' + (tab.rows || []).length + ' 行');
  }

  /* ---------------- SQL 视图 ---------------- */
  function openQuery(seed, db) {
    S.queryN = (S.queryN || 0) + 1;
    var t = openTab({ type: 'query', label: '查询 ' + S.queryN, icon: 'terminal' });
    t.db = db || S.cur;
    if (seed && t.el) { t.el.value = seed; syncGutter(t); }
    return t;
  }

  function mountQuery(tab) {
    var p = paneOf(tab);
    p.innerHTML =
      '<div class="ptool">'
      + btn('run', 'play', '执行')
      + btn('runsell', 'check', '执行选中')
      + '<span class="sep"></span>'
      + '<label class="hint"><input type="checkbox" data-role="explain"> EXPLAIN</label>'
      + '<span class="sep"></span>'
      + btn('clear', 'close', '清空')
      + '<span class="grow"></span><span class="hint">Ctrl+Enter 执行 · 有选区时只跑选区</span>'
      + '</div>'
      + '<div class="sqled">'
      + '<div class="ed"><div class="gutter" data-role="gutter">1</div>'
      + '<textarea class="sql" data-role="sql" spellcheck="false" autocomplete="off" wrap="off"></textarea></div>'
      + '<div class="res"><div class="grid-wrap" data-role="grid"><div class="dg-empty">输入 SQL，Ctrl+Enter 执行</div></div>'
      + '<div class="dg-foot" data-role="foot"><span class="sql">就绪</span></div></div>'
      + '</div>';
    tab.el = $('[data-role=sql]', p);
    tab.el.value = tab.sql || '';
    tab.el.addEventListener('input', function () { tab.sql = tab.el.value; syncGutter(tab); });
    tab.el.addEventListener('scroll', function () {
      var g = $('[data-role=gutter]', p);
      if (g) g.scrollTop = tab.el.scrollTop;
    });
    tab.el.addEventListener('keydown', function (e) {
      if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) { e.preventDefault(); runSQL(tab, false); }
      if (e.key === 'Tab') {
        e.preventDefault();
        var s = tab.el.selectionStart, en = tab.el.selectionEnd;
        tab.el.value = tab.el.value.slice(0, s) + '  ' + tab.el.value.slice(en);
        tab.el.selectionStart = tab.el.selectionEnd = s + 2;
        syncGutter(tab);
      }
    });
    p.addEventListener('click', function (e) {
      var b = e.target.closest('[data-a]');
      if (!b) return;
      var a = b.getAttribute('data-a');
      if (a === 'run') runSQL(tab, false);
      else if (a === 'runsell') runSQL(tab, true);
      else if (a === 'clear') { tab.el.value = ''; tab.sql = ''; syncGutter(tab); tab.el.focus(); }
    });
    syncGutter(tab);
    if (tab.sql) setTimeout(function () { tab.el.focus(); }, 30);
  }

  function syncGutter(tab) {
    var p = paneOf(tab);
    if (!p) return;
    var g = $('[data-role=gutter]', p);
    if (!g) return;
    var n = (tab.el.value.match(/\n/g) || []).length + 1;
    var h = '';
    for (var i = 1; i <= Math.max(n, 1); i++) h += i + '<br>';
    g.innerHTML = h;
  }

  function runSQL(tab, onlySel) {
    var p = paneOf(tab);
    var q = tab.el.value;
    if (onlySel && tab.el.selectionEnd > tab.el.selectionStart) {
      q = q.slice(tab.el.selectionStart, tab.el.selectionEnd);
    }
    if (!q.trim()) { toast('SQL 为空', 'error'); return; }
    var explain = $('[data-role=explain]', p);
    if (explain && explain.checked) q = 'EXPLAIN ' + q.replace(/;\s*$/, '');
    var grid = $('[data-role=grid]', p), foot = $('[data-role=foot]', p);
    grid.innerHTML = '<div class="dg-empty">执行中…</div>';
    var t0 = now();
    // 带上库：用户在这张 SQL 页里写裸表名（FROM orders）时，落到的是当前选中的库
    api('POST', '/v2/sql', { sql: q, db: tab.db || S.cur }).then(function (d) {
      var ms = Math.round(now() - t0);
      if (d && d.columns && d.columns.length) {
        grid.innerHTML = resultHTML(d.columns, d.rows || []);
        foot.innerHTML = '<span class="sql" title="' + esc(q) + '">' + esc(q) + '</span>'
          + '<span class="rows">' + (d.rows || []).length + ' 行 · ' + ms + ' ms</span>';
      } else {
        var tag = (d && (d.tag || (d.affected != null ? 'affected ' + d.affected : 'OK'))) || 'OK';
        grid.innerHTML = '<div class="dg-empty">' + esc(tag) + '</div>';
        foot.innerHTML = '<span class="sql" title="' + esc(q) + '">' + esc(q) + '</span><span class="rows">' + ms + ' ms</span>';
      }
      refreshTree();
    }).catch(function (e) {
      grid.innerHTML = '<div class="dg-empty">' + esc(e.message) + '</div>';
      foot.innerHTML = '<span class="sql">' + esc(e.message) + '</span>';
    });
  }

  function resultHTML(columns, rows) {
    var h = '<table class="dg"><thead><tr><th class="rn">#</th>';
    columns.forEach(function (c) { h += '<th>' + esc(c) + '</th>'; });
    h += '<th class="filler"></th></tr></thead><tbody>';
    if (!rows.length) h += '<tr><td class="rn"></td><td colspan="' + columns.length + '" class="zero">0 行</td></tr>';
    rows.forEach(function (r, i) {
      h += '<tr><td class="rn">' + (i + 1) + '</td>';
      r.forEach(function (v) {
        var num = (typeof v === 'number') || (typeof v === 'string' && /^-?\d+(\.\d+)?$/.test(v));
        h += '<td class="' + (num ? 'num' : '') + '" title="' + esc(v === null ? 'NULL' : v) + '">'
          + (v === null ? '<span class="null">NULL</span>' : esc(v)) + '</td>';
      });
      h += '<td class="filler"></td></tr>';
    });
    return h + '</tbody></table>';
  }

  /* ---------------- 表结构（只读） ---------------- */
  function openStruct(table, col) {
    var same = null;
    S.tabs.forEach(function (t) { if (t.type === 'struct' && t.table === table) same = t; });
    if (same) { activateTab(same.id); return same; }
    var t = openTab({ type: 'struct', table: table, label: table + ' 结构', icon: 'list' });
    if (col) t.focusCol = col;
    return t;
  }

  function mountStruct(tab) {
    var p = paneOf(tab);
    p.innerHTML = '<div class="ptool">' + btn('design', 'wrench', '设计表') + btn('reload', 'refresh', '刷新') + '<span class="grow"></span></div>'
      + '<div class="grid-wrap" data-role="grid"><div class="dg-empty">载入中…</div></div>'
      + '<div class="dg-foot"><span class="sql" data-role="sql"></span></div>';
    p.addEventListener('click', function (e) {
      var b = e.target.closest('[data-a]');
      if (!b) return;
      if (b.getAttribute('data-a') === 'design') openDesign(tab.table);
      else if (b.getAttribute('data-a') === 'reload') { delete S.cols[tab.table]; loadStruct(tab); }
    });
    loadStruct(tab);
  }

  function loadStruct(tab) {
    var p = paneOf(tab);
    colsOf(tab.table).then(function (cols) {
      var h = '<table class="dg"><thead><tr><th class="rn">#</th><th>列</th><th>类型</th><th>键</th><th>索引</th><th>约束</th><th class="filler"></th></tr></thead><tbody>';
      cols.forEach(function (c, i) {
        h += '<tr><td class="rn">' + (i + 1) + '</td><td>' + esc(c.column) + '</td><td>' + esc(c.type) + '</td>'
          + '<td>' + (c.key ? esc(c.key) : '') + '</td><td>' + (c.index ? esc(c.index) : '') + '</td><td>' + esc(c.constraints) + '</td>'
          + '<td class="filler"></td></tr>';
      });
      h += '</tbody></table>';
      $('[data-role=grid]', p).innerHTML = h;
      var s = $('[data-role=sql]', p);
      if (s) s.textContent = 'DESCRIBE ' + tab.table + ' · ' + cols.length + ' 列';
      refreshAside(tab);
    }).catch(function (e) {
      $('[data-role=grid]', p).innerHTML = '<div class="dg-empty">' + esc(e.message) + '</div>';
    });
  }

  /* ---------------- 表设计器 ---------------- */
  function openDesign(table, db) {
    if (table) {
      var same = null;
      S.tabs.forEach(function (t) { if (t.type === 'design' && t.table === table) same = t; });
      if (same) { activateTab(same.id); return same; }
      var d = openTab({ type: 'design', table: table, label: table + ' 设计', icon: 'wrench' });
      d.db = dbOf(table);
      return d;
    }
    var t = openTab({ type: 'design', table: '', label: '新建表', icon: 'plus', isNew: true });
    // 新建表落在「当前库」：树里选中哪个库，表就建在哪，与客户端习惯一致
    t.db = db || S.cur;
    return t;
  }

  var DESIGN_NEWS = 0;

  function mountDesign(tab) {
    var p = paneOf(tab);
    p.innerHTML = '<div class="dg-empty">载入…</div>';
    if (tab.isNew) {
      tab.name = tab.name || '';
      tab.edges = tab.edges || [
        { column: 'id', type: 'text', nn: true, pk: true, def: '' },
        { column: '', type: 'text', nn: false, pk: false, def: '' }
      ];
      tab.orig = [];
      drawDesign(tab);
      return;
    }
    colsOf(tab.table).then(function (cols) {
      tab.name = tab.table;
      tab.orig = cols.map(function (c) {
        return { column: c.column, type: c.type, nn: c.constraints.indexOf('NN') >= 0, pk: c.key === 'PRI', def: '' };
      });
      tab.edges = tab.orig.map(function (c) { return Object.assign({}, c); });
      drawDesign(tab);
    }).catch(function (e) {
      p.innerHTML = '<div class="dg-empty">' + esc(e.message) + '</div>';
    });
  }

  function drawDesign(tab) {
    var p = paneOf(tab);
    var h = '<div class="ptool">'
      + btn('addcol', 'plus', '加列')
      + '<span class="sep"></span>'
      + btn('apply', 'check', tab.isNew ? '建表' : '应用变更')
      + btn('reset', 'refresh', '重置')
      + '<span class="grow"></span><span class="hint">不支持改列类型：引擎无 MODIFY，需重建表</span>'
      + '</div>'
      + '<div class="des">'
      + '<div class="des-h"><span class="des-lb">表名</span><input data-role="tname" value="' + esc(tab.name) + '"' + (tab.isNew ? '' : ' disabled') + ' spellcheck="false"></div>'
      + '<table class="des-g"><thead><tr><th>#</th><th>列名</th><th>类型</th><th>非空</th><th>主键</th><th>默认值</th><th></th></tr></thead>'
      + '<tbody data-role="edges">';
    tab.edges.forEach(function (c, i) { h += edgeRow(c, i, tab.isNew); });
    h += '</tbody></table><div class="des-foot"><span class="pv" data-role="pv"></span></div></div>';
    p.innerHTML = h;
    bindDesign(p, tab);
    previewDDL(tab);
    refreshAside(tab);
  }

  function edgeRow(c, i, isNew) {
    var opts = TYPES.map(function (t) {
      return '<option' + (t === c.type ? ' selected' : '') + '>' + t + '</option>';
    }).join('');
    return '<tr data-i="' + i + '"><td class="n">' + (i + 1) + '</td>'
      + '<td><input type="text" data-f="column" value="' + esc(c.column) + '" spellcheck="false"></td>'
      + '<td><select data-f="type"' + (isNew ? '' : ' disabled') + '>' + opts + '</select></td>'
      + '<td class="c"><input type="checkbox" data-f="nn"' + (c.nn ? ' checked' : '') + (isNew ? '' : ' disabled') + '></td>'
      + '<td class="c"><input type="checkbox" data-f="pk"' + (c.pk ? ' checked' : '') + (isNew ? '' : ' disabled') + '></td>'
      + '<td><input type="text" data-f="def" value="' + esc(c.def || '') + '" placeholder="—" spellcheck="false"' + (isNew ? '' : ' disabled') + '></td>'
      + '<td class="rm"><button data-rm="' + i + '" title="移除该列">×</button></td></tr>';
  }

  function bindDesign(p, tab) {
    if (p.getAttribute('data-bound') === '1') return;
    p.setAttribute('data-bound', '1');
    p.addEventListener('click', function (e) {
      var rm = e.target.closest('[data-rm]');
      if (rm) {
        tab.edges.splice(+rm.getAttribute('data-rm'), 1);
        drawDesign(tab);
        return;
      }
      var b = e.target.closest('[data-a]');
      if (!b) return;
      var a = b.getAttribute('data-a');
      if (a === 'addcol') { tab.edges.push({ column: '', type: 'text', nn: false, pk: false, def: '' }); drawDesign(tab); }
      else if (a === 'reset') { mountDesign(tab); }
      else if (a === 'apply') { applyDesign(tab); }
    });
    p.addEventListener('input', function (e) {
      var t = e.target;
      if (t.matches('[data-role=tname]')) { tab.name = t.value.trim(); previewDDL(tab); return; }
      var f = t.getAttribute && t.getAttribute('data-f');
      if (!f) return;
      var tr = t.closest('tr');
      var i = +tr.getAttribute('data-i');
      if (!tab.edges[i]) return;
      if (f === 'nn' || f === 'pk') tab.edges[i][f] = t.checked;
      else tab.edges[i][f] = t.value.trim();
      previewDDL(tab);
    });
    p.addEventListener('change', function (e) {
      var t = e.target;
      var f = t.getAttribute && t.getAttribute('data-f');
      if (f && t.closest('tr')) {
        var i = +t.closest('tr').getAttribute('data-i');
        if (tab.edges[i]) {
          if (f === 'nn' || f === 'pk') tab.edges[i][f] = t.checked;
          else tab.edges[i][f] = t.value.trim();
        }
      }
      previewDDL(tab);
    });
  }

  function designStmts(tab) {
    var out = [];
    if (tab.isNew) {
      if (!tab.name) return out;
      var defs = tab.edges.filter(function (c) { return c.column; }).map(function (c) {
        var d = c.column + ' ' + c.type;
        if (c.pk) d += ' PRIMARY KEY';
        else if (c.nn) d += ' NOT NULL';
        if (c.def) d += ' DEFAULT ' + (/^-?\d+(\.\d+)?$/.test(c.def) ? c.def : lit(c.def, c.type));
        return d;
      });
      if (defs.length) out.push('CREATE TABLE ' + fullOf(tab.db, tab.name) + ' (' + defs.join(', ') + ')');
      return out;
    }
    if (!tab.orig || !tab.orig.length) return out;
    var oldByName = {};
    tab.orig.forEach(function (c) { oldByName[c.column] = c; });
    var newNames = tab.edges.map(function (c) { return c.column; });
    // 改名：旧列数=新列数，位置 i 的旧名不在新集合内且新名不在旧集合内
    var renamed = [], renamedFrom = [];
    if (tab.orig.length === tab.edges.length) {
      tab.edges.forEach(function (c, i) {
        var o = tab.orig[i];
        if (o && c.column && o.column !== c.column && newNames.indexOf(o.column) < 0 && !oldByName[c.column]) {
          renamed.push([o.column, c.column]);
          renamedFrom.push(o.column);
          oldByName[c.column] = o;
          delete oldByName[o.column];
        }
      });
    }
    renamed.forEach(function (r) { out.push('ALTER TABLE ' + tab.table + ' RENAME COLUMN ' + r[0] + ' TO ' + r[1]); });
    tab.edges.forEach(function (c) {
      if (!c.column) return;
      var o = oldByName[c.column];
      if (!o) {
        var d = 'ALTER TABLE ' + tab.table + ' ADD COLUMN ' + c.column + ' ' + c.type;
        if (c.nn) d += ' NOT NULL';
        if (c.def) d += ' DEFAULT ' + (/^-?\d+(\.\d+)?$/.test(c.def) ? c.def : lit(c.def, c.type));
        out.push(d);
      }
    });
    tab.orig.forEach(function (o) {
      if (newNames.indexOf(o.column) < 0 && renamedFrom.indexOf(o.column) < 0) {
        out.push('ALTER TABLE ' + tab.table + ' DROP COLUMN ' + o.column);
      }
    });
    return out;
  }

  function previewDDL(tab) {
    var p = paneOf(tab);
    if (!p) return;
    var pv = $('[data-role=pv]', p);
    var st = designStmts(tab);
    if (pv) pv.textContent = st.length ? st.join('  |  ') : '无变更';
  }

  function applyDesign(tab) {
    var st = designStmts(tab);
    if (!st.length) { toast('没有需要应用的变更', 'error'); return; }
    if (!tab.name) { toast('表名不能为空', 'error'); return; }
    var p = paneOf(tab);
    var runOne = function (i) {
      if (i >= st.length) {
        toast('已执行 ' + st.length + ' 条语句');
        delete S.cols[tab.isNew ? fullOf(tab.db, tab.name) : tab.table];
        refreshTree();
        if (!tab.isNew) { loadStructRefresh(tab); }
        return;
      }
      var q = st[i];
      var extra = /DROP COLUMN/i.test(q) ? { 'X-LIDB-Danger': tab.table } : null;
      api('POST', '/v2/sql', { sql: q }, extra).then(function () {
        runOne(i + 1);
      }).catch(function (e) {
        toast('第 ' + (i + 1) + ' 条失败：' + e.message, 'error');
      });
    };
    ask('将执行 ' + st.length + ' 条语句：\n\n' + st.join('\n'), tab.isNew ? '建表' : '执行').then(function (ok) {
      if (ok) runOne(0);
    });
  }

  function loadStructRefresh(tab) {
    if (!tab.table) return;
    delete S.cols[tab.table];
    colsOf(tab.table).then(function (cols) {
      tab.orig = cols.map(function (c) {
        return { column: c.column, type: c.type, nn: c.constraints.indexOf('NN') >= 0, pk: c.key === 'PRI', def: '' };
      });
      tab.edges = tab.orig.map(function (c) { return Object.assign({}, c); });
      drawDesign(tab);
      refreshAside(tab);
    });
  }

  /* ---------------- 属性栏 ---------------- */
  function refreshAside(tab) {
    var a = document.getElementById('wb-aside');
    var h = '';
    if (!tab) {
      h = '<div class="insp-h">' + ic('server') + '连接</div>' + connBlock();
    } else if (tab.type === 'data' || tab.type === 'struct') {
      var cols = tab.cols || S.cols[tab.table] || [];
      if (tab.type === 'struct' && (!tab.pk || !tab.pk.length)) {
        tab.pk = cols.filter(function (c) { return c.key === 'PRI'; }).map(function (c) { return c.column; });
      }
      h = '<div class="insp-h">' + ic('table') + esc(tab.table) + '</div>';
      h += '<div class="insp-sec"><div class="t">常规</div>'
        + rowKV('表名', tab.table, true)
        + rowKV('列数', cols.length)
        + rowKV('主键', tab.pk && tab.pk.length ? tab.pk.join(', ') : '无', true)
        + (tab.type === 'data' ? rowKV('当前页', (tab.st.offset + 1) + '–' + (tab.st.offset + (tab.rows || []).length) + ' / ' + fmt(tab.total)) : '')
        + (tab.type === 'data' ? rowKV('查询耗时', (tab.ms != null ? tab.ms + ' ms' : '—')) : '')
        + '</div>';
      h += '<div class="insp-sec"><div class="t">列</div>';
      cols.forEach(function (c) {
        h += '<div class="insp-row"><span class="k">' + esc(c.column) + '</span><span class="v mono">' + esc(c.type)
          + (c.key ? ' · ' + esc(c.key) : '') + '</span></div>';
      });
      h += '</div>';
    } else if (tab.type === 'query') {
      h = '<div class="insp-h">' + ic('terminal') + '查询</div>'
        + '<div class="insp-sec"><div class="t">连接</div>'
        + rowKV('地址', S.host, true)
        + rowKV('版本', S.info ? S.info.version : '—')
        + rowKV('模式', S.ha ? S.ha.mode : '—')
        + rowKV('租约', S.ha && S.ha.lease_remaining_secs != null ? S.ha.lease_remaining_secs + ' s' : '—')
        + '</div>'
        + '<div class="insp-sec"><div class="t">提示</div>'
        + '<div class="insp-row"><span class="v">Ctrl+Enter 执行；选中部分 SQL 则只跑选区。勾 EXPLAIN 看执行计划。</span></div>'
        + '</div>';
    } else if (tab.type === 'design') {
      var st = designStmts(tab);
      h = '<div class="insp-h">' + ic('wrench') + '变更</div>'
        + '<div class="insp-sec"><div class="t">将执行（' + st.length + '）</div>'
        + '<div class="insp-code">' + esc(st.length ? st.join(';\n') : '无变更') + '</div>'
        + '</div>';
    }
    a.innerHTML = h;
  }

  function rowKV(k, v, mono) {
    return '<div class="insp-row"><span class="k">' + esc(k) + '</span><span class="v' + (mono ? ' mono' : '') + '">' + esc(v) + '</span></div>';
  }

  function connBlock() {
    var i = S.info || {}, ha = S.ha || {};
    var who = '';
    try { who = localStorage.getItem('lidb_user') || ''; } catch (e) { who = ''; }
    var h = '<div class="insp-sec"><div class="t">连接</div>'
      + rowKV('地址', S.host, true)
      + rowKV('身份', who || (token() ? 'API Key' : '未登录'))
      + rowKV('版本', i.version || '—')
      + rowKV('数据目录', i.dir || '—', true)
      + rowKV('分片', i.shards != null ? i.shards : '—')
      + rowKV('运行时长', i.uptime_secs != null ? Math.floor(i.uptime_secs / 60) + ' 分钟' : '—')
      + '</div>';
    h += '<div class="insp-sec"><div class="t">高可用</div>'
      + rowKV('模式', ha.mode || '—')
      + rowKV('持有者', ha.holder || '—', true)
      + rowKV('仲裁', ha.witness || '—', true)
      + rowKV('租约', ha.lease_remaining_secs != null ? ha.lease_remaining_secs + ' s' : '—')
      + '</div>';
    h += '<div class="insp-sec"><div class="t">能力</div>'
      + rowKV('SQL', i.sql ? '开' : '关')
      + rowKV('快照', i.snapshot ? '开' : '关')
      + rowKV('校验', i.verify ? '开' : '关')
      + rowKV('恢复', i.restore ? '开' : '关')
      + rowKV('复制', i.replication ? '开' : '关')
      + '</div>';
    h += '<div class="insp-sec"><div class="t">对象</div>'
      + rowKV('用户表', S.tables.length)
      + rowKV('系统表', S.sys.length)
      + '</div>';
    return h;
  }

  /* ---------------- 状态栏 ---------------- */
  function renderStatus() {
    var foot = document.getElementById('wb-foot');
    if (!foot) return;
    var t = activeTab();
    var p = [];
    p.push('<span class="fs"><span class="st ' + (S.ok ? 'ok' : 'bad') + '"></span>' + (S.ok ? '已连接' : '未连接') + '</span>');
    p.push('<span class="sep"></span><span class="fs mono">' + esc(S.host) + '</span>');
    // 当前库跟在地址后面：客户端里「我在哪个库」和「我连哪个实例」一样重要
    p.push('<span class="sep"></span><span class="fs mono" title="当前数据库">' + esc(S.cur) + '</span>');
    if (S.info && S.info.version) p.push('<span class="sep"></span><span class="fs mono">v' + esc(S.info.version) + '</span>');
    p.push('<span class="sep"></span><span class="fs">' + S.tables.length + ' 表</span>');
    if (t && t.type === 'data') {
      p.push('<span class="sep"></span><span class="fs mono">' + esc(t.table) + '</span>');
      p.push('<span class="sep"></span><span class="fs mono">' + (t.rows && t.rows.length ? (t.st.offset + 1) + '–' + (t.st.offset + t.rows.length) : '0')
        + (t.total != null ? ' / ' + fmt(t.total) : '') + '</span>');
      p.push('<span class="sep"></span><span class="fs mono">' + (t.ms != null ? t.ms + ' ms' : '—') + '</span>');
    } else if (t && t.type === 'query') {
      p.push('<span class="sep"></span><span class="fs mono">SQL 编辑器</span>');
    } else if (t && t.type === 'design') {
      p.push('<span class="sep"></span><span class="fs mono">设计器 · ' + esc(t.table || tabNewName(t)) + '</span>');
    }
    if (S.ha && S.ha.mode) {
      var lr = S.ha.lease_remaining_secs;
      p.push('<span class="sep"></span><span class="fs ' + (S.ha.lease_lost ? 'bad' : 'ok') + '">' + esc(S.ha.mode)
        + (lr != null ? ' · 租约 ' + lr + 's' : '') + '</span>');
    }
    foot.innerHTML = p.join('');
  }
  function tabNewName(t) { return t.name || '新表'; }

  function loadRuntime() {
    return Promise.all([
      api('GET', '/v2/server/info').catch(function () { return null; }),
      api('GET', '/v2/ha/status').catch(function () { return null; })
    ]).then(function (r) {
      S.info = r[0]; S.ha = r[1];
      var lb = document.getElementById('wb-conn-label');
      if (lb && S.info && S.info.version) lb.textContent = location.host;
      renderStatus();
      if (!activeTab()) refreshAside(null);
    });
  }

  /* ---------------- 顶栏动作 ---------------- */
  document.getElementById('wb-tbar').addEventListener('click', function (e) {
    var b = e.target.closest('[data-act]');
    if (!b) return;
    var a = b.getAttribute('data-act');
    var t = activeTab();
    if (a === 'run') {
      if (t && t.type === 'query') { runSQL(t, false); }
      else { openQuery('SELECT * FROM ' + fullOf(S.cur, S.tables[0] || '') + ' LIMIT 100;'); }
    } else if (a === 'query') {
      openQuery('');
    } else if (a === 'newtable') {
      openDesign(null, S.cur);
    } else if (a === 'newdb') {
      newDatabase();
    } else if (a === 'refresh') {
      S.cols = {};
      refreshTree();
      if (t && t.type === 'data') { tab.totalCache = null; loadRows(t); }
      if (t && t.type === 'struct') { loadStruct(t); }
      toast('已刷新');
    }
  });

  function toggleTheme() {
    var dark = document.documentElement.getAttribute('data-theme') === 'dark';
    var next = dark ? 'light' : 'dark';
    document.documentElement.setAttribute('data-theme', next);
    try { localStorage.setItem(THEME_KEY, next); } catch (e) { /* 隐私模式忽略 */ }
    var use = document.querySelector('#wb-theme-ic use');
    if (use) use.setAttribute('href', '#i-' + (next === 'dark' ? 'sun' : 'moon'));
    var u2 = document.querySelector('#theme-ic use');
    if (u2) u2.setAttribute('href', '#i-' + (next === 'dark' ? 'sun' : 'moon'));
  }

  document.getElementById('wb-theme').addEventListener('click', toggleTheme);
  document.getElementById('wb-cred').addEventListener('click', function () {
    var d = document.getElementById('cred-dlg');
    if (d && d.showModal) d.showModal();
  });
  document.getElementById('wb-conn').addEventListener('click', function () {
    var d = document.getElementById('cred-dlg');
    if (d && d.showModal) d.showModal();
  });

  var findEl = document.getElementById('wb-find');
  var findT = null;
  findEl.addEventListener('input', function () {
    S.filter = findEl.value;
    if (findT) clearTimeout(findT);
    findT = setTimeout(function () { runFilter(); }, 220);
  });
  function runFilter() {
    if (S.filter.trim()) {
      // 搜索要能命中列名：先把未加载的表结构拉下来（最多 30 张，够用且不刷爆）
      var need = S.tables.filter(function (t) { return !S.cols[t]; }).slice(0, 30);
      Promise.all(need.map(function (t) { return colsOf(t).catch(function () { return null; }); }))
        .then(renderTree);
    } else { renderTree(); }
  }

  /* ---------------- 路由：工作台 / 旧壳 ---------------- */
  function isWorkbench(hash) {
    var h = hash || '';
    return h === '' || h === '#' || h === '#/' || h.indexOf('#/wb') === 0;
  }

  function route() {
    var wbMode = isWorkbench(location.hash);
    wb.hidden = !wbMode;
    if (appShell) appShell.hidden = wbMode;
    document.body.classList.toggle('wb-mode', wbMode);
    if (wbMode) {
      renderStatus();
      var t = activeTab();
      if (t && t.type === 'data' && !t.loaded) loadRows(t);
    }
  }

  function resetLoggedOut() {
    S.ok = false; S.tables = []; S.sys = []; S.cols = {}; S.open = {};
    S.dbs = []; S.tabTables = {}; S.cur = 'main';
    S.tabs = []; S.activeId = null; S.info = null; S.ha = null;
    document.getElementById('wb-tabs').innerHTML = '';
    document.getElementById('wb-panes').innerHTML = '';
    treeEl.innerHTML = '<div class="tree-empty">未登录：点右上「登录」用账号密码连接</div>';
    refreshAside();
    renderStatus();
  }

  window.addEventListener('hashchange', route);

  // 凭据变了（登录 / 退出 / 换 Key）要重新拉一遍树，否则登录成功了界面还停在「未登录」
  window.addEventListener('lidb:cred-changed', function () {
    if (!token()) { resetLoggedOut(); return; }
    S.tabs.forEach(function (t) { t.loaded = false; t.totalCache = null; });
    refreshTree().then(function (n) {
      if (n && !S.tabs.length && S.tables.length) {
        openData(fullOf(S.cur, S.tables.indexOf('orders') >= 0 ? 'orders' : S.tables[0]));
      }
      var t = activeTab();
      if (t && t.type === 'data' && !t.loaded) loadRows(t);
      refreshAside();
      renderStatus();
      loadRuntime();
    });
  });

  /* 首次进入：恢复主题 + 拉元数据 */
  (function boot() {
    var th = 'light';
    try { th = localStorage.getItem(THEME_KEY) || 'light'; } catch (e) { /* ignore */ }
    // 上次工作的库要记住：刷新页面后跳回 main 会让人以为「我的库没了」
    try {
      S.cur = localStorage.getItem(CURDB_KEY) || 'main';
      S.open['d:' + S.cur] = true;
    } catch (e) { /* 隐私模式忽略 */ }
    if (th === 'dark') {
      document.documentElement.setAttribute('data-theme', 'dark');
      var use = document.querySelector('#wb-theme-ic use');
      if (use) use.setAttribute('href', '#i-sun');
    }
    route();
    if (!token()) {
      // 没凭据就别去敲接口：一串 401 只会把 console 刷红，用户还不知道该干什么
      treeEl.innerHTML = '<div class="tree-empty">未登录：点右上「登录」用账号密码连接</div>';
      renderStatus();
    } else {
      refreshTree().then(function (n) {
        if (!n) return;
        // 首个表默认打开：让进入工作台就有数据可看，而不是空白 demo 页
        if (!S.tabs.length && S.tables.length) {
          openData(fullOf(S.cur, S.tables.indexOf('orders') >= 0 ? 'orders' : S.tables[0]));
        }
        else if (!S.tabs.length) openQuery('');
      });
      loadRuntime();
    }
    setInterval(function () {
      if (!wb.hidden && token()) { loadRuntime(); }
    }, 15000);
  })();
})();
