#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# 一键部署 OpenPanda 到香橙派（PI_HOST/PI_USER 可覆盖）。
#
# 用法（在 Mac / 开发机上执行）:
#   PI_HOST=<pi 的 IP 或主机名> ./scripts/deploy-pi.sh
#   PI_HOST=orangepi.local PI_USER=pi ./scripts/deploy-pi.sh
#
# 前置: Pi 的 sshd 可达（若未开启，先在 Pi 本机终端执行:
#   sudo systemctl enable --now ssh）
#
# 步骤:
#   1. 交叉编译 linux-arm64
#   2. 上传二进制（原子替换 ~/openpanda/panda 与 ~/.local/bin/panda）
#   3. 安装 systemd 服务（unit 文件经 scp 落盘，避免远端 heredoc 嵌套）
#      —— 开机自启、崩溃自动拉起
#   4. 顺带确保 sshd 开机自启
#   5. 健康检查: 服务 active + 7836 监听 + 版本号
set -euo pipefail

# PI_HOST 没有默认值，且必须由调用方给出: 这里曾经硬编码一台开发机的
# 局域网地址，于是任何人跑这个脚本都会去部署别人网段里的某台机器 —— 要么
# 超时，要么打到一台不相干的主机上。没有 PI_HOST 就直接退出。
HOST="${PI_HOST:-}"
if [ -z "$HOST" ]; then
  echo "用法: PI_HOST=<pi 的 IP 或主机名> [PI_USER=<登录用户>] $0" >&2
  exit 2
fi
USER_="${PI_USER:-$(id -un)}"
TARGET="${USER_}@${HOST}"
REMOTE_DIR="/home/${USER_}/openpanda"
HERE="$(cd "$(dirname "$0")/.." && pwd)"

# Pi 类设备默认上 lite 构建：内嵌控制台与 TUI 在这些设备上不会打开，
# 省内存也省传输体积。要完整构建（本机要看 TUI/控制台）用 FULL=1。
if [ "${FULL:-0}" = "1" ]; then
  BIN="panda-linux-arm64";  BUILD="build-linux-arm64"
else
  BIN="panda-lite-linux-arm64"; BUILD="build-lite-linux-arm64"
fi

echo "==> 交叉编译 $BIN"
(cd "$HERE" && make "$BUILD")

echo "==> 上传二进制并安装 systemd 服务"
# 注意: 用 pgrep -x 精确匹配进程名；pkill -f 'panda daemon' 会匹配到
# 这条 ssh 命令自身的命令行，把远端 shell 一起杀掉导致连接中断。
REMOTE_TMP="$(ssh "$TARGET" 'mktemp -d "${TMPDIR:-/tmp}/openpanda-deploy.XXXXXX"')"
cleanup_remote() {
  ssh "$TARGET" "rm -rf '$REMOTE_TMP'" >/dev/null 2>&1 || true
}
trap cleanup_remote EXIT
scp -q "$HERE/bin/$BIN" "$TARGET:$REMOTE_TMP/panda.new"
sed \
  -e "s|^User=openpanda$|User=${USER_}|" \
  -e "s|^Group=openpanda$|Group=${USER_}|" \
  -e "s|^EnvironmentFile=/opt/openpanda/openpanda.env$|EnvironmentFile=-${REMOTE_DIR}/openpanda.env|" \
  -e "s|/opt/openpanda|${REMOTE_DIR}|g" \
  "$HERE/scripts/openpanda.service" > "$HERE/bin/.openpanda-pi.service"
scp -q "$HERE/bin/.openpanda-pi.service" "$TARGET:$REMOTE_TMP/openpanda.service"
rm -f "$HERE/bin/.openpanda-pi.service"

ssh "$TARGET" "
  set -e
  sudo -n systemctl stop openpanda 2>/dev/null || true
  PIDS=\$(pgrep -x panda || true)
  [ -n \"\$PIDS\" ] && kill \$PIDS || true
  sleep 1
  install -d -m 755 '$REMOTE_DIR' \"\$HOME/.local/bin\"
  install -m 755 '$REMOTE_TMP/panda.new' '$REMOTE_DIR/panda'
  install -m 755 '$REMOTE_TMP/panda.new' \"\$HOME/.local/bin/panda\"
  sudo -n install -m 644 '$REMOTE_TMP/openpanda.service' /etc/systemd/system/openpanda.service
  sudo -n systemctl daemon-reload
  sudo -n systemctl enable openpanda
  sudo -n systemctl restart openpanda
  sudo -n systemctl enable ssh 2>/dev/null || true
"

echo "==> 健康检查"
sleep 3
ssh "$TARGET" "
  systemctl is-active openpanda
  /home/${USER_}/.local/bin/panda version
  ss -ltn | grep -q ':7836' && echo 'listen :7836 OK' || echo 'listen :7836 MISSING'
  journalctl -u openpanda -n 3 --no-pager -o cat
"
echo "==> 完成。"
