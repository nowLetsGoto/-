#!/bin/bash
# install-runner.sh · 把本机注册成 GitHub Actions 自建 runner，用于「合并即部署」。
#
# 职责：下载官方 runner → 用一次性 token 注册到指定仓库 → 交给 launchd 常驻。
# 输入：RUNNER_TOKEN（仓库 Settings → Actions → Runners → New self-hosted runner 里那串一次性 token）；
#       可选 RUNNER_URL（默认本仓库）、RUNNER_VERSION（默认取最新发布）。
# 输出：~/dandelion-runner 常驻并开机自启，监听标签 self-hosted/macos/dandelion。
# 边界：不改仓库任何文件、不装全局依赖、不碰已有服务；卸载用 --uninstall。
#
# 为什么用自建 runner 而不是 webhook：runner 是出站连接，
# 本机不需要暴露任何新端口或新域名，也不需要在仓库里存一份能被拿来触发部署的密钥。
#
# 用法：RUNNER_TOKEN=xxxx bash scripts/install-runner.sh
set -euo pipefail

REPO_URL="${RUNNER_URL:-https://github.com/nowLetsGoto/-}"
RUNNER_DIR="${HOME}/dandelion-runner"
LABELS="self-hosted,macos,dandelion"

say() { printf '\n\033[1m== %s ==\033[0m\n' "$1"; }
ok()  { printf '  \033[32m✓ %s\033[0m\n' "$1"; }

# 卸载只需要停服务、摘掉 plist、删目录：注册信息随之失效，不必再去调一次 API。
if [ "${1:-}" = "--uninstall" ]; then
  say '卸载 runner'
  if [ -x "${RUNNER_DIR}/svc.sh" ]; then
    ( cd "${RUNNER_DIR}" && ./svc.sh stop >/dev/null 2>&1; ./svc.sh uninstall >/dev/null 2>&1 ) || true
  fi
  rm -rf "${RUNNER_DIR}"
  ok '已移除 ~/dandelion-runner 与其 LaunchAgent'
  echo '  仓库侧的离线 runner 记录需在 Settings → Actions → Runners 手动删除'
  exit 0
fi

if [ -z "${RUNNER_TOKEN:-}" ]; then
  cat >&2 <<'USAGE'
缺少 RUNNER_TOKEN。

获取方式（需要仓库管理员权限）：
  GitHub → 仓库 → Settings → Actions → Runners → New self-hosted runner
  页面上的 ./config.sh --token 后面那串就是，一次性有效（约 1 小时）。

然后执行：
  RUNNER_TOKEN=<粘贴> bash scripts/install-runner.sh
USAGE
  exit 1
fi

say '1/4 准备 runner 目录'
mkdir -p "${RUNNER_DIR}"

# 版本取最新发布而不是写死：runner 与 GitHub 服务端有版本协商，太旧会被拒。
VERSION="${RUNNER_VERSION:-}"
if [ -z "${VERSION}" ]; then
  VERSION="$(curl -fsSL https://api.github.com/repos/actions/runner/releases/latest \
    | python3 -c 'import json,sys; print(json.load(sys.stdin)["tag_name"].lstrip("v"))')"
fi
ok "版本 ${VERSION}"

case "$(uname -m)" in
  arm64)  ASSET="actions-runner-osx-arm64-${VERSION}.tar.gz" ;;
  x86_64) ASSET="actions-runner-osx-x64-${VERSION}.tar.gz" ;;
  *) echo '不支持的架构' >&2; exit 1 ;;
esac

# 已解压过就跳过下载；重复执行本脚本不该重下 90MB。
if [ ! -x "${RUNNER_DIR}/config.sh" ]; then
  say '2/4 下载并解压'
  # GitHub 直连在本网络不稳定，先直连、失败再走镜像；两者都是官方产物。
  URL="https://github.com/actions/runner/releases/download/v${VERSION}/${ASSET}"
  curl -fsSL --max-time 240 -o "${RUNNER_DIR}/runner.tar.gz" "${URL}" \
    || curl -fsSL --max-time 240 -o "${RUNNER_DIR}/runner.tar.gz" "https://gh-proxy.com/${URL}"
  tar -xzf "${RUNNER_DIR}/runner.tar.gz" -C "${RUNNER_DIR}"
  rm -f "${RUNNER_DIR}/runner.tar.gz"
  ok '已解压'
else
  say '2/4 已存在，跳过下载'
  ok "${RUNNER_DIR}"
fi

say '3/4 注册到仓库'
# --replace：重装时覆盖同名 runner，避免在 GitHub 上堆一串离线记录；
# --unattended：无人交互，token 已在环境里。
( cd "${RUNNER_DIR}" && ./config.sh --unattended --replace \
    --url "${REPO_URL}" --token "${RUNNER_TOKEN}" \
    --labels "${LABELS}" --work _work )
ok '注册完成'

say '4/4 安装为常驻服务'
# svc.sh 在 macOS 上创建的是当前用户的 LaunchAgent（非系统级），不需要 sudo。
( cd "${RUNNER_DIR}" && ./svc.sh install >/dev/null && ./svc.sh start >/dev/null )
ok '服务已启动'

echo
echo '完成。之后 push 到 main 就会自动部署；运行记录见仓库 Actions 页。'
echo '验证：  ~/dandelion-runner/svc.sh status'
