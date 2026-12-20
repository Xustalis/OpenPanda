#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# 部署 OpenPanda 到嵌入式 Linux 节点（示例脚本，按设备调整）。
# 用法: ./scripts/deploy-opi.sh [host]
# 步骤: 交叉编译 → scp 二进制/能力卡/配置 → 安装 systemd 服务 → 重启
set -euo pipefail

HOST="${1:-node-arm64-0}"
REMOTE_DIR="${REMOTE_DIR:-/opt/openpanda}"
REMOTE_USER="${REMOTE_USER:-openpanda}"
TARGET="${REMOTE_USER}@${HOST}"

# 嵌入式节点默认 lite 构建（无内嵌控制台/TUI）；FULL=1 切回完整构建。
if [ "${FULL:-0}" = "1" ]; then
  BIN="panda-linux-arm64";  BUILD="build-linux-arm64"
else
  BIN="panda-lite-linux-arm64"; BUILD="build-lite-linux-arm64"
fi

echo "==> 交叉编译 $BIN"
make "$BUILD"

echo "==> 停止服务（释放正在运行的二进制）"
ssh "$TARGET" "sudo -n systemctl stop openpanda 2>/dev/null || true"

echo "==> 上传到 $TARGET:$REMOTE_DIR"
ssh "$TARGET" "sudo -n mkdir -p '$REMOTE_DIR/data' '$REMOTE_DIR/memory' '$REMOTE_DIR/projects' '$REMOTE_DIR/skills' && sudo -n chown -R '${REMOTE_USER}:${REMOTE_USER}' '$REMOTE_DIR'"
scp "bin/$BIN" "$TARGET:$REMOTE_DIR/panda"
scp config/capabilities.example-edge.yaml "$TARGET:$REMOTE_DIR/capabilities.yaml"
scp testdata/deploy-opi.yaml "$TARGET:$REMOTE_DIR/config.yaml"
ssh "$TARGET" "chmod +x $REMOTE_DIR/panda"

# 共享密钥（gitignored，来自 data/network-secret）经 systemd EnvironmentFile 注入，
# 不写入 config.yaml——后者由 testdata/deploy-opi.yaml 生成、会被 git 跟踪。
if [ -f data/network-secret ]; then
  # 密钥经 ssh stdin 直达远端,不落本地磁盘:固定 /tmp 路径在多用户机器上
  # 可被预先创建(含符号链接),写入窗口内他人可读,而这个值是 mesh 成员密钥。
  printf 'OPENPANDA_SHARED_SECRET=%s\n' "$(cat data/network-secret)" \
    | ssh "$TARGET" "umask 077; tmp=\$(mktemp '$REMOTE_DIR/.openpanda.env.XXXXXX'); trap 'rm -f \"\$tmp\"' EXIT; cat > \"\$tmp\" && chmod 600 \"\$tmp\" && mv -f \"\$tmp\" '$REMOTE_DIR/openpanda.env'"
else
  echo "!! 缺少 data/network-secret；WS 监听将因无 shared_secret 而禁用" >&2
fi

echo "==> 安装 systemd 服务"
ssh "$TARGET" "sudo -n tee /etc/systemd/system/openpanda.service >/dev/null && sudo -n chmod 644 /etc/systemd/system/openpanda.service" < scripts/openpanda.service

echo "==> 启用并重启服务"
ssh "$TARGET" "sudo -n systemctl daemon-reload && sudo -n systemctl enable --now openpanda >/dev/null 2>&1; sudo -n systemctl restart openpanda"

echo "==> 完成。状态："
ssh "$TARGET" "systemctl is-active openpanda; journalctl -u openpanda -n 5 --no-pager"
