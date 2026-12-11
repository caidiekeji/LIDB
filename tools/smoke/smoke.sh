#!/usr/bin/env bash
# LIDB 冒烟测试：起一个真进程（TLS + 严格模式 + 审计锚定），把主要面都走一遍。
# 用法：tools/smoke/smoke.sh [工作目录]
# 退出码 0 表示全过；非 0 时日志里能看到第一个 FAIL。
set -u

REPO=$(cd "$(dirname "$0")/../.." && pwd)
WORK=${1:-/tmp/lidb-smoke}
BIN=$WORK/lidb
PROBE=$WORK/probe
PORT=${PORT:-19861}
PPROT=${PPROT:-19862}
BASE=https://127.0.0.1:$PORT
OK=0
BAD=0
OUT=$WORK/last.json
CODE=$WORK/last.code
HDR=$WORK/last.hdr

say()  { printf '%s\n' "$*"; }
pass() { OK=$((OK+1)); printf 'PASS  %s\n' "$*"; }
fail() { BAD=$((BAD+1)); printf 'FAIL  %s\n' "$*"; }

# check <描述> <期望> <实际>
check() {
  if [ "$2" = "$3" ]; then pass "$1 ($3)"; else fail "$1: 期望 $2，实际 $3"; fi
}
# checkne <描述> <不应等于> <实际>
checkne() {
  if [ "$2" != "$3" ]; then pass "$1 ($3)"; else fail "$1: 不应是 $2"; fi
}

# api <方法> <路径> [body] [token] [额外 curl 参数...]
api() {
  local method=$1 path=$2 body=${3:-} token=${4:-}
  local rest=()
  if [ $# -ge 4 ]; then shift 4; rest=("$@"); else shift $#; fi
  local args=(-s -k --noproxy '*' -o "$OUT" -D "$HDR" -w '%{http_code}' -X "$method" "$BASE$path")
  [ -n "$body" ] && args+=(-H 'Content-Type: application/json' -d "$body")
  [ -n "$token" ] && args+=(-H "Authorization: Bearer $token")
  if [ ${#rest[@]} -gt 0 ]; then
    CODE=$(curl "${args[@]}" "${rest[@]}" 2>>"$WORK/curl.err")
  else
    CODE=$(curl "${args[@]}" 2>>"$WORK/curl.err")
  fi
}

jget() { python3 -c "import json,sys;d=json.load(open('$OUT'));print(eval('d'+sys.argv[1]))" "$1" 2>/dev/null; }

kill_srv() {
  local pid=$1 sig=${2:-TERM}
  [ -n "$pid" ] && kill -"$sig" "$pid" 2>/dev/null
  for _ in $(seq 1 50); do kill -0 "$pid" 2>/dev/null || return 0; sleep 0.1; done
  kill -9 "$pid" 2>/dev/null
  return 0
}

start_srv() {
  local tag=$1
  $BIN -addr "127.0.0.1:$PORT" -proto-addr "127.0.0.1:$PPROT" \
    -dir "$WORK/data" -enc-key-file "$WORK/etc/enc.key" \
    -audit-key-file "$WORK/etc/audit.key" -audit-anchor "$WORK/etc/audit.anchor" \
    -audit-mirror "$WORK/etc/audit.mirror.log" -backup-root "$WORK/backups" \
    -tls-cert "$WORK/etc/tls.crt" -tls-key "$WORK/etc/tls.key" \
    -require-hardening > "$WORK/$tag.log" 2>&1 &
  SRV=$!
  for _ in $(seq 1 100); do
    grep -q "lidb listening" "$WORK/$tag.log" && return 0
    sleep 0.1
  done
  say "服务没起来："; tail -5 "$WORK/$tag.log"; return 1
}

say "=== 构建"
if [ -e "$WORK" ]; then chmod -R u+rwX "$WORK" 2>/dev/null; rm -rf "$WORK"; fi
mkdir -p "$WORK/data" "$WORK/etc"
(cd "$REPO" && go build -o "$BIN" ./cmd/lidb && go build -o "$PROBE" ./tools/smoke) || { say "构建失败"; exit 9; }
chmod 700 "$WORK"
head -c32 /dev/urandom > "$WORK/etc/enc.key"
head -c32 /dev/urandom > "$WORK/etc/audit.key"
chmod 600 "$WORK/etc/"*.key
openssl req -x509 -newkey rsa:2048 -nodes -keyout "$WORK/etc/tls.key" -out "$WORK/etc/tls.crt" \
  -days 1 -subj "/CN=127.0.0.1" >/dev/null 2>&1
chmod 600 "$WORK/etc/tls.key"

say "=== 启动（严格模式 + TLS）"
start_srv boot || exit 9
ADMIN=$(grep -o 'bootstrap API key (shown once): [0-9a-f]*' "$WORK/boot.log" | awk '{print $NF}')
ADMINPW=$(grep -o 'password=[^ ]*' "$WORK/boot.log" | head -1 | cut -d= -f2)
grep -q "TLS on" "$WORK/boot.log" && pass "TLS 已启用" || fail "TLS 未启用"
[ -n "$ADMIN" ] && pass "拿到 bootstrap key" || fail "没有 bootstrap key"

say "=== 1 健康与信息"
api GET /v2/health; check "GET /v2/health" 200 "$CODE"
api GET /v2/ready;  check "GET /v2/ready" 200 "$CODE"
api GET /v2/metrics "" "$ADMIN"; check "GET /v2/metrics" 200 "$CODE"
api GET /v2/server/info "" "$ADMIN"; check "GET /v2/server/info" 200 "$CODE"

say "=== 2 认证"
api POST /v2/auth/login '{"username":"admin","password":"'"$ADMINPW"'"}'
check "admin 登录" 200 "$CODE"; ADMINTOK=$(jget "['key']")
api POST /v2/auth/login '{"username":"admin","password":"wrong-password"}'
check "错误口令" 401 "$CODE"
api GET /v2/auth/me "" "$ADMINTOK"; check "GET /v2/auth/me" 200 "$CODE"
api POST /v2/users '{"username":"rdr","password":"Zx9k-pass-2026","scope":"read"}' "$ADMINTOK"
check "建只读用户 rdr" 201 "$CODE"
api POST /v2/auth/login '{"username":"rdr","password":"Zx9k-pass-2026"}'
check "rdr 登录" 200 "$CODE"; RDRTOK=$(jget "['key']")
api GET /v2/users "" "$RDRTOK"; check "rdr 不能列用户（越权）" 403 "$CODE"

say "=== 3 签发 Key"
api POST /v2/keys '{"name":"smoke-rw","scope":"write","tables":["t","big"],"allow_ddl":true}' "$ADMINTOK"
check "写 Key" 201 "$CODE"; RWKEY=$(jget "['key']")
api POST /v2/keys '{"name":"smoke-ro","scope":"read","tables":["t","big"]}' "$ADMINTOK"
check "只读 Key" 201 "$CODE"; ROKEY=$(jget "['key']")
api POST /v2/keys '{"name":"smoke-pol","scope":"read","tables":["t"],"policy":{"rows":[{"table":"t","expr":"amount >= 1000"}]}}' "$ADMINTOK"
check "带行策略的 Key" 201 "$CODE"; POLKEY=$(jget "['key']")

say "=== 4 SQL 基本功能"
api POST /v2/sql '{"sql":"CREATE TABLE t (id TEXT PRIMARY KEY, amount INT)"}' "$RWKEY"
check "建表" 200 "$CODE"
api POST /v2/sql '{"sql":"INSERT INTO t (id, amount) VALUES ('\''a'\'', 100), ('\''b'\'', 1500), ('\''c'\'', 3000)"}' "$RWKEY"
check "插入三行" 200 "$CODE"
api POST /v2/sql '{"sql":"SELECT count(*) FROM t"}' "$ROKEY"
check "只读 Key 能查" 200 "$CODE"
api POST /v2/sql '{"sql":"SELECT id FROM t WHERE amount >= 1000 ORDER BY id"}' "$ROKEY"
R=$(python3 -c "import json;d=json.load(open('$OUT'));print(','.join(r[0] for r in d['rows']))")
check "数值比较（不是字典序）" "b,c" "$R"
api POST /v2/sql '{"sql":"INSERT INTO t (id, amount) VALUES ('\''a'\'', 1)"}' "$RWKEY"
check "SQL 主键冲突" 400 "$CODE"
grep -qi "duplicate key" "$OUT" && pass "冲突信息明确" || fail "冲突信息不清楚: $(head -c 200 "$OUT")"
# 纯 KV 表（没建过 schema）走 REST；0.30.3 起对 SQL 表做 REST 写一律 409，
# 因为 SQL 行与 KV 文档共用主键空间，整份覆盖会把 schema 的列吃掉。
# kvonly 不在 RWKEY 的表白名单里（那把 Key 只给了 t），这两步用 admin Key
api PUT /v2/tables/kvonly/records/dup '{"amount":1}' "$ADMINTOK"; check "REST 写入（纯 KV 表）" 200 "$CODE"
api PUT /v2/tables/kvonly/records/dup '{"amount":2}' "$ADMINTOK"; check "REST 重复写是覆盖（upsert）" 200 "$CODE"
api PUT /v2/tables/t/records/dup '{"amount":1}' "$RWKEY"; check "REST 写 SQL 表被拒（409）" 409 "$CODE"
grep -qi "sql_managed_table" "$OUT" && pass "拒绝原因写明 sql_managed_table" || fail "拒绝原因不清楚: $(head -c 200 "$OUT")"
api POST /v2/sql '{"sql":"SELECT * FROM nope"}' "$ROKEY"
checkne "不存在的表不会 5xx" 500 "$CODE"

say "=== 4.5 全文检索（MATCH）"
api POST /v2/keys '{"name":"smoke-art","scope":"write","tables":["art"],"allow_ddl":true}' "$ADMINTOK"
check "签发 art Key" 201 "$CODE"; ARTKEY=$(jget "['key']")
api POST /v2/sql '{"sql":"CREATE TABLE art (id TEXT PRIMARY KEY, title TEXT)"}' "$ARTKEY"
check "建 art 表" 200 "$CODE"
api POST /v2/sql '{"sql":"INSERT INTO art (id, title) VALUES ('\''a1'\'','\''华为手机壳'\''), ('\''a2'\'','\''小米充电器'\''), ('\''a3'\'','\''苹果手机'\'')"}' "$ARTKEY"
check "插入三行商品" 200 "$CODE"
api POST /v2/sql '{"sql":"CREATE FULLTEXT INDEX ON art (title)"}' "$ARTKEY"
check "建全文索引（回填已有行）" 200 "$CODE"
api POST /v2/sql '{"sql":"SELECT id FROM art WHERE MATCH(title) AGAINST('\''手机'\'') ORDER BY id"}' "$ARTKEY"
check "中文双字命中" 200 "$CODE"
R=$(python3 -c "import json;d=json.load(open('$OUT'));print(','.join(r[0] for r in d['rows']))")
check "「手机」命中 a1,a3" "a1,a3" "$R"
api POST /v2/sql '{"sql":"SELECT id FROM art WHERE MATCH(title) AGAINST('\''小米 充电器'\'')"}' "$ARTKEY"
R=$(python3 -c "import json;d=json.load(open('$OUT'));print(','.join(r[0] for r in d['rows']))")
check "多词取交集" "a2" "$R"
api POST /v2/sql '{"sql":"SELECT id FROM art WHERE MATCH(id) AGAINST('\''x'\'')"}' "$ARTKEY"
check "没建索引的列 MATCH 明确报错" 400 "$CODE"

say "=== 4.6 角色与 GRANT"
api POST /v2/sql '{"sql":"CREATE ROLE analyst"}' "$ADMINTOK"
check "建角色（admin）" 200 "$CODE"
api POST /v2/sql '{"sql":"CREATE ROLE evil"}' "$ARTKEY"
check "非 admin 不能建角色" 403 "$CODE"
api POST /v2/sql '{"sql":"GRANT SELECT ON art TO analyst"}' "$ADMINTOK"
check "GRANT SELECT" 200 "$CODE"
api POST /v2/keys '{"name":"smoke-analyst","scope":"write","tables":["art"],"roles":["analyst"]}' "$ADMINTOK"
check "签发带角色的 Key" 201 "$CODE"; AKEY=$(jget "['key']")
api POST /v2/sql '{"sql":"SELECT id FROM art ORDER BY id"}' "$AKEY"
check "角色给的 SELECT 能用" 200 "$CODE"
api POST /v2/sql '{"sql":"INSERT INTO art (id, title) VALUES ('\''zz'\'','\''越权'\'')"}' "$AKEY"
check "角色没给的 INSERT 被拒（403）" 403 "$CODE"
api POST /v2/sql '{"sql":"SHOW GRANTS FOR analyst"}' "$ADMINTOK"
check "SHOW GRANTS 可查" 200 "$CODE"
api POST /v2/sql '{"sql":"REVOKE SELECT ON art FROM analyst"}' "$ADMINTOK"
check "REVOKE" 200 "$CODE"
api POST /v2/sql '{"sql":"SELECT id FROM art ORDER BY id"}' "$AKEY"
check "REVOKE 立刻生效（403）" 403 "$CODE"

say "=== 5 权限不能被绕过"
api POST /v2/sql '{"sql":"INSERT INTO t (id, amount) VALUES ('\''x'\'', 1)"}' "$ROKEY"
check "只读 Key 写入被拒" 403 "$CODE"
api POST /v2/sql '{"sql":"WITH d AS (SELECT 1) DELETE FROM t"}' "$ROKEY"
check "CTE 包着的 DELETE 被拒" 403 "$CODE"
api GET "/v2/changes" "" "$POLKEY"
check "带策略的 Key 不能读变更流" 403 "$CODE"
api POST /v2/sql '{"sql":"SELECT count(*) FROM t"}' "$POLKEY"
R=$(python3 -c "import json;d=json.load(open('$OUT'));print(d['rows'][0][0])" 2>/dev/null)
check "行策略生效（只看到 2 行）" "2" "$R"

say "=== 6 危险操作守卫"
api POST /v2/sql '{"sql":"DELETE FROM t"}' "$RWKEY"
check "无 WHERE 的 DELETE 被守卫拦" 403 "$CODE"
api POST /v2/sql '{"sql":"DELETE FROM t WHERE id = ('\''zzz'\'')"}' "$RWKEY"
check "带 WHERE 的 DELETE 放行" 200 "$CODE"

say "=== 7 会话事务"
api POST /v2/sql '{"session":"s1","sql":"BEGIN"}' "$RWKEY"; check "BEGIN" 200 "$CODE"
api POST /v2/sql '{"session":"s1","sql":"INSERT INTO t (id, amount) VALUES ('\''tx1'\'', 7)"}' "$RWKEY"
check "会话内插入" 200 "$CODE"
api POST /v2/sql '{"session":"s1","sql":"ROLLBACK"}' "$RWKEY"; check "ROLLBACK" 200 "$CODE"
api POST /v2/sql '{"sql":"SELECT count(*) FROM t WHERE id = '\''tx1'\''"}' "$RWKEY"
R=$(python3 -c "import json;d=json.load(open('$OUT'));print(d['rows'][0][0])" 2>/dev/null)
check "回滚后没有脏数据" "0" "$R"

say "=== 8 协议层（LIDBP）"
$PROBE "127.0.0.1:$PPROT" rdr 'Zx9k-pass-2026' ping | grep -q "PING <nil>" && pass "协议 ping" || fail "协议 ping"
$PROBE "127.0.0.1:$PPROT" rdr 'Zx9k-pass-2026' query 'SELECT count(*) FROM t' | grep -q "^OK" && pass "协议查询" || fail "协议查询"
$PROBE "127.0.0.1:$PPROT" rdr 'Zx9k-pass-2026' exec "INSERT INTO t (id, amount) VALUES ('p1', 1)" | grep -q "state=42501" && pass "协议只读写入被拒 42501" || fail "协议只读写入未被拒"
api POST /v2/sql '{"sql":"CREATE TABLE big (id TEXT PRIMARY KEY, n INT)"}' "$RWKEY"
check "协议用表建好" 200 "$CODE"
$PROBE "127.0.0.1:$PPROT" admin "$ADMINPW" fill big 20000 | grep -q "^FILLED" && pass "灌 2 万行" || fail "灌数据失败"
$PROBE "127.0.0.1:$PPROT" admin "$ADMINPW" query 'SELECT count(*) FROM big' | grep -q "^OK" && pass "协议能查 big" || fail "协议查 big 失败"
$PROBE "127.0.0.1:$PPROT" admin "$ADMINPW" timeout 2 'SELECT sum(n) FROM big' | grep -q "state=57014" && pass "读超时返回 57014" || fail "读超时没返回 57014"
$PROBE "127.0.0.1:$PPROT" admin "$ADMINPW" query 'SELECT 1' | grep -q "^OK" && pass "超时后连接仍可用" || fail "超时后连接不可用"
$PROBE "127.0.0.1:$PPROT" admin "$ADMINPW" timeout 1 "INSERT INTO big (id, n) VALUES ('z1', 1)" | grep -q "state=0A000" && pass "写+timeout 报 0A000" || fail "写+timeout 未报 0A000"
CUR=$("$PROBE" "127.0.0.1:$PPROT" admin "$ADMINPW" cursor 100 'SELECT id FROM big ORDER BY id')
echo "$CUR" | grep -q "rows=100" && echo "$CUR" | grep -q "DONE true" && pass "游标分页（第二页 100 行）" || fail "游标分页"
echo "$CUR" | sed -n '103p' | grep -q "r000100" && pass "第二页的值正确" || fail "第二页丢值"

say "=== 9 审计与锚定"
api GET /v2/audit/verify "" "$ADMINTOK"
check "审计链校验" 200 "$CODE"
api POST /v2/audit/anchor "" "$ADMINTOK"; check "写锚定" 200 "$CODE"
api GET /v2/audit/anchor "" "$ADMINTOK"
R=$(jget "['ok']"); check "锚定校验 ok" "True" "$R"
grep -qi "guard.deny\|key.issue" "$WORK/etc/audit.mirror.log" && pass "审计镜像有内容" || fail "审计镜像为空"

say "=== 10 快照与恢复"
api POST /v2/admin/snapshot '{"label":"smoke1"}' "$ADMINTOK"; check "打快照" 200 "$CODE"
api GET /v2/admin/snapshots "" "$ADMINTOK"; check "列快照" 200 "$CODE"
(cd "$REPO" && go build -o "$WORK/lidbctl" ./cmd/lidbctl) || fail "构建 lidbctl 失败"
"$WORK/lidbctl" snapshot-verify -from "$WORK/backups/snap-smoke1" -enc-key-file "$WORK/etc/enc.key" > "$WORK/snapverify.log" 2>&1 \
  && pass "快照可用 lidbctl 独立校验" || { fail "快照校验失败"; tail -3 "$WORK/snapverify.log"; }
"$WORK/lidbctl" check -dir "$WORK/data" -enc-key-file "$WORK/etc/enc.key" > "$WORK/check.log" 2>&1 \
  && pass "数据目录结构体检" || { fail "结构体检失败"; tail -3 "$WORK/check.log"; }
BEFORE=$("$PROBE" "127.0.0.1:$PPROT" admin "$ADMINPW" query 'SELECT count(*) FROM t' | sed -n 's/^  //p')

SNAPCOUNT=$("$PROBE" "127.0.0.1:$PPROT" admin "$ADMINPW" query 'SELECT count(*) FROM t' | sed -n 's/^  //p')

say "=== 11 重启持久性（TERM）"
kill_srv "$SRV" TERM; start_srv restart1 || fail "重启失败"
AFTER=$("$PROBE" "127.0.0.1:$PPROT" admin "$ADMINPW" query 'SELECT count(*) FROM t' | sed -n 's/^  //p')
check "重启后行数不变" "$BEFORE" "$AFTER"
api GET /v2/audit/verify "" "$ADMINTOK"; check "重启后审计仍 ok" 200 "$CODE"
api GET /v2/audit/anchor "" "$ADMINTOK"; check "重启后锚定仍 ok" "True" "$(jget "['ok']")"

say "=== 12 崩溃（kill -9）后的持久性"
api POST /v2/sql '{"sql":"INSERT INTO t (id, amount) VALUES ('\''crash1'\'', 42)"}' "$RWKEY"
check "崩溃前写入" 200 "$CODE"
kill_srv "$SRV" KILL; start_srv restart2 || fail "崩溃后重启失败"
R=$("$PROBE" "127.0.0.1:$PPROT" admin "$ADMINPW" query "SELECT amount FROM t WHERE id = 'crash1'" | sed -n 's/^  //p')
check "已确认的写在 kill -9 后仍在" "42" "$R"
api GET /v2/audit/verify "" "$ADMINTOK"; check "崩溃后审计仍 ok" 200 "$CODE"

say "=== 13 冷备（拷目录）"
kill_srv "$SRV" TERM
mkdir -p "$WORK/copy"; cp -a "$WORK/data/." "$WORK/copy/"
start_srv copy || fail "副本起不来"
R=$("$PROBE" "127.0.0.1:$PPROT" admin "$ADMINPW" query 'SELECT count(*) FROM t' | sed -n 's/^  //p')
check "冷备副本行数一致（含崩溃前那行）" "$((BEFORE+1))" "$R"
kill_srv "$SRV" TERM

say "=== 15 从快照恢复到新目录并启动"
kill_srv "$SRV" TERM
rm -rf "$WORK/restored"
"$WORK/lidbctl" restore -from "$WORK/backups/snap-smoke1" -to "$WORK/restored" -enc-key-file "$WORK/etc/enc.key" > "$WORK/restore.log" 2>&1 \
  && pass "restore 成功" || { fail "restore 失败"; tail -3 "$WORK/restore.log"; }
cp -a "$WORK/etc" "$WORK/etc.keep"
DATA_OLD=$WORK/data
$BIN -addr "127.0.0.1:$PORT" -proto-addr "127.0.0.1:$PPROT" -dir "$WORK/restored" \
  -enc-key-file "$WORK/etc/enc.key" -audit-key-file "$WORK/etc/audit.key" -audit-anchor "$WORK/etc/audit.anchor" \
  -audit-mirror "$WORK/etc/audit.mirror.log" -backup-root "$WORK/backups" \
  -tls-cert "$WORK/etc/tls.crt" -tls-key "$WORK/etc/tls.key" -require-hardening > "$WORK/restored.log" 2>&1 &
SRV=$!
for _ in $(seq 1 100); do grep -q "lidb listening" "$WORK/restored.log" && break; sleep 0.1; done
R=$("$PROBE" "127.0.0.1:$PPROT" admin "$ADMINPW" query 'SELECT count(*) FROM t' | sed -n 's/^  //p')
check "恢复出来的库行数与快照时一致" "$SNAPCOUNT" "$R"
kill_srv "$SRV" TERM

say "=== 14 TLS 强制"
start_srv tlscheck >/dev/null 2>&1
C=$(curl -s --noproxy '*' -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/v2/health" 2>/dev/null)
kill_srv "$SRV" TERM
if [ "$C" != "200" ]; then pass "明文 HTTP 拿不到数据（$C）"; else fail "明文 HTTP 竟然可用"; fi

say ""
say "=== 结果：$OK 通过，$BAD 失败"
[ "$BAD" -eq 0 ]
