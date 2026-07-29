#!/usr/bin/env bash
# Mistral Le Chat 未登录聊天 API 复现脚本（curl + SSE）
#
# 逆向结论:
#   - 端点:   POST https://chat.mistral.ai/api/chat  (SSE, text/event-stream)
#   - 认证:   无需 Authorization/Cookie/CSRF。唯一"身份"是请求体中的
#             stableAnonymousIdentifier(任意 6 位字符串即可,即使随机/伪造也被接受)。
#   - 限额:   按匿名 ID 计数(message_send 5次/day 等额度,见 user.limits)。
#   - 网关:   Cloudflare 前置 bot 防护。浏览器内 fetch 任意调用均可成功;
#             纯 curl 若被 CF managed challenge 拦截(返回 "Just a moment..."),
#             需带有效的 cf_clearance cookie(从已过 CF 的浏览器导出)。
#
# 用法:
#   ./reproduce.sh "你的问题" [匿名ID]
#   CF_CLEARANCE=xxx ./reproduce.sh "问题"           # 带 cf_clearance 绕过 CF 网关
#
set -euo pipefail

MSG="${1:-Hello, what is 2+2? Reply briefly.}"
ANON_ID="${2:-$(LC_ALL=C tr -dc 'a-z0-9' </dev/urandom | head -c6)}"
UA="Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36"

# 组装 Cookie 头(如果提供了 cf_clearance)
COOKIE_HDR=""
[[ -n "${CF_CLEARANCE:-}" ]] && COOKIE_HDR="-H cookie: cf_clearance=${CF_CLEARANCE};"

# 用 jq 生成 JSON,避免 shell 注入风险
BODY=$(jq -nc \
  --arg msg "$MSG" \
  --arg id "$ANON_ID" \
  --arg date "$(date +%Y-%m-%d)" \
  '{content:[{type:"text",text:$msg}],transcriptionsMetadata:[],incognito:false,files:[],
    features:["beta-code-interpreter","beta-imagegen","beta-trampoline","beta-websearch"],
    integrations:[],libraries:[],mode:"create",productType:"chat",boostMode:false,
    clientPromptData:{currentDate:$date,userTimezone:"T+07:00 (Asia/Bangkok)"},
    disabledFeatures:["memory-inference"],stableAnonymousIdentifier:$id,
    supportedTaskCallbacks:["ask_user_question","ask_user_confirmation","enable_connector",
      "ask_retry_or_continue_rate_limit","collect_workflow_input","delegate_workflow_execution"]}')

echo "=== 匿名ID: ${ANON_ID} | 消息: ${MSG} ===" >&2
curl -sS -N \
  -X POST "https://chat.mistral.ai/api/chat" \
  -H "content-type: application/json" \
  -H "accept: text/event-stream" \
  -H "origin: https://chat.mistral.ai" \
  -H "referer: https://chat.mistral.ai/chat" \
  -H "user-agent: ${UA}" \
  ${COOKIE_HDR} \
  -d "${BODY}" \
  | python3 -c '
import sys, json
buf=""
for line in sys.stdin:
    line=line.rstrip("\n")
    if not line:
        # 空行=SSE 事件分隔,尝试解析累积的 data 行
        continue
    # 行格式: <len>:<json>  或  <num>:null
    if ":" in line:
        pre, payload = line.split(":",1)
        try:
            obj = json.loads(payload)
        except Exception:
            continue
        j = obj.get("json", obj)
        t = j.get("type") if isinstance(j,dict) else None
        if t == "message":
            for p in j.get("patches",[]):
                if p.get("path") == "/contentChunks":
                    vals = p.get("value", [])
                    for c in vals:
                        if isinstance(c, dict) and c.get("type") == "text":
                            sys.stdout.write(c.get("text",""))
                    sys.stdout.flush()
                elif p.get("path") == "/" :
                    val = p.get("value", {})
                    if val.get("role") == "assistant":
                        # 初始 assistant 消息(空 content)
                        pass
        elif t == "bootstrap":
            pass  # 会话与用户消息回显
'
echo "" >&2
echo "=== done ===" >&2
