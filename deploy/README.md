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

1. 在已解锁的 Host 终端运行 `turngate auth login`，选择厂商并输入凭据。也可直接运行 `turngate auth login glm`、`turngate auth login deepseek` 或 `turngate auth login gpt`。验证只读取所选厂商的额度或模型列表，不调用模型。
2. 需要添加多家时，逐家选「仅保存，稍后启用」。`turngate auth list` 分别显示正式配置和待启用配置。重复登录同一家会替换它的凭据，保留其他已保存的厂商。
3. 等正在生成的请求结束，运行 `turngate auth apply`，核对厂商后选「启用并重启」。也可以在最后一次登录时直接选「启用并重启」。只需配置一家。首次启用会结束临时试用，试用凭据不会迁移。
4. 用 `turngate devices add "Work MBP"` 为设备签发 Key，在 Host 剪贴板或当前终端领取一次。查看设备用 `turngate devices list`；吊销用 `turngate devices rm` 交互选择，或用 `turngate devices remove "Work MBP"` 按名称确认。重名时核对 ID。仅同机配对用 `turngate devices add --local`。

账号管理使用国内智谱 Coding Plan 的 `glm-5.4` 和 DeepSeek 按量 API 的 `deepseek-flash`。GPT 需要填写可用模型 ID，并选择 OpenAI API Key 或手动更新的 Codex Access Token。访问令牌过期后重新登录。macOS 钥匙串命令对编码后的整行有 4095 字节限制，凭据过长时会拒绝写入。

切换前 CLI 校验安装文件，并检查运行中 Host 的账本是否已落盘。重启后只核对本机模型目录，远端连接另看 `turngate logs`。切换失败时 CLI 会尝试还原原配置；若此前使用临时试用，需要通过原试用入口重新绑定。

### 自行部署

`make host` 只构建二进制。直接启动 Host 时按[本机接入](../README.md#本机接入)提供厂商凭据。为 CLI 设置与 Host 一致的 `GATEWAY_KEY_DIR`、`USAGE_FILE` 和 `GATEWAY_LOG_DIR` 后，可使用 `devices`、`usage` 和 `logs`。旧版 `turngate-host keys` 与 `turngate-host usage` 仍可用。

`turngate auth` 需要另行配置 macOS 用户级 LaunchAgent 和启动器。CLI 从 `~/Library/Application Support/Turngate/settings.json`（`0600`）读取 `label`、`local_port`、`domain`、`control` 和 `checksums`。安装目录权限为 `0700`，`checksums` 按相对路径记录 `bin/start.py`、`bin/turngate-host` 等安装文件的 SHA-256。启动器需使用同一目录下的 `devices/`、`usage.json` 和 `diagnostics/`，并由 LaunchAgent 在退出后重新拉起。

钥匙串服务名使用 LaunchAgent 的 `label`。启用远端连接时，`registration` 存放独立的 Relay 注册凭据。`providers-pending` 用于暂存，`providers-v2` 用于正式配置。启动器只在正式配置存在时向 Host 传入 `GATEWAY_KEYCHAIN_SERVICE=<label>`，由 Host 读取正式账号；此时不再混用环境中的厂商凭据。不要把凭据写入 `settings.json` 或 LaunchAgent plist。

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

使用本机管理命令时，`turngate usage` 查看今日和累计用量，`turngate logs` 查看最近 30 行，`turngate logs -f` 持续跟踪。设备端可在侧栏[预览并复制诊断报告](../connector/README.md#诊断与反馈)。

在 Host 终端设置和服务相同的 `USAGE_FILE`，执行 `./bin/turngate-host usage`。命令只读已落盘的账本，按厂商和全部设备合计，分别列出今天和历史累计的调用、失败、中断、计量次数及输入、输出、缓存 Token。缓存已计入输入，中断已计入失败。此命令无需设备 Key，也不会访问厂商。

Host 默认向标准错误输出连接状态和每 15 秒汇总的非空诊断窗口。可将 `GATEWAY_LOG_DIR` 指向另一个已建好的 `0700` 私有目录，保留 `host.log` 和 `host.log.1`，各至多 1 MiB。时间为 UTC。按事件、厂商和 HTTP 状态汇总次数、平均耗时和最大耗时（毫秒），不写设备标识、请求内容或厂商错误原文。

`unauthorized` 表示设备鉴权失败；若同时出现 `key_store_error`，检查目录和记录权限。`upstream_rejected` 表示上游拒绝，`upstream_transport` 表示连接失败，`interrupted` 表示传输或生成中断。`quota_unavailable` 表示额度查询部分或全部不可用。`missing_usage` 表示响应结束但没有完整用量。

# 撤销与回退

- 目录模式：核对 `keys list` 输出后运行 `./bin/turngate-host keys revoke <ID>`。下一次请求立即失效，复用的连接也会重新鉴权。已发给厂商的请求可以继续结束。无须重启，可吊销最后一把密钥。恢复备份时避免还原已吊销的记录。
- 静态模式：在 Host 私有环境中通过英文逗号分隔 `GATEWAY_KEYS`，每台设备一把。移除对应值后重启 Host。撤销最后一把时停止 Host 或改用空的设备目录。仅卸载客户端不会撤销密钥。
- 更新证书或程序：先确认 `unsaved:false`、备份聚合账本并保留旧版程序和配置。等在途请求结束后再切换；正在执行的请求可能中断，Turngate 不自动重放。
- 退回同机：清空 Host 的 `RELAY_HOST` 并受控重启；同机设备填写 `local` 和同机密钥。远端设备应停用扩展。停用新 Relay 单元，并仅撤销为它新增的端口和 DNS 记录。保留原有服务、管理连接和账本。
- 账本异常：保留原文件，排查磁盘空间、目录权限、文件格式和写入实例数。恢复时只使用经核对的备份，不用空文件覆盖历史数据。重启会丢失尚未落盘的计数。

# 资料

- [腾讯云轻量应用服务器实例套餐](https://cloud.tencent.com/document/product/1207/44755)：用途范围和峰值带宽。
- [systemd-analyze](https://www.freedesktop.org/software/systemd/man/latest/systemd-analyze.html)：单元离线校验；以实际主机安装版本的帮助信息为准。
