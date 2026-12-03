#!/usr/bin/env python3
"""职责：保存单次部署的阶段、提交与验收结果，并生成 Actions 运行摘要。
输入：流水线环境变量与临时状态文件；输出：JSON 状态和受限的 Markdown 摘要。
边界：不构建、不重启服务、不发送通知；状态文件不保存凭据或原始日志。
"""

import argparse
import html
import json
import os
import subprocess
import time
from pathlib import Path
from urllib.parse import urlsplit


STAGES = {
    "prepare": "准备依赖与配置",
    "build": "构建",
    "publish": "发布与重启",
    "local": "本机健康检查",
    "public": "公网检查",
}
FAILURES = {
    "prepare": "依赖安装或部署配置检查失败，详情见流水线日志",
    "build": "前端类型检查、前端构建或 Go 编译失败，详情见流水线日志",
    "publish": "运行文件发布或服务重启失败，详情见流水线日志",
    "local": "新进程或本机健康检查未通过",
    "public": "公网健康接口或页面入口检查未通过",
}


class DeploymentError(Exception):
    """只承载可安全展示在群消息中的错误说明。"""


def state_path():
    return Path(os.environ.get("DEPLOY_STATE_FILE") or "bin/deploy-state.json")


def load_state():
    with state_path().open(encoding="utf-8") as source:
        return json.load(source)


def save_state(state):
    target = state_path()
    target.parent.mkdir(parents=True, exist_ok=True)
    temporary = target.with_suffix(".tmp")
    temporary.write_text(json.dumps(state, ensure_ascii=False), encoding="utf-8")
    temporary.replace(target)


def public_url(value):
    """公网检查仅接受无凭据、无查询参数的 HTTP(S) 站点根地址。"""
    try:
        parsed = urlsplit(value)
        if (parsed.scheme not in ("http", "https") or not parsed.hostname
                or parsed.username is not None or parsed.password is not None
                or parsed.path not in ("", "/") or parsed.query or parsed.fragment):
            raise ValueError
        _ = parsed.port
    except ValueError:
        raise DeploymentError("PUBLIC_BASE_URL 必须是无凭据的 HTTP(S) 站点根地址") from None
    return value.rstrip("/")


def initialize(from_event=False):
    if from_event:
        # 首条通知在代码检出前执行，只读取 GitHub 本次事件，不依赖已有工作目录。
        with open(os.environ["GITHUB_EVENT_PATH"], encoding="utf-8") as source:
            event = json.load(source)
        actual_sha = os.environ["GITHUB_SHA"]
        subject = ((event.get("head_commit") or {}).get("message") or "手动触发构建").splitlines()[0][:300]
    else:
        actual_sha = subprocess.check_output(
            ["git", "rev-parse", "HEAD"], text=True, stderr=subprocess.DEVNULL,
        ).strip()
        subject = subprocess.check_output(
            ["git", "log", "-1", "--format=%s"], text=True, stderr=subprocess.DEVNULL,
        ).strip()[:300]
    started = float(os.environ.get("DEPLOY_STARTED_AT") or time.time())
    server = os.environ.get("GITHUB_SERVER_URL", "https://github.com")
    repository = os.environ.get("GITHUB_REPOSITORY", "")
    run_id = os.environ.get("GITHUB_RUN_ID", "local")
    save_state({
        "started_at": started, "sha": actual_sha,
        "target_sha": os.environ.get("GITHUB_SHA", actual_sha),
        "subject": subject, "branch": os.environ.get("GITHUB_REF_NAME", "main"),
        "actor": os.environ.get("GITHUB_ACTOR", "local"),
        "rerun_actor": os.environ.get("GITHUB_TRIGGERING_ACTOR", ""),
        "run_id": run_id, "attempt": os.environ.get("GITHUB_RUN_ATTEMPT", "1"),
        "run_url": f"{server}/{repository}/actions/runs/{run_id}" if repository else "",
        "public_url": os.environ.get("PUBLIC_BASE_URL", ""),
        "phase": "prepare", "checks": {}, "published": False,
        "status": "running", "reason": "",
    })


def begin(stage):
    state = load_state()
    state["phase"] = stage
    if stage == "build":
        state["build_started_at"] = time.time()
    save_state(state)
    return state


def passed(stage):
    state = load_state()
    state["checks"][stage] = "success"
    if stage == "build":
        state["build_elapsed"] = int(time.time() - state.get("build_started_at", state["started_at"]))
    save_state(state)


def failed(stage, reason):
    state = load_state()
    state.update(phase=stage, reason=reason)
    state["checks"][stage] = "failure"
    save_state(state)


def append_summary(message):
    destination = os.environ.get("GITHUB_STEP_SUMMARY")
    if destination:
        with open(destination, "a", encoding="utf-8") as output:
            output.write(message + "\n")


def finish():
    state = load_state()
    # 使用真实步骤 outcome，通知步骤的 continue-on-error 不参与部署判定。
    results = {
        stage: os.environ.get(f"DEPLOY_{stage.upper()}_RESULT", state["checks"].get(stage, "skipped"))
        for stage in STAGES
    }
    state["checks"].update(results)
    if os.environ.get("DEPLOY_JOB_STATUS") == "cancelled":
        state.update(status="cancelled", reason="执行已取消，线上版本请结合运行日志确认")
    else:
        first_failure = next((stage for stage, result in results.items() if result != "success"), None)
        state["status"] = "failure" if first_failure else "success"
        if first_failure:
            if state["phase"] != first_failure or not state["reason"]:
                state["reason"] = FAILURES[first_failure]
            state["phase"] = first_failure
    state["finished_at"] = time.time()
    state["elapsed"] = int(state["finished_at"] - state["started_at"])
    save_state(state)
    labels = {"success": "成功", "failure": "失败", "cancelled": "取消"}
    lines = ["## Dandelion 部署结果", "", f"结果：{labels[state['status']]}",
             f"提交：`{html.escape(state['sha'])}`",
             f"构建人：{html.escape(state['actor'])}",
             f"运行：#{state['run_id']} / attempt {state['attempt']}",
             f"执行耗时：{state['elapsed']} 秒", "", "| 阶段 | 结果 |", "| --- | --- |"]
    if state.get("rerun_actor") and state["rerun_actor"] != state["actor"]:
        lines.insert(5, f"重跑人：{html.escape(state['rerun_actor'])}")
    lines += [f"| {STAGES[stage]} | {result} |" for stage, result in results.items()]
    lines += ["", "运行文件：" + ("已替换" if state["published"] else "尚未替换")]
    if state["reason"]:
        lines += ["", html.escape(state["reason"])]
    append_summary("\n".join(lines) + "\n")


def main():
    parser = argparse.ArgumentParser(description="记录部署阶段与运行摘要")
    parser.add_argument("action", choices=["init", "init-event", "begin", "passed", "finish"])
    parser.add_argument("stage", nargs="?", choices=list(STAGES))
    args = parser.parse_args()
    if args.action in ("begin", "passed") and not args.stage:
        parser.error("阶段不能为空")
    if args.action in ("init", "init-event"):
        initialize(from_event=args.action == "init-event")
    elif args.action == "finish":
        finish()
    elif args.action == "begin":
        begin(args.stage)
    else:
        passed(args.stage)


if __name__ == "__main__":
    main()
