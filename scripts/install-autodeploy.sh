#!/bin/bash
# 安装/卸载「自动部署」定时任务（launchd LaunchAgent）。
# 职责：生成 com.dandelion.autodeploy.plist → 注册到 launchd → 回查校验；卸载时反向操作。
# 输入：当前仓库根目录（脚本自动推导）、可选参数 --uninstall。
# 输出：每 300 秒执行一次 scripts/auto-deploy.sh；日志在 ~/dandelion-runtime/logs/auto-deploy*。
# 边界：只管理这一个 label，不碰 server/tunnel/vite 等现有服务；重复安装安全（先 bootout）。
set -eu

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
UID_NUM="$(id -u)"
DOMAIN="gui/${UID_NUM}"
AGENTS="$HOME/Library/LaunchAgents"
LABEL="com.dandelion.autodeploy"
PLIST="${AGENTS}/${LABEL}.plist"
LOG_DIR="$HOME/dandelion-runtime/logs"

usage() {
  echo "用法：bash scripts/install-autodeploy.sh [--uninstall]"
  echo "  （默认）安装并启动每 5 分钟轮询 origin/main 的自动部署任务"
  echo "  --uninstall  移除该定时任务，不影响其他服务"
}

do_uninstall() {
  launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
  rm -f "$PLIST"
  echo "已卸载 $LABEL（不影响 server / tunnel / vite 服务）"
  exit 0
}

[ "${1:-}" = "--uninstall" ] && do_uninstall
[ "${1:-}" = "--help" ] && { usage; exit 0; }

if [ ! -x "${ROOT}/scripts/auto-deploy.sh" ]; then
  chmod +x "${ROOT}/scripts/auto-deploy.sh"
fi

mkdir -p "$AGENTS" "$LOG_DIR"

# plist 用绝对路径引用脚本，避免 launchd 工作目录不确定导致找不到文件。
# RunAtLoad=false：安装当下不触发部署（避免刚装就重启生产服务）；
# StartInterval=300：每 5 分钟一次，远程 push 后最多 5 分钟生效。
cat > "$PLIST" <<PLIST_EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>${LABEL}</string>
	<key>ProgramArguments</key>
	<array>
		<string>/bin/bash</string>
		<string>${ROOT}/scripts/auto-deploy.sh</string>
	</array>
	<key>StartInterval</key>
	<integer>300</integer>
	<key>RunAtLoad</key>
	<false/>
	<key>KeepAlive</key>
	<false/>
	<key>StandardOutPath</key>
	<string>${LOG_DIR}/auto-deploy.launchd.log</string>
	<key>StandardErrorPath</key>
	<string>${LOG_DIR}/auto-deploy.launchd.err.log</string>
</dict>
</plist>
PLIST_EOF
chmod 600 "$PLIST"

# 重复安装时先卸载旧实例。launchd 对刚 bootout 的 label 有短暂冷却期，
# 立即 bootstrap 可能返回 EX_CONFIG(78)，因此短暂等待后重试一次。
launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
sleep 1
if ! launchctl bootstrap "$DOMAIN" "$PLIST" 2>/dev/null; then
  sleep 2
  launchctl bootstrap "$DOMAIN" "$PLIST" 2>/dev/null || true
fi

# bootstrap 返回 0 不代表真的注册成功，必须回查。
if launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1; then
  echo "已安装 $LABEL：每 5 分钟检查 origin/main，有更新则自动构建并重启服务"
  echo "日志：${LOG_DIR}/auto-deploy.log"
else
  echo "注册失败，请手动执行：launchctl bootstrap $DOMAIN $PLIST" >&2
  exit 1
fi
