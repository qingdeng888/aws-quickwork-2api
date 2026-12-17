# QuickWork / Amazon Quick → OpenAI API

把 Amazon Quick（QuickWork）桌面端的聊天能力转换成 **OpenAI 兼容的 HTTP API**。

项目是单一 Go 可执行文件：原生 OAuth 登录、账号存储、token 刷新和反代全部由 Go 完成，不需要 Python，也不用启动官方桌面应用或 outpost 进程。登录后由反代把 `/v1/chat/completions` 请求转换为 QuickWork WebSocket 帧，并把结果转回普通 JSON 或 SSE。

> 非官方项目，与 Amazon / AWS 无关联。请仅在你拥有或获得明确授权的账号上使用，并遵守相关服务条款。

## 功能

- `POST /v1/chat/completions`（OpenAI Chat Completions）、`POST /v1/responses`（OpenAI Responses API）、`POST /v1/messages`（Anthropic Messages API），三者都支持流式（SSE）与非流式响应，共用同一套账号轮询、token 刷新、会话复用与工具桥接
- `POST /v1/messages/count_tokens`（Anthropic 客户端预检用，返回估算值）
- `GET /v1/models`，返回本地模型别名
- 原生 social 登录（AWS IAM Identity Center OIDC）与企业 OIDC 登录，使用 PKCE
- 支持服务器/远程登录：手动粘贴浏览器 callback URL，无需开放本地回调端口
- 服务端配置集中存放在 `config.json`
- 账号存放在 SQLite（`data/quickwork.db`），支持多账号轮询与自动刷新
- 请求按轮询选择账号；到期 token 自动 refresh；失败时切换到下一个账号重试
- 可选本地 API key 保护
- 默认复用上游会话（`session_reuse=true`）；设为 `false` 时每轮结束删除会话，避免污染聊天列表
- 会话复用：同一段对话固定上游 thread 与账号，每轮只送新增消息，避免重送整份 transcript 撞 64 KB 上限；可用 `X-Conversation-Id` / `X-Thread-Id` 显式指定会话
- 客户端 `tools` / `functions` 通过默认为「如实 JSON」的 `need_tool` 文本约定桥接：模型输出 ```` ```json {"status":"need_tool","calls":[{"name":"...","input":{...}}]} ``` ````，代理解析后返回 OpenAI `tool_calls`，实际执行仍在客户端；`tool_convention: "tag"` 可回退旧的 `<tool_call>` 文本约定
- 工具规范按 64 KB 单帧预算分级降级：完整 JSON schema（去注解、单工具超限时只保留必填字段）→ 紧凑类型签名 → 名称+描述 → 仅名称；与 Quick 内置 `web_search` 重名的客户端工具自动改名并在返回时还原
- 解析器兼容 fenced/裸 JSON、内联 `need_tool` 对象、`<tool_call>` / `<client_tool_call>` / `<function_call>`、`tool_calls` / `tool_call` / `function_call` 包装与 `arguments` / `parameters` / `input` / `args` 字段；容错原始换行、非法转义和 Windows 路径；支持同一轮并行多个工具调用；未知工具与非工具 JSON 保留为文本
- 工具参数按声明的 schema 做浅层校验（必填字段与顶层类型），违规项、截断或非法调用会在下一轮作为纠正提示；截断且没有其他输出时返回 `aws_quick_invalid_tool_call` 占位调用，避免 agent 客户端停在空回复
- 复用 thread 时工具规范只在首轮完整发送，之后只补发新增工具和简短提醒，并按 `tool_spec_reanchor_turns` 周期重发完整规范；客户端返回工具结果后模型却只是纯文本回答时会自动提前重锚
- 上游原生 `tool_start` / `tool_arguments` / `tool_progress` / `tool_call` / `tool_complete` / `message_complete.tool_calls` 若命中客户端声明的工具，会被识别为客户端工具调用并发送 `stop_generation` 中止本轮，避免 Quick 报 Unknown tool 后把调用改写成文本；Quick 自带工具过程可作为 `reasoning_content` 透出（`show_quick_tools`）
- `thinking_delta` 转为 `reasoning_content`（流式与非流式）；历史中的 `assistant.tool_calls` / `role: tool` 按当前工具约定重写（JSON 模式转为 `need_tool` 块与 `Local CLI output` 文本，tag 模式转为 `[called tool ...]` 与 `[tool_result ...]`），供上游理解已有上下文
- 多步 `turn_usage` 聚合时 prompt 侧取最后一步（含 `prompt_tokens_details.cached_tokens`）、completion 累加，并透传上游提供的 `cost` / `context_window` / `resolved_model_id`
- 如实 JSON 模式的转录会把历史 `assistant.tool_calls` 重写成 `need_tool` 块、把 `role: tool` 重写成 `Local CLI output for ...`，并从 user 文本中去掉 `<system-reminder>`（其中的 `<task-notification>` 转为可信的后台任务输出，CLAUDE.md / AGENTS.md / `<user_instructions>` 提取进 `custom_prompt`）；Quick 的 `<sources>` 引用块也会被保守清理
- `message_complete.payload.text` 在没有任何 `text_delta` 时作为全文兜底；`web_search_enabled` 只在实际声明客户端工具时置为 `false`，普通聊天不受影响
- 每个账号持久化稳定设备 ID：登录时生成一次，之后作为 `outpostId` 出现在 WS URL、`session_connect`、`user_message` 与附件投递中；URL 还带每次连接随机的 `workingSessionId` 和来自 build stage 的 `channel`，握手会等待 `session_established` / `connected` 应答再发送消息，心跳使用 JSON `ping` 事件
- 支持请求体 `reasoning_effort` / `thinking_effort` 或请求头 `X-Magpie-Effort`（`off` / `low` / `medium` / `high` / `max`）逐轮覆盖 `thinking_effort`
- 默认通过 Quick 的逐轮 `custom_prompt` 通道送达调用方指令与工具说明（同时设置简短的 `system_prompt` 标签），转录与工具结果仍走 user 文本；需要旧行为时可用 `instruction_channel: "user_text"` 把 caller 指令放回 user 文本开头
- 64 KB 单帧预算按实际 JSON 字节计算：用户内容过大时优先走 out-of-band 附件（`upload-attachment` → DLP 扫描 → `files/upload`），WebSocket 只发送短引用与 `attachments` 元数据；附件只包含用户内容，调用方指令仍留在 `custom_prompt`（或旧模式的 user 文本）中，与附件共享同一个 64 KB 帧预算并按需裁剪。附件不可用时才裁剪、保留开头与结尾，避免直接返回 `request_too_large`
- `chat_agent_id` 可指定一个 QuickWork 自定义 agent，以替代默认内置 agent 的提示词与工具策略
- `/admin` 密码保护的管理前端，与 `/v1` 共用端口和进程：账号列表 / 刷新 / 停用 / 删除、账号导出与增量导入、代理池（增删 / 测试 / 启用停用）、**API Key 管理**（新增 / 自动生成 / 删除，立即生效）、网页内完成 OAuth 登录（手动回填或本机回调）、配置编辑、请求日志与 Playground
- 出站代理：http / https / socks5 代理池，支持批量全选 / 测试 / 启用 / 停用 / 删除；账号出站策略有 直连、自动绑定（固定出口 + 故障转移）、自动轮询（每次请求换出口）、指定代理 四种；上游 WebSocket、附件上传、token 刷新都走同一套选择
- 一条 `docker compose up -d` 即可部署：镜像由 GitHub Actions 构建并推送到 GHCR，`.env` 定义端口、管理密码与 API key

## 环境要求

- Go 1.26+（仅构建时需要）
- 一个可正常登录的 Amazon Quick 账号
- 浏览器与 `quickproxy login` 运行在**同一台机器**，且本机回调端口（默认 `18080`）可被浏览器访问

## 快速开始

### 1. 构建

```bash
cd quickwork-openai
go build -o bin/quickproxy.exe ./cmd/quickproxy   # Windows
# go build -o bin/quickproxy ./cmd/quickproxy     # macOS / Linux
```

### 2. 登录上游账号

```bash
./bin/quickproxy login --provider social
```

首次运行会在当前目录创建 `config.json`，并在 `data/quickwork.db` 初始化 SQLite。终端会打印一个 discovery URL，例如：

```
https://quick.aws.com/sn?qwSurface=desktop:<nonce>:18080:1.2.4660
```

在**同一台机器**的浏览器中打开它，完成登录。工具会接收浏览器回调、完成 OAuth / PKCE、交换 token、获取用户信息，并把账号写入 SQLite。完成后终端只打印账号显示信息、`ws_host` 和到期时间，不打印 token。

企业 SSO 登录：

```bash
./bin/quickproxy login --provider enterprise --region us-east-1
```

需要登录多个账号时，重复执行 `login` 即可。相同 email + tenant 的账号会更新，不会重复插入。

#### 服务器 / 远程登录（手动回填 callback URL）

如果 `quickproxy` 跑在服务器上，浏览器访问不到服务器的 `localhost:18080`，使用手动模式：

```bash
./bin/quickproxy login -manual
```

流程：

1. 终端打印 discovery URL，在任意机器用浏览器打开并登录。
2. 浏览器会跳转到 `http://localhost:18080/callback?...`。这个页面可能打不开，属正常现象；从地址栏复制**完整 URL**，粘贴回终端。
3. 终端会打印 authorize URL；继续在浏览器打开并完成登录。
4. 浏览器会跳转到 `http://127.0.0.1:18080/?code=...`；同样复制地址栏的完整 URL，粘贴回终端。
5. 工具完成 token 交换并写入 SQLite。

工具会根据 URL 参数自动判断阶段：`nonce=...` 是 discovery callback，`code=...&state=...` 是授权完成 callback。贴入 authorize URL、discovery URL、重复的 discovery callback 或带 fragment 的 callback 都会被识别并提示下一步，不会重复注册 OAuth client。

整个过程不需要服务器开放回调端口；回调端口只用于生成浏览器地址。也可以把 callback URL 通过 stdin 管道传入，便于脚本化。

### 3. 启动反代

```bash
./bin/quickproxy server
```

服务读取当前目录的 `config.json`。默认监听 `127.0.0.1:8080`。如果 `api_keys` 为空，代理关闭 API key 鉴权，适合纯本机使用。

### 4. 调用

```bash
curl http://127.0.0.1:8080/v1/models \
  -H "Authorization: Bearer local"
```

```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer local" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "smart",
    "stream": true,
    "messages": [{"role": "user", "content": "用三句话解释 QUIC"}]
  }'
```

Python SDK：

```python
from openai import OpenAI

# api_keys 为空时 api_key 可填任意值；配置后填对应 key。
client = OpenAI(base_url="http://127.0.0.1:8080/v1", api_key="local")

for chunk in client.chat.completions.create(
    model="smart",
    messages=[{"role": "user", "content": "hello"}],
    stream=True,
):
    print(chunk.choices[0].delta.content or "", end="")
```

### 5. 其它接口（Responses / Anthropic）

有些 agent 只认 OpenAI Responses API 或 Anthropic Messages API，这两个入口也直接可用，内部会转换成同一条上游链路。

```bash
# OpenAI Responses API
curl http://127.0.0.1:8080/v1/responses \
  -H "Authorization: Bearer local" \
  -H "Content-Type: application/json" \
  -d '{"model":"smart","input":"hello"}'
```

```python
client = OpenAI(base_url="http://127.0.0.1:8080/v1", api_key="local")
resp = client.responses.create(model="smart", input="hello")
print(resp.output_text)
```

```bash
# Anthropic Messages API
curl http://127.0.0.1:8080/v1/messages \
  -H "Authorization: Bearer local" \
  -H "Content-Type: application/json" \
  -H "anthropic-version: 2023-06-01" \
  -d '{"model":"smart","max_tokens":256,"messages":[{"role":"user","content":"hello"}]}'
```

```python
import anthropic

client = anthropic.Anthropic(base_url="http://127.0.0.1:8080", api_key="local")
msg = client.messages.create(model="smart", max_tokens=256,
                             messages=[{"role": "user", "content": "hello"}])
print(msg.content[0].text)
```

映射说明：

| 调用方字段 | 内部处理 |
|---|---|
| Responses `input`（字符串或 items 数组）、`instructions` | 转成 chat 的 `messages`；`function_call` / `function_call_output` items 转成工具调用与工具结果 |
| Anthropic `system`（字符串或 blocks）、`messages` | 同上；`tool_use` 转成 assistant 工具调用，`tool_result` 转成 `role=tool` 消息 |
| 两边的 `tools` | 转成 OpenAI tools 后走同一套工具桥接；Responses 的内置工具（web_search 等）和 Anthropic 的 server 工具会被忽略 |
| `tool_choice` | Anthropic `any` → `required`，`tool` → 指定函数；Responses 的 `{"type":"function","name":...}` → 指定函数 |
| 流式输出 | 分别输出 Responses 的 `response.*` 事件和 Anthropic 的 `message_start` / `content_block_*` / `message_delta` / `message_stop` 事件 |

不支持的状态字段（`previous_response_id`、`store`、`max_output_tokens`、`temperature` 等）会被忽略：上下文由请求里的完整历史决定，和 chat 接口保持一致。

## 配置 `config.json`

`quickproxy server` / `login` 在文件不存在时会写入默认配置。完整示例：

```json
{
  "addr": "127.0.0.1:8080",
  "database": "data/quickwork.db",
  "api_keys": [],
  "models": ["smart", "fast", "balanced", "auto"],
  "default_model": "smart",
  "request_timeout": "5m",
  "refresh_before": "10m",
  "max_attempts": 3,
  "app_version": "1.2.4660",
  "surface": "QUICK_WORK_DESKTOP_WINDOWS",
  "stable_device_id": true,
  "outpost_id": "",
  "working_session_id": "",
  "timezone": "UTC",
  "locale": "en-US",
  "thinking_effort": "",
  "chat_agent_id": "",
  "tool_convention": "json",
  "tool_spec_reanchor_turns": 6,
  "show_quick_tools": true,
  "instruction_channel": "custom_prompt",
  "keep_sessions": false,
  "session_reuse": true,
  "session_ttl": "30m",
  "oauth": {
    "provider": "social",
    "build_stage": "prod",
    "region": "",
    "callback_port": 18080,
    "timeout": "1h"
  }
}
```

| 字段 | 默认 | 说明 |
|---|---|---|
| `addr` | `127.0.0.1:8080` | HTTP 监听地址 |
| `database` | `data/quickwork.db` | SQLite 文件；相对路径基于 `config.json` 所在目录 |
| `api_keys` | `[]` | 允许的本地 API key；为空时关闭鉴权 |
| `models` | `smart,fast,balanced,auto` | `/v1/models` 返回值与 model 白名单 |
| `default_model` | `smart` | 未知 model 的映射 |
| `request_timeout` | `5m` | 单次上游请求超时 |
| `refresh_before` | `10m` | token 距离到期小于该值时自动 refresh |
| `max_attempts` | `3` | 单次请求最多尝试的账号数 |
| `app_version` | `1.2.4660` | 上游握手使用的 appVersion |
| `surface` | `QUICK_WORK_DESKTOP_WINDOWS` | 上游握手使用的 surfaceType |
| `stable_device_id` | `true` | 每个账号使用持久化的 `device_id` 作为 `outpostId`（与桌面端一致）；设为 `false` 时发空值 |
| `outpost_id` / `working_session_id` | 空 | 可选手写覆盖；`working_session_id` 留空时每条连接生成新的 UUID，`outpost_id` 非空时覆盖账号设备 ID |
| `timezone` / `locale` | `UTC` / `en-US` | `user_message` 中的时区与语言 |
| `thinking_effort` | 空 | `off`、`low`、`medium`、`high`、`max`；空=服务端默认，`off` 会显式发送关闭；请求里的 `reasoning_effort` / `thinking_effort` 或 `X-Magpie-Effort` 可逐轮覆盖 |
| `chat_agent_id` | 空 | 指定 QuickWork 自定义 agent；服务端按该 agent 的 system prompt 与 tool policy 执行，用于隔离默认内置提示词和内置工具 |
| `tool_convention` | `json` | 客户端工具约定：`json`（`need_tool` JSON 块，推荐）或 `tag`（旧 `<tool_call>` 文本约定） |
| `tool_spec_reanchor_turns` | `6` | `tag` 约定复用 thread 时每隔多少轮重发一次完整工具规范；`0` 关闭周期重锚（`json` 约定每轮在 `custom_prompt` 携带完整规范） |
| `show_quick_tools` | `true` | 把 Quick 自带工具的 `tool_start` 作为 `reasoning_content` 提示透出 |
| `instruction_channel` | `custom_prompt` | 调用方指令与工具说明的送达通道：`custom_prompt`（桌面端/插件实测，默认）或 `user_text`（旧版：拼在本轮 user 文本开头） |
| `keep_sessions` | `false` | 关闭 `session_reuse` 时，是否保留上游会话 |
| `session_reuse` | `true` | 以固定上游会话只送新增消息；同一会话固定使用原账号 |
| `session_ttl` | `30m` | 会话闲置多久后从代理内存移除 |
| `oauth.provider` | `social` | `login` 默认 provider |
| `oauth.build_stage` | `prod` | `prod`、`beta`、`integ`、`dev` |
| `oauth.region` | 空 | 企业 discovery 的 region 前缀；social 使用 discovery 返回的 IDC region |
| `oauth.callback_port` | `18080` | 本机 OAuth 回调端口 |
| `oauth.timeout` | `1h` | 等待浏览器完成登录的超时 |
| `webui.enabled` | `true` | 是否提供 `/admin` 管理前端 |
| `webui.password` | 空 | 管理密码（明文）；为空且没有 `password_hash` 时管理前端返回 503 |
| `webui.password_hash` | 空 | pbkdf2-sha256 哈希，优先于 `webui.password`；由 `quickproxy passwd` 写入 |
| `webui.session_ttl` | `12h` | 管理登录会话有效期 |
| `webui.max_attempts` | `10` | 同一 IP 每 5 分钟允许的登录失败次数，超出返回 429 |
| `webui.trust_proxy` | `false` | 是否采信 `X-Forwarded-For` 作为登录限速的客户端 IP |

时间字段接受 Go duration 字符串（`30s`、`5m`、`1h`）。

需要 API key 时，把 key 写进 `api_keys`：

```json
{
  "api_keys": ["sk-local"]
}
```

之后请求需带 `Authorization: Bearer sk-local`（或 `X-Api-Key: sk-local`）。

## 命令

| 命令 | 说明 |
|---|---|
| `quickproxy server` | 启动反代 |
| `quickproxy login` | 浏览器 OAuth 登录并写入 SQLite |
| `quickproxy accounts` | 列出账号、到期时间、使用次数与最近错误 |
| `quickproxy refresh` | 刷新全部账号的 token |
| `quickproxy refresh -account ID` | 只刷新一个账号 |
| `quickproxy export -out accounts.json` | 导出全部账号（默认含 token；`-secrets=false` 只导元数据） |
| `quickproxy import -in accounts.json` | 增量导入：只新增不存在的账号，已存在的跳过 |
| `quickproxy import -in accounts.json -update` | 增量导入并更新已存在账号的 token |
| `quickproxy export -out accounts.json` | 导出时带上代理绑定（按代理 URL 记录），导入到另一套安装后按 URL 重新关联 |
| `quickproxy logout -all` | 删除全部账号 |
| `quickproxy logout -account ID` | 删除一个账号 |
| `quickproxy passwd` | 设置管理密码，写入 `webui.password_hash` 并清空明文 |
| `quickproxy config -from-env` | 把环境变量合并进 `config.json`（容器 entrypoint 启动前调用） |

所有命令都支持 `-config PATH`，默认 `config.json`。

从旧版升级：旧的 `auth/quickauth.py` 已移除，`data/session.json` / `data/upstream.json` 不再读取。请重新执行一次 `quickproxy login`；之后所有账号都由 SQLite 管理。

`login` 常用参数：

| 参数 | 默认 | 说明 |
|---|---|---|
| `-provider` | `config.oauth.provider` | `social`、`enterprise`、`gateway`、`social_gateway` |
| `-stage` | `config.oauth.build_stage` | `prod`、`beta`、`integ`、`dev` |
| `-region` | `config.oauth.region` | 企业 discovery 的 region 前缀；social 使用 discovery 返回的 IDC region |
| `-port` | `config.oauth.callback_port` | 本机回调端口 |
| `-timeout` | `config.oauth.timeout` | 等待浏览器完成登录的超时 |
| `-open` | 关闭 | 同时用默认浏览器打开 URL |
| `-manual` | 关闭 | 不监听本地回调端口，手动粘贴浏览器地址栏中的 callback URL（适合服务器） |

## 管理前端 `/admin`

管理前端和 OpenAI 接口**共用同一个端口、同一个进程**：`/v1` 走 API，`/admin` 走界面，静态资源编译进二进制，没有 npm 构建步骤，也没有额外监听端口。

```bash
# 1. 设置管理密码（写入 config.json 的 webui.password_hash）
./bin/quickproxy passwd -password '你的密码'

# 2. 启动服务
./bin/quickproxy server
# log: management interface on: http://127.0.0.1:8080/admin/
```

也可以直接在 `config.json` 里写明文密码，适合先跑起来：

```json
{
  "webui": {
    "enabled": true,
    "password": "改成你的密码",
    "session_ttl": "12h",
    "max_attempts": 10,
    "trust_proxy": false
  }
}
```

页面能力：

| 页面 | 功能 |
|---|---|
| 总览 | 监听地址、运行时长、账号健康、最近请求统计、token 合计、接入信息（一键复制 curl / Python / Base URL）、生效配置 |
| 账号 | 账号列表（provider、区域、到期倒计时、使用次数、`last_error`）、单个/全部刷新 token、删除账号 |
| 登录上游 | 在网页里完成 OAuth：手动模式粘贴浏览器 callback URL，本机模式直接走 `127.0.0.1:18080` 回调；实时输出流程日志与可点击的授权链接 |
| 配置 | 编辑 `config.json` 的主要字段；`webui` 段落保存后立即生效，其余字段在下次启动生效并在页面上标注 |
| 请求日志 | 最近 500 条聊天请求的状态、模型、账号、耗时、token、`finish_reason` 与错误 |
| Playground | 直接走完整上游链路测试对话，支持流式；用管理会话鉴权，不需要本地 API key |

鉴权与安全：

- 登录只校验一个密码，成功后在 `Path=/admin` 下发 `HttpOnly` + `SameSite=Strict`（HTTPS 下附带 `Secure`）的会话 cookie；会话表按 cookie 的 SHA-256 索引，密码一变立刻失效。
- 所有写操作要求 `X-CSRF-Token`，并校验 `Origin` 与 `Host` 一致，避免跨站表单和跨站 fetch。
- 登录失败按客户端 IP 做 5 分钟窗口限速（`webui.max_attempts`），同时最多 4 个 PBKDF2 计算并发，防止把管理密码当靶子。
- 没有配置密码时，`/admin` 下所有路径返回 503 并提示怎么设置；`/v1` 完全不受影响。
- 管理端点带 `Content-Security-Policy: default-src 'self'`、`X-Frame-Options: DENY`、`X-Content-Type-Options: nosniff`，且不返回 CORS 头，避免被第三方页面驱动。
- `webui.trust_proxy` 默认关闭。挂在反向代理后面又需要按真实客户端 IP 限速时，才打开它并确保代理会覆盖 `X-Forwarded-For`。

管理 API（全部在 `/admin/api` 下）：`POST /auth/login`、`GET /auth/session`、`POST /auth/logout`、`GET /overview`、`GET /endpoints`、`GET /accounts`、`POST /accounts/refresh`、`POST /accounts/{id}/disable`、`POST /accounts/{id}/enable`、`GET /accounts/export`、`POST /accounts/import`、`POST /accounts/{id}/proxy`（mode=direct|auto|rotate|bind）、`GET /apikeys`、`POST /apikeys`、`DELETE /apikeys`、`GET /proxies`、`POST /proxies`、`POST /proxies/bulk`、`POST /proxies/actions`（批量 test/enable/disable/delete）、`POST /proxies/test`、`POST /proxies/{id}/test`、`POST /proxies/{id}/enable|disable`、`DELETE /proxies/{id}`、`DELETE /accounts/{id}`、`POST /accounts/login`、`GET /accounts/login/{id}`、`POST /accounts/login/{id}/callback`、`DELETE /accounts/login/{id}`、`GET /config`、`PUT /config`、`GET /logs`、`POST /playground`。

## Docker 部署

仓库自带镜像构建、Compose 和 CI，默认使用 Actions 推到 GHCR 的预构建镜像：

```bash
cp .env.example .env        # 至少改 WEBUI_PASSWORD、API_KEYS
docker compose pull
docker compose up -d
# 打开 http://127.0.0.1:<WEB_PORT>/admin/
```

| 文件 | 作用 |
|---|---|
| `Dockerfile` | 多阶段构建，最终 `alpine` 镜像以 uid 10001 非 root 运行 |
| `docker/entrypoint.sh` | 启动前 `quickproxy config -from-env`，把环境变量渲染进 `config.json` |
| `docker-compose.yml` | dev 分支默认 `image: ghcr.io/qingdeng888/aws-quickwork-2api:latest-dev`（main 分支为 `:latest`），挂载 `./data`，带 healthcheck |
| `docker-compose.build.yml` | 叠加使用即改为本地构建：`docker compose -f docker-compose.yml -f docker-compose.build.yml up -d --build` |
| `.env.example` | 端口、管理密码、API key、OAuth 与模型等变量模板 |
| `.github/workflows/docker.yml` | push `main` / 打 `v*` tag 构建 amd64+arm64 推到 GHCR；push `dev` 构建带 `-dev` 后缀的镜像（`latest-dev`、`sha-xxxx-dev`），并对 amd64 镜像做冒烟测试 |

- 所有持久化数据都在 `./data`：`config.json` + `quickwork.db`。入口脚本会以 root 修正该目录属主后立刻降权到 uid 10001，正常部署不需要手动 `chown`；只有显式配置了 `user:` 时才需要预先授权。
- `.env` 的变量每次启动都会合并进 `config.json`（空值不覆盖）；`CONFIG_FROM_ENV=false` 可关闭。`WEBUI_PASSWORD` 只以 PBKDF2 哈希写盘，文件里已有 `password_hash` 时默认不覆盖，`WEBUI_PASSWORD_FORCE=1` 可强制以 env 为准。
- 宿主机浏览器无法回调容器里的 `127.0.0.1:18080`，容器内请在 `/admin` → 登录上游 用「手动回填 callback URL」，或执行 `docker compose run --rm -it quickproxy login -manual`。
- 环境变量与配置字段的完整对照见 [DEPLOY.md](DEPLOY.md#6-常驻运行)。

## 多账号轮询

账号存在 SQLite 的 `accounts` 表，按 ID 轮询：

1. 每个请求选择下一个启用账号（已尝试过的账号本轮不再重复选中）。
2. 如果 token 在 `refresh_before` 内到期，先用 refresh token 自动刷新；账号锁等待会跟随请求取消，不会排在一个长刷新后面。
3. 刷新失败或账号不可用时记录 `last_error`，跳过该账号继续轮询。
4. 单次请求最多尝试 `max_attempts` 次。失败会按原因分类处理：
   - token 失效类错误 → 对该账号强制刷新一次，再重试同一账号；
   - 权限/额度类错误 → 立即换下一个账号；
   - 限流、超时、5xx、连接重置、空响应 → 短暂退避后重试；
   - 会话/线程失效 → 丢掉上游会话，用完整 transcript 重新开始；
   - 请求本身非法 → 直接返回，不浪费重试。
5. 非流式请求和尚未向客户端发送任何数据的流式请求会自动重试；一旦流式响应已经开始，就不会中途换号，避免客户端收到重复内容。

除请求触发的刷新外，服务还会在后台做定期检查：每 `refresh_before / 2`（上限 1 分钟、下限 15 秒）扫一遍账号，把进入刷新窗口的账号提前换掉 token，因此**即使没有流量、甚至只打开管理页面看倒计时，账号也会在到期前自动刷新**。刷新失败的账号会记录 `last_error` 并在 15 分钟后重试；同一账号同一时刻只会有一个刷新在跑（请求与后台共用账号锁）。

每个账号还会记录用量（调用次数、成功率、token、上游上报的费用/积分），并可按 `usage.refresh_interval`（默认 5 分钟）同步官方配额快照；这些都只用于 `/admin` 展示，不会影响路由。

`quickproxy accounts` 可查看每个账号的状态；`quickproxy refresh` 会刷新全部账号，停用的账号会被跳过（既不参与轮询，也不参与自动刷新）。上游 refresh token 失效时，对应账号需要重新执行 `quickproxy login`。

需要备份或迁移时，用 `quickproxy export -out accounts.json` 导出全部账号，再在目标机器 `quickproxy import -in accounts.json` 增量导入：同 `email + tenant` 的账号默认跳过，加 `-update` 才会覆盖它的 token；已停用的账号导入后仍是停用状态。`/admin` 账号页也提供「导出账号 / 导入账号」按钮，走同一份 JSON 格式。

## 工作方式

```mermaid
sequenceDiagram
    participant U as 用户
    participant CLI as quickproxy login
    participant B as 浏览器
    participant Q as Amazon Quick
    participant DB as SQLite
    participant P as quickproxy server

    U->>CLI: login
    CLI-->>U: 打印 discovery URL
    U->>B: 打开 URL 并登录
    B->>CLI: 回调 code
    CLI->>Q: 换取 token / 获取用户信息
    CLI->>DB: 写入账号
    U->>P: OpenAI /v1/chat/completions
    P->>DB: 轮询选择账号
    P->>Q: WebSocket 帧
    Q-->>P: text_delta / message_complete
    P-->>U: JSON 或 SSE
```

- 登录完全在 `quickproxy login` 内完成，不依赖官方桌面应用或 outpost。
- `quickproxy server` 从 SQLite 读取 `jwt`、`ws_host` 和 `provider`，连接上游 WebSocket。
- 上游不是 OpenAI HTTP API，而是 WebSocket JSON 帧；`internal/proxy/wire.go` 负责帧编码与 event-stream 解码。

### 提示词与工具调用

- 默认 `instruction_channel: "custom_prompt"` 与 magpie-aws-quick 对齐：调用方 `system` / `developer` 指令、调用上下文、纯文本格式说明和工具说明通过 `user_message.payload.custom_prompt` 发送；`system_prompt` 只设为一小句「Follow the application instructions supplied for this turn.」，用来替换上游的人设段，不承载调用方指令。转录只走 user 文本。
- 这是参考项目在直连 OAuth / 本地 outpost 上实测的结果：`system_prompt` 的内容不会被模型读到，而 `custom_prompt` 是逐轮可见的指令通道。需要兼容旧行为或验证其他租户时，可设 `instruction_channel: "user_text"`，恢复 `[System instructions from the API caller]` … `[User message]` 的 user 文本框架。
- 调用上下文会说明当前是外部应用驱动的直连会话、没有已连接设备，Quick 内置的本地文件/应用工具无法访问用户机器；有客户端工具时提示模型使用调用方工具，并附上纯文本格式说明（不输出 Quick 的 `<decision>` / `<option>` / sources UI 标签）。`tool_convention: "tag"` 还会附上 `web_search` 别名说明（`web_search` 以 `client_web_search` 暴露给模型，返回时还原原名）。
- 默认 `tool_convention: "json"` 会把 `tools` / `functions` 渲染成如实的本地 CLI 工具约定：模型需要调用工具时只输出 ```` ```json {"status":"need_tool","calls":[{"name":"...","input":{...}}]} ``` ````，有足够信息时直接输出普通 Markdown。完整 JSON schema 优先；工具很多时按「完整 schema → 紧凑类型签名 → 名称+描述 → 仅名称」自动降级，单工具 schema 超过约 2 KB 时只保留 `keys` / `required`。`tool_convention: "tag"` 则回退旧的 `<tool_call>{"name":"...","arguments":{...}}</tool_call>` 约定。
- `tool_convention: "json"` 时，完整的如实 JSON 工具说明每轮都随 `custom_prompt` 发送（与参考实现一致，避免小模型在长 thread 中把工具约定忘掉）；`tool_convention: "tag"` 时完整工具前言只在首轮 / 重锚轮放在 user 文本开头，复用 thread 的后续轮次只补发新增工具和简短提醒，`tool_spec_reanchor_turns` 控制定期重发完整规范。如果客户端刚回传工具结果而模型只做了纯文本回答，下一轮会提前重锚。
- 解析器负责把上述文本约定转成 OpenAI `tool_calls`，同时兼容 `need_tool` 内联对象、整段 JSON、Markdown 代码块、`<tool_call>` / `<client_tool_call>` / `<function_call>`、`tool_calls` / `tool_call` / `function_call` 包装、`arguments` / `parameters` / `input` / `args` 字段、`functions.` 等前缀、大小写差异、唯一后缀与 `__` 分隔的 MCP 风格名称。原始换行、非法转义、Windows 路径和 `</tool_call>` 出现在 JSON 字符串里的情况也有容错；未知工具名或非工具 JSON 会保留为普通文本。
- 参数会按调用方声明的 schema 做浅层校验（必填字段与顶层类型）；缺失或类型不符的调用仍会返回给客户端，同时把纠正信息附在下一轮。截断或非法 JSON 的工具请求如果在可见文本之外没有别的输出，会返回一个名为 `aws_quick_invalid_tool_call` 的占位调用，让 agent 客户端把错误结果回传并继续循环，下一轮提示模型重发。
- 并行调用：`need_tool` 的 `calls` 数组可包含多个调用，也支持同一回复中连续输出多个 `<tool_call>` 块；`parallel_tool_calls=false` 时只保留第一个。`tool_choice` 支持 OpenAI 字符串/对象与 Anthropic 风格的 `any` / `tool` 形状；`"none"` 关闭工具桥接。
- 代理把解析结果转成 OpenAI `tool_calls`，但**不执行工具**；客户端执行后把结果作为 `role: tool` 发回，代理再转成文本上下文。
- 上游原生 `tool_start` / `tool_arguments` / `tool_progress` / `tool_call` / `tool_complete` / `message_complete.tool_calls` 会被监听：命中客户端声明工具（含别名）的原生调用会被收为普通 `tool_calls`，并在 Quick 因 Unknown tool 重写文本前发送 `stop_generation` 结束本轮；复用 thread 的下一轮会把被中断的调用重新声明给模型。Quick 自带工具的 `tool_start` 可作为 `reasoning_content` 提示透出（`show_quick_tools`），`tool_progress.input_delta` 仍会累积参数。
- 上游一个 WebSocket 帧内可能包含多条 event-stream 消息；解码器会按顺序全部处理，不会只取第一条。
- 上游只输出 thinking、空白或零宽字符时，代理返回明确错误并带上 `completion_tokens`，不再返回空的 `finish_reason=stop`。`thinking_delta` 会作为 `reasoning_content` 透传（流式会实时发送 reasoning chunk）。
- 流式响应使用与参考实现同款的增量解析器：可见正文随 `text_delta` 实时转发，完整工具调用块一解析完就作为 `tool_calls` chunk 发出（`<tool_call>` 标签跨 delta 切分、闭合标签在 JSON 字符串内、代码块里的示例等都能正确处理）；只有整段回复就是一个裸 JSON 对象时会等 `end()` 再解析。`reasoning_content` 同样实时发送。非流式响应会在 `message.reasoning_content` 中带思考内容。
- 内置 agent 的 60K+ token 提示词、产品身份与内置工具仍由 QuickWork 服务端维护，无法通过 `user_message` 删除；调用方指令决定任务行为，但模型仍可能自称 AWS Quick。若需要彻底替换提示词与工具策略，在 `config.json` 设置 `chat_agent_id` 指向一个关闭内置工具、使用自定义 system prompt 的 QuickWork agent；代理会把该 ID 放进 `user_message.chat_agent_id`。

### 会话复用

- 首轮发送完整 transcript，并记录上游 `thread_id` 与账号。
- 后续请求若消息历史是上次已发送历史的前缀，只发送新增后缀；这样 64 KB 预算主要留给新消息。
- 会话键优先使用 `X-Conversation-Id`，其次 `X-Thread-Id`、`X-Magpie-Session`、`X-Session-Id`、`X-Session-Affinity`；都没有时使用 caller system prompt（不含工具定义）加第一条非 system 消息的哈希。工具列表变化不会丢弃已有 thread：`json` 约定下新工具自然包含在下一轮完整规范里，`tag` 约定下只补发新工具并走简短提醒。
- system prompt 变化、历史被编辑、或没有新增消息时，自动回退为完整 transcript + 新上游会话。
- 同一会话的 `reasoning_effort` / `thinking_effort` 是逐轮字段，不会拆分 thread；`tool_choice` 与 `parallel_tool_calls` 也按轮生效。
- 同一会话固定使用原账号；账号不可用或复用失败时，自动换账号并以完整 transcript 新建会话。
- 会话状态只保存在内存，进程重启后首轮回退完整 transcript。闲置超过 `session_ttl` 会从代理移除。
- 复用启用时不会发送 `session_delete`，上游会话会保留到服务端自身过期。

### 请求日志

每个聊天请求输出请求开始、每次账号尝试、最终结果，以及一行上游事件统计。最终结果包含状态、账号、上游模型、尝试次数、耗时、token 用量、`finish_reason`、工具调用数和错误信息。

```
chat chatcmpl-... start model=smart upstream_model=smart stream=false messages=2 prompt_chars=205 system_chars=40587 thread=""
chat chatcmpl-... attempt=1/3 account=1:social:user@example.com
upstream events thread=... counts=map[text_delta:2 text_complete:1 turn_usage:1] text_chars=89 tool_calls=0
chat chatcmpl-... done status=ok account=1:social:user@example.com model=smart attempts=1 elapsed=1.234s tokens{prompt=1200 completion=56 total=1256 cache_read=1024 cache_write=0} finish=stop tool_calls=0
```

`status` 为 `ok`、`empty` 或 `failed`；`attempt` 为 `id/最大尝试次数`。失败时附加 `error=...`。日志不会输出 token、client secret 或请求正文。

## 安全与隐私

- `data/quickwork.db` 包含 access token、refresh token、client secret 和用户信息，已被 `.gitignore` 排除。
- 当单个 `user_message` 超过 64 KB 且账号有 `tenant_url` 时，代理会把该轮用户内容作为临时文本附件上传到 Quick 的附件服务并等待 DLP 扫描；这是绕过单帧上限的方式，内容仍位于你的 Quick 租户内，但受组织 DLP 策略约束。
- `config.json` 默认不含密钥；如果写入 `api_keys`，不要提交真实 key。
- 登录密码只在 Amazon 的浏览器页面中输入，本项目不会保存密码。
- 管理密码保存在 `config.json`：用 `quickproxy passwd` 写入的是 PBKDF2-SHA256 哈希；直接写 `webui.password` 则是明文，记得给文件设 `600`。管理会话只存在内存，重启即失效。
- 反代默认只监听 `127.0.0.1`。不要把端口直接暴露到公网；如确需远程访问，请自行加 TLS 与访问控制。
- `quickproxy logout -all` 会删除本地账号与 refresh 状态。
- 不要提交或分享 `data/` 目录。

## 限制

- 只实现聊天补全。`temperature`、`max_tokens`、`stop`、`response_format` 等采样参数不会传给上游；`n > 1` 会返回 400。
- 上游 `user_message` 帧上限 64 KB。会话复用开启时通常只送新增消息；若单个 delta 仍超限，代理会先把该轮用户内容上传为上游附件（`POST /integration/quick-work/upload-attachment`、轮询 `attachment-dlp-status`、再以 `qbs-event` 投递到 `files/upload/<thread>`），WS 只送短引用和 `attachments` 元数据；附件必须在 DLP 返回 `ALLOW` 后才能使用，`WARN` 视为不可用。附件只放用户内容，调用方指令与工具定义留在 `custom_prompt` / user 文本中，避免模型把附件里的指令当成注入；它们与附件共享同一个 64 KB 帧，必要时会先裁剪 `text`，再裁剪 `custom_prompt`。附件路径失败、账号没有 `tenant_url`、gateway transport 或被 DLP 拒绝时，代理回退到裁剪：按实际 JSON 字节保留开头与结尾、裁剪中间内容，并记录 `user_message trimmed ...`；只有连最小帧都无法放入时才返回 `400 request_too_large`。
- WebSocket 分片只影响传输层，上游重組後仍按單一 `user_message` 檢查 64 KB。多個 `user_message` 會被視為多輪；`mid_turn` 是 steering，`message_split` 是服務端輸出事件，不能用來拼接同一輪輸入。
- 工具桥接使用文本协议，模型偶尔可能不遵守；整段回复是裸 JSON 工具请求时会缓冲到本轮结束，其余正文与工具调用增量流出。代理只解析并返回 `tool_calls`，不执行工具。默认的 `need_tool` JSON 约定在 fast/balanced/smart 上比旧 `<tool_call>` 措辞更可靠；若模型仍输出旧标签，解析器也会兜底识别。
- 默认内置 agent 仍会在服务端附加约 60K token 的提示词和内置工具。调用方指令通过 user 轮次影响任务行为，但不能删除服务端上下文或改掉产品身份；需要彻底隔离时使用 `chat_agent_id` 指向自定义 agent。
- 默认使用 `custom_prompt` 发送指令，`system_prompt` 仅作人设标签；这是参考项目在 social 直连与本地 outpost 上的实测行为。若你的租户/路径表现不同，可切回 `instruction_channel: "user_text"`；enterprise / gateway 路径仍待真实账号验证。
- 每个账号的 `device_id` 在登录/迁移时生成并保存在 SQLite（导出账号时一并导出）；旧数据库打开时会自动补列并补齐已有账号的设备 ID。`stable_device_id: false` 或显式 `outpost_id` 可改变默认行为。
- 工具调用修复（下一轮纠正提示、原生调用中断后重新声明）依赖会话复用保存的 thread 状态；进程重启后首轮回到完整 transcript，会丢失这些一次性提示但不会影响代码执行。
- `model` 会映射为上游 agent mode：`smart`、`fast`、`balanced`、`auto`。
- 上游没有模型列表 API；`/v1/models` 返回的是本项目配置的别名。
- social / enterprise 路径已做真实账号验证；`gateway` / `social_gateway` 的 CBOR 路径仍属实验性。
- 上游 access token 通常约 1 小时到期，反代会按 `refresh_before` 自动刷新；也可手动执行 `quickproxy refresh`。refresh 响应未返回新的 ID token 时会保留旧值，用户信息接口短暂失败不会丢弃已刷新的 token。
- 多账号轮询按请求选择账号，不按 token 用量或配额调度。
- 尚未实现参考插件的 `splitContext` 多帧确认投递、空闲 watchdog / 中段截断续写、`clipArchive` 裁剪归档、以及用量配额探测与 pseudo-200 429 识别；超长用户输入由本项目的附件上传 + 裁剪流程处理，账号失败仍由 `max_attempts` 轮换重试。
- 目前只支持把超长文本提示作为附件上传；OpenAI `image_url` / 图片块仍以 `[image]` / `[image: URL]` 占位文本转发，尚未实现参考插件的内联图片和云端图片上传。
- 上游接口可能随官方客户端更新而变化；若登录或聊天失败，先重新执行 `quickproxy login`。
- 本项目与 Amazon / AWS 无关联，不提供任何服务保证。

## 故障排查

| 现象 | 处理 |
|---|---|
| `cannot listen on 127.0.0.1:18080` | 关闭占用 18080 的其他进程，或用 `-port` / `oauth.callback_port` 换端口 |
| 浏览器登录后一直等待 | 确认浏览器与命令在同一台机器，且回调端口可达；远程服务器请用 `login -manual` |
| 服务器上 `localhost:18080` 回调打不开 | 这是预期现象；用 `login -manual`，复制浏览器地址栏的完整 URL 回填 |
| `upstream_session_unavailable` / `no accounts configured` | 运行 `quickproxy login` |
| `401 invalid_api_key` | 检查 `config.json` 的 `api_keys` 与请求头中的 key 是否一致 |
| 登录页面报错 | 查看终端输出的错误；确认 `-provider` 与账号类型匹配 |
| 多账号请求总是失败 | 运行 `quickproxy accounts` 查看 `last_error`；对失效账号重新 `login` 或 `logout -account ID` |
| token 过期 | 通常自动刷新；也可运行 `quickproxy refresh` |
| `/admin` 返回 503 `admin_disabled` | 还没设置管理密码：`quickproxy passwd -password '...'` 或写 `webui.password`，然后重启 |
| `/admin` 登录一直提示密码错误 | 确认改的是当前 `-config` 指向的那份 `config.json`；`webui.password_hash` 存在时会忽略 `webui.password` |
| `/admin` 提示 429 | 5 分钟内失败次数超过 `webui.max_attempts`；等待窗口过期，或调大该值 |
| 反代/Cloudflare 下后台报 `request origin does not match this server` | 设置 `WEBUI_TRUST_PROXY=true`（或 `webui.trust_proxy`），详情见 [DEPLOY.md](DEPLOY.md#反代--cloudflare-下打开-admin) |
| 网页里点「开始登录」后本机模式一直等待 | 浏览器必须能访问服务器的 `127.0.0.1:<callback_port>`；远程用「手动回填」模式 |
| 配置页保存后提示「等待重启」 | `webui` 之外的字段只在下次启动生效，重启 `quickproxy server` 即可 |
| `docker compose up` 报 `env file .env not found` | 先 `cp .env.example .env`，compose 默认从这个文件读取变量 |
| `docker compose pull` 报 `unauthorized` / `denied` | GHCR 包默认私有：在 GitHub 的 package 设置里改成 public，或先 `docker login ghcr.io` |
| 容器起来了但 `/admin` 返回 503 | `.env` 里 `WEBUI_PASSWORD` 为空；填一个至少 8 位的密码后 `docker compose up -d` |
| Linux 上容器报 `permission denied` 写 `/app/data` | 镜像会自动修正属主；如果你在 compose 里写了 `user:`，改为预先 `sudo chown -R 10001:10001 ./data` 或去掉 `user:` |

## 目录

```
quickwork-openai/
  config.json              服务端配置（首次运行自动生成）
  cmd/quickproxy/          CLI：server / login / accounts / refresh / logout / passwd / config
  internal/config/         config.json 加载与默认值、环境变量合并、管理密码哈希
  internal/oauth/          原生 OAuth、PKCE、token refresh、user info
  internal/store/          SQLite 账号存储
  internal/accounts/       多账号轮询与自动刷新
  internal/proxy/          WebSocket codec、OpenAI handler、请求记录
  internal/admin/          /admin 管理 API：会话、CSRF、限速、登录流、配置、日志
  webui/                   管理前端（index.html / app.js / styles.css，go:embed）
  Dockerfile               多阶段镜像构建（非 root 运行）
  docker/entrypoint.sh     容器启动：env → config.json → server
  docker-compose.yml       预构建镜像部署（GHCR）
  docker-compose.build.yml 本地构建覆盖层
  .env.example             部署变量模板
  .github/workflows/       release.yml（二进制）+ docker.yml（镜像）
  data/quickwork.db        运行期账号库（gitignored）
```

## License

本项目采用 [GNU General Public License v3.0](LICENSE) 授权。

## Acknowledgements

- [magpie-aws-quick](https://github.com/httpdone/magpie-aws-quick) — the reference implementation for Amazon Quick's device fingerprint, session reuse and client-tool conventions. This project's honest-JSON tool bridge, schema degradation, native-tool salvage and per-account device ID were ported from its protocol work.
- [LINUX DO](https://linux.do) community for its support.
