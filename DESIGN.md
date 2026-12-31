# 组件边界

Turngate 以家中 Host 为唯一模型调用出口。设备和家中主机在同一台机器时走回环 HTTP；其他设备通过自有 Relay 建立到 Host 的 TLS 连接。两种入口共用同一套路由、鉴权和账本。

```text
设备                              自有服务器                       家中
OpenCode 原生适配器
  │ 临时令牌，限模型 POST
  ▼
Connector ── TCP 数据端 ─────────→ Relay ←── TLS 1.3 + yamux ─── Host
  └────────────────── 设备密钥和模型 API 只在内层 TLS 传递 ────────┘  │
                                                                   ├─ HTTPS → 固定厂商端点
                                                                   └─ 私有日账本和分钟汇总
```

## Connector

`connector/src/plugin/` 管理 OpenCode V2 插件生命周期、模型发现、本机偏好和禁止重试。`transport.ts` 管理回环监听、凭据替换、连接池、TLS 和取消。`usage.ts` 为侧栏提供额度和账本，为原生 Usage 提供一组按 GLM、GPT、DeepSeek 排序的额度窗口。`service.ts` 通过私有 IPC 转发两处界面的请求，不代理模型调用。

设备密钥由 OpenChamber 的 secret option 交付给插件。原生适配器只收到临时环境变量名，变量里的随机令牌只可在该插件实例的回环端口提交模型请求。上送时 Connector 将它替换为设备密钥。这样可以避开会写入 OpenCode 数据库的原生 key 连接和会在 Provider API 中回显的明文设置。插件卸载后令牌和监听一起失效。

每个工作区独立注册套接字，关闭工作区只移除自身登记。读取模型、用量和编辑偏好时，Service 优先访问最近的登记，仅在文件或监听已消失时尝试其他工作区。手动刷新模型时，其余工作区也会在后台用各自的凭据更新目录。IPC 登记中只有套接字路径，权限 `0600`。同一设备上的模型别名、上下文上限和隐藏设置保存在私有 `models.json`，原子替换后由各工作区监听并重新加载。同一用户下的受信任宿主进程及其插件属于本机信任范围。

侧栏和 Pages 共用「概览」「七日用量」「Agent 活动」三个文字 Tab。面板内不重复 Tab 标题。顶部刷新只用图标，导出使用图标和文字，两者等高。窄屏热力图按行显示最近三周，宽屏保留 53 周。隐藏模型只影响选择器，历史调用仍计入总数。

面板首次可见时加载，隐藏时暂停统计轮询。顶部刷新和错误提示中的重试走当前面板的同一读取流程。热力图和今日统计共用账本，额度独立加载。同一插件实例合并进行中的同类读取；概览和七日用量各自缓存历史，按 Host 当天覆盖更新，跨日重读。Agent 活动由 Host 汇总所有设备的模型工具调用。Skill 名称只在 Host 内存中映射到分类摘要，落盘仅含按日聚合的摘要和次数；重启后再次观察到同名调用即可恢复该分类的展示。

新打开的概览允许复用同一插件实例 30 秒内的已落盘用量和有效额度，刷新间隔扣除读数年龄。为覆盖 Host 所在时区的午夜，不跨 UTC 的 15 分钟分界复用。手动刷新、自动轮询、工具和原生 Usage 只合并在途读取，结果可供下次打开概览使用。

OpenCode 会为不同工作区分别加载插件，发送模型请求和读取侧栏的工作区可能不同。[用量读取器](connector/src/usage.ts)按私有模型目录缓存路径区分配对，在同一运行环境内仅共享失效通知。模型请求结束时，同一配对下的各工作区停止复用旧读数和在途读取，旧响应不能覆盖新缓存。鉴权失败还会清除账本历史。实例卸载时取消订阅；已接收的模型请求仍会在结束时通知其余实例。

[运行日志](connector/src/diagnostics.ts)由本机插件实例和 Service 共享，保存在扩展私有目录的 `runtime.sqlite`。按分钟、随机实例 ID、操作、结果、HTTP 状态和脱敏后的模型标识汇总次数与延迟，启动、运行和导出时清理超过 72 小时的记录。模型列表只保留识别出的标准 ID 和可见性，其他名称用 `custom` 代替。模型请求只根据 Host 命中的路由与本机目录关联，无需检查请求正文。日志存储失败不阻断模型调用。用户点击导出时，Service 将汇总写到主机下载目录的私有文件，页面只接收路径。

### 客户端兼容层

Host 发布基础路由 `{id, vendor, path}`，已知 Codex 常规输入上限时附带 `inputLimit`。客户端差异集中在 Connector 的 [compat/](connector/src/compat/)：

1. [catalog()](connector/src/compat/catalog.ts) 校验厂商和协议的组合、模型 ID、重复项及配对密钥泄漏，按厂商分组。`forClient()` 根据 `ClientAdapter` 声明的原生协议筛选分组。缺少对应协议时跳过该组，不转换模型请求。
2. [openCode()](connector/src/compat/opencode.ts) 将所有可路由模型合并到 `turngate`，共用一个 Provider、认证和重试钩子。模型各自的 `package` 指定 Responses 或 Chat Completions 适配器。GPT 速度选项与基础模型共享上游 `modelID`，各自使用独立的选择器 `id`。仅在内置模板的 ID、路由和速度参数一致时注册 Fast 或 Ultrafast，显式路由优先。[registerProvider()](connector/src/plugin/models.ts) 按选择器 ID 应用本机显示名称、上下文上限和隐藏设置，绑定临时认证。OpenChamber 和 CLI 连接同一 Server 时复用这套注册。
3. OpenCode 2.6.4 先运行外部插件，再合并用户配置。首次注册可从未启用的内置模板读取能力。收到 `model.updated` 后，插件从已合并的活动目录中提取同厂商、同模型 ID 的推理选项。只比较允许的字段，忽略 Turngate 自身发布的模型，避免重载循环。档位缓存只在当前插件实例的内存中保留。

后续接入新客户端时，在 `compat/` 内为它支持的协议实现配置生成，客户端入口负责加载和认证。目前只有 OpenCode 适配器，Host 和 Relay 不按客户端分支。具体字段和回退规则见 [Connector 使用说明](connector/README.md#模型族与推理档位)。

### 逐请求压缩

`compression.ts` 按需启动并复用随扩展打包的 `turngate-compress`。该 Go 程序仅通过私有标准输入、输出接收和返回带编号的帧，启动时传入空环境。它不读取鉴权头，不监听端口，不写入请求内容。每个请求单独创建编码器，单帧单线程，最多并行处理四个请求，结果按编号交付。取消时丢弃该帧的回复，其余帧仍可完成。

Host 在认证过的模型发现响应中声明支持的编码。远端默认对至少 1 KiB 的原文尝试压缩。协商到 zstd 时，小于 128 KiB 用 `SpeedFastest`，从 128 KiB 起用 `SpeedBetterCompression`。两档均启用 `WithAllLitEntropyCompression(true)` 和 `WithLowerEncoderMem(true)`，窗口取能覆盖本次请求的最小 2 的幂，最大 32 MiB。这样可以匹配同一请求中相隔较远的重复工具结果。

旧 Host 使用 Go gzip 3。若结果超过原文的 90%，再尝试仅用 Huffman 编码，缓解随机 Base64 退化为未压缩块的问题。所有编码只采用更小的结果。进程不可用或压缩超时（10 秒）时，仍有效的请求可以原文发出一次；已发出的模型 POST 不会换编码重试。详见[线上协议](protocol/README.md#请求体编码)和[压缩取舍](bench/README.md#压缩配置)。

## Relay

`relay/` 是独立 Go 模块，唯一第三方依赖是 yamux。控制端校验 Host 的注册凭据，数据端将 TCP 连接与已注册 Host 上的独立流一一配对。没有可由客户端指定的目的地址。Relay 可以看到流量方向、时间、字节数、TLS 握手元数据和连接端点；不掌握设备密钥、Host 私钥、厂商账号或模型用量。

每个 Relay 实例只服务一个当前 Host，最多 16 条控制连接、256 条数据连接。注册成功的新 Host 取代旧连接。断开时关闭相关数据流，Host 间隔 2 秒重新连接，后续请求使用新连接。信号 `SIGUSR1` 输出五个传输数字，含义见[协议](protocol/README.md)。Relay 没有 HTTP 管理面或用量存储。

## Host

`host/internal/server/` 处理回环 HTTP、主动建连、证书校验、连接复用和停机。`gateway/` 接收设备请求，鉴权后按路径和模型 ID 精确匹配，调用套餐适配器。一次模型请求最多提交一次。客户端取消、Relay 断开或 Host 停机时，尽快取消厂商请求并结算已有观测。

[账本读取](host/internal/gateway/usage.go)在锁内生成完整历史或当天快照，释放锁后才压缩和发送。远端只在协商成功且完整账本至少 4 KiB 时使用 gzip，增量直接返回原文。详见[账本读取协议](protocol/README.md#账本读取)。

[`turngate`](host/cmd/turngate/) 在 Host 本机管理设备校验记录、读取聚合统计和诊断。macOS 账号管理将待启用和正式配置分别存入登录钥匙串。管理命令和服务共用[设备配对](host/internal/devicekey/)及[账号读取](host/internal/accounts/)逻辑。具体操作见[本机管理命令](deploy/README.md#本机管理命令)。

托管 Host 通过 `SIGUSR2` [热加载账号](host/internal/gateway/reload.go)。CLI 使用临时设备密钥从回环入口核对版本、加载次数和初始模型，完成后吊销密钥。新配置验证通过后原子替换路由，保留监听、Relay 连接、设备鉴权、账本和诊断。已经提交的生成请求继续结算。若切换失败，CLI 尝试恢复钥匙串并核对运行中的版本。从旧试用启动器首次迁移时需要核对落盘状态和重启。

[平滑升级](deploy/README.md#平滑升级-host)保留原入口进程、Relay 注册和设备 TLS 连接。[入口](host/internal/server/upgrade.go)收到 `SIGUSR1` 后启动同目录下的私有候选程序，通过继承的 Unix socketpair 和 [yamux](host/internal/server/worker.go) 分离控制流及逐请求的 HTTP 流。候选不监听端口、不注册 Relay。账号热加载会取消仍在等待的升级。

原进程预热动态目录，继续服务到在途请求数归零。最终[交接](host/internal/gateway/handoff.go)期间，新请求短暂排队，POST 经鉴权后只在内存中缓冲有大小限制的原始请求体。当前处理进程等额度查询、授权续期和用量写入完成；候选重读钥匙串和账本，核对配置与总账摘要后接收目录缓存、额度快照和加载次数。任一时刻只有一方可以派发和计量。接管前失败由原进程继续服务；接管后处理进程意外退出时，入口退出，由服务管理器从已落盘状态重启，避免使用旧账本或重放请求。

[模型发现](host/internal/gateway/discovery.go)按账号并行读取 Codex 或 OpenAI API、GLM Coding Plan 和 DeepSeek 的目录。每次更新同时发布选择器目录和请求路由。托管模型请求未命中且厂商、协议匹配时，与目录读取共享一次查询，允许设备在冷启动时直接使用缓存的选择。某一厂商读取失败时保留该账号已有路由，并在响应中标记 `stale`。切换账号时保留未变更厂商的目录，迟到的旧目录不能覆盖新路由。自行部署时保留显式 `*_MODELS` 白名单。

GPT 订阅采用 [Codex 设备码授权](https://github.com/openai/codex/blob/main/codex-rs/login/src/device_code_auth.rs)。CLI 在授权后用同一工作区的令牌读取订阅额度，核验成功后才允许保存。Legacy 令牌单独存入钥匙串，正式配置和待启用配置按引用读取。更新其他厂商时两者共享同一份续期记录，重新登录 GPT 时创建独立记录。Host 合并并发续期，写回新令牌后再提交请求，不重放模型 POST。替换授权时先等待旧授权正在进行的续期结束，再停用旧来源。CLI 仅删除正式和待启用配置均不再引用的授权。

跨端只依赖[线上契约](protocol/README.md)。生产模块不导入其他应用的代码。合成上游通过 Go 测试二进制注入，生产 Host 不提供自定义目标地址、调试转发或读取对话的接口。

# 增加套餐

1. 在 [plans.go](host/internal/gateway/plans.go) 注册工厂。配置决定凭据、模型、原生协议、固定 HTTPS 端点和必要的请求字段。相同厂商的不同计费方式在工厂内选择，设置相应的 `plan.provider`，同步更新[明细校验](host/internal/gateway/billing.go)和[报表筛选](host/internal/gateway/report.go)。每个设备只能选择 Host 公布的模型。
2. 需要额度时，在 [quota.go](host/internal/gateway/quota.go) 增加解析器。百分比窗口和货币余额分别保留单位、重置时间和十进制精度。额度按厂商去重、并行查询，共享 6 秒超时；一家失败不阻塞其余结果。
3. 标准 Responses 或 Chat Completions 复用 [usage.go](host/internal/gateway/usage.go) 的解析器。新用量字段由 `plan.observe` 映射为单次调用快照。适配器不写账本。
4. 用合成上游覆盖鉴权、工具调用、失败、取消、用量及额度。新增厂商还需在 Connector 注册名称和原生适配器；同一厂商的套餐切换由 Host 处理。[第四家模拟套餐](host/internal/gateway/plans_test.go) 演示了自定义用量解析。

GPT 的两种凭据都强制 `store:false`。按 [OpenAI 的数据控制说明](https://developers.openai.com/api/docs/guides/your-data#v1responses)，Responses 默认可保留应用状态，后台任务还存在临时存储。因此这里限制为前台、无托管会话的请求。该设置不改变厂商的滥用监测、缓存等独立政策，也不会删除 OpenCode 保存的会话历史。

# 套餐使用边界

- 智谱的[使用须知](https://docs.bigmodel.cn/cn/coding-plan/usage-notes.md)将 GLM Coding Plan 限定于本人和[指定工具与产品环境](https://docs.bigmodel.cn/cn/coding-plan/tool/others.md)，名单包含 OpenCode。[订阅协议](https://docs.bigmodel.cn/cn/terms/subscription-agreement.md)禁止通过聚合转发等方式向第三方提供服务。现有材料未明确说明本人通过自建网关使用 OpenCode 的情形。接入订阅前应先确认适用范围。
- [OpenAI 的 Codex 认证说明](https://developers.openai.com/codex/auth/)介绍了 ChatGPT 登录和 API key 两种方式。Turngate 对 Legacy 设备码登录支持自动续期，直接配置的 `CODEX_ACCESS_TOKEN` 仍需手动更新。尚未核实订阅后端对本接入方式的支持。切换到按量 API 需要主动配置，可能产生独立费用。

# 统计一致性

- Host 的模型请求和额度查询只向后台队列提交统计事件，不等待写盘。队列最多缓存 1,024 条，写入器每批处理最多 64 条。队满时丢弃新事件并记录 `usage_dropped` 或 `quota_snapshot_dropped`。强制退出也可能丢失排队中的统计；这些缺口无法通过重试模型请求补齐。用量、工具和周报查询可等待查询开始前已入队的写入；正常停机和升级交接仍排空队列。
- 计数边界是 Host 发起厂商模型请求。鉴权失败、未知模型及无效请求在本地结束，不计调用。厂商拒绝、网络错误或中断计一次失败。失败与用量可以同时存在。
- HTTP 200 也可能包含失败。[智谱](https://docs.bigmodel.cn/api-reference/模型-api/对话补全.md)和 [DeepSeek](https://api-docs.deepseek.com/api/create-chat-completion) 用 `finish_reason` 报告停止原因。Host 将厂商明确报告的中断记入 `Interrupted` 和 `Failures`，内容拦截和超出上下文只记入 `Failures`。即使后面还有独立用量帧和 `[DONE]`，也保留该结果。
- 流式响应先按收到的字节写回并刷新，再观察完整 SSE 事件。成功响应缺少媒体类型时，根据 Host 发往厂商的 `Accept` 判断是否按 SSE 转发。Chat 的重复用量快照相互替换；Responses 只接受终态用量。即使设备写入失败，仍结算该块内已经收到的用量。缺少输入或输出时不补零冒充已测量。`Bytes` 是设备发送的解压后请求体大小，和 VPS 账单口径不同。
- [计费归类](host/internal/gateway/billing.go)绑定提交时的路由，热加载不改变在途调用的归属。`vendor` 沿用设备接口的厂商名，`provider` 标记上游计费方式。模型取 Host 命中的基础 ID，速度取请求的 `service_tier`。设备端的单一 `turngate` 分组、别名和推理强度不参与归类。
- Codex 套餐按本次 `codex.rate_limits` 事件、`X-Codex-Plan-Type` 响应头、同一版路由最近 5 分钟的额度查询、出站凭据中的套餐声明依次判定。凭据声明仅供统计，过期或工作区不符时忽略。未识别的套餐记为 `unknown`。落盘的额度快照只供报表使用，不用于重启或切换账号后的新请求归类。
- Host 先写兼容旧版的日账本，再写[分钟汇总](host/internal/gateway/breakdown.go)。两处都按结算时刻归档，单进程串行合并，各自通过同目录私有临时文件、同步文件、原子替换和同步目录落盘。报表按日、按厂商从总账扣除已核对的明细，差额保留为 `unattributed`，涵盖旧版、回退期间和只写完总账的调用。
- 总账字段或计数异常、明细日期在总账缺失时拒绝启动。明细损坏或超出对应总数时拒绝合并，保留原文件。用量写入未确认时标记 `unsaved`，下一次结算重试未写完的日期。进程崩溃、强制断电或多实例同时写入没有跨进程恰好一次保证。升级、备份和诊断说明见 [Host 用量与诊断](deploy/README.md#host-用量与诊断)。
- 一个 Session 可包含多次模型调用和工具回合。重连不依赖 Relay 保存会话，不重播中断的 POST。若厂商已处理请求但未返回完整用量，无法还原其实际扣费。

# 验证边界

本机成本、共享带宽模拟、三机公网传输和真实宿主联测分开记录。样本、结果、重现命令及未验证项见[性能与验收](bench/README.md)。

# 外部资料

- [OpenAI API 数据控制](https://developers.openai.com/api/docs/guides/your-data)：Responses 的应用状态、后台任务和数据保留限制。
- [OpenCode V2 Server 插件](https://opencode.ai/docs/build/plugins/server)：未激活的模型模板、模型注册、连接作用域、重试和 Shell 钩子。
- [智谱套餐使用须知](https://docs.bigmodel.cn/cn/coding-plan/usage-notes.md)、[支持工具](https://docs.bigmodel.cn/cn/coding-plan/tool/others.md)与[订阅协议](https://docs.bigmodel.cn/cn/terms/subscription-agreement.md)：个人使用、工具范围及第三方服务限制。
- [Codex 认证](https://developers.openai.com/codex/auth/)与[设备码实现](https://github.com/openai/codex/blob/main/codex-rs/login/src/device_code_auth.rs)：登录方式、设备授权流程和凭据使用范围。
- [智谱对话补全](https://docs.bigmodel.cn/api-reference/模型-api/对话补全.md)与 [DeepSeek Chat Completions](https://api-docs.deepseek.com/api/create-chat-completion)：结束原因和用量字段。
