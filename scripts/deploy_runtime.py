#!/usr/bin/env python3
"""职责：检查 Mac 部署前置条件、原子发布运行文件并重启 launchd 服务。
输入：本次部署状态、bin/dandelion、当前用户的服务配置；输出：发布标记与旧进程信息。
边界：仅显式 publish 命令修改运行文件和重启服务；不构建、不发送消息、不读取 .env。
"""

import argparse
import hashlib
import os
import re
import shutil
import subprocess
import tempfile
from pathlib import Path

from deploy_state import DeploymentError, begin, failed, passed, public_url, save_state


SERVICE_LABEL = "com.dandelion.server"
RUNTIME = Path.home() / "dandelion-runtime" / "dandelion"


def service_target():
    return f"gui/{os.getuid()}/{SERVICE_LABEL}"


def service_info(timeout=5):
    try:
        result = subprocess.run(
            ["launchctl", "print", service_target()], capture_output=True, text=True, timeout=timeout,
        )
    except (OSError, subprocess.SubprocessError):
        raise DeploymentError("无法读取 launchd 服务，请确认 runner 账号与服务安装账号一致") from None
    if result.returncode != 0:
        raise DeploymentError("com.dandelion.server 未安装或当前 runner 账号不可访问")
    return result.stdout


def service_pid(info):
    match = re.search(r"^\s*pid = (\d+)\s*$", info, re.MULTILINE)
    return int(match.group(1)) if match else None


def digest(path):
    checksum = hashlib.sha256()
    with Path(path).open("rb") as source:
        for chunk in iter(lambda: source.read(1024 * 1024), b""):
            checksum.update(chunk)
    return checksum.hexdigest()


def prepare():
    state = begin("prepare")
    if state["sha"] != state["target_sha"] or state["branch"] != "main":
        raise DeploymentError("仅允许部署 main 分支上本次运行指定的提交")
    state["public_url"] = public_url(os.environ.get("PUBLIC_BASE_URL", ""))
    for command in ("git", "node", "npm", "go", "make", "launchctl", "lsof"):
        if not shutil.which(command):
            raise DeploymentError(f"runner 缺少所需命令：{command}")
    info = service_info()
    # launchctl 输出还包含环境凭据，只解析必要字段，不写入日志或状态文件。
    program = re.search(r"^\s*program = (.+?)\s*$", info, re.MULTILINE)
    if not program or Path(program.group(1).strip('"')).resolve() != RUNTIME.resolve():
        raise DeploymentError("launchd 运行路径与 ~/dandelion-runtime/dandelion 不一致")
    save_state(state)


def publish(source=None):
    state = begin("publish")
    info = service_info()
    state["old_pid"] = service_pid(info)
    save_state(state)
    source = Path(source or "bin/dandelion")
    if not source.is_file():
        raise DeploymentError("未找到 bin/dandelion，请先完成构建")
    RUNTIME.parent.mkdir(parents=True, exist_ok=True)
    (RUNTIME.parent / "logs").mkdir(exist_ok=True)
    temporary = None
    try:
        descriptor, name = tempfile.mkstemp(prefix=".dandelion-", dir=RUNTIME.parent)
        os.close(descriptor)
        temporary = Path(name)
        shutil.copyfile(source, temporary)
        temporary.chmod(0o755)
        checksum = digest(source)
        if digest(temporary) != checksum:
            raise DeploymentError("运行文件复制校验失败，尚未替换线上文件")
        os.replace(temporary, RUNTIME)
        state.update(published=True, artifact_sha256=checksum)
        save_state(state)
        result = subprocess.run(
            ["launchctl", "kickstart", "-k", service_target()],
            capture_output=True, timeout=15,
        )
        if result.returncode != 0:
            raise DeploymentError("运行文件已替换，但 launchd 重启失败")
    finally:
        if temporary is not None:
            temporary.unlink(missing_ok=True)
    passed("publish")


def main():
    parser = argparse.ArgumentParser(description="检查并发布 Mac 常驻服务")
    parser.add_argument("action", choices=["prepare", "publish"])
    args = parser.parse_args()
    stage = "prepare" if args.action == "prepare" else "publish"
    try:
        prepare() if args.action == "prepare" else publish()
    except DeploymentError as error:
        failed(stage, str(error))
        parser.exit(1, f"{error}\n")
    except (OSError, subprocess.SubprocessError):
        reason = "运行文件或服务操作失败，检查 runner 权限及常驻服务配置"
        failed(stage, reason)
        parser.exit(1, reason + "\n")


if __name__ == "__main__":
    main()
