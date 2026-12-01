#!/bin/bash
# 自动部署 · 检测 GitHub origin/main 更新并部署到本机。
# 职责：轮询远程 main → 校验工作区 → fast-forward → 构建并重启常驻服务。
# 输入：git remote origin/main；本机 Makefile 的 deploy 目标。
# 输出：~/dandelion-runtime/logs/auto-deploy.log 记录每次判定与部署结果。
# 边界：只容忍 server/public/index.html 这一构建产物被改写；其余本地改动一律拒绝部署，
#       绝不 reset --hard / stash，避免吞掉用户未提交的工作。并发由目录锁互斥。
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

# launchd 的 PATH 只有 /usr/bin:/bin，这里补齐构建与 Git 所需路径。
# Node 优先用稳定的 /usr/local/bin（nvm 路径会随版本变化，不作为首选）。
export PATH="/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin:$PATH"

LOG_DIR="$HOME/dandelion-runtime/logs"
LOG_FILE="$LOG_DIR/auto-deploy.log"
LOCK_DIR="$LOG_DIR/.auto-deploy.lock"
BRANCH="main"
REMOTE_REF="origin/$BRANCH"
BUILD_ARTIFACT="server/public/index.html"

mkdir -p "$LOG_DIR"

log() {
  printf '[%s] %s\n' "$(date '+%F %T')" "$*" >> "$LOG_FILE"
}

# 互斥锁：构建约 5 秒，轮询间隔 300 秒，正常不会重叠；
# 但手动触发与定时触发可能撞上，用 mkdir 的原子性保证只有一个实例工作。
if ! mkdir "$LOCK_DIR" 2>/dev/null; then
  log "SKIP  上一次部署尚未结束，跳过本次"
  exit 0
fi
trap 'rmdir "$LOCK_DIR" 2>/dev/null || true' EXIT

# 第 1 步：抓取远程引用。网络失败不应刷屏，只记一条日志，等下一轮重试。
if ! git fetch --quiet origin "$BRANCH" >> "$LOG_FILE" 2>&1; then
  log "ERROR git fetch 失败，跳过本次（检查网络或 GitHub 认证）"
  exit 1
fi

LOCAL_SHA="$(git rev-parse HEAD)"
REMOTE_SHA="$(git rev-parse "$REMOTE_REF")"

if [ "$LOCAL_SHA" = "$REMOTE_SHA" ]; then
  log "NOOP  已是最新 $LOCAL_SHA"
  exit 0
fi

# 第 2 步：工作区安全校验。
# server/public/index.html 由 make build 改写且被 git 跟踪，允许先还原；
# 其他任何未提交改动（含未跟踪文件里的源码）都说明用户正在编辑，必须停下。
DIRTY="$(git status --porcelain | grep -v "^ M $BUILD_ARTIFACT\$" || true)"
if [ -n "$DIRTY" ]; then
  log "ERROR 工作区存在非构建产物的改动，拒绝自动部署："
  log "$DIRTY" | sed 's/^/       /' >> "$LOG_FILE"
  exit 1
fi

# 第 3 步：还原构建产物后快进。--ff-only 保证不会把本地提交悄悄合并掉；
# 若 main 上出现意外提交，宁可失败让人来处理。
git checkout -- "$BUILD_ARTIFACT" 2>> "$LOG_FILE"
if ! git merge --ff-only "$REMOTE_REF" >> "$LOG_FILE" 2>&1; then
  log "ERROR 快进失败（本地 main 与远程分叉？），拒绝部署"
  exit 1
fi

log "UPDATE $LOCAL_SHA -> $REMOTE_SHA，开始构建"

# 第 4 步：构建 + 更新二进制 + 重启 launchd 服务。
if make deploy >> "$LOG_FILE" 2>&1; then
  log "OK    已部署 $REMOTE_SHA"
else
  log "ERROR make deploy 失败，详见本日志中的构建输出"
  exit 1
fi
