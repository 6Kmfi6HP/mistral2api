#!/usr/bin/env python3
"""
Mistral Le Chat 未登录聊天 API 客户端 (逆向实现)

==== 逆向结论 ====
端点:     POST https://chat.mistral.ai/api/chat
响应:     text/event-stream,每行格式 "<len>:<json>",JSON Patch 增量驱动
认证:     零认证。无需 Authorization / Cookie / CSRF token。
          唯一身份字段: 请求体 stableAnonymousIdentifier (任意 6 位串即可,
          随机生成也被接受)。限额按此 ID 计数。
网关:     Cloudflare 前置防 bot。纯 HTTP 客户端可能拿到 "Just a moment..."
          挑战页。解决办法:
            (1) 带有效的 cf_clearance cookie (自已过 CF 的浏览器复制)
            (2) 用浏览器执行 fetch (见 lechat-browser.js / agent-browser 会话)

用法:
    python3 lechat_client.py "你的问题"
    python3 lechat_client.py "问题" --anon-id customid
    python3 lechat_client.py --limits            # 查询额度
    python3 lechat_client.py "问题" --cf-clearance 'xxxxxxxx'   # 带 CF cookie
"""

import argparse
import json
import random
import string
import sys
import urllib.request

API_CHAT = "https://chat.mistral.ai/api/chat"
API_LIMITS = "https://chat.mistral.ai/api/trpc/user.limits"
UA = ("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 "
      "(KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36")
FEATURES = ["beta-code-interpreter", "beta-imagegen", "beta-trampoline", "beta-websearch"]
CALLBACKS = ["ask_user_question", "ask_user_confirmation", "enable_connector",
             "ask_retry_or_continue_rate_limit", "collect_workflow_input",
             "delegate_workflow_execution"]


def gen_anon_id() -> str:
    return "".join(random.choices(string.ascii_lowercase + string.digits, k=6))


def build_body(message: str, anon_id: str) -> dict:
    return {
        "content": [{"type": "text", "text": message}],
        "transcriptionsMetadata": [], "incognito": False, "files": [],
        "features": FEATURES, "integrations": [], "libraries": [],
        "mode": "create", "productType": "chat", "boostMode": False,
        "clientPromptData": {"currentDate": "2026-07-29",
                             "userTimezone": "T+07:00 (Asia/Bangkok)"},
        "disabledFeatures": ["memory-inference"],
        "stableAnonymousIdentifier": anon_id,
        "supportedTaskCallbacks": CALLBACKS,
    }


def headers(cf_clearance: str = "") -> dict:
    h = {
        "content-type": "application/json",
        "accept": "text/event-stream",
        "origin": "https://chat.mistral.ai",
        "referer": "https://chat.mistral.ai/chat",
        "user-agent": UA,
    }
    if cf_clearance:
        h["cookie"] = f"cf_clearance={cf_clearance}"
    return h


def parse_sse_line(buf: str):
    """解析 '<len>:<json>' 行,返回 (type, json_obj) 或 None"""
    if ":" not in buf:
        return None
    _pre, payload = buf.split(":", 1)
    try:
        return json.loads(payload)
    except json.JSONDecodeError:
        return None


def stream_chat(message: str, anon_id: str, cf_clearance: str = "") -> str:
    """发送聊天并流式打印增量文本,返回完整回答"""
    data = json.dumps(build_body(message, anon_id)).encode()
    req = urllib.request.Request(API_CHAT, data=data, headers=headers(cf_clearance), method="POST")
    collected = ""
    print(f"[发送] 匿名ID={anon_id} 消息={message!r}\n[回答] ", end="", flush=True)
    with urllib.request.urlopen(req, timeout=60) as resp:
        if not resp.headers.get_content_type().startswith("text/event-stream"):
            # 可能被 CF 拦截
            body = resp.read(2000).decode("utf-8", "replace")
            print(f"\n[!] 非预期响应类型 {resp.headers.get_content_type()}: {body[:200]}",
                  file=sys.stderr)
            return ""
        for raw in resp:
            line = raw.decode("utf-8", "replace").rstrip("\n")
            if not line.strip():
                continue
            obj = parse_sse_line(line)
            if not obj:
                continue
            j = obj.get("json", obj)
            if not isinstance(j, dict):
                continue
            t = j.get("type")
            if t == "message":
                for p in j.get("patches", []):
                    if p.get("path") == "/contentChunks":
                        for c in p.get("value", []):
                            if isinstance(c, dict) and c.get("type") == "text":
                                txt = c.get("text", "")
                                collected += txt
                                print(txt, end="", flush=True)
                    elif p.get("path") == "/generationStatus" and p.get("value") == "success":
                        pass
    print()
    return collected


def check_limits(anon_id: str, cf_clearance: str = "") -> dict:
    """查询匿名用户额度 (message_send/fast_reasoning/deep_research 等)"""
    inp = json.dumps({"0": {"json": {"stableAnonymousIdentifier": anon_id}}})
    h = {"trpc-accept": "application/jsonl", "x-trpc-source": "nextjs-react", "user-agent": UA}
    if cf_clearance:
        h["cookie"] = f"cf_clearance={cf_clearance}"
    url = f"{API_LIMITS}?batch=1&input={urllib.parse.quote(inp)}"
    req = urllib.request.Request(url, headers=h, method="GET")
    with urllib.request.urlopen(req, timeout=30) as resp:
        raw = resp.read().decode("utf-8", "replace")
    # 返回是 superjson 分块文本,直接 grep message_send 段
    limit = {}
    try:
        obj = json.loads(raw[raw.index('{"json":[2,0'):].split("\n")[0])
        arr = obj["json"][-1][-1][-1]  # 嵌套数组定位到额度对象
        limit = arr
    except Exception:
        limit = {"_raw": raw[:400]}
    return limit


def main():
    ap = argparse.ArgumentParser(description="Mistral Le Chat 未登录 API 客户端")
    ap.add_argument("message", nargs="?", help="要发送的消息")
    ap.add_argument("--anon-id", default=gen_anon_id(), help="匿名标识符(默认随机6位)")
    ap.add_argument("--cf-clearance", default="", help="Cloudflare cf_clearance cookie(可选)")
    ap.add_argument("--limits", action="store_true", help="只查询匿名额度")
    args = ap.parse_args()

    if args.limits:
        print(json.dumps(check_limits(args.anon_id, args.cf_clearance), indent=2, ensure_ascii=False))
        return
    if not args.message:
        ap.error("message is required (or use --limits)")

    stream_chat(args.message, args.anon_id, args.cf_clearance)


if __name__ == "__main__":
    import urllib.parse  # noqa
    main()
