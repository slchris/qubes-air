# 前端性能基线与 Bundle 预算

更新：2026-12-27。本文把 **lab（本机构建 + 无头浏览器）** 与 **field（真实用户 RUM）**
分开记录；未测出的数字不填推测值。当前前端是 Svelte 5 + Vite 8（`console/frontend`），
四个主路由都是同一 SPA 的 hash 视图：

| 路由 | Hash |
|---|---|
| `/` | `#dashboard` |
| `/qubes` | `#qubes` |
| `/monitoring` | `#monitoring` |
| `/jobs` | `#jobs` |

`App.svelte` 静态导入所有视图，没有按路由懒加载，因此四个路由的 initial JS 是同一份入口
与 vendor chunk。

## Lab 基线（单次运行，不是 field 数据）

环境：Node 22.24.0、Vite 8.3.4、Chrome 159.0.8154.107 headless、1280×800、无网络/CPU
节流；`vite preview` 服务生产构建，API 由 Playwright `page.route` 返回空的成功响应。
LCP/CLS 由 `PerformanceObserver` 采集，INP 通过点击一次侧栏按钮（`pointerdown`）采集。

| 路由 | Initial JS raw (B) | Initial JS gzip (B) | 总传输 gzip (B) | LCP (ms) | INP (ms) | CLS |
|---|---:|---:|---:|---:|---:|---:|
| `/` | 160168 | 55193 | 64188 | 80 | 16 | 0 |
| `/qubes` | 160168 | 55193 | 64188 | 68 | 16 | 0 |
| `/monitoring` | 160168 | 55193 | 64188 | 64 | 16 | 0 |
| `/jobs` | 160168 | 55193 | 64188 | 64 | 16 | 0 |

- 总传输 gzip 包含上述 JS 和 8995 B gzip 的 CSS，不含 HTML；分 chunk 独立 gzip 后求和。
- 包大小列已于 2026-12-27 加入 Web Vitals 归因代码后重新构建更新；LCP/INP/CLS 仍是上一轮
  同环境实测值，没有重新跑浏览器测速。
- 四次运行的 LCP 元素都是 `p`（会话检查/占位文本），`loadTime=0`、`renderTime≈startTime`，
  没有资源加载阶段；当前 lab 的主要耗时在渲染延迟，而不是下载。这个空 API 结果不代表真实
  后端或移动网络。
- 尚未运行移动设备仿真 + 网络节流的 Lighthouse，因此**真实失败阶段与移动端 LCP 元素仍需
  用 Lighthouse 确认**；不要用上表单次 lab 数字宣称 field 改善。
- INP 是单次 `pointerdown` 的 event-timing 值，仅用于确认采集链路，不构成交互压力基线。

## Field 基线（RUM）

当前**没有 field 数字**：生产尚未部署采样 RUM endpoint，也没有足够真实流量。启用后，
`qubes:web-vital`（或配置的同源 endpoint）事件按下方隐私/采样规则给出 field LCP、INP、CLS；
在收到真实样本前，field 表格保持为空，不与 lab 数字混写。

## RUM 隐私与采样审查

实现位于 `console/frontend/src/lib/rum.ts`，在 `main.ts` 启动时初始化：

- 只采集 `LCP`、`INP`、`CLS` 三个指标；只给四个主路由打标签（`/`、`/qubes`、
  `/monitoring`、`/jobs`），其他路由直接忽略。
- CLS 按标准 session window 聚合：相邻位移相隔不到 1 秒、从首条到最后一条总长不超过 5 秒的
  算一组，上报各组总和中最大的一组，而不是把整次加载的全部位移一直累加。浏览器不支持
  `layout-shift` 时不上报 CLS，避免把“无法测量”记成 0 分 good。
- LCP 只统计页面第一次切到后台之前画出的内容：初始化时读取
  `performance.getEntriesByType('visibility-state')` 找到最早的 hidden 时刻（打开时已在后台记为
  0），之后只记录更早的条目；若一条都不剩就不上报 LCP。
- INP 取 event-timing 中最差的交互；只观察 40 毫秒以上的事件，若全程没有达标事件则用
  `first-input` 兜底，保证快速访问也有 INP 样本。
- 每次页面切到后台（`visibilitychange` 为 hidden）都会上报当前最新值，`pagehide` 时再补一次
  最终上报，而不是只在第一次切后台时上报一次。
- Attribution 只保留经过白名单校验的元素标签名、安全 `id`（`[A-Za-z0-9_-]{1,64}`）、
  事件名和计时数值。不采集元素文本、class、URL、query、hash 原值、cookie、token、
  `Authorization` 或其他请求头。初始化时在 `window` 捕获阶段监听
  `pointerdown`、`pointerup`、`click`、`keydown`、`keyup`，按 `event.timeStamp` 记录最近
  50 条元素标签；点到按钮内部的文字或图标时向上归因到该按钮。收到性能记录时按 `startTime`
  匹配，因此被自身点击处理函数移除的按钮仍能归因到正确的标签和 `id`。
- 每次文档加载生成一个随机 `pageLoadId`（UUID），不持久化、不跨加载拼接身份；hash 路由共享
  同一次加载的指标，route 取初始化时的落地路由。
- 默认采样率 `0.1`（10%），在启动 observer 前按文档加载决定；`VITE_RUM_SAMPLE_RATE` 仅接受
  `[0,1]`，非法值按 `0` 关闭采样。
- 默认 sink 只在页面内派发 `qubes:web-vital` `CustomEvent`，不发网络请求。只有显式设置
  `VITE_RUM_ENDPOINT` 且值为单斜杠开头的同源相对路径时，才用 `navigator.sendBeacon` 尽力发送
  JSON。校验会拒绝控制字符和反斜杠，并用 `new URL` 按当前页面来源解析后比对 origin，因此
  绝对 URL、`//host`、`/\host`、`/\t/host` 等跨源写法都会被拒绝。启用该 endpoint 前仍需补
  服务端认证、请求体上限、限流和存储保留策略评审。

## Bundle 预算

`console/frontend/scripts/check-bundle-budget.mjs` 在 `npm run build` 后解析
`dist/index.html` 引用的 JS/CSS（入口与 `modulepreload`），按 gzip 9 计算大小并与预算比较：

| 项目 | 预算 (B) | 当前 (B) |
|---|---:|---:|
| Initial JS gzip | 65536 | 55193 |
| Initial JS raw | 184320 | 160168 |
| CSS gzip | 16384 | 8995 |
| 总传输 gzip | 98304 | 64188 |

超预算时脚本输出失败项并以非零退出；`vite.config.ts` 在 build 完成后调用它，
`npm run build`、`make frontend-check` 与现有 CI Build/Release 流程因此都会拦截回归。
`node scripts/check-bundle-budget.mjs --dist dist` 可单独复核；`npm run test` 包含
`scripts/check-bundle-budget.test.ts`，其中用 200 KiB 随机 JS 构造故意回归并断言命令失败。
