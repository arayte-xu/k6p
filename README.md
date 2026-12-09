# k6p

**Distributed load testing platform built on k6.** Control plane + agent pool, TestSpec compiler,
barrier-synced multi-instance runs, and an AI layer that writes TestSpec instead of scripts.

k6 只负责施压，k6p 补的是仪表盘、变速箱和副驾：场景可视化编排、多机分片齐发、压测机与执行过程可观测、结果能落到具体瓶颈。

> 当前状态：**P0 可用**。单机多分片、跨机分发、实时看板、结论报告、基线对比、CLI 门禁、AI 生成与解读均已实现，并在真实 k6 v0.54.0 上跑通双分片端到端（2875 请求 / 478 RPS / p95 19.6ms / 0 错误率 / 2 分片全部有数据）。

## 为什么不是 k6-operator

k6 原生不支持分布式，社区方案是 k6-operator（每个分片一个 Pod）。但压测机的 CPU、网卡、端口耗尽在 Pod 里是黑盒，也没法做容量池化调度。k6p 采用「中心控制面 + 每台压测机一个 Agent」：Agent 拉起 k6 子进程、采集本机资源、上报心跳；控制面负责分片、编排、聚合。K8s 作为第二执行后端保留。

## 四个设计原则

1. **控制面 / 数据面分离**，自建 Agent 而不是只用 operator
2. **AI 写 TestSpec，不写脚本** —— LLM 产出结构化意图，模板编译器产出 k6 JS，产物可校验、可 diff、可回滚
3. **压测结论的可信度优先于功能丰富度** —— 分位数不取平均、错误率按计数合并、threshold 全局复算
4. **观测必须两端闭合** —— 只有客户端 RT 时，归因最多到「服务端饱和」，说不出是 DB、线程池还是下游

## 本期范围

| 决策 | 结论 |
|---|---|
| 被测系统观测 | 只接 Prometheus 协议，云 APM / OTel 留接口不做实现 |
| 生产环境压测 | 不开放，`allow_prod_test=false` |
| SLO 来源 | 场景里手工填写，不接外部 SLO 平台 |
| 压力机来源 | 静态池优先，云弹性 / K8s 留接口 |

两个已知代价：Prometheus 依赖业务埋点，没埋点则服务端看板为空；压测目标在测试环境，规格与生产不同，拐点只能做参考。

## 已实现能力

| 模块 | 状态 | 说明 |
|---|---|---|
| TestSpec 领域模型 | ✅ | 六种 executor、变量提取、签名、数据集、hook、threshold |
| 确定性编译器 | ✅ | TestSpec → k6 脚本，同一输入字节级稳定，分片参数由环境变量注入 |
| 存储 | ✅ | SQLite（WAL），场景 / 执行 / 分片 / Agent / 洞察 / 审计 |
| 分片计划 | ✅ | 六种 executor 的切分规则 + 容量反算（带宽 / 端口 / CPU 取最紧） |
| 执行编排 | ✅ | 多分片并行、`--paused` 启动、T0 统一 unpause、盯盘、graceful stop |
| 跨分片聚合 | ✅ | 计数合并、CDF 加权分位、全局 threshold 复算、缺失分片降级 |
| 报告 | ✅ | 结论先行，含阈值明细与接口维度；可导出 Markdown 贴进 PR，或导出单文件 HTML 存档 |
| 基线对比 | ✅ | 与同场景上一次执行对齐，p95/p99 涨 20%、吞吐跌 10%、错误率涨 1pp 判为回退 |
| HTTP API + 控制台 | ✅ | 场景 CRUD、发起、SSE 实时曲线、报告、基线对比、Agent 列表、审计 |
| 分布式 Agent | ✅ | 心跳注册、任务下发、远程分片与本地同构（`ShardHandle`） |
| CLI + CI 门禁 | ✅ | `k6p validate / compile / run`，按阈值决定退出码 |
| AI | ✅ | TestSpec 生成（编译校验 + 一次重试）、报告解读（不参与判定） |
| 访问控制 | ✅ | `K6P_API_TOKEN` / `K6P_AGENT_TOKEN`，未配置即关闭 |
| 生产目标准入 | ✅ | 命中 `K6P_PROD_HOSTS` 时需 `allowProdTest` + **两位不同审批人** + 工单，发起人不能自审，CLI 同样受限 |
| Webhook 通知 | ✅ | 执行结束推飞书 / 钉钉 / 企业微信 / 自定义 JSON |
| 服务端观测 | ✅ | 压测期间按间隔拉 Prometheus，结果随 run 落库，与客户端 p95 做相关性归因 |
| 目标地址守卫 | ✅ | 元数据地址 / 链路本地 / 非 local 回环，建场景与发起两处都拦 |
| 自动熔断 | ✅ | 窗口错误率 / p95 连续越线主动停，原因写进洞察与报告，不拿生产做破坏性试验 |
| 长稳（soak）判据 | ✅ | 客户端 p95 时间线算漂移、斜率、变异系数，判 stable / degrading / noisy |
| 拐点检测 | ✅ | 同一条时间线上找突变时刻，渐变（线性爬升）不报，拐点标在压力曲线上 |
| 历史趋势 | ✅ | 同场景最近若干次执行按 p95 排一条线，识别单次突变与缓慢爬升 |
| 离线 HTML 报告 | ✅ | 单文件、零外链、内联 SVG 曲线，双击就看；CI 可当 artifact 存档 |
| 崩溃恢复 | ✅ | 控制面被杀后残留的 k6 进程，重启时按落库的控制地址停掉，再把执行标 orphaned |
| Agent 自愈 | ✅ | 压测机重启后按 `jobs.json` 收回上一轮的 k6；控制面发现分片 404 立即判失败，不再干等 |
| 跑前预检 | ✅ | 编译 + 目标守卫 + 逐个接口真打一次 + 容量，几百毫秒回答「这次能不能跑」 |
| 空跑（dryrun） | ✅ | 对内置假目标跑几次迭代，拿 k6 自己的解析器验脚本：表达式错、变量取空、步骤没走到一次全暴露 |
| 场景模板库 | ✅ | 六个内置模板（登录下单 / CRUD / 阶梯 / 长稳 / 尖峰 / 静态站），都过了校验、编译与空跑 |
| 密钥库 | ✅ | spec 只写 `secretRef`，密钥在控制面解析后注入 k6；解析不到就拒绝发起，不带着空密钥打 |
| 采样重建 | ✅ | 摘要缺失（被中止 / 控制面被杀）时用实时采样推算 KPI，全链路标「估算」且不参与判定 |
| 配额 | ✅ | 全局三条 + **按人**两条（进行中 / 当天），越界 429 且不落库、提示带变量名；默认不限 |
| 执行归属 | ✅ | 每条执行记 `actor`（`X-K6P-Actor` / `K6P_ACTOR` / 调度器），列表显示发起人；老库自动补列 |
| 分片放置 | ✅ | 按 VU / 带宽 / 内存三维容量分配，取最紧那一维打分；需求侧优先用上一场的实测字节数 |
| 按项目配额 | ✅ | 一套环境同时只压一个执行；项目从场景继承，请求头改不了账 |
| 项目目录 | ✅ | 项目能列出、能改名、能看用量（场景数/执行数/今天/进行中），只删空项目 |
| 可见性隔离 | ✅ | `K6P_TENANT_STRICT=1` 打开：项目分 owner/editor/viewer，列表按可见性筛，越权 403 并说明原因 |
| 账号与登录 | ✅ | `K6P_AUTH=1` 打开：密码换会话令牌（PBKDF2 / 只存散列），身份由令牌决定，越权失败即时失效 |
| 采样不丢 | ✅ | 客户端采样先追加写 `work/<run>/samples.wal`，5 秒批量落库，硬杀后重启重放 |
| 场景修订 | ✅ | 每次保存留完整快照，能看谁在什么时候把脚本改成了什么样，两版之间是结构化 diff |
| 满了能排队 | ✅ | 配额满时可选进队（`queue:true`）：位置可查、可退出、槽位一空自动接上，超时自动放弃 |
| 数据保留 | ✅ | 执行 / 采样 / 审计三条独立保留期，后台定期清理；默认永久保留 |
| 定时执行 | ✅ | 五字段 cron 到点自动发起，与人手发起同一套准入/配额/落库；生产目标不许定时 |
| 出站管控（nftables 白名单 / DNS 锁定） | ⏳ | 设计见文档 §7 与 §20.5，需 root，属压测机镜像 |

## 目录

```
cmd/k6p-server        控制面：HTTP API + 内嵌控制台 + 本机执行
cmd/k6p-agent         压测机 Agent：心跳、收任务、拉起 k6、透传指标
cmd/k6p               CI 命令行：validate / compile / run
internal/model        同 pkg/model，领域模型单一来源
internal/compiler     TestSpec -> k6 脚本（确定性模板，非 LLM）
internal/engine       分片计划、k6 进程、编排、远程 Agent、事件总线
internal/metrics      跨分片合并、分位插值、threshold 复算
internal/report       结论先行报告、基线对比、Markdown / 离线 HTML 导出
internal/store        SQLite 存储
internal/api          HTTP 接口
internal/ai           TestSpec 生成与报告解读
internal/policy       生产目标准入（域名清单 + allowProdTest + 审批）
internal/notify       执行结束 webhook 通知
internal/observe      Prometheus 采样（instant query，随 run 落库）
pkg/model             领域模型
web                   控制台（embed 进二进制，零 CDN 依赖）
hack/mockk6           假 k6：没有真实 k6 时验证编排链路
docs                  设计方案与 schema
```

## 快速开始

前置：Go 1.23+、k6 0.50+（`k6 version` 能跑即可，或用 `K6_BIN` 指定）。

```bash
go build -o bin/ ./cmd/...

# 控制面（本机即可跑通，无需数据库或容器）
./bin/k6p-server -addr :8080 -db k6p.db -work runs

# 浏览器打开 http://localhost:8080
```

本机多分片：

```bash
curl -X POST localhost:8080/api/v1/runs -d '{
  "scenarioId": "<上一步创建的场景 ID>",
  "shards": 4,
  "baseUrl": "https://staging.example.com"
}'
```

跨机分发（每台压测机装好 k6 后起 Agent）：

```bash
./bin/k6p-agent -server http://k6p.internal:8080 -labels region=sz -net-mbps 10000 -max-vu 3000

# 控制面启动时带上 Agent 地址，分片按各机容量分配（强机多分，弱机少分）
./bin/k6p-server -agents http://10.0.0.11:9090,http://10.0.0.12:9090
# 机器不一样强时给 Agent 起个名字，容量按 id 从库里取（配置里写了就以配置为准）
./bin/k6p-server -agents "weak=http://10.0.0.11:9090,strong=http://10.0.0.12:9090"
```

CI 里跑一次并卡阈值：

```bash
# 先用几百毫秒确认「能跑」，再花几分钟压
./bin/k6p preflight -f docs/examples/order-flow.json --base-url https://staging.example.com
./bin/k6p run -f docs/examples/order-flow.json -shards 4 --base-url https://staging.example.com
# 退出码：0 达标 / 1 未达标 / 2 执行异常（preflight 只有 0 能跑 / 1 不能跑）
```

接入 AI（OpenAI 兼容接口，任何兼容网关都行）：

```bash
export K6P_AI_KEY=sk-...
export K6P_AI_BASE_URL=https://api.openai.com/v1   # 可选
export K6P_AI_MODEL=gpt-4o-mini                    # 可选
```

未配置时控制台的 AI 按钮会返回 501，不影响其它功能。

## 安全相关的环境变量

全部留空即关闭，本地开发零配置；生产部署建议至少开前两个。

| 变量 | 作用 |
|---|---|
| `K6P_API_TOKEN` | 控制面 `/api/*` 的 Bearer Token，控制台首次 401 后会提示输入 |
| `K6P_AGENT_TOKEN` | Agent 注册与任务调用的共享令牌，与控制面令牌分开 |
| `K6P_PROD_HOSTS` | 生产域名清单，逗号分隔，支持 `*.corp.example.com` 通配 |
| `K6P_PROD_APPROVALS` | 生产压测需要的审批人数，默认 2（双人复核） |
| `K6P_MAX_ACTIVE_RUNS` | 同时进行中的执行数上限，默认 0（不限） |
| `K6P_MAX_DAILY_RUNS` | 当天发起的执行数上限，默认 0（不限） |
| `K6P_MAX_VUS_PER_RUN` | 单次执行的总 VU 上限，默认 0（不限） |
| `K6P_MAX_ACTIVE_RUNS_PER_USER` | **同一个人**同时进行中的执行数上限，默认 0（不限） |
| `K6P_MAX_ACTIVE_RUNS_PER_PROJECT` | **同一个项目**同时进行中的执行数上限，默认 0（不限） |
| `K6P_MAX_DAILY_RUNS_PER_PROJECT` | 同一个项目每天能发起的次数，默认 0（不限） |
| `K6P_PLACE_RESP_KB` | 放置时按多大的响应体估带宽，默认 10（KB）；压大文件必须调 |
| `K6P_PLACE_MEM_PER_VU_MB` | 放置时每个 VU 占多少内存，默认 3（MB） |
| `K6P_MAX_DAILY_RUNS_PER_USER` | **同一个人**当天发起的执行数上限，默认 0（不限） |
| `K6P_ACTOR` | CLI 的默认发起人（没传 `-requester` 时用它），也是执行归属人 |
| `K6P_TENANT_STRICT` | 置 `1` 打开项目可见性隔离（成员 / 可见性 / 角色判定）；默认为关，行为与以前一致 |
| `K6P_TENANT_ADMINS` | 管理员名单（逗号分隔）：全可见、能管任何项目的成员。严格模式下为空会自动退回宽松（开了账号体系则不退，第一个账号就是管理员） |
| `K6P_AUTH` | 置 `1` 打开账号体系：密码换会话令牌，`X-K6P-Actor` 默认不再算数 |
| `K6P_AUTH_TTL` | 会话时长，默认 `168h`（7 天）；退出、改密码、删账号会立刻作废令牌 |
| `K6P_TRUST_HEADER` | 开了账号体系后想继续认 `X-K6P-Actor` 时置 `1`（迁移期开关，不是常态） |
| `K6P_RETAIN_RUN_DAYS` | 终态执行（含分片 / 洞察 / 时间线）保留天数，默认 0（永久） |
| `K6P_RETAIN_SAMPLE_DAYS` | 只保留这么久的采样时间线，默认 0（永久） |
| `K6P_RETAIN_AUDIT_DAYS` | 审计日志保留天数，默认 0（永久） |
| `K6P_WEBHOOK_URL` / `K6P_WEBHOOK_FORMAT` | 执行结束通知，格式 `feishu` / `dingtalk` / `wecom` / 留空为 `{"text":...}` |
| `K6P_PUBLIC_URL` | 通知里的详情链接前缀，例如 `https://k6p.internal` |
| `K6P_SECRET_<名字>` / `K6P_SECRETS_FILE` | 签名密钥：前者一个变量一把，后者指向 `{"名字": "值"}` 的 JSON 文件 |

生产准入的判定顺序是**目标 → 清单 → 声明 → 审批**：目标 host 命中清单但 spec 里没有
`"allowProdTest": true`，直接 403；声明了但审批信息不全，仍然 403；两次拒绝都会写进审计。

审批是**双人复核**，不是一个人签字：

```json
{
  "scenarioId": "scn_...",
  "triggeredBy": "eddie",
  "approvers": ["alice", "bob"],
  "ticket": "OPS-1234",
  "reason": "大促前容量验证"
}
```

三条硬规则（`internal/policy`，有单测）：

1. **至少两位不同的人。** 同一个人写两遍、大小写不同地写两遍，都只算一位——
   报错会直接说「需要 2 位不同的审批人，当前只有 1 位（alice）」。
2. **发起人不能给自己批。** `triggeredBy` 出现在审批人里就拒，这是这条规则的全部意义。
3. **人数可调，但只能往严里调。** `K6P_PROD_APPROVALS` 默认 2；设成 1 等于关掉双人复核，
   属于自己给自己开的例外，写进变更记录。

CLI 用同一份规则：`k6p run -f spec.json -requester eddie -approvers alice,bob -ticket OPS-1234`，
少一位就 403，绕不过去。控制台发起生产目标时会依次问「你是哪位」和「两位审批人」，
发起人填自己会当场被拦下。

在清单之前还有一层**目标地址守卫**，不需要配置就生效：云元数据地址（`169.254.169.254`、
`100.100.100.200`、`fd00:ec2::254`、`metadata.google.internal` 等）、整个链路本地网段
（`169.254.0.0/16`、`fe80::/10`）、以及非 `local` 环境下的回环地址，建场景时就 400，
发起时 403 并写 `run.denied`。本机联调压自己的服务，把 `target.env` 设成 `local` 即可。
这层挡的是手滑和照抄教程，硬边界仍在压测机的出站规则（见设计文档 §7）。

```bash
K6P_PROD_HOSTS=api.prod.example.com K6P_API_TOKEN=$(openssl rand -hex 16) \
  ./bin/k6p-server -addr :8080
```

## 怎么看两次执行的差异

同一场景连续跑两次，控制台报告页会自动挂上「与基线对比」；也可以直接取：

```bash
curl -s localhost:8080/api/v1/runs/<id>/compare | jq
curl -s localhost:8080/api/v1/runs/<id>/export      # Markdown，可直接贴 PR
```

回归判定不靠感觉：p95/p99 上涨 ≥20%、吞吐下跌 ≥10%、错误率上涨 ≥1 个百分点，任一条命中就列入
`regressions`。阈值是常量，改代码才能改判据，避免每次讨论「这次算不算回退」。

## 接入被测系统的观测

压测机只能看到「请求慢了」，看不到「为什么慢」。在场景里写 `observe`，平台会在执行期间
按间隔拉 Prometheus，把结果和客户端 p95 放在同一根时间轴上对齐：

```json
{
  "observe": {
    "prometheus": "http://prom.internal:9090",
    "intervalSec": 5,
    "queries": [
      { "name": "cpu", "expr": "rate(container_cpu_usage_seconds_total[1m])", "unit": "core", "higherIsWorse": true },
      { "name": "db_pool_wait", "expr": "pg_stat_activity_count{state=\"active\"}", "unit": "conn" }
    ]
  }
}
```

几条约定：

- 只发 instant query，窗口计算自己写在 PromQL 里（`rate(...[1m])`）。平台不另造一套口径，也不会替你补点。
- 采样点落在本地 SQLite（`run_sample` 表），随 run 保留，事后能复现；不引入时序库。
- 报告里的观测段只做一件事：算每条服务端序列与客户端 p95 的皮尔逊相关系数，样本不足 5 个或某条方差为 0 就不出结论。

实测一次（`6 VU × 30s`，服务端故意随负载变慢，Prometheus 用桩）：

```bash
curl -s localhost:8080/api/v1/runs/<id>/observe | jq '.summary, .correlations'
# "cpu 与客户端延迟强同向变化（r=0.98），是本次压测最可疑的瓶颈"
# [{ "series": "cpu", "r": 0.983, "samples": 12, "strength": "强" }]
```

控制台报告页会画一张多曲线图，p95 虚线在上、服务端序列各自归一化在下，旁边是相关系数表；
Markdown 导出也带这一段。最高 |r| 都不到 0.5 时，报告会直接写「瓶颈可能不在被测服务内部」——
比留一片空白有用。

## 自动熔断与长稳判据

压测最怕的不是「跑出坏结果」，是「坏结果跑了一小时才发现」。场景里写 `abort`，
平台在执行中按窗口判断，越线连续命中就主动停：

```json
{
  "abort": {
    "errorRate": 0.3,
    "p95": 800,
    "consecutive": 3,
    "minRequests": 100
  }
}
```

几条约定：

- 看的是**窗口差分**（本窗口失败数 / 本窗口请求数），不是累计错误率。累计值一旦抬起来就再也降不下去，用它熔断会让一次已经恢复的执行被一路判死。
- `consecutive` 控制抗毛刺：连续 3 个窗口越线才停，单点抖动不打断执行。`minRequests` 防止低流量窗口误判。
- 停止走 k6 自己的控制接口（`PATCH /v1/status` 的 `stopped` 属性），让 k6 把手上的迭代收尾并把 summary 写完；30 秒内没退才强杀。这一点很关键——早期用进程信号在 Windows 上等于直接 Kill，summary 会整片丢失。
- 熔断是终态 `aborted`，不是 `failed`。原因写在执行详情、报告结论、`auto_abort` 洞察和 webhook 里，报告页顶部会提示「指标只覆盖停止前的部分」。

长稳（soak）判据复用同一条客户端 p95 时间线（采样常开，2 秒一个点），只回答一个问题：
**跑得久，有没有变差。**

| 量 | 算法 | 门槛 |
|---|---|---|
| 漂移 | 后半段与前半段 p95 中位数之比 | ≥ 20% 判 `degrading` |
| 斜率 | p95 对时间的最小二乘回归 | ≥ 1.0 ms/min 判 `degrading` |
| 变异系数 | 标准差 / 均值 | ≥ 0.5 判 `noisy`（抖动大到趋势不可信） |

少于 60 个采样点或短于 5 分钟不给结论——短测谈稳定性没有意义。
实测（300 点 / 10 分钟，p95 从 20ms 线性爬到 45ms）：

```bash
curl -s localhost:8080/api/v1/runs/<id>/report | jq '.soak'
# { "points": 300, "windowMin": 10, "firstHalfP95": 26.3, "secondHalfP95": 38.73,
#   "driftPct": 0.47, "slopeMsPerMin": 2.51, "cv": 0.22, "verdict": "degrading" }
```

soak 说「变差了」，但说不清「从哪一刻开始」。同一条时间线上再做一次单变点二分，
给出最显著的突变时刻，标在压力曲线上（橙色竖线）：

```bash
curl -s localhost:8080/api/v1/runs/<id>/report | jq '.changePoint'
# { "index": 120, "atSec": 240, "beforeP95": 20.05, "afterP95": 34.02,
#   "shiftPct": 0.7, "tStat": 149.31,
#   "summary": "执行到 4.0 分钟出现拐点：p95 从 20.1ms 抬到 34.0ms（+70%）" }
```

两条边界是刻意留的：

- **渐变不报**。纯线性爬升在二分法下也能切出「最优点」，但那里没有突变。
  判据比较两个模型的残差：两段均值模型的残差必须小于一条直线模型的一半，否则认为变化是渐进的，交给 soak 的斜率描述。实测同一批线性数据（20→45ms）拐点为 `null`、soak 为 `degrading`，语义不重叠。
- **每段至少 10 个点、总量至少 30 个点**。切得太碎时「两段均值差」本身就没有统计意义。

## 同场景的历史趋势

单次报告回答「这次行不行」，基线对比回答「比上次差多少」，趋势回答第三个问题：
**「一路在变差，还是就这一次抖了」**。场景编辑页底部打开就有，也可以直接调接口：

```bash
curl -s localhost:8080/api/v1/scenarios/<id>/trend | jq '.verdict, .summary'
# "rising"
# "在缓慢变慢：最近 4 次 p95 连续走高，累计 +23%（最新 19.1ms）"
```

两套判据，各抓一种形状：

| 形状 | 判据 | 结论 |
|---|---|---|
| 单次明显回退 | 最新一次 p95 与最近 5 次中位数比 ≥ +20% | `rising` |
| 缓慢爬升 | 最近 4 次单调走高且累计 ≥ +15% | `rising`（文案写「缓慢」） |
| 都在区间内 | 以上都不满足 | `stable` |

第二套判据是为真实场景加的：每次都只涨 9%，永远碰不到 20% 的线，但三次下来已经 +23%，
报告次次「达标」，人却感觉系统在变慢。基线用中位数并排除最新一次自身，避免自己污染自己；
只统计 `completed` 的执行——`aborted` 的 p95 只覆盖停止前一段，混进来会出现假断崖。

## 把报告发给不看平台的人

Markdown 在聊天窗口里会散架，截图又不能点。平台做了一份**单文件 HTML 报告**：
CSS 内联、曲线是手写 SVG，没有任何外链和脚本，双击就能开，邮件附件也能带走。

```bash
# 控制台报告页右上角有「导出 HTML」按钮
curl -sO "localhost:8080/api/v1/runs/<id>/export?format=html"

# CI 里顺手存档，再作为 artifact 传走
k6p run -f spec.json -html report.html
```

报告包含结论、KPI、压力曲线、拐点、长稳判定、阈值复算、接口维度、基线对比、观测归因——
有哪段数据就出哪段，短测不会硬凑出「长稳稳定性」这种空段落。

曲线是**上下两条带**（上 RPS、下 p95），不是叠在一个坐标系里：req/s 和 ms 量纲差得远，
放一起无论怎么归一化都会互相压住。两条带各自铺满自身量程、共用横轴，看的是
「同一时刻两件事怎么变」，不是绝对值对比。拐点用竖线标在图上。

## 控制面被杀了怎么办

k6p-server 被 `kill -9`、OOM 或整机重启时，它拉起的 k6 子进程**不会跟着退**。
这些进程会继续按原计划打压力目标，可能还要跑几十分钟，平台上却什么都看不见。

所以启动时会先做一件事：把上一轮的残骸收掉。

1. 扫出所有非终态执行，读每个分片落库的 `pid` / `control_addr`；
2. 还活着的就地停掉——本机走 k6 控制接口 `PATCH /v1/status`，远程走 Agent 的 `/stop`；
3. 再把执行标成 `orphaned`，写明「N 个分片中有 M 个残留进程已停止」，数据只覆盖崩溃前那一段。

```bash
# 正常 kill 会走优雅停机（先停分片再退），这条路径不涉及恢复
# 这里演示的是硬崩：控制面直接消失
taskkill /F /IM k6p-server.exe
k6p-server -db k6p.db
# level=WARN msg="recovered interrupted run" scenario=崩溃恢复验证 was=running shards=2 stopped=2 self_exited=0
```

**不做「接管继续跑」**。控制面重启后，T0 时刻、滑动窗口、熔断计数器这些内存状态全丢了，
拿残缺状态去判熔断比直接作废更危险。所以恢复的语义是「止血 + 说清楚」，不是「无缝续跑」。

已经自己退出的分片不算异常（`self_exited`），没有控制地址的老数据会标成「状态未知」——
两种情况都只影响文案，不影响流程。

## 压测机被杀了怎么办

控制面有恢复，压测机（`k6p-agent`）这边原本没有：任务表只在内存里，Agent 一重启就空了，
但它拉起的 k6 还在按原计划打流量；同时控制面去问分片状态只能拿到 404，会一直等到 6 小时的
轮询上限，整次执行就那么挂着。

现在两头都补上了。

**Agent 侧**：每拉起一个分片，就把 `分片 → pid / 控制端口` 写进工作目录的 `jobs.json`
（整份 JSON 原子写：先写 `.tmp` 再 rename）。重启时在对外服务之前，先把上一轮的残骸收掉：

```bash
k6p-agent -work k6p-shards -server http://k6p.internal:8080
# level=WARN msg="recovered 2 leftover shard(s): stopped=2 gone=0"
#   - shd_340b8d8b（端口 6565）已停止
#   - shd_9dcce545（端口 6566）已停止
```

判活**看控制端口，不看 PID**：PID 会被系统复用，拿它去杀进程有可能杀掉一个不相干的程序；
端口是 k6 自己绑的，能连上并回 `/v1/status` 就说明那个进程确实还是我们起的那个 k6。

**控制面侧**：`RemoteHandle.poll` 收到 404 不再 `continue`，而是立刻把分片判为 `-1` 结束，
并把原因一路带到报告页——`agent 127.0.0.1:19090 已不认识分片 shd_xxx（Agent 可能重启过），
该分片结果不可得`。5xx 和连不上仍然是临时故障，继续重试。

实测（2 分片、4 VU、120s，压测机中途 `kill -9` 再拉起）：

```
k6 仍在: 46036,47224          # Agent 死了，进程没死
recovered 2 leftover shard(s): stopped=2 gone=0
1.3s  status=failed           # 控制面从重启到判定失败
```

顺带修的两个「说不清」的问题：分片失败原因以前只落 k6 的 stderr，而 Agent 重启、连不上这类
情况 k6 根本没机会写 stderr，报告上就是一片空白；现在优先落编排层拿到的错误。执行级错误也不再
只写「no shard produced a summary」，会带上第一个分片的真实原因。

还有一处更隐蔽的误导：一个请求都没打出去时，`0 < 1000` 恒真，阈值复算会显示「全部通过」。
没有样本现在标「无数据」，不算通过——没测过和测过没达标是两件事。

## 发起之前先问一句「能不能跑」

一次 2 小时的压测在第 3 秒因为路径写错、服务没起、机器不够而失败，代价不是那 3 秒，
而是人已经等在那儿的时间。所以有 `preflight`：

```bash
k6p preflight -f spec.json
# 预检 订单主链路 · 能跑，但先看一眼（53ms）
#   pass   spec.valid        结构校验通过
#   pass   spec.compile      脚本编译通过 · d308b497b7a8
#   pass   target.guard      目标地址允许发起
#   pass   probe GET /orders 返回 200（53ms）
#   warn   probe POST /pay   返回 502（12ms）
#                             → 服务端已经出错。现在压它只会把错误率顶上去
#   warn   capacity          没有注册的压测机，只能在本机执行
```

四项检查，按「越早失败越省事」的顺序排：

1. **spec 校验与编译**：过不了就没必要往下走；
2. **目标守卫**：云元数据地址、非 local 回环、生产域名不带审批——这些发起时也会被拒，提前说；
3. **逐个接口真打一次**（每个接口最多一次、3 秒超时、上限 12 个）：连不上判 `fail`，
   4xx/5xx 判 `warn`——服务已经在报错不该拦住执行（压测可能正是要看这个），但必须让人先知道；
4. **容量**：VU 数超过压测机能力时提前说，否则报告会拿压测机自己的瓶颈去解释被测系统。

控制台场景编辑页的「跑前预检」用的是编辑器里的当前内容，不要求先保存；接口是
`POST /api/v1/preflight`，`scenarioId` 与 `spec` 二选一。

预检只回答「能不能开始」，不判断系统好坏。它不模拟真实压力，也不替阈值做决定——
那是压测本身的事。

## 编译通过，脚本却跑不起来

预检能告诉你「目标通不通」，但通不代表脚本对。生成 k6 脚本时，checks 里的条件、路径里的
`${变量}` 都只是**原样拼进去的字符串**——编译器不看它们的语法，只有 k6 自己的 JS 解析器会。
一个 `r.status ===` 少写了右操作数，编译照样通过，跑到线上第 0 秒才报 `Unexpected token )`。

`k6p dryrun` 干的就是这件事：起一个**进程内的假目标**，把真 k6 对着它跑几次迭代。

```bash
k6p dryrun -f spec.json
# 试跑 订单主链路 · 通过（53ms，k6 退出码 0）
#   走到    list       /orders × 3   GET /orders
#   走到    detail     /orders/${id} × 3   GET /orders/1

k6p dryrun -f bad.json
# 试跑 检查表达式坏了 · 没通过（45ms，k6 退出码 107）
#   未走到  a          / × 0
#   注意：脚本加载失败：k6 的解析器拒绝了生成的脚本（多半是 checks / 变量表达式写错了）
```

三个设计取舍：

1. **假目标给全字段**：`{"ok":true,"id":"1","token":"dry-run-token","data":[]}`。提取不到 `id`
   时路径会退化成 `/orders/undefined`，那才是最常见的坑，必须让提取链有机会拿到值。
2. **请求按最长字面前缀对回步骤**：`/orders` 和 `/orders/${id}` 都能匹配 `/orders/123`，
   只有最长的那条记这次命中，否则两条计数互相污染，看着都「走到了」。
3. **不判性能**：假目标延迟没有意义，所以阈值全部清空——试跑只回答「跑不跑得起来」。

顺手会检查**没有任何步骤 extract 过、也不是数据集列的 `${变量}`**，因为这些必然变成 `undefined`。
只提示不判失败：变量也可能来自 setup 的返回值。

控制台场景编辑页的「空跑一遍」同样用编辑器里的当前内容，接口 `POST /api/v1/dryrun`。
它和预检是两件事，建议顺序是：预检（目标通不通）→ 空跑（脚本对不对）→ 发起。

## 从模板开始，而不是从空 JSON 开始

第一次写 TestSpec 的人最容易错的地方不是语法，是**判据**：只断言 200、只填 duration 不填
preAllocatedVUs、写了 GET 却漏掉前面登录的 token 提取。这些错不会让脚本报错，只会让报告得出
一个没人敢信的结论。

所以场景列表页有一栏「从模板开始」，六个模板覆盖了日常会遇到的六种形状：

| 模板 | 用途 | 值得抄的地方 |
| --- | --- | --- |
| `login-order` 登录下单主链路 | 最常见的链路型压测 | token 用 `extract` 串起来；断言里有「真的拿到 token」 |
| `rest-crud` REST 增删改查闭环 | 写接口 | 四步共用 `${itemId}`；删掉自己不污染环境 |
| `ramp-find-knee` 阶梯摸底 | 找拐点 | 每级都停留 2 分钟，让曲线稳定下来再看拐点 |
| `soak-30m` 长稳 30 分钟 | 内存泄漏 / 连接泄漏 | constant-vus + 随机 think time，不是越大越好 |
| `spike-flashsale` 秒杀尖峰 | 限流与恢复 | 落回 10 VU 还有 1 分钟，看恢复而不是只看峰值 |
| `static-web` 静态站点首屏 | CDN / 网关基线 | 压的是连接和 TLS，不是业务逻辑 |

点「用这个模板」只要填一个目标地址，负载模型、断言、SLO、熔断条件原样带过来——
这些才是模板的价值，让人从零改反而容易改错。

每个模板都是**被测过的**：仓库里的 `internal/templates/templates_test.go` 会逐个跑校验、编译，
并且对着假目标真的空跑一遍，任何一个模板写错都会让 CI 红。模板不是「示例代码」，是能直接发起的东西。

接口是只读的：`GET /api/v1/templates` 列表，`GET /api/v1/templates/{id}` 拿完整 spec。
## 密钥放在哪：secretRef 与控制面解析

签名类接口（HMAC 头、时间戳 + nonce）最容易踩的坑不是算法，是**密钥怎么过去**：
写进 spec 就等于写进了 Git、写进了每次导出的报告、写进了审计表。

k6p 的做法是 spec 里只有名字：

```json
"signer": {
  "algo": "hmac-sha256",
  "secretRef": "shop-hmac",
  "template": "appId=perf&ts=${ts}&nonce=${nonce}&body=${rawBody}",
  "headers": { "X-Timestamp": "${ts}", "X-Nonce": "${nonce}", "X-Sign": "${sign}" }
}
```

`${ts}` / `${nonce}` 由脚本每轮生成，`${sign}` 是算出来的 HMAC；**密钥本身来自控制面**：

```bash
export K6P_SECRET_SHOP_HMAC='...'      # 名字大写、非字母数字转下划线
# 或
export K6P_SECRETS_FILE=/etc/k6p/secrets.json   # {"shop-hmac": "..."}
# 或直接指向已有变量（接 K8s Secret / Vault 注入）
"secretRef": "env:MY_SIGN_KEY"
```

三条规矩：

1. **解析不到就不发起。** 带着空密钥跑，服务端会回一片 401，报告上看起来是「系统不稳定」——
   这种误判比直接报错贵得多。所以密钥在拉起第一个分片之前解析，失败就把所有分片标 failed
   并写明原因，CLI 直接打印「原因: 签名密钥不可用：找不到密钥 …」。
2. **预检也会查。** `k6p preflight` 多一项 `signer.secret`，缺密钥时判定「不能跑」，不再去探接口。
3. **空跑不受影响。** `k6p dryrun` 用固定占位密钥，只验证脚本能不能走通，不验证签名对不对。

密钥只在控制面解析、只注入给 k6 进程的环境变量，不落库、不进日志、不进 spec；
`k6p validate` 会拦住「写了 signer 却没写 secretRef」这种必然跑错的配置。

## 执行被打断了，报告还会不会是 0

一次执行有三种死法会丢掉摘要：被熔断中止、控制面进程被杀、k6 自己崩了。以前这三种情况的报告长这样：

```
总请求 0 · 平均 RPS 0.0 · p95 0ms · 错误率 0.00%
```

**这不是「没有数据」，这是一句错话**——它把「跑了 60 秒、打了 400 多个请求」说成了「什么都没发生」。

k6p 现在退回到执行过程中一直在落盘的东西：引擎每 2～5 秒写一条的客户端采样
（`client.rps` / `client.p95` / `client.error_rate` / `client.vus`）。有采样就能推：

- 请求数 = Σ(采样点 RPS × 到下一个点的时间)，**空档按 15 秒封顶**，不凭空造请求；
- p95 = 各采样点 p95 的中位数，`p95Method` 标成 `sampled_median`；
- 错误率 = Σ(该段请求数 × 该点错误率) / 总请求数。

底线同样清楚：

1. **数字旁边永远写着「估算」。** headline 是「结论存疑：没有原始摘要，下面的数字由实时采样推算」，
   CLI 打「数据来源: 实时采样推算」，HTML / Markdown / 控制台的 KPI 标题都带「（估算）」。
2. **估算不参与判定。** 结论直接是存疑，阈值明细标「估算，不参与判定」——连请求总数都是乘出来的，
   拿它判 `p95 < 300` 只是把误差包装成结论。
3. **有摘要时采样一句都不插嘴。** 重建只在「一条摘要都没有」时触发，补缺逻辑没有机会覆盖真数据。
4. **按接口拆分不重建。** 采样只有全局值，没有 tag 维度，所以接口维度表在估算时显示 `—`，不显示 `0`
   （`0` 会被读成「这个接口没被打过」）。

## 别人压的时候，我的数字还准吗

共享平台最常见的翻车不是跑崩，是**互相污染**：几个人同时对一个预发环境发起压测，
彼此的 p95 都被邻居的流量抬高，最后每个人都拿到一个自己能解释、但都不对的结论。

三条闸门，按需打开（默认全不限）：

```bash
K6P_MAX_ACTIVE_RUNS=2 \
K6P_MAX_DAILY_RUNS=30 \
K6P_MAX_VUS_PER_RUN=300 ./bin/k6p-server -addr :8080 -db k6p.db -work runs
```

- 同时进行中超过 2 个 → `429 当前已有 2 个执行在跑（上限 2），等一个跑完再发起`；
- 当天第 31 次 → `429 今天已经发起 30 次执行...`；
- 单次计划 VU 超过 300 → `429 这次要 500 个 VU，超过单次上限 300；改小 load 或调大 K6P_MAX_VUS_PER_RUN`。

并发满的时候如果不想重来，可以带 `queue: true` 进队（见「槽位满了，可以排队等」）：
`202` + `queued`，位置可查、可退出，槽位空出来自动接上；当天次数和单次 VU 这两条不给排，
等多久都不会变好。

不是所有越界都该被当成错误处理，所以三条边界写死在代码里：

1. **挡住就是没开始，不落库。** 被 429 的请求不会在执行列表里留一条 `failed`——
   那是「平台坏了」，和「平台不让你跑」是两件事，要给的下一步也不同。
2. **默认不拦。** 默认上限会被误伤，误伤之后大家会把三条一起设成 0，然后连真需要的那条也没了。
3. **控制台提前说。** 首页配额卡显示「进行中 1/2 · 今日 3/30 · 单次 ≤ 300 VU」，到顶的那条变橙色，
   而不是等人撞一次 429 才知道。

配额只覆盖控制面发起的执行；`k6p run` 走本机临时库，不存在「同时几个在跑」这个状态，不做假检查。

## 数据库会不会长到撑爆

会，而且涨的不是执行记录，是时间线：一个 30 分钟的长稳执行，光客户端四个序列就是七千多个点，
开着服务端观测还要再来一遍。执行记录本身只有几百字节，表里 99% 的行是 `run_sample`。
「一天跑几次」的开发期看不出问题，十个人天天跑长稳的第二个月才会爆。

三条独立的保留期，默认全关（永久保留）：

```bash
K6P_RETAIN_RUN_DAYS=90 \
K6P_RETAIN_SAMPLE_DAYS=30 \
K6P_RETAIN_AUDIT_DAYS=180 ./bin/k6p-server -addr :8080 -db k6p.db -work runs -maintain 6h
```

启动时会先跑一次清理，之后每 `-maintain` 一次（默认 6h）：

```
level=INFO msg="retention enabled" runs=90d samples=30d audit=180d
level=INFO msg="retention: cleaned" runs=1 samples=61 audit=1
```

两条硬规则：

1. **只删终态执行。** 还在 `pending / running` 的哪怕很老也不动，它可能正被人盯着看曲线。
2. **删执行就连时间线一起删。** `run_sample` 没有外键，只删父记录会留下一批永远读不到、
   也永远不会消失的死数据——这种问题不报错，只是让文件慢慢变大。

控制台首页会显示当前生效的保留期（`docs/assets/ui-retention.png`），只在这条开了时出现。

## 每天上班前先跑一次，别靠记

冒烟这种活每天都要发生，每天都一样，那就别交给人记。控制台「定时」页写一条规则：选场景、填五字段 cron，
到点自己发起一次执行，跑出来的东西和手点完全一样（同样的分片、报告、基线对比），只是 `triggered_by=schedule`。

```bash
# 每工作日 8:50 冒烟（按控制面本地时区）
0 8 * * 1-5

# 每 15 分钟一次（`*/n` 是「每 n 个单位」）
*/15 * * * *

# 每天 9 点、12 点、18 点
0 9,12,18 * * *
```

`-schedule-tick` 决定最多晚多久触发，默认 20 秒——定时压测不需要秒级准点，但也不能晚到下一分钟。

两条规则值得记住：

1. **定时不许指向生产。** 双人复核的前提是有人在那一刻做决定，cron 没法在每次触发前把人叫醒。
   命中 `K6P_PROD_HOSTS` 的场景在建规则时就被拒（400），并留一条 `schedule.rejected` 审计。
2. **触发失败也推进下一次。** 被配额挡下就等下一个点，不重试——否则一条总被挡的规则会每 20 秒
   往审计里塞一条失败记录，一天四千多条，真正要看的东西全被埋了。

控制面重启不会补跑错过的点：过去那次执行反映的不是此刻的系统，补出来只会是错的数字。

![定时执行](docs/assets/ui-schedules.png)

## 额度算在谁头上：一个人不该能把平台占满

全局配额只回答「平台还能不能再吃一次」。它管不住这样一幕：同事 A 连开四个 500 VU 的执行，
B 点发起时被告知「已经有 4 个在跑，等一个跑完」——B 什么都没做错，但他要等 A。

所以配额多了一层：**按人**。

```bash
K6P_MAX_ACTIVE_RUNS=10 \
K6P_MAX_ACTIVE_RUNS_PER_USER=1 ./bin/k6p-server -addr :8080 -db k6p.db -work runs
```

```
$ curl -s -X POST localhost:8080/api/v1/runs -H 'X-K6P-Actor: alice' -d '{"scenarioId":"scn_x"}'
201 ...
$ curl -s -X POST localhost:8080/api/v1/runs -H 'X-K6P-Actor: alice' -d '{"scenarioId":"scn_x"}'
{"error":"alice 已经有 1 个执行在跑（每人上限 1），等自己的跑完；全局上限见 K6P_MAX_ACTIVE_RUNS，每人上限见 K6P_MAX_ACTIVE_RUNS_PER_USER"}
$ curl -s -X POST localhost:8080/api/v1/runs -H 'X-K6P-Actor: bob'   -d '{"scenarioId":"scn_x"}'
201 ...   # 全局还有额度，bob 不该被 alice 的用量挡住
```

身份从哪来：控制台右上角「未署名」点一下填名字（存本地），之后每个请求都带 `X-K6P-Actor`；
CLI 用 `-requester` 或 `K6P_ACTOR`；定时规则的执行算在 `schedule:<规则 ID>` 自己头上。

三条要点：

1. **自报身份不是权限。** 没有登录体系，谁都能自称 alice。这一层挡的是「不知道还有别人在压」，
   不是恶意——真要防恶意得先有账号体系。
2. **每条执行都记归属人。** 执行列表多了「发起人」一列，定时发起的还会标一个「定时」标签：
   「谁」和「怎么发起的」是两个字段，混在一起会出事（设计方案 §35.3 记了这次踩的坑）。
3. **没填名字就是 anonymous**，它自己也有一份额度——不署名不等于免检。

![执行归属](docs/assets/ui-actor-runs.png)

概览的配额卡会同时显示全局和「我的」（`docs/assets/ui-actor-dash.png`）：
全局还剩多少是一回事，我还能不能再跑是另一回事。

## 强机多分、弱机少分：轮转是错的

四台机器、八个分片，`i % 4` 每台两个。前提是所有机器一样强——真实环境里从来不是。
4 核的机器分到和 32 核一样多的 VU，它会先饱和，它的 p95 拖高整次执行的 p95，
报告上写「超标 40%」，你看的是压测机排队的时间。

现在按容量分：

```bash
# Agent 侧声明自己最多能吃多少（不写就按核数 × 40 估）
./bin/k6p-agent -server http://k6p:8080 -id weak   -max-vu 100
./bin/k6p-agent -server http://k6p:8080 -id strong -max-vu 300

# 控制面按 id 从库里取容量；= 前面是 id，后面是地址
./bin/k6p-server -agents "weak=http://10.0.0.11:9090,strong=http://10.0.0.12:9090"
```

8 VU 切 4 片，容量 100:300，落点是 1:3：

```
seq=0 agent=strong  seq=1 agent=strong  seq=2 agent=weak  seq=3 agent=strong
level=INFO msg="shards placed" shards=4 placement="weak=1/2VU strong=3/6VU"
```

![分片落点](docs/assets/ui-placement.png)

算法一句话：**大分片先放，每片落到「放上去之后负载率最低」的那台。**
容量不够不拒绝，照跑，但会告警并在摘要里给过载的机器打一个 `!`：

```
level=WARN msg="placement over capacity" want_vus=8 capacity_vus=6
```

两件顺带修掉的事，都是这个功能上线后才暴露出来的：

1. **2 个 VU 填了 4 个分片。** 有两片分到 0 个 VU，k6 报「the number of VUs must be more than 0」
   直接退出，整次执行判 `failed`——发起人只是多填了个数字。现在分片数会被夹到 VU 数以内并打 Warn。
2. **同一台机器跑两个 Agent 会抢端口。** 都从 6565 起分配 k6 控制端口，撞上就 106 退出。
   加了 `-port-base`：本地复现集群行为时用 6600 / 6800。

分片起不来时的错误也换了：以前只有 `exit status 104`（不查手册看不出是脚本配置错，106 才是端口占用），
现在带上 k6 自己说的话——`exit status 104: … the number of VUs must be more than 0`。

## 一个人没超，一个项目超了：配额得看项目

按人配额上线后，现场出现了另一种超额：alice、bob、carol、dave 各起一次 checkout 的压测，
每个人都是 1/1 之内，全局 10 个只用了 4 个——但 checkout 这套环境上同时压着 4 份流量，
被打挂，四个人的报告一起变红，然后一起问「系统为什么这么慢」。

这个量纲不是「谁」，是「哪套系统」。所以配额多了一层 **按项目**：

```bash
K6P_MAX_ACTIVE_RUNS=10 K6P_MAX_ACTIVE_RUNS_PER_PROJECT=1 \
  ./bin/k6p-server -addr :8080 -db k6p.db -work runs
```

```
bob   起 checkout  -> 201  project=checkout
alice 起 checkout  -> 429  项目 checkout 已经有 1 个执行在跑（项目上限 1），等一个跑完再发起；
                           或调大 K6P_MAX_ACTIVE_RUNS_PER_PROJECT
alice 起 search    -> 201  project=search      # 换个项目就放行
```

项目归属**只看场景**（右侧场景编辑器里的「项目」输入，缺省 `default`），发起时抄一份进
`test_run.project_id`。`X-K6P-Project` 头只用于**读**：顶栏切项目后，概览的配额卡变成
「项目 checkout 进行中 1/1」，发起执行时这个头被完全忽略——否则谁都能把 500 VU 记到别人项目上。

![按项目配额](docs/assets/ui-project.png)

判定顺序是 **全局 → 项目 → 按人**，因为 429 里说的必须是真正稀缺的那个资源。
反过来的顺序会告诉 alice「你的额度满了」，她去找管理员加个人额度，而卡住她的是项目。

## VU 一样多，网卡差五十倍：容量是三个数

上一节把「轮转」换成了「按 VU 容量分」。但 VU 也不是唯一的预算：同一个 8 VU 的场景，
压 200 字节的 `/healthz` 和压 200KB 的视频，压测机先耗尽的东西完全不同——
前者是 CPU，后者是网卡。内存同理，一台 32GB 的机器塞 4800 个 VU，k6 会先被 OOM 干掉，
现象是「这次执行少了一片」，报告里什么都不说。

所以容量从一个数变成三个，放置按**最紧的那一维**打分：

| 维度 | 容量 | 从哪来 |
| --- | --- | --- |
| VU | `-max-vu` → 核数×40 → 200 | Agent 启动参数 |
| 带宽 | `-net-mbps × 125000 × 60%` | 同上（默认 1000Mbps） |
| 内存 | 系统总内存 × 80% | Agent 自己探测，或 `-max-mem-mb` |

```bash
# 两台机器 VU 一样、网卡差 50 倍，压 200KB 的响应体
K6P_PLACE_RESP_KB=200 ./bin/k6p-server -agents "narrow=http://10.0.0.11:9090,wide=http://10.0.0.12:9090"
./bin/k6p-agent -id narrow -max-vu 8 -net-mbps 20
./bin/k6p-agent -id wide   -max-vu 8 -net-mbps 1000
```

```
placement="narrow=1/2VU wide=3/6VU"          # 只看 VU 会是 2:2
detail="narrow=2VU vu=25% net=55% mem=0%; wide=6VU vu=75% net=3% mem=0%"
```

把响应体按 20MB 估，两条网卡都装不下，告警会说清是哪一维：

```
placement="wide=4/8VU!"
detail="wide=8VU vu=100% net=437% mem=0%"
WARN placement over capacity dimension=net want=327680000 capacity=76500000
```

![大响应下的落点](docs/assets/ui-net.png)

一句话解释为什么是「最紧那一维」而不是三维平均：网卡 95%、CPU 1% 的机器，
平均之后看起来还有一半余量，于是再放一片就把它压爆了。**能承受多少由最缺的那样东西决定。**

需求侧三个参数都可覆盖：`K6P_PLACE_RESP_KB`（响应体大小）、`K6P_PLACE_MEM_PER_VU_MB`（每 VU 内存），
每 VU 的 RPS 则由场景的 rate 或 thinkTime 推。估不准的代价是放置偏一点，不会拒绝执行。

## 拼错一个字母，就多出一个项目：项目得是个能查的东西

项目配额（上一节）管住了「一套环境同时被压几份流量」。但 `projectId` 那时还是场景上的一个字符串，
于是有两个麻烦：**没有地方能看**（checkout 有几个场景、今天跑了几次？只能去查库），
**拼错不报错**（`checkuot` 和 `checkout` 是两个项目，各算各的额度，谁也不会发现）。

所以项目从字符串变成了目录里的一个对象：

```bash
curl -X POST localhost:8080/api/v1/projects \
     -d '{"id":"checkout","name":"结算链路","description":"下单到支付"}'
curl localhost:8080/api/v1/projects
```

```
ID        Name      scenarios  runs  active  today  maxActive
default   default   0          0     0       0      2
checkout  结算链路   3          5     1       5      2
search    搜索服务   1          1     0       1      2
```

控制台多了「项目」一页，每行能「切到 / 改名 / 删除」，`进行中` 与 `配额` 直接画成 `1/2`、`5/20`。

![项目页](docs/assets/ui-projects.png)

两个设计选择值得写下来：

1. **引用即登记。** 场景第一次写 `projectId: "checkout"` 时，服务端自动把它加进目录
   （`INSERT ... ON CONFLICT DO NOTHING`，幂等、不覆盖已改过的名字）。反过来「项目不存在请先创建」
   的结果是：大家为跑一次压测随口建个项目，目录里躺满 `test1`。门槛该放在「谁来看」，不该放在「谁来跑」。
2. **只删空项目。** 还有场景或执行引用时，删除返回 409 并报数量：
   `项目 search 还有 1 个场景、1 条执行，先清空再删`。因为 `project_id` 是字符串不是外键，
   删掉目录那条下次一引用又会被自动建回来——删了等于没删，还多了一段没人知道的历史。

`today` 按**自然日零点**算，和日配额同一个口径，否则页面上的「今天 3 次」和配额算的「最近 24 小时」
对不上时没人能解释。`maxActive`/`maxDaily` 一起返回，前端才画得出「还剩多少」而不是只有「现在多少」。

这一层本身**不是权限**：目录只管「有哪些项目、各自用了多少」。谁能看哪个项目、谁能改，
见下面「别人的项目，我看不见也跑不了」一节。

## 一个 VU 到底吃多少带宽：上一场已经量过了

上一节的放置算三维占用，但需求侧一直是估的：响应体默认按 10KB，要么用
`K6P_PLACE_RESP_KB` 全局覆盖。压一个返回 200KB 图片的接口时，10KB 低估了 20 倍——
宽网卡和窄网卡被当成一样用，窄的那台跑到 300% 带宽占用，p95 全线抬高，
而报告上写的是「被测系统变慢」。没人会想到「压测机的网卡满了」，因为平台从没说过这句话。

**但答案其实已经在库里。** 每片 k6 的 summary 里有 `data_received.count`（收回多少字节）
和 `http_reqs.count`（发了多少请求），相除就是每请求字节数——这不是估算，是刚跑出来的事实。

```
# 第一场：没有历史，按默认 10KB 估
INFO placement detail detail="narrow=2VU vu=50% net=11%" source="resp=10240B(default)"
# 第二场：同一个场景，用第一场量出来的 200KB
INFO placement detail detail="narrow=0VU wide=8VU net=367%" per_vu_bytes=34407835
     source="rps=50.10/VU(measured run_5761d88) resp=204812B(measured run_5761d88)"
```

| | 需求来源 | 落点（8 VU / 4 片，网卡 20Mbps 与 1Gbps） |
| --- | --- | --- |
| 第一场 | `resp=10240B(default)` | `narrow=2/4VU wide=2/4VU` |
| 第二场 | `resp=204812B(measured)` | `narrow=0VU wide=8VU`——窄机一片都不接 |

优先级是 **显式配置 > 实测 > 默认值**：写了 `K6P_PLACE_RESP_KB` 的人是在明确表态「我知道这个场景多大」，
自动推断不该盖掉它（否则一次测错的历史执行就再也纠正不回来）。
每 VU 的 RPS 另有一套：场景的 `rate` > 实测 > `thinkTime` > 1 次/秒。

三个约束值得知道：

1. **只看 `completed`。** 熔断停下的那次跑的是「逐渐变坏」的过程，拿它当基准会把下一次的需求高估成异常值。
2. **同场景才回填。** 跨场景借数据等于把「登录接口」的字节数用在「下载接口」上；复制出来的新场景本来就该重新量。
3. **第一场一定不准。** 冷启动没有历史，只能按默认值估——想看准，先手动跑一次小负载。

## 改过三次的脚本，得能看见改之前长什么样

场景表里只有一个 `spec_version` 数字：改十次它就变成 11，改一百次就是 101。
于是三个问题一直答不上——**谁改的、改了什么、上周三那次执行用的是哪版脚本**。
第三个最要命：执行上记着版本号，但那只是一个数字，对应的内容早被覆盖了。

现在每次保存都在同一个事务里留一份**完整快照**：

```
v3  alice  拉长到 30s 看长稳     改了 2 处（load 1、slo 1）
v2  bob    压到 8 VU            改了 6 处（flow 3、load 1、slo 2）
v1  alice  -                    起点
```

点「看差异」就是逐条的结构化 diff，不是整份脚本对红绿：

| 位置 | 旧值 | 新值 |
| --- | --- | --- |
| `load.duration` 修改 | `"5s"` | `"30s"` |
| `slo.p95` 修改 | `800` | `900` |

为什么存快照而不是存「改了什么」：动作只能向前推演，快照可以往回还原；
而「改了什么」正好能从两份快照算出来——反过来不成立。

几个实现上的取舍：

- **同事务。** 快照写失败而场景写成功，就会出现「改过的脚本没有历史」，这正是要消灭的状态。
- **摊平成叶子路径比较**（`flow[0].checks[1].expr`），所以模型加字段、加断言都不用改 diff。
- **列表只给摘要。** 一个改过 200 次的场景，列表里塞 200 份脚本没人看。
- **`:rev=1` 永远存在**，标注为「起点」，没有「相对上一版」的差异。

接口：`GET /api/v1/scenarios/{id}/revisions`（列表）、`GET /api/v1/scenarios/{id}/revisions/{rev}`（全文 + 差异）。
顺带修掉一个老问题：`PUT` 一个不存在的场景以前返回 200 且什么都没改，现在 404。

![场景修订历史](docs/assets/ui-revisions.png)

## 槽位满了，可以排队等

「满了就 429」只解决了「不许超额」，没解决「超额之后怎么办」。
4 个人的团队、上限 2 个并发时，最后都会变成同一件事：**盯着别人的执行列表，
等它变绿了再回来点一下**。平台把一件纯等待的事，变成了人的轮询任务。

现在发起时可以带 `queue: true`：

| 情况 | 不带 `queue` | 带 `queue` |
| --- | --- | --- |
| 槽位够 | `201`，立刻开始 | `201`，立刻开始 |
| 并发满了 | `429` | `202`，`status: queued` |
| 当天次数用完 / 单次 VU 超限 | `429` | `429`（等多久都不会变好，不骗人） |

排队中的执行是条正经记录：`GET /api/v1/runs/{id}` 里有

```
position 1 · ahead 0 · waitedSec 7 · blocked "在跑 1/1" · maxWaitSec 1800
```

后台每 2 秒扫一遍队，槽位一空就按**当初要的分片数**（落库了）接上；
排超过 30 分钟（`-queue-max-wait`）就转 `aborted` 并写明当时被什么挡住。
不想等，`POST /runs/{id}/stop` 直接退出队列，审计记 `run.dequeue`。

三个实现上的取舍：

- **默认不排队。** 「被拒」本身是有效信息，替所有人改成排队，等于把「立刻知道」
  换成「静默等待」。控制台在 429 之后会追问一句，而不是自动重试。
- **queued 不算占槽位。** 否则上限 1 时，第一条排队就把唯一槽位占了，永远轮不到。
- **不做严格队头阻塞。** 队头被自己项目的配额挡着时，队里别的项目照样起——
  让一个人超额，变成所有人的等待，那不叫公平。

![排队中的执行](docs/assets/ui-queue.png)

## 别人的项目，我看不见也跑不了

项目目录、按项目的配额都有了，但 `projectId` 一直只是个**统计维度**：任何人对任何项目
都有全部权限。界面上一有「项目」二字，人就会以为那是边界——直到实习生能删掉结算组的场景。

现在有一条真的边界，默认关着：

```bash
K6P_TENANT_STRICT=1 K6P_TENANT_ADMINS=alice,bob ./bin/k6p-server ...
```

不开的时候行为一行没变（`role()` 一律按 owner，等于不设边界）。开了之后：

| 角色 | 能看 | 能改脚本 / 发起 / 停执行 | 能管成员 / 改删项目 |
| --- | --- | --- | --- |
| `viewer` | ✓ | | |
| `editor` | ✓ | ✓ | |
| `owner` | ✓ | ✓ | ✓ |

三档是包含关系，不做自定义权限矩阵：压测平台的动作就三类，再细的粒度只会变成
一份没人读得懂的配置。管理员（`K6P_TENANT_ADMINS`）全可见、能管任何项目的成员。

拒绝时把话说清楚，而不是只回 403：

```
401  严格模式需要 X-K6P-Actor：没有身份就没有可见性
403  你不是项目 checkout 的成员；找这个项目的 owner 把你加进去
403  你在项目 checkout 里是 viewer，这一步需要 edit
```

四个工程取舍：

- **严格模式没有管理员 → 自动退回宽松。** 否则新项目里一个人没有，谁都没资格加第一个成员，
  第一件事就卡在死锁上。
- **谁第一个在空项目里建场景，谁就是 owner。** 这是不需要管理员介入就能让项目自立起来的
  唯一路径（审计记 `project.claim`）。
- **列表要过滤，不只是详情要 403。** 只挡详情的话，场景名、执行结论还都在列表里——
  那不是隔离，是遮羞布。场景 / 执行 / 定时 / 项目目录四个列表都按可见性筛。
- **不能删自己，也不能删掉最后一个 owner。** 两条都是 409，理由写清楚。
  放松一点就可能把项目锁成没人能管。

定时规则这一侧要单独说一句：`schedule` 表本身没有项目，得从场景 join 出来。
cron 到点时用**规则的创建者**判权、用 `schedule:<id>` 记配额——判权用「人」，记账用「桶」。
所以老规则（`triggeredBy` 还是 `schedule`）在严格模式下一律不跑，日志里能看到原因。

控制台上，项目页每行多了「成员」：

![项目成员](docs/assets/ui-members.png)

浏览器没法自己加请求头，演示时可以用两个深链参数：`?actor=alice` 把身份写进
`localStorage`，`?members=checkout` 直接展开成员面板。正式部署应该在反向代理上注入
`X-K6P-Actor`——它是**信任头，不是登录**，挡得住手滑，挡不住故意冒充。

## 登录之后，名字不再由自己说

上一节的边界有个明确的短板：`X-K6P-Actor` 是一个**谁都能写的头**。填别人的名字，
执行就记在别人头上、按人配额也算给别人；打开严格模式，还能直接看别人的项目。
它挡得住手滑，挡不住故意。

现在可以真的登录（默认关着，`K6P_AUTH=1` 打开）：

```bash
K6P_AUTH=1 K6P_TENANT_STRICT=1 ./bin/k6p-server ...
# 空库第一次：建第一个账号，它就是管理员
curl -X POST localhost:8080/api/v1/auth/setup \
  -d '{"actor":"alice","password":"alice-pass-1"}'
# 之后所有人：密码换令牌
TOKEN=$(curl -s -X POST localhost:8080/api/v1/auth/login \
  -d '{"actor":"alice","password":"alice-pass-1"}' | jq -r .token)
curl -H "Authorization: Bearer $TOKEN" localhost:8080/api/v1/scenarios
```

打开之后有三件事变了：

- **身份只认令牌。** 令牌每次请求回库校验，退出登录、改密码、删账号都立刻失效。
  `X-K6P-Actor` 默认不再算数——门装了锁还一直开着，等于没装。过渡期可以
  `K6P_TRUST_HEADER=1` 把它放回来。
- **执行归属不能自报。** 登录之后 `actor` 由令牌决定，body 里写别人的名字直接 `403`：
  「actor 只能是当前登录的 bob」。
- **账号的 admin 与 `K6P_TENANT_ADMINS` 名单合并。** 谁能看全部项目、谁能管人，
  两条路给出同一个答案；也因此严格模式在开了账号体系时不再回退宽松——
  第一个账号就是管理员，死锁不存在。

密码与令牌的处理：

| 项 | 做法 | 为什么 |
| --- | --- | --- |
| 密码存储 | `pbkdf2$120000$<salt>$<hash>`，PBKDF2-HMAC-SHA256 | 迭代数与盐写在值里，以后调参数老密码照样能验 |
| 会话存储 | 只存令牌的 SHA-256 | 库被拖走，里面的字符串也不能直接拿去登录 |
| 会话时长 | 默认 7 天（`K6P_AUTH_TTL=12h`） | 压测平台不是银行，天天重登只会让人把密码写在便签上 |
| 登录失败 | 同一账号连错 5 次锁 60 秒 | 顺带把「每秒 500 次 PBKDF2」这种打法变成一次 429 |

控制台顶部的「未署名」在开了账号体系后会换成「登录」；登录之后显示是谁（管理员带标记），
点一下退出。浏览器没法点按钮的场合（截图、排障）可以用 `?login=1` 直接打开登录框。

![登录](docs/assets/ui-login.png)

没登录时不会先撞一堆 401：控制台启动先问 `/api/v1/auth/status`，开了账号体系就把
登录框摆出来。这个接口本身是公开的——它要回答的正是「你要不要登录」。

## 曲线上的洞，是采样写丢的

## 曲线上的洞，是采样写丢的

采样是常开的：每 2 秒一跳，一跳 4 条序列。这些点一开始是直接写 SQLite 的。
SQLite 只有一个写者，而同一秒里还在写心跳、执行状态、分片状态、审计——
写锁一冲突，那一跳就 `database is locked`，只留一条 Warn 在日志里，点没了。

后果不是「数字算错」，是**曲线缺了几段**：timeline 上多个洞、
长稳判据（后段比前段慢多少）少几个点、拐点检测的滑窗少一跳。
全都不报错，只是让结论悄悄变松。

现在点先追加进 `work/<runID>/samples.wal`（一行一个点），每 5 秒批量落库：

| 情况 | 以前 | 现在 |
| --- | --- | --- |
| 写库时锁冲突 | 这一跳丢，日志一条 Warn | 点留在文件里，5 秒后重写 |
| 控制面被 `kill -9` | 最后几跳丢 | 重启重放补回 |
| 正常跑完 | 直写 | 收尾 flush，WAL 清空 |

落库用的是 `ON CONFLICT(run_id,series,ts_ms) DO UPDATE`，所以「同一批点提交两次」是安全的，
重试里没有任何去重逻辑。启动时 `samples wal replay` 把残留的点补进库再清空文件，
半行（写到一半被杀）直接跳过，不会因为一个残行让启动失败。

CI 里这一步是真杀进程验的：采样跑到第 4 秒时 WAL 里压着 4 行未落库，`kill -9`，
重启后日志 `samples wal replay points=4`，文件清成 0 字节，`/timeline` 拿到 1 个点
（4 条序列 / 4）。

两个边界：**WAL 是「不丢」不是「不重」**（靠 upsert 兜住，别改成 insert-only）；
**它不跨机器**——`work` 目录是控制面本地的，多实例共享一个 DB 时各自补自己的点。

## 没有 k6 时怎么验证链路

`hack/mockk6` 是一个假 k6，只实现编排器用到的 `version`、`run --address/--paused`
和控制端口上的 `/v1/status`、`/v1/metrics`。它不发真实请求，用来验证编译、分片、T0、聚合、判定这条链路：

```bash
go build -o bin/mockk6 ./hack/mockk6
K6_BIN=$PWD/bin/mockk6 MOCKK6_DURATION=4s ./bin/k6p run -f docs/examples/local-smoke.json -shards 2
```

真实 k6 的摘要由脚本里的 `handleSummary` 写到 `__ENV.SUMMARY_OUT`，不再依赖已被移除的
`--summary-export`；`unpause` 走 k6 的 JSON:API 结构，否则 k6 会返回 200 但状态不变。

## 主要接口

```
GET    /healthz
GET    /api/v1/stats
GET    /api/v1/scenarios            POST   /api/v1/scenarios
GET    /api/v1/scenarios/{id}       PUT    /api/v1/scenarios/{id}
DELETE /api/v1/scenarios/{id}
POST   /api/v1/scenarios/{id}/compile
POST   /api/v1/validate             校验未保存的 TestSpec
POST   /api/v1/compile              只编译不落库
POST   /api/v1/preflight            跑前预检（scenarioId 或 spec 二选一）
POST   /api/v1/dryrun               空跑：对内置假目标跑几次迭代，验脚本
GET    /api/v1/templates            内置场景模板列表
GET    /api/v1/templates/{id}       模板详情（完整 spec，可直接建场景）
POST   /api/v1/runs                 发起执行（可选 X-K6P-Actor 标身份）
GET    /api/v1/runs                 执行列表
GET    /api/v1/runs/{id}            执行详情（含分片）
POST   /api/v1/runs/{id}/stop
GET    /api/v1/runs/{id}/report     结论报告（含观测段）
GET    /api/v1/runs/{id}/observe    只取服务端时间线与相关性
GET    /api/v1/runs/{id}/timeline   客户端采样回放（RPS / p95）
GET    /api/v1/scenarios/{id}/trend   同场景多次执行的走势与判定
GET    /api/v1/runs/{id}/compare    与上一次执行的对比
GET    /api/v1/runs/{id}/export     导出报告（默认 Markdown；?format=html 离线单文件；?format=json 原始）
GET    /api/v1/runs/{id}/stream     SSE 实时流（带 ?ticket= 或已鉴权；token 未配置时无需参数）
POST   /api/v1/runs/{id}/stream-ticket  换一张 60 秒、只对这一条执行有效的 SSE 短票
GET    /api/v1/projects             项目目录（含场景数/执行数/今天/进行中/配额）
POST   /api/v1/projects             建项目（id 必填，重名 409）
GET    /api/v1/projects/{id}        单项目 + 用量
PUT    /api/v1/projects/{id}        改名 / 改备注
DELETE /api/v1/projects/{id}        只删空项目（有引用 409，default 不可删）
GET    /api/v1/projects/{id}/members            成员列表（owner 在前）
POST   /api/v1/projects/{id}/members            加人 / 改角色（role 缺省 viewer）
DELETE /api/v1/projects/{id}/members/{actor}    移出（不能删自己、不能删最后一个 owner）
GET    /api/v1/auth/status          开没开账号体系 / 这次是谁（公开）
POST   /api/v1/auth/setup           空库建第一个账号（有账号后 409）
POST   /api/v1/auth/login           密码换令牌
POST   /api/v1/auth/logout          退出（令牌立刻作废）
POST   /api/v1/auth/password        改密码（旧令牌全部作废）
GET    /api/v1/users                账号列表（管理员）
POST   /api/v1/users                加账号（管理员）
DELETE /api/v1/users/{actor}        删账号（管理员；不能删自己、不能删最后一个管理员）
GET    /api/v1/agents               压测机列表
POST   /api/v1/estimate             容量反算
GET    /api/v1/policy               当前准入策略（生产清单、鉴权开关）
GET    /api/v1/audit                审计（开隔离或登录后仅管理员）
GET    /api/v1/schedules            定时规则列表
POST   /api/v1/schedules            新建定时规则（生产目标 400）
PUT    /api/v1/schedules/{id}       改表达式 / 分片 / 开关
DELETE /api/v1/schedules/{id}       删规则
GET    /api/v1/ai/status
POST   /api/v1/ai/spec              自然语言生成 TestSpec
POST   /api/v1/runs/{id}/analyze    AI 解读
POST   /agent/v1/heartbeat          Agent 心跳
GET    /v1/jobs                     Agent 侧：本机当前挂着哪些分片（排障用）
```

## 文档

- [设计方案（完整，46 章）](docs/k6-platform-design.md)
- [TestSpec JSON Schema](docs/specs/test-spec-schema.json)
- [示例场景](docs/examples/order-flow.json)

## Roadmap

- **P1** 出站管控（nftables 白名单 / DNS 锁定，需要 root）
- ~~**P1** 真身份~~ 已完成：账号 + 会话令牌（见上文「登录之后，名字不再由自己说」）；成员与可见性见「别人的项目，我看不见也跑不了」
- **P1.5** 决策点：上线 4 周后看周活跃发起人数、自助发起占比、门禁拦截次数，不达标即停
- ~~**P2** 端到端归因、变点检测与拐点标注~~ 观测接入与拐点已落地，端到端 trace 归因仍缺
- ~~**P3** Spec 模式的 mock 干跑、场景模板库~~ 已完成（见上文「编译通过，脚本却跑不起来」「从模板开始」）
- ~~**P4** soak 判据、自动熔断~~ 已完成（见上文「自动熔断与长稳判据」）
- ~~**P6** 定时执行~~ 已完成（见上文「每天上班前先跑一次」）
- ~~**P5** 崩溃恢复~~ 已完成（见上文「控制面被杀了怎么办」「压测机被杀了怎么办」）；跨机器接管仍缺

## 贡献

Issue 和 PR 都欢迎。提交前请先读 [设计方案](docs/k6-platform-design.md) 的 §5（分布式执行）与 §16（踩坑清单），那里记录了最容易做错的十几件事。

## License

MIT。k6 本身是 AGPL-3.0，本项目不修改 k6，仅把它当作独立进程调用。