/**
 * Mistral Le Chat 未登录聊天 — 浏览器内 fetch 客户端 (路径A,最可靠)
 *
 * 在已通过 Cloudflare 挑战的 https://chat.mistral.ai 页面控制台粘贴执行,
 * 或通过 agent-browser eval 注入。浏览器自带 cf_clearance,且此 fetch 用
 * credentials:"omit" 证明根本不需要任何 Cookie/Authorization。
 *
 * 逆向要点:
 *   - POST https://chat.mistral.ai/api/chat,payload content[].text = 问题
 *   - stableAnonymousIdentifier 任意 6 位即可(不需要真实身份)
 *   - 响应 SSE:每行 "<len>:<json>",type==message 的 patches 用 JSON Patch 增量更新
 *   - 最终答案在 path==/contentChunks 的 value[].text 里
 */
(async function leChat(promptText, anonId) {
  anonId = anonId || (Math.random().toString(36).slice(2, 8));
  const body = {
    content: [{ type: "text", text: promptText }],
    transcriptionsMetadata: [], incognito: false, files: [],
    features: ["beta-code-interpreter", "beta-imagegen", "beta-trampoline", "beta-websearch"],
    integrations: [], libraries: [], mode: "create", productType: "chat", boostMode: false,
    clientPromptData: { currentDate: "2026-07-29", userTimezone: "T+07:00 (Asia/Bangkok)" },
    disabledFeatures: ["memory-inference"],
    stableAnonymousIdentifier: anonId,
    supportedTaskCallbacks: ["ask_user_question", "ask_user_confirmation", "enable_connector",
      "ask_retry_or_continue_rate_limit", "collect_workflow_input", "delegate_workflow_execution"]
  };
  const res = await fetch("https://chat.mistral.ai/api/chat", {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(body),
    credentials: "omit"  // 关键:明示不带 Cookie,证明 API 无需认证
  });
  console.log("status:", res.status, "ct:", res.headers.get("content-type"), "anon:", anonId);
  const reader = res.body.getReader();
  const dec = new TextDecoder();
  let answer = "";
  while (true) {
    const { done, value } = await reader.read();
    if (done) break;
    const chunk = dec.decode(value, { stream: true });
    for (const line of chunk.split("\n")) {
      if (line.indexOf(":") < 0) continue;
      const payload = line.slice(line.indexOf(":") + 1);
      try {
        const obj = JSON.parse(payload);
        const j = obj.json || obj;
        if (j.type === "message") for (const p of (j.patches || [])) {
          if (p.path === "/contentChunks") for (const c of (p.value || [])) {
            if (c.type === "text") { answer += c.text; console.log(c.text, { end: "" }); }
          }
        }
      } catch (e) { /* 忽略非 JSON 行 */ }
    }
  }
  console.log("\n=== 完整回答 ===\n" + answer);
  return answer;
})("Hello, what is 2+2? Reply briefly.", "lechatdemo");
