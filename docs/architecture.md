# 架构与信任边界

## 目标

Qubes Air 让本地 Qubes AppVM 通过熟悉的 qrexec 接口使用远端普通 Linux VM，同时保留
本地 dom0 的 policy 决策，并把基础设施凭据、传输身份和远端工作负载分开。

当前已验证 provider 为 Proxmox。GCP 和 AWS 仍不完整。

## 组件

| 组件 | 职责 | 不应持有 |
|---|---|---|
| dom0 | RemoteVM 元数据、qrexec policy、调用改写 | 云凭据、CA 私钥、远端数据密钥 |
| console AppVM | Web/API、provider 原生编排、PKI、健康探测、证书续期 | Relay/agent 私钥 |
| vault | 存放人工管理的云凭据；无网络 | 工作负载数据 |
| Relay AppVM | 接收 RemoteVM 改写调用，经 mTLS 连接 agent | 云 API 凭据、console CA 私钥 |
| RemoteVM | dom0 中的远端身份记录；不可启动 | 任何运行时数据 |
| remote agent | 执行允许的服务，承载文件/TCP 流 | 云凭据、console CA 私钥 |
| Proxmox | 提供计算、持久盘和 cloud-init | LUKS 明文密钥、agent 私钥 |

Qubes 侧部署由独立的
[qubes-salt-config](https://github.com/slchris/qubes-salt-config) 管理。本仓库负责应用、
transport、agent、provider 适配器和打包。

## 两条路径

### 控制面

```mermaid
flowchart LR
  Browser["浏览器"] --> API["Console API"]
  API --> Adapter["provider adapter（按 zone）"]
  Adapter --> Proxmox["Proxmox API"]
  Proxmox -->|"cloud-init：CA、一次性 token、artifact digest"| Agent["agent :8443"]
  API -->|"bootstrap / health / cert renewal / data unlock"| Agent
```

控制台创建 Qube 后：

1. 生成短期单次 bootstrap token；
2. 把公开 CA、token、agent 包 URL/SHA256 写进 cloud-init；
3. agent 在 guest 内生成私钥和 CSR；
4. 控制台主动连接 agent，消费 token 并签发证书；
5. 后续连接使用 mTLS，token 不再参与；
6. 控制台触发受限 qrexec 服务，在 dom0 注册 RemoteVM；
7. Relay 定时从控制台拉取 `remote-name -> ip:port` 端点。

### 数据面

```mermaid
flowchart LR
  Caller["调用方 AppVM"] -->|"qrexec"| Policy["dom0 policy"]
  Policy --> Rewrite["RemoteVM transport_rpc 改写"]
  Rewrite --> Relay["Relay / qubesair.GrpcProxy"]
  Relay -->|"mTLS"| Agent["远端 agent"]
  Agent --> Service["allowlist 中的服务"]
```

控制台只参与端点发布和证书签发，不在每次调用的数据面。Relay 使用自己生成、由控制台 CA
签发的客户端证书；私钥不离开 Relay。

## RemoteVM 语义

RemoteVM 不是一台本地 VM，而是一条包含 `relayvm`、`transport_rpc` 和 `remote_name` 的
元数据记录。对它的 qrexec 请求由 dom0 改写为发给 Relay 的 transport 调用。

因此：

- 不要对 RemoteVM 执行 `qvm-start`、`qvm-shutdown` 或 `qvm-kill`；
- start/stop 按钮操作的是云端计算实例，不是 dom0 的 RemoteVM 对象；
- 允许哪些 caller、target 和 service，由本地 dom0 policy 决定；
- 远端不是另一个 Qubes 系统，没有第二个 dom0 policy。

## 远端服务

| 服务 | 用途 | 默认风险处理 |
|---|---|---|
| `qubesair.Ping` | 连通性与身份检查 | 可按 tag 放行 |
| `qubesair.Exec` | 在 agent 沙箱内执行允许程序 | dom0 默认 `ask`；agent 侧默认**关闭**，需在 agent.env 设 `QUBESAIR_EXEC_ALLOW`（允许的可执行文件列表） |
| `qubesair.FileCopy` | 在 agent 沙箱内 push/pull 文件 | dom0 默认 `ask`；agent 侧默认**关闭**，需设 `QUBESAIR_FILECOPY_ROOTS`（允许的绝对目录列表，经 realpath 校验） |
| `qubesair.ConnectTCP` | 在 mTLS 通道内流式转发 TCP | 只允许显式目标/端口 |
| `qubesair.ConnectDesktop` | 经 mTLS 连接固定 Xpra Unix socket | Relay/专用 Console 身份、UID 1000 对端检查；待 Salt 与生产会话部署 |
| `qubes.GetAppmenus` | 枚举远端桌面应用 | 无私密参数 |
| `qubes.StartApp` | 在 Xpra display 启动应用 | app id 严格校验 |
| `qubesair.UnlockData` | 解锁/初始化 LUKS 数据盘 | 控制台读取该 Qube 自己的数据密钥（DEK）经 mTLS 下发；**没有解锁用的回退路径**——缺 DEK 即走一次性迁移，用 legacy master 派生密钥把盘 rekey 到该 DEK，派生密钥只是迁移凭据 |
| `qubesair.RekeyData` | 迁移时把旧 keyslot 换成 DEK，并报告是否已移除旧槽 | 只由迁移路径调用；旧槽未移除时保持 pending，下次解锁重试移除 |

> **UnlockData 的密钥语义（易误读，以代码为准）**：master secret 只读、只用于迁移、
> **永不自动创建**；缺 master 时迁移报错并让磁盘保持关闭，而不是退回派生密钥解锁。
> 见 `console/backend/internal/service/datakey.go`（`:19-24`、`:56-92`）与
> `console/backend/internal/service/agentunlock.go`（`:145-156`、`:266-294`）。
> 运维默认值与 LUKS/DEK 相关的取值见[运行期默认值与数据库结构](runtime-defaults.md)。

> **dom0 policy 里还有上表未列的规则**：`dom0-scripts/policy.d/30-qubes-air.policy` 另外放行
> `qubesair.Status`（第 49 行）、`qubesair.Deploy`（第 55 行）、
> `qubesair.VaultRead`（第 88 行）、`qubesair.GetCredential`（第 121 行），并在 B 段显式拒绝
> 任何 qube 直接调用 Relay 上的 `qubesair.SSHProxy`（第 71 行；RemoteVM 改写不重新评估 policy，
> 不需要也不能为它写 `allow`）。
> 其中只有 `qubesair.SSHProxy` 有实现（`relay/transport/qubesair.SSHProxy`）。其余四个服务的脚本
> **既不在本仓库，也不在 `qubes-salt-config`**：在它的 `v0.1.0`（`db1b68d`）与 `main`（`464ef0f`）
> 上 `git grep` 都找不到这四个服务的脚本，它的 `salt/config.jinja` 还写明 `qubesair.Status` 尚未实现。
> 也就是说，这几条 policy 授权的服务两个仓库都没有提供，排查时不要假设能在哪个仓库里找到它们。
> `qubesair.GetCredential` 是控制台和 Relay 在 `QUBES_AIR_TRANSPORT_VAULT_CERTS=true` 时向 vault
> 取 mTLS 材料所调用的服务；由于没有部署它的 state，这个开关要保持关闭（代码默认和
> `qubes-salt-config` 的 `remotevm.grpc.vault_certs` 默认都是关闭）。开关打开而取不到证书时，
> 控制台退回 `NoopTransport`，Relay 客户端拨号失败，两边都不会建立连接。
> 对应地，本仓库实现的 `qubesair.RekeyData` 只在迁移路径被调用。

## 存算分离与加密

Proxmox provider 把短生命周期计算 VM 和持久数据盘分开：

- suspend 销毁计算资源、保留数据盘；
- resume 从模板重建计算 VM 并挂回同一数据盘；
- 数据盘可使用 LUKS，默认策略可由 `QUBES_AIR_ENCRYPT_DATA_DEFAULT` 控制；
- agent 身份跟内容/实例绑定，resume 时由现行 bootstrap/续期流程恢复，不复制私钥。

计算实例与数据盘的身份记录在 console 的 `qube_infra` 表中，是唯一真源；编排不依赖
Terraform/OpenTofu，也没有 state 文件。设计见 [Provider 原生编排](provider-design.md)。

## 安全边界

1. **本地 dom0 是正常 RemoteVM 调用的授权根。** agent 校验客户端 CA、用途、角色、签名撤销
   状态与服务 allowlist；客户端校验目标身份。Provider 的 HTTPS 与 SSH 也强制服务器身份验证。
   生效时限、信任配置和失败行为见[安全控制](security-controls.md)，不等于逐对象授权。
2. **远端和云平台不可信。** 敏感数据必须在上传前加密；销毁依赖丢弃本地密钥，而不是覆写
   云盘。
3. **console 是高价值控制面。** 它持有 CA 和基础设施权限，应是专用 AppVM，API 必须认证、
   CORS 必须收敛。
4. **Relay 是受限数据面。** 它能发起已授权远端调用，但不应获得云凭据或 CA 签发权。
5. **反向调用默认不可信。** 如果启用远端到本地的调用，最终必须再次经过 dom0 `ask`。
