# 负载测试

`console/backend/cmd/qubes-air-loadtest` 是面向 staging 的可重复只读负载工具，用真实
Console 请求混合寻找延迟或吞吐拐点。它只发 `GET`，不修改数据；所有目标（包括回环地址，
因为它可能是通往生产 Console 的 SSH 本地端口转发）都必须用与 `-base-url` 完全一致的
`-confirm-target` 精确确认。目标必须是 origin（scheme、host 和可选端口），不能带路径、
查询或片段。

## 场景与预定义阈值

| 维度 | 默认值与说明 |
|---|---|
| 请求混合 | 每个 worker 轮询 `/api/v1/session`、`/zones`、`/qubes?page_size=100`、`/jobs?limit=100`、`/monitoring`、`/monitoring/metrics`；存在任务时加入 `/jobs/:id/log/stream?offset=0` |
| 载荷大小 | 列表最多 100 条/页；非日志流响应完整读取后再计入耗时；日志流按 SSE 读取到终止事件或单请求超时（默认 5 秒、最多读取 4 KiB 后关闭）；响应体中途断开或读取超时算错误 |
| 思考时间 | `-think-time=50ms`，每个 worker 每次请求后等待；设为 0 可测纯饱和上限 |
| 并发爬坡 | `-stages=1,4,8,16`，每级 `-stage-duration=15s`，总时长 60 秒；并发档位必须严格递增 |
| 通过阈值 | `-max-p95=500ms`、`-max-error-rate=0.01`（1%）。运行前由参数固定，非 2xx（含 429/5xx）都算错误；不跟随重定向，3xx 计入错误 |
| 拐点证据 | 首个超过 p95/错误率阈值的级别，或吞吐相对并发低至少 20% 的此前级别增长不足 5% 且每并发吞吐相对历史峰值下降超过 10% 的饱和平台 |

每级输出请求数、RPS（按该级实际用时计算）、p95、错误数和错误率；命中阈值返回非零退出码，命中吞吐平台则停止
继续爬坡并报告 `knee`。结果示例（实际日志请重定向到本机临时文件，不要提交）：

```text
stage: concurrency requests rps p95 errors error_rate
  1  412  27.5  38ms  0  0.00%
  4  1198  79.9  71ms  0  0.00%
knee: concurrency=8 reason=p95 612ms > 500ms
```

## Staging 准备与复位

1. 使用隔离的 staging Console，不要使用生产数据库或真实基础设施凭据。
2. 准备代表性数据集：至少 1 个 Zone、若干 Qube 和 1 个已结束且带日志的任务；没有任务时
   工具跳过日志流并在输出中注明。
3. Console 默认限流为每客户端 20 次/秒、突发 40；staging 需要按场景调高限流，否则 429
   会被计入错误率。不要把限流值调高后的配置用于生产。
4. 每次运行前从 staging 数据库快照恢复（或重建测试 Zone/Qube/任务），避免日志和审计
   累积影响不同轮次之间的可比性。
5. 令牌写入权限为 `0600` 的文件，用 `-token-file` 传入，不要放在命令行参数或提交到仓库。

```bash
set -o pipefail
cd console/backend
printf '%s' "$STAGING_TOKEN" > /tmp/console-token && chmod 600 /tmp/console-token
go run ./cmd/qubes-air-loadtest \
  -base-url=http://127.0.0.1:8098 \
  -confirm-target=http://127.0.0.1:8098 \
  -token-file=/tmp/console-token \
  -stages=1,4,8,16 -stage-duration=15s \
  -max-p95=500ms -max-error-rate=0.01 | tee /tmp/loadtest-$(date +%s).log
```

## 生成端不是瓶颈的验证

负载生成器必须与 Console 主机分开运行，并确认生成器自身 CPU 不超过约 70%、网络和文件
描述符没有打满；否则先增加生成端或降低并发再判断 Console 容量。工具自带的本机桩验证：

```bash
cd console/backend
go test -race ./cmd/qubes-air-loadtest -run TestGeneratorNotBottleneck -v
```

该用例对零延迟本地服务器发起请求，要求生成器稳定超过 500 RPS。staging 实测低于此值时，
生成端不可能成为瓶颈；若接近生成端上限，应在独立主机上复测并记录生成端 CPU。

## 停止条件与中止

- 工具命中 p95/错误率阈值会立即失败退出；命中吞吐平台会停止继续爬坡。不要自动重试或
  在失败后提高并发。
- 运行中按 `Ctrl-C` 立即停止；确认 Console 和 staging 负载恢复后，重置数据再重跑。
- 出现 5xx、429 比例异常、Console 主机 CPU/内存饱和或数据库错误时，停止本轮并保留日志
  作为问题证据，不把它当作容量结论。

## 生产授权边界

工具默认拒绝所有目标，包括 `127.0.0.1:8080`、`127.0.0.1:8098` 和其他回环地址；生产
Console 只监听回环并经 SSH 端口转发访问，所以任何本机端口都可能是生产。必须显式传入与
`-base-url` 完全一致的 `-confirm-target` 才允许访问，且场景始终只读。生产负载测试仍需先
取得明确授权并完成影响面评审（只读、低峰窗口、单机单令牌、停止条件已确认），不得仅凭本
工具的标志绕过审批。
