# 升级与回滚 runbook

更新：2026-10-24。本文回答一个问题：**手上有一套跑着的 Qubes Air，怎么换到新版本，怎么退回来。**
它同时补上 [G-C3](../docs/production-readiness-gaps.md) 缺的升级契约和 [G-G2](../docs/production-readiness-gaps.md)
缺的兼容矩阵。

前提：这是 **Qubes AppVM + Salt** 的部署路径。仓库里的 `docker-compose.yml` 是开发环境，
[明确不是部署方式](local-dev.md)（第 40 行）；真正的控制台是 `qubes-salt-config` 的 `salt/qubesair`
部署的 systemd 服务，本仓库不复制第二份部署入口。

## 1. 制品与它们的钉法

发布产物（[release.yml](../.github/workflows/release.yml)）与它们在 Salt 里的键。
前四项位于 `cfg.qubesair`，四个 transport helper 位于 `cfg.remotevm.grpc.csr`：

| 制品 | 装在哪 | `salt/config.jinja` 的配置键 |
|---|---|---|
| `qubes-air-console`（linux/amd64，cgo） | 控制台 AppVM 的 `bin_dir` | `console_binary_source` + `console_binary_sha256` |
| `qubes-air-backup`（linux/amd64，cgo） | 备份 timer 所在的机器（由 `qubes-salt-config` 的 `salt/qubesair/backup.sls` 落盘） | `backup.binary_source` + `backup.binary_sha256` |
| `qubes-air-console-web.tar.gz`（vite `dist/` 的单个归档） | 控制台 AppVM 的 `web_root` | `console_web_source` + `console_web_sha256` |
| `qubes-air-agent_<version>_amd64.deb` | 每个 provision 出来的远端 qube | `agent_package_url` + `agent_package_sha256` + `agent_package_version` |
| `relay-call`（linux/amd64） | 独立 Relay 的持久 runtime | `relay_call_source` + `relay_call_sha256` |
| `relay-bootstrap`（linux/amd64） | 独立 Relay 的持久 runtime | `relay_bootstrap_source` + `relay_bootstrap_sha256` |
| `issue-relay-cert`（linux/amd64） | Console 的 CSR 签发入口 | `issue_bin_source` + `issue_bin_sha256` |
| `list-endpoints`（linux/amd64） | Console 的 endpoint 快照入口 | `list_endpoints_source` + `list_endpoints_sha256` |
| `SHA256SUMS` | 不作为制品安装 | 上面这些摘要的来源 |

当前工作流已包含四个 helper；历史 `v0.1.0` release 不包含它们。应在同一新版本的
文件和 `SHA256SUMS` 都实际发布后更新 pin，不得推测历史 URL 已有新文件。
helper 的构建身份查询和验证范围见[发布制品记录](reviews/2026-10-24-transport-release-artifacts.md)。

`SHA256SUMS` 不是形式主义：投递到 guest 的是**无认证的明文 HTTP**，钉在 cloud-init 身份文档里的
摘要是那条链路上唯一的完整性控制（[bootstrap-design](bootstrap-design.md) §6）。

`qubes-air-backup` 不走 guest 投递（cloud-init 那条链路不碰它）：它的摘要钉在
`cfg.qubesair.backup.binary_sha256`，URL 由 `backup.binary_source` 给，取的就是发布页 `SHA256SUMS`
里 `qubes-air-backup` 那一行。这条钉法是 M1-5 的备份 state 能启用的前提——那个 state 默认关闭，
要求操作者先准备好按摘要钉住的二进制，缺一项就以失败结束 run，而不是渲染一个"什么都没备份"的
绿色 timer。在它之前，这个二进制没有任何发布产物，只能手工交叉编译（G-G5），而它正是灾难恢复时
唯一能读出归档的程序。

控制台与 agent 升级先更新各自 pin，再应用状态：

```bash
sudo qubesctl --skip-dom0 --targets=<cfg.qubesair.qube> state.apply qubesair.console
```

控制台的升级机制是**文件替换 + 服务重启**，不需要重建模板或重启整个 AppVM（Salt 状态自己在
`console.sls` 第 33 行说明了这一点）；二进制经 `file.managed` + `source_hash: sha256=<pin>`
落地（同文件第 260-263 行），所以 pin 写错或制品被换掉会**拒绝写入**，而不是装上一个不明二进制。
web 归档同理（第 301-329 行），并且只在归档内容变化时才重新解包。

独立 Relay 使用 helper 的精确版本和摘要，不能依赖 Console 升级顺带替换。
更新四个 helper 的 pin 后，按 Salt 的
[桌面通道部署说明](https://github.com/slchris/qubes-salt-config/blob/main/docs/qubesair-desktop.md)
预览并应用对应 Console/Relay 状态，再核对实际文件的摘要和 `--version`。
已有流会继续持有旧的 `relay-call` 进程；新调用读取新文件，不能把文件更新视为已有流已升级。

## 2. 兼容边界（兼容矩阵）

### 2.1 线协议：console ↔ relay/agent

协议版本与构建版本是**两个**东西，这是刻意的（[frames.go](../console/backend/internal/transport/grpc/frames.go) 第 22-26 行）：

- `protocolVersion`＝`"v1"`（第 26 行）是线协议版本，**不随每次发布变化**；
- `BuildVersion`（第 40 行）只用于握手时的可观测性，**从不参与兼容判定**；
- 服务端能服务的版本是一个**集合** `supportedProtocolVersions`（第 33 行），不是相等判断，
  目的正是"升级不需要 flag day"：一个同时会说 v1 和 v2 的构建，允许两侧以任意顺序升级。

| console 的协议集合 | 对端版本 | 结果 |
|---|---|---|
| 含对端版本 | `v1` | 握手通过，日志记录对端 build（`server.go:404-406`） |
| 不含对端版本 | 其它 | 拒绝，**先回一条带原因的 `CodeProtocolMismatch`** 再断流（`server.go:388-398`），日志给出"支持的版本"清单 |
| 对端版本为空 | — | 同上路径，提示信息按"未上报版本"处理 |

因此**协议不是升级顺序的约束**，只要新构建仍列出旧版本。真正的顺序约束来自下面三条（§2.2–§2.4）。

### 2.2 数据库 schema：前向单向

`SchemaVersion` 是编译期常量（[database.go](../console/backend/internal/database/database.go) 第 232 行），
存在 SQLite 的 `user_version` 里（`UserVersion`，第 351 行）。打开一个**更新**版本的库会被拒绝：

> `database schema version N is newer than this console supports (M); upgrade the console before opening this database`
> （`applySchemaVersion`，第 330 行）

这条规则决定了一切：**升级过 schema 之后，回滚二进制不是回滚，而是让控制台起不来。** 所以
"回滚"在 schema 变更后只有一个手段——从备份恢复（见 §4）。

当前是 schema 6：
- 3 在 2 的基础上给 `bootstrap_tokens` 加了 `placeholder_spki_sha256`（bootstrap 对端 pin，见 §2.4），纯加列，
  已有行保留、pin 为空。
- 4 新增 `audit_events` 表（持久化的 API 审计轨迹），纯加表，不动已有行；升级后该表为空，升级前的审计
  只在当时的日志里。库里若已有列不同的同名表（未发布构建留下的），控制台拒绝打开并点名列差异，
  `user_version` 保持原值。
- 5 新增告警事件、确认与 webhook outbox 表，并把 webhook 目标迁移到控制台凭据命名空间；迁移保留
  原密文与 `key_version`。
- 6 给 `jobs` 加 `log_created_at` / `log_pruned_at`，用于区分 job 日志“从未写入 / 已过期 / 恢复后丢失”。

v2 → 当前、v3 → 当前的迁移与“再次打开无变化”由 `internal/database/database_upgrade_test.go` 与
`audit_upgrade_test.go` 对冻结的 v2 夹具（及由它构造的 v3 状态）验证；v2 库的备份恢复后打开即升级由
`cmd/qubes-air-backup/upgrade_test.go` 验证。

### 2.3 API 与前端

前端与二进制必须**同批**升级：前端只讲 `/api/v1`，两者来自同一次 release。

### 2.4 bootstrap 对端 pin：agent 包先于控制台

从 schema 3 起，控制台只在对端出示“由该 qube 的一次性 token 派生的占位证书”时才完成首次
bootstrap 握手（[安全控制](security-controls.md)“Bootstrap 首次连接”）。这让两侧不再对称：

| 控制台 | guest 里的 agent 包 | 首次 bootstrap |
|---|---|---|
| 新（pin） | 新（token 派生占位证书） | 正常 |
| 旧（不校验对端） | 新 | 正常：旧控制台本来就不校验占位证书，新 agent 对它照常工作 |
| 新 | **旧（随机占位证书）** | **永远失败**：pin 不符，bootstrap 反复记为 `unreachable`，日志 `refusing the listener … does not match the pin` |

所以 **agent 包必须先于控制台、或与控制台同一次 `state.apply` 升级**。已经拿到证书的 qube 不再走
bootstrap，不受影响。2026-10-19 的真机复验确认了这条顺序：当前 console 拒绝 `3d4fdad`（早于 `f34f343`）
并报 pin 不符；换用同一 revision 构建的 agent 包后 bootstrap 成功
（[记录](reviews/2026-10-19-current-main-real-machine.md)）。

同一版本还收紧了**启动期**的授权校验（`qrexec.ValidateAgentGrants`）：`agent_allowed_services`
里的服务名必须过传输层名字白名单且不重复，`agent_exec_allow` / `agent_filecopy_roots` 不得有重复项、
不得含任何控制字符（含制表符、DEL）。不满足时**控制台拒绝启动**并在报错里指出字段与值。
qubes-salt-config 出厂值（`v0.1.0` 与 `main` 的 `salt/config.jinja`：服务
`qubesair.Ping,qubesair.UnlockData,qubesair.RekeyData`、两个路径表为空）不受影响；只有手工改过这些
pillar 的部署需要先核对。路径表不空而服务表里没有对应的 `qubesair.Exec` / `qubesair.FileCopy` 时
只告警（`WARNING: agent grants:`），不拒绝启动。

升级那一刻**还没完成 bootstrap 的 qube**（token 最长 1 小时有效）一律 fail closed：它们的 token 在
schema 3 之前签发、没有 pin，控制台报 `not_configured`、原因写“predates peer pinning; re-provision
it”，并且不会拨号。处理方式是重新 provision（resume 或重建 compute）以签发带 pin 的新 token；
不要试图手工补 pin——guest 里的旧 agent 也出示不了匹配的密钥。

### 2.5 浏览器会话时长（本版本起）

- 浏览器 session 默认 **30 分钟**（此前固定 12 小时），设置页的 Session Timeout（5–1440 分钟）
  开始真正生效。升级后操作者会比以前更早被要求重新输入 token；需要更长时在设置页调大，
  保存即对新 session 生效，已签发的 session 不会被延长。
- 旧版本的设置页不校验这个值，库里可能存着越界的数。控制台**不会因此拒绝启动**：启动日志
  打一条 `WARNING: settings: stored session timeout: invalid session timeout: …`，session 回退
  30 分钟，设置页也显示 30；在设置页保存一个 5–1440 的值即消除告警。
- 重启仍会清空所有 session（session 只存在内存里）。

### 2.6 桌面流：Console、Relay 与 agent 使用同一固定 service

桌面流使用 `qubesair.StreamDesktop`，agent 只连接 UID 1000 所有的
`/run/qubes-air-desktop/xpra.sock`。Relay 入口为 `qubesair.ConnectDesktop+<remote-name>`，
其 `relay-call` 必须支持 `-stream <target> desktop`。旧 TCP 10005 在 Relay 与 agent 两端均被拒绝。

升级时先交付新 agent 与已认证的 Xpra 会话，再同步 Console、relay-call 和 Salt 的 Relay 入口与
dom0 policy；版本不一致或会话未就绪时桌面流失败关闭，没有 TCP 回退。单独回滚任一侧不会恢复桌面，
回滚必须使用同一套已验收版本。桌面 unit 现包含非 root Xpra/broker 会话管理，要求 Xpra 6.5.5
与 PyGObject ≥3.44.2；实际验收依赖为 Debian 13 的固定上游包。现有包仍默认禁用桌面，生产部署
与持久 HOME 尚未交付，见 [会话策略记录](reviews/2026-10-24-desktop-session-policy.md)。

## 3. 升级顺序

升级控制台前必须先填好 Proxmox endpoint 名单（`orchestrator.proxmox_allowed_hosts`，或环境变量
`QUBES_AIR_PROXMOX_ALLOWED_HOSTS`，逗号分隔）。名单默认为空，会拒绝所有 Proxmox endpoint；
创建/更新 Zone 与读取凭据前都会校验，所以已有 Zone 也会失败关闭。私网 IP/网段必须显式列出，
CIDR 只匹配直接写 IP 的 endpoint，主机名要逐个列出；启动日志会列出不在名单里的已有 Zone。
做法见[安全控制](security-controls.md)“Proxmox 管理连接”。

1. **先备份**（schema 升级前必做，不是可选项）：
   ```bash
   export QUBES_AIR_BACKUP_PASSPHRASE='...'
   qubes-air-backup create \
     -db /rw/config/qubesair/qubes-air.db \
     -out /secure/offhost/qubesair-$(date +%Y%m%dT%H%M%S).qab
   ```
   口令从环境变量读（命令行会被同机 `ps` 看到），输出 `O_EXCL` + `0600`。
   细节与恢复步骤见[灾难恢复](disaster-recovery.md)。
   从凭据 API 保留命名空间之前的版本升级时（G-D8），在备份之后、换二进制之前，按
   [安全控制](security-controls.md)“升级前核查”以控制台服务用户跑那两段只读 SQL（先确认 unit 已加载），第一段
   除已判定为运维行的 `NON-ASCII` 行外 `flags` 全部为空、第二段没有输出再继续。新版本遇到不是控制台写的同名行会拒绝签发和解锁（见 §5）。
2. **控制台**：改 `console_binary_*` 与 `console_web_*` 两组 pin → `state.apply qubesair.console`。
   两个制品必须同批改，理由见 §2.3。**跨过 schema 3（bootstrap 对端 pin）的这次升级**，
   `agent_package_url/sha256/version` 必须在同一次（或更早的）`state.apply` 里指向带 token 派生
   占位证书的 agent 包，否则之后新建的 qube 都完不成 bootstrap（§2.4）；升级前后正在 bootstrap
   的 qube 需要重新 provision。
3. **验证**（见 §3.1）。
4. **agent/relay 侧**：改 `agent_package_url/sha256/version` → 重建 compute。注意它们的生效路径：
   这三个键由 Salt 渲染进**控制台的环境**（`QUBES_AIR_AGENT_PACKAGE_*`，经 `EnvironmentFile=` 注入，
   见 `salt/qubesair/console.sls` 第 365-367 行），控制台在**生成身份文档时**把它们交给新 provision
   的 VM。所以改完必须重新 `state.apply`（否则控制台进程里还是旧值），而**既有 qube 不会自己换
   agent**——它们的"生效范围"是之后新建/重建的 compute（[runbook](runbook-remotevm.md) 第 151-157 行
   的回滚指示也正是"重建 compute"）。按 §2.1，协议不约束它与控制台的先后；但 §2.4 要求 agent 包
   不晚于控制台（新 agent 包对旧控制台兼容，反之不行）。

### 3.1 怎么确认升级成功（今天可用的手段）

- `/health`：`status` 是否为 `healthy`、`database` 是否为 `connected`、`worker.dispatcher` 是否为
  `alive`（`disabled` 表示编排被关掉，那是配置不是故障）。该检查会真的写一行探测标记再读回，
  并对调度器心跳判活（[灾难恢复](disaster-recovery.md) 第 69-72 行）。
- **持久化审计**（schema 4 起）：`/health` 的 `audit_trail` 应为 `ok`。`degraded` 表示最近一次审计落库失败
  或有事件被丢、此后没有成功写入（日志里有 `audit: … audit write(s) lost`）；它只是信息，不会让 `status`
  变成 `unhealthy`，JSON 审计行照写。见[安全控制](security-controls.md)“持久化审计”。
- **构建身份**：`/health` 的 `version` / `revision` / `build_time` / `tree` 四个字段就是这次构建的
  自我标识，与制品 `--version` 打印的是同一组值（同一份链接期注入，同一份 `buildinfo.Get()`）；
  命令与实测输出见 §3.2。
- 二进制摘要：把 `bin_path` 上的文件算 sha256，与 `console_binary_sha256` 逐字比对。**两条都要看**：
  摘要证明盘上的**文件**是那份制品，构建身份证明**跑着的进程**是那一份——只对摘要分不清"制品换对了
  但服务还在跑旧二进制"（服务没重启，或重启后被 preflight 拦下）。
- 服务状态：`systemctl status qubes-air-console`；启动脚本每次开机从 `/rw/config/rc.local` 拉起，
  并且有一道 preflight 会**拒绝启动配置不全的控制台**（`console.sls` 第 14、18 行），所以
  "起了但立刻退出"通常就是配置缺键。
- 前端：浏览器强制刷新后确认页面能加载（旧前端配新后端会在 API 变更时表现为 400/404）。
  页眉右侧显示的版本应与 `/health` 的 `version` 逐字相同；页眉**没有**版本也是有效答案——说明服务没答上，或跑着的是一个没注入构建身份的二进制（§3.2）。

### 3.2 读构建身份：运行中的服务 / 发布制品

控制台二进制在**链接期**被写入三项元数据（包 [internal/buildinfo](../console/backend/internal/buildinfo/buildinfo.go)；
注入点是 `Makefile` 的 `build-backend` 与 [release.yml](../.github/workflows/release.yml) 的
Build console binary 步骤），`/health` 与 `--version` 报的是同一组。`qubes-air-backup` 走**同一份**
注入（`Makefile` 的 `build-backup`、release.yml 的 Build backup binary 步骤），`--version` 报同样
四个字段。`relay-call`、`relay-bootstrap`、`issue-relay-cert`、`list-endpoints` 也通过
同一脚本注入并提供 `--version`；查询在 stdin、数据库、凭据和 qrexec 处理之前返回：

| 字段 | 来源 | 读法 |
|---|---|---|
| `version` | `git describe --tags --always --dirty`，**原样**不重写 | tag 构建＝tag 本身（`v1.2.3`）；tag 之后＝`v1.2.3-4-gabcdef`；工作树有未提交改动＝结尾多一个 `-dirty` |
| `revision` | `git rev-parse HEAD` | 完整 commit，不是缩写 |
| `build_time` | 链接时刻，RFC 3339 UTC | 同一 commit 的两次构建靠它区分 |
| `tree` | 从 `version` 的 `-dirty` 后缀解析 | `clean` / `dirty`；**未注入时是 `unknown`**——不知道就不说成 `clean` |

**从运行中的服务读**（`/health` 无需 token，docker-compose 的 liveness probe 走的就是它）：

```console
$ curl -s http://127.0.0.1:8080/health
{"status":"healthy","database":"connected","worker":{"dispatcher":"disabled","queued":0,"running":0},"version":"a70df74-dirty","revision":"a70df74c78ee729aedc1eedeb59f0c5cb1811cbc","build_time":"2026-09-22T12:21:38Z","tree":"dirty"}
```

上面是本机实测（`make build-backend` 从**有未提交改动的工作树**构建，所以 `version` 以 `-dirty`
结尾、`tree` 是 `dirty`；`dispatcher` 是 `disabled`，因为复现环境按 compose 的默认关掉了编排）。
这次实测早于 schema 4；之后的构建在末尾多一个 `"audit_trail":"ok"`，其余键不变。

**从发布制品读**（不读配置、不连库，打印完即退出，可以在一台还没部署的机器上跑）：

```console
$ ./qubes-air-console --version
qubes-air-console version=v1.2.3 revision=a70df74c78ee729aedc1eedeb59f0c5cb1811cbc build_time=2026-09-22T12:30:00Z tree=clean
```

上面是 tag 构建的实测形状：`version` 就是 release 的 tag，`tree=clean`。两边的四个值逐字相同，
才说明跑着的确实是那份制品；`revision` 对得上发布页/`git log`、`build_time` 与制品构建时间不矛盾，
才排除"拿着旧二进制当新版本"。

`qubes-air-backup --version` 打印的是同一组字段（同一份 `buildinfo`、同一行格式），所以在备份机器上
用同样的命令读同一份构建身份：它既说明那个二进制是发布制品，也是和 `backup.binary_sha256` 钉的
文件对上的读数。

发布流程自己会校验这件事：release.yml 的 Console、backup 和四个 helper 都调用同一个
`scripts/build-release-binary.sh`，它在打包前把制品的 `--version` 读回来，**逐字段**检查——`version`
必须等于本次 release 版本、`revision` 与 `build_time` 不得是 `unknown`、`tree` 必须是 `clean` 或
`dirty`，任一不满足就 `FATAL` 失败、不发版（每个字段是独立的 `-X`，只查 `version` 会漏掉兄弟 flag
的拼写错误）。这些二进制走同一份校验；"制品四个字段齐全"
不是靠人记得。

页眉（Header）显示的版本就是同一份 `version`：它启动时读 `/health`，`unknown` 或服务不可达时**不显示**任何版本，而不是退回一个常量。

**未注入的二进制读得出来是未注入**：不带 `-ldflags` 的普通 `go build ./cmd/server` 三个字段都是
`unknown`（同一份代码的实测输出）：

```console
$ go build -o /tmp/qubes-air-console ./cmd/server && /tmp/qubes-air-console --version
qubes-air-console version=unknown revision=unknown build_time=unknown tree=unknown
```

`unknown` 的语义是"这个二进制没有构建身份"，不是"版本号叫 unknown"：看到它就别用 `version` 判断，
回到 sha256。反过来，改造前 `/health.version` 恒为编译期常量 `0.1.0`——那才是"看起来像版本"的假答案
（G-H8）。另外，`console/backend/Dockerfile.dev`（`docker compose` 的开发镜像）**故意**不带注入：
镜像与挂载里都没有 `.git`，它报 `unknown` 是实话，且它不是生产制品。

## 4. 回滚

| 情形 | 手段 | 验证 |
|---|---|---|
| schema **未**升过（新旧 `SchemaVersion` 相同） | 把两组 pin 恢复到上一组值 → 重新 `state.apply`（`source_hash` 会拒绝不匹配的制品）→ 重启服务 | `/health` healthy；二进制 sha256 等于旧 pin；且 `/health` 的 `version`/`revision` 等于**旧制品** `--version` 报的值（§3.2）——这一步才证明回滚的进程真的换回去了 |
| schema **已**升过 | **只能**从备份恢复：`qubes-air-backup restore -db … -in … -force`（[灾难恢复](disaster-recovery.md) 第 58-65 行），并确保进程持有**同一把** keyring 密钥 | `/health` healthy，且能真的提交一个 job |
| 单个 compute 故障 | 先 suspend/resume，不要删 data disk（[runbook](runbook-remotevm.md) 第 151-157 行） | — |
| agent 发布故障 | 恢复上一组 `agent_package_*` 后**重建** compute（同上）。控制台在 schema 3 及以上时，回退目标必须仍是带 token 派生占位证书的包，否则新 compute 完不成 bootstrap（§2.4） | 新 compute 上的 agent 能完成 bootstrap 与探测 |
| 协议不匹配 | 两侧版本集合无交集：把有交集的那一侧升（或降）回去 | 握手日志出现 `relay %q connected (protocol …)` |

回滚的顺序与控制台升级相反：**先恢复 pin 再重启服务**，不要先停服务再慢慢找旧制品——停机期间
任何正在跑的 job 都不会自己恢复（runner 重启后不重新装载排队 job）。

## 5. 失败模式速查

| 现象 | 多半是 | 处理 |
|---|---|---|
| `state.apply` 报 `source_hash` 不匹配 | pin 与实际制品不一致（写错摘要、或制品被替换） | 用发布页的 `SHA256SUMS` 重新核对摘要，不要绕过校验 |
| 服务启动后立刻退出 | preflight 拒绝：`config.jinja` 缺键或路径不存在 | 看 `systemctl status` / journal 里的 preflight 输出 |
| 控制台报 schema 更新而拒绝启动 | 回滚错了方向（二进制旧、库新） | 按 §4 第二行处理：恢复备份，或把二进制升回 |
| 远端 qube 连不上 | agent 版本/协议不在 console 的集合里 | 看握手日志的 `rejecting relay …`（带支持版本清单） |
| 页面能开但接口全 404/400 | 前端与二进制不同批 | 两组 pin 一起改 |
| 升级后新 qube 一直 `unreachable`，日志 `refusing the listener … does not match the pin` | guest 装的是早于 pin 的 agent 包（§2.4） | 把 `agent_package_*` 指向新包、`state.apply`，再重建这些 compute |
| 升级后某 qube 的 bootstrap 报 `not_configured`，原因 `predates peer pinning` | 升级时它的 token 还没兑换 | 重新 provision 该 qube（新 token 带 pin） |
| 升级后控制台起不来，报错含 `agent_allowed_services` / `agent_exec_allow` / `agent_filecopy_roots` 与 `is not a valid qrexec service name`、`is listed twice` 或 `contains a control character` | pillar 里的授权值过不了新的启动校验（§2.4） | 按报错修正对应 pillar 值后重新 `state.apply`；出厂默认值不会触发 |
| 升级后浏览器很快要求重新输入 token | session 默认从 12 小时降为 30 分钟（§2.5） | 在设置页把 Session Timeout 调到需要的值（最多 1440 分钟） |
| 启动日志有 `WARNING: settings: stored session timeout` | 旧版本存下的越界值；session 已回退 30 分钟 | 在设置页保存一个 5–1440 的值 |
| 启动日志列出了不在名单里的 Zone，或 zone 容量/置备报 `proxmox endpoint host is not in the allowlist` | 未配置 `orchestrator.proxmox_allowed_hosts`，或该 Zone 的 endpoint 主机不在其中 | 把错误里点名的 host 加入 `orchestrator.proxmox_allowed_hosts` / `QUBES_AIR_PROXMOX_ALLOWED_HOSTS`（私网 IP/网段也需显式列出，CIDR 只匹配直接写 IP 的 endpoint），重新 `state.apply` |
| provision、解锁、证书签发或续期失败，journal 里有 `SECURITY: pki: console credential is ambiguous` | `credentials` 表里有控制台没写过、却对得上它某个密钥名称的行（多出一行同名行、大小写或字符变体、类型不是 `pki`）。控制台从这一版起拒绝使用这类名称，而不是取最新的一行 | 错误里列出了涉及行的 ID。停止控制台，先备份，再按[安全控制](security-controls.md)“Console API 凭据”的核查步骤判断哪一行不是控制台写的，离线删除它。不要为了让服务跑起来而删掉真正的那一行：删 DEK 会让该盘不可恢复，删一半 CA 会让签发停止 |

## 6. 验收边界与剩余事项

- **完整接管与回滚仍需单独验收**：§3、§4 定义升级与恢复契约；
  [已记录的离机恢复和在线 Ping](reviews/2026-10-23-restored-agent-probe.md)不代表入口、
  吊销服务及单写入方已经完成灾难接管。旧盘 DEK 迁移也仍属 M1-9。
- **备份调度已有受控真机记录**（M1-5）：开机与受控 timer 触发见
  [生产闭环记录](reviews/2026-10-23-production-closure.md)。留存和恢复步骤见
  [灾难恢复](disaster-recovery.md)；升级前仍须创建并核验本次备份。
- **正式发布与 provider 生命周期分别验收**（M1-10 / G-C4）：
  [v0.2.1](https://github.com/slchris/qubes-air/releases/tag/v0.2.1) 已发布八项部署制品和
  `SHA256SUMS`，并包含 release URL 安装修复。制品可下载和隔离安装成功不能替代正式 URL
  的真机 provision → suspend → resume → purge；该生命周期继续保持未闭环。
