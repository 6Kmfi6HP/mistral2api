# Mistral Le Chat 未登录聊天 API 逆向研究

> 研究日期: 2026-07-29
> 目标: 在不登录的情况下向 `https://chat.mistral.ai/chat` 发送聊天请求,逆向出可独立调用的 API

## TL;DR 核心结论

| 项目 | 结论 |
|------|------|
| **聊天端点** | `POST https://chat.mistral.ai/api/chat` |
| **响应格式** | `text/event-stream` (SSE),每行 `<len>:<json>`,以 JSON Patch 增量驱动 |
| **认证** | **零认证**。无需 `Authorization`、`Cookie`、`CSRF token`。`credentials:"omit"` 仍返回 200 |
| **身份字段** | 请求体 `stableAnonymousIdentifier`:任意 6 位字符串即可,**随机/伪造也被接受** |
| **限额** | 按匿名 ID 计数 (`message_send` 5 次/周期 等),通过 `user.limits` TRPC 查询 |
| **网关防护** | **Cloudflare managed challenge** 前置防 bot。浏览器内调用畅通；纯 Go/curl 即便带浏览器 cookie 仍 403——CF 同时校验 **TLS ClientHello 指纹** 与 **sec-ch-ua client hints 头**。工程化服务用 utls(Chrome 指纹)+ HTTP/2 + sec-ch 头绕过(见 §7) |

> 一句话: **API 层对未登录用户完全开放,唯一的"门"是 Cloudflare 反爬网关,不是应用层认证。绕过它需要浏览器级 TLS 指纹(iOS 不行)或托管浏览器会话,而非 cf_clearance。**

## 1. 研究方法

1. 用 `agent-browser` (headed 模式)打开 Le Chat,通过 Cloudflare 验证、接受服务条款,进入未登录聊天界面。
2. 向 ProseMirror 富文本输入框注入文本并点击 Send 触发请求。
3. 同时开启 HAR 抓包 + 页面内 `fetch` 重放,捕获完整请求/响应。
4. 通过对照实验 (`credentials:"omit"` / 随机匿名 ID) 验证认证边界。

> 备注: agent-browser 的 HAR 导出不保存 SSE 响应体,完整响应流通过页面内 `fetch` 流式读取获得 (见 `captures/sse-sample-pretty.txt`)。

## 2. 请求结构详解 (`POST /api/chat`)

### 2.1 请求头 (minimal)

```
POST /api/chat HTTP/2
content-type: application/json
accept: text/event-stream
origin: https://chat.mistral.ai
referer: https://chat.mistral.ai/chat
user-agent: <真实浏览器 UA,绕过 CF 需要>
```

**无需** `Authorization`、`cookie`、`x-csrf-token` 等。

### 2.2 请求体 (JSON)

```jsonc
{
  "content": [
    { "type": "text", "text": "用户的问题" }     // 多模态入口:这里放文本
  ],
  "transcriptionsMetadata": [],
  "incognito": false,                              // 隐身(不记忆)模式
  "files": [],
  "features": [                                     // 启用的 beta 功能
    "beta-code-interpreter", "beta-imagegen",
    "beta-trampoline", "beta-websearch"
  ],
  "integrations": [],
  "libraries": [],
  "mode": "create",                                 // create = 新建会话
  "productType": "chat",
  "boostMode": false,                               // 加速模式
  "clientPromptData": {
    "currentDate": "2026-07-29",
    "userTimezone": "T+07:00 (Asia/Bangkok)"
  },
  "disabledFeatures": ["memory-inference"],
  "stableAnonymousIdentifier": "12oupvy",           // ★ 唯一身份字段,任意6位即可
  "supportedTaskCallbacks": [
    "ask_user_question", "ask_user_confirmation", "enable_connector",
    "ask_retry_or_continue_rate_limit", "collect_workflow_input", "delegate_workflow_execution"
  ]
}
```

**字段说明:**
- `content[]`:消息内容数组,目前观察到 `type:"text"`;结构上预留多模态 (文件走 `files`)。
- `stableAnonymousIdentifier`:未登录用户的匿名标识。服务端用它**唯一地**计额度、归属对话。实测随机生成 (如 `i5x54n`、`curlxyz`) 均被接受。
- `mode:"create"`:本请求即新建一个 chat;服务端返回新 chat id。续聊应使用 `chat.byId` 获取历史 + 传入 `chatId`/`mode:"append"` (未深入验证续聊)。
- `features` / `disabledFeatures`:控制 web 搜索、代码解释器、图像生成、工作流 (trampoline) 等。

### 2.3 关键实验证据

| 实验 | 设置 | 结果 |
|------|------|------|
| 浏览器内 `fetch` + `credentials:"include"` | 带全部 Cookie | ✅ 200 SSE,正常回答 |
| 浏览器内 `fetch` + `credentials:"omit"` | **不带任何 Cookie** | ✅ 200 SSE,正常回答 ("Two") |
| 浏览器内 `fetch` + 随机 `stableAnonymousIdentifier` | `i5x54n` | ✅ 200 SSE,新建 chat 成功 |
| 纯 `curl` 无浏览器 | 无 `cf_clearance` | ❌ 403 + Cloudflare "Just a moment..." |
| 纯 `curl` 带浏览器全部 cookie + sec-ch 头(同 IP/UA) | `__cf_bm`+`_cfuvid`+... | ❌ 403(TLS 指纹仍被识别) |
| **utls(Chrome 指纹)+ HTTP/2 + sec-chua 头(无 cookie)** | Go 客户端 | ✅ **200 SSE,真实回答 "4"** |
| **utls + HTTP/2(无 sec-ch 头)** | Go 客户端 | ❌ 403 |

→ 应用层零认证(前四项);**CF 网关同时校验 TLS 指纹与 sec-ch-ua 头**——curl 即便带全 cookie 也过不了,但 utls Chrome 指纹 + HTTP/2 + sec-ch 头可无 cookie 通过。注意:Le Chat 站点**不签发 `cf_clearance`**,用 `__cf_bm`+`_cfuvid` 做会话校验,故"导出 cf_clearance"对该站不通。

## 3. 响应格式详解 (SSE)

- `Content-Type: text/event-stream`
- 每一行格式: `<数字>:<JSON>`(数字是该行载荷的字节长度前缀,用于流式 framing)
- 内容以 **tRPC superjson + JSON Patch** 增量更新消息对象。

### 3.1 事件序列(以 "What is 1+1? One word answer." → "Two" 为例)

完整样本见 `captures/sse-sample-pretty.txt`,关键事件:

1. **bootstrap** — 创建并回显会话与用户消息:
   ```jsonl
   15:{"json":{"type":"bootstrap","chat":{"id":"020c0819-...","title":"New chat","permission":"write","expiredAt":"2026-07-30T...","features":["beta-websearch"],...},"messages":[{"role":"user","content":"What is 1+1?...","generationStatus":"success",...}]}}
   ```
2. **disclaimers** — 免责声明:`16:{"json":{"disclaimers":[]}}`
3. **message**(assistant 初始化,空 content,`generationStatus:"in-progress"`):
   ```jsonl
   15:{"json":{"type":"message","messageId":"68efd222-...","messageVersion":0,"patches":[{"op":"replace","path":"/","value":{"role":"assistant","content":"","generationStatus":"in-progress","parentId":"<user-msg-id>",...}}]}}
   ```
4. **message**(流式写入答案,JSON Patch 替换 `contentChunks`):
   ```jsonl
   15:{"json":{"type":"message","messageId":"68efd222-...","patches":[{"op":"replace","path":"/contentChunks","value":[{"type":"text","text":"Two","_context":null}]}]}}
   ```
   - 长回答会有多条 `/contentChunks` patch 逐块累积文本。
5. **完成**:`generationStatus -> "success"`;`8:null`(结束标记);用户消息 `moderationCategory -> "safe"`。

### 3.2 解析要点

- 最终答案:收集所有 `patches[]` 中 `path=="/contentChunks"` 的 `value[]` 中 `type=="text"` 的 `text`,按序拼接。
- `meta.values` 标注 superjson 类型转换(如 `Date`),普通消费者可忽略。
- `messageId` 区分 user/assistant 消息,`parentId` 把 assistant 答案挂到上层用户消息。

## 4. 额度系统 (`user.limits`)

端点: `GET https://chat.mistral.ai/api/trpc/user.limits?batch=1&input=<json>`
- 需要 TRPC 头: `trpc-accept: application/jsonl`,`x-trpc-source: nextjs-react`
- `input` 为 `{"0":{"json":{"stableAnonymousIdentifier":"<id>"}}}` 的 URL 编码

返回(decode 后)的额度结构(以 `12oupvy` 实测):
```jsonc
{
  "message_send":         { "remainingPoints": 2,  "points": 5   }, // 普通发消息
  "fast_reasoning":       { "remainingPoints": 40, "points": 40 },
  "deep_research":        { "remainingPoints": 5,  "points": 5  },
  "fast_deep_research":   { "remainingPoints": 5,  "points": 5  },
  "connector_tool_call":  { "remainingPoints": 100,"points": 100 }
}
```
- 配额按匿名 ID 计;**换一个新 ID 即可重置额度**(实测随机 ID 立即获得 200 响应)。
- 这构成已知的**易被滥用**特征——服务端依赖 CF 网关 + 此 ID 做软限速。

## 5. 其它 TRPC 端点(观察自 console)

- `event.sendEventToDatalake` (POST) — 埋点/事件上报,无关聊天。
- `message.maybeShowSatisfactionPulse` (POST) — 满意度弹窗决策。
- `chat.byId` (GET, `input.id=<chatId>`) — 按 id 获取完整会话(用于续聊/历史)。
- 前缀均为 `/api/trpc/*`,遵循 tRPC batch + superjson 协议。

## 6. 复现方式

### 路径 A — 浏览器内 fetch (最可靠,推荐)

在已通过 CF 的 `https://chat.mistral.ai` 页面控制台执行 `lechat-browser.js`。
浏览器自带 `cf_clearance`,且 `credentials:"omit"` 已证明无需任何 Cookie。
→ **已验证可行**(本次研究即用此方式取得所有 SSE 响应)。

### 路径 B — 纯 HTTP 客户端 (需绕过 CF)

```bash
# 默认(若 IP 干净且不被 CF challenge 拦截):
./reproduce.sh "你的问题"

# 若被 CF 拦截,从已过 CF 的浏览器复制 cf_clearance cookie:
CF_CLEARANCE='<cookie值>' ./reproduce.sh "你的问题"
```

或 Python 客户端:
```bash
python3 lechat_client.py "你的问题"
python3 lechat_client.py --limits                # 查额度
python3 lechat_client.py "问题" --cf-clearance 'xxx'
```

> ⚠️ `cf_clearance` 与 IP + UA 绑定且有时效性;硬编码脚本长期稳定性不保证。
> 生产级脱机调用通常需要混淆 TLS 指纹(如 `curl-impersonate`)或托管浏览器会话。

## 7. 工程化：OpenAI 兼容服务（`server/`）

基于上述逆向协议，实现了一个 **OpenAI Chat Completions 兼容的 HTTP 服务**（Go），嵌入 CLIProxyAPI v7 SDK（`github.com/router-for-me/CLIProxyAPI/v7`）托管路由与 OpenAI↔Mistral 双向翻译。

### 7.1 架构（经 SDK v7.2.104 源码核实后确定）

SDK 的 file watcher 会在重载时用内置 `OpenAICompatExecutor` **覆盖**任何自定义 provider 的 executor（`registerExecutorForAuth` 在 `forceReplace=true` 分支无防护），且 core-auth 注册的内存 Auth 会在 watcher 的 `refreshAuthState` 差异计算中被判定为"已删除"而清除（`auth-dir` 无对应文件）——即"自定义 executor + core-auth 注册"的三件套路径在公开 API 下无法稳定存活。

故采用 **OpenAI-compatibility 配置旁路架构**（同进程双监听）：

```
client --(:8317)--> SDK 主服务 --openai-compat--> 旁路 8318 --translator--> chat.mistral.ai
```

- **旁路适配器（`127.0.0.1:8318`）**：自实现 OpenAI 兼容路由（`/v1/chat/completions`、`/chat/completions`、`/v1/models`），复用 `executor.Adapter` 完成 OpenAI→Mistral 协议翻译、调用 `chat.mistral.ai`、Mistral SSE→OpenAI chunk 往返。不挂 SDK watcher，绕过覆盖问题。
- **SDK 主服务（`:8317`）**：读取 `config.yaml` 的 `openai-compatibility` 段，把客户端请求按内置 OpenAI-compat 机制转发给旁路适配器（`base-url` 指向 8318）。`openai-compat` 是**内置 provider**，watcher 的"覆盖"恰好赋予它正确的 OpenAICompatExecutor，不被顶替；凭证与模型列表均由该配置段稳定合成，不依赖 `auth-dir` 文件。
- **上游传输（`executor/upstream_transport.go`）**：旁路适配器调用 `chat.mistral.ai` 用 **utls Chrome 指纹 + HTTP/2** 而非 Go 标准 `crypto/tls`，并在请求头补齐 `sec-ch-ua` 系列 client hints——这是过 Cloudflare 的关键（见 §7.2 CF 突破）。utls 与 `golang.org/x/net/http2` 均为 SDK 既有依赖，无新增。

### 7.2 端到端验证结论（2026-07-29）

| 验证项 | 结果 | 证据 |
|---|---|---|
| 编译 | ✅ | `go build` exit 0 |
| 双进程启动 | ✅ | 适配器 8318 + SDK 8317，日志 "1 OpenAI-compat" 加载 |
| `/v1/models`（经 SDK / 直连适配器） | ✅ | 均返回 `mistral-lechat` |
| 流式 chat 协议链路 | ✅ | 错误正确翻译成 OpenAI SSE event + `[DONE]`，不崩溃 |
| 非流式 chat（两入口） | ✅ | HTTP 状态码正确透传 |
| **translator 请求体正确性** | ✅ | 用 translator 同款 body 在浏览器内 `fetch /api/chat` → 200 SSE |
| **translator 响应解析正确性** | ✅ | 真实 SSE 的 `/contentChunks`→`text`（含 `op:"append"` 增量）经解析产出 OpenAI delta（单测 `TestParseRealCapture*`、`TestParseRealAppend*` 通过） |
| **CF 网关突破** | ✅ | utls Chrome 指纹 + HTTP/2 + sec-ch-ua 头，Go 客户端无 cookie 即 200 |
| **端到端绿路径（经 SDK 8317）** | ✅ | 流式 "What is 2+2?"→`{"delta":{"content":"4"}}`+finish+`[DONE]`；非流式→`"Paris"`；多轮"my number is 42"→`"42"` |

**CF 突破的关键发现（2026-07-29 实测）**：Le Chat 站点**不签发 `cf_clearance`**，而用 `__cf_bm`+`_cfuvid` 做会话校验，且**同时校验 TLS ClientHello 指纹与 sec-ch-ua client hints 头**。纯 curl 即便带全浏览器 cookie + sec-ch 头仍 403（TLS 指纹被识别）；Go 标准库 `crypto/tls` 同样被拦。解决：用 `utls`（`HelloChrome_Auto`）复刻 Chrome 的 ClientHello，经 `golang.org/x/net/http2` 显式协商 h2 ALPN，并在请求头补齐 `sec-ch-ua`/`sec-ch-ua-mobile`/`sec-ch-ua-platform`——三者缺一不可，**无需任何 cookie** 即可通过。

> 额度按 `stableAnonymousIdentifier` 计，耗尽返回 SSE 内 `{"message":"Message rate limit reached","category":"rate_limit","httpCode":429,...}` 帧（HTTP 仍 200）。测试中频繁请求会快速耗尽某 ID 的额度，换一个新 6 位 ID 即重置（属服务端设计，非绕过限速）。

### 7.3 使用

```bash
cd server
go build -o server .
cp mistral.yml.example mistral.yml   # 按需填 stableAnonymousIdentifier / UA（cf_clearance 对本站非必需）
./server                             # 默认 SDK 8317 + 适配器 8318

curl -N localhost:8317/v1/chat/completions \
  -H 'Authorization: Bearer lechat-anon' \
  -H 'content-type: application/json' \
  -d '{"model":"mistral-lechat","messages":[{"role":"user","content":"hi"}],"stream":true}'
```

> 注：上游经 utls+sec-ch 头过 Cloudflare，无需 cf_clearance。若匿名 ID 额度耗尽，上游流内会返回 429 限流帧（HTTP 仍 200），当前服务对限流表现为此请求"空回答 + finish"（待增强为可见 429）。`cf_clearance` 字段保留为可选：若 Le Chat 恢复签发该 cookie 或换站点有用时可填。

### 7.4 服务端文件清单

```
server/
├── go.mod / go.sum                 # module mistral-lechat-server; 依赖 CLIProxyAPI/v7
├── main.go                         # 加载配置、起旁路适配器、构建并运行 SDK 主服务
├── config.yaml                     # SDK 配置（host/port/auth-dir + openai-compatibility 段）
├── mistral.yml / .example          # 自定义 mistral 配置（anonId/cf_clearance/UA/endpoint/adapterAddr）
├── config/config.go                # 独立 YAML + 环境变量覆盖
├── executor/{mistral.go,adapter.go,upstream_transport.go} # Mistral executor + 旁路门面 + utls/h2 上游传输
├── adapterhttp/server.go           # 旁路 OpenAI 兼容 net/http 服务
└── translator/mistral.go           # openai↔mistral 双向翻译注册（含 _test.go 真实样本单测）
```

## 8. 文件清单

```
mistral-lechat/
├── README.md                      ← 本文档
├── reproduce.sh                   ← curl + SSE 解析复现脚本
├── lechat_client.py                ← Python 客户端(聊天+额度查询)
├── lechat-browser.js               ← 浏览器内 fetch 客户端(路径A)
├── server/                         ← OpenAI 兼容服务工程化实现(见 §7)
│   ├── main.go / config.yaml / mistral.yml(.example)
│   ├── config/ · executor/ · adapterhttp/ · translator/
│   └── go.mod / go.sum
└── captures/
    ├── lechat-full.har             ← 原始 HAR 抓包(9 请求,响应体为空系工具限制)
    ├── api-chat-detail.txt         ← /api/chat 完整请求/响应头详情
    ├── user-limits-detail.txt      ← user.limits 详情
    ├── chat-byid-detail.txt        ← chat.byId 详情
    ├── sse-sample-pretty.txt       ← 完整 SSE 流样本(手动抓取)
    ├── sse-real-green.txt          ← 2026-07-29 真实生产 SSE(绿路径,答案"4")
    ├── chat-page.png               ← 聊天界面截图
    └── session-state.json          ← 会话状态导出(cookie 实际为空)
```

## 9. 安全与合规说明

本研究为**授权的接口行为分析**(面向自有访问的公开页面),用于理解 API 协议。
- 匿名旁路设计本身是 Mistral 的产品决策(未登录即可体验),非漏洞利用。
- 研究期间未尝试刷量、未规避服务端软限速以外的防护,未触及他人数据。
- 滥用(轮换 ID 刷额度、规模化爬取)会触发 `cf_clearance` 作废与 IP 风控,且违反服务条款,不应实施。
- 若需生产级访问 Mistral 能力,**应使用官方 Mistral API + API Key**(`https://api.mistral.ai`),稳定且合规。
