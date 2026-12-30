# Turngate 个人模型网关

Turngate 把 GPT、GLM 和 DeepSeek 的调用出口、厂商凭据和用量账本放在家中主机。设备各持一把可撤销的配对密钥。OpenCode CLI 和 OpenChamber Web 可共用同一台托管 OpenCode Server。当前源码将 Host 可路由的原生模型合并到 **Turngate** 一组。侧栏的 53 周调用热力图、厂商额度、今日统计和模型列表可分别刷新。展开工作状态中的「用量」即可查看各家额度和余额。

```text
同机：OpenCode → Connector → 127.0.0.1:9173 → Host → 厂商
远端：OpenCode → Connector ── TLS 到 Host ──→ Relay ──→ Host → 厂商
                                            ↑            │
                                            └─ TLS 控制连接 ┘
```

远端模式由 Host 主动连接 Relay，家中无需开放入站端口。Relay 只能把连接交给已注册的 Host，无法解密模型 API。三端独立构建和发布。

| 组件 | 运行位置 | 交付物 |
| --- | --- | --- |
| [Connector](connector/README.md) | 运行 OpenCode 的设备 | `connector/dist/`，含 TypeScript 扩展、页面和本机 Go 压缩程序，无运行时 npm 依赖 |
| [Host](host/) | 家中主机 | `bin/turngate-host` 服务和 `bin/turngate` 本机管理命令，Go |
| [Relay](relay/) | 可选的自有服务器 | `bin/turngate-relay`，Go；Linux x86-64 用 `bin/turngate-relay-linux-amd64` |

# 在 OpenChamber 安装

Connector `0.2.7` 支持手机端 Side Panel 和 Pages。手机上可从会话列表的「更多」菜单选择 **Turngate** 全屏打开。搭配 OpenCode 2.6.7 及以上版本时，GPT-6.3 Astra 普通版和 Fast 均支持 [Persistent 档位](connector/README.md#模型族与推理档位)。从 `0.2.1` 或更早版本升级时，检查引用旧 Provider ID 的配置，详见[升级说明](connector/README.md#升级到单一分组)。

从 `0.2.8` 起，可直接让 Agent 刷新 Turngate 模型或查询今日用量和额度。

`0.2.9` 修复了 OpenCode 重载插件时中断在途请求的问题。首次从旧版升级前，请等正在生成的回复结束。

在 **Settings → Extensions** 选择从 Git 安装，粘贴完整地址。要跟随最新版本，将 `#v0.2.13` 换成 `#latest`。

```text
https://github.com/ChangeHow/turngate.git#v0.2.13
```

启用扩展，批准插件和服务权限，在 **Plugin options** 中填两项：

- **Gateway domain**：自己的网关域名，例如 `relay.example.com`。
- **API Key**：在家中 Host [为这台设备签发](deploy/README.md#设备)的完整 Key。整行粘贴，包含句点后的部分。

保存后自动加载可用模型，设备无需安装证书或登录厂商。管理设备、查看[用量和诊断](deploy/README.md#host-用量与诊断)都可在 Host 本机完成。详见[连接配置](connector/README.md#使用方式)。

在已配置[本机管理命令](deploy/README.md#本机管理命令)的 macOS Host 上，运行 `turngate auth login` 添加厂商，再用 `turngate devices add "Work MBP"` 领取设备 Key。新版托管 Host 选择「立即启用」即可热加载，已在生成的请求继续运行。旧试用入口首次迁移需重启一次。GPT 可选 **Codex Legacy** 订阅或 **OpenAI API Key** 按量计费。通过 SSH 使用订阅时，可直接运行 `turngate auth login gpt --headless`，在手机或另一台电脑上[完成设备码授权](deploy/README.md#gpt-登录)。

排查问题时，点新版 Turngate 侧栏右上角的[导出日志](connector/README.md#导出日志)，在运行 OpenChamber 的主机上获取近 72 小时的 `.log` 文件。

该 tag 的根目录是预构建扩展，支持 macOS 和 Linux 的 ARM64、x86-64。默认分支是三端源码。仓库和安装包不提供账号或共享网关。

# 无需厂商账号的验证

开发环境：Go 1.27.5、Node.js ≥ 24.14、npm、OpenSSL 3、POSIX shell 和 Make。Connector 的用量服务使用 Unix 域套接字，当前面向 macOS 和 Linux。从仓库根目录执行：

```sh
npm --prefix connector ci --ignore-scripts
make check
```

`make check` 对 Host、Relay 和 Connector 内的 Go 压缩程序执行 `go vet` 和竞态测试，构建并测试扩展，再用独立进程验证三端契约。只使用随机回环端口、临时证书和合成上游。未提供 `OPENCHAMBER_SDK_ROOT` 时会跳过真实 SDK 校验；真实 Web 联测另见 [Connector 验证](connector/README.md#运行要求与验证)。

按需单独构建：`make host`（含 CLI）、`make cli`、`make relay`、`make relay-linux-amd64` 或 `make connector`。`make all` 构建本机三端。复制扩展时保留 `turngate-compress` 的执行权限，目标平台和架构须匹配。测试用的 `fixture-host` 不得部署。

# 本机接入

1. 在 Host 设置 `GATEWAY_KEY_DIR`，指向权限为 `0700` 的独立目录，用 `./bin/turngate-host keys issue-local "设备名称"` [签发同机密钥](deploy/README.md#设备)。也支持原有的 `GATEWAY_KEYS` 静态列表，两者互斥。设备、厂商和 Relay 的密钥必须各自独立。
2. 直接用环境变量启动时，从下表选择至少一套凭据和对应的模型 ID。`*_MODELS` 是明确的白名单，按英文逗号分隔，ID 需在全部套餐中唯一。通过 `turngate auth` 管理的账号使用[托管模型目录](deploy/README.md#托管模型目录)。
3. 将 `USAGE_FILE` 指向独立、私有、持久且可写的绝对路径，运行 `./bin/turngate-host`。默认监听 `127.0.0.1:9173`。未设置 `RELAY_HOST` 时只提供本机 API。
4. 在 OpenChamber 安装 [Connector](connector/README.md)，将 **Gateway domain** 设为 `local`，在 **API Key** 填同机密钥。多台设备接入见[部署、证书与配对](deploy/README.md)。

| 接入方式 | Host 凭据 | 模型列表 | 协议与额度 |
| --- | --- | --- | --- |
| OpenAI API | `OPENAI_API_KEY` | `GPT_MODELS` | Responses，未提供订阅额度查询 |
| Codex 订阅 | `CODEX_ACCESS_TOKEN`，可选 `CODEX_ACCOUNT_ID` | `GPT_MODELS` | 流式 Responses，查询订阅窗口；优先于 OpenAI API key |
| 智谱国内站 | `GLM_API_KEY` | `GLM_MODELS` | Chat Completions，默认 `GLM_PLAN=coding`；`api` 切换按量端点，无套餐额度 |
| DeepSeek | `DEEPSEEK_API_KEY` | `DEEPSEEK_MODELS` | Chat Completions，查询账户货币余额 |

上表的 `CODEX_ACCESS_TOKEN` 是静态凭据，过期后需更新并重启 Host。通过 `turngate auth login` 登录的 Codex Legacy 由 Host 自动续期。订阅授权失败时不会自动改用按量 API。不要把密钥写入仓库、启动命令、日志或聊天。

接入真实订阅前先核对厂商允许的客户端和使用方式。智谱将 OpenCode 列为支持工具，同时限制套餐的使用范围。腾讯云对个人中继的答复只涉及 VPS 用途，不能替代厂商对自建网关的许可。详见[套餐使用边界](DESIGN.md#套餐使用边界)。

# 接口与统计

同机应用使用 `http://127.0.0.1:9173/v1` 和 `Authorization: Bearer <设备密钥>`。先读 `GET /v1/models`，按每个模型的 `path` 选择 `POST /v1/responses` 或 `POST /v1/chat/completions`。两个协议各自保留原生工具调用和流式事件。远端默认按请求独立压缩，优先用 Go zstd，旧 Host 使用 Go gzip。请求体解压前后各限 32 MiB，单次上游调用最长 15 分钟，后续回合可另建连接。

- `GET /health`：检查认证和到 Host 的连通性，不请求厂商。
- `GET /v1/quota`：逐家查询真实额度来源，分别返回可用、暂时失败或不支持。余额和百分比不从 token 估算。
- `GET /v1/usage`：所有设备按 Host 本地日期和厂商汇总。`Cached` 包含在 `Input` 内，`Interrupted` 包含在 `Failures` 内，`Calls - Measured` 为缺少完整 token 数据的次数。

在 Host 上用 `turngate usage --by provider` 区分订阅和按量 API。要看 Pro 100 在本次周额度窗口内经 Turngate 调用了哪些模型，先在侧栏刷新额度，再运行 `turngate usage --plan prolite --quota-week --by model`。报表单列账号共享额度和经本网关计量的 Token。速度档位、时间范围和缺失数据的口径见 [Host 用量与诊断](deploy/README.md#host-用量与诊断)。

日账本默认位于启动目录的 `.state/usage.json`，分钟汇总和最近一次 Codex 额度快照在旁边的 `usage.json.d/`。两者一起备份，只允许一个 Host 进程写入。`unsaved: true` 表示最新用量尚未确认落盘；修复写入条件后，下一次成功写入会补齐内存中的计数。此前重启可能丢失这些计数。

Turngate 不保存请求、响应、工具参数、附件、请求头或厂商错误正文。宿主的正常会话历史、凭据保险库及厂商自身的数据保留策略各自独立。GPT 请求强制 `store:false`，不接受后台任务或托管会话写入。详见[架构与边界](DESIGN.md)及[三端协议](protocol/README.md)。

# 试用范围

本轮只保留用量和额度查询优化。隔离客户端接入 `deepseek-flash` 时，30 秒内重开概览到数据齐全的中位耗时从 138 降至 15 毫秒。手动刷新或同一进程内有同配对的模型请求结束后会重新查询。详见[查询优化验收](bench/README.md#查询优化验收)、[每个会话的压缩成本](bench/README.md#每个会话的压缩成本)和[双会话尾延迟](bench/README.md#双会话尾延迟)。

已在隔离的 OpenChamber Web 与托管 OpenCode 上完成 `glm-5.4`（国内智谱 Coding Plan）和 `deepseek-flash`（按量 API）的真实 Max 长对话，对齐 14 次调用的输入、输出及缓存。另经公网 Relay 对照三家真实模型：Host 为 Codex 补齐会话头后，`gpt-6.1-terra` 的两次续接均命中 99.47%，三轮流式用量与账本一致。样本和限制见[缓存对照](bench/README.md#公网缓存对照)。

另用合成上游经腾讯云 3 Mbps VPS 测试 Go zstd。1.48 MB 的标准库源码压至约 358 KB。两轮短测中，单路连续提交、双路同步、四路同步在 2 秒内收到首个完整 SSE 事件的请求分别为 **16/19、9/22、0/12**。四路各错开 1 秒时为 12/12。该测量含 SSH 转发，不含厂商推理。详见[压缩配置、性能与验收](bench/README.md)。
