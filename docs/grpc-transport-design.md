# RemoteVM gRPC transport

## 状态

已有 RemoteVM、独立 Relay、mTLS 与远端服务的真机记录，见
[历史验收汇总](reviews/validation-history.md)。本页描述当前协议，不把历史通过视为当前
全部改动的回归结果；角色与吊销执行见下文。

## 数据流

```mermaid
flowchart LR
  Caller["qrexec-client-vm remote-name service+arg"] --> Policy["本地 dom0 policy"]
  Policy --> Rewrite["RemoteVM 改写为 qubesair.GrpcProxy"]
  Rewrite --> Handler["Relay handler"]
  Handler --> RelayCall["relay-call"]
  RelayCall -->|"mTLS stream"| Agent["远端 agent"]
  Agent --> Service["allowlist 中的服务"]
  Service -.->|"响应沿原路返回"| Caller
```

远端是普通 Linux VM，没有 dom0、vchan 或第二次 qrexec policy。正常 RemoteVM 路径由本地
dom0 授权，agent allowlist 是纵深防御；当前 fleet 证书角色未隔离，存在绕开正常路径直接连接
agent 的缺口，见下文“证书验证”。

## 组件

| 位置 | 实现 | 职责 |
|---|---|---|
| dom0 | RemoteVM + policy | caller/target/service 授权与 transport 改写 |
| Relay | `qubesair.GrpcProxy` | 解析改写参数和 endpoint，调用 `relay-call` |
| Relay | `relay-bootstrap` | 本地生成私钥/CSR，经 qrexec 获取签名证书 |
| Console | `issue-relay-cert` | 按 qrexec caller 身份钉住 Relay CN 并签 CSR |
| Console | `list-endpoints` | 只读发布远端 name 到 `ip:port` 的映射 |
| Agent | `qubes-air-agent` | mTLS endpoint、service allowlist、执行与 streaming |
| Go transport | `internal/transport/grpc` | 帧、多路复用、保活、重连与双向流 |

Qubes 上的部署 state 位于
[qubes-salt-config](https://github.com/slchris/qubes-salt-config) 的 RemoteVM/gRPC 相关目录。

## Relay 身份

Relay 不持有 console CA。首次启动或续期时：

1. `relay-bootstrap` 在 Relay 生成 P-256 private key 和 CSR；
2. CSR 通过本地 qrexec 调用 `qubesair.IssueRelayCert`；
3. dom0 policy 只允许指定 Relay 调用指定 console；
4. console 从 `$QREXEC_REMOTE_DOMAIN` 得到不可由 Relay伪造的 caller 身份；
5. 证书 CN 被固定为对应 Relay，私钥始终留在 Relay；
6. cert/key/CA 原子写入 Relay 的 `/rw` 持久目录并由 timer 续期。

不要恢复 split-SSH 私钥或把 Relay 私钥存进 vault。

## Endpoint 同步

Console 的 `qubesair.RemoteEndpoints` 只返回名称和 IPv4 `ip:port`，不返回凭据。
`list-endpoints` 以只读连接、单条 SQL 快照读取全部 running 对象；最多 10,000 个，超限报错，
不沿用 API 列表默认的 100 条分页。输出以 `QUBES-AIR-ENDPOINTS 1` 开始，以记录数和 SHA-256
结束；校验用于识别截断或不完整快照，来源认证仍由 qrexec policy 负责。

Relay 在启动及定时刷新时验证整份快照，再写入自身专用 QubesDB
`/remote-endpoint/remote-<bare-name>`，删除快照中不再存在的同一命名范围键。
合法空快照可以清空该范围；读取失败、截断、重复名称、畸形或超过 1 MiB 的响应均不触发回收。
不匹配名称规则、嵌套路径和其他命名空间保留。`GrpcProxy` 每次调用从这里解析目标。

启用 Salt 的 CSR Relay 时，Console 在 release/purge 成功销毁 provider 资源后先清空数据库 IP，
再请求 dom0 注销 RemoteVM。dom0 核对类别、remote_name、Relay、transport 和管理 tag 后移除
寻址对象，并通过仅接受 dom0 的 `qubesair.ForgetEndpoint` 同步清理 Relay。Relay 必须证明
该目标已从完整快照消失，返回精确确认；超时、拒绝或部分写入失败都会使 job 保持可重试错误。
刷新与显式清理共用持久锁，取得锁后才读取快照，避免旧 timer 在清理后重放旧地址。

部署顺序：先部署新版 Console/`list-endpoints`，再暂停 Relay endpoint timer/service，
通过权威 Salt state 更新 Relay helper、dom0 register 与 policy，完成同步后恢复 timer。
混用旧发布工具和新清理端会被拒绝，不能把失败当作空端点集合。

这使 console 不进入数据面，同时允许新建 Qube 在同步周期内自动可用。

## 服务契约

### Ping

无敏感输入，返回远端名称和时间。用于连通性、mTLS 身份和完整数据路径验收。

### Exec

stdin 是 JSON 参数数组，服务直接执行已允许的绝对路径程序并继承 agent unit 的沙箱；
没有 shell 或 systemd-run 入口，参数不会被当作 shell 语法。
命令的 **stdout、stderr 与退出码分开传输**：stdout/stderr 走各自的帧子流，退出码放在响应
`EndOfStream.exit_code`。这样调用方能区分「传输成功但命令失败」（exit_code≠0）与「调用没
跑成」（`CallError`），而不必在 stdout 文本里解析 trailer。agent 侧 `LocalInvoker` 把非零退出
视为**结果**而非错误（见 `internal/agent/invoker.go`）。

### FileCopy

stdin 第一行为 `push <absolute-path>` 或 `pull <absolute-path>`。Push 使用临时文件加原子
rename；成功响应包含字节数和 SHA256。错误写入 stderr 并返回非零退出码，不再混入 stdout。
它只适合配置和脚本，不替代大文件同步工具。输出上限（16 MiB）由 agent 的 `capWriter` 在写入
过程中强制执行，达到上限即中止，不会先整体读入内存再判断。

隧道对每个对端独立限流：最多 64 个未收完的请求、16 个同时执行调用、32 条流，单请求体
16 MiB + 64 KiB，未处理请求体合计 64 MiB，单次调用最长 180 秒。服务端会采纳请求头
`deadline_unix_ms` 中更短的未来期限；已过去的绝对 deadline 视为调用方时钟偏快而忽略，避免
误伤正常调用，调用方自己的超时仍由本地控制。超限仅该请求收到
`CallError`（`RESOURCE_EXHAUSTED`），隧道保持可用。Console 侧反向调用缓冲同样受限，
断线后清零。详见[安全控制](security-controls.md)。

### ConnectTCP

建立原始双向 byte stream，供 Xpra/VNC/RDP 等协议使用。端口不直接暴露给 LAN，数据仍经过
agent mTLS。调用端必须经 dom0 policy，Relay/agent 还应限制允许的 target 和 port。agent 只拨
本机回环上的 5900–5910 与 10000–10010，排除已停用的 10005。

桌面使用独立的 `qubesair.ConnectDesktop+<remote-name>` Relay 入口，经
`qubesair.StreamDesktop` 连接 agent 内固定 `/run/qubes-air-desktop/xpra.sock`。
agent 核验 Unix 服务端 UID 1000，且只接受 Relay 与 `console-desktop` 身份；Xpra 必须独立
验证本机调用方 UID（[安全控制](security-controls.md)“Agent 身份与吊销”）。不允许调用者提供路径，
没有 TCP 回退。Salt 的入口安装与 dom0 policy 仍需同步，验收范围见
[Xpra 阶段记录](reviews/2026-10-24-xpra-session.md)。

控制台侧的流式调用是可选能力 `transport.StreamTransport`（`CallStream`），与只做一问一答的
`transport.Transport` 分开：gRPC `Client` 实现它；默认的 `NoopTransport` 校验名字后返回
`ErrNoTransport`；`FakeTransport` 不实现它。需要流的调用方应类型断言，拿不到就拒绝，而不是
退回缓冲式 `Call`。

### Appmenus / StartApp

`qubes.GetAppmenus` 枚举 `.desktop` 应用，`qubes.StartApp+<app-id>` 在远端 Xpra display
启动应用。传输对带 `+arg` 的服务保留参数；Relay 的 `GrpcProxy` 按 agent 的同一规则
（字符集 `[A-Za-z0-9._+-]`、不含 `..`、服务名连参数最多 128 字节）先行拒绝非法参数（exit 126），
不为它调用 `relay-call`。应用 ID 在浏览器、MCP、API/service 和 StartApp 同样校验，
限 1–113 字节，拒绝 `.` 或包含 `..`，为 `qubes.StartApp+` 留足前缀长度。
三个桌面入口只调用固定 `qubes-air-desktop` 客户端，经 Unix socket 连接 UID 1000 broker。
GIO 在非 root worker 内统一解析菜单、嵌套 ID、用户覆盖和 Exec 参数；不再创建动态
systemd unit 或使用 shell 解释 Exec。agent 的 ProtectHome/PrivateTmp 保持启用。
参数错误返回 64，不可用返回 69，操作失败返回 70，派发后结果不确定返回 75，错误 peer
返回 77。错误只写有界 stderr，调用者 stdin 不转交给桌面。Console 将非零结果返回为
HTTP 502，UI 展示错误并等待显式重试。成功仅表示 GIO 接受请求，不证明窗口可见。
broker 包含在 agent 包中但默认不启用；Xpra 部署/认证、持久 HOME 与完整桌面真机体验
仍待 GUI-01 后续验收，见[broker 边界](reviews/2026-10-24-desktop-broker.md)。

### UnlockData / RekeyData

`qubesair.UnlockData` 在远端打开（首次则为格式化）LUKS 数据盘：stdin 是该 Qube 自己的数据
密钥（DEK；stdin 连同末尾换行最多 4096 字节，超出或含 NUL 直接拒绝，不截断），stdout 是一行
`{"unlocked":bool,"detail":"..."}`，**始终 exit 0**，非零退出会被 invoker 当作错误而吞掉
stdout。它只格式化真正空白的盘；已经带非 LUKS 文件系统的盘一律拒绝覆盖。它和 RekeyData 都
拒绝服务参数，特权半段只能由外层经 systemd-run 进入（见
[安全控制](security-controls.md#数据盘迁移rekeydata)）。

`qubesair.RekeyData` 只被迁移路径调用：把旧 keyslot 换成 DEK，并报告旧槽是否已移除。二者都
**不是**"派生密钥回退解锁"——缺 DEK 走的是迁移，且迁移后旧槽必须被移除，否则保持 pending 并在
下次解锁重试移除。密钥语义与默认值见[架构](architecture.md)的远端服务小节与
[运行期默认值与数据库结构](runtime-defaults.md)。

调用方身份：任何链到 CA、角色为 Relay/Console 的客户端证书都能建隧道，但 agent 在执行前
（`internal/transport/grpc/server.go` 的 `authorizePrivilegedServiceCaller`，在 `handleForward`
的名字校验之后）只对**已验证链**上角色为 console、CN 恰为 `console-unlock` 的证书运行这两个服务；
`qubesair.BeginBootstrap` / `CompleteBootstrap` 同理只对 `console-bootstrap`。探测、续期、Relay
证书一律回 `denied`，不会进入 invoker。带 `+参数` 的形式（如 `qubesair.RekeyData+x`）按基础服务名
判断：专用身份照常放行，其它身份同样 `denied`；参数本身由服务脚本决定是否接受。两个 CN 定义在
`internal/pki/console_identity.go`，console 签发与 agent 校验共用。

### SSHProxy

`qubesair.SSHProxy` 由 `relay/transport/qubesair.SSHProxy` 实现，落在 Relay 上而不是远端
agent。dom0 先按原始调用评估 policy，再把 RemoteVM 请求改写到 Relay 的 transport 服务，
改写后不会重新评估 policy（`qubes-core-qrexec` 的 `AllowResolution.execute`）；因此
`dom0-scripts/policy.d/30-qubes-air.policy` 的 B 段只保留 `qubesair.SSHProxy` 的 `deny`
（第 71 行），不写 `allow`：任何直接以 Relay 为目标的调用都绕过 A 段的授权（包括 `ask`），
必须拒绝。当前部署的 transport 是 `qubesair.GrpcProxy`，同样没有直接调用放行。

### policy 授权但本仓库无脚本的服务

`dom0-scripts/policy.d/30-qubes-air.policy` 还授权了 `qubesair.Status`（第 49 行）、
`qubesair.Deploy`（第 55 行）、`qubesair.VaultRead`（第 88 行）、
`qubesair.GetCredential`（第 121 行）。它们的服务脚本**不在本仓库，也不在 `qubes-salt-config`**
（`qubes-salt-config` 的 `v0.1.0` 与 `main` 上都找不到），依据见[架构与信任边界](architecture.md)的"远端服务"一节。
本节只登记"policy 里有"，不等于已实现或已验收。其中 `qubesair.GetCredential` 是
`QUBES_AIR_TRANSPORT_VAULT_CERTS=true` 时向 vault 取 mTLS 材料的服务，在它有部署来源之前，
这个开关保持关闭，mTLS 材料走 cert/key/CA 文件路径。

## 证书验证

Agent 和 Relay 证书都链到 console CA。某些连接按裸 IP 发起，证书没有稳定 IP SAN，因此
实现使用自定义 `VerifyConnection` 对固定 CA 池做完整链验证，而不是无条件跳过 TLS 校验。

当前签发已分离 agent 的 ServerAuth 与 Relay/Console 的 ClientAuth；Console/Relay 客户端
要求目标证书为 agent 角色且 CN 匹配 `agent-<目标 qube>`。这一判定（链到本 CA、有效期、
ServerAuth、agent 角色、CN）只在 `pki.VerifyAgentChain` 实现一次：console 的探测、续期、
解锁与 `relay-call`、`pingcheck` 都用它校验对端，负例矩阵见
`console/backend/internal/pki/agentpeer_test.go`。

实际 agent 启动入口现在必须接入 CA 签名的短期撤销状态源；服务端角色校验不依赖注册表。
每次握手与长连接巡检都检查有效性，空闲接收会响应吊销取消。来源失效时拒绝调用；
配置、缓存/重放时间界限和公共 API 的语义见[安全控制](security-controls.md)。

Console CA 是高价值根。Relay/agent 只能提交 CSR，不能获得 CA 私钥或任意签发能力。

## Policy 原则

- `Ping` 可对受控 caller 和 `@tag:remote-zone` 放行；
- `Exec`、`FileCopy` 和 GUI/端口转发默认 `ask` 或更窄；
- Relay 不得直接调用 dom0 admin API；
- RemoteVM tag 用于覆盖新对象，不能使用不受支持的服务名 glob；
- 反向调用如果启用，最终目标固定，并必须再次经过 dom0 `ask`。

最终 policy 以 qubes-salt-config 部署到 dom0 的文件为准。

## 验收

执行 Exec 前必须显式启用服务并允许 `/usr/bin/id`；FileCopy 也需启用服务及允许目标目录。
默认仅 Ping 可用。Exec 使用 JSON 参数列表并继承 agent 沙箱，配置与限制见[安全控制](security-controls.md)。

```bash
qvm-prefs <remotevm> transport_rpc   # qubesair.GrpcProxy
qvm-prefs <remotevm> relayvm

qrexec-client-vm <remotevm> qubesair.Ping
printf '%s\n' '["/usr/bin/id"]' | qrexec-client-vm <remotevm> qubesair.Exec
```

更完整的逐层检查见[RemoteVM 自检](remotevm-selfcheck.md)。

## 剩余工作

统一维护在 [TODO](TODO.md)：SEC-01（授权/吊销）、SEC-02（特权执行）、QA-01（真机回归）、
GUI-01（桌面）、MCP-01（帧与输入）。ConnectTCP 目标/端口与拒绝路径也应纳入服务边界验收。
