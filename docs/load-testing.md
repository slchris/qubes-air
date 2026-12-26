# 负载测试

`console/backend/cmd/qubes-air-loadtest` 是面向 staging 的可重复只读负载工具，用真实
Console 请求混合观察延迟、错误率和吞吐随并发的变化。它只发 `GET`，不修改数据；所有目标（包括回环地址，
因为它可能是通往生产 Console 的 SSH 本地端口转发）都必须用与 `-base-url` 完全一致的
`-confirm-target` 精确确认。目标必须是 origin（scheme、host 和可选端口），不能带路径、
查询或片段。

## 场景与预定义阈值

| 维度 | 默认值与说明 |
|---|---|
| 请求混合 | 每个 worker 轮询 `/api/v1/session`、`/zones`、`/qubes?page_size=100`、`/jobs?limit=100`、`/monitoring`、`/monitoring/metrics`；存在任务时加入 `/jobs/:id/log/stream?offset=0` |
| 载荷大小 | 列表最多 100 条/页；非日志流响应完整读取后再计入耗时；日志流按 SSE 读取到终止事件或单请求超时（默认 5 秒、最多读取 4 KiB 后关闭）；响应体中途断开或读取超时算错误 |
| 思考时间 | `-think-time=50ms`，每个 worker 每次请求后等待；设为 0 可不加思考时间直接测请求上限 |
| 并发爬坡 | `-stages=1,4,8,16`，每级 `-stage-duration=15s`，总时长 60 秒；并发档位必须严格递增 |
| 通过阈值 | `-max-p95=500ms`、`-max-error-rate=0.01`（1%）。运行前由参数固定，非 2xx（含 429/5xx）都算错误；不跟随重定向，3xx 计入错误 |
| 吞吐事实 | 每级打印并发和吞吐相对上一级的变化百分比（第一级为 `-`）；工具不猜测饱和，也不因吞吐变化提前停止；结束时 `throughput:` 行给出吞吐最高级别及其 RPS，若不是最后一级则给出最后一级低多少百分比，若是最后一级则给出相对前一级的吞吐与并发增幅 |
| 停止条件 | 只有 p95 或错误率超过阈值才在该级停止并返回非零；其余情况跑完所有配置级别 |

每级输出请求数、RPS（按该级实际用时计算）、p95、错误数、错误率，以及并发和吞吐相对上一级的
变化百分比；最后输出 `throughput:` 汇总行。`result: PASS` 只表示所有已跑级别的 p95 和错误率都
没有超过阈值，不代表吞吐一定还没到顶。结果示例（实际日志请重定向到本机临时文件，不要提交）：

```text
stage: concurrency requests rps p95 errors error_rate concurrency_delta rps_delta
  1  412  27.5  38ms  0  0.00%  -  -
  4  1198  79.9  71ms  0  0.00%  +300.0%  +190.5%
throughput: peak concurrency=4 (79.9 rps); last stage rps +190.5% and concurrency +300.0% vs previous
result: PASS
```

若某级 p95 或错误率超过阈值，会在该级后打印 `knee: concurrency=<级别> reason=<原因>` 并立即返回
非零，不再运行后续级别；截至该级的 `throughput:` 事实仍会打印出来。

## 如何从输出判断容量

工具不再用百分比阈值猜测“到顶没有”，只打印每级的并发变化、吞吐变化和最高吞吐级别：

- `rps_delta` 仍明显为正、且随 `concurrency_delta` 同步增长：吞吐还在随并发上升。
- `concurrency_delta` 增加很多而 `rps_delta` 接近 0 或持续减小：增加并发几乎换不来吞吐，接近
  容量上限。
- `rps_delta` 明显为负：并发增加后吞吐反而下降，已经过载。
- `throughput:` 行的峰值级别不是最后一级，或最后一级的吞吐降幅/并发增幅明显失衡时，说明继续
  加并发没有收益；结合 p95 是否同时抬升判断真实瓶颈。

这些只是输出事实的读法，是否停止或调整并发由操作者决定，工具不会因此提前中断或返回失败。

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

- 工具命中 p95/错误率阈值会立即失败退出；吞吐变化只打印事实，不会按百分比提前停止。
  不要自动重试或在失败后提高并发。
- 运行中按 `Ctrl-C` 立即停止；确认 Console 和 staging 负载恢复后，重置数据再重跑。
- 出现 5xx、429 比例异常、Console 主机 CPU/内存饱和或数据库错误时，停止本轮并保留日志
  作为问题证据，不把它当作容量结论。

## 生产授权边界

工具默认拒绝所有目标，包括 `127.0.0.1:8080`、`127.0.0.1:8098` 和其他回环地址；生产
Console 只监听回环并经 SSH 端口转发访问，所以任何本机端口都可能是生产。必须显式传入与
`-base-url` 完全一致的 `-confirm-target` 才允许访问，且场景始终只读。生产负载测试仍需先
取得明确授权并完成影响面评审（只读、低峰窗口、单机单令牌、停止条件已确认），不得仅凭本
工具的标志绕过审批。
