# Go 基准测试

后端基准覆盖最容易成为热点的三条路径；它们不连接真实 Console、Proxmox 或生产环境，
只使用内存输入和 `b.TempDir()` 下的临时 SQLite 文件。

| 区域 | 文件 | 覆盖内容 |
|---|---|---|
| 调度器 | `console/backend/internal/scheduler/bench_test.go` | `Scheduler.Select` 在 6 节点和 64 节点集群上的选点与拒绝条件构造 |
| 监控分页 | `console/backend/internal/handler/monitoring_bench_test.go` | `listMonitoringZones` / `listMonitoringQubes` 的 1 页与 5 页（每页 200 条）聚合 |
| 仓储 | `console/backend/internal/repository/bench_test.go` | 500 个 qube 的临时库：`GetByID`、默认首页 `List`、按状态过滤 `List`、`UpdateStatus` |

每个基准在测量前完成输入准备和数据库写入，并在计时区内只调用被测路径；
`-benchmem` 同时记录每次操作的分配字节数和分配次数。

## 运行方式

在 `console/backend` 下运行：

```bash
go test -run '^$' -bench . -benchmem -count 5 \
	./internal/scheduler ./internal/handler ./internal/repository
```

只看一个区域时用 `-bench` 过滤，例如：

```bash
go test -run '^$' -bench BenchmarkSelect -benchmem -count 5 ./internal/scheduler
```

把修改前后的输出分别保存，再用 `benchstat` 比较中位数和分布：

```bash
go test -run '^$' -bench . -benchmem -count 5 \
	./internal/scheduler ./internal/handler ./internal/repository > /tmp/bench-old.txt
# 修改代码后
go test -run '^$' -bench . -benchmem -count 5 \
	./internal/scheduler ./internal/handler ./internal/repository > /tmp/bench-new.txt
go run golang.org/x/perf/cmd/benchstat@latest /tmp/bench-old.txt /tmp/bench-new.txt
```

比较时使用同一台主机、尽可能空闲的环境和至少 `-count 5`；不要凭单次结果或跨机器的
绝对值下结论。基准用于本地和后续 CI 性能门禁，不在单次噪声结果上做硬性阈值判断。

## 基线

2026-12-26 在 `linux/amd64`（AMD Ryzen 9 3950X，32 线程，Go 1.27.4）上以
`-count 5` 跑出的中位数：

| 基准 | ns/op | B/op | allocs/op |
|---|---:|---:|---:|
| `BenchmarkSelect/nodes=6` | 3637 | 1426 | 37 |
| `BenchmarkSelect/nodes=64` | 35496 | 13318 | 349 |
| `BenchmarkListMonitoringZones/pages=1` | 726.3 | 1840 | 2 |
| `BenchmarkListMonitoringZones/pages=5` | 8684 | 22960 | 5 |
| `BenchmarkListMonitoringQubes/pages=1` | 721.2 | 1840 | 2 |
| `BenchmarkListMonitoringQubes/pages=5` | 8383 | 22960 | 5 |
| `BenchmarkQubeRepository/GetByID` | 23574 | 2748 | 84 |
| `BenchmarkQubeRepository/ListFirstPage` | 1021879 | 108318 | 2564 |
| `BenchmarkQubeRepository/ListFiltered` | 721216 | 55393 | 1315 |
| `BenchmarkQubeRepository/UpdateStatus` | 63943 | 440 | 12 |

绝对时间取决于机器、CPU 频率和 cgo SQLite；仓库基准还包含临时文件的磁盘行为。
同一主机上的分配数字和相对变化更稳定，适合作为回归参照。

## 首次改动对比

第一次用基线驱动的改动是 `Scheduler.Select`：去掉候选节点的临时切片与排序，改为
单趟扫描维护最优节点，同时保持“可用内存最多者胜、并列按名称排序”的既有行为和
`Considered` 输出。以下是修改前后在同一台主机上各跑 `-count 5` 的中位数：

| 基准 | 修改前 ns/op | 修改后 ns/op | 变化 | B/op 前 → 后 | allocs/op 前 → 后 |
|---|---:|---:|---:|---:|---:|
| `BenchmarkSelect/nodes=6` | 3637 | 3152 | -13.3% | 1426 → 825 | 37 → 33 |
| `BenchmarkSelect/nodes=64` | 35496 | 30285 | -14.7% | 13318 → 8293 | 349 → 345 |

其他两个区域的代码在该改动中未变，不记录前后对比。
