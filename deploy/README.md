# 部署与回退条件

仅供本人访问预设模型应用。先核对服务商的[轻量服务器使用规则](https://cloud.tencent.com/document/product/1207/44755)和实际套餐。本项目向腾讯云确认过个人自用、固定应用、家中主动建连、端到端加密的用途。该答复不覆盖对第三方开放、任意地址转发或收费服务。请按自己的部署情况核实适用范围和带宽限制。

以下提供部署材料。默认仅监听回环地址。公网发布前需另行确认域名、可用的两个 TCP 端口、访问范围、既有服务隔离和回退方案。不要改用现有 OpenChamber Relay 的端口、证书或服务目录。

# 信任材料

| 持有者 | 需要的材料 | 不应获得的材料 |
| --- | --- | --- |
| Relay | 控制端证书及私钥、独立 `RELAY_KEY` | Host 私钥、设备密钥、厂商凭据 |
| Host | 厂商凭据、所有设备密钥、`RELAY_KEY`、控制端信任根、Host 自己的证书和私钥 | 控制端私钥 |
| 单台设备 | 自己的配对密钥、Host 公开 CA 证书、Host 证书 DNS 名和 Relay 数据地址 | 其他设备或服务端的密钥 |

密钥由受信任的密码管理器生成，推荐每把使用独立的 32 个随机字节，编码为 64 位十六进制。设备密钥须至少 32 个可打印 ASCII 字符，不含空白和逗号。不要把值放进 shell 参数、命令历史、服务模板、源码或日志。控制端的注册摘要也按密钥保护。

## 签发证书

有现成私有 PKI 时可以直接提供符合下述要求的证书。也可用 [identity.sh](identity.sh) 和 OpenSSL 3 在各自端点单独签发。以下 DNS 名是示例；`IDENTITY_DIR` 代表该端点已准备好的私有运行目录，必须是绝对路径且位于仓库外。两个命令分别在对应机器执行。

```sh
# Relay
sh deploy/identity.sh relay.example.com "${IDENTITY_DIR:?}/control"
```

```sh
# Host
sh deploy/identity.sh gateway.example.com "${IDENTITY_DIR:?}/gateway"
```

每次创建新的 `0700` 目录，拒绝覆盖已有目录。`server.pem` 和 `server.key` 只交给本端进程，`ca.pem` 交给验证对端的一方。通过可信的独立渠道核对脚本输出的 CA 指纹。私钥文件未加密，只在私有运行目录内使用；长期保管由外部安全存储负责。脚本退出时删除一次性签发私钥。服务端证书有效期 365 天，使用该脚本更新时要同步更换对应验证方的 `ca.pem`。

Host 的证书名只用于内层 TLS 的 SNI 和校验，不需要指向家庭公网 IP。设备的 `gatewayCA` 必须是 Host 的公开 `ca.pem`，不要将 Relay 的信任根用于此处。Host 校验控制端时可用系统根；采用脚本签发的控制端证书时要提供独立的 `RELAY_CA`。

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

## 设备

为每台设备添加独立密钥到 Host 的 `GATEWAY_KEYS` 后受控重启 Host。在 [OpenChamber Plugin options](../connector/README.md) 中填好 `apiKey`、`relayAddress`（例如 `relay.example.com:9175`）、`gatewayServerName`（例如 `gateway.example.com`）和本机 `gatewayCA` 绝对路径。设备不需要登录厂商账号。

保留 **Compress remote requests**（配置名 `gzip`）默认开启。确认扩展内的 `turngate-compress` 匹配运行 OpenCode 的设备平台且可执行。升级时先更新 Host，设备刷新模型后会协商 zstd。回退到只支持 gzip 的 Host 后，先手动刷新模型再提交新请求；已发出的请求不会重试。

先检查模型发现、额度和 Usage。在允许消耗真实额度后，再发一次最短模型请求，核对 `Calls`、`Measured` 和缓存输入。查询额度失败与模型调用失败应分别排查。用 `SIGUSR1` 读取 Relay [传输计数](../protocol/README.md#relay-与-host)，不要记录包体或请求头。

# 撤销与回退

- 撤销单台设备：从 Host 的 `GATEWAY_KEYS` 移除对应密钥并重启。其他设备密钥和账本保持不变。最后一把密钥也需要撤销时，停止 Host 或先配置替代密钥。仅卸载客户端不会撤销已发出的设备密钥。
- 更新证书或程序：先确认 `unsaved:false`、备份聚合账本并保留旧版程序和配置。等在途请求结束后再切换；正在执行的请求可能中断，Turngate 不自动重放。
- 退回同机：清空 Host 的 `RELAY_HOST` 并受控重启；同机设备清空三个远端字段。远端设备应停用扩展。停用新 Relay 单元，并仅撤销为它新增的端口和 DNS 记录。保留原有服务、管理连接和账本。
- 账本异常：保留原文件，排查磁盘空间、目录权限、文件格式和写入实例数。恢复时只使用经核对的备份，不用空文件覆盖历史数据。重启会丢失尚未落盘的计数。

# 资料

- [腾讯云轻量应用服务器实例套餐](https://cloud.tencent.com/document/product/1207/44755)：用途范围和峰值带宽。
- [systemd-analyze](https://www.freedesktop.org/software/systemd/man/latest/systemd-analyze.html)：单元离线校验；以实际主机安装版本的帮助信息为准。
