# 使用方式

Turngate 为 OpenChamber 托管的 OpenCode V2 注册原生模型。侧栏展示调用历史、厂商额度、模型偏好和诊断。原生 Usage 只显示额度和余额。设备只需要一个扩展包。

在 OpenChamber ≥ 2.10.3 的 **Settings → Extensions** 中选择 Git 安装：

```text
https://github.com/ChangeHow/turngate.git#v0.2.1
```

保留 URL 末尾的 tag，默认分支是源码。安装包已包含 macOS 和 Linux 的 ARM64、x86-64 压缩程序，按运行 OpenCode 的平台和架构自动选择。运行时无需安装 Go、npm 依赖或源码。固定版本不会自动跟随其他 tag。

1. 在家中 Host [为该设备签发 Key](../deploy/README.md#设备)。每台设备单独签发，方便日后吊销。
2. 启用已安装的 Turngate 扩展并批准 `opencodePlugin` 和 `service`。
3. 打开 Turngate → **Plugin options**，填写下表两项。请勿填入 OpenAI、GLM 或 DeepSeek 凭据。
4. 保存后，模型选择器会出现 **Turngate GPT**、**Turngate GLM**、**Turngate DeepSeek** 中已配置的模型。打开侧栏 **Turngate** 管理模型，或在 **Settings → Usage** 选择 Turngate 查看明细。

| 字段 | 远端设备 | OpenCode 与 Host 在同一台机器 |
| --- | --- | --- |
| **Gateway domain** (`gatewayURL`) | 例如 `relay.example.com` | `local` |
| **API Key** (`apiKey`，保密字段) | `turngate devices add` 交付的完整一行，包括句点和后缀 | `turngate devices add --local` 交付的密钥或现有的本机静态密钥 |

远端默认使用 TCP 9175。仅当部署使用其他数据端口时，在域名后加 `:端口`。插件从 Key 中读取 Host 的专用公开 CA 证书，在发送凭据前验证 TLS 1.3 和 `host.<网关域名>`。无需下载证书、指定路径或设置压缩参数。连接失败或缺少配置时不会回退到明文直连。`local` 显式选择固定回环地址 `http://127.0.0.1:9173/v1`。

从 `v0.1.0` 升级时，先按[部署说明](../deploy/README.md#设备)准备 Host 和新 Key，再安装新版并填写两项。旧远端 Key 缺少证书信息。确认模型加载后在 Host 吊销旧授权。

两种模式都在插件进程内绑定 `127.0.0.1` 随机端口。模型发现、Usage 和原生适配器共享该监听。插件卸载或初始化失败时关闭传输和 IPC。模型列表每分钟刷新；401/403 会清空模型，暂时网络故障保留上次列表。修改 Plugin options 由宿主重新加载插件，无需手动改 OpenCode 配置。

要让 CLI 和 Web 看见同一批模型及会话，在 CLI 用 [`opencode --server <URL>`](https://opencode.ai/docs/cli#background-service) 指向同一个 OpenChamber 托管服务入口，并选择相同工作目录。使用该入口原有的访问控制。单独启动的 OpenCode 进程不会自动获得此扩展的配对密钥。

# 原生 Usage

在 **Settings → Usage → Turngate** 勾选「在工作状态面板中显示」。手动展开「用量」和 Turngate，按 GLM、GPT、DeepSeek 的固定顺序查看额度。切换对话或模型时列表不变。剩余或已用比例、重置时刻或倒计时沿用 OpenChamber 的设置。

只列出厂商提供的有效窗口，`0%` 和重置时间会保留。人民币余额按原始精度展示，例如 `¥12 840.75`。当所有厂商都没返回可用额度时，扩展清空额度行，OpenChamber 可能仍显示空状态。网关连接失败时，宿主可能保留上次读数并提示刷新失败。

# 侧栏

- **每日调用**：按 Host 的日期展示近 53 周，从周日开始。记录开始前的日期显示「暂无数据」；有记录后没有调用的日期显示 0 次。某天缺少完整计量时隐藏该日的 Token 总数。单独刷新热力图只读账本。
- **厂商额度**：按厂商分卡，窗口多时使用宽卡。GPT 只返回周额度时只显示「每周剩余」。额度耗尽显示 `0%`，查询失败和不支持查询各有提示。侧栏和原生 Usage 均隐藏 GLM MCP。DeepSeek 显示厂商返回的账户余额和币种。
- **今日统计**：四项分别是调用次数、输入与输出 Token、缓存读取和已计量调用。数据来自经过 Host 的所有设备，缓存已包含在输入中。未计量调用不会补算，Host 有未落盘计数时显示提示。这里的数字不能代表整个厂商账号的历史用量。
- **可用模型**：列表用 K、M、B 缩写上下文和输出上限，例如 `1,048,576` 显示为 `1.049M`。点铅笔可查看精确值、修改显示名称或收紧上下文上限。上限须在原模型的输出上限和上下文上限之间。恢复默认会清除名称和上下文覆盖；眼睛按钮单独控制选择器可见性。设置只影响本设备上的工作区，原始模型 ID、品牌、路由和历史统计保持不变。

## 诊断与反馈

遇到问题后，在重启插件前展开侧栏底部的「诊断与反馈」。查看报告，点「复制并打开 Issue」，将报告粘贴到 [GitHub Issue](https://github.com/ChangeHow/turngate/issues/new)，补充复现步骤后自行提交。剪贴板不可用时可手动复制。Issue 公开可见，请勿粘贴密钥、私有地址或对话内容。

报告汇总本机仍在运行的工作区，包含版本、平台、实例数、固定事件分类、HTTP 状态、次数、平均和最大耗时及 UTC 时间。每个实例只在内存保留最多 64 组计数。报告不含请求头、密钥、对话、模型 ID、上游错误原文或工作区路径。插件不会自动提交，也不会把报告附到网址上。

# 客户端兼容层

Host 的 `GET /v1/models` 统一返回模型 ID、厂商和原生协议路径。[公共目录](src/compat/catalog.ts)校验并按厂商分组，`forClient()` 只把客户端支持的协议交给对应的 `ClientAdapter`。例如只支持 Responses 的客户端会得到 GPT 模型。新增客户端可以复用这份目录，在各自的适配器内生成客户端所需的配置。

当前实现了 [OpenCode 适配器](src/compat/opencode.ts)，供 OpenCode CLI 和 OpenChamber 共用。Codex CLI 和 agy 尚未接入。Host 的 Codex 订阅是 GPT 的一种上游凭据，与客户端支持范围独立。

## 模型族与推理档位

每次 OpenCode 重新加载模型目录时，Connector 从同厂商、同 ID 的聊天模型读取 `family`、名称、发布时间、上下文与输出限制、输入输出和工具能力。GLM 优先使用智谱 Coding Plan 模板。设备无需登录厂商，修改显示名称也不会改变匹配结果。

推理档位来自模板的 [`variants`](https://opencode.ai/docs/models#variants)，顺序跟随目录。档位名称可以与推理强度不同，例如 `deep` 可对应 `reasoningEffort: "high"`。若本机已有活动的同名厂商模型，插件在 OpenCode 合并配置后同步其可识别的推理选项。只有仍在列表中的档位才会作为 `experimental.defaultVariant` 提供给客户端。同步只保留推理强度、摘要、加密推理内容选项和思考开关，连接地址、凭据、请求头和其他请求覆盖项均不从模板复制。

- GPT 使用 Responses 的 `reasoning.effort`，按目录设置自动摘要和加密推理内容。Host 强制 `store: false`。
- GLM 和 DeepSeek 使用 Chat Completions 的 `max_tokens` 和 `reasoning_content`。开启思考时按档位发送 `reasoning_effort` 和 `thinking.type: "enabled"`。GLM-5.4 还发送 `clear_thinking: false`，保留多轮思考上下文。DeepSeek Flash 的 `none` 发送 `thinking.type: "disabled"`，省略 `reasoning_effort`。

找不到匹配模板时，模型族留空，默认上下文 32,768、输出 8,192，支持文本和工具。此时仅 `glm-5.4` 和 `deepseek-flash` 保留 `low`、`high`、`max` 三档。匹配的模板没有档位时列表保持为空。目录中的限制和档位不代表真实账号一定可用。

# 协议与数据边界

- GPT 使用原生 `@opencode/ai/providers/openai/responses` adapter；GLM、DeepSeek 使用原生 `@opencode/ai/providers/openai-compatible` Chat Completions adapter。模型 ID 原样传给 Host。Provider 显式使用 HTTP，关闭适配器层压缩。
- 远端对至少 1,024 字节的未压缩请求使用随包 Go 程序，按[模型发现结果](../protocol/README.md#请求体编码)优先使用 zstd，旧 Host 使用 gzip。zstd 在 128 KiB 以下用最快档，从 128 KiB 起增加压缩强度，窗口随请求大小调整。只采用更小的结果，不跨请求共享字典。压缩进程不可用时发原文，TLS 校验不变。模型 POST 只发送一次。
- 模型发现和 Usage 读取 `GET /v1/models`、`GET /v1/quota`、`GET /v1/usage`。模型请求走 `POST /v1/responses` 或 `POST /v1/chat/completions`。Connector 不直接访问厂商，禁止重定向和模型 POST 重试。
- `/v1/quota` 使用统一结构：每个厂商为 `{status, windows}`，`status` 是 `ok`、`unsupported` 或 `unavailable`；窗口使用 `name`、可选 `usedPercent`、可选毫秒 `resetAt`、可选字符串 `balance`。窗口名不限于 `5h`、`weekly` 或货币名。
- `/v1/usage` 使用 Host 的 `{today, unsaved, days}` 和大写 `Calls`、`Failures`、`Interrupted`、`Measured`、`Input`、`Output`、`Cached`、`Bytes`。日历和今日汇总包含所有设备的调用。
- 侧栏并行读取额度与账本，两者独立降级；原生 Usage 只请求 `/v1/quota`。同一插件实例合并正在进行的读取，不缓存已完成的账号响应。原生 SDK 最多接受 32 个窗口；超出时为每家有数据的厂商至少保留一行，并标注截断。
- 配对密钥只通过 OpenChamber 的 secret option 交付给插件。不要把它填进 OpenCode 的 Provider settings、原生 integration key 或明文配置。原生适配器使用随机环境变量引用临时令牌，令牌仅允许该实例的模型 POST，不能读取用量或访问 Host。Shell 创建钩子移除这些临时变量，卸载时插件清除自己的变量。
- 扩展不保存用量、提示词、输出、工具参数或上游错误。宿主数据目录内的扩展登记只含私有 IPC socket 的位置，`models.json` 只含模型偏好，均使用 `0600` 权限。

原生 Usage 使用 `ext-turngate-connector`，manifest 中 `quota.providers` 为空数组，避免要求设备登录厂商。受宿主认证保护的 service 提供 `/health`、`/quota` 和侧栏的 `/status`、`/refresh`、`/edit`、`/overview`、`/activity`、`/diagnostics`，不接收模型请求。它通过权限为 `0600` 的 Unix socket 调用插件；socket 所在随机临时目录为 `0700`。每个工作区分别登记套接字，关闭其中一个不会停用其他工作区。只有插件读取 secret option，service 不转发宿主请求中的 credentials 集合。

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
TURNGATE_CONNECTOR_TAG=v0.2.1 OPENCHAMBER_WEB_ROOT=/path/to/openchamber/packages/web make check-web
```

最后一条命令会在隔离实例中从 GitHub 安装该 tag，检查安装来源、版本和真实 zstd 请求。模型上游仍为本机合成服务。

SDK 校验通过 Bun 读取该源码目录的实际 manifest/Usage schema，以及同一 checkout 的 `packages/web/node_modules/@opencode/schema` 的 Provider/Model schema；需已有 OpenChamber 开发依赖。不提供路径时，此项明确跳过。

`check-web` 还需要同一 checkout 已构建的 Web 静态资源和可用的托管 OpenCode 构建依赖。它创建临时 HOME、XDG、文件 vault 和工作区，只监听回环地址。测试进程优先解析同一 checkout 的 SDK 源码，并跳过宿主启动时附带的两个创作 Skill；不改宿主源码或日常配置。测试结束时关闭进程并移除临时目录。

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
- [智谱 GLM-5.4](https://docs.bigmodel.cn/cn/guide/models/glm-5.4.md) 与 [DeepSeek 思考模式](https://api-docs.deepseek.com/guides/thinking_mode)：原生思考参数。
