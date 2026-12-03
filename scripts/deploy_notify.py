#!/usr/bin/env python3
"""职责：把平台构建部署状态发送为飞书卡片，校验回执并有限重试。
输入：部署状态、Actions 飞书密钥；输出：群卡片或脱敏的 Actions 告警。
边界：不控制部署结果、不读取业务 Webhook 配置、不记录机器人凭据或原始响应。
"""

import argparse
import base64
import hashlib
import hmac
import html
import json
import os
import re
import time
import urllib.error
import urllib.request
from datetime import datetime, timedelta, timezone
from urllib.parse import urlsplit

from deploy_state import STAGES, DeploymentError, append_summary, load_state, public_url


class DeliveryError(Exception):
    def __init__(self, message, retryable=False):
        super().__init__(message)
        self.retryable = retryable


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, request, fp, code, message, headers, new_url):
        return None


def escaped(value, limit=300):
    value = str(value).replace("\r", " ").replace("\n", " ")
    value = value[:limit] + ("…" if len(value) > limit else "")
    return re.sub(r"([\\*_\[\]`])", r"\\\1", html.escape(value, quote=False))


def button(label, url, kind="default"):
    return {
        "tag": "button", "type": kind,
        "text": {"tag": "plain_text", "content": label},
        "behaviors": [{"type": "open_url", "default_url": url}],
    }


def message(state, event, secret="", now=None):
    now = time.time() if now is None else now
    status = state["status"] if event == "finished" else event
    titles = {
        "started": ("开始构建", "blue"), "deploying": ("开始部署", "orange"),
        "success": ("部署成功", "green"), "failure": ("执行失败", "red"),
        "cancelled": ("执行取消", "grey"),
    }
    if status not in titles:
        raise DeliveryError("尚未生成有效部署结果，不能发送最终通知")
    title, color = titles[status]
    lines = [
        f"**分支：** {escaped(state['branch'])}",
        f"**提交：** {escaped(state['sha'][:12])} · {escaped(state['subject'])}",
        f"**构建人：** {escaped(state['actor'])}（GitHub）",
        f"**运行：** #{escaped(state['run_id'])} / attempt {escaped(state['attempt'])}",
    ]
    if state.get("rerun_actor") and state["rerun_actor"] != state["actor"]:
        lines += [f"**重跑人：** {escaped(state['rerun_actor'])}（GitHub）"]
    if event == "started":
        lines += ["**状态：** 流水线已触发，等待代码检出与构建"]
    elif event == "deploying":
        lines += ["**构建：** 成功", f"**构建耗时：** {state.get('build_elapsed', 0)} 秒",
                  "**当前阶段：** 替换程序并重启服务"]
    else:
        result_labels = {"success": "成功", "failure": "失败", "skipped": "未执行", "cancelled": "取消"}
        for stage, label in STAGES.items():
            result = state["checks"].get(stage, "skipped")
            lines += [f"**{label}：** {result_labels.get(result, '未完成')}"]
        if status != "success":
            lines += [f"**最后阶段：** {STAGES.get(state['phase'], '准备')}",
                      f"**原因：** {escaped(state['reason'])}"]
        publication = "已替换" if state["published"] else "尚未替换"
        if state["published"] and status == "failure":
            publication += "，验收未通过"
        lines += [f"**运行文件：** {publication}", f"**执行耗时：** {state['elapsed']} 秒"]
        completed = datetime.fromtimestamp(state["finished_at"], timezone(timedelta(hours=8)))
        lines += [f"**完成时间：** {completed:%Y-%m-%d %H:%M:%S}（北京时间）"]
    elements = [{"tag": "markdown", "content": "\n".join(lines)}]
    if state["run_url"]:
        elements.append(button("查看流水线", state["run_url"], "primary"))
    if status == "success":
        try:
            elements.append(button("打开平台", public_url(state["public_url"])))
        except DeploymentError:
            pass
    payload = {
        "msg_type": "interactive",
        "card": {
            "schema": "2.0",
            "header": {"title": {"tag": "plain_text", "content": f"Dandelion 构建部署 · {title}"},
                       "template": color},
            "body": {"elements": elements},
        },
    }
    if secret:
        timestamp = str(int(now))
        payload["timestamp"] = timestamp
        payload["sign"] = base64.b64encode(
            hmac.new(f"{timestamp}\n{secret}".encode(), digestmod=hashlib.sha256).digest(),
        ).decode()
    return payload


def validate_webhook(value):
    try:
        parsed = urlsplit(value)
        if (parsed.scheme != "https" or parsed.hostname != "open.feishu.cn"
                or parsed.port not in (None, 443) or parsed.username is not None
                or parsed.password is not None or parsed.query or parsed.fragment
                or not re.fullmatch(r"/open-apis/bot/v2/hook/[A-Za-z0-9-]+", parsed.path)):
            raise ValueError
    except ValueError:
        raise DeliveryError("FEISHU_WEBHOOK_URL 缺失或不是有效的飞书自定义机器人 HTTPS 地址") from None


def post_once(opener, url, payload):
    body = json.dumps(payload, ensure_ascii=False).encode()
    if len(body) > 20 * 1024:
        raise DeliveryError("构建通知卡片超过 20 KB")
    request = urllib.request.Request(url, data=body, headers={
        "Content-Type": "application/json", "User-Agent": "Dandelion-Deploy/1",
    })
    try:
        with opener.open(request, timeout=10) as response:
            if not 200 <= response.status < 300:
                raise DeliveryError(f"飞书返回 HTTP {response.status}", response.status == 429 or response.status >= 500)
            receipt = response.read(4097)
    except urllib.error.HTTPError as error:
        raise DeliveryError(f"飞书返回 HTTP {error.code}", error.code == 429 or error.code >= 500) from None
    except (OSError, urllib.error.URLError):
        raise DeliveryError("飞书请求连接失败或超时", retryable=True) from None
    try:
        result = json.loads(receipt)
    except (ValueError, UnicodeError):
        raise DeliveryError("飞书返回了无效回执") from None
    if len(receipt) > 4096 or not isinstance(result, dict) or type(result.get("code")) is not int:
        raise DeliveryError("飞书返回了无效回执")
    code = result["code"]
    if code != 0:
        hints = {19021: "检查签名密钥与服务器时间", 19022: "检查机器人 IP 白名单",
                 19024: "检查机器人关键词，卡片标题包含 Dandelion", 11232: "机器人限流",
                 9499: "检查飞书卡片格式"}
        raise DeliveryError(f"飞书拒绝消息（code={code}）：{hints.get(code, '检查机器人配置')}", code == 11232)


def deliver(state, event, url, secret="", opener=None, sleep=time.sleep):
    validate_webhook(url)
    opener = opener or urllib.request.build_opener(NoRedirect())
    for attempt in range(3):
        try:
            post_once(opener, url, message(state, event, secret))
            return
        except DeliveryError as error:
            if not error.retryable or attempt == 2:
                raise
            sleep((2, 5)[attempt])


def main():
    parser = argparse.ArgumentParser(description="发送平台构建部署飞书卡片")
    parser.add_argument("event", choices=["started", "deploying", "finished"])
    args = parser.parse_args()
    try:
        deliver(load_state(), args.event, os.environ.get("FEISHU_WEBHOOK_URL", ""),
                os.environ.get("FEISHU_SIGN_SECRET", ""))
    except DeliveryError as error:
        print(f"::warning::飞书通知失败：{error}")
        append_summary(f"\n飞书 `{args.event}` 通知：失败；{error}\n")
        return 1
    except (OSError, ValueError, KeyError):
        print("::warning::飞书通知失败：无法读取有效的部署状态")
        append_summary(f"\n飞书 `{args.event}` 通知：失败；部署状态不可读\n")
        return 1
    print(f"飞书 {args.event} 通知已投递")
    append_summary(f"\n飞书 `{args.event}` 通知：成功\n")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
