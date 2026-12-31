# Turngate v1

三端分别发布。实现只能依赖线上字节格式和以下约束。生产程序之间不引用彼此的源码。

## Relay 与 Host

Host 主动连接 `RELAY_HOST`（`host:port`），使用 TLS 1.3，按系统根或 `RELAY_CA` 及 `RELAY_SERVER_NAME` 验证 Relay。Host 在 TLS 内发送 `SHA-256(RELAY_KEY)` 的 32 个原始字节，Relay 常量时间校验后返回一个字节 `0x01`，失败即断开。摘要本身等同于控制凭据，禁止记录。使用独立的高熵随机控制密钥，绝不与设备共用。

随后在同一条连接上使用 yamux，Relay 为 client，Host 为 server。每个数据端 TCP 连接对应一个 yamux 流。Relay 只能把该流与已经认证的 Host 配对，不接受目标地址。一个 Relay 只允许一个当前 Host。重连替换原会话；断开时终止在途请求，不重放。Relay 不接收设备密钥、厂商凭据或 Host 的 TLS 私钥。

控制端和数据端都是原始 TCP 端口。数据端不包 HTTP、WebSocket、PROXY protocol 或额外认证前缀，首字节即内层 TLS。设备半关闭写入时仍可接收 Host 的剩余响应。Relay 收到 `SIGUSR1` 后向标准错误输出一行五个空格分隔的整数：当前配对连接数、设备到 Host 累计字节、Host 到设备累计字节、累计断开连接数、最近一次控制通道 Ping 往返微秒数。字节数包含内层 TLS 开销，不含外层 yamux、TLS 和 TCP/IP 开销。

## Connector 与 Host

Connector 在数据端 TCP 上与 Host 直接建立 TLS 1.3，使用独立的 Host 专用 CA 和证书域名。校验失败、配置不完整或断线时请求失败，不降级。Host 同机直连使用固定 `http://127.0.0.1:9173/v1`。

### 设备配对

- 远端设备只配置网关域名和 Host 签发的完整 Key。域名用于解析 Relay 数据地址，默认端口为 9175。内层 TLS 的 SNI 和校验名为 `host.<网关域名>`。`local` 显式选择同机模式。
- 访问令牌是 `sk-turngate-` 加 32 个随机字节的小写十六进制编码。远端完整 Key 由访问令牌、一个 ASCII 句点和 Host 专用自签 CA 证书组成。证书为最多 4096 字节的 DER，使用不带填充的 Base64URL 编码。`issue-local` 仅输出访问令牌。
- 设备通过可信渠道获取完整 Key。Connector 在本机解析 CA，只用该 CA 验证远端 Host，验证成功后才向 Host 发送访问令牌。Relay 和 DNS 都不提供信任材料。证书后缀不进入 Host HTTP 请求。
- Host 的设备目录按访问令牌的 SHA-256 摘要校验。每个请求都重新鉴权，模型 POST 在提交给厂商前再检查一次。吊销阻止后续请求，已提交的请求可继续结算。管理操作仅通过 Host 本机命令提供。静态设备列表与设备目录互斥。

### 请求鉴权

两种模式的 OpenCode 原生适配器都指向插件的临时回环端口，宿主使用临时凭据提交模型 POST。插件拒绝带 `Origin` 的回环请求。发现与 Usage 使用设备密钥读取。临时令牌不能用于 GET，也不会发往 Host。卸载时撤销监听和令牌。

Host HTTP/1.1 请求全部使用 `Authorization: Bearer <访问令牌>`。成功响应体保持原字节，SSE 及时转发，调用方取消时逐段关闭。禁止跟随重定向、重试模型 POST 或透传客户端提供的厂商鉴权头。

### 请求体编码

- 认证成功的 `GET /v1/models` 响应携带 `Accept-Encoding: zstd, gzip`，表示 Host 可解码的**请求体**格式。Connector 只根据本次连接配置下成功的模型发现响应更新选择。旧 Host 缺少该头时沿用 gzip；其他接口和失败响应不参与协商。此头不要求压缩响应。
- 模型 POST 的 `Content-Encoding` 可省略，或为单个 `identity`、`gzip`、`zstd`。每次独立编码，不使用外部字典或跨请求压缩状态。压缩前后各限 32 MiB；Host 还将 zstd 解码窗口限制在 32 MiB，多帧共享同一个解压后总量限制。
- 远端默认对至少 1,024 字节的原文尝试 zstd，未协商到 zstd 时尝试 gzip。只发更小的编码结果；无收益或压缩进程不可用时，在第一次发送前选择原文。已编码的请求保留原始字节和编码。同机请求默认不压缩。
- Host 拒绝损坏、截断、超限或无法识别的请求体，不调用厂商、不计入账本。即使 Host 刚刚回退到旧版本，Connector 也不得因解码失败或超时而重放已提交的模型请求。

### 接口

| 方法与路径 | 响应 |
| --- | --- |
| `GET /health` | `{"ok":true}` |
| `GET /v1/tools` | `unsaved` 及 `tools` 数组，按 Host 本地日期从早到晚返回近七天所有设备的汇总。每天含 `date`、`requests`，以及合计等于请求数的 `complete`、`partial`、`unavailable`、`unsupported`、`pending`、`untracked`。仅完整请求参与 `withTools`（至少一次发起）、`multiple`（至少两次发起）、`calls`（按工具分类的次数）、`models`（按模型 ID 的次数）。可选 `skills` 按当前可识别的 Skill 名称统计发起次数；可选 `skillNamesRecorded` 为采集到名称标记的次数，介于 `skills` 合计与 `calls.skill` 之间。缺少该字段时，客户端无法区分未采集名称与暂时无法恢复名称。`execute` 只计外层。旧版未采集计入 `untracked`，读取失败返回 503。 |
| `GET /v1/models` | `data` 列表，元素含唯一 `id`、`vendor`、相对协议 `path` 和可选的 `inputLimit`；顶层可选 `stale` 列出暂时无法更新目录的厂商 |
| `POST /v1/responses` | Responses 原协议 |
| `POST /v1/chat/completions` | Chat Completions 原协议 |
| `GET /v1/quota` | 按厂商分别返回 `status`（`ok`、`unavailable`、`unsupported`）和可选 `windows`。每项含 `name`、可选 `usedPercent` 和 `resetAt`（Unix 毫秒），或用 `name` 和十进制字符串 `balance` 表示货币余额 |
| `GET /v1/usage` | `today`、`unsaved` 和 `days[YYYY-MM-DD][vendor]`。Host 本地日期，每次调用最多记一次。`Calls`、`Failures`、`Interrupted`、`Measured`、`Input`、`Output`、`Cached` 和解压后请求 `Bytes` 均为整数。中断包含在失败内，缓存包含在输入内。可选响应头 `Turngate-Usage-Delta: today` 表示支持 `GET /v1/usage/today`，只返回当天的完整分组，跨日重新读取全量。 |
| `GET /v1/week`、`GET /v1/week/today` | 同一账本的最近七个本地自然日或仅今天，按日期和厂商返回上述字段及 `QPM`（完成分钟的调用峰值）、`TTFT`（成功流从 Host 接收到首段非空正文的毫秒中位数）、`TPS`（已计量成功流输出 Token 合计除以首段正文至完成的总秒数）。缺少指标返回 `null`，没有调用的日期为空对象。跨日重新获取七天。 |
| `GET /v1/week/chart` | 七个 Host 自然日的绘图摘要。`{today, days, unsaved}` 保持账本日期形状；`days[日期][厂商]` 的值仅为已计量 Token，未计量为 `null`，没有调用的日期为空对象。 |
| `GET /v1/week/vendor?date=YYYY-MM-DD&vendor=gpt&hours=6` | 所选日期及厂商的 `{tokens, metrics, medianQPM, buckets, unsaved}`。`metrics` 顺序为缓存命中率（百分数）、TPS、QPM 峰值、TTFT 中位数（毫秒）。QPM 中位数只统计有调用的分钟。`hours` 可为 `6`（默认）或 `24`；今天截至最近完成的 15 分钟边界，历史日期截至次日零点。`buckets` 按时间递增，每项为 `{start, end, metrics}`，边界是带 Host 偏移的 RFC 3339 时间，缺失值为 `null`。跨日窗口可含前一天。 |
| `GET /v1/week/models?date=YYYY-MM-DD&vendor=gpt` | 所选日期及厂商的 `{items, unattributed, unsaved}`。每项 `{id, tokens, metrics}` 为有已计量用量的基础模型，各速度档位合并。`metrics` 顺序同厂商接口，模型的 QPM 槽为 `null`；`unattributed` 为未归到模型的已计量 Token，没有记录时为 `null`。显示名称由客户端目录解析。 |

七日及当天响应可带顶层 `modelCache: true`。支持时厂商行可带 `modelCache: {models, unattributedInputTokens}`；`models[模型 ID]` 含 `inputTokens`、`cachedTokens`，按基础模型合计各速度档位。`models: null` 表示没有可归到模型的记录；厂商行缺少 `modelCache` 表示明细不可用。`unattributedInputTokens` 保留旧账本中未能归到模型的输入量。客户端用缓存读取 Token 除以输入 Token，零输入不计算命中率。旧客户端可忽略这些字段。

新的七日明细只接受最近七个 Host 自然日和已知厂商，参数无效返回 `400`，读失败返回 `503`。旧 Host 的 `/v1/week/chart` 返回 `404` 时，可回退 `/v1/week` 展示旧版日汇总。分时及按模型的 TPS、TTFT 仅依据有细分采样的记录；升级前只有日汇总的历史不会补算，缺少采样的指标为 `null`。厂商和模型明细独立读取，旧版 `/v1/week` 供已有客户端和 Agent 工具继续使用。

### 账本读取

远端 Connector 仅在读取完整 `GET /v1/usage` 且调用方明确接受 gzip 时，向 Host 发送 `Accept-Encoding: gzip`。Host 验证设备后，可对至少 4,096 字节的账本返回 `Content-Encoding: gzip`，并用 `Vary: Accept-Encoding` 标明协商方式。未协商、旧版和同机入口均可返回原文。模型响应、错误正文、额度和当日增量不参与压缩。

收到 `Turngate-Usage-Delta: today` 后，同一插件实例的日历、今日汇总和工具查询共享历史。`/v1/usage/today` 返回 `{today, unsaved, days: {[today]: {...}}}`；当天没有调用时，分组为空对象。每次用完整当天分组覆盖旧值。Host 日期变化或增量接口返回 404 时重读全量，其他读取错误按不可用处理。设备凭据被拒绝时清除历史。

### 模型发现

模型 ID 在所有套餐内唯一，匹配 `^[A-Za-z0-9_./:-]{1,128}$`。`vendor` 为 `gpt`、`glm` 或 `deepseek`；`path` 为 `/responses` 或 `/chat/completions`，相对于 `/v1`。`inputLimit` 为正整数，单位为 Token，取自 Codex 可见模型的常规输入窗口 `context_window`。缺少该字段时沿用客户端模型限制。

客户端只使用 Host 发布的基础路由。一个路由可对应多个选择器条目，例如 `gpt-6.2-astra-fast` 和 `gpt-6.2-astra-ultrafast` 都发送 `model: "gpt-6.2-astra"`，分别设置 `service_tier: "priority"` 和 `"ultrafast"`。Host 不解析选择器后缀。客户端不能用速度选项引入新的基础路由。

托管 Host 在发现请求中并行更新动态目录，共享 5 秒期限，结果缓存 30 秒。`stale` 是厂商名数组，例如 `["gpt"]`；对应厂商保留上次可用目录，尚未成功读取时使用当前配置的初始模型。成功返回的空目录会撤下该厂商的路由。`data` 始终是本次发布的完整列表，客户端无需合并旧响应。显式环境变量模式只发布配置的模型。

若首个模型 POST 先于发现请求到达，托管 Host 对尚未命中的模型 ID 先检查厂商和协议。只有已配置且协议匹配的请求才会加入同一次目录查询，沿用上述期限和缓存。查询结束后按同一版账号与目录选路。目标厂商目录不可用且没有已知路由时返回 503；目录确认不存在、厂商未配置或协议不匹配时返回 404。未提交的请求不计量，模型 POST 不重放。

托管 Host 的回环 HTTP 入口将经设备鉴权的 `GET /v1/models?configured=1` 作为本机 CLI 配置回执。它返回初始 `data`、入口进程号 `pid`、配置版本 `revision`（旧配置为空字符串）及累计加载尝试数 `reloads`，不访问厂商。平滑升级保留 `pid` 和 `reloads`。

支持升级的 Host 在上述已鉴权的回环请求中返回 `Turngate-Upgrade: worker-v1 <序号> <结果>`。序号从 0 开始，每次升级结束递增，结果依次表示初始状态 `initial`、拒绝 `rejected` 或已接管程序的 SHA-256 小写十六进制值。普通发现响应和远端 TLS 入口不包含这些管理字段或回执头。HTTP 请求不能触发切换。

### 模型请求与用量

GPT 强制 `store:false`，拒绝 `background:true` 和非空托管 `conversation`；Codex 另要求 `stream:true`，补充缺失的 `instructions` 并移除 `max_output_tokens`。流式 Chat Completions 设置 `stream_options.include_usage:true`。

仅对 Codex 订阅的模型请求，Host 将正文中符合 `^[A-Za-z0-9_.:-]{1,64}$` 的 `prompt_cache_key` 同时写入出站 `session-id` 和 `thread-id`，让同一会话的多轮请求使用一致的缓存路由。键缺失或不符合格式时省略这两个头。Host 不透传客户端会话头，不从提示词生成标识，不记录键值。是否命中以厂商返回的用量为准。

Host 命中模型路由后设置可选响应头 `Turngate-Model: <id>`，包括命中后返回的错误。值取自路由表。GPT 请求指定 `priority` 或 `ultrafast` 时，另用 `Turngate-Service-Tier` 标记请求的速度。Connector 只对本机已校验目录中识别出的标准 ID 和速度选项关联操作耗时，不向原生适配器转发这两个头。旧 Host 缺少这些头时仍可调用和统计耗时。

厂商成功响应显式声明 `text/event-stream` 时，Host 逐块转发并刷新。若 `Content-Type` 缺失或为空，且 Host 发往厂商的请求指定了 `Accept: text/event-stream`，Host 补上 `Content-Type: text/event-stream` 并以同样方式转发。显式 JSON 响应仍按完整响应体处理。两种方式都保持正文原字节。

未授权返回 401。模型和协议不匹配返回 404。Host 对不可解析或超限的请求返回 400；Connector 可提前返回 413 或 415。厂商 HTTP 错误保留 4xx/5xx 状态并丢弃原错误正文，Connector 将重定向和建立连接失败归为 502。HTTP 错误携带 `X-Should-Retry: false`，会话重试钩子也拒绝重试。传输中断后不补造成功事件。

部分额度查询失败不影响其他厂商。`Calls` 统计已尝试提交的模型请求，`Measured` 仅统计收到有效输入和输出用量的请求。重复的累计快照只结算一次。`unsaved` 为布尔值，指示日账本或分钟汇总仍有写入尚未确认成功。上游计费方式、套餐和模型分项只供 Host 本机报表使用，设备端用量与额度接口的字段保持不变。

`Failures` 和 `Measured` 可同时计入同一次调用。Chat 的 `finish_reason` 为 `network_error`、`insufficient_system_resource` 或 `aborted` 时计一次失败和中断；`content_filter`、`sensitive` 或 `model_context_window_exceeded` 计一次失败。`length` 表示达到生成限制，不单独计为失败。Host 继续读取后续用量帧，`[DONE]` 只标记传输完成。Responses 的失败、未完成和取消均计入失败，取消同时计入中断。
