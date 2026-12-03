#!/usr/bin/env python3
"""职责：核验部署后的运行文件、新进程、本机依赖与公网入口。
输入：部署状态、launchd 进程信息与 HTTP 响应；输出：分阶段验收结果。
边界：不重启服务、不改运行文件；HTTP 探测使用超时与无缓存请求，不发送业务请求。
"""

import argparse
import json
import re
import subprocess
import time
import urllib.error
import urllib.request

from deploy_runtime import RUNTIME, digest, service_info, service_pid
from deploy_state import DeploymentError, begin, failed, passed, public_url, save_state


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, request, fp, code, message, headers, new_url):
        return None


def request(url, timeout):
    probe = urllib.request.Request(url, headers={
        "Cache-Control": "no-cache, no-store", "User-Agent": "Dandelion-Deploy/1",
    })
    try:
        with urllib.request.build_opener(NoRedirect()).open(probe, timeout=timeout) as response:
            return response.status, response.headers.get("Content-Type", ""), response.read(65537)
    except urllib.error.HTTPError as error:
        raise DeploymentError(f"HTTP 检查返回 {error.code}") from None
    except (OSError, urllib.error.URLError):
        raise DeploymentError("HTTP 检查连接失败或超时") from None


def check_health(url, timeout):
    status, content_type, body = request(url, timeout)
    if status != 200 or "application/json" not in content_type.lower() or len(body) > 65536:
        raise DeploymentError("健康接口未返回有效 JSON 成功响应")
    try:
        result = json.loads(body)
    except (ValueError, UnicodeError):
        raise DeploymentError("健康接口返回了无效 JSON") from None
    if not isinstance(result, dict) or type(result.get("code")) is not int or result["code"] != 0:
        raise DeploymentError("健康接口业务状态码异常")
    data = result.get("data")
    if not isinstance(data, dict) or data.get("status") != "ok":
        raise DeploymentError("健康接口服务状态异常")
    if data.get("dbOk") is not True:
        raise DeploymentError("数据库健康检查未通过")
    if data.get("storageWritable") is not True:
        raise DeploymentError("存储目录可写性检查未通过")


def check_process(state, deadline):
    info = service_info(remaining_timeout(deadline))
    pid = service_pid(info)
    if not pid or pid == state.get("old_pid") or not re.search(r"^\s*state = running\s*$", info, re.MULTILINE):
        raise DeploymentError("launchd 新进程尚未就绪")
    try:
        result = subprocess.run(
            ["lsof", "-nP", "-a", "-p", str(pid), "-iTCP:10088", "-sTCP:LISTEN", "-t"],
            capture_output=True, text=True, timeout=remaining_timeout(deadline),
        )
    except (OSError, subprocess.SubprocessError):
        raise DeploymentError("无法核验服务端口归属") from None
    if result.returncode != 0 or str(pid) not in result.stdout.split():
        raise DeploymentError("10088 端口尚未由新的 launchd 服务进程监听")
    return pid


def retry(probe, seconds=60):
    deadline = time.monotonic() + seconds
    last_error = DeploymentError("验收等待窗口已耗尽")
    while time.monotonic() < deadline:
        try:
            return probe(deadline)
        except DeploymentError as error:
            last_error = error
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise
            time.sleep(min(2, remaining))
    raise last_error


def remaining_timeout(deadline):
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise DeploymentError("验收等待窗口已耗尽")
    return min(5, remaining)


def verify_local():
    state = begin("local")
    if not state.get("published") or digest(RUNTIME) != state.get("artifact_sha256"):
        raise DeploymentError("已安装二进制与本次构建产物不一致")

    def probe(deadline):
        pid = check_process(state, deadline)
        check_health("http://127.0.0.1:10088/healthz", remaining_timeout(deadline))
        return pid

    state["new_pid"] = retry(probe)
    save_state(state)
    passed("local")


def verify_public():
    state = begin("public")
    base = public_url(state.get("public_url", ""))

    def probe(deadline):
        check_health(base + "/healthz", remaining_timeout(deadline))
        status, content_type, _ = request(base + "/", remaining_timeout(deadline))
        if status != 200 or "text/html" not in content_type.lower():
            raise DeploymentError("公网页面入口未返回 HTML 成功响应")

    retry(probe)
    passed("public")


def main():
    parser = argparse.ArgumentParser(description="验收本机和公网部署状态")
    parser.add_argument("stage", choices=["local", "public"])
    args = parser.parse_args()
    try:
        verify_local() if args.stage == "local" else verify_public()
    except DeploymentError as error:
        failed(args.stage, str(error))
        parser.exit(1, f"{error}\n")
    except OSError:
        reason = "无法读取部署产物或执行健康检查"
        failed(args.stage, reason)
        parser.exit(1, reason + "\n")


if __name__ == "__main__":
    main()
