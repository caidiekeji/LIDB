#!/usr/bin/env bash
# 交叉编译发布包：linux / windows / darwin × amd64 / arm64，另加 linux/armv7（32 位 ARM）。
#
# 纯 Go 标准库实现，没有 cgo，所以不需要目标平台的 C 工具链，任何一台机器都能交叉编译。
# 产物：dist/lidb-<version>-<os>-<arch>/ 目录 + 同名 .tar.gz（windows 为 .zip）。
#
# 用法：
#   ./scripts/release.sh              # 版本取 VERSION 环境变量，默认 0.9.0
#   VERSION=1.0.0 ./scripts/release.sh
set -euo pipefail

cd "$(dirname "$0")/.."
VERSION="${VERSION:-$(cat VERSION 2>/dev/null || echo 0.0.0)}"
OUT="dist"
LDFLAGS="-s -w -X main.Version=${VERSION}"

mkdir -p "$OUT"

# 只清同版本的产物（目录名自带版本号，别的版本留着）。
#
# 顺带处理一个真踩到的坑：项目目录在 FUSE 上，如果 dist 里的二进制正在运行，
# 删掉它之后目录里会留一个 .fuse* 占位文件，rmdir 就报 "Directory not empty"
# ——此时删掉占位再删目录即可；要是还删不掉，说明进程确实占着，直接失败说清楚，
# 不静默跳过（跳过会让新包和旧二进制混在一起）。
for d in "$OUT"/lidb-"$VERSION"-*; do
  [ -e "$d" ] || continue
  rm -rf "$d" 2>/dev/null || true
  if [ -e "$d" ]; then
    find "$d" -maxdepth 1 \( -name '.fuse*' -o -name '.nfs*' \) -delete 2>/dev/null || true
    rm -rf "$d" 2>/dev/null || true
  fi
  if [ -e "$d" ]; then
    echo "错误：$d 删不掉，里面有正在运行的可执行文件（先停掉 lidb 再发布）" >&2
    exit 1
  fi
done

targets="linux/amd64 linux/arm64 linux/armv7 windows/amd64 windows/arm64 darwin/amd64 darwin/arm64"

for t in $targets; do
  os="${t%/*}"
  arch="${t#*/}"

  # linux/armv7 是 32 位 ARM（GOARCH=arm + GOARM=7）：电视盒子、老树莓派这类设备。
  # 它们的内核与用户态都是 32 位，arm64 的包在上面直接 Exec format error，
  # 所以必须单列一个目标；包名写 armv7 而不是 arm，让人一眼看出是硬浮点 v7。
  goarch="$arch"
  goarm=""
  if [ "$arch" = "armv7" ]; then
    goarch="arm"
    goarm="7"
  fi

  name="lidb-${VERSION}-${os}-${arch}"
  dir="$OUT/$name"
  mkdir -p "$dir"

  ext=""
  [ "$os" = "windows" ] && ext=".exe"

  echo "==> $name"
  GOOS="$os" GOARCH="$goarch" GOARM="$goarm" CGO_ENABLED=0 go build -trimpath -ldflags "$LDFLAGS" -o "$dir/lidb$ext" ./cmd/lidb
  GOOS="$os" GOARCH="$goarch" GOARM="$goarm" CGO_ENABLED=0 go build -trimpath -ldflags "$LDFLAGS" -o "$dir/lidbctl$ext" ./cmd/lidbctl
  GOOS="$os" GOARCH="$goarch" GOARM="$goarm" CGO_ENABLED=0 go build -trimpath -ldflags "$LDFLAGS" -o "$dir/replica$ext" ./cmd/replica

  # 管理台是静态文件，各平台共用同一份
  cp -r web "$dir/web"
  # 装成服务（独立账户、密钥、自签 TLS）用的脚本，跟着包一起发，
  # 免得下载下来的人还要另外去仓库里取；解压即用的场景用不到它。
  cp deploy/install.sh "$dir/install.sh" && chmod 755 "$dir/install.sh"
  cp USAGE.md "$dir/USAGE.md" 2>/dev/null || true
  cp LICENSE "$dir/LICENSE" 2>/dev/null || true

  if [ "$os" = "windows" ]; then
    python3 - "$dir" "$OUT/$name.zip" <<'PY'
import os, sys, zipfile
src, dst = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(dst, "w", zipfile.ZIP_DEFLATED) as z:
    for root, _, files in os.walk(src):
        for f in files:
            p = os.path.join(root, f)
            z.write(p, os.path.relpath(p, os.path.dirname(src)))
PY
    echo "    -> $OUT/$name.zip"
  else
    tar -C "$OUT" -czf "$OUT/$name.tar.gz" "$name"
    echo "    -> $OUT/$name.tar.gz"
  fi
done

echo
echo "done. 产物在 $OUT/"
ls -1sh "$OUT" | sed 's/^/  /'
