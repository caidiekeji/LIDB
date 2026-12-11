#!/usr/bin/env bash
# 把 LIDB 按「严格模式」装到一台机器上：二进制、独立账户、密钥在数据目录外、TLS、守护进程。
#
# 用法（root）：
#   deploy/install.sh                       # 默认 /opt/lidb + /var/lib/lidb + /etc/lidb + 9712
#   PREFIX=/opt/lidb DATA=/data/lidb deploy/install.sh
#
# 说明：
# - 有可用的 systemd 就装成服务（Restart=always）；容器里没有 systemd 时退化为 nohup + pidfile，
#   并在结尾明确打印用的是哪一种，不假装装成了服务。
# - 幂等：重复执行不会覆盖已有密钥/证书，只会重建二进制并重启。
set -euo pipefail

PREFIX=${PREFIX:-/opt/lidb}
DATA=${DATA:-/var/lib/lidb}
# WAL 归档目录必须在数据目录之外：放里面会被备份/快照一并拷走，PITR 反而绕不出来。
ARCHIVE=${ARCHIVE:-$DATA-archive}
ETC=${ETC:-/etc/lidb}
PORT=${PORT:-9712}
PROTO=${PROTO:-9729}
USER_NAME=${USER_NAME:-lidb}
SRC=${SRC:-$(cd "$(dirname "$0")/.." && pwd)}

say() { printf '\033[1m%s\033[0m\n' "$*"; }

# 发行包模式：GitHub Release 的包里带着交叉编译好的 lidb / lidbctl，但没有源码
# （没有 go.mod）。下载下来的人不该先手工 install 一遍二进制再跑脚本——包里有就直接落位。
# 判据同时要求「同目录有可执行二进制」和「上层没有源码」，仓库里跑不会误触发。
PKG_DIR=$(cd "$(dirname "$0")" && pwd)
if [ ! -f "$SRC/go.mod" ] && [ -x "$PKG_DIR/lidb" ] && [ -x "$PKG_DIR/lidbctl" ]; then
  say "1/6 发行包模式：没有源码，用包内二进制覆盖 $PREFIX/bin"
  mkdir -p "$PREFIX/bin"
  install -m 755 "$PKG_DIR/lidb" "$PKG_DIR/lidbctl" "$PREFIX/bin/"
  SKIP_BUILD=1
fi

# SKIP_BUILD=1：目标机没有 Go（或架构不同，要拷交叉编译好的二进制）时，
# 跳过构建、直接用 $PREFIX/bin 里已有的 lidb / lidbctl。必须显式给，
# 不能自动判断——重装时 $PREFIX/bin 里本来就是上一版二进制，自动跳过等于永远不更新。
if [ "${SKIP_BUILD:-0}" = "1" ]; then
  say "1/6 跳过构建（SKIP_BUILD=1），复用 $PREFIX/bin 里的二进制"
  if [ ! -x "$PREFIX/bin/lidb" ] || [ ! -x "$PREFIX/bin/lidbctl" ]; then
    echo "SKIP_BUILD=1 但 $PREFIX/bin 里没有可执行的 lidb / lidbctl" >&2
    exit 1
  fi
  "$PREFIX/bin/lidb" -version 2>/dev/null || echo "（二进制不认识 -version，继续）"
else
  # sudo 会重置 PATH：调用者直接 `sudo bash deploy/install.sh` 时常常找不到 go，
  # 报出来的是 "go: command not found" 这种看不出该干什么的错。这里先找一遍常见位置，
  # 再给一句能落地的提示（没有 Go 就用 SKIP_BUILD=1 预置二进制）。
  if ! command -v go >/dev/null 2>&1; then
    for c in /usr/local/go/bin/go /usr/lib/go/bin/go /opt/go/bin/go /usr/local/bin/go; do
      if [ -x "$c" ]; then PATH="$(dirname "$c"):$PATH"; export PATH; break; fi
    done
  fi
  if ! command -v go >/dev/null 2>&1; then
    echo "找不到 go：这台机器没有 Go 工具链。二选一——" >&2
    echo "  · 装 Go 1.23+ 后重跑；或" >&2
    echo "  · 预先把交叉编译好的 lidb / lidbctl 放到 $PREFIX/bin，再用 SKIP_BUILD=1 跑本脚本" >&2
    exit 1
  fi
  say "1/6 构建二进制（源码 $SRC，$(go version | awk '{print $3}')）"
  mkdir -p "$PREFIX/bin"
  (cd "$SRC" && go build -trimpath -ldflags "-s -w" -o "$PREFIX/bin/lidb" ./cmd/lidb)
  (cd "$SRC" && go build -trimpath -ldflags "-s -w" -o "$PREFIX/bin/lidbctl" ./cmd/lidbctl)
  chmod 755 "$PREFIX/bin/"*
fi

say "2/6 目录与账户"
mkdir -p "$DATA" "$ETC" "$PREFIX/logs"
chmod 700 "$ETC"
if [ "$(id -u)" = "0" ]; then
  id -u "$USER_NAME" >/dev/null 2>&1 || useradd --system --home "$DATA" --shell /usr/sbin/nologin "$USER_NAME"
  chown -R "$USER_NAME":"$USER_NAME" "$DATA" "$PREFIX/logs"
  # 目录归运行账户所有（700）：密钥属主就是它，别的账户连列目录都做不到
  chown -R "$USER_NAME":"$USER_NAME" "$ETC"
else
  echo "（非 root：跳过建账户，按当前用户运行）"
fi

say "3/6 密钥（数据目录外，0600）"
gen_key() {
  local f=$1
  if [ ! -s "$f" ]; then
    head -c 32 /dev/urandom > "$f"
    chmod 600 "$f"
    [ "$(id -u)" = "0" ] && chown "$USER_NAME":"$USER_NAME" "$f" || true
    echo "  生成 $f"
  else
    echo "  复用 $f"
  fi
}
gen_key "$ETC/enc.key"
gen_key "$ETC/audit.key"
# 锚定与镜像文件要由运行账户自己写，先建好并交出属主（目录本身 700 root，进程进不去写）
for f in "$ETC/audit.anchor" "$ETC/audit.mirror.log"; do
  [ -e "$f" ] || : > "$f"
  chmod 600 "$f"
  [ "$(id -u)" = "0" ] && chown "$USER_NAME":"$USER_NAME" "$f" || true
done
mkdir -p "$DATA-backups" "$ARCHIVE"
[ "$(id -u)" = "0" ] && chown "$USER_NAME":"$USER_NAME" "$ARCHIVE" || true
[ "$(id -u)" = "0" ] && chown "$USER_NAME":"$USER_NAME" "$DATA-backups" || true

say "4/6 TLS 证书"
if [ ! -s "$ETC/tls.crt" ]; then
  CN=${CN:-$(hostname -f 2>/dev/null || hostname)}
  openssl req -x509 -newkey rsa:2048 -nodes -days 365 \
    -keyout "$ETC/tls.key" -out "$ETC/tls.crt" -subj "/CN=$CN" >/dev/null 2>&1
  chmod 600 "$ETC/tls.key"
  [ "$(id -u)" = "0" ] && chown "$USER_NAME":"$USER_NAME" "$ETC/tls.key" "$ETC/tls.crt" || true
  echo "  自签证书 CN=$CN（生产请换成正式证书）"
else
  echo "  复用 $ETC/tls.crt"
fi

ARGS=(
  -addr ":$PORT"
  -dir "$DATA"
  -enc-key-file "$ETC/enc.key"
  -audit-key-file "$ETC/audit.key"
  -audit-anchor "$ETC/audit.anchor"
  -audit-mirror "$ETC/audit.mirror.log"
  -backup-root "$DATA-backups"
  -wal-archive "$ARCHIVE"
  -tls-cert "$ETC/tls.crt" -tls-key "$ETC/tls.key"
  -require-hardening
)
# 多分片部署：SHARDS=4 时按 4 片起（跨片事务、跨片 batch 才有意义）。
if [ -n "${SHARDS:-}" ] && [ "$SHARDS" -gt 1 ]; then
  ARGS+=(-shards "$SHARDS")
  # 分片模式导不出 SCRAM 凭据，带 -proto-addr 会直接退出，所以只给单分片开 PG 线协议。
else
  ARGS+=(-proto-addr ":$PROTO")
fi

say "5/6 守护方式"
SERVICE_MODE=none
# 判据是「有没有 systemd 在跑」，不是「系统health 不 healthy」：
# `systemctl is-system-running` 在系统只是 degraded（很常见——某个跟本服务无关的
# unit 失败过）时也返回非 0，拿它当判据会把一台正常有 systemd 的机器误判成容器，
# 静默退化成 nohup，重启机器后数据库不会自己起来。看运行时目录才是准的。
if [ "$(id -u)" = "0" ] && [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
  SERVICE_MODE=systemd
  cat > /etc/systemd/system/lidb.service <<EOF
[Unit]
Description=LIDB (strict mode)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$USER_NAME
Group=$USER_NAME
ExecStart=$PREFIX/bin/lidb $(printf '%s ' "${ARGS[@]}")
Restart=always
RestartSec=2
LimitNOFILE=65536
# 只允许写数据目录、备份目录、日志目录和 /etc/lidb
ProtectSystem=strict
ReadWritePaths=$DATA $DATA-backups $ARCHIVE $PREFIX/logs $ETC
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable lidb >/dev/null 2>&1 || true
  systemctl restart lidb
else
  SERVICE_MODE=nohup
  # 容器/无 systemd 环境：pidfile + 日志，方便 smoke 与排障。
  #
  # 停旧进程不能只看 pidfile：root 启动时 $$ 记的是 nohup/su 的 pid，
  # 真正的 lidb 是它的子进程；杀掉父进程后子进程还在监听端口，
  # 新进程 bind 失败（"address already in use"）而脚本只在最后报「未就绪」——
  # 表现就是「重装一次服务就起不来了」。所以再按「命令行里带 -dir <DATA>」补一刀，
  # 并等旧进程真的消失。
  if [ -f "$PREFIX/lidb.pid" ]; then
    OLD=$(cat "$PREFIX/lidb.pid" 2>/dev/null || true)
    [ -n "${OLD:-}" ] && kill "$OLD" 2>/dev/null || true
  fi
  for d in /proc/[0-9]*; do
    [ -r "$d/cmdline" ] || continue
    if tr '\0' ' ' < "$d/cmdline" 2>/dev/null | grep -q -- "-dir $DATA"; then
      kill "$(basename "$d")" 2>/dev/null || true
    fi
  done
  for _ in $(seq 1 50); do
    ALIVE=0
    for d in /proc/[0-9]*; do
      [ -r "$d/cmdline" ] || continue
      tr '\0' ' ' < "$d/cmdline" 2>/dev/null | grep -q -- "-dir $DATA" && ALIVE=1
    done
    [ "$ALIVE" = "0" ] && break
    sleep 0.2
  done
  [ "$(id -u)" = "0" ] && chown -R "$USER_NAME":"$USER_NAME" "$PREFIX/logs" "$DATA"
  CMD=$(printf '%q ' "$PREFIX/bin/lidb" "${ARGS[@]}")
  if [ "$(id -u)" = "0" ]; then
    nohup su -s /bin/sh "$USER_NAME" -c "exec $CMD" > "$PREFIX/logs/lidb.log" 2>&1 &
  else
    nohup "$PREFIX/bin/lidb" "${ARGS[@]}" > "$PREFIX/logs/lidb.log" 2>&1 &
  fi
  echo $! > "$PREFIX/lidb.pid"
fi

say "6/6 等待就绪"
# 日志有两种来源：systemd 模式下在 journal 里，nohup 模式下在文件里。下面既要用它
# 排「起不来」的原因，也要从里面捞 bootstrap 的 API Key 和 admin 账号（都只打印一次），
# 所以统一取成文本——之前一处当路径、一处当内容，systemd 模式下就什么都捞不到。
read_log() {
  if [ "$SERVICE_MODE" = "systemd" ]; then
    journalctl -u lidb -n 200 --no-pager 2>/dev/null || true
  else
    cat "$PREFIX/logs/lidb.log" 2>/dev/null || true
  fi
}
for _ in $(seq 1 100); do
  curl -sk --noproxy '*' "https://127.0.0.1:$PORT/v2/health" >/dev/null 2>&1 && break
  sleep 0.2
done
if curl -sk --noproxy '*' "https://127.0.0.1:$PORT/v2/health" >/dev/null 2>&1; then
  echo "  /v2/health 就绪"
else
  echo "  未就绪，日志尾部："; read_log | tail -20; exit 1
fi

LOG=$(read_log)
BOOT=$(printf '%s\n' "$LOG" | grep -a "bootstrap API key (shown once)" | tail -1 || true)
ADMIN=$(printf '%s\n' "$LOG" | grep -a "bootstrap admin account (shown once)" | tail -1 || true)
# 从日志行里切出值本身：journal 会在前面加 "Dec 11 07:36:33 host lidb[pid]:"，
# 所以按最后一个分隔符切，别按行首切。
KEYVAL=$(printf '%s\n' "$BOOT" | sed -n 's/.*bootstrap API key (shown once):[[:space:]]*//p' | tail -1 | tr -d '[:space:]')
PWVAL=$(printf '%s\n' "$ADMIN" | sed -n 's/.*bootstrap admin account (shown once):.*password=//p' | tail -1 | tr -d '[:space:]')

# 凭据落盘：只打印在终端的话，nohup/CI/远程会话里滚一圈就没了——「装完拿不到账号密码」
# 是所有安装路径上的通病，不是某一台机器的问题。这里在打印之外写一份 0600 root 的文件，
# 并明确告诉用户它是一次性的、存好就删。已装过的库（库里已有账户与 Key）不会重印，
# 此时不生成新文件，也不覆盖旧的。
CREDS=$ETC/initial-credentials.txt
if [ -n "$KEYVAL" ] || [ -n "$PWVAL" ]; then
  (
    umask 077
    {
      echo "# LIDB 初始凭据 —— 只在首次启动时产生一次，凭据本身无法再次查看"
      echo "# 存进密码管理器后建议删除本文件：rm -f $CREDS"
      echo "# 安装时间：$(date -Is 2>/dev/null || date)"
      echo "# 主机：$(hostname 2>/dev/null || echo unknown)　版本：$("$PREFIX/bin/lidb" -version 2>/dev/null | head -1 || echo unknown)"
      echo "# 管理面：https://127.0.0.1:$PORT（Bearer Key）　数据面：LIDBP :$PROTO（用户名+密码，无 TLS）"
      echo
      if [ -n "$KEYVAL" ]; then
        echo "# 管理面 API Key（Authorization: Bearer <key>，admin 作用域）"
        echo "api_key=$KEYVAL"
        echo "api_key_fingerprint=$(printf %s "$KEYVAL" | sha256sum | cut -c1-12)"
        echo
      fi
      if [ -n "$PWVAL" ]; then
        echo "# 数据库账号（LIDBP 数据面；也可用来 POST /v2/auth/login 换会话 Key）"
        echo "admin_username=admin"
        echo "admin_password=$PWVAL"
        echo
      fi
      echo "# 改密：$PREFIX/bin/lidbctl user passwd -name admin -addr https://127.0.0.1:$PORT -cacert $ETC/tls.crt -key <api_key>"
      echo "# 忘了密码：停服务后 $PREFIX/bin/lidb -dir $DATA -enc-key-file $ETC/enc.key -reset-admin"
    } > "$CREDS"
    chmod 600 "$CREDS"
    [ "$(id -u)" = "0" ] && chown root:root "$CREDS" 2>/dev/null || true
  )
fi

echo
say "安装完成（守护方式：$SERVICE_MODE）"
echo "  二进制：$PREFIX/bin/{lidb,lidbctl}"
echo "  数据：  $DATA"
echo "  密钥：  $ETC/{enc.key,audit.key,audit.anchor}（0600，禁止放回数据目录）"
echo "  端点：  https://127.0.0.1:$PORT （LIDBP :$PROTO，无 TLS，仅内网）"
# systemd 模式下 stdout 进 journal，$PREFIX/logs 是空的——照旧写文件路径等于给错地址。
if [ "$SERVICE_MODE" = "systemd" ]; then
  echo "  日志：  journalctl -u lidb -f（systemd 接管，不进文件）"
else
  echo "  日志：  $PREFIX/logs/lidb.log"
fi
echo
say "凭据"
# 数据库不只有 Key：SQL 数据面（LIDBP）要的是用户名 + 密码，这条只打印一次。
# 以前只打 Key，装完的人连不上库，还得自己去翻日志。
if [ -n "$KEYVAL" ] || [ -n "$PWVAL" ]; then
  [ -n "$KEYVAL" ] && echo "  API Key：$KEYVAL"
  [ -n "$PWVAL" ] && echo "  admin　：username=admin password=$PWVAL"
  echo "  以上同时写入 $CREDS（0600 root，存好到密码管理器后删掉它）"
else
  if [ -f "$CREDS" ]; then
    echo "  库里已有账户与 Key，本次不重置、不重印；已有凭据继续有效，副本在 $CREDS"
  else
    echo "  库里已有账户与 Key，本次不重置、不重印（重装/升级不会改变凭据）。"
    echo "  密码忘了：停服务后 $PREFIX/bin/lidb -dir $DATA -enc-key-file $ETC/enc.key -reset-admin"
  fi
fi

echo
say "下一步"
echo "  探活：curl -sk https://127.0.0.1:$PORT/v2/health"
echo "  签发业务 Key（别把上面的 admin Key 直接给应用）："
echo "    $PREFIX/bin/lidbctl key add -name web -scope read -tables <表名> -ttl 720h \\"
echo "      -addr https://127.0.0.1:$PORT -cacert $ETC/tls.crt -key <api_key>"
echo "  连库（LIDBP :$PROTO）：username=admin + 上面的密码；Node 客户端见 clients/node/"

echo
say "安全检查（三步，装完就该做）"
echo "  1) 改掉 admin 初始密码（它会留在 $CREDS 和系统日志里）："
echo "     $PREFIX/bin/lidbctl user passwd -name admin -addr https://127.0.0.1:$PORT -cacert $ETC/tls.crt -key <api_key>"
echo "  2) $PORT/$PROTO 默认监听 0.0.0.0：只给内网用就限防火墙来源；9729 无 TLS，别暴露公网"
echo "  3) 自签证书：客户端要信任 $ETC/tls.crt（Node: NODE_EXTRA_CA_CERTS=$ETC/tls.crt；curl: --cacert）"
