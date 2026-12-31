# 部署与回退条件

仅供本人访问预设模型应用。先核对服务商的[轻量服务器使用规则](https://cloud.tencent.com/document/product/1207/44755)和实际套餐。本项目向腾讯云确认过个人自用、固定应用、家中主动建连、端到端加密的用途。该答复不覆盖对第三方开放、任意地址转发或收费服务。请按自己的部署情况核实适用范围和带宽限制。

以下提供部署材料。默认仅监听回环地址。公网发布前需另行确认域名、可用的两个 TCP 端口、访问范围、既有服务隔离和回退方案。不要改用现有 OpenChamber Relay 的端口、证书或服务目录。

# 信任材料

| 持有者 | 需要的材料 | 不应获得的材料 |
| --- | --- | --- |
| Relay | 控制端证书及私钥、独立 `RELAY_KEY` | Host 私钥、设备密钥、厂商凭据 |
| Host | 厂商凭据、设备校验记录、`RELAY_KEY`、控制端信任根、Host 自己的证书和私钥 | 控制端私钥 |
| 单台设备 | 网关域名和自己的完整 Key（内含 Host 专用公开 CA 证书） | 其他设备或服务端的密钥 |

设备密钥由 Host 生成。控制密钥和旧版静态设备密钥各自独立，推荐由受信任的密码管理器生成 32 个随机字节，编码为 64 位十六进制。静态设备密钥须至少 32 个可打印 ASCII 字符，不含空白和逗号。不要把值放进 shell 参数、命令历史、服务模板、源码或日志。控制端的注册摘要也按密钥保护。

## 签发证书

有现成私有 PKI 时可以直接提供符合下述要求的证书。也可用 [identity.sh](identity.sh) 和 OpenSSL 3 在各自端点单独签发。以下 DNS 名是示例；`IDENTITY_DIR` 代表该端点已准备好的私有运行目录，必须是绝对路径且位于仓库外。两个命令分别在对应机器执行。

```sh
# Relay
sh deploy/identity.sh relay.example.com "${IDENTITY_DIR:?}/control"
```

```sh
# Host
sh deploy/identity.sh host.relay.example.com "${IDENTITY_DIR:?}/gateway"
```

每次创建新的 `0700` 目录，拒绝覆盖已有目录。`server.pem` 和 `server.key` 只交给本端进程，`ca.pem` 交给验证对端的一方。通过可信的独立渠道核对脚本输出的 CA 指纹。私钥文件未加密，只在私有运行目录内使用；长期保管由外部安全存储负责。脚本退出时删除一次性签发私钥。服务端证书有效期 365 天，使用该脚本更新时要同步更换对应验证方的 `ca.pem`。

设备填写的域名是 `relay.example.com`，DNS 指向 Relay。Host 证书的 DNS 名须为 `host.relay.example.com`，只用于内层 TLS 的 SNI 和校验，无需另配 DNS。Host 为设备签发 Key 时使用自己的专用 `gateway/ca.pem`。Host 校验控制端时可用系统根；采用脚本签发的控制端证书时要提供独立的 `RELAY_CA`。

# 启动顺序

## Relay

在开发机执行 `make relay-linux-amd64`，目标为静态链接的 Linux x86-64。核对架构和文件摘要后，将二进制放到专用的 `/opt/turngate/bin/turngate-relay`，只允许管理员替换。其他平台用 `make relay` 或选择对应的 Go 构建目标。不要部署 `fixture-host`。

[systemd 模板](turngate-relay.service) 面向 Debian 12 的 systemd 252，使用动态非特权用户和只读系统目录。由外部密钥服务在启动前提供以下运行文件，父目录 `0700`，文件归 root 所有且为 `0600`：

| 运行路径 | 内容 |
| --- | --- |
| `/run/turngate/relay.env` | `RELAY_KEY`，以及已批准的两个监听地址（如有） |
| `/run/turngate/control.pem` | 控制端的 `server.pem`，通过 `LoadCredential` 传入 |
| `/run/turngate/control.key` | 控制端的 `server.key`，通过 `LoadCredential` 传入 |

`/run` 通常在重启后清空，需先恢复以上材料再启动服务。直接运行二进制时由进程环境提供 `RELAY_CERT` 和 `RELAY_KEY_FILE` 两个文件路径。`RELAY_CONTROL_ADDR` 与 `RELAY_DATA_ADDR` 分别默认为 `127.0.0.1:9174` 和 `127.0.0.1:9175`。

先在目标机离线校验候选模板，检查端口和现有同名单元。示例只做校验：

```sh
systemd-analyze --generators=no --man=no verify ./turngate-relay.service
```

确认运维授权后，才将模板安装为独立单元并启动。两端口都使用原始 TCP，控制端终止外层 TLS，数据端必须完整透传内层 TLS。使用自己的域名时，DNS 直接解析到 Relay 公网入口；不要在数据端添加 HTTP 反代、TLS 终止、WebSocket 或 PROXY protocol。

## Host

在家中机器上执行 `make host`，按[本机接入](../README.md#本机接入)配置厂商、设备和固定账本路径。远端模式增加以下配置。

| 环境变量 | 含义 |
| --- | --- |
| `RELAY_HOST` | 控制端 `host:port`，例如 `relay.example.com:9174` |
| `RELAY_SERVER_NAME` | 可选，默认从控制端地址取名。经回环转发时填实际证书名 |
| `RELAY_CA` | 可选，控制端专用 CA PEM 文件路径，省略时使用系统根 |
| `RELAY_KEY` | 与 Relay 相同的控制密钥 |
| `GATEWAY_CERT`、`GATEWAY_KEY_FILE` | Host 的 `server.pem`、`server.key` 路径 |
| `GATEWAY_ADDR` | 默认 `127.0.0.1:9173`；仅允许显式回环 IP，Connector 同机模式使用默认值 |

从受保护的进程环境启动 `bin/turngate-host`。本机入口和远端入口共享该进程和账本。看到 `relay connected` 表示控制连接已完成注册；本机 `/health` 正常不能证明远端路径已连通。

## 本机管理命令

`make host` 构建 `bin/turngate` 和 `bin/turngate-host`。将 `turngate` 放到 Host 用户的 `PATH`。管理命令只在 Host 本机运行，不增加管理端口。使用 SSH 时请分配交互终端（`ssh -t`）。

### 已安装 LaunchAgent 的 macOS Host

1. 在 Host 终端运行 `turngate auth login`，选择厂商。也可直接运行 `turngate auth login glm`、`turngate auth login deepseek` 或 `turngate auth login gpt`。SSH 会话的登录钥匙串可能处于锁定状态；此时先按 macOS 提示输入 Host 钥匙串密码，通常是这台 Mac 的登录密码。取消或解锁失败会停止操作。验证只读取所选厂商的额度或模型列表，不调用模型。
2. 需要添加多家时，逐家选「仅保存，稍后启用」。`turngate auth list` 分别显示正式配置和待启用配置。重复登录同一家会替换它的凭据，保留其他已保存的厂商。
3. 核对厂商后选「立即启用」，或运行 `turngate auth apply` 启用已暂存的账号。新版托管 Host 热加载配置，后续请求使用新账号，已有的生成和 Relay 连接继续运行。打开 Turngate 侧栏点「刷新模型」，或等下一次自动刷新。
4. 用 `turngate devices add "Work MBP"` 为设备签发 Key，在 Host 剪贴板或当前终端领取一次。查看设备用 `turngate devices list`；吊销用 `turngate devices rm` 交互选择，或用 `turngate devices remove "Work MBP"` 按名称确认。重名时核对 ID。仅同机配对用 `turngate devices add --local`。

**首次从旧试用入口迁移**时，CLI 显示「迁移并启用」。等待生成结束再确认。CLI 会在运行中的试用 Host 上核对账本已落盘，然后重启一次；仍在等待试用绑定的启动器可直接迁移。试用凭据不会迁移。失败时 CLI 尝试还原试用配置，需通过原试用入口重新绑定。

**已有正式账号**时，先确保 `turngate`、`turngate-host` 和安装文件校验值已配套更新。旧进程不支持热加载时，CLI 会保留原服务和待启用配置，需先[升级程序](#平滑升级-host)。切换时 CLI 校验安装文件和本机配置回执，通知 Host 重读钥匙串，再核对新版本及初始模型。切换失败时会尝试还原并核验原配置。若提示无法确认恢复，检查 `turngate logs` 中的 `provider reload applied` 或 `provider reload rejected`，并核对设备上的模型。回执仅验证本机配置，无法确认远端连通性或厂商授权范围。

### 平滑升级 Host

适用于已启用正式账号、支持 `worker-v1` 的 macOS LaunchAgent。**首次启用需安排一次受控重启**：暂停各设备的新调用，等在途生成结束，确认 `/v1/usage` 返回 `unsaved: false`，按[回退说明](#撤销与回退)备份账本、程序和设置。配套更新 `turngate`、`bin/turngate-host` 和 `settings.json` 中的校验值后重启。Relay 的字节计数长时间不变，仍可能有请求在等厂商返回。旧 Host 没有升级回执，CLI 会在发送信号前停止。

后续更新请求处理程序时，在 Host 上从可信源码构建并执行：

```sh
make host
./bin/turngate upgrade ./bin/turngate-host
```

1. CLI 校验已安装程序、启动器、LaunchAgent PID 和本机升级能力。安装目录及 `bin/` 权限须为 `0700`。候选程序将有权访问厂商凭据，只使用已核实来源的构建。升级期间不能同时修改账号。
2. Host 验证候选程序并预热目录。`turngate logs -f` 中的 `host upgrade draining` 表示正在等在途请求结束；此时仍接收新请求。最多等 16 分钟，超时保留原服务。只有最后核对账号和账本时短暂排队。`host upgrade rejected` 表示未接管，先检查目录可用性、`unsaved`、文件权限和候选版本。
3. `host upgrade applied` 表示新进程开始处理请求。等 CLI 核对接管程序的 SHA-256、更新安装文件和校验值并打印备份目录。核对设备的模型列表和用量；`/health` 和本机配置回执都不能确认动态模型可用。若 CLI 报告已切换但安装未完成，先核对备份中的 `turngate-host`、`settings.json` 与正式文件，再安排重启。

回退兼容版本时，把命令的参数换成上一步打印的 `upgrade.*/turngate-host` 的完整路径。保留当前账本和设备授权。监听、TLS、Relay 注册和进程管理仍由原入口进程负责；更新这些部分、证书、启动环境或回退到不支持交接的版本，均需受控重启。Relay 无需升级，设备无需重新配对。

### 托管模型目录

- GPT 使用当前计费方式对应的目录。Codex 只发布可见的基础模型和已知的常规输入上限；OpenAI API 从该账号的模型列表中筛选适用 Responses 的文本模型。登录时保存的 GPT 模型用作初始目录。Connector 根据 OpenCode 模板另列 [Fast 和 Ultrafast](../connector/README.md#模型族与推理档位)，无需在 Host 填写带速度后缀的 ID。
- 国内智谱 [GLM Coding Plan](https://docs.bigmodel.cn/cn/coding-plan/faq.md) 从套餐入口 `/api/coding/paas/v4/models` 读取目录。若该入口不可用且尚无成功记录，暂用 `glm-5.4`、`glm-5.3`、`glm-5.3-flash`。DeepSeek 按量 API 从[模型列表](https://api-docs.deepseek.com/api/list-models/)读取，以 `deepseek-flash` 作为初始模型。
- Host 收到模型发现请求时并行查询动态目录，最多等待 5 秒，结果复用 30 秒。账号切换后可立即刷新。某家查询失败时沿用该账号最近的目录，首次读取失败时使用初始模型。若厂商明确返回空列表，撤下该厂商的模型。自行部署的 `*_MODELS` 仍是白名单。
- 设备用缓存的模型发起首个请求时，若托管 Host 尚无这条路由，会先查询已配置且协议匹配的厂商目录。目标厂商目录暂不可用且找不到路由时返回 503；目录确认无此模型时返回 404。两种情况都不向厂商提交模型请求，也不计入调用。

### GPT 登录

在厂商菜单选择 GPT，或运行 `turngate auth login gpt`，可以选择两种方式：

- **Codex Legacy · 设备码登录**（默认）：使用 ChatGPT 订阅。也可在交互式 SSH 终端运行 `turngate auth login gpt --headless`，直接进入此模式。Host 不打开浏览器，也不监听回调端口。
- **OpenAI API Key · 按量计费**：只需输入 API Key，CLI 自动读取可用的 Responses 模型。此模式不提供 ChatGPT 订阅额度。

使用 Legacy 时，保持 SSH 窗口打开，在手机或另一台电脑访问终端显示的 [Codex 授权页](https://auth.openai.com/codex/device)，输入一次性设备码并确认工作区。仅使用自己发起的设备码，请勿分享。CLI 最多等待 15 分钟，按 `Ctrl+C` 可取消。如果设备码登录不可用，请检查 ChatGPT 安全设置及工作区策略。

授权后 CLI 自动读取账户 ID、核验该工作区的订阅额度，并获取模型目录。额度核验失败或无法获取可用目录时保留原配置。启用后，Host 使用同一份授权请求模型和额度，并在令牌临近过期时按需续期。授权失效时重新登录，不会自动切换到按量 API。

### 自行部署

`make host` 只构建二进制。直接启动 Host 时按[本机接入](../README.md#本机接入)提供厂商凭据。为 CLI 设置与 Host 一致的 `GATEWAY_KEY_DIR`、`USAGE_FILE` 和 `GATEWAY_LOG_DIR` 后，可使用 `devices`、`usage` 和 `logs`。旧版 `turngate-host keys` 与 `turngate-host usage` 仍可用。

`turngate auth` 需要另行配置 macOS 用户级 LaunchAgent 和启动器。CLI 从 `~/Library/Application Support/Turngate/settings.json`（`0600`）读取 `label`、`local_port`、`domain`、`control` 和 `checksums`。安装目录权限为 `0700`，`checksums` 按相对路径记录 `bin/start.py`、`bin/turngate-host` 等安装文件的 SHA-256。启动器需使用同一目录下的 `devices/`、`usage.json` 和 `diagnostics/`，并由 LaunchAgent 在退出后重新拉起。

钥匙串服务名使用 LaunchAgent 的 `label`。启用远端连接时，`registration` 存放独立的 Relay 注册凭据。`providers-pending` 用于暂存，`providers-v2` 用于正式配置。启动器只在正式配置存在时向 Host 传入 `GATEWAY_KEYCHAIN_SERVICE=<label>`，由 Host 读取正式账号；此时不再混用环境中的厂商凭据。不要把凭据写入 `settings.json` 或 LaunchAgent plist。

启动器要用 `exec`（Python 中用 `os.execve` 等）将自身替换为 `turngate-host`，让 Host 直接接收账号热加载和升级信号。CLI 通过本机配置回执比对 Host 与 LaunchAgent 的进程号。两者不一致时停止切换，保留原服务和待启用配置，避免误停启动器。

Codex Legacy 凭据存放在单独的钥匙串项目中。若编码后的写入命令超过 macOS `security -i` 的 4095 字节限制，只保存续期令牌和账户 ID，Host 下次使用时重新获取访问令牌。若仍然超限，CLI 会报告保存失败。

## 设备

在 Host 上执行以下管理命令。无需开放管理端口。命令和运行中的 Host 必须使用同一个 `GATEWAY_KEY_DIR` 绝对路径。首次配置时，在 Host 的启动环境中也设置该变量，移除 `GATEWAY_KEYS`，再启动 Host。目录中没有设备记录时拒绝所有设备，仍可在 Host 本机管理。

```sh
export GATEWAY_KEY_DIR="$HOME/.turngate/devices"
mkdir -p -m 700 "$GATEWAY_KEY_DIR"
install -m 600 "${IDENTITY_DIR:?}/gateway/ca.pem" "$GATEWAY_KEY_DIR/host-ca.pem"
./bin/turngate-host keys issue "Office laptop"
./bin/turngate-host keys list
```

`install` 只在首次配置远端签发时执行。使用与当前 Host 证书匹配的专用自签 CA，禁止复制任何私钥到设备目录。`keys issue` 一次性输出完整 Key。请在私密终端操作，通过安全渠道交给对应设备。在 [Plugin options](../connector/README.md#使用方式) 填入 **Gateway domain**（示例 `relay.example.com`）和 **API Key**（完整一行），保存后自动发现模型。

仅同机使用时省略 `install`，用 `./bin/turngate-host keys issue-local "Home"` 签发不含 CA 的密钥，域名填 `local`。两种签发格式共用同一套设备权限，`issue-local` 只决定输出格式，不限制持有者的网络来源。

Host 为每台设备保存一个 `0600` 文件，仅含标签、签发时间和访问令牌的 SHA-256 摘要。`keys list` 仅列出 ID、UTC 签发时间和标签。ID 是摘要的前 16 个十六进制字符，不能用来登录。遗失 Key 时先吊销再签发。更换 Host CA 后需同步更新 `host-ca.pem`，重新配对并吊销原有授权；更换证书本身不会删除授权记录。

远端自动压缩。确认扩展内的 `turngate-compress` 匹配运行 OpenCode 的设备平台且可执行。升级时先更新 Host，设备刷新模型后会协商 zstd。回退到只支持 gzip 的 Host 后，先手动刷新模型再提交新请求；已发出的请求不会重试。

先检查模型发现、额度和 Usage。在允许消耗真实额度后，再发一次最短模型请求，核对 `Calls`、`Measured` 和缓存输入。查询额度失败与模型调用失败应分别排查。用 `SIGUSR1` 读取 Relay [传输计数](../protocol/README.md#relay-与-host)，不要记录包体或请求头。

## Host 用量与诊断

### 按计费方式、模型和速度查询

在 Host 本机运行 `turngate usage` 查看今日和累计的厂商汇总。自行部署时设置和服务相同的 `USAGE_FILE`。命令只读已落盘的数据，无需设备 Key，也不访问厂商。原有的 `turngate-host usage` 仍提供相同的厂商汇总。分项查询使用新版 `turngate`：

```sh
turngate usage --by provider
turngate usage --provider codex --by model
turngate usage --plan prolite --quota-week --by model
turngate usage --provider codex --model gpt-6.1-terra --last 30m
turngate usage --tier fast --last 24h --by model
```

- `--by provider` 区分 `codex`、`openai-api`、`glm-coding`、`glm-api` 和 `deepseek`。`--provider` 可筛选其中一种，也可用 `gpt` 或 `glm` 查看同厂商的所有计费方式。设备上仍只有一个 Turngate 分组。
- `--by model` 在各计费方式和套餐下按基础模型 ID 汇总。`--by tier` 再拆分请求速度，指定筛选条件而省略 `--by` 时默认用这一层。`--model` 填 Host 发布的 ID；`--tier` 可选 `standard`、`fast`（`priority`）、`ultrafast` 或 `other`。速度表示请求参数，无法据此确定厂商实际调度或扣费倍率。
- `Calls` 是已尝试提交给厂商的调用数，`Interrupted` 已包含在 `Failed` 中。`Measured` 是收到完整输入和输出计量的次数，可能包含失败或中断的调用。`Tokens = Input + Output`，`Cached` 已包含在 `Input` 中。若 `Measured < Calls`，Token 只覆盖已计量部分；分项报表中完全缺失的用量显示为 `-`。
- `CacheHit` 是已记录的 `Cached / Input`，厂商省略缓存字段时可能偏低。历史账本无法区分未返回和明确为零，无命中记录或无输入时显示 `-`。诊断日志中的 `cache_reported` 统计最终用量包含有效缓存数的调用（含明确为零），`cache_key_present` 统计发往厂商的请求中带非空 `prompt_cache_key` 的次数。Codex 另用 `codex_session` 统计 Host 按[会话键](../protocol/README.md)设置缓存路由请求头的次数，不记录键值。
- `--last 30m` 取最近 30 个完整分钟，按 Host 结算时刻统计。例如 21:07:20 查询覆盖 `[20:37:00, 21:07:00)`。不加时间参数时，今日和累计包含当前分钟内已经结算的调用。

### 核对 Codex 周额度

先在 Turngate 侧栏刷新厂商额度。Host 复用正常查询，保存最近一次成功返回的 Codex 套餐、窗口、已用百分比、重置时间和采样时间。查询失败时，侧栏仍报告不可用，报表保留上次成功快照。切换账号后先刷新，再核对采样时间。

`--plan` 使用 [Codex 套餐标识](https://github.com/openai/codex/blob/main/codex-rs/tui/src/subscription.rs)：`prolite` 对应 Pro 100，`pro` 对应 Pro 200，`promax` 对应 Pro 500。`--plan unknown` 可查缺少可靠套餐信息的订阅调用。按已知套餐查询时，报表会提示排除了多少次未知套餐调用。

`--quota-week` 按厂商周窗口的重置时刻倒推 7 天，仅统计该窗口开始至查询时刻之间的完整分钟。默认覆盖这段时间的所有 Codex 调用，可加 `--plan` 限定套餐，不能与 `--last` 同用。没有匹配套餐的有效周窗口时，先刷新额度；重置后还没有完整分钟时，稍后再查。

调用和 Token 按这台 Host 经手的所有设备和账号汇总，同一套餐的不同账号无法拆分。根据 [OpenAI 的说明](https://help.openai.com/en/articles/9793128-about-chatgpt-pro-tiers)，Pro 周额度由 ChatGPT 和 Codex 共享。快照中的百分比包含其他客户端的消耗，不随模型或速度筛选变化。Turngate 不用 Token 推算额度。

### 定位慢请求和计量异常

`turngate logs` 查看最近 30 行，`turngate logs -f` 持续跟踪。设备端可[导出近 72 小时的 Connector 运行日志](../connector/README.md#导出日志)，按 UTC 时间核对。Host 默认向标准错误输出连接状态和每 15 秒汇总的非空窗口。将 `GATEWAY_LOG_DIR` 指向已建好的 `0700` 私有目录后，保留 `host.log` 和 `host.log.1`，各至多 1 MiB。

模型日志按结果、厂商、HTTP 状态、入口、计费方式、模型、速度和阶段分组。私有模型名在日志中记作 `custom`，私有账本按实际路由 ID 聚合。不写设备或账号标识、凭据、请求头、对话、工具参数和厂商错误原文。`count` 是该组次数，`avg_ms` 和 `max_ms` 是从 Host 进入处理到结算前的平均和最长耗时。各阶段的 `_count`、`_avg_ms`、`_max_ms` 只统计实际到达该阶段的请求。

| 观察点 | 解读 |
| --- | --- |
| `relay_first_http`、`relay_tls_failed`、`relay_no_http` | 每条远端连接只记一次。前者包含内层 TLS 握手及首次 HTTP 活动前的等待；后两者区分握手未完成和握手后未收到 HTTP 活动 |
| `via`、`upload`、`headers` | `local` 或 `relay` 入口；读取并解压上传体的耗时；从提交厂商请求到收到响应头的耗时 |
| `first_write`、`first_event` | 从 Host 进入处理到首次成功写回、首个完整 SSE 数据事件写回。事件可能只是元数据，设备显示首字的时间需结合客户端判断 |
| `write`、`slowest_write_ms`、`slowest_read_ms`、`persist` | 每次调用累计写回耗时、窗口内最慢单次写回和上游读取、请求结束到后台用量保存完成的耗时（含排队）。模型请求不等 `persist`，各计时不能直接相加 |
| `usage_dropped`、`quota_snapshot_dropped` | 后台队列已满，分别表示丢弃的模型统计和额度快照。`unsaved` 仅反映已接收的用量写入状态，无法反映这些缺口 |
| `upload_bytes`、`decoded_bytes`、`response_bytes` | 读取的请求体、解压后请求体、写回的模型响应体字节数，不含 TLS 等开销 |
| `format=sse_fallback`、`stage`、`measured` | 上游未声明媒体类型，Host 按出站流式请求识别 SSE。结合 `terminal`、`missing_terminal`、`read_timeout` 或 `write` 判断结束位置；对照 `input`、`output`、`cached` 核对计量 |
| `stage=terminal_unexpected_eof` | Host 已转发完整的 SSE 结束事件，随后上游 HTTP 响应意外截断。Host 正常结束下游响应，保留厂商报告的成功、失败或取消结果 |
| `stage=terminal_canceled` | Host 成功写出并刷新完整的 SSE 结束事件后，读取上游时收到取消。客户端读到结束事件就停止读取也会出现此记录，结算保留厂商报告的结果 |
| `plan_source`、`plan_conflict` | 套餐来源为 `event`、`header`、`quota`、`credential` 或 `unknown`。已识别的来源互相矛盾时标记冲突，按[归类优先级](../DESIGN.md#统计一致性)结算 |

`unauthorized` 表示设备鉴权失败；若同时出现 `key_store_error`，检查目录和记录权限。`upload_interrupted` 在提交厂商前发生，不计调用。`upstream_rejected` 表示厂商拒绝，`upstream_transport` 表示请求传输失败。`canceled`、`timeout` 和 `interrupted` 分别指请求取消、超时和其他中断。即使 HTTP 200，仍需区分 `model_failed`（厂商报告失败）、`invalid_response`（无法解析响应体）和 `missing_usage`（结束但缺少完整计量）。

`quota_unavailable` 表示厂商额度查询不可用，`quota_snapshot_failed` 表示额度已取得但快照写入失败。用量写入失败时，`usage_totals_failed` 指向日账本，`usage_details_failed` 指向分钟汇总。先检查磁盘空间、目录权限和备份是否配套。

### 定位连接中断

先记下报错时间和时区，在出错设备[导出 Connector 日志](../connector/README.md#导出日志)。按 UTC 对照 Host 和 Relay 的汇总窗口。当前源码版 Relay 每 15 秒向标准错误输出一次非空窗口，正常退出时写出最后一批。使用仓库中的 systemd 单元时，可运行 `journalctl --utc -u turngate-relay.service --since '30 minutes ago'`。

OpenCode 报 `UND_ERR_SOCKET: other side closed` 时，先检查本机 Connector。正式版 `v0.2.8` 在插件卸载时会取消在途请求。如果同一 `instance` 在报错附近同时记录了 `responses` 或 `chat` 的 `result=cancelled` 和 `shutdown`，随后又有新实例 `setup`，请核对当时是否重载了插件。响应头到达前取消可能记作 `http=504`，开始流式读取后取消仍可能显示 `http=200`。单看状态码无法判断超时或成功。

| 观察点 | 解读 |
| --- | --- |
| Connector `shutdown`、`drain` | 同一插件实例卸载时仍在执行的请求及其结果。`client_closed` 表示本机读取端提前关闭，`interrupted` 表示 Connector 读取 Host 响应时发生错误 |
| Relay `device_read`、`host_read` | 首先从设备侧 TCP 或 Host 侧隧道读到结束。`eof` 包含正常关闭和半关闭；`reset` 表示观察到连接重置 |
| Relay `device_write`、`host_write` | 首先向设备或 Host 写入失败。`reason` 区分 `broken_pipe`、`reset`、`timeout` 等 |
| Relay `data_closed`、`control_disconnected` | `session_closed` 表示控制会话已关闭；结合控制通道的 `replaced`、`eof`、`timeout` 等核对原因。`relay_shutdown` 表示 Relay 正在停止 |
| Relay `data_rejected`、`control_rejected`、`stream_open` | 检查未注册 Host（`no_host`）、连接上限（`capacity`）、注册失败或隧道流打开失败 |

每条已配对连接只统计首次观察到的转发结束。`count` 是连接数，`avg_ms`、`max_ms` 是到首次结束的平均和最长耗时，`idle_max_ms` 是这批连接在此之前双向都没有成功转发字节的最长间隔。Host 会回收空闲 90 秒的 HTTP 连接，正在等待下一段回复的请求不受这个空闲时限影响。

Relay 不解密模型请求，也不记录端点地址。连接可复用，网络设备也可能重置连接。仅凭一次 `eof`、`reset` 或 Host `canceled` 无法确定哪台设备或哪个程序发起了关闭。例如，厂商在响应头到达前断开时，Host 会记录 `upstream_transport` 并返回 502。Connector 丢弃错误响应体并关闭连接，此时 Relay 也可能记录 `device_read` 和 `eof`。

# 撤销与回退

- 目录模式：核对 `keys list` 输出后运行 `./bin/turngate-host keys revoke <ID>`。下一次请求立即失效，复用的连接也会重新鉴权。已发给厂商的请求可以继续结束。无须重启，可吊销最后一把密钥。恢复备份时避免还原已吊销的记录。
- 静态模式：在 Host 私有环境中通过英文逗号分隔 `GATEWAY_KEYS`，每台设备一把。移除对应值后重启 Host。撤销最后一把时停止 Host 或改用空的设备目录。仅卸载客户端不会撤销密钥。
- 受控重启：更新证书、入口程序或首次启用[平滑升级](#平滑升级-host)时，暂停新调用，等在途请求结束并确认 `unsaved:false`，再备份账本并保留旧版程序和配置。已发出的请求不会自动重放。
- 升级计量：在 Host 配套更新 `turngate-host`、`turngate` 和安装校验值，受控重启 Host。Relay 无需更新。设备端无需清缓存或重新配对。旧版的日期和厂商总数保留；历史中缺失的 Token 无法补算。Connector v0.2.3 会隐藏计量不完整那天的 Token。要显示已计量部分并自动刷新，需同时更新插件。
- 备份与回退：保持 `USAGE_FILE` 路径不变，将 `usage.json` 和相邻的 `usage.json.d/` 一起备份、一起恢复。目录权限 `0700`，文件 `0600`。目录中的 `YYYY-MM-DD.json` 保存分钟汇总，`codex.json` 保存最近一次成功的额度快照。旧版 Host 可以继续读写原日账本，回退时保留明细目录。重新升级后，缺少明细的历史差额列入 `unattributed`；无法匹配时间或分项筛选时排除并提示。
- 退回同机：清空 Host 的 `RELAY_HOST` 并受控重启；同机设备填写 `local` 和同机密钥。远端设备应停用扩展。停用新 Relay 单元，并仅撤销为它新增的端口和 DNS 记录。保留原有服务、管理连接和账本。
- 账本异常：保留原文件，排查磁盘空间、目录权限、文件格式和写入实例数。恢复时只使用经核对的备份，不用空文件覆盖历史数据。重启会丢失尚未落盘的计数。

# 资料

- [腾讯云轻量应用服务器实例套餐](https://cloud.tencent.com/document/product/1207/44755)：用途范围和峰值带宽。
- [systemd-analyze](https://www.freedesktop.org/software/systemd/man/latest/systemd-analyze.html)：单元离线校验；以实际主机安装版本的帮助信息为准。
- [智谱 Coding Plan 常见问题](https://docs.bigmodel.cn/cn/coding-plan/faq.md)和 [DeepSeek 模型列表](https://api-docs.deepseek.com/api/list-models/)：套餐模型及目录查询接口。
- [Codex 套餐显示名称](https://github.com/openai/codex/blob/main/codex-rs/tui/src/subscription.rs)和 [OpenAI Pro 套餐说明](https://help.openai.com/en/articles/9793128-about-chatgpt-pro-tiers)：套餐标识、当前名称与账号周额度的共享范围。
