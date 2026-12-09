#!/usr/bin/env bash
# LIDB 看护进程：数据库进程静默消失时自动拉起，并记录「什么时候、为什么」。
#
# 为什么需要它：0.22.0 升级过程中发现生产 9712 的进程在 01:24 之后不见了，
# out.log 里没有 "lidb stopped"（不是优雅退出），内核日志里也没有 OOM 记录。
# 不管是会话清理还是被信号杀掉，结论都一样：**没人看护的进程迟早会不见了而你不知道**。
# 数据库不能靠人盯着，所以把它做成开机即跑的看护循环。
#
# 用法（生产）：setsid nohup bash supervisor-db.sh >> supervisor-db.log 2>&1 &
# 停止：先 touch .supervisor-stop，再 kill 看护进程（避免它立刻把库拉起来）。
set -uo pipefail

RUN=/home/user/lidb-run
CHECK_INTERVAL=${CHECK_INTERVAL:-5}
STOP_FILE=$RUN/.supervisor-stop
LOG=$RUN/supervisor-db.log

log() { printf '%s %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*"; }

# 只认「命令行里带 -addr 0.0.0.0:9712 的 lidb 进程」。
# 不能用 pkill -f：从库的命令行里也带主库地址，模糊匹配会一杀一串；
# 用 /proc/<pid>/comm 精确匹配进程名，再校验参数。
db_pids() {
  local pid
  for pid in $(ps -eo pid,comm | awk '$2=="lidb"{print $1}'); do
    if tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null | grep -q -- "-addr 0.0.0.0:9712"; then
      echo "$pid"
    fi
  done
}

health_ok() {
  curl -s -o /dev/null -m 5 http://127.0.0.1:9712/v2/health
}

log "supervisor started (interval ${CHECK_INTERVAL}s, dir $RUN)"
while true; do
  if [ -f "$STOP_FILE" ]; then
    log "stop file present, exiting without restarting the database"
    exit 0
  fi
  pids=$(db_pids)
  if [ -z "$pids" ]; then
    log "MISSING: no lidb process for :9712; restarting via start.sh"
    ( cd "$RUN" && bash start.sh ) >> "$LOG" 2>&1
    sleep 3
    if health_ok; then
      log "recovered: health ok, pids=$(db_pids | tr '\n' ' ')"
    else
      log "restart attempted but health still failing; will retry next tick"
    fi
  elif ! health_ok; then
    # 进程在但 /v2/health 不答：可能是启动中、也可能卡在刷盘/压实。
    # 只记录，不杀——杀一个正在做正确事情的进程是更坏的故障。
    log "process alive (pid $pids) but /v2/health not answering yet"
  fi
  sleep "$CHECK_INTERVAL"
done
