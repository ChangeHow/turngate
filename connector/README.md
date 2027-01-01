# 使用方式

Turngate 为 OpenChamber 托管的 OpenCode V2 注册原生模型。侧栏展示调用历史、厂商额度和模型偏好，右上角可以导出运行日志。原生 Usage 只显示额度和余额。设备只需要一个扩展包。

在 OpenChamber ≥ 2.10.3 的 **Settings → Extensions** 中选择 Git 安装。要跟随最新版本，将 `#v0.2.22` 换成 `#latest`。也可[从本地文件夹安装构建产物](#运行要求与验证)。

```text
https://github.com/ChangeHow/turngate.git#v0.2.22
```

保留 URL 末尾的 tag，默认分支是源码。安装包已包含 macOS 和 Linux 的 ARM64、x86-64 压缩程序，按运行 OpenCode 的平台和架构自动选择。运行时无需安装 Go、npm 依赖或源码。固定版本不会自动跟随其他 tag。

1. 在家中 Host [为该设备签发 Key](../deploy/README.md#设备)。每台设备单独签发，方便日后吊销。
2. 启用已安装的 Turngate 扩展并批准 `opencodePlugin` 和 `service`。
3. 打开 Turngate → **Plugin options**，填写下表两项。请勿填入 OpenAI、GLM 或 DeepSeek 凭据。
4. 保存后，当前源码版的模型选择器会在 **Turngate** 下列出 Host 发布且本机未隐藏的所有模型。打开侧栏 **Turngate** 管理模型，或在 **Settings → Usage** 选择 Turngate 查看明细。

| 字段 | 远端设备 | OpenCode 与 Host 在同一台机器 |
| --- | --- | --- |
| **Gateway domain** (`gatewayURL`) | 例如 `relay.example.com` | `local` |
| **API Key** (`apiKey`，保密字段) | `turngate devices add` 交付的完整一行，包括句点和后缀 | `turngate devices add --local` 交付的密钥或现有的本机静态密钥 |

远端默认使用 TCP 9175。仅当部署使用其他数据端口时，在域名后加 `:端口`。插件从 Key 中读取 Host 的专用公开 CA 证书，在发送凭据前验证 TLS 1.3 和 `host.<网关域名>`。无需下载证书、指定路径或设置压缩参数。连接失败或缺少配置时不会回退到明文直连。`local` 显式选择固定回环地址 `http://127.0.0.1:9173/v1`。

两种模式都在插件进程内绑定 `127.0.0.1` 随机端口。模型发现、Usage 和原生适配器共享该监听。修改 Plugin options 或 OpenCode 的插件列表可能触发插件重载。从 `v0.2.9` 起，旧实例卸载时立即停止接收新请求并撤销临时令牌。只要 OpenCode 进程仍在运行，已通过鉴权的请求就可以继续到完成、主动取消或超时。从旧版升级前，请等正在生成的回复结束。

OpenChamber 启动时先显示同一网关和设备密钥上次获取的模型，再在后台读取完整目录，按变化增删模型。插件在私有数据目录缓存厂商、协议路径、基础模型 ID 和输入上限。速度档位和显示偏好在本机重新应用。首次读取超时会自动重试，正常连接后每分钟更新。网络故障时保留已有列表；Host 仍逐次鉴权，目录请求返回 401 或 403 时清空对应列表和缓存。

要让 CLI 和 Web 看见同一批模型及会话，在 CLI 用 [`opencode --server <URL>`](https://opencode.ai/docs/cli#background-service) 指向同一个 OpenChamber 托管服务入口，并选择相同工作目录。使用该入口原有的访问控制。单独启动的 OpenCode 进程不会自动获得此扩展的配对密钥。

## 升级到单一分组

- `v0.2.1` 及更早版本按厂商分组。升级后，固定模型配置中的 `turngate-gpt/`、`turngate-glm/`、`turngate-deepseek/` 都改用 `turngate/`，后面的模型 ID 保持不变。例如 `turngate-gpt/gpt-5.4` 改为 `turngate/gpt-5.4`。旧会话或收藏若仍引用旧分组，需重新选择模型。扩展保留按模型 ID 保存的隐藏、别名和上下文偏好。
- 从 `v0.1.0` 升级时，先按[部署说明](../deploy/README.md#设备)准备 Host 和新 Key，再安装新版并填写两项。旧远端 Key 缺少证书信息。确认模型加载后在 Host 吊销旧授权。
- 模型范围由 Host 的[托管模型目录](../deploy/README.md#托管模型目录)或自行部署的白名单决定。OpenCode 内置模板只补充能力和档位。新增厂商后点「概览」顶部的刷新按钮即可读取新目录，其他已打开的工作区也会在后台更新。部分厂商暂时不可用时，侧栏会提示沿用已有模型。

# 原生 Usage

在 **Settings → Usage → Turngate** 勾选「在工作状态面板中显示」。手动展开「用量」和 Turngate，按 GLM、GPT、DeepSeek 的固定顺序查看额度。切换对话或模型时列表不变。剩余或已用比例、重置时刻或倒计时沿用 OpenChamber 的设置。

只列出厂商提供的有效窗口，`0%` 和重置时间会保留。人民币余额按原始精度展示，例如 `¥12 840.75`。当所有厂商都没返回可用额度时，扩展清空额度行，OpenChamber 可能仍显示空状态。网关连接失败时，宿主可能保留上次读数并提示刷新失败。

# Agent 工具

可直接说「查一下 Turngate 本周用了多少」「还剩多少额度」或「最近用了哪些 Skill」。工具支持 Code Mode，默认不固定；按名称搜索即可。结果是 JSON，可先解析再挑选需要的字段。

历史查询返回 `{items, page}`，从最新日期开始，默认 7 条、最多 30 条。需要继续时，把 `page.nextOffset` 作为下次的 `offset`；`nextOffset: null` 表示没有下一页，`items: null` 表示数据不可用。支持用 `limit` 缩小单页。

- `turngate_refresh_models` 刷新当前工作区的模型列表。若使用缓存，请留意 `warning`。
- `turngate_get_today_usage` 只查询 Host 当日汇总和未落盘标记，不等待厂商额度。支持当日接口的 Host 不需要传输历史账本；旧 Host 在当日接口返回 404 时才回退。`today: null` 表示暂时无法读取。
- `turngate_get_usage` 保留合并查询，适合同时需要当日汇总和各厂商额度时。`quotaPending: true` 表示先返回当日汇总，额度还在查询。
- `turngate_get_weekly_usage` 返回最近七个 Host 自然日的用量，按厂商列出已计量 Token 和四项指标：缓存命中率（%）、输出速度（Token/秒）、每分钟完成调用峰值、首段正文等待时间中位数（毫秒）。
  传 `{breakdown: "models"}` 查看按日和基础模型分页的缓存命中率（Fast 等档位合并），同时返回输入和缓存读取 Token。`cacheHitPercent: null` 表示没有输入可计算；`coverageGaps` 标出无法归到模型的输入量，`items: null` 表示 Host 尚不支持或读取失败。
- `turngate_get_quotas` 单独查询厂商额度，包含已用百分比、重置时间（Unix 毫秒）、余额及各厂商状态。有近期快照时返回 `ageMs`，否则默认最多等 1.5 秒；`pending: true` 表示查询仍在进行，可稍后再读。传 `{fresh: true}` 可等待实时结果。`available: false` 表示 Host 额度快照未读到。
- `turngate_get_daily_activity` 返回侧栏同款调用日历（最多 53 周）及当日汇总。`known: false` 表示该日缺数据，不能当作零调用。
- `turngate_get_activity` 返回所有设备近七天的 Agent 活动。默认返回按日的采集覆盖；传 `breakdown: "tools"`、`"models"` 或 `"skills"` 可分页查询对应的分类计数。

## 子代理和新会话

从 `v0.2.11` 起，插件在使用 Turngate 模型的会话中注入选模提示。调用 `subagent`、OpenCode 的 `opencode.session.create` 或 OpenChamber 的 `session.create` 时，插件在新会话初始化前设置它的模型。Lead、`ownWork` 和后续嵌套创建都按同一规则处理，原有的模型审批和嵌套深度限制仍然生效。

- 指定模型时，插件保留模型 ID、速度和推理档位，换用 `turngate/` 前缀。例如 `openai/gpt-6.1-terra-fast#high` 映射为 `turngate/gpt-6.1-terra-fast#high`。指定的模型或档位不可用时，由创建工具报错。
- 只指定 Agent 时，插件读取它当前生效的 OpenCode 配置，匹配 Turngate 目录中的同名聊天模型，保留可用的档位。未指定 Agent、Agent 未绑定模型或找不到对应模型时，继承当前会话的模型。子代理不会自动继承父会话的 Persistent 模式。

用同一个 Agent 续用已有子代理时，省略 `model` 会保留该子代理原来的选择。插件不改写 `opencode.json` 或工作区共享的 Agent 配置，同目录的非 Turngate 会话沿用原有选模规则。

独立 OpenCode 2.6.7 已验证两层子代理和两层独立会话。2.5.1 未提供 `opencode.session.create`，内置 `general` 也默认禁止继续创建子代理。插件保留这些限制。

# 侧栏

桌面端可在会话列表上方选择 **Pages → Turngate** 全屏打开侧栏页面。从 Connector `v0.2.7` 起，手机端也支持侧栏和 Pages。在会话列表的「更多」菜单中选择 **Turngate** 即可全屏打开。两个入口共用模型偏好和用量数据。

默认打开「概览」。顶部刷新按钮只更新当前 Tab，概览刷新包含模型目录。首次切入其他 Tab 时读取数据，切回时复用缓存。可见时每 30 秒刷新统计，每 5 分钟刷新额度，隐藏时暂停。七日用量和 Agent 活动刷新失败时保留上次结果，可点提示中的「重试」。

当前源码版在同一工作区重新打开概览时，可复用 30 秒内的统计和额度。下一次自动刷新会扣除读数已有的时间。同一 OpenCode 进程内，使用相同配对的任一工作区结束模型请求或收到网关拒绝访问的响应后，重新打开概览会再查。其他设备或进程的调用可能稍后显示。点顶部刷新和打开原生 Usage 可直接向 Host 查询；Agent 的调用日历和额度查询可复用近期读数。

- **每日调用**：按 Host 日期展示，按宽度自动选择周数（最多 53 周，最少 12 周），格子尽量保持约 15px，悬停可查看当天调用和 Token。记录开始前的日期显示「暂无数据」；有记录后没有调用的日期显示 0 次。当天有调用但全部缺少用量时显示「Token 未计量」。
- **七日用量**：点柱选日，在图下切换有已计量用量的厂商。厂商指标、15 分钟趋势与模型明细独立显示；趋势可查看 6 或 24 小时，缺失时段不连线。模型按已计量 Token 排序，显示目录中的模型名称。旧 Host 可显示日汇总；没有采集到的性能指标显示「—」。
- **Agent 活动**：两张堆叠图展示同一 Host 所有设备近七天的工具调用和 Skill 分布。打开时默认选中今天并显示当天明细。点任一日期同步查看当天，再点返回七天。点图例高亮对应类别。只统计完整采集的模型发起次数，包含 Skill，`execute` 仅计外层。未识别名称的 Skill 归入「未分类」。Host 重启后，同一 Skill 再次调用时可恢复其已有分类计数。
- **厂商额度**：按厂商分卡，窗口多时使用宽卡。GPT 只返回周额度时只显示「每周剩余」。额度耗尽显示 `0%`，查询失败和不支持查询各有提示。侧栏和原生 Usage 均隐藏 GLM MCP。DeepSeek 显示厂商返回的账户余额和币种。
- **今日统计**：标题只显示指标名，主数值显示调用次数、Token 总数（次行显示输入输出明细）、缓存命中率（次行显示缓存读取 Token）和已计量调用（次行显示总调用数）。缓存命中率按所有设备已记录的缓存读取 Token 除以已计量输入 Token 计算，缓存已包含在输入中。厂商可能省略缓存字段，比例可能偏低；没有输入或没有记录到命中时显示「—」。未计量调用不会补算，Host 有未落盘计数时显示提示。
- **可用模型**：点击厂商标题可折叠或展开该组。重新打开侧栏或全屏页面时，各组保留上次的状态。支持设备存储的 OpenChamber 会在本机记住状态，旧版按实例保存。折叠不影响模型在选择器中的可见性。
  - 列表用 K、M、B 缩写上下文和输出上限，例如 `1,048,576` 显示为 `1.049M`。点铅笔可查看精确值、修改显示名称或收紧上下文上限。上限须在原模型的输出上限和上下文上限之间。
  - 恢复默认会清除名称和上下文覆盖；眼睛按钮单独控制选择器可见性。模型设置只影响本设备上的工作区，原始模型 ID、品牌、路由和历史统计保持不变。

## 导出日志

点击右上角「导出日志」，按按钮旁显示的路径取回 `Turngate-*.log`。文件写入**运行 OpenChamber 服务的主机**的 `~/Downloads/`，权限 `0600`。远程打开 Web 时也保存在该主机上。导出的文件由用户保管，不会自动上传或随运行日志过期。

扩展由后台线程分批写入本机数据目录的 `runtime.sqlite`，按分钟汇总，跨工作区和重启保留最近 72 小时。模型请求不等待写盘。队列已满、数据库忙或进程异常退出时可能缺少记录；后续写入恢复时，`operation=storage result=dropped` 表示已知的丢弃数量。时间为 UTC，表示本组最后一次观测。排查时可按 `instance` 和时间查找：

- `inventory`：按选择器条目统计可见数、总数和模型列表，包含 Fast 和 Ultrafast。`~` 表示本机隐藏，未识别的自定义 ID 显示为 `custom`。
- `refresh`、`hide`、`edit`、`quotas` 等：操作结果、次数及平均和最大耗时。即使 `http=200`，`result=fallback` 也表示沿用已有数据，`partial` 表示只拿到部分厂商额度，`unavailable` 表示数据不可用。`operation=storage result=dropped` 表示有记录未能写入。
- `responses`、`chat`：HTTP 状态、总耗时和收到响应头的耗时（毫秒）。仅对新 Host 命中且在本机目录中识别的标准模型标出 ID，匹配到速度选项时带有对应后缀。响应头耗时与首个生成 Token 的时间可能不同。`client_closed` 表示客户端在 HTTP 响应结束前关闭了读取端，正常读到流式结束事件也可能触发。判断生成是否失败时请结合会话结果和 Host 统计。
- `operation=shutdown result=draining`：插件卸载时还有模型请求。用同一 `instance` 查找 `operation=drain` 查看这些请求的最终结果；它们已经包含在 `responses` 或 `chat` 中。`shutdown result=ok` 表示旧实例已释放传输资源。

运行日志不含对话、工具参数、附件、请求头、密钥、工作区路径、别名、余额或上游错误原文。分享前请检查文件内容。

# 客户端兼容层

Host 的 `GET /v1/models` 统一返回模型 ID、厂商和原生协议路径。[公共目录](src/compat/catalog.ts)校验并按厂商分组，`forClient()` 只把客户端支持的协议交给对应的 `ClientAdapter`。例如只支持 Responses 的客户端会得到 GPT 模型。新增客户端可以复用这份目录，在各自的适配器内生成客户端所需的配置。

当前实现了 [OpenCode 适配器](src/compat/opencode.ts)，供 OpenCode CLI 和 OpenChamber 共用。Codex CLI 和 agy 尚未接入。Host 的 Codex 订阅是 GPT 的一种上游凭据，与客户端支持范围独立。

## 模型族与推理档位

每次 OpenCode 重新加载模型目录时，Connector 从同厂商、同 ID 的聊天模型读取 `family`、名称、发布时间、上下文与输出限制、输入输出和工具能力。GLM 优先使用智谱或 Z.ai 的 Coding Plan 模板。设备无需登录厂商，修改显示名称也不会改变匹配结果。

**模型数按可选项计算。** GPT 基础模型在 OpenCode 模板中有匹配的 Fast 或 Ultrafast 时，选择器和侧栏会单独列出。三者可以分别隐藏、改名或收紧上下文。以 `gpt-6.2-astra` 为例，选择 Fast 时仍向 Host 发送 `gpt-6.2-astra`，附带 `service_tier: "priority"`；Ultrafast 使用 `"ultrafast"`。没有对应速度模板时只列出已有选项。实际可用性和计费以厂商账号为准。

托管 Host 发现的 Codex 输入上限会收紧本机模板的默认值。例如，输入 272K 加输出 128K 时显示 400K 上下文，输入 500K 加输出 128K 时显示 628K。不会自动启用扩展窗口。

推理档位来自模板的 [`variants`](https://opencode.ai/docs/models#variants)，顺序跟随目录。档位名称可以与推理强度不同，例如 `deep` 可对应 `reasoningEffort: "high"`。若本机已有活动的同名厂商模型，插件在 OpenCode 合并配置后同步其可识别的推理选项。只有仍在列表中的档位才会作为 `experimental.defaultVariant` 提供给客户端。同步只保留推理强度、摘要、加密推理内容选项和思考开关，连接地址、凭据、请求头和其他请求覆盖项均不从模板复制。

- GPT 使用 Responses 的 `reasoning.effort`，按目录设置自动摘要和加密推理内容。Host 强制 `store: false`。
- **Persistent**：从 Connector `v0.2.5` 起，搭配 [OpenCode 2.6.7](https://github.com/anomalyco/opencode/releases/tag/v2.6.7) 及以上版本可使用跨 Provider 的原生会话模式。GPT-6.3 Astra 普通版和 Fast 分别从对应目录项读取 `id: "persistent"` 与 `reasoningEffort: "disabled"`，由 OpenCode 添加会话提醒和时间预算。Fast 仍发送 `service_tier: "priority"`。旧版 OpenCode 或缺少该预设的模板不显示此档。
- GLM 和 DeepSeek 使用 Chat Completions 的 `max_tokens` 和 `reasoning_content`。开启思考时按档位发送 `reasoning_effort` 和 `thinking.type: "enabled"`。GLM-5.4 还发送 `clear_thinking: false`，保留多轮思考上下文。DeepSeek Flash 的 `none` 发送 `thinking.type: "disabled"`，省略 `reasoning_effort`。

找不到匹配模板时，模型族留空，默认上下文 32,768、输出 8,192，支持文本和工具。此时仅 `glm-5.4` 和 `deepseek-flash` 保留 `low`、`high`、`max` 三档。匹配的模板没有档位时列表保持为空。目录中的限制和档位不代表真实账号一定可用。

# 协议与数据边界

- GPT 使用原生 `@opencode/ai/providers/openai/responses` adapter；GLM、DeepSeek 使用原生 `@opencode/ai/providers/openai-compatible` Chat Completions adapter。请求中的 `model` 使用 Host 发布的基础 ID。Provider 显式使用 HTTP，关闭适配器层压缩。
- 远端对至少 1,024 字节的未压缩请求使用随包 Go 程序，按[模型发现结果](../protocol/README.md#请求体编码)优先使用 zstd，旧 Host 使用 gzip。zstd 在 128 KiB 以下用最快档，从 128 KiB 起增加压缩强度，窗口随请求大小调整。只采用更小的结果，不跨请求共享字典。压缩进程不可用时发原文，TLS 校验不变。模型 POST 只发送一次。
- 模型发现和 Usage 读取 `GET /v1/models`、`GET /v1/quota`、`GET /v1/usage`。模型请求走 `POST /v1/responses` 或 `POST /v1/chat/completions`。Connector 不直接访问厂商，禁止重定向和模型 POST 重试。
- `/v1/quota` 使用统一结构：每个厂商为 `{status, windows}`，`status` 是 `ok`、`unsupported` 或 `unavailable`；窗口使用 `name`、可选 `usedPercent`、可选毫秒 `resetAt`、可选字符串 `balance`。窗口名不限于 `5h`、`weekly` 或货币名。
- `/v1/usage` 使用 Host 的 `{today, unsaved, days}` 和大写 `Calls`、`Failures`、`Interrupted`、`Measured`、`Input`、`Output`、`Cached`、`Bytes`。日历和今日汇总包含所有设备的调用。
- 调用日历读取 `/v1/usage`，Agent 的当日汇总优先读取 `/v1/usage/today`，七日用量使用 `/v1/week`，Agent 活动使用 `/v1/tools`。较大的历史账本可通过 gzip 传输。支持[增量读取](../protocol/README.md#账本读取)时，同一插件实例只更新当天，跨日重读。额度和模型目录独立读取，同一插件实例合并进行中的同类统计请求。原生 SDK 最多接受 32 个窗口；超出时为每家有数据的厂商至少保留一行，并标注截断。
- 配对密钥只通过 OpenChamber 的 secret option 交付给插件。不要把它填进 OpenCode 的 Provider settings、原生 integration key 或明文配置。原生适配器使用随机环境变量引用临时令牌，令牌仅允许该实例的模型 POST，不能读取用量或访问 Host。Shell 创建钩子移除这些临时变量，卸载时插件清除自己的变量。
- 扩展不保存用量、提示词、输出、工具参数或上游错误。宿主数据目录内的扩展登记只含私有 IPC socket 的位置，`models.json` 只含模型偏好，均使用 `0600` 权限。

原生 Usage 使用 `ext-turngate-connector`，manifest 中 `quota.providers` 为空数组，避免要求设备登录厂商。受宿主认证保护的 service 提供 `/health`、`/quota` 和侧栏的 `/status`、`/refresh`、`/edit`、`/activity`、`/today`、`/quotas`、`/export`，不接收模型请求。`/export` 直接写文件，仅返回保存路径。其余业务请求通过权限为 `0600` 的 Unix socket 调用插件；socket 所在随机临时目录为 `0700`。每个工作区分别登记套接字，关闭其中一个不会停用其他工作区。只有插件读取 secret option，service 不转发宿主请求中的 credentials 集合。

# 运行要求与验证

需要 Node.js 24.14 或以上，以及支持 V2 插件、Plugin options 和 quota service 的 OpenChamber 内置 OpenCode。当前 IPC 面向 macOS/Linux，不支持 Windows。

从仓库根目录构建本机版本并运行合成验证：

```sh
npm --prefix connector ci --ignore-scripts
npm --prefix connector run build
npm --prefix connector test
```

构建需要 Go 1.27.5、Node.js ≥ 24.14 和 npm。开发时可通过本地文件夹安装整个 **`connector/dist/`**。本机版的 `turngate-compress` 须保留执行权限。通过 `GOOS=linux GOARCH=amd64 npm --prefix connector run build` 可以改为生成 Linux x86-64 版本；本机联测前重新构建本机版本。

发布时在干净的源码目录执行 `npm --prefix connector run build:release`，将新建的 `connector/release/` **内容**作为对应 `v<package.json 版本>` tag 的根目录。目录已存在时构建会停止，避免混入旧文件。保留 `bin/` 中四个程序的执行权限和 `THIRD_PARTY_NOTICES`。

已有 OpenChamber 源码及其依赖时，可以同时使用真实 SDK 验证 manifest 和 quota 响应，无需安装其他依赖：

```sh
OPENCHAMBER_SDK_ROOT=/path/to/openchamber/packages/sdk npm --prefix connector test
OPENCHAMBER_WEB_ROOT=/path/to/openchamber/packages/web make check-web
TURNGATE_CONNECTOR_TAG=v0.2.22 OPENCHAMBER_WEB_ROOT=/path/to/openchamber/packages/web make check-web
```

最后一条命令会在隔离实例中从 GitHub 安装该 tag，检查安装来源、版本和真实 zstd 请求。模型上游仍为本机合成服务。

SDK 校验通过 Bun 读取该源码目录的实际 manifest/Usage schema，以及同一 checkout 的 `packages/web/node_modules/@opencode/schema` 的 Provider/Model schema；需已有 OpenChamber 开发依赖。不提供路径时，此项明确跳过。

`check-web` 还需要同一 checkout 已构建的 Web 静态资源。默认用该 checkout 的依赖构建托管 OpenCode；也可将 `OPENCHAMBER_BUNDLED_OPENCODE_SERVER_DIR` 指向已有的 `opencode-server/`，测试会复制到临时目录再启动。它创建临时 HOME、XDG、文件 vault 和工作区，只监听回环地址。测试进程优先解析同一 checkout 的 SDK 源码，并跳过宿主启动时附带的两个创作 Skill；不改宿主源码或日常配置。测试结束时关闭进程并移除临时目录。

`v0.1.0` 已用 OpenChamber Web 2.11.0、托管 OpenCode 2.6.4 和合成上游验证安装后的 zstd 请求、三家模型生成、四个并发会话、原生 Usage、限额拒绝、重新配对、Relay 重连后原会话的工具回合和撤权。另行使用真实 GLM、DeepSeek 完成长对话及界面检查。详见[验收记录](../bench/README.md)。

# 更新厂商品牌图标

日常构建直接内嵌 [预渲染的 SVG](brands/icons.json)，不需要访问图标服务。仅在更新图标时，从仓库根目录执行：

```sh
npm --prefix connector/brands ci --ignore-scripts
npm --prefix connector/brands run render
npm --prefix connector run build
```

[生成脚本](brands/render.mjs)使用独立锁定的 React 19 和 `@lobehub/icons`，同时更新 SVG 与许可。侧栏继续使用 React 18。额度卡片的图标为 17px，模型行的图标为 16px。

# 来源与许可

- [OpenChamber SDK 扩展文档](https://github.com/openchamber/openchamber/blob/main/packages/sdk/DOCUMENTATION.md)：安装来源、版本与扩展能力。
- [Magpie Connector 1.3.1 的页面组件](https://github.com/ChangeHow/magpie-connector/tree/332bc68504821636859ab72ac8f684ba08936828/page)：沿用页面、热力图、额度条、模型编辑交互和样式，改接 Turngate 数据并替换品牌。保留 [MIT 许可](LICENSE.magpie)。
- [Turngate 图标](turngate.svg)：侧栏和 Provider 共用单色双翼球线稿，小尺寸下简化细节。
- [LobeHub Icons](https://github.com/lobehub/lobe-icons)：GPT、GLM、DeepSeek 分别使用 OpenAI Mono、ZAI Mono 和 DeepSeek Color。保留 [MIT 许可](brands/LICENSE)。
- [Lucide](https://lucide.dev/)：刷新、编辑和显示或隐藏模型的操作图标。构建产物的 `THIRD_PARTY_NOTICES` 附带页面、图标和 Go 压缩程序相关许可。
- [OpenCode CLI](https://opencode.ai/docs/cli#background-service)、[Models](https://opencode.ai/docs/models) 和[服务端插件 API](https://opencode.ai/docs/build/plugins/server#models)：连接已有服务、模型目录与推理档位。
- [OpenCode 2.6.7 发布说明](https://github.com/anomalyco/opencode/releases/tag/v2.6.7) 和 [变更 #74258](https://github.com/anomalyco/opencode/pull/74258)：Persistent 会话钩子支持其他 Provider。
- [智谱 GLM-5.4](https://docs.bigmodel.cn/cn/guide/models/glm-5.4.md) 与 [DeepSeek 思考模式](https://api-docs.deepseek.com/guides/thinking_mode)：原生思考参数。
