# 快速入门

## 只运行控制台

```bash
git clone https://github.com/slchris/qubes-air.git
cd qubes-air
docker compose up
```

打开 <http://127.0.0.1:5173>，使用 token `devtoken`。本地栈关闭真实编排，不会操作云资源。
更多说明见[本地开发](local-dev.md)。

## 真机前置条件

- Qubes OS R4.3，支持 `RemoteVM`；
- 一台独立的控制台 AppVM、一台独立 Relay 和一个无网络 vault；
- 当前已验证的 provider 是 Proxmox；
- 可用的 Proxmox cloud-init 模板和局域网 artifact store；
- [qubes-salt-config](https://github.com/slchris/qubes-salt-config)，它是 Qubes 侧模板、
  systemd unit、qrexec 服务和 dom0 policy 的唯一来源。

## 部署顺序

1. 按 qubes-salt-config 的安装与 deployment checklist 配置 Qubes 环境。
2. 在 `salt/config.jinja` 中设置控制台、Relay、RemoteVM gRPC、agent artifact 和 Proxmox 参数。
3. 构建并发布 agent 包，记录脚本输出的 URL、SHA256 和版本：

   ```bash
   make release-agent VERSION=<version>
   ```

4. 部署或升级控制台。默认只监听 `127.0.0.1:8080`；监听其他地址时，没有 API token、
   仍使用内置开发加密密钥或 CORS 为 `*`，三者任一未满足都会拒绝启动（`allow_insecure_bind` /
   `QUBES_AIR_ALLOW_INSECURE_BIND` 只供一次性本地开发）。生产环境至少要设置 API token、
   32 字节加密密钥、受限 CORS，且不能复用 `docker-compose.yml` 的开发值。
   启用真实编排前，配置 guest 可达的 `QUBES_AIR_AGENT_REVOCATION_URL`；使用 SSH snippet
   上传时配置已核验的 known_hosts，私有 PVE CA 通过 Zone `config.proxmox.ca_pem` 提供。
   升级已有部署前先填写 `orchestrator.proxmox_allowed_hosts`（或 `QUBES_AIR_PROXMOX_ALLOWED_HOSTS`），
   列出允许接收 Proxmox 凭据的主机名、IP 或网段；名单为空会拒绝所有 Proxmox endpoint。
   具体要求见[安全控制](security-controls.md)。
5. 在 Web UI 中依次创建 Infrastructure、Credential、Zone 和 Qube。
6. 等待 provision job 完成，并确认 Qube 的 `agent_health` 变为 `healthy`。
7. 确认 dom0 已出现 RemoteVM，且 transport 使用 `qubesair.GrpcProxy`：

   ```bash
   qvm-ls --class RemoteVM
   qvm-prefs <remotevm> relayvm
   qvm-prefs <remotevm> transport_rpc
   qvm-prefs <remotevm> remote_name
   ```

## 验收

从被 policy 允许的本地 AppVM 执行：

执行 Exec 前必须显式启用服务并允许 `/usr/bin/id`；FileCopy 也需启用服务及允许目标目录。
默认仅 Ping 可用。Exec 使用 JSON 参数列表并继承 agent 沙箱，配置与限制见[安全控制](security-controls.md)。

```bash
qrexec-client-vm <remotevm> qubesair.Ping

printf '%s\n' '["/usr/bin/id"]' |
  qrexec-client-vm <remotevm> qubesair.Exec
```

`Ping` 应返回单行 `pong <remote_name> <unix_ts>`（契约见 `remote/qubes-rpc/qubesair.Ping` 第 10 行）；
`Exec` 应返回远端命令输出。执行与文件操作默认可能触发 dom0 的
`ask`，这是安全策略，不是故障。

逐层排错用[自检清单](remotevm-selfcheck.md)，完整操作见
[RemoteVM runbook](runbook-remotevm.md)。

## 下一步

- [了解架构与信任边界](architecture.md)
- [配置凭据和密钥轮换](credential-vault.md)
- [Provider 原生编排](provider-design.md)
- [查看后续 TODO](TODO.md)
