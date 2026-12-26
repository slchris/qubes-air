# 运行期默认值与数据库结构

更新：2026-09-22。本文件登记**代码里真实生效**的运维默认值与 SQLite 表结构，每条都给出
`文件:行号`。它回答的问题是"文档能对，但核查者无法从文档反查到代码位置"。

> 范围与判据：只写从当前代码读到的值。**凡本文件未列的默认值一律以代码为准**；本文件不描述
> 部署实例的真实配置（env / `config.example.yaml` 里的值），也不替代各专题文档的契约说明。
> 表中位置均相对仓库根；行号对应仓库当前提交，改代码后须在同一 commit 同步本文件。上次全量核对
> 的基线与 Sprint 1 一致（`fae0aea`）；其后 `internal/config/config.go`、`cmd/server/main.go`、
> 本次的 `internal/database/database.go` 与 `internal/orchestrator/runner.go` 行号发生位移，
> 均已逐条重算。
>
> 2026-09-22 M2-12 追加：新增 qube 规格上下限（§1.6）。该改动在 `config.go` 与 `main.go` 里插入
> 了代码，§1.1 中指向这两个文件的 `文件:行号` 已按本次工作树逐条重算（也修掉了 M1 之后遗留的
> 偏移）；本轮没有改动的文件**未重新核对**行号。
>
> 2026-09-22 合并后追加：M2-9 与 M2-12 分别改动了 `internal/config/config.go` 与 `cmd/server/main.go`，
> 两个分支合并后这两个文件的行号再次位移（§1.6 整体 +17）。§1.1 与 §1.6 中指向这两个文件的引用
> 已按**合并后**的工作树逐条重算并逐条验证（`DefaultMaxBodyBytes`、`configureTrustedProxies`、
> `healthProbeInterval`、`AgentExecAllow`、`LockFile`、`RateLimitPerSec/Burst`、`JobTimeoutSeconds`、
> §1.6 全部字段/默认值/env 绑定/`Validate`）。（注：M2-12 合并前给出的 §1.1 行号并不准确，
> 例如 UD-1e 的字段行在它自己的工作树上也对不上；本次一并纠正。）
>
> 均已逐条重算。M2-9 单实例锁再次改动 `internal/config/config.go` 与 `cmd/server/main.go`，
> 这两个文件的引用行号已按本次改动后的工作树重算（其余文件本轮未改动，沿用上次结果）。
>
> 2026-09-22 M2-10 追加：新增 console 构建身份（§1.1 UD-23，新增
> `internal/buildinfo` 包）。该改动删掉了 `cmd/server/main.go` 的 `appVersion` 常量并接入
> 链接期注入，§1.1 中指向 `cmd/server/main.go` 的四条引用（UD-1d/UD-1e/UD-1g/UD-1i）已按本次
> 工作树逐条重算并逐条验证（`configureTrustedProxies`、`JobTimeoutSeconds` 接线、
> `healthProbeInterval`、`bootLocked` 及其调用点与 `log.Fatalf`）；`internal/config/config.go`
> 等本轮未改动的文件沿用上次结果。
> 2026-09-22 M2-11 追加：新增 agent 失败连续段的判定预算与派生读数、并登记周期探测间隔（§1.3 的 UD-9d、UD-9e、UD-9f），
> 并把 `agent_failing_since` 登进 `qubes` 的关键列（§2.1 第 2 行）。该改动在
> `internal/database/database.go` 的加列迁移块里插入了 6 行（新 273-278 行），**该文件中原第 272 行之后的引用
> 整体 +6**；§2 与 §2.1 中 20 处引用（含区间）已按本次工作树逐条重算并用 `sed -n` 逐条核对；
> `docs/disaster-recovery.md` 里指向同一文件的 1 处（`:541`→`:547`）同步重算。
> `internal/models/qube.go`、`internal/repository/qube_repo.go` 本轮首次登记行号（本文件此前未引用过它们）。
> 2026-09-26 合并后追加：Console API 拒绝请求审计与"无 adapter 的 provider 拒建 zone"两个改动都改了
> `cmd/server/main.go`，后者在 `initDependencies` 里把 zone service 挪到 provider registry 之后，使其后的行整体 +4。
> §1.1 中 UD-1d/UD-1e/UD-1g/UD-23 指向该文件的引用已按合并后的工作树逐条重算并用 `sed -n` 核对；
> 其余文件沿用上次结果。
> 2026-09-26 会话时长接入设置页（UD-1c 改写）：`cmd/server/main.go` 在 `initDependencies` 之后新增
> `newSettingsAndSessions`/`newConfiguredSessionStore`，其后的行整体 +24。§1.1 中 UD-1d/UD-1e/UD-1g/UD-23
> 指向该文件的引用已逐条重算并用 `sed -n` 核对；其余文件沿用上次结果。
> 2026-09-26 F1 追加：Proxmox 适配器在 `vmStatus` 之后加入 `RuntimeMetrics`，`internal/provider/proxmox/adapter.go`
> 第 131 行之后的引用整体 +57；§1.6 UD-16 的 holder `memory=512` 已按本次工作树重算为 `:362`（原引用 `:306`
> 指向的是下一行 `ostype`，一并纠正）。新增监控读取预算（§1.1 UD-25）；监控接线放在 `cmd/server/monitoring.go`，
> `cmd/server/main.go` 行号不变。
> 2026-09-26 合并后追加：凭据 API 修复把 `credentialSvc` 挪到 zone service 之前（`initDependencies` 中段 +3 行、
> 其后净 +1）。§1.1 中 UD-1c/UD-1d/UD-1e/UD-1g/UD-23/UD-25 指向 `cmd/server/main.go` 的引用已按合并后的工作树
> 逐条重算并用 `sed -n` 核对。
> 2026-09-26 schema 4 追加：新表 `audit_events`（§2 与 §2.1）与持久化审计的默认值（§1.7 UD-24 至 UD-24e）。
> 接线改动使 `cmd/server/main.go` 中 `Dependencies` 之后的行下移（UD-1d/UD-1e/UD-1g/UD-23 的引用已按本次
> 工作树逐条重算）。v4 步骤放在新文件 `internal/database/audit.go`，
> `migrate()` 里的命名步骤改成按版本顺序的循环，行数不变，`database.go` 既有引用不位移。
> 2026-09-26 MCP 桌面帧（新增 §1.8 UD-26 系列）：`cmd/server/main.go` 增加了桌面访问的
> import、`Dependencies` 字段、`newDesktopAccessHandler` 与路由注册，其后的行整体下移；
> `internal/service/qube_service.go` 在 `QubeServiceImpl` 与选项里各加一段，其后 +9。§1.1 与本节中
> 指向这两个文件的引用已逐条重算并核对内容；其余文件沿用上次结果。
> 相关专题：[安全控制](security-controls.md)、[可靠性契约](reliability-design.md)、
> [灾难恢复](disaster-recovery.md)、[gRPC transport](grpc-transport-design.md)、
> [升级与回滚](upgrade-rollback.md) §3.2。

## 1. 运维默认值

### 1.1 控制台进程与请求边界

| # | 默认值 | 取值 | 位置 |
|---|---|---|---|
| UD-1 | 每客户端限流 | **20 req/s，burst 40** | `console/backend/internal/config/config.go:628`（`RateLimitPerSec: 20`）、`:629`（`RateLimitBurst: 40`） |
| UD-1b | 请求体上限 | **1 MiB**（`1 << 20`） | `config/config.go:436`（`DefaultMaxBodyBytes`） |
| UD-1c | 浏览器会话 TTL | **30 分钟**；设置页 Session Timeout 可改为 **5–1440 分钟**，保存即生效：新 session 用新值，已签发的（包括保存者自己的）只缩短、不延长。库里存有越界值（旧版本不校验）时启动打 `WARNING` 并回退 30 分钟，不拒绝启动 | `internal/middleware/session.go:21`（`DefaultSessionTTL`）、`:62`（`SetTTL`）；`internal/service/settings_service.go:17`/`:18`/`:22`（`Min`/`Max`/`DefaultSessionTimeoutMinutes`）；`cmd/server/main.go:444`（`newConfiguredSessionStore`）；`internal/handler/settings_handler.go:83`（保存后 `SetTTL`） |
| UD-1d | 可信代理 | **不信任任何代理**：`ClientIP()` 取对端地址，忽略 `X-Forwarded-For` | `cmd/server/main.go:1060`（`configureTrustedProxies`）、`:1072`（在 `setupRouter` 里调用） |
| UD-1e | 单个 orchestration job 超时 | **45 分钟**（`JobTimeoutSeconds: 2700`），env `QUBES_AIR_ORCHESTRATOR_JOB_TIMEOUT_SECONDS` | `config/config.go:337`（字段）、`:675`（默认值）、`internal/orchestrator/runner.go:186`（`DefaultJobTimeout`）、`cmd/server/main.go:675`（接线） |
| UD-1f | `/health` 的编排 dispatcher 心跳：空闲轮询间隔 / 判死阈值 | **5s / 15s**（阈值 = 3 次丢拍）；dispatcher 正在执行 job 时预算再加该 job 的超时（UD-1e）。**无配置键**（编译期常量） | `internal/orchestrator/health.go:11`（`DispatcherPollInterval`）、`:22`（`DispatcherStaleAfter`） |
| UD-1g | `/health` 数据库探测的最小间隔（未认证路由的写节流） | **2s**（窗口内的重复请求复用上次成功；失败不入缓存）；代价是库变为不可写最多晚一个窗口被发现 | `cmd/server/main.go:1381`（`healthProbeInterval`） |
| UD-1h | agent 的 Exec/FileCopy 路径白名单（随 qube 写入 `agent.env`） | **默认都为空 = 该服务在 guest 内禁用**（agent 对空列表直接 `reject(..., 77)`，不是"允许全部"）；Exec 是绝对程序路径、FileCopy 是绝对目录（`/` 被拒），冒号分隔，两侧各自校验；重复项与任何控制字符都被拒。路径表不空而 `agent_allowed_services` 未含对应服务（`qubesair.Exec` / `qubesair.FileCopy`）时**只告警不拒绝**（启动日志 `WARNING: agent grants:`，渲染日志 `cloud-init for …`），因为 agent 会整体拒绝该服务、这组路径不授予任何能力 | `config/config.go:237`（`AgentExecAllow`）、`:242`（`AgentFileCopyRoots`）、`:901`/`:904`（env `QUBES_AIR_EXEC_ALLOW`/`QUBES_AIR_FILECOPY_ROOTS`，冒号分隔）；校验 `internal/qrexec/allowlist.go:48`（`ValidateAgentGrants`，启动时 `config.go:1071`、渲染时 `internal/service/cloudinit.go:177`）；写入 `internal/service/cloudinit.go:308` |
| UD-1i | 单实例锁：同一数据库只允许一个 console 进程 | **默认 `<database.dsn>.lock`**（如 `./qubes-air.db` → `./qubes-air.db.lock`，由 DSN 派生，去掉 `?query` 与 `file:` 前缀）；启动时 `flock(2)` `LOCK_EX\|LOCK_NB` 取得并持有到进程退出，**取不到即拒绝启动**，错误文本给出锁文件路径与写入文件的持锁 pid；`lock_file` / env `QUBES_AIR_LOCK_FILE` 可显式覆盖（内存库没有可共享的文件，默认无锁，只能靠它加锁）。flock 是咨询锁、随进程死亡由内核释放 → 残留文件无害、不存在 stale-lock 判断 | `internal/config/config.go:46`（`LockFile` 字段）、`:665`（env）、`:1098`（`LockFilePath` 派生规则）、`internal/lockfile/lockfile.go:60`（`Acquire`）、`:73`（`syscall.Flock`）、`:105`（`Release`）、`cmd/server/main.go:128`（`bootLocked`：先取锁再 boot）、`:88`（main 的唯一调用点）、`:94`（失败即 `log.Fatalf`） |
| UD-1j | provision 后等待 agent 可达的预算 | **240s**（默认；env `QUBES_AIR_ORCHESTRATOR_PROVISION_WAIT_SECONDS`，0/负数回退到编译期默认而不是禁用）。与 job 总超时 UD-1e 独立，必须小于它。冷启动包含 cloud-init 安装包、下载 agent 和首次 bootstrap；真机稳定通过约 2m49s，旧的硬编码 4 分钟在慢盘上会误杀健康 provision | `internal/config/config.go:359`（字段）、`:698`（默认值）、`:959`（env）、`internal/orchestrator/native.go:89`（`WithProvisionWait`）、`cmd/server/main.go:913`（接线） |
| UD-1k | RemoteVM 注册/注销的 qrexec 调用预算 | **120s**（仅该调用使用；qrexec 客户端其余调用仍为 30s）。completion hook 预算 **150s**，必须大于它。dom0 首个 register 要执行 qvm-create 加多次 qvm-prefs；生产实测 30s 会留下 shell 已创建、属性未设置的半配置状态 | `internal/service/remotevm.go:20`（`RemoteVMCallTimeout`）、`cmd/server/main.go:724`（`qrexec.WithTimeout`）、`internal/orchestrator/runner.go:210`（`defaultCompletionTimeout`） |
| UD-1l | HTTP 监听地址默认值 | **`127.0.0.1:8080`**，env `QUBES_AIR_HOST` / `QUBES_AIR_PORT` | `internal/config/config.go:461`（`defaultServerHost`）、`:467`（`Host` 字段）、`:670`（默认值） |
| UD-1m | 非 loopback 监听的启动校验与开发放行开关 | 监听非 loopback 地址（`localhost`、`127.0.0.0/8`、`::1` 之外）时，缺 API token（`auth.api_token`/`auth.tokens`）、仍用内置开发加密密钥、或 CORS 含 `*`，任一未满足即拒绝启动，错误列出全部缺项；三项齐备照常启动。仅 `server.allow_insecure_bind` / env `QUBES_AIR_ALLOW_INSECURE_BIND=true` 放行（`docker-compose.yml` 开发栈使用）；`QUBES_AIR_PRODUCTION=true` 的校验不变且不被该开关绕过 | `internal/config/config.go:484`（`AllowInsecureBind` 字段）、`:841`（env）、`:1169`（`Validate` 调用）、`:1327`（`validateBindExposure`）、`:1354`（`isLoopbackBindHost`）、`:1367`（`validateProductionHardening`） |
| UD-23 | console 构建身份：`/health` 的 `version` / `revision` / `build_time` / `tree`，与 `--version`、启动日志报的是同一组值（M2-10 / G-H8） | 链接期由 `-ldflags -X` 注入：`version`＝`git describe --tags --always --dirty` 的**原样**输出（tag 构建＝tag 本身；tag 之后＝`v1.2.3-4-gabcdef`；工作树有未提交改动＝结尾多一个 `-dirty`）、`revision`＝`git rev-parse HEAD`（完整 commit）、`build_time`＝链接时刻（RFC 3339 UTC）；`tree` 由 `version` 的 `-dirty` 后缀解析成 `clean`/`dirty`。**未注入（如不带 `-ldflags` 的 `go build ./cmd/server`）时四个字段一律 `unknown`**——包括 `tree`，不知道就不说成 `clean`，也不报任何形似版本的常量 | `internal/buildinfo/buildinfo.go:39`（`Unstamped`）、`:69`（`TreeUnknown`）、`:95`（`Get`：空值→`unknown`）、`:108`（`String`：`--version` 的单行格式）；消费点 `cmd/server/main.go:1082`（`buildinfo.Get()` 读一次，`/health` 与 `/status` 共用）、`:1330`（`healthHandler` 入参）、`:1302`/`:1303`（`healthBody` 的 `build_time`/`tree` 键）、`:1429`（`statusHandler`）、`:70`（`--version`）、`:74`（启动日志）；注入点 `Makefile` 的 `build-backend` 与 `dev`、`.github/workflows/release.yml` 的 Build console binary 步骤（`version` 等于 release 版本、`revision`/`build_time` 非 `unknown`、`tree` 为 `clean`/`dirty`——逐字段校验，任一缺失即构建失败）；页眉显示的版本也取自这里（`unknown`/不可达时不显示）；读法与实测输出见[升级与回滚](upgrade-rollback.md) §3.2 |
| UD-25 | `GET /api/v1/monitoring/qubes` 的读取预算与刷新 | 整次采集（含列出 qube）**10s**，单个 qube **5s**，同时最多 **8** 个 provider 读取，每个 zone 每次只构造一个适配器；到点未读到的 qube 标 `provider_metrics_timeout`，其余照常返回，不等待忽略 context 的 provider 调用，因而落在 15s `WriteTimeout` 之内。**无配置键**（编译期常量）。前端每 **60s** 重取 Qube 指标与主机概览，单次轮询 **20s** 无应答即中止并按失败处理（保留上次读数）；每条 Qube 读数与主机指标各按自己的采样时间判定，早于 **120s**、超前 **30s** 或缺失时标 stale | `console/backend/internal/service/runtime_metrics.go:18`（`runtimeMetricsWorkers`）、`:23`（`DefaultRuntimeMetricsSweepDeadline`）、`:26`（`DefaultRuntimeMetricsPerQubeTimeout`）；写超时 `cmd/server/main.go:1444`；前端 `console/frontend/src/components/MonitoringView.svelte:82`（`runtimeMetricsStaleAfterMs`）、`:85`（`pollTimeoutMs`）、`:222`（超前判定）、`:234`/`:235`（刷新定时器） |
| UD-25b | `GET /api/v1/monitoring/qubes` 的采集共享与复用 | 进程内同一时刻只有一次采集，期间到达的请求等待它；成功采集完成后 **5s** 内的请求复用其结果；失败（列不出 qube）不复用；采集使用与调用方连接解绑的 context，调用方断开只让它自己返回。**无配置键**（编译期常量） | `console/backend/internal/service/runtime_metrics.go:29`（`DefaultRuntimeMetricsReuseWindow`）、`:164`（`joinSweep`）、`:177`（`runSharedSweep`：只缓存成功结果） |
| UD-25c | `provider_busy`（VM 被 provider 任务锁定）的服务端日志频率 | 每个 qube **每 10 分钟最多 1 行**；其他失败原因每次都记，provider 不支持则不记。**无配置键**（编译期常量） | `console/backend/internal/service/runtime_metrics.go:52`（`runtimeMetricsBusyLogInterval`）、`:323`（`logBusy`） |

### 1.2 transport（Relay ↔ console / agent）

| # | 默认值 | 取值 | 位置 |
|---|---|---|---|
| UD-2 | keepalive 心跳间隔 | **20s** | `internal/transport/grpc/client.go:59-60`（`withDefaults`：`KeepAlive = 20 * time.Second`） |
| UD-3 | 重连退避 | **min 500ms / max 30s**，指数翻倍 + 抖动 | `internal/transport/grpc/client.go:63-68`（下限/上限）、`:148-153`（`jitter(backoff)`、`backoff *= 2`、封顶 `ReconnectMax`） |

### 1.3 agent 侧（调用、探测、bootstrap、解锁、续期）

| # | 默认值 | 取值 | 位置 |
|---|---|---|---|
| UD-4 | 单次服务调用超时 | **2 分钟** | `internal/agent/invoker.go:35`（`DefaultCallTimeout`） |
| UD-4b | 子进程 `WaitDelay`（取消后等待 I/O 收尾） | **2s** | `internal/agent/invoker.go:228` |
| UD-4c | 单次服务响应上限 | **16 MiB** | `internal/agent/invoker.go:39`（`maxResponseBytes`） |
| UD-4d | 服务脚本目录 | `/etc/qubes-rpc` | `internal/agent/invoker.go:32`（`DefaultServiceDir`） |
| UD-5 | pending renewal（等待签发的私钥）TTL | **5 分钟** | `internal/agent/renewal.go:54`（`DefaultPendingRenewalTTL`） |
| UD-6 | job 日志 SSE 流最长时长 | **5 分钟**（到点干净结束，客户端按 offset 重连） | `internal/handler/job_handler.go:179`（`streamMaxDuration`） |
| UD-6b | SSE 单个事件的写窗口 | **30 秒**（每个事件重置；只界定一次写，不界定整条流） | `internal/handler/job_handler.go:188`（`streamWriteWindow`） |
| UD-6c | job 日志目录、保留期与清理间隔 | 目录固定为 **`<数据库目录>/job-logs/`**（`0600`，每个 job 一个文件，随 DSN 派生，无独立配置键）；保留 **30 天**，启动时及之后每 **24 小时**清理一次，按文件 mtime 只删合法 job id 的 `*.log` 普通文件，并在 `jobs.log_pruned_at` 留痕。日志文件**不进入数据库备份**；API 的 `log_state` 区分 `available` / `none` / `expired` / `lost` / `disabled` | `internal/config/config.go:1429`（`JobLogDir`）；`cmd/server/joblog_retention.go:12-23`（保留期/间隔）；`internal/orchestrator/joblog.go:221`（`Prune`）；`internal/handler/job_handler.go:117`（`logState`） |
| UD-9 | agent 探测超时 | **10s** | `internal/service/agentprobe.go:71`（`DefaultAgentProbeTimeout`） |
| UD-9b | agent 默认监听端口 | **8443** | `internal/service/agentprobe.go:75`（`defaultAgentPort`） |
| UD-9c | 新置备 qube 的 agent 就绪结算预算 / 重试间隔 | **5 分钟 / 15s** | `internal/service/agenthealth.go:27`、`:29`（`DefaultAgentSettleBudget`、`DefaultAgentSettleRetry`） |
| UD-9d | agent 失败连续段的判定预算（`agent_recovery=manual` 的阈值） | **300s**（= 单元 `StartLimitIntervalSec`，不可配置） | `internal/models/qube.go:127`（`AgentStartLimitBudget`）；导出依据 `packaging/agent-deb/qubes-air-agent.service:10-11`（`StartLimitIntervalSec=300`、`StartLimitBurst=5`）与 `:33`（`RestartSec=5`）；一致性测试 `internal/models/agentrecovery_test.go`（读单元文件断言预算覆盖窗口与 `(burst−1)×RestartSec`） |
| UD-9e | 失败连续段起点 `agent_failing_since` 的写入/清空，与 `agent_recovery` 的派生 | 写：`unreachable` 时 `COALESCE` 保留首次时间，其它判定一律清空；派生：`最后一次探测时刻 − 失败起点 ≥ UD-9d` 为 `manual`，否则 `pending`，非失败判定为 `none`（**不看墙钟**） | 写 `internal/repository/qube_repo.go:453-456`；读/派生 `:199`（`scanQube`，列表与详情共用同一条路径）与 `internal/models/qube.go:137-153`；加列迁移 `internal/database/database.go:278`；API 字段 `internal/models/qube.go:66`（`agent_failing_since`）、`:72`（`agent_recovery`） |
| UD-9f | 周期探测间隔（多久重新判定一次 agent 健康） | **60s** | `internal/config/config.go`:252（`agent_probe_interval_seconds`）、`:665`（默认 60）；兜底常量 `internal/service/agenthealth.go:19`（`DefaultAgentProbeInterval`） |
| UD-10 | 数据盘解锁超时 | **60s** | `internal/service/agentunlock.go:49`（`DefaultDataUnlockTimeout`） |
| UD-10b | 解锁用 relay 证书寿命 | **5 分钟** | `internal/service/agentunlock.go:34`（`unlockCertLifetime`） |
| UD-11 | bootstrap 单次交换超时 | **60s** | `internal/service/agentbootstrap.go:71`（`DefaultBootstrapTimeout`） |
| UD-11b | bootstrap 重试退避 | **base 15s / max 10 分钟** | `internal/service/bootstrapsched.go:49`、`:50`（`bootstrapRetryBase`、`bootstrapRetryMax`） |
| UD-12 | 证书续期单次超时 | **30s** | `internal/service/certrenew.go:50`（`DefaultCertRenewalTimeout`） |
| UD-12b | 续期用 relay 证书寿命 | **1 小时** | `internal/service/certrenew.go:91`（`renewRelayCertLifetime`） |
| UD-12c | CA 允许的时钟回拨（NotBefore backdate） | **5 分钟** | `internal/service/certrenew.go:96`（`caClockSkewBackdate`） |
| UD-12d | 续期重试退避 | **base 15 分钟 / max 6 小时** | `internal/service/certrenewsched.go:125`、`:134`（`certRenewalRetryBase`、`certRenewalRetryMax`） |
| UD-12e | 续期时钟偏移余量 / 占窗口比例上限 | **24 小时 / 1/8** | `internal/service/certrenewsched.go:115`（`certRenewalClockSkewMargin`）、`:122`（`certRenewalMaxSkewFraction`） |
| UD-14 | agent 允许服务默认值 | **仅 `qubesair.Ping`**（Exec/FileCopy/UnlockData 需显式 opt-in） | `internal/config/config.go:225-230`（注释与 `AgentAllowedServices`）；包内默认落点为 `packaging/agent-deb/qubes-air-agent.service:18`（`QUBESAIR_ALLOW=qubesair.Ping`），可由 `:20` 的 `EnvironmentFile=/etc/qubes-air/agent.env` 覆盖 |

### 1.4 Proxmox provider

| # | 默认值 | 取值 | 位置 |
|---|---|---|---|
| UD-7 | API ticket 复用 TTL | **90 分钟**（**同名常量两处重复定义**，见开放问题 O-1） | `internal/provider/proxmox/client.go:49`、`internal/scheduler/proxmox.go:53`（均为 `const ticketTTL = 90 * time.Minute`） |
| UD-8 | REST 超时 | **30s** | `internal/provider/proxmox/client.go:77` |
| UD-8b | 任务轮询间隔 | **2s**（调度器构造 provider 时另传 15s REST 超时：`internal/scheduler/proxmox.go:58`） | `internal/provider/proxmox/client.go:281`、`internal/provider/proxmox/adapter.go:80` |
| UD-8c | 默认 cloud-init snippet datastore | `local` | `internal/provider/proxmox/adapter.go:77` |
| UD-8d | provider HTTP 客户端的空闲连接超时 | **30s**（Proxmox 适配器与调度器共用；此前为 0，即空闲 keep-alive 连接一直保留到 provider 断开） | `internal/providerhttp/client.go:20`（`IdleConnTimeout`） |
| UD-8e | compute 正常关机预算 | guest **60s**，Console 关机等待与复核合计 **90s**；更短调用方 deadline 优先，`forceStop=0`，无硬停回退；仅非 HA VM | `internal/provider/proxmox/shutdown.go`（`guestShutdownSeconds`、`computeShutdownWait`） |
| UD-8f | Proxmox endpoint 凭据目的地白名单 | **默认空 = 拒绝所有 Proxmox endpoint**；配置 `orchestrator.proxmox_allowed_hosts` 或 env `QUBES_AIR_PROXMOX_ALLOWED_HOSTS`（逗号分隔）。条目为 DNS 主机名、字面 IP 或 CIDR 网段；私网须显式列出，CIDR 只匹配直接写 IP 的 endpoint，主机名逐个列出。创建/更新 Zone 时校验 HTTPS/无用户名、query、fragment/主机在名单，凭据解析器在读取 secret 前再校验；空名单拒绝全部。启动日志列出不在名单里的已有 Zone | `internal/config/config.go`（`OrchestratorConfig.ProxmoxAllowedHosts`、`validateProxmoxAllowedHosts`）、`internal/hostallowlist/allowlist.go`、`internal/zoneendpoint/zoneendpoint.go`、`internal/service/zone_service.go`（`validateProxmoxEndpoint`）、`internal/service/scheduling.go`（`NewZoneCredentialResolver`）、`cmd/server/main.go`（`warnUnlistedZoneEndpoints`） |

### 1.5 MCP 接入

| # | 默认值 | 取值 | 位置 |
|---|---|---|---|
| UD-13 | Console API 调用超时 | **15s** | `internal/mcp/client.go:19`（`DefaultAPITimeout`） |
| UD-13b | 上游响应体上限 | **8 MiB** | `internal/mcp/client.go:22`（`DefaultMaxResponseBody`） |
| UD-13c | 单条 JSON 消息上限 | **4 MiB** | `internal/mcp/protocol.go:40`（`DefaultMaxMessageSize`） |
| UD-13d | desktop_frame_get 每次 Console 调用的超时 | **45s**（UD-26 审批窗口 + 15s，长于 Console 为这两个路由设的 35s 写截止时间）；只用于这一个工具，其他调用仍是 UD-13 | `internal/mcp/tools.go:375`（`DesktopFrameCallTimeout`）、`internal/mcp/client.go:123`（`DoWithin`） |

> 已知有文档描述该取值但未给常量名或行号的：
> 请求体上限 1 MiB 见 `docs/mcp-design.md:33`（"API 的 BodyLimit 默认 1 MiB"）；
> 会话 TTL 30 分钟见 `docs/roadmap-to-production.md`〈当前代码已落地〉表的"请求与认证"行（"session TTL 默认 30 分钟"）。
> 本节的价值是把**常量名与行号**钉住，便于从文档反查代码。

### 1.6 qube 规格上下限（M2-12 / G-H10）

校验点在 service，取值来自配置；越界在**入队与 provider 调用之前**拒绝（`Create` 与 `Update`
共用同一个校验器）。两端都是**闭区间**：min 与 max 本身允许，min-1 / max+1 拒绝。**0 不是尺寸而是
"未设置"**：create 时由 `applyDefaultSpec` 换成类型默认值（`internal/service/qube_service.go:433`），
data disk 未设置时由 provider 落 `defaultDataDiskGB = 10`（`internal/provider/proxmox/adapter.go:55`），
所以下限只作用于真正给了值的字段。

| # | 默认值 | 取值 | 位置 |
|---|---|---|---|
| UD-15 | vCPU 上下限 | **1..32**（0 = 未设置） | `internal/config/config.go:363-364`（字段）、`:691-692`（默认值）；服务侧同值 `internal/service/specbounds.go:84-85`；依据：表单自身 `console/frontend/src/components/QubeFormDialog.svelte:202`（create 与 edit 共用一个输入）的 `min="1" max="32"` |
| UD-16 | 内存上下限（MB） | **512..262144**（256 GiB） | `config.go:372-373`（字段）、`:693-694`（默认值）；服务侧 `specbounds.go:86-87`；下限依据：表单 `QubeFormDialog.svelte:207` 的 `min="512"` 与 holder VM 自身的 `memory=512`（`internal/provider/proxmox/adapter.go:362`）；**上限无仓库依据，是判断值**（注释已写明） |
| UD-17 | 根盘上下限（GB） | **10..16384**（16 TiB） | `config.go:380-381`（字段）、`:695-696`（默认值）；服务侧 `specbounds.go:88-89`；下限依据：表单 `QubeFormDialog.svelte:214` 的 `min="10"`；**上限是判断值** |
| UD-18 | 数据盘上下限（GB） | **1..16384**（16 TiB） | `config.go:387-388`（字段）、`:697-698`（默认值）；服务侧 `specbounds.go:90-91`；下限依据：表单 `QubeFormDialog.svelte:219` 的 `min="1"`；**上限是判断值**（这张盘 PVE 不能缩回） |
| UD-19 | GPU 卡数上下限 | **1..8** | `config.go:393-394`（字段）、`:699-700`（默认值）；服务侧 `specbounds.go:92-93`；**无仓库依据**（当前没有任何 provider 读 `Spec.GPU`），纯判断值 |
| UD-20 | 上述 10 个键的 env 绑定 | `QUBES_AIR_QUBE_SPEC_{MIN,MAX}_{VCPU,MEMORY_MB,DISK_GB,DATA_DISK_GB,GPU_COUNT}`；缺失或非法取值保留默认（不会解析成 0） | `config.go:971-980`（逐个绑定）、`:986`（`intFromEnv`：空值与解析失败都回退到当前值） |
| UD-21 | 非法 bounds 的处置 | **启动即失败**：`min < 1` 或 `max < min` 拒绝启动，而不是关掉校验；服务侧另有兜底（非法集合被忽略、保留默认） | `config.go:420`（`QubeSpecConfig.Validate`）、`:1046`（`Config.Validate` 中调用）；兜底 `specbounds.go:209`（`WithSpecBounds`） |
| UD-22 | 越界错误的形状 | `invalid qube spec: <字段> <值><单位> is above the maximum <上限><单位> (qube_spec.max_<键>)`；低于下限同理。前端显示 `message` 字段（此前只显示 `error` 里的 "Bad Request"） | `specbounds.go:146`（`validateSpec`）；HTTP 400 映射 `internal/handler/qube_handler.go:341-342`；前端 `console/frontend/src/lib/api.ts:105`（`errorMessage`） |

> 依据强度分级（不要混用）：UD-15 的上限与 UD-16/17/18 的下限来自仓库里已有的表单约束或代码
> 常量；**UD-16/17/18 的上限、以及 UD-19 整行没有仓库依据**，是按"单机自托管不应被自己绊倒"
> 取的保守值，因此刻意做成可配置键（`AGENTS.md` 要求不得把判断值写成实测值）。
> 相关测试：`internal/service/specbounds_test.go`（边界双向、配置生效、非法配置不关闭校验、
> provider 未被调用）、`internal/config/config_test.go:620` 起（默认值/env/非法值）、
> `cmd/server/specbounds_test.go:19`（配置默认值与服务兜底同值）。

### 1.7 持久化 API 审计（M2-2 / G-D3）

全部是编译期常量，**无配置键**；取舍与安全理由见[安全控制](security-controls.md)“持久化审计”。
表结构见 §2.1 第 10 行。

| # | 默认值 | 取值 | 位置 |
|---|---|---|---|
| UD-24 | 审计行留存期与清理 | **90 天**：严格早于 `now − 90 天` 的行被删，恰好等于的保留；**每小时**清理一次（启动时先清一次），每批 **1000** 行各自一个短事务，每次最多 **30 秒**，停机时取消 | `internal/service/audit_retention.go:13`（`DefaultAuditRetention`）、`:16`（`DefaultAuditPruneInterval`）、`:19`（`DefaultAuditPruneTimeout`）；分批 `internal/repository/audit_repository.go:31`（`auditPruneBatch`）、`:200`（`PruneBefore`） |
| UD-24b | 每类行数硬上限 | `full`（已认证或成功的请求，429 除外）**200,000** 行，`sampled`（所有 429，以及未认证且未成功的请求）**20,000** 行；插入使某类超限时在同一事务里删该类最旧的行，删到上限的 **99%**；两类互不驱逐。**上限是判断值**；行宽实测：典型约 265 字节（含索引），最大约 683 字节 | `internal/repository/audit_repository.go:24`、`:25`（常量）、`:122`（`append`）、`:139`（删到 99%）、`:152`（`trimAuditClass`） |
| UD-24c | `sampled` 类的落库预算 | 全局令牌桶：突发 **20** 条，之后每 **10 秒** 1 条；超出只计数，有计数时每 **60 秒**写一条汇总行（`outcome: suppressed`）。汇总行记来源：按前缀（IPv4 /24、IPv6 /64）数不同来源，每个汇总最多跟踪 **1024** 个前缀（之后新出现的前缀只计为 untracked，内存有界），并写出最忙的 **5** 个及其条数 | `internal/audit/persist.go:28`、`:29`（`DefaultSampledBurst`/`DefaultSampledEvery`）、`:32`（`DefaultFlushInterval`）；`internal/audit/suppression.go:17`（`MaxTrackedSourcePrefixes`）、`:19`（`TopSourcePrefixes`）、`:72`（`SourcePrefix`）；分类 `internal/audit/audit.go:155`（`Event.Class`） |
| UD-24d | 落库队列、写超时与停机 | 队列 **1024**（满则丢弃并计数，不等待）；单次写 **5 秒**超时；停机时 `Stop` 先等已在写的那一条（最多一个写超时，5 秒），再用最多 **5 秒**排空队列与汇总行，合计不超过 10 秒；`Stop` 之后队列里的事件不再按完整写超时写入，宽限期用完剩下的计为丢失；失败日志第一次立即写，之后每 **60 秒**最多一行 | `internal/audit/persist.go:19`（`DefaultQueueSize`）、`:21`（`DefaultWriteTimeout`）、`:24`（`DefaultStopGrace`）、`:36`（`DefaultFailureLogEvery`）、`:214`（`Submit`，不阻塞） |
| UD-24e | `/health` 的 `audit_trail` | `ok` / `degraded`（最近一次写失败或有事件被丢，此后没有成功写入）/ `disabled`（未接线，只在测试里出现）；**只作信息**，不改变 `status` 与状态码 | `cmd/server/audittrail.go:55`（取值）、`:61`（`health`）；`cmd/server/main.go:1308`（`healthBody` 字段）、`:1330`（`healthHandler` 入参） |
### 1.8 MCP 桌面帧授权（MCP-01 部分）

判定规则见[安全控制](security-controls.md#mcp-桌面帧授权)。全部是编译期常量，没有配置键。

| # | 默认值 | 取值 | 位置 |
|---|---|---|---|
| UD-26 | 桌面访问审批窗口 | **30s**：请求在进程内等待 Console 操作者决定，MCP 的调用在此期间保持打开 | `console/backend/internal/desktopaccess/consent.go:31`（`ApprovalTTL`） |
| UD-26b | 帧 grant 有效期 | **30s**，单次使用；取帧 lease 最长也只活到这里 | `internal/desktopaccess/consent.go:34`（`FrameGrantTTL`） |
| UD-26c | 待决与有效请求上限 | **128**（pending + approved + active），超出返回 429 | `internal/desktopaccess/consent.go:38`（`MaxPendingRequests`） |
| UD-26d | 桌面路由请求体上限 | **1 KiB**，超出 413；API 总上限 UD-1b 仍在其外 | `internal/handler/desktop_access_handler.go:26`（`desktopAccessBodyLimit`） |
| UD-26e | 审批等待与取帧的写截止时间 | 各 **35s**（UD-26 / UD-26b + 5s），逐请求设置；服务端全局 `WriteTimeout` 仍是 15s | `internal/handler/desktop_access_handler.go:30`（`desktopWriteSlack`）、`:367`（`extendWriteDeadline`）；全局值 `cmd/server/main.go:1444` |
| UD-26f | 并发取帧上限 | **2**；满时立即 503 + `Retry-After: 1`，不消耗 grant | `internal/handler/desktop_access_handler.go:35`（`MaxConcurrentDesktopFrames`） |
| UD-26g | 单次取帧总时限 / `console-desktop` 证书寿命 | **20s / 2 分钟** | `internal/service/desktopframe.go:35`（`desktopFrameTimeout`）、`internal/service/desktopstream.go:34`（`desktopCertLifetime`） |
| UD-26h | Xpra 对端数据上限 | 单 record **4 MiB**；会话 **10s**；PNG **2 MiB**、单边 **8192 px**、总像素 **4 Mi**。上限内的解码放大实测约 8.7 MB（集合）与 34 MB（16 位 RGBA PNG），UD-26f 因此限制并发 | `internal/xpra/rencode.go:26`（`MaxEncodedPacket`）；`internal/xpra/screenshot.go:22`（`ScreenshotTimeout`）、`:24`、`:26`、`:28` |
| UD-26i | 桌面 endpoint | `qubesair.StreamDesktop` → `/run/qubes-air-desktop/xpra.sock`；agent 只对 Relay 与 `console-desktop` 开放，并核验 Unix 服务端 UID 1000；TCP 10005 被拒绝 | `internal/transport/grpc/server.go`（`DesktopStreamService`、`authorizeStreamCaller`）；`internal/desktop/xpra.go`（`XpraSocketPath`） |

## 2. SQLite 结构（D-6）

数据库没有 migrations 目录：建表语句是 Go 常量，在打开数据库时执行
`CREATE TABLE IF NOT EXISTS`。版本号存在文件自身的 `PRAGMA user_version` 里。
仓库里唯一的 `.sql` 文件是升级测试夹具 `console/backend/internal/database/dbtest/schema_v2.sql`：
冻结的 v2 库（DDL 加一组代表性行），不参与运行时建表。它嵌在只供测试导入的 `dbtest` 包里
（`WriteV2Fixture` 写出 v2 库、`AssertV2RowsPreserved` 核对行），各包的升级测试共用同一份，
证明“打开 v2 库 → 迁移 → 行保留 → 再次打开无变化”（如 `internal/database/database_upgrade_test.go`、
`internal/repository/bootstrap_pin_test.go`）。schema 4 另从同一夹具构造 v3 状态（夹具 + v3 加列 +
一个带 pin 的 token，盖 `user_version = 3`）验证 v3 → v4（`internal/database/audit_upgrade_test.go`），
并验证 v2 库的加密备份经 `qubes-air-backup restore` 恢复后打开即升级
（`cmd/qubes-air-backup/upgrade_test.go`）。

| 项 | 事实 | 位置 |
|---|---|---|
| 当前 schema 版本 | `SchemaVersion = 4`（3：`bootstrap_tokens.placeholder_spki_sha256`，bootstrap 对端 pin；4：新表 `audit_events`，持久化 API 审计轨迹） | `console/backend/internal/database/database.go:232`；命名迁移步骤按版本顺序在 `migrate()` 里依次执行（`database.go:285`）：v3 `internal/database/bootstrappin.go`（`migrateBootstrapPeerPin`）、v4 `internal/database/audit.go:96`（`migrateAudit`） |
| 版本写入 / 拒绝更新库 | 读到更高版本即报错拒绝打开；否则把 `user_version` 盖成当前值 | `database.go:299-317`（`applySchemaVersion`）、`:320-326`（`UserVersion`） |
| 加列迁移 | `addColumnIfMissing`：先 `PRAGMA table_info` 再 `ALTER TABLE ADD COLUMN`，可重复执行；非空列必须给确定性默认值（`key_version` 回填 1） | `database.go:328-339`（说明）、`:341`（实现） |
| 备份/恢复侧的版本校验 | `ErrSchemaTooNew`；"新控制台备份恢复到旧控制台"会被拒绝 | `docs/disaster-recovery.md:80`、`:84-89` |
| 无外键设计（`qube_infra`） | 删除 qube 行不删除基础设施，只有 `DestroyStorage` 会；`protected` 默认 1 用于挡住不可逆删除 | `database.go:424-431`（注释与建表） |
| 无外键设计（`jobs`） | job 是审计轨迹而非轮询目标，不随 qube 释放级联删除 | `database.go:465-472` |
| 无外键设计（`audit_events`） | 审计行必须比它点名的 qube/zone 活得久，与 `jobs` 同理 | `internal/database/audit.go:40-41`（注释） |
| 同名表列校验（`audit_events`） | 库里已有同名表、但开头的列不是 v4 这一组（未发布构建建过不含 `request_id` 的版本）时**拒绝打开**并点名列差异，`user_version` 不被改写，而不是在建索引时报 `no such column` 或混写两种格式；v4 之后的列只允许追加在末尾，这样的库按“schema 比本构建新”拒绝 | `internal/database/audit.go:112`（`checkAuditEventsColumns`）；测试 `internal/database/audit_upgrade_test.go`（`TestRefusesAuditEventsFromAnotherBuild`） |

### 2.1 表与索引清单（11 张表 / 10 个索引）

| # | 表 | 建表位置 | 主键 | 关键列（节选） |
|---|---|---|---|---|
| 1 | `zones` | `database.go:382` | `id` | name, type, status（默认 `disconnected`）, config(JSON), created_at, updated_at |
| 2 | `qubes` | `database.go:401` | `id` | zone_id, status（默认 `stopped`）, ip_address, agent_health（默认 `unknown`）, agent_last_probed_at, agent_last_healthy_at, agent_last_error, **agent_failing_since（加列迁移，默认 NULL）** |
| 3 | `qube_infra` | `database.go:431` | `qube_id` | provider, node, storage_vmid, compute_vmid, data_volume, identity_vol, observed_state, **protected（默认 1）**, observed_at, created_at, updated_at |
| 4 | `infrastructure` | `database.go:447` | `id` | name, type, status, region, config(JSON), resource_count |
| 5 | `jobs` | `database.go:472` | `id` | qube_id, qube_name, action, state, error, enqueued_at, started_at, finished_at |
| 6 | `agent_certs` | `database.go:500` | `fingerprint`（SHA-256 DER） | qube_id, subject_cn, issued_at, expires_at, **revoked_at**, revoked_reason, last_seen_at |
| 7 | `bootstrap_tokens` | `database.go:531` | `secret_hash`（存 hash，不存 token） | qube_id, qube_name, created_at, not_after, **redeemed_at**（单次使用）, **placeholder_spki_sha256**（v3 加列迁移，默认空串；空 pin 被读取方拒绝） |
| 8 | `credentials` | `database.go:544` | `id` | name, type, description, **encrypted_data**, **key_version（默认 1）**, last_used |
| 9 | `settings` | `database.go:557` | `key` | value, updated_at |
| 10 | `audit_events` | `internal/database/audit.go:43` | `id`（`INTEGER PRIMARY KEY`） | occurred_at（Unix 纳秒，等于审计行的 `time`）, request_id, authenticated, auth_disabled, subject, source, method, route, object, object_truncated, status, outcome, latency_ms, zone_scope, auth_method（`bearer`/`session`/`none`，有 `CHECK`；排在汇总列之后）（与审计 JSON 行逐字段一致）；**persist_class**（`full`/`sampled`）、**suppressed** / **suppressed_since** / **suppressed_sources** / **suppressed_top_sources**（仅汇总行非空）。v4 新表，布尔列与 `persist_class` 有 `CHECK` |
| 11 | `_health_probe` | `database.go:208` | `id`（`CHECK (id = 1)`，恒定单行） | marker（每次探测新随机值）, checked_at |

> 表清单按 `database.go` 里 `migrate()` 的建表顺序列出，`audit_events` 由其后的 v4 步骤建立（`internal/database/audit.go`）；`_health_probe` 不在该清单内，由
> `HealthCheck` 惰性创建（`CREATE TABLE IF NOT EXISTS`），因此列在末尾。下面的二级索引建在同批
> `Exec` 中。
> **计数口径**：`database.go` 中 `CREATE TABLE IF NOT EXISTS` 命中 **10** 处、
> `CREATE INDEX IF NOT EXISTS` 命中 **7** 处（`grep -c`）；`audit.go` 另有 1 张表、3 个索引。
> `runtime-context.md` 原先写的"表清单（10 张）"与其基线代码**不一致**（其自身表格也只列了 9 行），
> 登记为开放问题 O-2，已于 2026-09-26 更正为 9 张并指向本节。应用 schema 是 **10 张表**（schema 4 加了 `audit_events`），`_health_probe` 是探测用表、
> 不属于应用 schema；`zones`、`qubes`、`qube_infra`、`infrastructure`、
> `credentials`、`settings` 未见显式二级索引。

| 索引 | 表 | 位置 |
|---|---|---|
| `idx_jobs_qube_id` | `jobs` | `database.go:484` |
| `idx_jobs_enqueued_at` | `jobs` | `database.go:485` |
| `idx_jobs_state` | `jobs` | `database.go:486` |
| `idx_agent_certs_qube_id` | `agent_certs` | `database.go:511` |
| `idx_agent_certs_revoked` | `agent_certs` | `database.go:512` |
| `idx_bootstrap_tokens_qube_id` | `bootstrap_tokens` | `database.go:541` |
| `idx_bootstrap_tokens_not_after` | `bootstrap_tokens` | `database.go:542` |
| `idx_audit_events_occurred_at` | `audit_events` | `internal/database/audit.go:71` |
| `idx_audit_events_request_id` | `audit_events` | `internal/database/audit.go:72` |
| `idx_audit_events_class` | `audit_events` | `internal/database/audit.go:73` |

## 3. CI 工具链版本（D-4 的落点）

所有工作流统一用 Node **22**，与仓库根的 `.nvmrc` 一致：

| 工作流 | Node | 位置 |
|---|---|---|
| `Lint` / `Build` / `Dependencies` | `env.NODE_VERSION: '22'` | `.github/workflows/lint.yml:15`、`build.yml:15`、`dependency.yml:23`（使用点 `:94`、`:69`、`:72`） |
| `Docs and Gates` | `env.NODE_VERSION: '22'` | `.github/workflows/docs.yml:13`（使用点 `:34`） |
| `Release` | `env.NODE_VERSION: '22'` | `.github/workflows/release.yml:46`（使用点 `:97`） |
| 本地开发 | `22` | `.nvmrc`（`nvm use` 读取） |

统一到 22 的直接原因：Node 20 已于 2026-04-30 EOL，而 `vitest` 5.0.5 声明
`engines.node: ^22.12.0 || ^24.0.0 || >=26.0.0`。`jsdom` 30 进一步要求
`^22.22.2 || ^24.15.0 || >=26`，它带的 `undici` 要求 `>=22.19.0`。更早的 22
（例如 22.14）上 `npm ci` 会输出 `EBADENGINE`，Vitest 也起不来。
以后改 Node 版本时，上表 5 处 workflow 与 `.nvmrc` 必须一起改。

Go 版本统一走 `env.GO_VERSION: '1.26.10'` 或 `go-version-file: console/backend/go.mod`
（`dependency.yml:22`、`release.yml:92`）。钉到 1.26.10 是因为 1.26.9 的标准库
含 GO-2026-6809（crypto/x509 对受损中间证书的处理），修复在这个补丁版本里。

## 4. 开放问题（本轮登记，不由本文件擅自"解决"）

| ID | 问题 | 为什么不在本轮改 |
|---|---|---|
| O-1 | `ticketTTL` 在 `provider/proxmox/client.go:49` 与 `scheduler/proxmox.go:53` 各定义一份，改一处不会同步另一处 | 属存量重构（drift-check TD 类），需行为等价性验证，超出 T4/T5 范围 |
| O-2 | `runtime-context.md:68` 写"表清单（10 张）"，代码实际只有 9 个 `CREATE TABLE IF NOT EXISTS` | 该文件是 Producer 的 sprint 工件，本分区不得修改（见分区报告）；本文件按代码登记 9 张，差异留在开放问题。**2026-09-26 已更正**：`runtime-context.md` 改为基线的 9 张并指向本文 §2.1 |
| O-3 | ~~`release.yml` 用 Node 22，其余工作流用 20；无文档说明这是有意为之~~ **已解决**：全部工作流与 `.nvmrc` 统一为 22（见 §3） | release 仍用 22，构建所用 Node 未变；变化的是 PR CI 从 20 升到 22 |
| O-4 | `go-licenses check` 在 `dependency.yml` 上是非阻塞步骤（原为 `\|\| true`，本轮改为显式 `continue-on-error`） | 本机离线无法验证该命令是否通过；见分区报告 T5 开放问题 |
| O-5 | `qubesair.UnlockData:5` 的注释仍写"console derives it (HKDF over its master secret + this qube's id)"，与 `internal/service/datakey.go` 的 DEK 语义不符 | **已更正（2026-10-19）**：`remote/qubes-rpc/qubesair.UnlockData` 注释改为 per-qube DEK，旧 master 派生键标注为一次性迁移凭据 |
