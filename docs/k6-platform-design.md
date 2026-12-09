# k6 压测平台设计方案（k6p）

> 版本 v1.0 · 2026-12-08
> 目标：把 k6 从「命令行工具」变成「团队级压测服务」——可视化编排场景、池化多实例施压、压测机与执行过程实时可观测，并用 AI 打通「写脚本 → 发起 → 盯盘 → 出结论」全链路。

---

## 1. 先给结论

三个设计取舍决定了这个平台的形态，先说清楚：

**① 控制面 / 数据面分离，自建 Agent 而不是只用 k6-operator。**
k6 原生不具备分布式能力，社区方案是 k6-operator（K8s 里每个分片一个 Pod）。但你的核心诉求之一是「监控压力机」，operator 把压测机变成了黑盒 Pod，压测机的 CPU、网卡、端口耗尽情况拿不到、也没法做容量池化调度。所以采用「中心控制面 + 每台压测机一个 Agent Daemon」：Agent 负责拉起 k6 子进程、采集本机资源、上报心跳，控制面负责分片、编排、聚合。K8s 模式作为第二种执行后端保留（Agent 本身可以是个 Pod）。

**② AI 不直接写 k6 脚本，AI 写 TestSpec。**
让大模型直接吐 200 行 JS，结果不可控、不可复现、改一次崩一次。做法是定义一层与语言无关的 **TestSpec（JSON）**：UI 的表单编辑器和 AI 的自然语言输入，产出的是同一个 TestSpec；再由确定性编译器把 TestSpec 编译成 k6 脚本。AI 的产出因此可校验、可 diff、可回滚。只有「高级脚本模式」才允许 AI 直接生成 JS，且必须过静态校验 + 干跑闸门。

**③ 压测结论的可信度优先于功能丰富度。**
大部分自研压测平台最终死在「数据不准」上：压测机自己先跑满了却不知道、跨实例 p95 直接平均、threshold 在每个分片各算一遍。这三点是本设计里反复处理的重点（见 §5）。

**④ 观测必须两端闭合。** 只采客户端 RT，归因最多说到「服务端饱和」，说不出是 DB、线程池、GC 还是下游。必须把被测系统的 Prometheus / APM 按 `run_id` 关联进来（§6.4），否则「智能分析」只能算半成品。

---

## 2. 现状与痛点

k6 的能力边界很清楚：

| 维度 | k6 现状 | 平台需要补的 |
|---|---|---|
| 场景编排 | JS 代码里写 `options.scenarios` | 可视化配置 + 模板 + 版本管理 |
| 分布式 | 不原生支持，需手工多机起 | Agent 池、自动分片、T0 对齐 |
| 压测机监控 | 无 | 资源水位、容量计算、瓶颈识别 |
| 执行可见性 | stdout 滚动日志 / 终端 dashboard | 实时曲线、事件时间轴、一键止损 |
| 结果分析 | summary 文本 + Prometheus 面板 | 结论先行报告、拐点识别、基线回归对比 |
| 脚本编写 | 需要懂 k6 API | AI 生成 + 校验 + 自愈 |

一句话：k6 是发动机，缺的是仪表盘、变速箱和副驾。

---

## 3. 整体架构

![架构图](assets/architecture.png)

### 3.1 分层职责

**接入层**：Web 控制台（React 18 + Vite + ECharts）、API 网关（REST + WebSocket，JWT + RBAC）、开放接口（CI 触发、Webhook、CLI）。

**控制面**（Go，单体模块化起步，按模块边界可拆微服务）：

- *场景服务*：TestSpec CRUD、脚本版本、参数化数据集、目标环境配置
- *执行编排*：分片计算、启动对齐、状态机、心跳超时判定、重试与中断
- *调度与配额*：定时任务、环境互斥锁（同一环境不允许并发压测，否则互相污染）、Agent 装箱、容量水位预留
- *结果聚合*：跨实例指标合并、全局 threshold 复算、报告生成
- *Agent 池与资源供应*：心跳注册、标签亲和（如 `region=sz`、`net=10g`）、容量上报；Provisioner 三种后端（静态池 / 云弹性 / K8s）负责「机器从哪来」与跑完释放
- *策略守卫*：目标白名单、VU/RPS/时长上限、自动熔断、高危操作二次确认

**AI 能力层**：统一 LLM 网关（多模型路由、提示词版本管理、Token 成本统计、全量审计）。四个能力：脚本生成、对话式编排、智能监控、智能分析。

**数据面**：Agent Daemon + N 个 k6 Runner 子进程。指标走 Prometheus remote-write 直写时序库，摘要 JSON 走对象存储。

**存储与观测**：PostgreSQL（元数据）、VictoriaMetrics（秒级时序，兼容 Prometheus 协议且写入性能更好）、MinIO/S3（脚本文档与报告）、Redis（队列/锁/缓存）、Loki（日志）。

**横切两块**：*观测接入*（MetricsProvider，只读接被测系统的 Prometheus / APM，按 `run_id` 关联，§6.4）和 *安全边界*（Agent 侧 nftables 出站管控、DNS 锁定、密钥引用，§7）。前者决定结论能不能落到具体瓶颈，后者决定平台能不能上线。

---

## 4. 核心模型：TestSpec

整个平台的数据中轴。UI、AI、编译器、执行编排、报告都围绕它转。

```json
{
  "version": 1,
  "name": "订单下单主链路",
  "target": { "baseUrl": "${env.BASE_URL}", "env": "staging" },
  "load": {
    "model": "ramping-arrival-rate",
    "stages": [
      { "duration": "2m", "target": 50 },
      { "duration": "5m", "target": 500 },
      { "duration": "3m", "target": 500 }
    ],
    "preAllocatedVUs": 300,
    "maxVUs": 4000,
    "thinkTime": { "type": "random", "min": 1, "max": 3 }
  },
  "flow": [
    {
      "id": "login",
      "method": "POST",
      "path": "/api/login",
      "body": { "username": "${data.user}", "password": "${data.pwd}" },
      "extract": [{ "var": "token", "from": "json", "expr": "$.data.token" }],
      "checks": [{ "name": "login 200", "expr": "resp.status === 200" }]
    },
    {
      "id": "create-order",
      "method": "POST",
      "path": "/api/order",
      "headers": { "Authorization": "Bearer ${token}" },
      "body": { "sku": "${data.sku}", "qty": 1 },
      "checks": [{ "name": "order 201", "expr": "resp.status === 201" }],
      "tags": { "biz": "trade" }
    }
  ],
  "data": { "source": "csv", "file": "users.csv", "strategy": "per-vu-row" },
  "thresholds": [
    { "metric": "http_req_duration", "selector": "name:create-order", "stat": "p95", "op": "<", "value": 800 },
    { "metric": "http_req_failed", "stat": "rate", "op": "<", "value": 0.01 }
  ],
  "tags": { "team": "trade", "version": "v2.3.1" }
}
```

设计要点：

- **`load.model` 直接对齐 k6 的 6 种 executor**，编译时一对一映射，不做语义转换，避免「平台语义」和「k6 语义」两套心智模型。
- **`flow` 是线性步骤数组**，支持变量提取（`extract`）和跨步骤引用（`${token}`）。复杂分支（if/loop/随机权重）放到「高级脚本模式」，用原生 JS 表达——80% 的压测场景是线性链路，不值得为 20% 把模型做成图灵完备。
- **`data.strategy`** 决定参数化方式，编译后落到 `SharedArray` 的切片偏移，保证多实例下每个 VU 拿到不同数据、且不重复。
- **`thresholds` 带 `selector`**，编译成 k6 的 tag 过滤语法（`http_req_duration{name:create-order}`）。

### 4.1 从 TestSpec 到 k6 脚本

编译器是确定性的模板代码（Go text/template），不是 LLM。输出形态：

```js
import http from 'k6/http';
import { check, sleep } from 'k6';
import { SharedArray } from 'k6/data';
import { randomIntBetween } from 'https://jslib.k6.io/k6-utils/1.4.0/index.js';

const users = new SharedArray('users', () => {
  return __ENV.DATA_FILE ? JSON.parse(open(__ENV.DATA_FILE)) : [];
});

export const options = {
  scenarios: {
    main: {
      executor: 'ramping-arrival-rate',
      startRate: 50,
      timeUnit: '1s',
      preAllocatedVUs: Number(__ENV.PRE_VUS || 300),
      maxVUs: Number(__ENV.MAX_VUS || 4000),
      stages: JSON.parse(__ENV.STAGES || '[]'),
    },
  },
  thresholds: JSON.parse(__ENV.THRESHOLDS || '{}'),
};

export default function () {
  const user = users[(__VU * 7919 + __ITER) % users.length];
  const resp0 = http.post(`${__ENV.BASE_URL}/api/login`,
    JSON.stringify({ username: user.user, password: user.pwd }),
    { tags: { name: 'login' } });
  check(resp0, { 'login 200': (r) => r.status === 200 });
  const token = resp0.json('data.token');

  const resp1 = http.post(`${__ENV.BASE_URL}/api/order`,
    JSON.stringify({ sku: user.sku, qty: 1 }),
    { headers: { Authorization: `Bearer ${token}` }, tags: { name: 'create-order' } });
  check(resp1, { 'order 201': (r) => r.status === 201 });

  sleep(randomIntBetween(1, 3));
}
```

关键点：**所有可变参数走 `__ENV` 注入**，脚本本身在多次执行之间字节级不变。这样脚本可以按 hash 缓存到 Agent 本地，也便于「同脚本不同负载」的对比测试。

---

### 4.2 造数与请求合法性

真实压测 80% 的工时不在「发请求」，而在「让请求合法」。这是初版最大的低估，TestSpec 补三块：

- **`signer`**：声明式签名。内置 HMAC-SHA256、RSA-SHA256、MD5 拼接、时间戳 + nonce 组合，参数从请求体或上下文按 JSONPath 取，编译期生成 `k6/crypto` 代码。自定义算法在「高级脚本模式」里注入片段。
- **`setup` / `teardown`**：整场执行前后各跑一次（k6 原生语义，只在单个实例执行）。典型用途：批量造 1 万条测试账号、预热缓存、跑完按标签批量删数据。
- **`correlate`**：上一步响应字段映射到下一步请求体路径，补齐 `extract` 只能提变量、不能定位到请求体的问题。

```json
"signer": {
  "algo": "hmac-sha256",
  "secretRef": "secret.sign.order",          // 引用密钥库，不落明文
  "template": "appId=${appId}&ts=${ts}&nonce=${nonce}&body=${rawBody}",
  "headers": { "X-Sign": "${sign}", "X-Ts": "${ts}", "X-Nonce": "${nonce}" }
},
"setup": {
  "concurrency": 20,
  "steps": [
    { "id": "seed-users", "method": "POST", "path": "/internal/seed",
      "body": { "count": 10000, "tag": "load-${run_id}" } }
  ]
},
"teardown": {
  "steps": [
    { "id": "cleanup", "method": "DELETE", "path": "/internal/seed?tag=load-${run_id}" }
  ]
}
```

`${run_id}` 是关键：造出来的数据带本次执行的唯一标记，清理只删自己的，绝不误伤别人的数据，也不会因为并发执行互相踩。

### 4.3 数据生命周期

- **造**：setup 阶段批量生成，全部打 `run_id` 标签
- **用**：`SharedArray` + VU 索引切片，跨实例靠 `execution-segment` 保证不重叠
- **清**：teardown 按标签删除；teardown 失败要重试并告警，不允许多人「压完就走」
- **兜底**：测试环境侧对压测数据设 TTL（如 24 小时归档），平台不作为唯一防线

### 4.4 断言分两层

`checks` 只判「HTTP 通不通」，业务对不对是另一回事——返回 200 但 body 里 `code: 50001` 是压测里最常见的假通过。

- **协议层**：status、header、响应耗时
- **业务层**：JSONPath 断言（`code == 0`、`data.orderId != null`）、列表长度、字段类型
- **数据层**（可选）：抽样回查数据库确认落库一致，命中率 1%

两层都通过才计入 `checks` 成功率，报告里分开统计，避免「99.9% 成功率」掩盖业务错误。

---

## 5. 分布式执行设计（最容易做错的部分）

### 5.1 分片策略

按 executor 类型分别处理，不能一刀切：

| k6 executor | 分片方式 | 说明 |
|---|---|---|
| `constant-vus` | `vus_i = total / N` | 简单均分 |
| `ramping-vus` | stages 不变，`vus_i = target / N` | 曲线形状保持一致，纵轴压缩 |
| `constant-arrival-rate` | `rate_i = rate / N` | 按速率均分，`preAllocatedVUs_i` 按比例 |
| `ramping-arrival-rate` | stages 的 `target / N` | 同上 |
| `per-vu-iterations` | `--execution-segment 0:1/N` | 迭代空间切分，避免重复执行 |
| `shared-iterations` | `--execution-segment 0:1/N` | 同上 |

`execution-segment` 是 k6 原生能力，`k6 run --execution-segment "0:1/4" --execution-segment-sequence "0,1/4,2/4,3/4,1"` 会把 VU 编号空间和迭代空间切成互不重叠的区间。**用在迭代型场景里是唯一正确的做法**——如果靠脚本内自己算 offset，很容易出现某实例多跑、某实例空转。

### 5.2 启动对齐（T0 barrier）

多实例压测最隐蔽的坑：各机启动时间差 3~8 秒，arrival-rate 场景下前几秒速率是零、后面又叠加，曲线完全失真。

做法：

1. 控制面算出 `T0 = now + 20s`（覆盖下发 + 拉脚本 + 进程冷启动的耗散）
2. Agent 用 `k6 run --paused --address 127.0.0.1:6565` 启动，此时 k6 已加载脚本但未开跑
3. Agent 把「已就绪」回报控制面，控制面确认 N 个分片全部就绪
4. 到 T0 前 500ms，控制面对各 Agent 下发 unpause；Agent 调 `PATCH /v1/status {"paused": false}`
5. 任一 Agent 未按时就绪 → 整个执行进入 `SYNC_FAILED`，重试一次，仍失败则降级为 N-1 分片并把实际分片数记入报告

各压测机必须跑 NTP/chrony，偏差 > 200ms 直接拒绝入库。

### 5.3 指标聚合：三个必须做对的地方

这是「平台结论不可信」的头号来源。

**① 比率指标不能取平均。** 实例 A 发了 100 个请求错 1 个，实例 B 发了 10000 个请求错 100 个，平均错误率是 0.5%+1%÷2 ≈ 不算对——真实值是 101/10100 ≈ 1%。必须用计数合并：`sum(http_req_failed_count) / sum(http_reqs_count)`。k6 summary 里 `metrics.http_req_failed.values` 带 `passes/fails`，取这两个数。

**② 分位数不能取平均。** 两个实例 p95 分别是 200ms 和 800ms，全局 p95 不是 500ms。两种解法：

- 首选：k6 输出 Prometheus 原生直方图（`k6_prometheus` 新版本支持 native histogram），时序库里用 `histogram_quantile()` 直接算全局；
- 退路：每个实例用 `handleSummary` 输出固定桶边界的直方图（5ms~60s 指数桶），平台侧合并桶后插值。
- 明确禁止：`avg(p95)` 这种写法出现在任何看板上。

**③ threshold 必须全局复算。** k6 的 threshold 是进程内评估的，10 个分片各自评估一遍，可能出现「每个分片错误率 0.9% < 1% 全通过，但全局 0.9% 其实也通过」——反过来更常见：某分片因为冷启动抖动单独失败，全局却达标。做法是 k6 内 threshold 只作为**分片级预警**，最终通过/不通过由平台用聚合指标按同一套规则再算一次，报告里以平台结论为准。

### 5.4 容量与装箱

- Agent 启动时上报：CPU 核数、内存、网卡速率、历史最大 VU 承载（由平台回写）
- Agent 心跳每 5s 上报实时水位：CPU%、内存%、网卡出/入带宽、k6 进程数、`ss -s` 的 TIME_WAIT 数、fd 使用率
- 调度时按 `可用VU = 历史最大VU × 0.7 - 已占用` 装箱，留 30% 水位（压测机跑满时的 RT 曲线本身就不可信）
- 容量未知的新 Agent 首次执行按保守值 500 VU 试探，跑完按实测吞吐回写

内核调优是 Agent 镜像的必备项，不做的话大并发下先挂的是压测机自己：

```conf
net.ipv4.ip_local_port_range = 1024 65535
net.ipv4.tcp_tw_reuse = 1
net.core.somaxconn = 65535
net.ipv4.tcp_max_tw_buckets = 262144
fs.file-max = 1048576
```

### 5.5 执行状态机

```
PENDING → QUEUED → PROVISIONING → SYNCING → RUNNING → COMPLETED
                        ↓            ↓         ↓
                    FAILED      SYNC_FAILED  ABORTED(用户/AI/熔断)
```

- 状态迁移全部落库 + Redis 分布式锁，保证幂等（Agent 重连重复上报不会造成状态乱跳）
- 心跳超时 15s 判 `AGENT_LOST`，编排器把该分片标记为数据缺失，报告里降级标注「覆盖度 87%，结论置信度中」
- 停止分两种：`graceful`（k6 `PATCH /v1/status {"stopped": true}`，让它把 summary 吐完）和 `force`（SIGKILL，无摘要）

---

### 5.6 压力机从哪来：Provisioner 与容量反算

设计初版把「Agent 池已存在」当成了默认假设，但「我要 10 台压力机」这句话里其实藏着三个问题：**机器从哪来、10 台够不够、怎么在 T0 前全部就位。**

#### 三层抽象

```
Provisioner   机器从哪来        Acquire(n, constraints) / Release(agents)
   └ Agent    机器上的守护进程   拉脚本、起 k6、采资源、报心跳
        └ Runner   一个 k6 进程   绑核、独立端口、独立 execution-segment
```

Orchestrator 只跟 `Provisioner` 接口打交道，不关心背后是物理机、云主机还是 Pod：

| 后端 | 实现方式 | 就绪耗时 | 适用场景 |
|---|---|---|---|
| **StaticPool**（默认） | 10 台常驻机预装 Agent，systemd 拉起 | < 1s，零拉起 | 日常回归、内网长期压测 |
| **CloudProvisioner** | 调 ECS/EC2/CVM API 建机，cloud-init 注入 token 与 `run_id` 装 Agent | VM 40~90s；容器 3~8s | 大促前临时扩容、跨地域施压 |
| **K8sProvisioner** | 每分片一个 Job/Pod，或直接用 k6-operator 的 TestRun CRD | 3~10s | 已有 K8s，压测机与被测服务同集群 |

#### 10 台的具体启动过程

![启动时序](assets/agent-startup.png)

关键在 **③ 就绪屏障**：控制面必须收齐 10 个 `/ready` 才广播 unpause。任一台没到，宁可降级到 9 台重算速率，也不让 9 台先跑起来——时间轴一错位，后面所有曲线都没法解释。

#### 容量反算：10 台到底够不够

用户说「要 10 台」，平台得能回一句「其实 4 台就够，10 台是浪费」。发起前按三项约束取最紧的那个：

- **带宽**：`RPS × 平均响应体 × 8 × 2`（双向）。1Gbps 网卡按 60% 实用算 75MB/s，响应体 20KB 时单机约 **3750 RPS**
- **端口**：短连接场景 `RPS × 连接存活秒数 < 28000`（可用端口扣掉 TIME_WAIT 占用）。5000 RPS × 60s = 30 万端口，单机必爆 → 要么开 keep-alive，要么拆到 11 台以上
- **CPU/VU**：简单 GET 每核 300~500 VU；带签名、加解密、多跳请求的复杂脚本每核 80~150 VU。16 核机跑复杂脚本约 2400 VU，RT 100ms 即约 **24000 RPS**

算例（16C32G / 1Gbps 网卡 / 响应 20KB / 复杂链路）：

```
单机有效能力 ≈ min(3750 带宽, 2400×10 CPU, 端口) ≈ 3000 RPS
留 30% 水位 → 单机建议 2100 RPS

目标 20000 RPS → 10 台刚好（10 × 2100 = 21000）
目标  8000 RPS → 4 台就够，10 台纯属浪费
```

这套估算是静态经验值。第一次在某个环境跑完后，把**实测单机吞吐**回写到 `agent.max_rps_est`，后续按实测值算，误差能收到 10% 以内。

#### 失败与降级

| 情况 | 处理 |
|---|---|
| 弹性建机部分失败（8/10 成功） | 重试 2 次；仍缺则按 8 台重算分片速率继续，报告标注「实际 8 台，覆盖度 80%」 |
| Agent 已注册但 `/ready` 超时 | 该台剔除，同上降级；同时标记 `drain` 待排查 |
| 运行中 Agent 掉线 | 其余分片继续，缺失分片在报告里标注，结论置信度降为中 |
| 10 台全部就绪失败 | `SYNC_FAILED`，直接失败并给出原因，不浪费压测窗口 |

弹性模式还要两道成本闸门：单次执行最大实例数（默认 20）、每台实例 `max_lifetime`（默认 2 小时强制回收），避免「忘关机器压了一夜」的账单。另外 AGENT 必须跑 chrony，与 NTP 偏差超过 200ms 的节点拒绝加入本次执行。

---

### 5.7 k6 版本与扩展管理

不同场景会用到不同的 k6 主版本，以及需要自己 build 的扩展（`xk6-output-kafka`、`xk6-redis`、gRPC 增强包）。混用版本会让指标定义不一致，属于「脏数据」来源，必须强硬管理：

- Agent 侧多版本并存：`/opt/k6/0.54.0/k6`、`/opt/k6/xk6-kafka-0.54.0/k6`，`current` 软链指向默认版本
- TaskSpec 携带 `k6_version` 字段；Agent 找不到指定版本时**直接拒绝执行并上报**，不做自动降级
- 每台 Agent 心跳上报已装版本清单，场景编辑页只允许选择「全池可用」的版本
- 扩展由平台统一 build（CI 里跑 `xk6 build`），产物入对象存储，Agent 按需拉取，避免各机手工编译

### 5.8 测试类型与 profile

设计初版只覆盖了「负载测试」，但四类测试的判据、配额、数据保留完全不同，必须分开建模：

| 类型 | 目的 | 典型时长 | 判据 | 配额与保留 |
|---|---|---|---|---|
| `load` | 验证目标负载下是否达标 | 10~30min | p95/p99、错误率 | 常规 |
| `stress` | 找容量拐点 | 20~60min | 拐点 RPS/VU、拐点后是否可恢复 | 常规，需预约 |
| `soak` | 内存泄漏、连接池衰减 | 2~12h | RT 随时间斜率、RSS 单调性、错误率漂移 | 独立配额，指标 10s 降采样 |
| `spike` | 抗突发能力 | 10~20min | 错误峰值、恢复时间 | 常规 |

soak 和 load 的结论逻辑必须分开：soak 不看「p95 是否达标」，只看「p95 随时间的斜率是否显著为正」「内存 RSS 是否单调上升」。用 load 的判据去评 soak，报告会说一堆正确的废话。

---

## 6. 实时监控设计

### 6.1 采集内容

| 层 | 指标 | 频率 |
|---|---|---|
| 压测机 | CPU/内存/网卡带宽/TIME_WAIT/fd/k6 进程数/上下文切换 | 5s |
| k6 执行 | `http_reqs`、`http_req_duration`(p50/90/95/99)、`http_req_failed`、`vus`、`iterations`、`dropped_iterations`、`iteration_duration` | 1s |
| 业务链路 | 按 `name` / `biz` tag 拆分的单接口指标 | 1s |
| 平台 | Agent 队列深度、任务等待时长、存储写入延迟 | 10s |

前端走 WebSocket 增量推送（后端从 VictoriaMetrics 做 1s 滚动查询，100ms 批次合并推送），避免每个浏览器直连时序库。

### 6.2 智能判定：规则先行，LLM 解释

不逐秒调 LLM——成本扛不住，延迟也扛不住。分层：

**第一层：硬规则（本地计算，毫秒级）**

| 观测 | 判定 | 动作 |
|---|---|---|
| `dropped_iterations > 0` 持续 10s | 压测机打不满目标速率，**本轮数据不可信** | 黄色告警 + 建议扩容 Agent |
| Agent CPU > 85% 且 RT 同时上升 | 客户端侧瓶颈 | 红色告警 + 标记结果效力降低 |
| error_rate 连续 30s > 阈值 | 服务端异常或过载 | 自动熔断（可配置） |
| 网卡出带宽 > 80% 线速 | 网络瓶颈 | 黄色告警 |
| TIME_WAIT > 3 万 | 端口即将耗尽 | 黄色告警 + 提示内核参数 |

**第二层：统计变点（服务端计算，秒级）**
对 p95 序列跑 EWMA（α=0.3）+ CUSUM 变点检测，识别「性能陡降点」。这是压测最有价值的产出——**容量拐点**：在 T 时刻、VU=X、RPS=Y 时 p95 从 180ms 跃升到 900ms。平台自动打点标注在曲线上。

**第三层：LLM 诊断（事件驱动，仅在规则命中或变点出现时调用）**
输入结构化上下文：最近 120s 指标摘要、Top5 错误消息聚类、Agent 资源快照、历史同类执行表现。输出 ≤3 句话的诊断 + 1 个建议动作。不喂原始时序数据（token 浪费且噪声大）。

### 6.3 看板布局

执行详情页四象限：左上实时 RT 分位曲线（带拐点标注）、右上 RPS/VU 双轴、左下错误率与错误 TopN、右下压测机资源热力条。底部事件时间轴（启动/扩容/告警/熔断/拐点），支持回放。

---

### 6.4 被测系统侧观测（端到端归因）

只采客户端指标，归因链条走到「服务端容量饱和」就断了。要能说出「DB 连接池打满、等待队列 120、慢查询集中在 order 表」，必须接被测系统。

**统一抽象**：

```go
type MetricsProvider interface {
    Probe(ctx context.Context, target Target) (Schema, error)   // 探活 + 可用指标清单
    Query(ctx context.Context, q Query, from, to time.Time) (Series, error)
    Annotations(ctx context.Context, runID string) ([]Event, error) // 发布/扩缩容事件
}
```

**本期只实现 Prometheus 协议**（兼容 Prometheus / VictoriaMetrics / Thanos / Mimir）。云 APM（ARMS、腾讯云 APM）与 OTel 链路关联作为后续可选扩展，接口留好、实现不做——这是整个平台接合面最多的一块，每个团队都不一样，先做覆盖面最大的一种。

**关联方式，按精度从高到低**：

1. **标签注入**（最优）：压测期间网关给请求加 `x-load-run-id`，服务端把它写进 metrics label。一次查询就是「本次压测造成的流量」，不受其它业务干扰
2. **时间窗 + 服务名过滤**（兜底）：精度差一档，报告里标注「按时间窗关联，可能混入其它流量」
3. **链路追踪**：k6 注入 `traceparent`，采样 1~5%，跑完能下钻到单个慢请求的完整调用链

**归因要看的「服务端四联图」**：CPU / 内存、GC 停顿时长与频率、连接池使用率与等待队列、DB 慢查询数与平均耗时。再加两个：下游依赖 RT、线程池拒绝数。

有了这层，归因才能从「服务端饱和」细化到「连接池耗尽 → 慢查询积压 → 上游超时」，这才是团队愿意为平台付费的那句话。

### 6.5 错误样本留存

只知道「错率 3%」，不知道错在哪，等于给了结论不给证据。排查时最想要的是失败请求的原文。

- **采样**：错误的前 100 条全留 + 之后 1% 抽样 + 每个错误类型至少 3 条；单次执行样本上限 200MB
- **采集**：`http.setResponseCallback` 里判断 `status >= 400` 或响应体命中错误特征，截取 request header（脱敏 Authorization / Cookie）+ body 前 2KB + response body 前 4KB
- **传输**：本地攒批，30s 压一个 gzip 上 MinIO，路径 `runs/<run_id>/errors/<agent>/<seq>.jsonl.gz`
- **脱敏**：手机号、身份证、token 正则替换；密钥类字段直接丢弃，不入库
- **展示**：报告按「错误类型 × 接口」聚合，点开可看原文，支持与正常样本对比

---

## 7. 安全与隔离

压测平台的本质是「合法的 DDoS 工具」，安全边界的重要性高于功能。

**出站管控（硬边界）**。应用层白名单不够——脚本是任意代码，一句 `http.get("http://10.0.0.5/admin")` 就能绕过。Agent 侧必须做三层：

- **nftables 出站规则**：只放行目标白名单的 IP:port，其余 DROP。规则按任务动态下发，任务结束立即清空
- **DNS 解析锁定**：域名先解析再校验（不在内网保留段，除非显式允许），把结果 IP 写进 nftables，杜绝 DNS rebinding
- **禁用高危目标**：云元数据地址 `169.254.169.254`、控制面自身端口、其它 Agent 的端口，硬编码拒绝

**多租户隔离**：项目级资源配额（VU·小时、并发生数、存储）、环境级互斥锁（同环境同时只有一个执行）、数据可见性默认项目内（跨项目需显式授权）。

**密钥管理**：签名密钥、目标系统账号不进脚本明文，TestSpec 里用 `secretRef` 引用平台密钥库（Vault / KMS）。运行时由 Agent 解密，通过环境变量注入 k6 进程，进程退出后立即清理。

**审计**：所有写操作（建场景、发起、停止、改策略、AI 发起、改白名单）落审计日志，保留 180 天，含操作人、IP、before/after。

**生产环境：本期不开放**。`feature_flags.allow_prod_test` 默认 `false`，`is_prod=true` 的环境直接拒绝创建执行，不进入审批流程。开关打开后才启用「二次人工审批 + 流量不超过线上峰值 5% + 独立一键停止通道 + 不允许 AI 自主发起」——这部分本期只留设计，不实现代码。

因此本期的安全重心是前四条：**防止压测机乱打到内网其它服务、防止偷云凭证、防止脚本带明文密钥外泄、出事后能追溯**。

---

## 8. AI 设计

### 8.1 AI 网关

一个内部服务，所有 AI 调用统一入口：

- 多模型路由：复杂生成用强模型，报告润色/分类用轻模型，按任务类型配置
- 提示词版本化存储 + A/B，prompt 改动可回归
- 全量会话落库（谁、什么时候、输入什么、输出什么、采纳与否）
- Token 成本按项目/用户统计，设月度配额
- 输出全量过敏感信息过滤（避免把压测目标的内网地址、账号密码带进第三方模型）

### 8.2 能力一：脚本生成

**输入三档**：自然语言描述 / 接口文档（OpenAPI 3、Postman 集合、HAR、cURL）/ 已有脚本改造。

**流水线（7 步，前 5 步全自动）**：

1. *意图解析* → 结构化 TestSpec 草稿
2. *RAG 检索*：从脚本模板库、历史执行、团队规范（如「所有域名必须走 `${env.BASE_URL}`」）里取 2~3 个 few-shot
3. *生成*：LLM 输出 TestSpec JSON（严格 JSON Schema 约束，用结构化输出模式）
4. *静态校验*：JSON Schema 校验 → 编译成 k6 脚本 → esbuild 语法解析 → 规则检查（禁硬编码域名/IP/密钥、禁 `k6/x` 本地文件读取、metrics 命名规范）→ `k6 inspect` 校验 options 合法性
5. *干跑*：`k6 run --vus 1 --iterations 1`，验证链路能通、extract 变量能取到。**打到哪里**按三级策略决定（见下）
6. *自愈*：任一步失败，把错误原文回灌给 LLM 修复，最多 3 轮
7. *人工确认*：并排 diff 展示 TestSpec 与生成脚本，确认入库（版本化，可回滚）

**为什么把编译分离出来**：LLM 只负责「业务语义 → 结构化意图」，模板负责「意图 → 可运行代码」。这样模型升级或换模型时，脚本风格保持稳定；生成结果的 diff 也只出现在语义层，review 成本低一个数量级。

**质量评估**：维护 20~30 个「黄金用例」（典型登录链路、带签名的开放 API、文件上传、WebSocket 长连接、gRPC 等），每次改 prompt 或换模型跑一遍回归，看三个数：语法通过率、干跑通过率、人工采纳率。

**干跑打到哪里**（初版悬空的地方）。不能打目标环境，会写脏数据；纯 mock 又验不出真问题。三级策略：

| 级别 | 条件 | 做法 | 验出什么 |
|---|---|---|---|
| L1 只读探针 | 场景配置了 `readonlyProbe` | 打测试环境的只读接口 | 真实连通性、真实鉴权 |
| L2 内置 mock | 无只读接口 | 平台内置 mock 服务，由 OpenAPI 自动生成响应与常见错误码 | 语法、变量提取、链路顺序 |
| L3 仅静态检查 | 连 OpenAPI 都没有 | 不干跑，报告标注「未干跑，链路正确性未经验证」 | 语法与 options |

L2 的 mock 服务还有一个副产品：作为「黄金用例」的固定靶子，让脚本生成的回归测试不依赖真实环境。

### 8.3 能力二：对话式编排

Function Calling 暴露给模型的能力（每个都过策略守卫）：

| 工具 | 说明 |
|---|---|
| `search_scenarios` | 检索已有场景 |
| `draft_test_spec` | 生成/修改 TestSpec 草稿 |
| `estimate_capacity` | 按历史数据 + Agent 池容量给出建议 VU/时长 |
| `validate_script` | 触发静态校验 + 干跑 |
| `start_test` | 发起执行（**高危**） |
| `stop_test` | 停止执行 |
| `get_run_status` | 查状态与实时指标 |
| `query_metrics` | 按 PromQL 语义查询聚合指标 |
| `compare_with_baseline` | 与历史基线对比 |

**安全边界（不可协商）**：

- 目标域名必须在项目白名单内，`prod` 环境需要「双人确认」标记
- 硬上限：单次 ≤ 5000 VU、≤ 10000 RPS、≤ 60 分钟、同时运行 ≤ 3 个执行
- `start_test` 一律走「先出预估单（VU/时长/预估请求量/目标环境）→ 用户点确认」两步，AI 不能自我确认
- AI 的所有写操作留审计日志，可追溯到会话 ID

对话示例：

> 「上个月那套下单链路，按 800 RPS 跑 10 分钟，看看 2.3.1 版本有没有回归」
> → 检索到场景 `订单下单主链路 v3`，估算需 4 台 Agent（当前空闲 5 台），生成预估单，用户确认后 T0 对齐启动，结束后自动与 v2.3.0 基线对比，p95 上升 12% 标红。

### 8.4 能力三：智能监控

见 §6.2 三层结构。补充两点：

- **拐点自动标注**：变点检测命中后，自动在报告里生成一条「容量拐点：Y RPS @ X VU」的结论，并给出该点前后 30s 的指标对照表。这是从「给一堆图」升级到「给一个数」的关键。
- **异常自愈动作**：`dropped_iterations` 高时，如果池里有空闲 Agent，自动扩容分片（k6 运行中无法加 VU 上限以外的容量，所以实现上是「拉起新分片接管后续阶段」——对 `ramping-arrival-rate` 可行，对 `constant-vus` 不可行，需在执行前就定好）。这条能力标为 P3，价值高但实现复杂。

### 8.5 能力四：智能分析

报告结构固定为「结论先行」：

```
1. 一句话结论      通过 / 未通过 / 结论存疑（附原因）
2. 关键指标         达标项、未达标项、容量拐点
3. 曲线              RT 分位 / RPS / 错误率 / 压测机资源（四联图）
4. 异常与错误        TopN 错误聚类 + 首次出现时间 + 涉及接口
5. 瓶颈归因         客户端侧 / 服务端侧 / 依赖侧 / 网络侧（附判定依据）
6. 与基线对比       p95 Δ、错误率 Δ、吞吐 Δ，标出统计显著的变化
7. 优化建议         3 条以内，按 ROI 排序
```

**归因决策树（工程化，不靠 LLM 自由发挥）**：

```
压测机 CPU > 85% ?
├─ 是 → 客户端瓶颈：结论降级，建议扩容重跑
└─ 否 → dropped_iterations > 0 ?
        ├─ 是 → 施压能力不足，同上
        └─ 否 → RT 随负载单调上升且 RPS 见顶 ?
                ├─ 是 → 服务端容量饱和，报出拐点（最核心结论）
                └─ 否 → error_rate 突增且集中在特定接口 ?
                        ├─ 是 → 定位到接口/依赖，看是否 5xx 或超时
                        └─ 否 → 平稳通过，给容量余量建议
```

LLM 只负责把这个决策树的输出翻译成人话、补充业务语义（比如「create-order 的 p99 突增与库存服务超时时间吻合」），**判定逻辑本身在代码里**。理由：归因结论会进技术决策，必须是可复现、可审计的。

**结论必须可核对**。光靠 prompt 里写「不要编造」没用，要用结构约束兜住——每条结论绑定证据断言：

```json
{
  "text": "create-order 的 p99 在 800 RPS 后劣化 4.8 倍，同期服务端连接池等待队列从 3 升至 118",
  "evidence": [
    { "source": "client", "metric": "http_req_duration", "selector": "name:create-order",
      "stat": "p99", "from": "180ms", "to": "864ms", "at": "T+4m12s" },
    { "source": "server", "metric": "db_pool_wait_queue", "service": "order-svc",
      "from": 3, "to": 118, "at": "T+4m20s" }
  ]
}
```

前端把 `evidence` 渲染成可点击的跳转，点一下定位到该时刻的曲线和该条服务端指标。**没有 evidence 的结论直接丢弃**，比任何提示词技巧都有效。同一条报告里，模型给出的定性判断（「疑似锁竞争」）要标成「推测」并与「事实」区分渲染。

**基线管理**：每个场景维护「基线 = 最近一次达标执行的指标快照」。新执行自动与基线对比，变化超过阈值（p95 ±10%、错误率 ±0.5pp）即标记回归。这块不依赖 LLM 也能跑，LLM 负责解释「为什么可能变慢了」。

---

## 9. 数据模型

核心表（PostgreSQL）：

```
project          项目：id, name, owner, quota_vu, quota_monthly_cost
environment      目标环境：id, project_id, name, base_url, allow_list(域名白名单), is_prod
scenario         场景：id, project_id, name, spec_json, spec_version, tags
script_version   脚本版本：id, scenario_id, version, code_hash, code_text, compiled_by(ai|ui), created_at
test_run         执行：id, scenario_id, spec_snapshot_json, status, started_at, ended_at,
                 total_vus, total_rps, agent_count, conclusion(pass|fail|doubtful), baseline_run_id
test_run_shard   分片：id, run_id, agent_id, segment, vus, status, exit_code, summary_json_url
agent            Agent：id, host, labels_json, cpu_cores, net_mbps, max_vu_est, version, last_heartbeat
agent_metric     压测机时序列（也可直接进时序库，PG 里只留分钟级降采样）
insight          洞察：id, run_id, type(cp_break|error_spike|client_bottleneck), t_offset, detail_json, severity
ai_session       AI 会话：id, user_id, run_id, ability(gen|orchestrate|monitor|analyze), turns_json, tokens, cost
ai_generation    生成记录：id, session_id, input_digest, output_json, valid_passed, dryrun_passed, adopted
policy           策略：id, project_id, max_vus, max_rps, max_duration_sec, max_concurrent, require_approval
```

时序库指标命名约定（沿用 k6 原生名字，避免自造一套）：

```
k6_http_reqs_total{run_id, agent_id, name, status}
k6_http_req_duration_bucket{run_id, agent_id, name, le}
k6_http_req_failed_total{run_id, agent_id, name}
k6_vus{run_id, agent_id}
k6_dropped_iterations_total{run_id, agent_id}
host_cpu_usage{agent_id}
host_net_tx_bytes{agent_id}
host_tcp_tw_count{agent_id}
```

**基数控制**（重要）：`name` tag 必须归一化——URL 里的 ID 段要替换成 `{id}`，否则一个 `GET /user/12345` 就能造出几万个时间线，时序库直接被打爆。编译器和 Agent 两侧都要做归一化，并且设一条硬规则：单次执行的时间线数量 > 50 万时拒绝启动并提示。

补充三张表（补齐评审缺口后新增）：

```
observability_target  观测源：id, project_id, env_id, kind(prom|apm|otel), endpoint,
                      auth_ref, label_map_json, correlate_mode(label|timewindow)
slo                   场景级 SLO：id, scenario_id, metric, selector, stat, threshold
error_sample          错误样本索引：id, run_id, error_type, count, sample_url, first_seen_at
gate                  门禁记录：id, pipeline_id, commit, scenario_id, exit_code, verdict, waived_reason
reservation           压测窗口预约：id, env_id, project_id, start_at, end_at, planned_vus
```

**保留策略**（初版只说了「分级降采样」，这里给数值）：

| 数据 | 保留期 | 说明 |
|---|---|---|
| 秒级原始指标 | 15 天 | 按 `run_id` 维度，到期删除 |
| 降采样（1min） | 180 天 | 用于基线对比与长期趋势 |
| soak 测试指标 | 10s 降采样，60 天 | 长时序体积大，单独策略 |
| 摘要 JSON / 报告 | 永久 | 体积小，是长期资产 |
| 错误样本 | 30 天 | 体积最大的一项 |
| 日志 | 7 天 | |
| 审计 | 180 天 | 合规要求 |

容量估算：一次执行 10 台 × 60 条时间线 × 600 个点 = 36 万点，VM 压缩后约 1~2MB。每月 100 次也就 200MB，秒级保留 15 天毫无压力。真正吃空间的是错误样本和 soak，所以这两项单独设限。

---

## 10. 接口设计

```
POST   /api/v1/scenarios                    创建场景（body: TestSpec）
GET    /api/v1/scenarios/:id/versions       版本列表
POST   /api/v1/scenarios/:id/compile        编译预览（返回 k6 脚本）
POST   /api/v1/scenarios/:id/validate       静态校验 + 干跑

POST   /api/v1/runs                         发起执行（body: scenario_id, load_override, agents?, dry_run?）
GET    /api/v1/runs/:id                     执行详情
POST   /api/v1/runs/:id/stop                停止（body: mode: graceful|force）
GET    /api/v1/runs/:id/report              报告（JSON / Markdown / PDF）
GET    /api/v1/runs/:id/compare?baseline=xx 基线对比

GET    /api/v1/agents                       压测机池与水位
POST   /api/v1/agents/:id/drain             摘除节点

POST   /api/v1/ai/sessions                  开一个 AI 会话
POST   /api/v1/ai/sessions/:id/messages     SSE 流式对话
WS     /api/v1/runs/:id/stream              实时指标与事件推送

// Agent ↔ 控制面
POST   /agent/v1/register                   注册（上报硬件与容量）
POST   /agent/v1/heartbeat                  心跳（5s，含资源水位）
GET    /agent/v1/tasks/:run_id              拉取任务包（脚本、ENV、分片）
POST   /agent/v1/tasks/:run_id/ready        就绪上报（barrier）
POST   /agent/v1/tasks/:run_id/status       状态与事件上报（gRPC 流亦可）
```

补齐后新增的接口：

```
POST   /api/v1/observability-targets        绑定被测系统的观测源（Prometheus / APM）
GET    /api/v1/observability-targets/:id/probe  探活并返回可用指标清单
GET    /api/v1/runs/:id/attribution         归因结果（含服务端指标快照与证据链）
GET    /api/v1/runs/:id/errors              错误样本聚合，可下钻原文

POST   /api/v1/gate/run                     CI 门禁用，同步返回结论（最长 10min）
GET    /api/v1/gate/:id                     异步查询
POST   /api/v1/runs/:id/waive               门禁豁免（必须带 reason）

POST   /api/v1/mock/from-openapi            由 OpenAPI 生成 mock 服务（供 AI 干跑）
POST   /api/v1/reservations                 压测窗口预约（环境 + 时间窗 + 预估资源）
GET    /api/v1/reservations?env=xx          查看环境占用日历
```

---

## 11. 前端页面

1. **概览**：最近执行、达标率趋势、Agent 池水位、门禁拦截记录、待审批的预估单
2. **场景编辑器**（核心页面）：左侧 TestSpec 表单（负载模型用可视化曲线拖拽配置），右侧代码预览，底部 AI 对话栏「帮我把每个阶段的递增改成阶梯式」。补齐后增加两个折叠面板：**签名与造数**（signer 配置 = 填几个表单，不写代码）、**观测与断言**（绑定 MetricsProvider、配置业务断言）
3. **执行详情**：四象限实时看板 + 事件时间轴 + 分片状态表 + 一键停止；补一块「服务端联动」抽屉，展示被测系统的四联图
4. **报告中心**：卡片列表，按结论筛选（通过/未通过/存疑），支持与任意历史执行对比；每条结论右侧有证据角标，点开定位曲线
5. **错误样本**：按「错误类型 × 接口」聚合的分布图，点开看请求/响应原文
6. **压测机池**：Agent 列表、资源水位条、当前承载执行、容量回写值、已装 k6 版本
7. **预约日历**：按环境展示时间窗占用，提交前先看能不能插进去
8. **AI 助手**：全局侧边栏，上下文可绑定某个执行

---

## 12. 工程骨架与本地跑通

```
k6p/
├── cmd/            server, agent, cli
├── internal/
│   ├── spec/       TestSpec 模型 + JSON Schema + signer/setup 校验
│   ├── compiler/   TestSpec → k6 脚本（模板）
│   ├── orchestrator/ 分片、barrier、状态机
│   ├── provisioner/ 静态池 / 云弹性 / K8s 三种后端
│   ├── scheduler/  装箱、配额、互斥、窗口预约
│   ├── agent/      任务执行、runner 管理、WAL、样本采集、资源采集
│   ├── aggregate/  指标合并、全局 threshold、报告
│   ├── observability/ MetricsProvider（prom/apm/otel）、关联、归因
│   ├── gate/       CI 门禁判定与退出码语义
│   ├── security/   出站策略（nftables）、DNS 锁定、密钥、审计
│   ├── ai/         gateway, generator, analyst, tools, prompt 版本
│   └── storage/    pg, vm, s3, redis
├── web/            React 控制台
├── deploy/
│   ├── docker-compose.yml
│   └── helm/
└── docs/
```

本地一键起（控制面 + 依赖，Agent 需要单独装到压测机）：

```yaml
services:
  api:
    build: .
    ports: ["8080:8080"]
    environment:
      PG_DSN: postgres://k6p:k6p@pg:5432/k6p?sslmode=disable
      VM_URL: http://vm:8428
      REDIS_URL: redis://redis:6379
      S3_ENDPOINT: http://minio:9000
    depends_on: [pg, vm, redis, minio]

  pg:    { image: postgres:16, environment: { POSTGRES_USER: k6p, POSTGRES_PASSWORD: k6p, POSTGRES_DB: k6p } }
  vm:    { image: victoriametrics/victoria-metrics:v1.102.0, command: ["-retentionPeriod=3"] }
  redis: { image: redis:7-alpine }
  minio: { image: minio/minio, command: server /data --console-address ":9001" }

  grafana:            # 可选，给习惯 Grafana 的同学留后门
    image: grafana/grafana:11.1.0
    environment: { GF_AUTH_ANONYMOUS_ENABLED: "true" }
```

Agent 侧只需要一个低依赖的 Go 二进制 + 已装好的 k6：

```bash
k6p-agent --server=https://k6p.internal --token=xxx --labels=region=sz,net=10g --max-vu=3000
```

---

## 13. 与研发流程集成：CI 性能门禁

这是平台价值真正兑现的地方——把性能从「专家偶尔做的活动」变成「每次发版自动执行的门禁」。初版只用一句话带过，这里单独设计。

**`--gate` 模式**：目标负载的 10~20%、3~5 分钟，跑完只回一个退出码和一行结论。

```bash
k6p run --scenario order-flow --gate --baseline auto --timeout 10m
# 0  通过
# 1  性能未达标（阻断发布）
# 2  压测本身没跑起来（不阻断，但要告警）
```

**退出码必须区分「不达标」和「没跑起来」**。把基础设施故障报成性能回归，一次误报就会让所有人绕过门禁——这是门禁类工具最常见的死因。

**三级判定**：

1. **绝对阈值**：p95 < 300ms、错误率 < 0.5%，来自场景里手工填写的 SLO
2. **相对基线**：p95 相比基线恶化 > 10% 判失败（比绝对值更早发现问题）
3. **趋势**：连续 3 次轻微恶化 → 警告不阻断，推给负责人判断

**SLO 由场景手工填写**，平台不接外部 SLO 平台、不自动从历史数据推断阈值。服务改版后由场景负责人自己改，这个重复工作量是本期接受的成本，量大之后再考虑批量导入。

**豁免机制**：允许 `--waive --reason "..."` 跳过，记录到 `gate` 表，月末统计豁免率。豁免率超过 30% 说明阈值定错了，不是团队不听话。

**流水线形态**：

- GitLab CI / Jenkins：`k6p` CLI 镜像进 stage，报告链接作为 artifact
- 只跑在 PR 合并前或发版前，不要每次 commit 都跑——成本高且环境噪声大
- 结果回写 MR 评论区，附「本次 vs 基线」对比卡片

**部署事件关联**：把发布单号、镜像 tag 作为 annotation 写进时序库，报告里能直接回答「这次变慢是从哪个版本开始的」。这一条把压测和发布流程真正缝在一起。

---

## 14. 可靠性与降级

平台自己的 SLO：控制面可用性 99.5%；执行期间指标丢失率 < 0.1%。压测本身是「一次性的、不可重来的」，跑两小时结果丢了是最伤信任的事故。

**Agent 自持**。控制面挂了压测不能停：Agent 拿到任务后进入自治状态，本地保存执行计划（含结束时间），失联时按计划跑完、指标本地缓冲；控制面恢复后按 `run_id` 对账补传。

**指标 WAL**。remote-write 失败时落本地盘（ring buffer，默认 20GB/台，超限丢最旧并计数告警），恢复后按时间戳补传。兜底再加一条：每个 Runner 本地落 `.json.gz` 原始摘要，结束后补导——两次机会总比一次可靠。

**控制面重启恢复**。所有执行状态落 PostgreSQL。启动时扫描非终态记录：未到计划结束时间 → 尝试接管（Agent 还在跑就继续收指标）；已超时 → 标记 `ORPHANED`，用已有数据生成「部分报告」并标注覆盖度。

**降级链**：

| 依赖故障 | 降级行为 |
|---|---|
| 时序库不可用 | 看板降级为 5s 轮询 Agent 心跳里的汇总值，压测不中断 |
| AI 网关不可用 | 生成/分析入口置灰，压测主链路不受影响（AI 是旁路，不能是依赖） |
| 对象存储不可用 | 脚本包改为 Agent 直传（控制面中转），报告暂存本地 |
| Redis 不可用 | 队列降级为 PG 轮询，调度变慢但可用 |

**自保护**：控制面限流（单用户 QPS）、并发执行上限、报告生成队列有界。防止「有人批量提交 50 个执行」把平台自己打死——压测平台被压测请求打死是很讽刺的死法。

---

## 15. 演进路线

| 阶段 | 范围 | 产出 | 预估 |
|---|---|---|---|
| **P0 能跑** | 单机多实例（本机起 2~4 个 k6 进程）、场景 CRUD、TestSpec 编译（含 signer / setup / teardown）、执行状态机、错误样本留存、基础报告 | 替代手工命令行 | 3~4 周 |
| **P1 能扩** | Agent 池 + 静态 Provisioner、跨机分片与 T0 对齐、实时看板、压测机监控、全局 threshold 复算、出站管控、指标 WAL、**CI 门禁** | 真正可做大规模压测，且能被流程使用 | 5~6 周 |
| **P1.5 决策点** | 上线满 4 周后看三个数：周活跃发起人数、自助发起占比、门禁拦截次数。任一不达标就停在这里，不再投入 | 决定要不要继续 | — |
| **P2 能看** | 被测系统观测接入（先 Prometheus 协议）、端到端归因、变点检测与拐点标注、基线管理与回归对比 | 从「给数据」到「给结论」 | 4~5 周 |
| **P3 能写** | AI 脚本生成（Spec 模式）+ 校验闸门 + mock 干跑 + 自愈、对话式发起、容量预估 | 非性能同学也能发起压测 | 3~4 周 |
| **P4 能判** | AI 分析报告（强制证据断言）、soak 判据、自动熔断策略 | 从「给结论」到「给到可核对的结论」 | 3~4 周 |

两处和初版不同的排序，理由说清楚：

- **门禁提到 P1**。它是平台唯一能把价值落进流程的抓手。没有门禁，平台就是个「偶尔有人打开看看」的看板；有了门禁，每次发版都会用它。
- **AI 整体后移到 P3/P4**。数据口径和服务端观测没做实的阶段上 AI，产出的是「看起来很专业的错误结论」，比没有结论更伤信任。

建议在 P1.5 设一个硬性决策点，而不是默认往下走。大部分内部平台死在「一直做但不看使用率」。

**本期明确不做**（避免范围蔓延）：压生产环境的能力、云 APM / OTel 原生对接、自动推断 SLO、对话式 AI 编排。

---

## 16. 踩坑清单

1. **p95 取平均** —— 最常见的错误，必须用直方图合并或 native histogram。
2. **错误率取平均** —— 用计数合并（`sum(failed)/sum(total)`）。
3. **threshold 分片各算一遍** —— 以平台全局复算为准。
4. **启动不同步** —— T0 barrier + `--paused`，别指望「差不多同时」。
5. **压测机自己才是瓶颈** —— `dropped_iterations`、Agent CPU、网卡三项必须进看板，跑满时结论要降级。
6. **端口耗尽 / TIME_WAIT 堆积** —— Agent 镜像内置内核参数调优，监控 TIME_WAIT。
7. **label 基数爆炸** —— URL 归一化 + 时间线上限硬约束。
8. **同一环境并发压测互相污染** —— 环境级互斥锁，排队而不是并行。
9. **参数化数据被重复消费** —— `SharedArray` + 按 VU 索引切片，跨实例用 `execution-segment` 保不重叠。
10. **AI 生成脚本硬编码生产域名** —— 白名单 + 硬编码检测双闸门。
11. **`open()` 只能在 init 阶段调用** —— 数据文件必须在模块顶层读，脚本模板里要复现这个约束。
12. **强制停止丢摘要** —— 优先 `graceful` 停，`force` 停要在报告里标注「数据不完整」。
13. **报告只给图不给结论** —— 结论先行，一屏内看到「过没过、拐点在哪、该改什么」。
14. **T0 写死成固定值** —— 弹性模式下建机没回来就开跑，前 2 分钟数据全是废的；T0 必须按实际供应耗时动态算。
15. **弹性实例忘回收** —— 失败路径（异常退出、编排器重启）最容易漏，`max_lifetime` 强制回收是兜底不是可选项。
16. **K8s 模式下 Pod 共享节点带宽** —— 压测 Pod 互相抢网卡，曲线会莫名抖动；尽量独占节点或加 `net=dedicated` 标签约束。
17. **只校验 HTTP 200** —— 返回 200 但 body 里 `code: 50001` 是压测里最常见的假通过，必须做业务层断言（§4.4）。
18. **造数据不带执行标记** —— 清理时按 ID 范围删，一不小心删掉别人的测试数据；统一用 `run_id` 标签（§4.3）。
19. **门禁把「没跑起来」判成「不达标」** —— 一次误报就会让所有人学会加 `--skip`，门禁形同虚设；退出码必须区分（§13）。
20. **把 AI 做成强依赖** —— LLM 网关超时导致压测发不出去，是设计事故；AI 必须是旁路（§14）。
21. **白名单只做在应用层** —— 脚本是任意代码，绕过去只要一行；出站管控必须下沉到 nftables（§7）。
22. **以为 k6 的 unpause 是 `{"paused":false}`** —— 它返回 200 但状态不变，进程永远不退出，编排器只能干等到超时。k6 的 REST 是 JSON:API 风格，正确写法是 `{"data":{"type":"status","id":"default","attributes":{"paused":false}}}`。
23. **依赖 `--summary-export` 收摘要** —— 该参数在新版本已被移除/弃用，改用脚本内的 `handleSummary` 写 `__ENV.SUMMARY_OUT`，脚本自持更稳。
24. **把 `http_req_failed` 的 `fails` 当失败数** —— k6 的 Rate 指标里 `passes` 才是「条件为真」的次数，对 `http_req_failed` 来说条件为真就是失败。按 `fails` 算会把 0% 错误率读成 100%，在真实 k6 上一次全绿的执行会被判成 red。
25. **分片端口写死 `6565+i`** —— 上一次执行的残留 k6 进程占着端口就会 bind 失败；必须从基端口起探测空闲端口。

---

## 17. 设计评审与补齐情况

自评审结论：主干（分层、TestSpec、分片与对齐、聚合口径）成立。共列出 13 项缺口，**本版已全部补齐**，下表保留作为追溯，最后一列是落点章节。

| # | 缺口 | 影响 | 落点 |
|---|---|---|---|
| 1 | **被测系统侧观测未接入** | 归因只能到「服务端饱和」，说不出是 DB、线程池、GC 还是下游 | §6.4 |
| 2 | **造数与请求合法性被低估** | 真实压测 80% 工作量在「造出合法请求」 | §4.2 / §4.3 |
| 3 | **错误样本不留存** | 只知道错率，不知道错因，排查抓瞎 | §6.5 |
| 4 | **Agent 出站只有应用层白名单** | 多租户下等于给每个用户一个 DDoS 工具 | §7 |
| 5 | **指标无本地缓冲** | 时序库抖动时数据永久丢失，无法补 | §14 |
| 6 | **CI 性能门禁只有一句话** | 平台最能产生价值的地方，却最薄 | §13 |
| 7 | **长稳测试被 60 分钟上限挡住** | soak 要 4~24 小时，看内存泄漏与连接池衰减 | §5.8 |
| 8 | **k6 扩展与多版本缺失** | 需要 xk6 扩展或固定版本时无法共存 | §5.7 |
| 9 | **测试数据污染** | 压测往测试环境塞脏数据，影响其他团队 | §4.3 / §7 |
| 10 | **AI 报告缺幻觉约束** | 归因在代码里，但文字部分仍可能编造因果 | §8.5 |
| 11 | **AI 干跑没有 mock 目标** | 干跑打哪去？直接打目标环境会污染数据 | §8.2 |
| 12 | **平台自身高可用未设计** | 控制面重启后 RUNNING 的执行怎么恢复 | §14 |
| 13 | 报告分享与脱敏、LTTB 降采样、保留期数值、窗口预约 | 体验与成本问题 | §9 / §10 / §11 |

补齐过程中额外发现三项，已一并处理：

- **断言只有协议层**（§4.4）：200 不等于业务成功，这是压测假通过的头号来源
- **AI 是旁路不能是依赖**（§14）：LLM 网关故障不能阻断压测
- **门禁误报会摧毁信任**（§13）：退出码必须区分「不达标」与「没跑起来」

## 18. 自研 vs 采购

判断依据不是「能不能做」，而是「做出来会不会有人用」。

| 方案 | 成本 | 上手 | 内网压测 | 多实例 | 协作与报告 | 适合 |
|---|---|---|---|---|---|---|
| Grafana Cloud k6 | 按 VU-hour 计费 | 5 分钟 | 不支持（SaaS） | 支持 | 支持 | 无内网要求、预算充足 |
| 阿里云 PTS / 腾讯压测大师 | 按量付费 | 1 小时 | 需 VPC 打通 | 支持 | 支持 | 已有云上资源、短期项目 |
| k6 OSS + Grafana | 免费 + 2 周自搭 | 半天 | 支持 | 手工 | 无 | 个人 / 小团队 |
| k6-operator | 免费 | 1 天 | 支持（需 K8s） | 支持 | 无 UI | 已有 K8s 的团队 |
| **自研（本方案）** | MVP 约 3.5 人月，全量 10~12 人月，年维护 0.5 人 | 建成后最低 | 支持 | 支持 | 支持 | 压测是常态化流程、有内网要求 |

**不建议自研的判据**（命中任意两条就该放弃）：

- 研发团队 < 10 人，或压测频率 < 每月 5 次
- 没有内网压测诉求，公网压测够用
- 没有愿意长期维护的人（平台会腐烂，比不做更糟）
- 组织里没有「性能即门禁」的执行力——做出来也没人会因为压测不达标而挡住发布

**如果决定自研，顺序建议调整为**：P0（单机多实例 + UI + 报告）→ P1（Agent 池 + 实时监控 + 门禁）→ 然后停下来看使用率 → 再决定要不要投 AI。AI 在数据不准的阶段会放大错误，投入产出为负。

## 19. 已确认的决策

以下三条由项目负责人确认，本期设计按此收敛：

| 问题 | 决策 | 影响 |
|---|---|---|
| 被测系统用什么观测体系 | **只接 Prometheus 协议** | 兼容 Prometheus / VictoriaMetrics / Thanos / Mimir；云 APM 与 OTel 链路留接口不做实现（§6.4） |
| 是否允许压生产 | **暂不允许** | `allow_prod_test=false`，生产环境直接拒绝创建执行；双人审批与 5% 限流只留设计（§7） |
| SLO 从哪来 | **场景里手工填写** | 不接外部 SLO 平台、不自动推断阈值；门禁与报告都用这组手填值（§9、§13） |

已定但需要留意的默认选择：

- **控制面语言 Go**：Agent 侧必然用 Go（要和 k6 进程、gopsutil 打交道），控制面同栈复用成本最低
- **时序库 VictoriaMetrics**：兼容 Prometheus 协议，写入性能与压缩比优于 InfluxDB；已有 Prometheus 生态可直接接
- **AI 不绑定厂商**：网关层可切；涉及内网地址等敏感信息时走私有化部署模型
- **保留 Grafana 只读接入**：自研看板覆盖 90% 场景，同时给需要自定义面板的同学留个口子

两个已知代价，记在这里免得上线后踩：

1. **Prometheus 依赖业务埋点**：被测服务没有暴露对应指标时，服务端瓶颈看板是空的。平台只负责取数，不负责帮业务埋点
2. **不压生产 → 环境规格差异**：压测目标是测试环境，资源规格可能与生产不同，拐点只能做参考，需要人工换算

---

## 20. 实现落地记录（与设计稿的差异）

设计稿写在代码之前，实做时下面这些地方做了调整，记在这里免得后来人对不上。

### 20.1 真实 k6 验证结果

k6 v0.54.0（commit baba871c8a），单机双分片，目标是一个固定返回 `200` 的静态接口：

| 项 | 结果 |
|---|---|
| 状态 | `completed`，两片均 `passed`，exit 0 |
| 请求数 / 吞吐 | 2875 / 478.3 req/s |
| p95 | 19.6 ms |
| 错误率 | 0.00% |
| 分片 | 2 / 2 有数据 |
| 结论 | `pass`（两条阈值均通过） |

同一场景更早一次压的是 k6p-server 自己的 `/healthz`，因为错误率口径算错（踩坑 24）被判成 `fail`。那条红不是链路问题而是判据问题——正好说明这套系统里**比管道更容易错的是口径**。

### 20.2 准入策略落在哪

设计稿只写了「`allow_prod_test=false`」，实现拆成两层，任何一层单独失守都不会放行：

1. **spec 声明**：`allowProdTest: true`，写在场景里，进版本库、可 review；
2. **平台清单 + 审批**：`K6P_PROD_HOSTS` 命中后还要 `approvedBy` + `ticket`。

拒绝也写审计（`run.denied`），因为「谁试图压生产」本身就是需要留痕的信号。CLI 复用同一函数，不提供绕过开关。

### 20.3 基线对比的口径

跨执行对比只比稳定的量：p95 / p99 / 吞吐 / 错误率。p50 与 avg 在真机上抖动大，不做回归信号。判据写死成常量（延迟涨 20%、吞吐跌 10%、错误率涨 1pp），改判据要改代码——免得每次评审重新吵「这次算不算回退」。

### 20.4 服务端观测：只做 instant query

观测的取舍很简单：**平台不重算指标**。`observe.queries[].expr` 原样发给 Prometheus 的
`/api/v1/query`，窗口（`rate(x[1m])`）由使用者写在 PromQL 里。理由是平台一旦自己攒点再算窗口，
就必然和 Grafana 上的口径对不上，最后没人信这份报告。

采样点落在本地 SQLite（`run_sample`，主键 `(run_id, series, ts_ms)`，`ON CONFLICT DO UPDATE`
保证采集重试幂等），随 run 保留。不引入时序库：一次执行最多几十分钟、几十条序列，
SQLite 完全够，还省掉一个要运维的组件。

客户端那一半后来改成了**常开**（见 §21.3）：一次 30 分钟的执行也才 900 个点 × 4 条序列，
SQLite 毫无压力，但换来的是「没有 Prometheus 也有客户端基线」和长稳判据的数据来源。

对齐用最近邻而不是按序号：客户端 2s 一个点、服务端 5s 一个点，数量不等；时间差超过一个采样间隔
就不配对，否则短执行的尾巴会被拉成虚假的相关性。相关系数要求至少 5 对样本、两条序列方差都非 0，
`|r| ≥ 0.8` 记强、`≥ 0.5` 记中。最高 |r| 都不到 0.5 时，报告直接写「瓶颈可能不在被测服务内部」——
这句话本身就是一个有用的结论。

实测（`6 VU × 30s`，被测服务故意随请求数线性变慢，Prometheus 用桩返回线性上升的 CPU）：

| 项 | 结果 |
|---|---|
| 客户端 p95 | 25.2 → 30.8 ms 单调上升 |
| 服务端 cpu | 0.207 → 0.522 单调上升 |
| 相关性 | `r = 0.983`，强同向，12 对样本 |
| 常数序列（mem） | 方差为 0，未进入相关表 |
| 报告 / 导出 | 控制台多曲线图与 Markdown 观测段均正常 |

### 20.5 出站管控：只做到了应用层

设计稿 §7 的三层出站管控里，只有「禁用高危目标」做成了代码（`internal/policy/target.go`）：
云元数据地址逐条列名（`169.254.169.254`、`100.100.100.200`、`fd00:ec2::254`、两条 DNS 别名）、
整段链路本地网段、非 `local` 环境的回环地址，在**建场景**（400）与**发起执行**（403 + `run.denied`）
两道口子都拦。域名会先解析再判，解析失败不阻断——离线环境不该因此建不了场景。

nftables 动态白名单与 DNS 锁定仍未实现，原因没变：要 root、要按任务下发规则、要保证任务结束
立刻清空，属于压测机的镜像与部署单元，不是应用层能补的。所以现在的定位要写清楚：
**应用层守卫挡手滑，挡不住恶意脚本**。脚本是任意代码，一句 `http.get("http://10.0.0.5/admin")`
就能绕过平台的所有检查——真要上线，压测机必须有出站白名单，这一层缺了等于没有硬边界。

还有一个具体到实现的上限：**检查时只解析一次 DNS**。`GuardURL` 在拦的那一刻解析域名、
判断解析结果是不是回环/链路本地/云元数据，而 k6 执行时是自己重新解析的。域名所有权在
这两次解析之间变化（DNS rebinding），检查看到的公网 IP 和执行打到的内网地址就可以不是
同一个。这不是「漏了一个函数」，而是应用层校验时间点的固有上限：要真挡住，得把解析结果
钉进 nftables 或 hosts，也就是上面没做的那一层。

出站之外的其它边界：多租户配额、`secretRef` 密钥库、180 天审计留存都还没做，理由同前——
它们依赖外部系统（配额中心、Vault、日志平台），不是单机能验证的。

观测侧还有个已知边界：只有 Prometheus，没有接 OpenTelemetry / 日志。设计稿 §15 里提过日志
归因，实现时判断投入产出不划算——报告里说的「服务端饱和」已经够定位到团队，再往下要看的是
trace，那是另一个产品的活。

## 21. 自动熔断与长稳判据

### 21.1 熔断看窗口，不看累计

第一版想用累计错误率熔断，写完就发现不可用：累计值一旦被抬起来就再也降不下去，
一次 10 秒的抖动会把后面 50 分钟的恢复全程判死。改成**窗口差分**——本窗口失败数 ÷ 本窗口请求数：

```
Δfailed = errRate(now) × requests(now) − errRate(prev) × requests(prev)
Δreq    = requests(now) − requests(prev)
窗口错误率 = Δfailed / Δreq
```

`consecutive`（默认 3）和 `minRequests`（默认 100）是对抗毛刺的两个闸：单点抖动不打断执行，
低流量窗口不参与判定。命中后写 `auto_abort` 洞察、publish 事件、对所有分片 graceful stop。

### 21.2 graceful stop 这条坑值一段

熔断写完后第一次端到端验证：`status=aborted` 是对的，但两个分片都没有 summary，
报告只剩一条「分片未产出摘要」，指标全空。根因不在熔断，而在 `Handle.Stop`：

```go
// 旧实现
if err := h.cmd.Process.Signal(os.Interrupt); err == nil { ... }
_ = h.cmd.Process.Kill()
```

Windows 上向控制台进程发 SIGINT 必然失败，于是 `Stop(true)` 等价于硬杀——k6 来不及跑
`handleSummary`，summary 文件根本不会生成。这个坑之前一直没暴露，因为真实 k6 的双分片验证
是**跑满 duration 自然结束**的，没有走过 stop 路径。任何中途取消（人工停止、超时、熔断）都会中招。

正解是走 k6 自己的控制接口：

```
PATCH /v1/status
{"data":{"type":"status","id":"default","attributes":{"stopped":true}}}
```

这是跨平台的「跑完手上迭代再退出」，k6 会正常收尾、写 summary、返回 threshold 退出码。
实现里等 30 秒仍未退出才 `Kill()`，保留兜底但不常用。

顺带修了一处语义错误：`len(summaries)==0` 时原先无条件 `finishWithError`，
把「主动熔断」报成 `failed`。现在 `abortReason` 非空就先落 `aborted`，
备注里说清「分片未产出摘要，指标不完整」——终态判断先看是谁让它停的，再看数据完整性。

实测（4 VU × 60s，被测服务前 12 秒正常、之后全 500，`errorRate=0.3 / consecutive=2`）：

| 项 | 结果 |
|---|---|
| 熔断时刻 | 约 13 秒，连续 2 个窗口命中（窗口错误率 50.09%） |
| 状态 | `aborted`，分片 `threshold_failed`、exit 103 |
| 摘要 | 两片均正常产出，4070 请求、401.9 req/s、p95 24ms、错误率 14.57% |
| 报告 | 顶部提示「已自动熔断，指标只覆盖停止前的部分」+ `auto_abort` 洞察 |

### 21.3 采样常开

原本只在配了 `observe` 时才落 `client.*` 采样点。做 soak 判据时这条限制变成了阻碍：
长稳要看的就是客户端自己的 p95 走势，跟有没有接 Prometheus 无关。

成本算过：2 秒一个点、4 条序列，30 分钟执行 = 900 × 4 = 3600 行，SQLite 完全无感。
于是删掉 `observing` 开关，采样常开，顺便让「已结束执行的历史曲线回放」变得可行
（`GET /runs/{id}/timeline`）。

### 21.4 soak 判据：三个量，一个结论

soak 不是「跑得久」，是「跑得久还不变差」。只取 `client.p95` 时间线：

| 量 | 算法 | 门槛 | 回答什么 |
|---|---|---|---|
| 漂移 `driftPct` | 后半段 / 前半段 p95 中位数 | ≥ 20% | 整体有没有变慢 |
| 斜率 `slopeMsPerMin` | 最小二乘回归（ms/min） | ≥ 1.0 | 变慢的速率 |
| 变异系数 `cv` | 标准差 / 均值 | ≥ 0.5 | 抖动是否大到结论不可信 |

用中位数而不是均值：p95 时间线里总有几根尖刺（GC、连接重建），均值会被拉偏。
门槛写死成常量，理由和基线对比一样——免得每次评审重新吵「这次算不算劣化」。

不到 60 个点或短于 5 分钟的窗口直接返回 `nil`，报告里不出现这一段：短测谈稳定性没有意义。
判定顺序是先 degrading 后 noisy——已经在稳定变慢的执行，抖动大也还是劣化。

实测（往 `run_sample` 灌 300 个点、2 秒间隔、p95 从 20ms 线性爬到 45ms）：

```json
{ "points": 300, "windowMin": 10, "firstHalfP95": 26.3, "secondHalfP95": 38.73,
  "driftPct": 0.47, "slopeMsPerMin": 2.51, "cv": 0.22, "verdict": "degrading" }
```

结论文字：「疑似劣化：后半段 p95 中位数 38.7ms，比前半段 26.3ms 高 47%，斜率 +2.51 ms/min」。
控制台报告页是一张徽章 + 5 列数字的卡片，Markdown 导出带「长稳稳定性」表。

### 21.5 拐点：从「变差了」到「哪一刻开始变差」

soak 的漂移与斜率都是整段的统计量，回答不了「什么时候」。拐点用单变点二分补这一格：
枚举切点 k，取「两段均值差 / 标准误」最大的那个（等价于 Welch t 统计量），
再要求 `t ≥ 3.0` 且相对变化 ≥ 15% 才算显著。

这个算法有个明显的坑：**纯线性爬升也会被切出一个「最优点」**。二分法找的是「切在哪里两段
差异最大」，对一条斜线来说中点就是最优，报出来会让人去追一个并不存在的突变时刻。

第一版想用「回归斜率 × 窗口时长 ≈ 段间差 ⇒ 判渐变」过滤，一测就废：阶跃数据做线性回归
也有一条明显的斜率（回归把阶跃摊成斜坡），正负号还跟段间差一致，于是真阶跃被误杀。

正确的做法是比较**两个模型的拟合程度**：

| 模型 | 残差 | 阶跃数据 | 线性数据 |
|---|---|---|---|
| 两段各自取均值 | `SSE_step` | ≈ 噪声 | 大（段内还有趋势） |
| 整段一条直线 | `SSE_line` | 大 | ≈ 噪声 |

判据写死成 `SSE_step < 0.5 × SSE_line`，否则认为变化是渐进的，交给 soak 的斜率去描述。
这样两段判据语义互补、不重叠：渐变只出现在 soak，突变只出现在拐点。

实测（300 点、2 秒间隔、第 120 点从 20ms 跳到 34ms，带 σ=0.8 噪声）：

```json
{ "index": 120, "atSec": 240, "beforeP95": 20.05, "afterP95": 34.02,
  "shiftPct": 0.7, "tStat": 149.31 }
```

同一批数据换成线性爬升，拐点返回 `null`、soak 判 `degrading`（drift +47%）——这正是想要的分工。
控制台把拐点画成压力曲线上的一条橙色竖线并标出变化幅度，报告里另起一张卡片列
「出现时刻 / 拐点前 p95 / 拐点后 p95 / 变化 / t 统计量」。拐点不依赖 5 分钟门槛（30 个点、
约 1 分钟即可判定），短测也能用；soak 仍然只在长测出现。

### 21.6 踩坑 26–29

26. **Windows 上 `Signal(os.Interrupt)` 静默失败**。不报错、不 panic，只是把 graceful stop 变成硬杀。
    凡是「优雅退出」都得按平台验证，不能只看 Linux 文档。
27. **熔断丢 summary 会被误读成「压测崩了」**。终态优先级要写死：先判谁让它停的，再看数据完整性。
28. **`#/run/<id>` 与 `#/runs/<id>`**。前端路由是单数，写错不会报错，只会安静地落到列表页——
    截图验证 UI 时这类「看起来正常但内容不对」的页面最费时间。
29. **「渐变」与「突变」用斜率分不开**。阶跃数据的线性回归斜率与段间差同号且不小，
    拿斜率当判据会把真阶跃误杀。模型比较（SSE_step vs SSE_line）才分得开——
    凡是「判断数据属于哪种形状」，先想清楚是在比参数还是在比拟合。

## 22. 历史趋势：第三个时间尺度

到这一节为止，「看变化」有了三个时间尺度：

| 尺度 | 看什么 | 实现 |
|---|---|---|
| 单次执行内 | 哪一刻开始变差 | 拐点（§21.5） |
| 单次执行整体 | 这次算不算劣化 | soak（§21.4） |
| 多次执行之间 | 一路在变差，还是抖了一次 | 趋势（本节） |

前两个都依赖采样时间线，第三个只需要每次执行的横截面数字（p95 / p99 / 吞吐 / 错误率）。

### 22.1 为什么不能只跟「上一次」比

基线对比（§20.3）只跟同场景上一次 completed 比。这个口径简单，但有个结构性弱点：
只要上一次本身是个毛刺，接下来每次都会跟这个错误的基线比，结论连续失真。

趋势改用「最近 5 次的中位数，且排除最新一次自身」：
中位数抗单点毛刺，排除自身避免自己污染自己的基线。少于 3 次执行直接判 `insufficient`，
给出「还不够看趋势」而不是硬编一个结论。

### 22.2 缓慢爬升需要单独的判据

第一版趋势只有一条线：最新一次相对基线 ≥ +20% 判 `rising`。拿真实数据一测就发现不够：

```
15.5 → 17.5 → 17.5 → 19.1 ms
```

每次都只涨约 9%，永远碰不到 20% 的线，于是四次都判 `stable`。但在使用者眼里，
这条线明显在往上走——报告次次「达标」，人却感觉系统在变慢，这是最伤信任的一类失真。

补第二套判据：**最近 4 次单调同向且首尾累计 ≥ 15%** 也判 `rising` / `falling`，
文案单独写「在缓慢变慢」。两套判据互补：

- 20% 那条抓「单次明显回退」，措辞是「比最近 N 次的中位数高 X%」；
- 连续性那条抓「每次都还行但一路在涨」，措辞是「最近 4 次连续走高，累计 +X%」。

阈值都写死成常量，理由与前面一致：判据要能被 review，不能每次讨论重新定。

### 22.3 只统计 completed

`aborted` / `failed` 的执行 p95 只覆盖停止前的一段（§21.2 之后至少不再丢 summary 了，
但数据仍不完整）。把它们混进趋势图会出现两件事：一是断崖式的假下降，二是把基线的中位数拉偏。
所以 `GET /scenarios/{id}/trend` 直接过滤掉非 `completed`，宁可少几个点，也不要一条需要解释的线。

### 22.4 实测

一个故意随请求数线性变慢的服务，同一场景连跑 4 次，每次 2 VU × 10s：

| 次数 | p95 | RPS | 错误率 |
|---|---|---|---|
| 1 | 15.5 ms | 271.3 | 0.00% |
| 2 | 17.5 ms | 265.5 | 0.00% |
| 3 | 17.5 ms | 259.9 | 0.00% |
| 4 | 19.1 ms | 256.0 | 0.00% |

判 `rising`：「在缓慢变慢：最近 4 次 p95 连续走高，累计 +23%（最新 19.1ms）」。
四次单跑都 `pass`（SLO p95 < 1000ms），趋势是唯一能提前报警的一层——
这正是它的价值：**门禁逐次放行，趋势负责喊停**。

### 22.5 踩坑 30

30. **只跟「上一次」比会继承上一次的噪声**。任何「相对基线」的判定，基线本身必须是稳健统计量
    （中位数、滚动窗口），否则一次毛刺会让接下来所有结论都歪。

## 23. 离线 HTML 报告：让结论离开平台也能读

平台内看报告是最舒服的路径，但真实工作里有一半的读者不会登录平台：业务方要一份能转发的结论、
值班同事要把上周的劣化贴在复盘文档里、评审要把报告当附件留档。这三种场景的共性是
**需要一个能双击打开、不依赖任何服务器的东西**。

### 23.1 为什么不是 Markdown 也不是截图

| 方案 | 问题 |
|---|---|
| Markdown | 贴进 PR 还行，贴进聊天窗口表格就散架，曲线根本没有 |
| 截图 | 不能复制数字，不能放大看某个点，几十张图无法检索 |
| PDF | 需要引入排版引擎（wkhtmltopdf / headless Chrome），部署面变大 |
| 单文件 HTML | 浏览器原生渲染、可打印成 PDF、可搜索、体积几十 KB |

选 HTML 的另一个理由：浏览器本来就能把 HTML 打成 PDF。想给财务或客户发 PDF，不需要平台支持，
用浏览器「打印 → 另存为 PDF」即可，`@media print` 里已经清掉了背景色和多余留白。

### 23.2 三条硬约束

写这个渲染器时定了三条不能破的规矩：

1. **零外部依赖**。不引 CDN、不引图表库、不引字体。CSS 内联在 `<style>`，曲线是手写 SVG。
   邮件附件、内网机器、断网环境都能打开。测试里专门断言输出不含 `<script`。
2. **有数据才出段落**。报告分九段：结论、KPI、压力曲线、拐点、长稳、阈值复算、接口维度、
   基线对比、观测归因。每段独立判断有没有数据——10 秒的短测不会硬凑出「长稳稳定性」这种
   只有一行的空段落。短测谈稳定性是噪音，不如不出现。
3. **判定不重算**。HTML 只做渲染，结论、阈值结果、soak 判定全部来自已经算好的 `Report`。
   报告页和离线报告必须给出同一句话，否则两边不一致时没人知道该信哪个。

### 23.3 曲线为什么是两条带而不是一个坐标系

第一版把 RPS 和 p95 归一化后画在同一个坐标系里，两个量各自按自身最大值拉伸。实测立刻看出问题：
两条线都贴在图的顶部和底部，中间大片空白，p95 从 20ms 跳到 34ms 的阶跃在视觉上几乎看不出来——
因为 RPS 的 200 req/s 和 p95 的 34ms 归一化后都接近 1.0，两条线叠在一起。

改成**上下两条带**：上带 RPS、下带 p95，各自铺满自身量程，共享同一条横轴（起、25%、50%、75%、止
五个时间刻度）。这样横轴对齐保证「同一时刻两件事怎么变」能看出来，纵轴独立保证各自的
相对变化不被对方的量纲压扁。代价是不能直接比两条线的高度差——但本来也不该比，
req/s 和 ms 之间没有可比性。这个取舍写进了图下的说明文字，避免读者误读。

拐点竖线跨越两条带，标 `+70%`（百分比是按 p95 段间变化算的，不涉及 RPS）。

### 23.4 生效路径

三条入口共用同一个渲染函数 `report.HTML(rep, cmp, timeline)`：

```bash
# 控制台报告页右上角「导出 HTML」
curl -sO "localhost:8080/api/v1/runs/<id>/export?format=html"

# CLI：CI 里顺手存档
k6p run -f spec.json -html report.html
```

- `GET /runs/{id}/export?format=html` 带 `Content-Disposition: attachment` 直接下载；
- CLI 的 `-html` 在打印报告之后写文件，退出码不受影响（写失败才返回 2）；
- CI 的 e2e 里跑完压测顺手 `-html /tmp/report.html`，再 `upload-artifact` 传走，
  等于每次 push 都留了一份可下载的真实报告。

### 23.5 顺带消掉的重复

为了让 HTML 和 JSON 两条出口画出同一条曲线，先把合并逻辑抽成 `BuildTimeline(samples)`：
它把 `client.rps` 与 `client.p95` 两个序列按时间戳对齐，输出 `{t, rps, p95}` 列表。
`GET /runs/{id}/timeline`（前端实时回放用）改为直接调用它，JSON 形状不变。

这次抽取本身没有行为变化，但消掉了一个隐患：原来合并逻辑在 handler 里，只服务 JSON 一条出口。
如果 HTML 再写一份，两处的对齐规则（缺一个点怎么办、排序用哪个字段）迟早会分叉。

### 23.6 踩坑 31

31. **复制 SQLite 数据库只复制 `.db` 会丢掉全部数据**。验证离线报告时把 `k6p-trend.db`
    复制了一份去灌合成采样，结果导出报 `run not found`：主库文件只有 4096 字节，
    真正的内容全在 `-wal` 里，而 `-wal` 没跟着复制，打开副本时 WAL 无法重放，
    看起来就是一个空库。SQLite 的 WAL 模式下「数据库」是三个文件（`.db` / `-wal` / `-shm`），
    要搬动必须三个一起，或者先 `PRAGMA wal_checkpoint(TRUNCATE)`。
    这也解释了一个日常现象：备份脚本只 `cp *.db` 的做法在 WAL 模式下是静默失效的。

## 24. 崩溃恢复：先止血，再解释

设计稿 §15 里写过「控制面重启恢复」的完整形态：未到结束时间就尝试接管、超时就标 `ORPHANED`。
落地时把后半句做全了，前半句明确放弃——理由见 §24.2。

### 24.1 问题的真正代价不在数据，在压力

第一版实现只做了一件事：启动时把 `running` 的执行标成孤儿。UI 上不再有假的「运行中」，
看起来问题解决了。但它漏掉了更严重的一半：

**k6 子进程不会随控制面一起退出。**

`kill -9`、OOM、整机重启，父进程消失，k6 还在。它会按原计划继续施压——如果场景是
「4 VU × 30 分钟」，那就是把目标再打 25 分钟，而且是无人知晓、无法停止、不会记录的 25 分钟。
在压生产时这是事故级的：你以为停了，实际没停。

所以恢复的第一步必须是**停进程**，第二步才是改状态。顺序不能反：
先改状态再停进程，中间那段时间平台上显示「已结束」，而压力还在。

### 24.2 为什么不做「接管继续跑」

设计稿给的选项是：Agent 还在跑就继续收指标。听起来是更高级的形态，实际有三个硬问题：

1. **内存状态全丢**。T0 时刻、滑动窗口、熔断连续计数、soak 的边界，全部在编排器内存里。
   重启后这些从零开始，等于用残缺状态去判「要不要熔断」——比中断更危险，因为判错的代价是
   继续打断或该断没断。
2. **分片间时序对不上**。两个分片的 T0 本来差几毫秒，接管时一个还能连、一个已退出，
   恢复出来的曲线会有一段假的错位。
3. **who watches the watcher**。接管逻辑本身要判断「Agent 上的进程还是不是那次执行的」，
   而 Agent 只是按 job 存句柄，进程重启后 job 表也可能丢。

所以这一版的语义明确写成：**这次执行作废**。`orphaned` 不是 `failed`——失败是系统不行，
孤儿是「我们没能把它看完」，措辞和判定都要区分开。

### 24.3 落地的现场信息

分片表新增两列，只在启动时写一次、全程不动：

| 列 | 本地分片 | 远程分片 |
|---|---|---|
| `pid` | k6 进程号 | Agent 上报的 k6 进程号 |
| `control_addr` | `http://127.0.0.1:<动态端口>` | `<agent>/v1/jobs/<jobID>` |

写入点在「拉起成功、unpause 之前」——覆盖的正是「正在压测时被 kill」这个最要紧的窗口。
停止方式按 `agent_id` 是否为空分流：本地 `PATCH /v1/status`（JSON:API 的 `stopped`），
远程 `POST /v1/jobs/<id>/stop`（带 `X-K6P-Agent-Token`）。

两种失败都不阻断流程：进程已自己退出（`self_exited`）和没有控制地址的老数据（「状态未知」）
都只是文案差异，run 照样收尾，否则一条坏记录会卡住整个启动流程。

### 24.4 实测：一次真的 kill -9

场景 4 VU × 120s、2 分片，真实 k6：

```
10:56:36  发起，两分片起在 6565/6566
10:56:44  taskkill /F /IM k6p-server.exe
10:56:46  Get-Process k6 → 两个进程都还在（证实残留）
10:57:37  重启 k6p-server
          level=WARN msg="recovered interrupted run" scenario=崩溃恢复验证
                     was=running shards=2 stopped=2 self_exited=0
10:57:38  Get-Process k6 → 已全部停止
```

记录侧的结果：

```
run.status  = orphaned
run.error   = 平台重启，执行被中断。2 个分片中有 2 个残留进程已停止，0 个已自行退出；
              指标只覆盖崩溃前的部分。分片 0 的 k6 进程已停止；分片 1 的 k6 进程已停止。
shard[0/1]  = orphaned，error「平台重启，分片被中断」
insight     = recovered / warn「执行被中断：控制面重启」
```

报告页会显示 `orphaned` 徽章、结论降级为「存疑：部分分片未产出摘要，数据不完整」，
并在结论下方写明中断原因。这一步很重要：一份只有 8 秒数据的报告如果还写着「达标」，
比没有报告更糟。

### 24.5 顺带修掉的两个真 bug

做这个功能时踩出来的，都不是新写的代码，而是老代码里一直存在、只是没被触发：

**（1）`-work` 用相对路径时 k6 根本起不来。** 默认 `-work runs` 是相对路径，
`cmd.Dir` 设成 `runs/run_x/shard-00`，而脚本参数也是相对路径
`runs/run_x/shard-00/script.js`。k6 以 `cmd.Dir` 为基准解析，于是拼成
`runs/run_x/shard-00/runs/run_x/shard-00/script.js`，报 "moduleSpecifier couldn't be found"。
之前所有验证都用绝对路径的临时目录，所以一直没发现；默认参数才是用户第一次跑会走的路。
修法是在 `Runner.Start` 里 `filepath.Abs` 一次。

**（2）「not all shards became ready」什么都不说明。** 启动失败时编排器返回这句固定文案，
k6 的 stderr（真正的错误）被吞掉。上面那个 bug 之所以花时间，就是因为只看到这句话。
`waitAllReady` 改成把第一个错误原文带回来，现在同样的失败会直接告诉你
`sync failed: k6 exited before becoming ready: ... couldn't be found on local disk at ...`。

两个都写进踩坑：

32. **相对路径 + `cmd.Dir` 会把路径拼两次**。给子进程传参数时，凡是要按 `cmd.Dir`
    解析的路径，必须先转绝对路径，否则同一段路径会被加两遍。这类 bug 在绝对路径的
    测试环境里永远复现不出来。
33. **错误信息吞掉底层报错等于让人猜**。编排器这种中间层最容易犯：把 `err.Error()`
    丢掉、换一句自己的话。排查时那句「自己的话」通常是零信息，而底层 stderr 才是唯一线索。

## 25. 压测机侧自愈：内存里的任务表是假的

### 25.1 一个不对称的缺口

§24 修的是控制面被杀。但同一次故障里，压测机（`k6p-agent`）这一侧其实是另一套代码、
另一份状态，问题也完全不一样。

Agent 的 `jobs` 是一张内存 map。它一重启就空了，于是同时发生两件坏事：

1. **它自己拉起的 k6 还在打流量。** 进程是 Agent 起的，但 k6 与 Agent 之间没有父子退出联动，
   Agent 被 kill -9 之后 k6 会继续跑完自己的 duration。平台上看不见，目标机器上还在挨打。
2. **控制面会一直等下去。** `RemoteHandle.poll` 每 400ms 问一次分片状态，Agent 重启后回 404，
   老代码把它当普通错误 `continue`，直到 6 小时的 poll 上限。一次 2 分钟的压测，用户看到的
   是「一直运行中」，实际上是永远不会结束。

第二点比第一点更伤：流量是可以手动 kill 的，挂死的执行只会让人怀疑平台到底在不在工作。

### 25.2 Agent 侧：注册表 + 启动清理

分片拉起成功后，Agent 把现场写进工作目录的 `jobs.json`：

```json
[{"shardId":"shd_340b8d8b...","runId":"run_7dab8e38...","pid":42296,"port":6565,
  "startedAt":"2026-12-09T11:20:02.6+08:00"}]
```

整份 JSON 原子写：先写 `path.tmp` 再 `rename`。`rename` 在同一文件系统上是原子的，
半截文件不会被读到；即使文件真的坏了，也只是这一轮清理跳过，不阻断 Agent 启动——
一个辅助文件没有资格让压测机起不来。

启动时在对外服务之前 `StopLeftovers`：逐条判活 → 活着就停 → 轮询确认退出 → `Clear`。
期间不接新任务，避免「清理还没做完就被派了新活」。

### 25.3 判活看端口，不看 PID

这一节是这次最值得记的一条。

拿到 `pid` 之后最直觉的做法是 `kill(pid)`。但 Agent 重启可能隔了几小时，这中间 PID 会被系统
复用——你杀掉的很可能是一个完全不相干的进程，而真正的 k6 还在打流量。

所以判活和执行都用**控制端口**：k6 的 `--address` 端口是它自己绑的，只有那个进程活着才连得上，
并且能回 `/v1/status`。

- `alive()`：`GET /v1/status`，能拿到 JSON 就算活着；
- `stop()`：`PATCH /v1/status`，JSON:API 的 `stopped`；
- `waitGone()`：轮询最多 5s，端口不再响应就认为已退出。

端口也不保证 100% 不被复用，但它比 PID 靠谱得多：PID 是内核按递增号发的，复用几乎必然发生；
端口要复用得先有一个同样监听该端口的进程，概率低得多，而且真遇到时我们发的 PATCH 也只是
打在一个陌生 k6 上——它没有这个 job，会返回 404，我们据此判 `gone`，不会误杀。

结果结构 `CleanupResult{Total, Stopped, Gone, Notes}`，`Gone` 是「登记过但已经自己退了」，
不算异常，和 §24 的 `self_exited` 是同一个态度。

### 25.4 控制面侧：404 是终态，5xx 不是

`httpStatusError{Code, Agent, Body}` 让调用方能看见状态码。语义分得很清楚：

| 情况 | 含义 | 处理 |
|---|---|---|
| 404 | Agent 不认识这个 job（重启过 / 从没收到） | 立刻结束，`ExitCode=-1`，写明原因 |
| 5xx | Agent 活着但内部出错 | `continue`，等它恢复 |
| 连不上 | 网络抖动 / Agent 正在重启 | `continue`，重启后自然变 404 |

把 404 和 5xx 混为一谈是这类代码的经典错误：前者是永久性事实，重试一万次也是 404；
后者是临时状态，立刻放弃反而误杀。

### 25.5 实测：先 kill 压测机，再把它拉起来

场景 2 分片、4 VU、120s，控制面 `-agents http://127.0.0.1:19090`：

```
11:20:02  发起，两个 k6 起在 6565/6566，jobs.json 两条
11:20:12  Stop-Process k6p-agent -Force
          Get-Process k6 → 46036,47224（两个都还在，证实缺口）
11:20:20  重启 k6p-agent
          level=WARN msg="recovered 2 leftover shard(s): stopped=2 gone=0"
            - shd_02dbaf62（端口 6565）已停止
            - shd_e8f04360（端口 6566）已停止
1.3s      run.status=failed
```

两个分片都 `exit=-1`，原因写在分片上：

```
agent 127.0.0.1:19090 已不认识分片 shd_ed75873ae29db020（Agent 可能重启过），该分片结果不可得
```

1.3 秒 vs 6 小时，是这个功能唯一有意义的指标。

### 25.6 顺带修掉的三个「说不清」

自愈做完，页面上一片 `failed` 却看不到原因，于是往下追了三层：

**（1）分片失败原因只落 k6 的 stderr。** 但 Agent 重启、连不上这类情况 k6 根本没机会写 stderr，
`truncate(r.Stderr, 500)` 拿到空字符串，报告上就是空白。改成优先 `r.Err.Error()`、退回 stderr。

**（2）执行级只写「no shard produced a summary」。** 这句话等于「我不知道」，用户还得自己点进
分片看。现在会带上第一个失败分片的真实原因，一条错误从上到下说的是同一件事。

**（3）一个请求都没有时，阈值全部「通过」。** `0 < 1000` 恒真，于是压根没跑起来的压测在报告里
显示「阈值全过」，结论却是「存疑」——自相矛盾。现在没有样本的阈值标 `no data`、不算通过：
**没测过和测过没达标是两件事**，报告不能把它们混成一件。

### 25.7 踩坑

34. **用 PID 判活会杀错进程。** PID 会被复用，隔几小时再拿它去 `kill` 是危险的。判活要找一个
    那个进程自己占着、别人不容易同时占住的资源——这里是它绑的控制端口。
35. **HTTP 状态码是有语义的，别当字符串看。** 把 404 当普通错误 `continue`，会让一次已经死掉的
    执行挂满 6 小时。凡是「重试到某个上限」的循环，都要先问一句：这个错误是临时的还是永久的？
36. **聚合层的默认零值会伪造出「通过」。** 没有样本时所有统计量都是 0，而 0 恰好满足大多数
    上界阈值。「没有数据」必须在结论层显式表达，否则零值会顺着算术一路变成绿色。

## 26. 跑前预检：把「能不能跑」和「跑得好不好」分开

### 26.1 为什么要有它

压测失败的代价不平均。真正贵的是「跑到一半才发现」，最便宜的是「根本没开始」。

常见的一类失败与压力无关，全是配置问题：路径写错、服务没起、目标在安全组后面不通、
baseUrl 的变量没配、VU 数超过压测机能力。这些问题在发起后 3 秒内就会暴露，
但用户往往要等几分钟才回来，然后看到一个「failed」和一屏看不懂的错误。

所以把检查提前成一次独立动作，几百毫秒返回，并且**说清楚是哪种问题**。

### 26.2 四项检查，按「越早失败越省事」排序

| # | 检查 | 判据 | 不通过时 |
|---|---|---|---|
| 1 | `spec.valid` / `spec.compile` | `compiler.Validate` + `CompileSpec` | `fail`，后面全部跳过 |
| 2 | `target.guard` | `policy.GuardTarget`（元数据 / 链路本地 / 生产清单） | `fail`，且不再去探测 |
| 3 | `probe <METHOD> <path>` | 每个接口真打一次，3s 超时，最多 12 个 | 连不上 `fail`；4xx/5xx `warn` |
| 4 | `capacity` | `engine.EstimateCapacity` vs 已注册压测机 | 不够 `warn` |

几个刻意的取舍：

**编译不过就不再往下走。** 一个连脚本都生成不出来的场景，去连目标没有任何信息量，
反而会让人觉得「预检在压我的服务」。

**4xx/5xx 只 warn 不 fail。** 被测系统此刻正在故障中，恰恰是最需要压测的时候；
预检的职责是「让你知道」，不是「替你决定」。

**预检只打一次。** 每个接口一次、带独立超时，不做并发压测。这不是压测的迷你版，
它没有资格给目标增加任何有意义的负载。

**地址必须和发起时一致。** 预检复用 `engine.ResolveBaseURL`（覆盖 > `${env.NAME}` > 字面量），
因为「预检连得通的地址」和「真正会去压的地址」必须是同一个——否则预检就是自欺欺人。
变量没配时给 `warn` 并说明是哪个变量，而不是猜一个地址去撞。

**CLI 跳过容量检查。** `k6p preflight` 是在本机直跑，没有 Agent 是常态；每次都提示
「没有注册的压测机」只会训练用户忽略警告。控制台侧（分布式是默认）才检查容量。

### 26.3 输出形态

三档固定语义，前后端与 CI 共用同一套词：

```
pass   查过，没问题
warn   能跑，但有东西值得先看一眼
fail   不能跑，发起也会被拒
```

```bash
k6p preflight -f spec.json            # 人能读
k6p preflight -f spec.json -json      # 脚本能读，CI 里 grep '^.*"verdict":"pass"'
```

退出码只有两种：`0` 能跑（含 warn）、`1` 不能跑。和 `run` 的 `2`（执行异常）区分开，
CI 里可以先 preflight 再 run，前者失败时就别浪费后者的几分钟。

控制台的「跑前预检」直接取编辑器里的 JSON，不要求先保存——写一半就想知道能不能跑是常态。
接口 `POST /api/v1/preflight` 用 `scenarioId` 或 `spec` 二选一，两种情况都记审计。

### 26.4 CI 里的位置

e2e 在起完静态站点之后、真正压测之前插了一步：

```yaml
./bin/k6p preflight -f docs/examples/local-smoke.json -json > /tmp/preflight.json
jq -r .verdict /tmp/preflight.json | grep -qx pass
jq -r '.checks[] | select(.name == "probe GET /") | .level' /tmp/preflight.json | grep -qx pass
```

这条用例的价值不在「又跑了一次 GET /」，而在于：如果哪天预检自己坏了（比如把 200 读成失败），
CI 会立刻红，而不是等某个用户发现按钮没反应。

### 26.5 踩坑

37. **预检用的地址必须和真正执行的地址同源。** 各写一套解析（一个读 `target.baseUrl`、
    一个读覆盖 + 环境变量）是最容易埋的坑：预检全绿，发起仍然连不上。凡是「检查」和「执行」
    共享一个事实的地方，就该共享同一段代码。
38. **检查项不能有自己的副作用预算。** 预检里做并发请求、按 VU 数发一轮，看起来更「真实」，
    但那等于把预检变成了压测：用户点一下按钮，生产上就多了一波流量。
39. **警告要能忽略，否则等于没有警告。** 「没有注册的压测机」在 CLI 场景永远成立，
    如果照发不误，用户很快就会学会无视所有 warn。给不成立的环境关掉它，比写得委婉更有用。


## 27. 空跑（dryrun）

### 27.1 预检盖不住的那一块

预检回答「目标通不通」，但它**从不加载生成的脚本**。而编译器的职责只是拼字符串：checks 的
条件表达式、路径里的 `${变量}`、`handleSummary` 里的取值，全部原样嵌进去，编译器不做语法检查。

于是有一整类失败只在运行时出现，而且出现得最晚——线上第 0 秒：

```
time="..." level=error msg="could not load JS test 'script.js': Line 41:38 Unexpected token )"
```

为了让这种错误提前到「点发起之前」，需要一个用真 k6 加载真脚本、但不打真实目标的动作。
这就是空跑：**进程内假目标 + 真 k6 + 1 VU × 3 次迭代**。

### 27.2 假目标为什么给全字段

`httptest` 起一个 handler，任何路径都回：

```json
{"ok":true,"id":"1","token":"dry-run-token","data":[]}
```

`id` 不是为了好看。路径 `/orders/${id}` 的提取链一旦取空，脚本会请求 `/orders/undefined`——
在真实环境里这往往返回 404 而不是报错，于是压测「跑完了」，报告里全是 4xx。假目标把
`id` / `token` 都给上，提取链才有机会跑到正确分支；`data: []` 是给「取列表第一项」的
场景留的（取不到就暴露出来，比假装成功好）。

同时 `recorder` 用 mutex 记 `[method, path]`，这是后面「哪个步骤真的被走到了」的唯一依据。

### 27.3 覆盖掉的 spec 字段

复制一份 spec 再覆盖，不改用户对象：

| 字段 | 覆盖成 | 为什么 |
| --- | --- | --- |
| `target.override` | 假目标 URL | 绝不碰真实服务 |
| `load` | `shared-iterations`，1 VU，`iterations` 次 | 要的是覆盖率不是压力 |
| `thresholds` | `nil` | 假目标的延迟毫无意义，别让阈值决定退出码 |
| `observe` / `abort` | `nil` | 没有真实系统可观测，也不该熔断 |

覆盖 `load` 还有一个副作用是好的：用户写的是 2 小时恒定压力，空跑仍然是 3 次迭代，
秒级返回。

### 27.4 请求怎么对回步骤

同一个请求可能匹配多个步骤的字面前缀：`/orders` 与 `/orders/${id}` 都匹配 `/orders/123`。
如果按「能匹配就 +1」计数，两条都会显示「走到了」，而实际只走了其中一条——
这种「看起来正常」的结果比报错更坏。

所以取**最长字面前缀**（同前缀时再比方法），一个请求只记给一个步骤：

```go
// /orders/${id} -> /orders/   （保留变量前的分隔斜杠）
// /            -> /
func literalPrefix(path string) string
```

`match` 逐条比较候选：方法相同优先，其次前缀更长。分隔斜杠必须留着：`/orders` 去掉尾斜杠后
会把 `/orders/123` 也算命中，但也会把 `/orders-archive` 算命中——那是另一个接口。
另外前缀要在 `?` 处截断，因为假目标记录的是 `URL.Path`，不含查询串（这一条是模板库跑出来的，见 28.5）。

### 27.5 未绑定变量只提示不判失败

扫一遍所有步骤路径里的 `${x}`，如果没有任何步骤 `extract` 过 `x`、也不是数据集列，就写一条：

```
注意：路径里引用了没有来源的变量：noSuchVar（没有任何步骤 extract 它，也不是数据集列）
```

不判失败，因为变量也可能来自 `setup()` 的返回值——静态看不到。试跑的作用是「让人看到」，
不是「替人判定」；把它做成 fail 会逼用户去关掉这项检查。

### 27.6 失败的两种样子要分开说

没拿到摘要时，原因至少有两类：

- 脚本根本没加载起来（`could not initialize` / `could not load JS test`）——语法或表达式错，
  这是空跑最有价值的发现；
- 脚本跑了但 `handleSummary` 坏了，没写出 `__ENV.SUMMARY_OUT`。

第一版的提示对两者都说「handleSummary 可能坏了」，把一个必然的语法错误指到了错误的方向。
现在按 k6 输出分流：加载失败时说「k6 的解析器拒绝了生成的脚本」，否则才怀疑 `handleSummary`。

判定口径：`OK = 退出码 0 且 没有步骤漏走`。漏走说明流程被 check 或异常提前中断了，
即使 k6 认为没问题，这次空跑也没证明什么。

### 27.7 接口

```bash
k6p dryrun -f spec.json [-iterations 3] [-json] [-timeout 60s]
```

退出码 `0` 跑得起来 / `1` 跑不起来 / `2` 跑不起来且原因是「本机没有 k6」。

`POST /api/v1/dryrun`，body `{"scenarioId"|"spec", "iterations"}`；k6 缺失返回 503，
其余错误 400；审计记 `scenario.dryrun`。控制台的「空跑一遍」直接取编辑器内容。

### 27.8 实测

```
k6p dryrun -f docs/examples/local-smoke.json
试跑 本地冒烟：静态目录 · 通过（53ms，k6 退出码 0）
  root  /  × 3

k6p dryrun -f bad2-spec.json      # checks 里写 "r.status ==="
试跑 检查表达式坏了 · 没通过（45ms，k6 退出码 107）
  未走到  a  / × 0
  注意：脚本加载失败：k6 的解析器拒绝了生成的脚本（多半是 checks / 变量表达式写错了）
```

第二条是这套东西存在的理由：`k6p validate` 和 `k6p compile` 对这份 spec 都是绿的。

### 27.9 踩坑

40. **「跑完了」不等于「跑对了」。** k6 的退出码由阈值和脚本错误共同决定，只跑一次不出错
    就认为脚本没问题，是这类工具最常见的自我欺骗。必须额外检查「每个步骤都被走到过」，
    因为一个被 check 提前 `return` 掉的流程，k6 只会告诉你它跑完了。
41. **错误提示指错方向比不提示更贵。** 「没摘要 → handleSummary 坏了」这个默认解释，
    在脚本语法错误时把人引向一个根本没问题的函数。凡是把多个原因归到一句话的地方，
    都要先分流再措辞。
42. **假目标返回的字段是一份契约。** 少给一个 `id`，所有带 `/${id}` 的场景都会在试跑里
    请求 `/orders/undefined`，然后「通过」——因为它确实请求成功了。假目标的字段要按
    「提取链最常取什么」来给，而不是按「返回 200 就行」来给。

## 28. 场景模板库

### 28.1 为什么要有模板

冷启动写 TestSpec 的人，卡住的地方从来不是 JSON 语法，而是**判据**：

- 只断言 `r.status === 200`，于是 500 也「通过」——这是压测假通过的头号原因；
- 填了 `ramping-arrival-rate` 却没填 `preAllocatedVUs` / `maxVUs`，脚本跑起来 VU 打不满；
- 写了带 token 的接口，却忘了前面登录要 `extract`，于是每个请求都带着 `Bearer undefined`；
- 有 duration 没有 SLO，报告出来只能说「快」和「慢」，说不出「过没过」。

这些错误都不会让编译失败。模板解决的就是这一段：把「这个形状的压测该怎么写」固定成文件，
新人选一个、填个地址，起点就是对的。

### 28.2 六个模板与它们的取舍

| ID | 形状 | 抄的是哪一条经验 |
| --- | --- | --- |
| `login-order` | 链路：登录 → 列表 → 下单 | token 靠 `extract` 传递；额外断言「真的拿到了 token」 |
| `rest-crud` | 写链路：POST → GET → PUT → DELETE | 自己创建的自己删掉，不把脏数据留在环境里 |
| `ramp-find-knee` | `ramping-arrival-rate` 四级阶梯 | 每级停 2 分钟：曲线要先平稳，拐点才有意义 |
| `soak-30m` | `constant-vus` 30 分钟 + 随机 think time | 长稳压的是泄漏，VU 数不是越大越好 |
| `spike-flashsale` | `ramping-vus` 10 → 300 → 10 | 落回低负载后还有 1 分钟，看恢复而不是只看峰值 |
| `static-web` | HTML + JS + CSS | 压 CDN / 网关时，瓶颈在连接与 TLS，不在业务 |

### 28.3 模板必须自己被测

「示例」和「能用的东西」之间的差别，就是有没有人跑过它。所以 `templates_test.go` 里三条测试
是硬门槛：

1. **`TestTemplatesAreValidAndCompile`**：每个模板过 `compiler.Validate` 与 `CompileSpec`，ID 唯一，
   名字与摘要非空，`baseUrl` 非空；
2. **`TestTemplatesCarryCriteria`**：每个模板要么有 SLO 要么有 thresholds，且**每个步骤都有 checks**
   ——没有断言的压力测试只是在生成流量；
3. **`TestTemplatesDryRun`**：逐个模板对着假目标真的空跑（第 27 章那套东西），要求 `ok` 且
   **每个步骤都被请求到**。

第三条是这套东西真正的价值。第 27 章的空跑本来是为了验用户脚本，结果第一次跑就抓出了自己的
两个 bug（见 28.5），说明它验的是「脚本在真 k6 下能不能走通」，而不是「我以为能不能」。

### 28.4 接口与落地方式

模板是**编译进二进制**的（`go:embed builtin/*.json`），所以：

- 不需要数据库、不需要初始化脚本，`k6p-server` 起来就有；
- 接口只读：`GET /api/v1/templates` 返回列表（不含 spec，省得一次搬回六份场景），
  `GET /api/v1/templates/{id}` 返回完整 spec；
- 「用模板建场景」走的是已有的 `POST /api/v1/scenarios`，前端拿到 spec、改掉
  `target.baseUrl` 和名字就提交。**没有新增写接口**——少一个写入口，就少一处要鉴权、要审计、
  要防重放的地方。

控制台的模板卡片直接取列表，点「用这个模板」才展开一个地址输入框。这个交互是刻意的：
让用户看见模板的标签（`soak` / `长时` / `熔断`）和步数，比让人先读一段 JSON 更容易做选择。

### 28.5 实测与踩坑

模板第一次跑空跑，六个里四个「没通过」，全是空跑自己的匹配 bug：

```
试跑 REST 增删改查闭环 · 没通过（59ms，k6 退出码 0）
  ok     create     /api/v1/items × 3
  ok     read       /api/v1/items/${itemId} × 9     ← 三次迭代的 PUT/DELETE 都算到了这里
  未走到    update     /api/v1/items/${itemId} × 0
  未走到    delete     /api/v1/items/${itemId} × 0
```

43. **同前缀不同方法，只比前缀必然错。** `/items/${id}` 的 GET / PUT / DELETE 三个步骤字面前缀
    完全相同，按「取最长前缀」只会有一个赢家，另外两个永远「没走到」。方法必须进入匹配：
    先比方法，再比前缀长度。
44. **查询串不属于路径前缀。** 步骤里写 `/orders?page=1&size=20` 是常态，但 `URL.Path` 不含
    查询串，前缀连它一起比就永远匹配不上，表现成「这一步一次都没走到」——一个纯属虚构的失败。
    `literalPrefix` 必须在 `?` 处截断。
45. **模板是会被抄的代码，不是文档。** 模板里写 `Authorization: Bearer ${token}` 而漏掉
    `extract`，抄的人也会漏；模板里只断言 200，抄的人就只断言 200。所以模板的验收标准要按
    「能直接发起并得出可信结论」来定，而不是「看起来像那么回事」。

## 29. 密钥库：secretRef 与控制面解析

### 29.1 缺口：签名器一直在，密钥一直没来

第 4 章就给 `model.Signer` 留了位置，编译器也早就会生成 `signRaw()`：

```js
return crypto.hmac('sha256', __ENV.SIGN_SECRET, raw, 'hex');
```

问题是 `SIGN_SECRET` **从来没有被注入过**。于是带签名的场景只有两种结局：要么 500（`crypto.hmac`
拿到 undefined），要么在服务端看来签名全错、回一片 401。而报告上写的是「错误率 100%、p95 正常」——
一个看起来像「服务挂了」、实际是「密钥没配」的结论。

这是一类很贵的错：它不报错、不崩，只是让所有结论失真。所以这一章的主题不是「怎么加密」，
而是**怎么让缺密钥变成一次明确的拒绝**。

### 29.2 三层来源

`internal/secrets` 解析一个 `secretRef`，顺序固定：

| 顺序 | 来源 | 用法 |
| --- | --- | --- |
| 1 | `env:<NAME>` 前缀 | 直接读环境变量，接已有的注入链路（K8s Secret、Vault sidecar） |
| 2 | `K6P_SECRET_<NAME>` | 名字大写、非字母数字转 `_`：`shop.hmac-prod` → `K6P_SECRET_SHOP_HMAC_PROD` |
| 3 | `K6P_SECRETS_FILE` | 一个 `{"名字": "值"}` 的 JSON 文件，适合密钥多、不想污染环境变量的场景 |

三层都找不到时，错误信息必须给出**两条具体的出路**和推导出来的变量名，而不是一句「secret not found」：

```
找不到密钥 "shop-hmac"：设置环境变量 K6P_SECRET_SHOP_HMAC，
或用 K6P_SECRETS_FILE 指向一个 {"shop-hmac": "..."} 的 JSON 文件
```

### 29.3 三个必须拦住的位置

| 位置 | 行为 | 为什么在这里 |
| --- | --- | --- |
| `compiler.Validate` | 有 signer 但没有 `secretRef` → 拒绝 | 这是纯静态的死配置，校验期就能发现，没必要等到运行 |
| `preflight` | 新增 `signer.secret` 检查，缺密钥 `fail` 且**停止探测** | 预检的语义是「能不能开始」，密钥没有就不能开始 |
| `orchestrator.execute` | 拉起分片**之前**解析，失败则所有分片标 `failed` + 写明原因 | 已经派出去的分片收不回来，宁可不派 |

顺序上有一个共同原则：**越早失败越省事**。校验 < 预检 < 发起前 < 跑起来之后。

### 29.4 密钥的边界

- 不进 spec：spec 里只有 `secretRef`，导出的 Markdown / HTML / 审计表里都只是名字；
- 不进数据库：`test_run` / `test_run_shard` 都不存 env，密钥只在内存里从解析走到 `exec.Cmd.Env`；
- 不进日志：解析失败时只说「找不到」，不说「拿到了什么」；
- 会给 Remote Agent：这是不可避免的——k6 在压测机上跑，密钥必须到那台机器。所以
  **Agent 通道才是这条链路上真正的信任边界**，生产部署要给它上 TLS 和网络隔离，而不是指望 k6p 帮忙藏。

### 29.5 顺带修掉的三处「说不清」

做这一章时发现，即使密钥问题被抓住了，用户也看不出所以然：

1. **报告没有执行级原因。** `report.Report` 只有 `Status`，没有 `Error`，CLI 只能说「failed」。
   现在带上 `Error`，CLI 打印「原因: …」，headline 也改成 `执行失败：<原因>`——
   `部分分片未产出摘要` 这种话在有明确原因时属于噪音。
2. **分片停在 pending。** 解析失败发生在分片落库之后、拉起之前，界面上那一行会一直显示「排队中」，
   像是排队等机器。现在逐个标 `failed` 并写入同一条原因。
3. **阈值显示 0.00。** 没有样本时 `p95 < 500` 用 0 去比恒为通过，CLI 会印一个漂亮的
   `[PASS] … (实际 0.00)`。现在按 `Note` 输出 `[无数据]`，和 Web / HTML / Markdown 保持一致。

### 29.6 实测

```bash
# 缺密钥：发起前就拒，分片全部 failed，原因写清楚
$ k6p run -f signed.json
结论: 存疑 - 执行失败：签名密钥不可用：找不到密钥 "shop-hmac"：…
状态: failed
原因: 签名密钥不可用：找不到密钥 "shop-hmac"：…
阈值:
  [无数据] http_req_duration p95 < 500.00（no data）

# 预检更早一步
$ k6p preflight -f signed.json
  fail   signer.secret   签名密钥不可用：找不到密钥 "shop-hmac"：…
                          → 签名密钥只在控制面解析，不写进 spec；配好 K6P_SECRET_<名字> 或 K6P_SECRETS_FILE
exit=1

# 配好之后
$ K6P_SECRET_SHOP_HMAC=... k6p preflight -f signed.json
  pass   signer.secret   签名密钥可用（shop-hmac）
  pass   probe GET /
exit=0

# 空跑用占位密钥，不依赖真实密钥
$ k6p dryrun -f signed.json
试跑 带签名的开放接口 · 通过（55ms，k6 退出码 0）
```

### 29.7 踩坑

46. **「配置项存在」不等于「配置项生效」。** `model.Signer` 有字段、编译器有代码、文档有说明，
    唯独没人注入那个环境变量，于是整条链路安静地错着。凡是「A 提供、B 消费」的配置，
    都要有一条测试把两端接起来，否则它只是两份互不相干的代码。
47. **缺失的密钥会伪装成不稳定的服务。** 空密钥 → 401 → 错误率 100%。如果平台不在发起前拦住，
    运维会花几个小时排查下游，而真相是少了一个 export。**能在自己这一侧拦住的错，别让它变成对方的现象。**
48. **执行级原因必须出现在用户第一眼看的地方。** 把 `run.Error` 只放进详情页的 JSON，
    等于只有写脚本的人能看见。CLI 的第一行、报告的 headline、控制台的红卡，三处都要有——
    同一件事说三遍不算冗余，这叫一致。

## 30. 被中止的执行：别让它显示成全 0

### 30.1 问题：报告说「什么都没发生」

控制面被 kill、执行被中止、k6 没来得及写 `--summary-export`，这三种情况下报告的 KPI 全是 0：

```
总请求 0 · 平均 RPS 0.0 · p95 0ms · 错误率 0.00%
```

这不是「没有数据」，这是**一句错话**。看报告的人会得出两种结论，两种都是错的：
「压测脚本什么都没跑」（其实是跑了 60 秒）或者「服务端零延迟」（其实这 60 秒的 p95 是 3ms）。

真相是：数据一直在。`run_sample` 表里躺着引擎每 2～5 秒写一条的客户端序列
（`client.rps` / `client.p95` / `client.error_rate` / `client.vus`）——它们本来只用来画实时曲线，
但它们是执行过程中唯一持续落盘的东西。摘要缺失时，它们就是唯一的证据。

### 30.2 取舍：能重建什么，不能重建什么

| 指标 | 能不能重建 | 怎么算 |
|---|---|---|
| 请求总数 | 能，但是估算 | Σ(采样点 RPS × 到下一个点的时间) |
| 失败数 / 错误率 | 能，但是估算 | Σ(该段请求数 × 该点错误率)，再除总数 |
| p95 | 能，但是估算 | 取各采样点 p95 的中位数（采样点本身就是 k6 聚合过的分位数） |
| 峰值 VU | 能 | 各采样点最大值 |
| 按接口（step）拆分 | **不能** | 采样只有全局值，没有 tag 维度，只能留 0 占位 |
| checks 通过率 | **不能** | 摘要才有 |

三条硬约束：

1. **空档按 15 秒封顶。** 采样间隔 2～5 秒；控制面被杀之后中间可能断 10 分钟。
   把这段空档按最后一个 RPS 乘进去，会凭空造出几万个请求。宁可少算。
2. **只有一个采样点时，按一个采样间隔估，并明确说「极不可靠」。**
   刚起步就被打断的执行，能给出的信息量本来就只有这么多。
3. **估算不参与判定。** `metrics.Conclusion` 看到 `Aggregate.Estimated` 直接返回存疑，
   阈值明细全部标 `估算，不参与判定`。理由很简单：连「一共打了多少请求」都是乘出来的，
   拿它去判 `p95 < 300` 只是把误差包装成结论。

### 30.3 实现

- `internal/metrics/rebuild.go`：`ClientPoint{TsMs,RPS,P95,ErrorRate,VUs}` → `Rebuild(points, stepIDs) (*Aggregate, bool)`。
  输出 `Estimated=true` + `EstimateNote`，`P95Method="sampled_median"`，`Partial=true`，`ByStep` 按 stepID 建零值占位。
- `internal/report/report.go`：`Build(run, shards, insights, opts ...Option)` 变成可变参数，
  新增 `WithSamples(samples)`。**只有一条摘要都没有时**才走重建——
  有摘要就以摘要为准，采样永远只是补缺，不能覆盖真数据（有单测守着这条）。
- `internal/report/report.go` 的 `clientPoints`：把同一时间戳的多条序列归并回一个点；
  **只取 `client.*`**，Prometheus 的服务端序列不参与——它们说的是「服务端忙不忙」，不是「打了多少」。
- 8 个 `report.Build` 调用点全部传入样本：handlers 的 `runReport` / `trend` / `comparisonFor` / `exportReport` / `analyze`，
  CLI 的 `run` 与本地报告。顺手把 `ListSamples` 提前到 Build 之前，一次查询同时喂观测段和重建。

### 30.4 呈现：同一个数字，三种口径要同时出现

估算值最危险的用法是被当成真值转发出去。所以四处都带标记：

- headline：`结论存疑：没有原始摘要，下面的数字由实时采样推算`；
- CLI：KPI 下方 `数据来源: 实时采样推算（估算值，仅供参考，不参与判定）`，阈值打 `[估算]`；
- HTML / Markdown：KPI 区上方一条说明 + 每个 KPI 标签后缀「（估算）」，Markdown 表格多一行「数据来源」；
- 控制台：橙色左边框卡片写明「下面四个数字是推算的，不是 k6 的原始摘要」，KPI 标题后缀「（估算）」，
  接口维度表在估算且该步骤无数据时显示 `—` 而不是 `0`（0 会被读成「这个接口没被打」）。

控制台效果（`orphaned` 执行，摘要缺失，采样 412 个请求）：

![采样重建后的报告页](assets/ui-estimated.png)

### 30.5 实测

```bash
# 4 VUs / 180s，跑 25 秒后 kill -9 控制面，再重启
$ curl -s localhost:18088/api/v1/runs/$RUN/report | jq '{conclusion,headline,estimated:.aggregate.estimated,requests:.aggregate.requests}'
{
  "conclusion": "doubtful",
  "headline": "结论存疑：没有原始摘要，下面的数字由实时采样推算",
  "estimated": true,
  "requests": 412
}
```

对照修复前（`ui-orphan.png` 那一次）：同一类执行，KPI 是 `0 / 0.0 / 0ms / 0.00%`。

### 30.6 踩坑

49. **「没有数据」和「数据是 0」必须能分辨。** 报表里 `0` 是最有欺骗性的值：它看起来像测量结果，
    实际上常常是缺省值。凡是可能缺失的量，都要有一个独立的「缺失」表达，而不是退化成 0。
50. **估算要连着自己的可信度一起输出。** 只给数字不给口径，数字迟早会被截图转发进周报。
    `Estimated` + `EstimateNote` 一起走完 API / CLI / HTML / Markdown / 控制台，
    比在文档里写一句「这是估算」有用得多。
51. **补缺逻辑不能有机会覆盖真数据。** `len(summaries)==0` 这个条件是整个特性的安全阀：
    少一个 `==0`，一次正常的执行也可能被采样数据污染（例如摘要刚写一半）。

## 31. 双人复核：一个人不该能压生产

### 31.1 问题：单人审批等于没审批

生产准入早就有三层：域名清单、`allowProdTest` 声明、审批人 + 工单。三层看着齐了，但有一个洞：

**同一个人可以是发起人，也可以是审批人。**

```json
{ "triggeredBy": "eddie", "approvedBy": "eddie", "ticket": "OPS-1" }
```

这段请求会被放行，审计里还留下一条漂亮的 `run.approved`。可它只有一个签字——
而「审批」这个动作的全部意义，是让另一个人的判断进入决策。一个人按下去就放过，
那不是审批，是填空。

### 31.2 规则

`internal/policy` 现在按三条判：

1. **至少 N 位不同的审批人**，N = `K6P_PROD_APPROVALS`，默认 2。
   `Approval.Names()` 负责去重，比较时忽略大小写和首尾空格——
   `["alice", "Alice", " alice "]` 只有一位，报错会直接说「当前只有 1 位（alice）」。
2. **发起人不能出现在审批人里**（大小写不敏感）。命中就报
   「发起人 alice 不能给自己审批，需要另外 2 位审批人」。
3. **工单号仍然必填**，和人数是两个独立维度：工单回答「为什么压」，人回答「谁说可以压」。

`ApprovedBy` 字段保留，语义是「单元素审批人列表」，老调用方不会 500，
但只写一个人照样会被人数规则拦下——兼容字段不能变成后门。

### 31.3 实现

- `policy.Approval` 增 `Approvers []string` + `Names()`；`Policy` 增 `ProdApprovals`；
  `CheckTarget(spec, ap, requester)` 多一个发起人参数（空字符串表示不检查自审，人数照查）。
- API：`POST /api/v1/runs` 的 body 增 `approvers`，`triggeredBy` 现在既进 `run.TriggeredBy`
  也作为 requester 参与自审判断；审计写 `approvers=alice,bob ticket=OPS-1 requester=carol`。
- `GET /api/v1/policy` 多返回 `prodApprovals`，前端据此知道该问几个人，而不是问一个再被拒。
- CLI：`-approvers alice,bob`（逗号分隔）、`-requester`；`-approved-by` 换成 `-approvers`，
  保持「命令行不能说一套做一套」。
- 控制台：发起生产目标时依次问「你是（发起人）」→「第 1 位审批人」→「第 2 位审批人」→ 工单，
  填自己或重复的人当场 `toast` 拦下，不用等服务端 403。

### 31.4 为什么不只是「多填一个名字」

人数只是表象，真正要防的是**串通式自审**：同一个人用两个账号、或者拿同事账号代填。
这一层挡不住这两种情况，能挡的是「顺手就把自己写进去」。所以设计上做了两个选择：

- **不引入审批流引擎。** 没有待办、没有状态机，审批信息随发起请求一起提交，
  只做准入判定 + 审计留痕。压测不是发布，为它引入一套审批流是把成本转移到正确的地方之外。
- **拒绝理由必须可执行。** 「审批人不足」是废话；「需要 2 位不同的审批人，当前只有 1 位（alice）」
  才是让人知道下一步该找谁。审计里同时留 requester，事后能追到是谁发起的。

### 31.5 实测

```bash
# 一个人批
$ curl -s -X POST localhost:18088/api/v1/runs -d '{"scenarioId":"scn_x","approvers":["alice"],"ticket":"OPS-1"}'
{"error":"target resolves to a production host: api.prod.local-test；生产压测需要 2 位不同的审批人，当前只有 1 位（alice）"}

# 自己批自己
$ curl -s -X POST localhost:18088/api/v1/runs -d '{"scenarioId":"scn_x","triggeredBy":"alice","approvers":["alice","bob"],"ticket":"OPS-1"}'
{"error":"...；发起人 alice 不能给自己审批，需要另外 2 位审批人"}

# 两个人，其中一个写了两遍
$ curl -s -X POST localhost:18088/api/v1/runs -d '{"scenarioId":"scn_x","approvers":["alice","ALICE"],"ticket":"OPS-1"}'
{"error":"...；生产压测需要 2 位不同的审批人，当前只有 1 位（alice）"}

# CLI 同规则
$ k6p run -f prod.json -requester eddie -approvers alice -ticket OPS-1
发起失败: target resolves to a production host: ... 需要 2 位不同的审批人
```

### 31.6 踩坑

52. **「字段填了」和「规则生效了」是两件事。** 准入检查写着 `ApprovedBy == ""` 就拒，
    看起来完备，实际上把「谁批的」和「谁发起的」当成了两个无关字段。
    任何审批类逻辑都要显式回答一句：**同一个人能不能同时扮演这两个角色**。
53. **兼容字段最容易变成后门。** 保留 `approvedBy` 是为了不让老调用方 500，
    但它必须走同一条人数校验，否则「只填一个」就成了绕过方式。
54. **前端先拦一次，比让人撞 403 好。** 控制台里「填自己」和「填重复的人」都是当场提示，
    服务端仍然照查——前端提示是为了体验，服务端校验才是边界。

---

## 32. 配额：共享平台的第一个护栏

### 32.1 问题：一次跑满，所有人的数据都不准

共享压测平台最典型的翻车不是跑崩，是**互相污染**：四个人同时发起 500 VU，
打的是同一套预发环境，谁的 p95 都被别人的流量抬高，于是四个人各自得出一个错误的结论，
而且没人知道结论错在「邻居」。

这不是权限问题，是测量精度问题。所以配额不该只在「怕被滥用」时才想起来，
它是**让数字可信的前提**：先保证同时在跑的执行数有上限，才谈得上横向比较。

### 32.2 三条闸门

| 变量 | 含义 | 挡的是一类什么错误 |
| --- | --- | --- |
| `K6P_MAX_ACTIVE_RUNS` | 同时进行中的执行数 | 互相污染（本节的动机） |
| `K6P_MAX_DAILY_RUNS` | 当天发起的执行数 | 拿平台当循环压测机，一天烧完预发环境 |
| `K6P_MAX_VUS_PER_RUN` | 单次执行的总 VU | 一个人手滑把 `vus` 多打一个零 |

**三个都默认 0＝不限。** 配额应该由部署方按机器容量显式打开，
而不是我们替所有人决定「你们最多 200 VU」——默认拦人的工具没人会长期用，
只会被 `K6P_MAX_*=0` 一把关掉，然后连本可以生效的那条也一起失效。

### 32.3 实现

`internal/quota` 是纯函数包，不认识 HTTP 也不认识数据库：

```go
type Limits struct {
	MaxActive int
	MaxDaily  int
	MaxVUs    int
}

func FromEnv() Limits                      // 三个环境变量，非法值/负数一律回退到 0（不限）
func (l Limits) Check(active, today, vus int) error  // 返回 *Exceeded 或 nil
```

`Exceeded.Error()` 直接写成**可执行的下一步**，因为它会原样返回给发起人：

```
当前已有 1 个执行在跑（上限 1），等一个跑完再发起；确需更高并发请调大 K6P_MAX_ACTIVE_RUNS
今天已经发起 20 次执行（上限 20），明天再来；或调大 K6P_MAX_DAILY_RUNS
这次要 16 个 VU，超过单次上限 8；改小 load 或调大 K6P_MAX_VUS_PER_RUN
```

接线三处：

1. `api.Server` 在 `New()` 里 `quota: quota.FromEnv()`，与 policy 并列——配额和准入是同一层的事。
2. `startRun` 在 `engine.BuildPlan` 之后、`store.CreateRun` 之前调用 `s.checkQuota(ctx, plan.TotalVUs)`，
   越界就 `429 Too Many Requests` + 写一条 `run.quota_denied` 审计。
3. `GET /api/v1/policy` 增加 `quota` 段（`active/maxActive/today/maxDaily/maxVUs`），
   控制台首页据此显示「进行中 1/1 · 今日 1/50 · 单次 ≤ 8 VU」，超限的那条变橙色。

用量从库里现算：`ListActiveRuns`（非终态的执行）+ `store.CountRunsSince(今天 0 点)`。
**统计失败不拦人**：配额是保护，不是单点故障，数据库读不出来时宁可放行也不要全站停摆。

### 32.4 为什么必须在 CreateRun 之前拦

被配额挡下的请求**不该在库里留下一条记录**。留了会出现两种误导：

- 「今日发起数」把自己也算进去，用户重试几次就把自己顶死在限额上；
- 执行列表里多出一条 `failed`，看起来像「平台坏了」，实际是「平台不让你跑」——
  两种情况要给的下一步完全不同（一个查日志，一个调 VU 或等一会儿）。

所以顺序是：建计划（知道总 VU）→ 查配额 → 才落库。测试里专门断言了这一点：
被 429 挡下之后 `CountRunsSince` 仍然是 0。

### 32.5 实测

`K6P_MAX_ACTIVE_RUNS=1 K6P_MAX_VUS_PER_RUN=8 K6P_MAX_DAILY_RUNS=50`，起在 `:18088`：

```bash
# 16 VU 的场景：超单次上限
$ curl -s -w '%{http_code}' -X POST localhost:18088/api/v1/runs -d '{"scenarioId":"scn_e041...","shards":1}'
429 {"error":"这次要 16 个 VU，超过单次上限 8；改小 load 或调大 K6P_MAX_VUS_PER_RUN"}

# 2 VU 的场景：放行
$ curl -s -w '%{http_code}' -X POST localhost:18088/api/v1/runs -d '{"scenarioId":"scn_83e3...","shards":1}'
201 {"ID":"run_4fbe01a1ea7f71b2", ...}

# 已经有 1 个在跑（上限 1），再来一个
$ curl -s -w '%{http_code}' -X POST localhost:18088/api/v1/runs -d '{"scenarioId":"scn_83e3...","shards":1}'
429 {"error":"当前已有 1 个执行在跑（上限 1），等一个跑完再发起；确需更高并发请调大 K6P_MAX_ACTIVE_RUNS"}

$ curl -s localhost:18088/api/v1/policy | jq -c .quota
{"active":1,"maxActive":1,"maxDaily":50,"maxVUs":8,"today":1}
```

审计里对应两条 `run.quota_denied`，`Detail` 就是上面那句人话。

控制台首页（`docs/assets/ui-quota.png`）：配额卡里「进行中 1/1」是橙色的——
不是报错，提前告诉人「下一次发起会被拒」，比让人撞一次 429 友好。

### 32.6 边界

- **CLI 本地模式不受配额管。** `k6p run` 不经过控制面，配额要的「当前几个在跑」在单机临时库里恒为 0，
  拿它算只会给出假的安全感。CLI 的用途是「本机验证一个场景」，共享容量由控制面负责。
- **配额不区分人。** 这是全局限流，不是多租户配额——按人/按项目计数需要引入租户身份，
  现在的系统只有 `triggeredBy` 这个自填字符串，拿它当租户等于把限额交给调用方自己声明。
- **不做排队。** 越界就拒，不自动排队等空位：排队会让「我按了发起」和「它什么时候开始跑」脱钩，
  而压测的结论和「什么时候打的」强相关。

### 32.7 踩坑

55. **限流的返回值别用 403。** 403 是「你没有这个权限」，429 是「现在不行，等会儿可以」。
    混用会让人去申请权限，而真正该做的是等 30 秒或者把 VU 改小。
56. **默认值决定这个功能会不会被用。** 如果三条配额默认给个「合理上限」（比如 5 / 50 / 1000），
    第一个被误伤的人就会把三个变量全设成 0，然后连本来有用的那条也消失。默认不限，文档写清怎么开。
57. **先在计划之后、落库之前拦。** 一开始把检查放在 handler 最前面，结果拿不到 `plan.TotalVUs`
    （单次 VU 是对模型求值出来的，不是 spec 里的字面量），只能检查前两条；
    挪到 `BuildPlan` 之后才三条齐活——**校验点的位置本身就是需求的一部分**。

---

## 33. 数据保留：数据库会不会长到撑爆

### 33.1 增长的不是执行记录，是时间线

一次 30 分钟的长稳执行，客户端四个序列（rps / p95 / error_rate / vus）按秒采样就是七千多个点；
开着服务端观测，每个 Prometheus 指标再来一遍。执行记录本身只有几百字节，
但表里 99% 的行是 `run_sample`。

这件事在「一天跑几次」的开发期完全看不出来，在「十个人天天跑长稳」的第二个月才会爆：
SQLite 文件几十个 G，备份变慢，`SELECT` 开始扫不动的索引。

### 33.2 三条独立的保留期

| 变量 | 删什么 | 为什么单独一条 |
| --- | --- | --- |
| `K6P_RETAIN_RUN_DAYS` | 终态执行的整条记录（分片 / 洞察 / 时间线） | 最彻底，也最影响历史趋势 |
| `K6P_RETAIN_SAMPLE_DAYS` | 只删时间线，执行与结论保留 | 想留历史对比、又不想留曲线时的选择 |
| `K6P_RETAIN_AUDIT_DAYS` | 审计日志 | 合规常见口径是 180 天 |

**默认都是 0，也就是永久保留。** 理由和配额一样：删数据的默认值不能是「删」。
打开只需要在启动前给环境变量，或者直接写进 systemd unit：

```bash
K6P_RETAIN_RUN_DAYS=90 K6P_RETAIN_SAMPLE_DAYS=30 K6P_RETAIN_AUDIT_DAYS=180 \
  ./bin/k6p-server -addr :8080 -db k6p.db -work runs
```

清理间隔是 `-maintain`（默认 6h）。启动时立刻跑一次——改小了保留期之后，
你希望在下一条日志里看到它生效，而不是等六个小时。

### 33.3 实现

`internal/retention` 只认三个删除方法，不认识 SQL：

```go
type Policy struct {
	Runs    time.Duration // 0 = 永久
	Samples time.Duration
	Audit   time.Duration
}

func FromEnv() Policy
func (p Policy) Clean(ctx context.Context, st Store, now time.Time) (Result, error)
```

`Result` 报三个数：删了几条执行、几个采样点、几条审计。`k6p-server` 里一个 `janitor` goroutine
按 ticker 调它，失败只 `Warn` 不退出——维护任务不该让控制面停摆，下个周期会重试。

### 33.4 两条硬规则

1. **只删终态执行。** 状态是 `completed / failed / sync_failed / aborted / orphaned` 且 `ended_at` 早于 cutoff。
   还在 `pending / running` 的执行哪怕 `created_at` 很老也不动——它可能正被别人盯着看曲线。
2. **删执行就连时间线一起删。** `run_sample` 没有外键（写采样是热路径，不想为它付外键开销），
   所以只能显式删。留着「父记录没了、子记录还在」的采样是最糟的状态：永远读不到，也永远不消失。

### 33.5 实测

一条 2026-11-01 结束、带 61 个采样点的执行 + 一条过期审计，控制面按 7 天 / 1 天 / 30 天启动：

```
level=INFO msg="retention enabled" runs=7d samples=1d audit=30d
level=INFO msg="retention: cleaned" runs=1 samples=61 audit=1
```

库里核对：`test_run` 0 行、`run_sample` 0 行、`audit` 剩 5 行（都是 30 天内的）。

控制台首页（`docs/assets/ui-retention.png`）：安全策略卡里多一行
「数据保留 执行 7 天 · 采样 1 天 · 审计 30 天，过期由后台清理」——
这条只在开了的时候出现，默认部署看不到它。

### 33.6 边界

- **不做归档。** 过期就是删，不搬到冷存储。真要长期存档，正确做法是定期导 HTML 报告（已经有这个能力），
  而不是在 SQLite 里做分层存储。
- **不做 VACUUM。** 删行不缩文件，SQLite 会把页留着自己复用。这是好事（后续写入不用再向系统要空间），
  真需要缩的时候手工 `VACUUM` 一次即可，别放进每 6 小时的循环里——那会把库锁住很久。
- **审计不是不可篡改日志。** 它是运维追溯用的，不是合规存证。要存证得外发（webhook 已有）。

### 33.7 踩坑

58. **别在 SQL 里比 RFC3339Nano 字符串。** `created_at` 用 `time.RFC3339Nano` 存，
    小数位的尾零会被裁掉，于是 `…00Z` 和 `…00.5Z` 的字典序是反的：跨零点那半秒会被算到前一天。
    配额里的「今日第几次」就踩了这个坑，最后改成读出来在 Go 里比时间（执行表几千行，够快）。
59. **有父无子是隐藏的死数据。** 第一版只 `DELETE FROM test_run`，采样全留着。
    它不会报错，也不会被任何查询读到，只会让文件慢慢变大——**没人发现的问题比报错更难修**。
60. **日志要报「一起删了多少」。** 整条删除时时间线是连带走的，如果 `Result.Samples` 只统计
    「单独删采样」那条路径，日志会打印 `samples=0`，运维看到的第一反应是「清理没生效」。
    现在 `DeleteRunsEndedBefore` 返回执行数 + 连带采样数，两者相加后再报。
---

## 34. 定时执行：让「每天上班前先冒烟」不用人记

### 34.1 问题:最常用的用法是人每天点一次

平台做到这里,最典型的日常用法已经稳定下来了:每天上班前挑一个冒烟场景,点一下「发起」,看一眼报告,确认预发没坏。
这件事**每天都要发生,而且每天都一样**——凡是「每天都一样」的手工活,迟早会忘,忘了的那天恰好就是发布前。

定时执行要解决的就是这一件事:把「哪个场景、什么时候跑」写成规则存在库里,由控制面自己到点发起,
发起出来的执行和人点出来的执行**完全同构**(同样的分片、同样的报告、同样的基线对比),只是 `triggered_by` 是 `schedule`。

### 34.2 自己写五字段 cron,不引依赖

标准库没有 cron,引一个第三方库能省两百行,但这里选择自己写(`internal/cron`),原因有三条:

- **语义要可控。** 不同库对「`dom` 和 `dow` 同时指定」的处理不一致(有的取「或」,有的取「与」),
  而这直接决定「每月 1 号且是周一」到底什么时候跑。经典 cron 是**或**,这里就跟经典一致。
- **要能解释错误。** 用户写错表达式时,需要告诉他错在第几段、哪一位,而不是一个 `parse error`。
- **依赖越少越好在离线环境跑。** 整个平台只用了一个非标准库依赖(SQLite 驱动),不想为两百行再加一个。

支持的范围:

```
分 时 日 月 周
*       每一位
*/n     每 n
a       固定值
a-b     区间
a-b/n   区间内每 n
a,b,c   组合
@hourly / @daily / @weekly / @monthly
```

细节上有两个容易忽略的地方:

- **周日既是 0 也是 7。** 两种写法都有人用,都认。不认的话「`7` 表示周日」的规则会静默变成非法值。
- **`dom` 与 `dow` 都限定时按「或」。** 只限定一个时另一个按「不参与」——如果按「与」去要求两个字段同时满足,
  `0 9 1 * 1`(1 号且周一)会变成一季度才跑一次,人的直觉不是这个。

`Next(now)` 的算法是字段跳跃而不是逐分钟试探:先按月跳到命中的月,再按小时跳,再按分钟跳,
5 年内找不到命中就报错(比如 `0 0 30 2 *` 这种永不存在的日期),不让它悄悄返回一个错误的时间。

### 34.3 一张表 + 一个 tick

```sql
CREATE TABLE schedule (
  id TEXT PRIMARY KEY, scenario_id TEXT NOT NULL, cron TEXT NOT NULL,
  shards INTEGER NOT NULL DEFAULT 0, base_url TEXT NOT NULL DEFAULT '',
  triggered_by TEXT NOT NULL DEFAULT 'schedule', enabled INTEGER NOT NULL DEFAULT 1,
  last_run_at TEXT, next_run_at TEXT NOT NULL, created_at TEXT NOT NULL
);
CREATE INDEX idx_schedule_next ON schedule(enabled, next_run_at);
```

`next_run_at` 是唯一的驱动字段:控制面每 `-schedule-tick`(默认 20 秒)扫一次
「`enabled=1` 且 `next_run_at <= now`」的规则,逐条发起,然后**无论如何都**把
`last_run_at = now`、`next_run_at = 表达式算出的下一次`写回去。

三个设计决定值得单独说:

1. **触发失败也必须推进 `next_run_at`。** 这不是宽容,是防呆。不推进的话,一条被配额挡下的规则会
   每 20 秒重试一次:审计表 20 秒多一条 `schedule.run_failed`,一天 4320 条,把真正要看的东西埋掉。
   下一次机会本来就在表达式里,不需要用重试去抢。
2. **`DueSchedules` 把行读出来在 Go 里比时间。** 这是第 33 章踩坑 58 的同一条教训:
   `RFC3339Nano` 字符串的字典序在整秒边界会反,`…00Z` 和 `…00.5Z` 比出来是错的。
3. **库里的表达式非法就停用这条规则。** 表达式在入库时校验过,走到这一步说明有人手改了库:
   停掉并 `Warn`,而不是每 20 秒报一次错。

tick 是**单机单循环**的:同一台控制面里只有一个 goroutine 在扫,不需要分布式锁。
代价是控制面多副本时会重复触发——这一点在 34.7 里明说,不假装它存在。

### 34.4 定时不许压生产

这是本章唯一一条硬规则,而且是**在创建规则时就拒**,不是触发时再判:

```
$ curl -s -X POST localhost:18088/api/v1/schedules \
    -d '{"scenarioId":"scn_...","cron":"0 9 * * *"}'
{"error":"定时执行不能指向生产目标：触发时没有人在场审批，请改用人工发起"}
```

原因很直接:第 31 章的双人复核,前提是**有人在那一刻做决定**。cron 表达式没法在每次触发前把人叫醒,
也没法填工单号;让它压生产,等于把「两个人签字」降级成「一个人写了个表达式」。
所以 `policy.IsProdTarget(spec)` 命中的场景,定时入口直接关掉——要压生产,回人工发起。

拒绝本身进审计(`schedule.rejected`,带 `reason=prod-target cron=...`):
事后要查的是「谁想把生产挂到定时上」,这条记录比错误提示有用。

顺带修了一个真问题:生产清单里写 `host:port`(照抄 baseUrl 的常见手误)原来不命中,
因为 `normalizeHost` 只对**被比的 host** 去掉了端口,清单那一侧没去。
现在两侧都归一化——门禁是「这台机器能不能压」,换个端口号不该漏过去。

### 34.5 一次执行,两个入口,一份守卫

定时触发不能复制一份 `startRun` 的逻辑:准入、配额、落库、起编排、审计,任何一处漏掉,
定时就成了绕过护栏的后门。所以把原来的 `startRun` 拆成两层:

```go
func (s *Server) startRun(w http.ResponseWriter, r *http.Request)      // HTTP 壳:解码 + 写响应 + 审计
func (s *Server) startScenarioRun(ctx context.Context, req startRunRequest) (*store.Run, int, error)  // 共用:校验/准入/配额/落库/起编排
```

HTTP 与调度都走 `startScenarioRun`,拒绝路径由调用方写审计(HTTP 写 `run.denied` / `run.quota_denied`,
调度写 `schedule.run_failed`)。为此新增了 `auditAs(ctx, actor, ip, ...)`:
调度没有 `*http.Request`,不能靠 `actorOf(r)` 取人——它自己就是 actor,叫 `scheduler`。

### 34.6 实测

一条 `*/2 * * * *` 的规则,场景 2 VU / 5s 打本地静态站,把 `next_run_at` 拨到 30 秒前模拟「时间到了」:

```
POST /api/v1/schedules        -> 201 {"ID":"sch_453dc2cc50eda7bd","Cron":"*/2 * * * *","Enabled":true,"NextRunAt":"2026-12-09T12:44:00+08:00"}
tick(2s) 之后
GET  /api/v1/runs             -> run_7aa349cb714d310a  running  by=schedule
GET  /api/v1/schedules        -> LastRunAt=2026-12-09T04:42:32Z  NextRunAt=2026-12-09T04:44:00Z
```

也就是说:规则自己发起了一次执行(`triggered_by=schedule`),并且**没有**在下一秒重复发起——
`next_run_at` 已经跳到下一个偶数分钟。

控制台(`docs/assets/ui-schedules.png`):「定时」页上半是新规则表单(场景下拉 + 表达式输入),
下半是规则表——场景 / 表达式 / 下次(相对时间)/ 上次 / 分片 / 状态 / 停用 / 删除。
「下次」写的是人话(`1 分钟后`、`刚刚`),没人想在列表里读 RFC3339。

### 34.7 边界

- **不补跑错过的点。** 控制面停了三天再起来,不会把过去三天的执行全部补出来——补跑出来的数字是错的,
  它反映的是此刻的系统,不是当时。起来之后只算「下一次」。
- **不做重试。** 触发失败(配额满了、场景被删了)就等下一个点,理由见 34.3。
- **不做依赖链 / 任务编排。** 「A 跑完再跑 B」是另一个产品形态;这里只有「到点就跑一次」。
- **单机调度。** 多副本控制面会重复触发。真要跑多副本,得先把 SQLite 换掉,再给 tick 加租约——
  现阶段不假装有。
- **时区用控制面本地时区。** `0 9 * * *` 是控制面所在机器的 9 点。跨时区团队要注意这一条,
  UI 上已经写明「按控制面本地时区」。

### 34.8 踩坑

61. **「失败就重试」在定时场景里是反模式。** 第一版没推进 `next_run_at`,被配额挡下的规则每 tick 重试,
    审计瞬间刷满。**周期任务的重试单位是周期,不是 tick。**
62. **无请求的审计要单独一条路。** 调度触发时没有 `*http.Request`,`actorOf(r)` 会 panic 或者记成空 actor。
    审计的「谁」在无人值守场景里恰恰是最重要的信息,不能糊过去——所以有了 `auditAs`。
63. **join 查询别用「共享列串 + `s.` 前缀」。** 把 `scheduleCols` 拼在 `SELECT s.` 后面,
    只有第一列被限定,后面几十列全是裸列名,`scenario_id` 在两表同名时直接 500。
    列串这种复用在单表查询里很省事,一旦 join 就得逐列写前缀。
64. **环境变量里的 `host:port` 不命中生产清单。** 见 34.4:两侧归一化才对等。
    这类「配置写法不同、语义相同」的漏洞最好用一条测试钉住(`TestProdListWithPort`)。
---

## 35. 执行归属：这些数字是谁的

### 35.1 问题：全局配额会被一个人吃光

第 32 章的三条闸门是**全局**的：同时 4 个、今天 20 次。上线后第一个星期就出现了这样一幕——
同事 A 连着起了 4 个 500 VU 的执行，同事 B 点「发起」时收到：

```
当前已有 4 个执行在跑（上限 4），等一个跑完再发起
```

B 什么都做错，但他要等 A 跑完。规则写的是「平台最多 4 个」，体验是「谁手快谁全占」。
这时候平台其实还缺一个维度：**这些额度算在谁头上**。

所以要加两件事，它们必须一起做：

1. **执行要有归属人。** 一条执行记录上得能回答「谁发起的」,否则没法按人算账,查问题也只能看到一堆 ID。
2. **配额要能按人算。** 全局上限还在,但每个人另有自己的上限,一个人占不满四个人的额度。

### 35.2 身份从哪来

平台没有登录体系（`K6P_API_TOKEN` 是一个共享令牌，回答的是「能不能进来」，不是「你是谁」），
所以身份是**自报**的，从三个地方来，按优先级：

| 来源 | 用法 | 场景 |
| --- | --- | --- |
| `X-K6P-Actor` 请求头 | 控制台与脚本都带 | 主要路径 |
| `triggeredBy` 字段 | 老调用方把发起人写在这里 | 兼容路径（见 35.7） |
| `K6P_ACTOR` 环境变量 | CLI 没传 `-requester` 时读它 | CI 里跑 |

控制台右上角有个「未署名」按钮，点一下填名字，存在 `localStorage`，之后所有请求都带上这个头。
调度器不需要人：它给每条规则一个 `schedule:<规则 ID>` 的身份（见 35.6 的第 3 条）。

**这不是鉴权。** 谁都能自称 alice 去占别人的额度。它解决的是「误撞」——一个人不知道平台上还有别人在压；
不是「恶意」。真要防恶意，得先有真正的账号体系，那是另一个量级的改造，README 里写清楚了。

### 35.3 一个字段，两个语义（顺手修掉的真 bug）

原来「谁发起的」是塞在 `triggeredBy` 里的。这个字段本来的意思是**怎么**发起的（`ui` / `cli` / `schedule`），
于是它同时承担了两个语义：

```
run.TriggeredBy = "alice"    // 控制台：顺手把发起人填进去了
run.TriggeredBy = "schedule" // 定时：写的是流程名
```

后果在生产准入那一段：双人复核要挡「自己批自己」，比较的是 `approvers` 与 `requester`，
而 `requester` 就取自 `triggeredBy`。定时触发的执行，`requester` 是字符串 `"schedule"`——
任何审批人的名字都不会等于它，于是**自审检查在调度路径上永远通过**。

现在拆成两个字段：

```go
Run.TriggeredBy  // 怎么发起的：ui / cli / schedule
Run.Actor        // 谁：alice / bob / scheduler / schedule:<id>
```

审批拿 `Actor` 比，归属也记 `Actor`。`TriggeredBy` 只用来在列表里标一个「定时 / CLI」小标签。

### 35.4 加一列，老库怎么办

`test_run` 加一列 `actor TEXT NOT NULL DEFAULT 'unknown'`。这里有两个坑，`migrate` 都已经踩过：

- `CREATE TABLE IF NOT EXISTS` 只对**新库**生效，老库不会因为它多一列。所以列要单独走
  `added` 那张表（第 19 章留下的机制），启动时按 `PRAGMA table_info` 缺什么补什么，重复启动幂等。
- 老数据的默认值必须是 `'unknown'` **而不是空串**。空串在按人统计里会被当成「一个叫空的用户」，
  也会让「没有身份就不按人算」这条规则意外命中。`TestActorColumnOnOldDB` 直接手写一份旧 schema 来验这条升级路径。

### 35.5 两条闸门一起判

`quota.Check` 的入参从三个 int 变成了一个 `Usage` 结构体——参数多到「第几个 int 是什么」已经看不出来了，
而更重要的是让调用方必须显式回答「按人的用量你查了没有」：

```go
type Usage struct {
	Active, Today, VUs        int
	Actor                     string
	ActorActive, ActorToday   int
}
```

判定顺序是**先全局、再按人**，这不是随意的：

| 情况 | 报什么 | 为什么 |
| --- | --- | --- |
| 全局已满 | `当前已有 4 个执行在跑（上限 4）` | 等谁都没用，只能等别人 |
| 全局还有，我满了 | `alice 已经有 1 个执行在跑（每人上限 1）` | 他能自己解决：等自己的跑完 |
| 没有身份 | 跳过按人那两条 | 没法归账就别拦，否则没配头的调用方会整体被挡死 |

提示语里带变量名（`K6P_MAX_ACTIVE_RUNS_PER_USER`），因为「被拦了」之后人唯一想做的事就是去调大它。

### 35.6 实测

服务端全局 10、每人 1，同一个场景：

```
POST /api/v1/runs  X-K6P-Actor: alice   -> 201 run_a02e39… actor=alice by=ui
POST /api/v1/runs  X-K6P-Actor: alice   -> 429
  {"error":"alice 已经有 1 个执行在跑（每人上限 1），等自己的跑完；全局上限见 K6P_MAX_ACTIVE_RUNS，每人上限见 K6P_MAX_ACTIVE_RUNS_PER_USER"}
POST /api/v1/runs  X-K6P-Actor: bob     -> 201 run_a9482e… actor=bob
GET  /api/v1/policy (X-K6P-Actor: alice)
  {"active":0,"maxActive":10,"today":2,"perUser":true,"actor":"alice",
   "mine":{"active":0,"maxActive":1,"today":1,"maxDaily":0}}
```

审计里同时留下 `run.quota_denied`，`detail` 就是一整句人话——事后查「谁被挡了、为什么」不用再拼字段。

控制台两处变化：

- 执行记录多一列**发起人**（`docs/assets/ui-actor-runs.png`），定时发起的会额外带一个「定时」标签；
  归属和流程分两列，不再混在一起。
- 概览的配额卡多两个按人标签（`docs/assets/ui-actor-dash.png`）：`anonymous 进行中 0/1`。
  只有真的配了按人上限才显示，否则「我 0/不限」占一行还什么都没说明。

三个细节值得单独说：

1. **被挡下的请求不落库。** 和全局配额一致：那不是「执行失败」，是「没开始」，落库会污染失败率统计。
2. **控制台没填名字就是 `anonymous`**，它自己也有一份额度。这是刻意的：不填名字不等于免检。
3. **每条定时规则一个身份**（`schedule:<id>`）。如果所有定时共用一个 `scheduler`，
   两条互不相干的规则会挤在同一个桶里互相挡；分开之后，每条规则有自己的额度，又都不能绕过全局上限。

### 35.7 兼容：老调用方把名字写在 triggeredBy 里

升级那天不能要求所有人同时改脚本，所以身份解析有一条回落：

```
X-K6P-Actor 有值                    -> 用它
triggeredBy 不是流程名（ui/web/console/cli/api/schedule） -> 当成身份
其它                                 -> anonymous
```

关键在于**流程名白名单**：`"alice"` 是人，`"ui"` 不是。没有这条判断，`triggeredBy:"ui"`
会被当成一个叫 ui 的用户，所有匿名发起的执行都挤在同一个「人」的额度里。

### 35.8 边界

- **自报身份不是权限。** 已经说过，再写一遍：想改别人的名字占额度是能改的。这一层挡误撞，不挡恶意。
- **不做「按项目」维度。** 场景表有 `project_id`，但执行归属只到人。真要多租户，配额、权限、
  数据隔离要一起设计，不是加一列能解决的（Roadmap 里仍挂着）。
- **不做历史数据回填。** 升级前的执行一律 `unknown`，它们当时确实没有归属信息，
  编一个出来只会让「这个月谁跑得多」变成假数据。
- **调度器不占人的额度。** 规则的执行算规则自己的，不影响「alice 今天还能跑几次」。

### 35.9 踩坑

65. **一个字段两种语义，早晚会被其中一种用法坑到。** `triggeredBy` 同时当「流程」和「人」用了三个章节，
    直到定时执行把流程名写进去，自审检查才暴露出来：它比的是一个永远不相等的字符串。
    **凡是「谁」和「怎么」这类正交信息，一开始就该两个字段。**
66. **老数据补默认值时，空串比 `unknown` 更危险。** 空串是一个合法的、看起来正常的值，
    它会让「匿名」这件事在统计里无声地聚成一类；`unknown` 一眼就能看出是历史数据。
67. **兼容路径要写成白名单，不是黑名单。** 「除了 ui/cli 都当人名」看着更省事，
    但下一个新增的流程名（比如 `webhook`）就会自动变成一个「人」。白名单漏一个的代价是回落到 anonymous，
    黑名单漏一个的代价是凭空多出一批假用户。
68. **配额提示必须带变量名和当前值。** `quota exceeded` 这种提示等于没提示：
    运维看到它的第一反应是去读源码。写清楚「谁、几个、上限多少、改哪个变量」，一次就够。

## 36. 分片放置：按容量分，不按台数轮

### 36.1 问题：轮转假设所有机器一样强

到第 35 章为止，分片下发只有一行：

```go
target := agents[i%len(agents)]
```

四台机器、八个分片，每台两个。看着很公平——直到四台机器不是一样的东西：
4 核的机器分到和 32 核一样多的 VU，它会先饱和。

后果不只是「慢一点」：

- 弱机的 p95 先翘起来，聚合时取的是**所有分片合起来的** p95，一条被拖长的尾巴把整次执行判成不达标；
- 报告写「p95 超标 40%」，任何人第一反应都是「被测系统有性能问题」，
  而真正的原因是压测机自己先跪了；
- 换台机器再跑一次，数字又变了——同一份场景、同一份代码，结论不可复现。

这类事故最难查的地方在于**指标本身没有撒谎**：它确实是 3.4 秒，只是这 3.4 秒里有一半是压测机排队。

### 36.2 容量从哪来

每台机器的容量按三级取值，先到先得：

| 顺序 | 来源 | 说明 |
| --- | --- | --- |
| 1 | `MaxVU` | Agent 启动时 `-max-vu` 显式声明，运维知道这台机器还能干别的活 |
| 2 | `CPUCores × 40` | 没声明时按核数估。40 是 k6 跑 HTTP 压测的经验值，单核能顶 40 个常驻 VU |
| 3 | 200 | 连核数都没上报（老 Agent）时给个保守值，不至于除零 |

为什么 `-max-vu` 优先于核数：压测机常常不是独占的。一台 32 核的机器上还跑着构建和数据库，
它真正能给压测的可能是 200 VU 而不是 1280。核数是硬件的上限，`-max-vu` 是运维的判断，
后者更接近事实。

### 36.3 算法：放到「放上去之后负载率最低」的机器

```
按 VU 降序排列分片
for 每个分片:
    选一台机器 m，使 (assigned[m] + v) / cap[m] 最小
    平手时选已分配 VU 更少的（避免小分片全落在一台上）
    落上去
```

三个版本才写对，每一步的错法都值得记下来：

**第一版：剩余容量最大。** 100 和 400 两台机器，四个 10 VU 的分片——

```
分片1 -> 400（剩 390）
分片2 -> 400（剩 380）
分片3 -> 400（剩 370）
分片4 -> 400（剩 360）
结果 [1 1 1 1]？不，是 [0 4]。弱机一个都没拿到。
```

剩余容量最大永远偏爱最大的机器：它剩 390 时仍然比 100 大。这个贪心根本不收敛到均衡。

**第二版：当前负载率最低。** 初始所有机器负载率都是 0，第一片全是平手，
平手规则一退化成「按列表顺序」，最大的分片就落进了最弱的机器——刚好是反的。

**第三版：放上去之后的负载率。** 比较 `(assigned+v)/cap`，用交叉相乘避免浮点：

```go
if (assigned[i]+v)*caps[best] < (assigned[best]+v)*caps[i] {
    best = i
}
```

这才既照顾了「谁更空」，又照顾了「这一片有多大」。`TestPlaceProportionalToCapacity`
断言 100:400 的两台机器上 10 个等大分片得到 2:8；`TestPlaceBigShardFirst` 断言
一个 100 VU 的大分片不会被塞进 100 容量的机器。

**容量不够不拒绝。** 想跑 500 VU 而平台只有 400 的容量时，仍然照跑——把负载压上去，
让用户看到「弱机会先饱和」这个事实，比在 API 层回一个 400 有用得多。但会打一条 Warn：

```
level=WARN msg="placement over capacity" want_vus=8 capacity_vus=6
  hint=加机器或减小负载，否则弱机会先饱和、数字偏低
```

摘要里过载的机器带 `!`：

```
placement="weak=1/2VU strong=3/6VU!"
```

### 36.4 容量要在每次执行前刷

`-agents` 是静态列表，里面只有地址。容量存在 `agent` 表里，是 Agent 心跳上报的。
控制面启动时 Agent 可能还没上线，所以不能在启动时读一次就完：

```go
orch.SetAgentResolver(func(ctx context.Context, base []engine.AgentTarget) []engine.AgentTarget {
    registered, _ := st.ListAgents(ctx)
    // 只填空：静态配置里写了的以配置为准，运维显式覆盖优先
})
```

「只填空」这条很关键。`-agents` 里已经写了 `CPUCores` 的是运维在说话，
库里那份是 Agent 自报；运维既然手动写了，就以他为准。

### 36.5 `-agents` 支持 id=url

容量按 Agent 的 `-id` 存在库里，而 url 里的 `host:port` 跟 `-id` 通常不是一回事：
Agent 可以 `-id web-01` 却监听 `:19090`。原来 `parseAgents` 拿 `u.Host` 当 ID，
和库里对不上，容量永远取不到，放置就退化成「按核数估」——所有机器看起来都一样强，
又回到了轮转。

现在两种写法都认：

```bash
-agents "web-01=http://10.0.0.11:19090,web-02=http://10.0.0.12:19090"
-agents "http://10.0.0.11:19090"       # 老写法：ID 取 host
```

判据是「等号左边不含 `/`」——`http://a/path?x=1` 里的等号属于 URL，不属于分隔符。

### 36.6 顺带修掉：0 VU 的分片

按容量放置一上线就撞到一个更早就存在的坑。2 个 VU 的场景填了 `shards: 4`：
`2/4 = 0`，有两个分片分到 0 个 VU，k6 直接拒绝启动——

```
level=error msg="There were problems with the specified script configuration:
  - scenario main has configuration errors: the number of VUs must be more than 0"
exit status 104
```

整次执行判 `failed`。发起人只是多填了个数字，却得到一次「压测失败」，
而且错误信息只有一个 `exit status 104`——104 是脚本配置错、106 才是端口被占，
不查手册谁也看不出来。

两处一起改：

1. **分片数夹在 VU 数以内**（`clampShards`）。2 个 VU 最多切 2 片，打一条 Warn
   说明想要几片、实际几片。这不是失败，是「切不出更多了」。
2. **失败信息带上 k6 的 stderr 末行**（`startFailText`）。分片起不来时
   `run.error` 从 `exit status 104` 变成：

```
remote shard shd_1166d3d8 failed to start: exit status 104:
  - scenario main has configuration errors: the number of VUs must be more than 0
```

300 字节截断，压成一行——这一列会进列表页，多行会把表格撑开。

### 36.7 实测

两台 Agent 跑在同一台机器上，`weak -max-vu 100`、`strong -max-vu 300`，
8 VU 的场景切 4 片：

```
run=run_3f0ce3ea7fcb4f31 vus=8
status=completed
seq=0 agent=strong target=2 VUs status=passed
seq=1 agent=strong target=2 VUs status=passed
seq=2 agent=weak   target=2 VUs status=passed
seq=3 agent=strong target=2 VUs status=passed
level=INFO msg="shards placed" shards=4 placement="weak=1/2VU strong=3/6VU"
```

1:3，正是容量的比例。执行详情页的分片表新增「压测机」一列，
不用翻日志就能看出哪个分片落在哪台机器上（`docs/assets/ui-placement.png`）。

把两台机器的 `-max-vu` 改成 2 和 4，容量 6 装 8 VU：

```
placement="weak=1/2VU strong=3/6VU!"
level=WARN msg="placement over capacity" want_vus=8 capacity_vus=6
```

2 VU 硬要 4 片：

```
level=WARN msg="shards clamped" want_shards=4 got_shards=2 vus=2 max_shards=8
status=completed  shards=2
```

### 36.8 边界

- **只按 VU 分，不看带宽和连接数。** 一个 8 核机器压 2KB 响应和一个 8 核机器压 2MB 响应，
  能顶的 VU 不是一个数量级。带宽维度的容量估算在 `EstimateCapacity` 里有，但没接进放置。
- **内存不参与。** 大量 VU 的 k6 进程内存占用很可观，一台机器 VU 塞太多会 OOM，
  现象是分片莫名消失。现在的做法是 `-max-vu` 里已经留了余量。
- **不做亲和。** 分片之间不共享状态，所以不需要「同一场景的分片放同一台」这种约束。
  真要做，得先有「分片间通信」这个前提。
- **放置是一次性的。** 执行中途加机器不会重新分配——中途搬分片等于重启压测，
  数字会断成两截。

### 36.9 踩坑

69. **贪心要看「做完之后」的状态，不是「现在」的状态。** 「剩余容量最大」和「当前负载率最低」
    都是看现在，一个偏爱大机器、一个在初始全零时退化成按顺序。只有「放上去之后的负载率」
    才同时包含「这台多空」和「这片多大」两个信息。
70. **平手规则不是细节，是正确性的一部分。** 第二版算法的失败完全发生在初始状态：
    所有机器负载率都是 0，谁先谁后决定了最大的分片去哪。平手必须有确定的、有意义的判据。
71. **测试要能抓到「比例」而不只是「跑通」。** 第一版算法在「每片都有落点」「不越界」
    这些断言下全绿，只有断言 1:3 比例的那个测试红了。均衡类算法的测试，
    断言必须落在分配比例上。
72. **配置错误和压测失败必须分开报。** 0 VU 的分片不是「系统慢」，是「参数不自洽」。
    两者都变成 `failed` 的时候，失败率这个指标就开始骗人了。
73. **同一台机器跑两个 Agent 会抢端口。** 两个 Agent 都从 6565 起分配 k6 控制端口，
    第三个分片起来时撞上对方，k6 以 106 退出（不是 104）。`-port-base` 就是为了这个：
    本地复现集群行为时，两台 Agent 用 6600 / 6800。

## 37. 按项目配额：一个人没超，一个项目超了

### 37.1 问题：配额盯的是人，超支发生在项目上

第 35 章加了按人配额：每人最多同时跑 1 个。逻辑上无懈可击——直到出现这样的现场：

```
09:31  alice 起 checkout 的压测   她的 1/1
09:32  bob   起 checkout 的压测   他的 1/1
09:33  carol 起 checkout 的压测   她的 1/1
09:34  dave  起 checkout 的压测   他的 1/1
```

四个人，谁都没超自己的额度，全局 10 个也没满。但 checkout 这套环境上同时压着 4 份流量，
被测服务被打挂，四个人各自的报告全是红的，然后一起去找「系统为什么这么慢」。

按人配额管不住这件事，因为它数的是「谁」，而事故的量纲是「哪套系统」。
真正的约束是：**一套环境同时只能被一个执行压**——再多，量出来的就不是它的性能了。

### 37.2 项目从哪来：场景，不是请求头

`scenario` 表本来就有 `project_id`（第 17 章加的内置默认 `default`），一直没有下游消费者。
这一章把它接到执行和配额上，规则只有一条：

> 执行的项目归属，由**场景**决定，发起时抄一份到 `test_run.project_id`。

为什么不让客户端用 `X-K6P-Project` 头指定：

- 头是发起人自己写的。写 `projectId: payment` 就能把 500 VU 记到支付团队头上，
  账单和配额都错位，且事后查不出来——数据本身是「一致」的；
- 抄一份而不是每次 join 场景：场景可以被改名、改项目，历史执行必须留在它发生时的项目里。
  配额看的是历史事实，不是当下的配置。

所以 `X-K6P-Project` 只做一件事：**读**。控制台切项目后，`GET /api/v1/policy` 回显该项目
的用量（`projectUsage`），发起执行时这个头被完全忽略。

```go
// internal/api/handlers.go
project := defaultStr(sc.ProjectID, "default")
run := store.Run{ ..., ProjectID: project }   // 不读 resolveProject(r)
```

这条在 e2e 里是硬断言：拿 `X-K6P-Project: checkout` 去跑 `search` 的场景，
落库仍然是 `search`、配额也按 `search` 算。

### 37.3 存储：一列两个统计，和一个老库的坑

```sql
ALTER TABLE test_run ADD COLUMN project_id TEXT NOT NULL DEFAULT 'default';
CREATE INDEX idx_run_project ON test_run(project_id, status);
```

`DEFAULT 'default'` 不是装饰：历史执行全部落到 `default` 项目，不会出现一堆 NULL 让
`COUNT(*) WHERE project_id = ?` 静默漏掉它们。

**坑在索引上。** 第一版把 `CREATE INDEX` 和建表语句写在一起（schema 串），结果老库直接红：

```
no such column: project_id
```

原因是 `migrate` 的顺序：先跑 schema 串（`CREATE TABLE IF NOT EXISTS` 对已存在的表什么都不做，
但后面的 `CREATE INDEX` 会真的执行），此时列还没补上。`TestActorColumnOnOldDB` 用的是
「有 actor、没有 project_id」的旧 schema，一跑就炸。

修法：schema 串只放表；补列在 `migrate` 里；**索引建在所有补列之后**：

```go
// 补完列之后
for _, q := range late {
    db.Exec(q)   // CREATE INDEX idx_run_project ...
}
```

顺序依赖不能靠注释约定，得让代码结构强制它——`late` 切片的存在本身就是那句注释。

两个统计：

| 函数 | 用途 | 实现 |
| --- | --- | --- |
| `CountActiveRunsByProject` | 同时跑着几个 | `WHERE project_id = ? AND status IN (非终态)` |
| `CountRunsSinceByProject` | 今天开了几次 | 取 `created_at` 在 Go 侧比时间 |

第二个不在 SQL 里比时间，是因为 `created_at` 存的是 RFC3339 字符串，SQLite 的字符串比较
只对同格式同精度可靠；「今天」的边界是本地时区算出来的，交给 Go 更清楚。

### 37.4 判定顺序：全局 → 项目 → 按人

```go
if l.MaxActive > 0 && u.Active >= l.MaxActive { ... }              // 全局
if project != "" && l.MaxActivePerProject > 0 && ... { ... }        // 项目
if l.MaxActivePerUser > 0 && ... { ... }                            // 按人
```

顺序不是随意的。配额拒绝的文案是给人看的，「为什么不行」必须指向真正稀缺的那个资源：

- 全局满了 → 「平台额度用完了，等一个跑完」——这时候说「你今天跑了 1 个」毫无帮助；
- 项目满了 → 「项目 checkout 已经有 1 个执行在跑（项目上限 1）…或调大 `K6P_MAX_ACTIVE_RUNS_PER_PROJECT`」；
- 按人满了 → 「你已经有 1 个在跑…或调大 `K6P_MAX_ACTIVE_RUNS_PER_USER`」。

反过来的顺序会给出「你的额度满了」这种错误指向，然后人去找管理员要更高的个人额度，
而真正卡住他的是项目。**文案错误比没有文案更贵**，它会把人送去修错的东西。

`project == ""` 时两条项目规则整段跳过：空项目名不是「一个叫空的租户」，
它是「这次执行不属于任何项目」，拿它去数会把这些执行聚成一个隐形的巨型项目。

### 37.5 接口与控制台

```
POST /api/v1/scenarios  {name, spec, projectId?}     // 缺省 default；更新时非空才覆盖
POST /api/v1/runs       {scenarioId, shards}         // 项目从场景继承，忽略 X-K6P-Project
GET  /api/v1/policy     X-K6P-Project: checkout      // 只读回显
```

`policy` 多出三个字段：

```json
{"quota": {"perProject": true, "project": "checkout",
           "projectUsage": {"active": 1, "maxActive": 1, "today": 1, "maxDaily": 0}}}
```

`perProject` 单独给一个布尔，是因为 0 有两个意思——「不限」和「没配」。
`maxActive: 0` 只有在 `perProject: false` 时才是「不限」，前端要靠这个标记决定画不画这张卡。

控制台：

- 顶栏「未选项目」按钮（`localStorage.k6p.project`），点一下 prompt 改名，`api()` 自动带
  `X-K6P-Project`——切项目不用刷页面；
- 场景编辑器的「项目」输入，默认 `default`，POST/PUT 都带上；
- 概览配额卡在 `perProject && project` 时多两行「项目 checkout 进行中 0/1」「项目 checkout 今日 x/y」；
- 执行详情页标题下 `run_xxx · 项目 checkout · bob`——翻旧报告时不用回查场景才知道这是哪套环境的数。

### 37.6 实测

`K6P_MAX_ACTIVE_RUNS=10 K6P_MAX_ACTIVE_RUNS_PER_PROJECT=1`，两个场景分属 checkout 与 search：

```
checkout scn=scn_4806a2d2ebec4d65 project=checkout
search   scn=scn_22d25ffed74b7432 project=search

bob  在 checkout  201  project=checkout actor=bob
alice 在 checkout 429  项目 checkout 已经有 1 个执行在跑（项目上限 1），等一个跑完再发起；
                       或调大 K6P_MAX_ACTIVE_RUNS_PER_PROJECT
alice 在 search   201  project=search
```

alice 被挡的那一次，她自己的额度是 0/1——全局 10 个也空着 9 个。挡下她的只有项目这一条。

`GET /policy`（`X-K6P-Project: checkout`）：

```json
{"perProject": true, "project": "checkout",
 "projectUsage": {"active": 1, "maxActive": 1, "today": 1, "maxDaily": 0}}
```

执行页（`docs/assets/ui-project.png`）标题下直接写着 `run_c10621678579620d · 项目 checkout · bob`。

### 37.7 边界

- **项目不是一个独立的表。** 没有「项目」实体，没有成员、没有配额继承，`project_id` 只是个
  字符串标签。真要做多租户（项目隔离的可见性、按项目的存储配额），得先有 `project` 表和
  场景/执行的外键，那是另一章。
- **配额是同时数，不是分时让。** 没有排队：「项目满了等 30 秒再试」全靠人。
  排队需要调度器持有请求，而现在 `POST /runs` 是同步返回 201 的。
- **日配额按自然日重置，没有滚动窗口。** 23:59 和 00:01 各跑满一次，等于两分钟内跑了 2 倍。
  `MaxDailyPerProject` 默认 0（不限），真开着用的时候要注意这个边界。
- **跨项目不共享机器预算。** 放置（第 36 章）只看 VU 与容量，不知道「这几片属于 checkout」，
  所以两个项目可以同时把同一批 Agent 占满——项目配额限的是执行数，不是资源占用。

### 37.8 踩坑

74. **老库上新列，索引不能和新列一起写在建表串里。** `CREATE TABLE IF NOT EXISTS` 对已存在的表
    是空操作，但同一串里的 `CREATE INDEX` 会真的执行——列还没补，索引先炸。补列、补索引、
    补默认值必须按顺序排好，且由代码结构（`late` 切片）强制，不靠人记。
75. **配额判定的顺序是文案的一部分。** 先查全局还是先查项目，决定了 429 里说的是哪个资源。
    顺序错了不报错、不崩，只是把人指去修错的东西——这类 bug 只有读日志的人才能发现。
76. **归属字段一律由服务端从可信来源推导。** 项目从场景继承，不从请求头取。请求头能改的不只是
    显示，是配额账本：把它记到别人项目上，等于用别人的额度压自己的系统。
77. **「不限」和「没配」必须是两个状态。** `0` 同时表示两者时，前端只能猜，猜错就是把
    「不限」画成「已满 0/0」。加一个 `perProject` 布尔比让 UI 去推断便宜得多。
78. **零宽字符能活过 `node --check`。** 写 `项目` 时混进一个 U+200B（零宽空格），JS 字符串合法、
    页面看着一模一样、grep `项目` 也找不到它。定位方式是遍历字符找 `\u200b`。
    写中文串之后跑一次「非常见字符扫描」比肉眼可靠。

## 38. 放置看带宽与内存：VU 不是唯一的预算

### 38.1 问题：VU 一样多，瓶颈换了地方

第 36 章把放置从「轮转」改成了「按 VU 容量分」。它解决的是「机器强弱不一」，前提却还是
「VU 是唯一的稀缺资源」。同一个 8 VU 的场景，压两种接口：

```
GET /healthz    响应 200 字节     8 VU 在 4 核机器上轻松跑满
GET /video.mp4  响应 200 KB       同一台机器同样 8 VU，网卡先到顶
```

第二种情况下，压测机的 p95 里有一半是排队发不出去的字节。报告上依然写「p95 超标」，
而 CPU 可能全程 20%。**同一份 VU 数量，代表两种完全不同的资源需求**——
用一个数字概括它，注定在另一头出错。

内存同理：一台 16 核 32GB 的机器能带 4800 VU 吗？CPU 也许，内存不行。
k6 一个 VU 大约 2~4MB（脚本、连接、缓冲），4800 VU 就是 10~20GB，
再加上系统与别的进程，机器会开始换页，然后某个分片被 OOM killer 干掉。
现象是「这次执行少了一片」，报告上什么都不说。

### 38.2 三维容量

一台机器的容量从一个数字变成三个：

| 维度 | 容量 | 来源 |
| --- | --- | --- |
| VU | `-max-vu` → 核数×40 → 200 | 第 36 章的口径，不变 |
| 带宽 | `NetMbps × 125000 × 60%` 字节/秒 | Agent 的 `-net-mbps`，默认 1000 |
| 内存 | `MemMB × 80%` | Agent 探测（或 `-max-mem-mb` 显式声明） |

两个百分比来自同一件事：**机器不是只跑压测**。网卡留 40% 给重传、ACK、同机的别的服务；
内存留 20% 给系统与 OS cache。这两个数字是保守的，宁可低估容量（少放一片），
也不要高估（放上去之后才发现装不下）。

`MemMB` 探测：Linux 读 `/proc/meminfo` 的 `MemTotal`，Windows 走 `GlobalMemoryStatusEx`，
其它平台返回 0。用总量而不是 `MemAvailable`，因为可用量会随负载漂移，
同一台机器的容量每次都不一样的放置是不可复现的。

**未知返回 0，而不是 0 容量。** 这是本节最容易写错的地方：
老 Agent 不上报内存时，如果按「容量 0」处理，每一片都会被判成过载、每台机器都不能放。
0 的语义是「这个维度不参与判定」，代码里所有用到它的地方都要先判 `> 0`。

### 38.3 需求侧：一个 VU 要花多少

放置要比较「需求 vs 容量」，所以还得知道一个 VU 要吃多少带宽、多少内存：

```go
type Demand struct {
    BytesPerSecPerVU float64
    MemMBPerVU       float64
}
```

估算链（准 → 糙）：

1. **每 VU 的 RPS**：arrival-rate 场景有显式 rate，`TotalRPS / TotalVUs` 直接算；
   constant-vus 没有 rate，只能按 1 次/秒假设（也可由 `thinkTime` 反推）。
2. **响应体大小**：发起前不知道，默认 10KB（和 `EstimateCapacity` 同一个口径），
   用 `K6P_PLACE_RESP_KB` 覆盖。压视频、压下载的场景必须覆盖，
   否则需求被低估一百倍，放置等于没做。
3. **每 VU 内存**：默认 3MB，`K6P_PLACE_MEM_PER_VU_MB` 可改。

字节数乘 2：请求头出去一次、响应体回来一次。带宽是全双工的，但交换机与网卡常常
是半双工计数，按双向算更安全。

### 38.4 算法：最紧那一维（dominant resource）

```
按 VU 降序
for 每个分片:
    对每台机器算「放上去之后」三个维度各自的占用率
    取这三个数的最大值 = 这台机器的紧度
    选紧度最小的那台
```

为什么不是三维加权平均——这是本节的核心。两台机器，各跑着一部分分片，
现在要放第三个分片（需要 VU 5 + 带宽 40MB/s）：

```
机器 A：VU 10/1000(1%)，  带宽 950/1000(95%)
机器 B：VU 60/100(60%)，   带宽 10/100(10%)

放上去之后：
  A：VU 15/1000 = 1.5%，带宽 990/1000 = 99%
  B：VU 65/100  = 65%， 带宽 50/100  = 50%

加权平均：A 50.25%，B 57.5%   → 选 A
最紧一维：A 99%，   B 65%     → 选 B
```

平均分把「网卡已经 95%、再放就爆」的 A 算成「还有一半余量」：
95% 的网卡和 1% 的 CPU 平均一下，看起来还很闲。于是第三片压给 A，它的带宽到 99%，
下一片就是 103%，A 上的 p95 立刻翘起来——而 CPU 依然闲得要命。

一台机器能承受多少，由它最缺的那样东西决定。这是木桶效应，不是平均数。

比较用 `math.Max` 取紧度、再用 `1e-12` 的容差判平手，平手时选已分配 VU 更少的
（避免小分片全堆在一台）。这里没有用第 36 章的交叉相乘：
三个维度单位不同（VU、字节、MB），交叉相乘要求同分母，只能退到浮点；
`1e-12` 的容差足够吃掉 `(0.1+0.2)` 级别的误差，而容量都是整数来源，不会在临界点上抖。

### 38.5 日志：摘要说「谁紧」，明细说「紧在哪」

```
level=INFO msg="shards placed" shards=4 placement="narrow=1/2VU wide=3/6VU"
level=INFO msg="placement detail" detail="narrow=2VU vu=25% net=55% mem=0%; wide=6VU vu=75% net=3% mem=0%"
```

摘要保持第 36 章的格式（`id=片数/VU数`），只在任一维度超容量时打 `!`；
明细逐维给占用率。为什么分成两条：摘要每天有人扫，越短越好；
明细只在「为什么这么分」被问起时才需要，而那时候要的是具体百分比。

三个维度装不下时，告警按维度各报一条：

```
level=WARN msg="placement over capacity" dimension=net want=327680000 capacity=76500000
```

`dimension=net` 是关键信息：加 CPU 没用，得加网卡或换机器。
VU 那一条额外保留了 `want_vus` / `capacity_vus` 两个老字段名——有人的告警规则是按它们配的，
改名等于静默关掉别人的告警。

### 38.6 实测

两个 Agent，`-max-vu 8` 一样，网卡 20Mbps 与 1Gbps，压 200KB 的响应（`K6P_PLACE_RESP_KB=200`）：

```
seq=0 agent=wide   seq=1 agent=wide   seq=2 agent=narrow   seq=3 agent=wide
placement="narrow=1/2VU wide=3/6VU"
detail="narrow=2VU vu=25% net=55% mem=0%; wide=6VU vu=75% net=3% mem=0%"
per_vu_bytes=409600
```

只看 VU 会是 2:2；算上带宽是 1:3。执行页的分片表直接写着哪片落在 `narrow`（`docs/assets/ui-net.png`）。

把响应体按 20MB 估（`K6P_PLACE_RESP_KB=20000`），两条网卡都装不下：

```
placement="wide=4/8VU!"
detail="wide=8VU vu=100% net=437% mem=0%"
level=WARN msg="placement over capacity" dimension=net want=327680000 capacity=76500000
```

带宽 437% 的时候 VU 才 100%——如果只看 VU，这次执行「刚好跑满」，看起来很健康。

### 38.7 边界

- **需求是估的，不是量的。** 响应体大小靠默认值或环境变量，每 VU 的 RPS 靠假设。
  估低了就把机器压过载，估高了就浪费机器。真正的解法是拿同一场景上一次执行的实测
  （RPS、`data_received`）回填，那是下一步。
- **内存模型是线性的。** 实际 k6 的每 VU 内存会随脚本复杂度、连接数、响应体大小变化，
  不是常数。用它来判断「这台机器会不会 OOM」只能算粗筛。
- **不看连接数。** 短连接场景真正的瓶颈是 TIME_WAIT 端口（`EstimateCapacity` 里算了），
  放置没算——一次 5 分钟的执行不会把 28000 个端口用光，soak 会。
- **放置是一次性的。** 执行中途网卡打满不会重新分配，也不会自动降载。
  这是有意的：中途搬分片等于重启压测，曲线会断成两截。
- **`K6P_PLACE_RESP_KB` 是全局的。** 一个进程只有一套需求参数，
  同时跑「小 JSON 接口」和「大文件下载」两类场景时，总有一边估错。

### 38.8 踩坑

79. **「未知」不能当 0 用。** 老 Agent 不上报内存，如果按容量 0 参与判定，每台机器都装不下
    任何东西，整个放置退化成「全塞第一台」——而且日志里全是过载告警，看起来像集群坏了。
    未知维度的语义必须是「不参与」，代码里每个用到容量的地方都要先判 `> 0`。
80. **平均值会把打满的维度藏起来。** 三维加权平均在「网卡 99%、CPU 1%」时给出 50% 的余量，
    然后继续往这台机器上放分片。能承受多少由最紧的那一维决定，这是木桶，不是平均数。
81. **容量探测要用不变量。** 内存用 `MemTotal` 而不是 `MemAvailable`：后者随负载变化，
    同一台机器两次放置结果不同，问题无法复现。硬件的属性才是稳定的输入。
82. **老字段名是别人的告警规则。** 把 `want_vus` 改成 `want` 看起来更整齐，
    但线上按 `want_vus` 配的告警会静默失效——不报错、不告警，只是从此不再触发。
    加字段可以，改名要当成破坏性变更。
83. **需求参数做成全局开关，就会在混合负载下出错。** `K6P_PLACE_RESP_KB` 解决了「大响应场景
    估错」的问题，但它同时作用于所有场景：小接口和大下载一起跑时，总有一边不准。
    正确的形态是把期望响应体写进场景（`expect`），这里只是临时手段。


## 39. 项目实体：从字符串到一个能查的对象

### 39.1 一个问题：拼错一个字母，就凭空多一个项目

按项目配额（§37）上线后，`projectId` 还是场景上的一个字符串。它带来两个具体的麻烦。

第一，**没有地方能看**。有人问「checkout 这套系统现在有几个场景、今天跑了几次」，
答案是去 `scenario` 表和 `test_run` 表里 `SELECT ... WHERE project_id = 'checkout'`——
这是给写代码的人的回答，不是给用平台的人的回答。

第二，**拼错不报错**。`checkuot` 和 `checkout` 是两个项目，各自有自己的配额计数，
各自为战。没有人会发现，因为「项目」根本不是一个能列出来的东西。

所以这一步做的不是权限，是**目录**：项目变成一个能被列出、能改名、能统计、
并且不许被随意删掉的对象。

### 39.2 数据模型

```sql
CREATE TABLE IF NOT EXISTS project (
  id          TEXT PRIMARY KEY,
  name        TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  created_at  TEXT NOT NULL,
  updated_at  TEXT NOT NULL
);
```

三列就够：`id` 是引用键（场景、执行的 `project_id` 指向它），`name` 是给人看的，
`description` 是备注。没有 `owner`、没有 `members`——那需要账号体系，
现在硬塞一个 `owner` 字段只会变成又一个谎言。

`default` 是特殊的一条：所有没填项目的场景与执行都落在它名下，它排在
列表最前（`ORDER BY (id = 'default') DESC, created_at`），并且**不许删**。

### 39.3 自动登记：先有数据，再有目录

项目是**被引用**的标签，不是必须先建的前置条件。所以场景第一次写
`projectId: "checkout"` 时，服务端先 `EnsureProject("checkout")`：

```go
INSERT INTO project (id, name, description, created_at, updated_at)
VALUES (?,?,?,?,?)
ON CONFLICT(id) DO NOTHING
```

`ON CONFLICT DO NOTHING` 是关键——场景可以反复保存，执行可以反复发起，
每次都要调它，它必须幂等且不覆盖已经改过的名字。名字先用 id 顶上，
之后再改。

反过来，如果首次引用报错「项目不存在，请先创建」，结果可以预见：
大家为了跑一次压测，先去建项目、随便起个名，然后项目页里躺着一堆 `test1`。
**门槛要放在「谁来看」上，不能放在「谁来跑」上。**

server 启动时还会额外确保 `default` 存在一次。它不进 `EnsureProject` 的调用链，
因为 `default` 不该依赖「恰好有人跑过一次空的场景」。

### 39.4 只删空项目

```
DELETE /api/v1/projects/{id}
→ 409 {"error":"项目 search 还有 1 个场景、1 条执行，先清空再删"}
```

为什么要拦：场景上的 `projectId` 是字符串，不是外键。删掉目录里的一条，
场景还写着那个 id，下一次它被保存或被执行时 `EnsureProject` 又把它建回来。
**删了等于没删，还多了一段没人知道的历史。** 要么先把引用清掉（改场景的项目，
或者删掉那些场景），要么这个项目就该在。

`default` 单独拦：它不是「一个项目」，是「没有项目」的那个兜底位置。

id 的字符集也在这里收紧：字母、数字、`-` `_` `.`，最长 64。
理由是它会出现在 URL 里、日志里、以及告警文案里——
「项目 check out 已经有 1 个执行在跑」这种句子读不通。

### 39.5 用量视图：一行看懂一个项目

列表返回的不只是三列，每个项目还带五个数：

| 字段 | 含义 | 来源 |
| --- | --- | --- |
| `scenarios` | 这个项目下有几个场景 | `COUNT(*) FROM scenario WHERE project_id = ?` |
| `runs` | 一共跑过多少次（含历史） | `COUNT(*) FROM test_run WHERE project_id = ?` |
| `active` | 现在有几次在跑 | `CountActiveRunsByProject` |
| `today` | 今天发起了几次 | `CountRunsSinceByProject(当天零点)` |
| `maxActive` / `maxDaily` | 配额上限，0 表示不限 | `quota.Limits` |

`today` 用**自然日零点**，不是「最近 24 小时」。这和日配额同一个口径——
否则页面上显示「今天 3 次」，实际配额算的是「最近 24 小时 3 次」，
两个数字对不上时没人能解释清楚。

`maxActive` / `maxDaily` 一起返回，前端才能画出「进行中 1/2」而不是「进行中 1」。
「1」和「1/2」是两种完全不同的信息：前者是现状，后者是**还剩多少**。
`underQuota` 是给前端的一个布尔：两条上限都为 0 时不该画成「0/0」，
那看起来像是额度用光了。

### 39.6 控制台

控制台多了「项目」一页，紧跟在「执行」后面（图 39-1）。

![项目页](assets/ui-projects.png)

图 39-1 项目页：三行项目，`default` 在最前；`checkout` 3 个场景、跑过 5 次、
今天 5 次、进行中 1/2、日配额 5/20

每行四个动作：

- **切到**：把这个项目写进 `localStorage` 的 `k6p.project`，
  之后所有请求带 `X-K6P-Project`（§37 里那个只影响 policy 读数的头）。
- **改名**：只改 `name` 与 `description`，不动用量。
- **删除**：只对空项目出现——`default` 那一行根本没有这个按钮。

列表上「当前」标签跟着 `k6p.project` 走，所以看一眼就知道自己现在在哪个项目里发压测。

### 39.7 边界

- **不是权限。** 谁都能改任何人项目的名字，谁都能看所有项目的用量。
  真正的多租户（成员、可见性隔离）需要账号体系，这一步只到「有目录」。
- **删除不级联。** 有引用就拒绝，不做「删项目顺便删场景」——
  一次误点删掉 30 个场景和它们的全部历史，是不可接受的操作。
- **改名不影响历史。** 执行里存的是 `project_id`，不是名字，
  所以改名字之后旧报告里的项目名会跟着变。这是有意的：名字是标签，历史是事实。
- **没有归档。** 项目要么在，要么删。一个跑了两年的项目想「收起来但保留历史」
  目前做不到，只能改名叫 `checkout-已下线`。归档要等 `archived_at` 字段。
- **用量是现查的。** 列表页每个项目四个 `COUNT`。项目数上百时这会变慢，
  到时候要么加索引（`project_id` 上已有），要么做一张按天汇总表。

### 39.8 踩坑

84. **自动登记和「必须先建」是两条路，选错就没人用。** 一开始想的是
    「引用不存在的项目就 400」，理由是数据干净。但场景是天天改的，
    改一次被拦一次，人是会放弃项目的。改成自动登记之后，
    目录里出现的每一条都至少被真实引用过一次——这比「先建后引用」更干净。
85. **`itoa` 这种小工具不要手写。** 为了拼一句「还有 3 个场景、12 条执行」
    写了个十行的 `itoa`，编译过了、测试也过了，然后在 `fmt` 已经在包里的情况下
    偷偷维护第二份整数转字符串的逻辑。用 `fmt.Sprintf`。
86. **`startOfToday()` 这个名字最容易重复实现。** 我在 `api` 包里新写了一个，
    而 `quotaUsage` 里已经有一段 `time.Date(y, m, d, 0, 0, 0, 0, loc)`。
    同一个「今天」在两个地方各算一次，迟早有一天会有人改一处忘一处。
    现在抽成 `todayStart(now)`，两边各自传自己的 `now`。
87. **测试里复用变量名，改错了对象。** `projects_test.go` 里先 `p, _ := GetProject("checkout")`，
    几行后又写 `p.Name = "搜索服务"; UpdateProject(p)` 想验「改名」——改的其实是 checkout。
    测试是红的，但报错只写「update 没落库」，看不出是对象拿错了。
    断言失败信息里带上是哪个 id，是能省下一次调试的最低成本。
88. **删除保护的提示必须报数量。** 「项目还有引用」让人去猜是场景还是执行、
    有几条；「还有 1 个场景、1 条执行」让人知道下一步删什么。
    所有 409 都应该回答「为什么不行」和「怎么办」。


## 40. 需求侧从猜变成量：拿上一场的实测回填

### 40.1 一个具体的错

第 38 章把容量从「VU 个数」扩成「VU / 带宽 / 内存」三维，但需求侧还是估的：

```
每 VU 每秒字节 = 每 VU 的 RPS × 响应体大小 × 2
```

其中 **响应体大小** 是拍的：默认 10KB，要么用 `K6P_PLACE_RESP_KB` 全局覆盖。
压一个返回 200KB 图片的接口时，这个默认值低估了 20 倍——于是「宽网卡」和
「窄网卡」被当成一样用，窄的那台把分片跑成 300% 带宽占用，p95 全线抬高，
报告上写的是「被测系统变慢」。

现场没有一个人会想到「压测机的网卡满了」，因为平台从没说过这句话。

### 40.2 答案已经在库里

一次执行跑完，每个分片的 k6 summary 都落在 `test_run_shard.summary_json` 里，
里面有两个计数器：

- `http_reqs.count` —— 发了多少个请求；
- `data_received.count` —— 收回来多少字节（响应体 + 响应头）。

两者相除就是**每请求字节数**。这不是估算，是刚跑出来的事实：

```go
m.RespBytes = bytes / reqs
m.RPSPerVU  = (reqs / (durMs / 1000)) / float64(vus)
```

时长取**分片里最长的那个**，不是求和：分片是并行的，求和会把 RPS 除以分片数，
算出一个看起来合理、实际小四倍的数。

### 40.3 优先级：显式配置 > 实测 > 默认值

```
K6P_PLACE_RESP_KB 写了?  → 用它（resp=10240B(env)）
否则上一场有实测?        → 用实测（resp=204812B(measured run_4c43a67)）
否则                     → 10KB（resp=10240B(default)）
```

为什么显式配置排在最前：写这个变量的人是在明确表态「我知道这个场景多大」。
如果自动推断盖掉它，那当一次历史执行测错了（比如测的是旧的、返回 404 的接口），
人就再也没有办法把它纠正回来——只能删库。

每 VU 的 RPS 单独排一套顺序：**场景写了 rate 就用 rate**（那是意图，不是猜测），
否则用实测，再否则按 thinkTime 推，最后兜底 1 次/秒。

需求来源会被写进日志的 `source` 字段：

```
INFO placement detail run=run_4c43a67 shards=4 detail="narrow=0VU wide=8VU vu=100% net=367%" 
     per_vu_bytes=34407835 per_vu_mem_mb=3 source="rps=50.10/VU(measured run_5761d88) resp=204812B(measured run_5761d88) mem=3.0MB/VU"
```

出了问题第一件事是看这行：`measured run_xxx` 告诉你它信的是哪一次执行，
`default` 告诉你这次又退回了猜。

### 40.4 只看 completed

`LastCompletedRun` 只找 `status = 'completed'` 的那次。

熔断（`aborted`）的执行不能当基准：它跑的是「负载逐渐升高直到触发熔断」的过程，
末段的 RPS 和字节数是被压坏之前的瞬时值，拿它回填会把下一次的需求高估成异常值。
**基准必须是「一次正常跑完的执行」，不是「最近的那次执行」。**

### 40.5 实测之后反而是一片都不给

同一个场景跑两次，两台机器 VU 容量一样（8）、网卡 20Mbps 和 1Gbps：

| | 需求来源 | 落点 |
| --- | --- | --- |
| 第一场 | `resp=10240B(default)` | `narrow=2/4VU wide=2/4VU`（按 VU 平分） |
| 第二场 | `resp=204812B(measured run_5761d88)` | `narrow=0VU wide=8VU`（窄机一片都不接） |

第二场的数字看着极端，但它是对的：200KB 的响应、实测每 VU 50 个请求/秒，
一个 VU 就要 20MB/s；20Mbps 的网卡连半个 VU 都装不下。
第一场之所以「公平」，是因为它按 10KB 估——**公平地错了**。

这就是回填的价值：不是让放置更聪明，是让它在证据面前承认某台机器不合适。

### 40.6 边界

- **只回填字节与速率，不回填内存。** 每 VU 到底吃多少内存，k6 summary 里没有；
  它和脚本复杂度、连接数、响应体是否被拼接强相关。这一维仍然只能给经验值。
- **同场景才回填。** 跨场景借数据会把「登录接口」的字节数用在「下载接口」上。
  场景改名、复制都会断开这条链——这是有意的：复制出来的新场景本来就该重新量。
- **第一场一定不准。** 冷启动没有历史，只能按默认值估。想让它准，
  先手动跑一次小负载（这一步 `dryrun` 不能替代：空跑不发真实请求，测不到字节数）。
- **历史被清掉就回到猜。** 保留策略（§33）删掉旧执行后，实测来源消失，
  下一场退回默认值。可以接受，但要知道这个因果关系。
- **实测会被异常负载带偏。** 上一次如果只跑了 1 秒、或者被测服务返回了 500 错误页，
  量到的是「错误页多大」。这是「信数据」的代价，目前靠人工看 `source` 里的 run id 追溯。

### 40.7 踩坑

89. **分片时长不能求和。** `testRunDurationMs` 每个分片都有一份，4 个分片各 5 秒，
    求和得 20 秒，于是 RPS 被除以 4——数字看起来只是「偏慢」，不会报错。
    并行的事要用 max，不是 sum。
90. **只看 `http_reqs` 不看 `data_received` 会算出 0 字节。** 有些执行（或老版本 k6 的
    精简 summary）没有 `data_received`，这时候「实测」只剩一半，用它会把带宽需求算成 0，
    然后所有分片都往最弱的机器上放。缺一个数就该整体放弃实测，退回估算。
91. **重启 Agent 会骗过「等 N 台在线」。** e2e 里第三段要换服务端配置，我最初把 Agent 一起重启了，
    `curl /api/v1/agents | jq length == 2` 立刻成立——因为控制面还留着上一轮的心跳记录。
    于是分片被发到已经不存在的进程上，四个分片全 failed，看起来像放置坏了。
    换配置只重启读配置的那一侧；等待条件要配「新的一侧真的收到消息」，不是「长度对了」。
92. **`pkill -f k6p-server` 会杀掉自己。** 命令串里含 `k6p-server`，`-f` 匹配整条命令行，
    连正在跑这条命令的 shell 一起发 SIGTERM。用 `pkill -x`（精确进程名）。
93. **临时目录里的产物会被 `git add -A` 带进去。** 本机直跑 Agent 会在当前目录写
    `k6p-shards/jobs.json`，一次 `git add -A` 就把它提交了。运行产物要么进 `.gitignore`，
    要么别在仓库根目录直跑。

## 41. 采样点先落盘再落库：一层的 WAL

### 41.1 丢点是怎么发生的

采样是常开的：每 2 秒一跳，一跳 4 条序列（RPS / p95 / 错误率 / VU 数）。
这些点在 `watch` 循环里直接 `store.AddSamples` 写进 `run_sample`。

问题不在 SQLite 慢，在**它只有一个写者**。同一个 2 秒里还在发生：
Agent 心跳、执行状态迁移、分片状态更新、审计、定时任务清理。
任意一个拿到写锁，采样这一跳就 `database is locked`，
而代码当时只有一句 `log.Warn("engine: persist client samples")`——
一次执行几十条 Warn，混在几百行日志里，没人会去看。

后果不是「报告算错了」，是**曲线缺了几段**：
timeline 上多个洞、soak 判据（后段比前段慢多少）少几个点、
拐点检测的滑窗里少一跳。这些都不会报错，只会让结论悄悄变松。

### 41.2 为什么多加一层文件

要的是「写下去就不会消失」，而不是「写得更快」。所以把一件事拆成两件：

1. **追加写本机文件**——只依赖本地磁盘，不跟任何写锁竞争，几乎不会失败；
2. **批量落库**——按 5 秒一批，失败就留在文件里，下一个周期接着来。

文件路径 `work/<runID>/samples.wal`，一个执行一个文件，一行一个点（NDJSON）。
放在执行目录里而不是单独的 WAL 目录：执行目录本来就跟着 run 的生命周期走，
清理时一起清掉，不留孤儿。

**为什么不直接开 SQLite 的 WAL 模式？** 因为它解决的是「读写并发」，
解决不了「写写冲突」：单写者的约束还在，忙起来照样 `SQLITE_BUSY`。
而且这是应用层的语义——哪些点不能丢、丢了怎么补，只有平台自己知道。

### 41.3 一条点的一生

```
append(pts)                      ← 采样循环，2 秒一次，只碰本地文件
  └─ 字节偏移不动，返回

flush(ctx, store, runID)         ← 每 5 秒才做一次
  ├─ size = 文件末尾
  ├─ size <= flushed ? 直接返回 0        ← 这批已经落过了
  ├─ seek(flushed) → 读到最后 → 反序列化
  ├─ AddSamples(pts)                     ← 一条事务批量 upsert
  │    └─ 失败：flushed 不动，点还在文件里，5 秒后重来
  └─ 成功：flushed = size；读空则 truncate 清空、flushed 归零
```

记的是**已落库的字节偏移**，不是「已落库的行数」：文件是追加写的，
偏移是唯一不会因为半行、空行、乱序而错位的坐标。
落库用的是 `ON CONFLICT(run_id,series,ts_ms) DO UPDATE`，
所以「同一批点被提交两次」是安全的——重试不需要任何去重逻辑。

5 秒这个间隔是刻意的。采样 2 秒一跳，如果每跳都写库，等于把采样也塞进
「2 秒一次抢写锁」的队列里；5 秒一批则一批 10~12 个点、一次事务写完，
锁冲突窗口小一个数量级。代价是**进程被硬杀时最多丢 5 秒的点**——
而这 5 秒正好由下一节的启动重放补回来。

### 41.4 硬杀之后：启动重放

`kill -9`、OOM、断电，这三种死法都拿不到收尾机会，
最后几个点就停在 `samples.wal` 里。控制面启动时按顺序做两件事：

1. `recover.Run` 把孤儿执行标成 `orphaned`（§22，那是结论层面的恢复）；
2. `engine.ReplaySampleWALs` 扫 `work/*/samples.wal`，把残留的点补进库，然后清空文件。

这一步是幂等的：重复启动、重复重放都不会多出点。
读到写到一半的残行（`{"s":"client.rp` 这种）直接跳过——
半行不该让整个文件作废，更不该让启动失败。

e2e（CI 第 28 步）实测的一次：

| 时点 | 观察值 |
| --- | --- |
| 采样跑 4 秒、`kill -9` 前 | WAL 里 **4 行**（1 跳 × 4 序列）未落库 |
| 硬杀之后 | 文件还在，4 行原地不动 |
| 重启 | 日志 `samples wal replay points=4 runs=1`，文件被清成 0 字节 |
| 重放之后 | `/timeline` **1 个点**（4 条序列 / 4） |
| 正常跑完的一场 | 日志 `samples flushed at finish ... points=9`，WAL 空，timeline 9 个点 |

没有 WAL 的话第一行那 4 行就是「日志里一条 Warn + 曲线少一跳」。

### 41.5 边界

- **WAL 是「不丢」，不是「不重」。** 落库失败期间同一个点会被反复提交，
  靠 upsert 兜住。如果哪天改成 insert-only，这里立刻会炸重复键。
- **不跨机器。** `work` 目录是控制面本地的。多个控制面实例共享一个 DB 时，
  各自的 WAL 只补自己的点；共享同一个 `work` 目录则会互相 truncate，不要这么做。
- **不替代结论恢复。** 重放补的是客户端曲线，不是分片摘要。
  硬杀的执行仍然是 `orphaned`，报告仍然是「推算」——只是推算的输入不再有洞。
- **文件会一直存在。** 清理策略（§33）删的是 `run_sample` 行，不删 `work/<run>/` 目录；
  空的 `samples.wal` 留着无害，但目录本身要由执行目录的清理来管，这是已知的欠账。
- **落库失败只 Warn。** 如果磁盘永久不可写（只读文件系统），WAL 会一直攒着长大，
  目前靠这条 Warn 让人发现，没有上限保护——真要长期跑，应该配磁盘告警。

### 41.6 踩坑

94. **Windows 上以 `O_APPEND` 打开的文件不能 `Truncate`。** 报 `Access is denied`，
    错误还被忽略了：结果是「清空失败 + 偏移归零」，下一次 flush 把整份历史又提交一遍。
    单元测试立刻抓到了（同一个 2 个点被交了两次）。改用显式 `Seek(0, End)` 再写，
    文件不用 `O_APPEND`；并且把 truncate 的返回值当回事——清不掉时偏移留在末尾，不归零。
95. **偏移和清空必须是一对。** 只清空不推偏移 → 重读旧点；只推偏移不清空 → 文件无限长。
    两个动作要么都成功，要么只推偏移。这是「先写代码后写测试」的典型坑：
    测试里那句「读空后应返回 0」直接指出了状态机漏了一格。
96. **采样节拍不要和落库节拍绑在一起。** 最初的实现是「每次 Append 后立刻 Flush」，
    看起来更实时，实际上把 2 秒一次的采样变成了 2 秒一次的 SQLite 事务，
    正是这一章要避免的事情。两个节拍分开，实时性由 SSE 事件负责，
    `/timeline` 落后 5 秒完全可以接受（它是给「已结束的执行」看的）。

### 41.7 测了什么

单测（`internal/engine/samplewal_test.go`）：

- `TestSampleWALSurvivesSinkFailure`：第一次落库必然失败 → 文件不被吃、偏移不推进；
  第二次成功 → 点全到；第三次 → 返回 0（不重复）。
- `TestSampleWALFlushIsIncremental`：追加一批、落一批、再追加，第二批只提交新增的那 1 个点。
- `TestReplaySampleWALs`：模拟「写了 3 跳、一次没落库就被杀」，重启补回 6 个点、清空文件，
  第二次重放返回 0 且库里点数不变（幂等）。
- `TestSampleWALSkipsTornLine`：手写一个尾部残缺的文件，只补回完整的那个点。

e2e（CI 第 28 步「采样点先落盘，再落库」）：真起 k6、真 `kill -9`、真重启，
断言「杀之前 WAL 里压着点 → 杀之后文件还在 → 重启日志有重放 → 文件清空 →
timeline 点数 = 重放点数 / 4」，再跑一场正常的收尾验 flush 干净。

> **事后补记（这一步在 CI 上失败过一次）。** 本地和云主机上跑都过，GitHub 的 runner 上
> 却报「收尾时没有 flush 采样 WAL」。原因是收尾那条日志写成了
> `else if n > 0 { Info(...) }`：20 秒的执行里，5 秒节拍正好在收尾前把点全带走了，
> `n == 0`，日志没打，断言就把「没有任何新点要落」判成了「收尾没执行」。
> `n == 0` 本身是有意义的结论，不该和「没执行」共用一个表现——改成无条件打，
> 一条 `samples flushed at finish run=... points=0` 也照样是证据。

## 42. 改过三次的脚本，得能看见改之前长什么样

### 42.1 三个答不上的问题

一个场景被压了两个月，曲线从 120ms 走到 400ms。复核的时候一定会问：

1. **谁改的？** 现在只有一个 `spec_version` 数字。
2. **改了什么？** 没有任何记录，只能去翻 Git——而脚本是有人直接在控制台里改的。
3. **上周三那次执行，用的到底是哪版脚本？** 执行上记了 `spec_version`，
   但那只是一个数字，对应的内容早被覆盖了。

这三个问题不解决，性能回归永远归不成因：可能是被测系统变慢，也可能是有人
把 50 VU 改成 80 VU、把 p95 门槛从 500 调到 800。

### 42.2 存快照，不存动作

两条路：记「改了什么」（vus 从 50 到 80），或者记「改成什么样了」（整份 spec）。

选后者，理由很硬：

- **动作只有往前，快照可以往回。** 知道「vus 50→80」永远拼不出当时的 `flow`；
  有一份完整快照，想复现随时可以。
- **改了什么叫得出来。** 两份快照算结构化 diff 就是「改了什么」；反过来不成立。
- **和执行对齐。** `test_run.spec_version` 直接对到 `(scenario_id, rev)` 这一行，
  「那次跑的是哪版」变成一次主键查询。

表就三列有用：`scenario_id + rev`（主键）、`spec_json`、`actor / note / created_at`。
`rev` 复用场景自己的 `spec_version`（每次保存 +1），不另起一套编号——
两套编号迟早会错位。

写入在**同一个事务**里：

```go
tx := BeginTx()
UPDATE scenario SET spec_json=?, spec_version=?, ... WHERE id=?   // 0 行 → ErrNotFound
INSERT INTO scenario_revision (scenario_id, rev, spec_json, actor, note, ...)
Commit()
```

快照写失败而场景写成功，就会出现「改过的脚本没有历史」——这正是本章要消灭的状态，
所以不能分两次写。

### 42.3 diff 怎么算

不为每个字段写规则，而是**摊平成「叶子路径 → 值」再比**：

```
load.vus                50 → 80
flow[0].path            "/api/orders" → "/api/v2/orders"
flow[0].checks[1].expr  新增  "body.length > 0"
```

好处是模型加字段、`checks` 里加一条断言、`flow` 里加一个步骤，都会自然出现，
不用改 diff。代价是「移动一项」会显示成一组 removed + added——对压测脚本够用，
脚本里本来也没有顺序无关的集合。

三个细节：

- **空数组 / 空对象留一个叶子。** 否则「把 flow 清空」会显示成「什么都没改」。
- **稳定排序。** 按路径字典序，同一对快照比一百次，输出都一样；不然 UI 上顺序会跳。
- **值用 JSON 文本。** `"5s"` 带引号、`800` 不带，人和网页都能直接读；
  不用为每种类型写格式化。

### 42.4 列表给摘要，点开给全文

`GET /api/v1/scenarios/{id}/revisions` 只回 `rev / actor / note / createdAt / summary`，
`summary` 形如「改了 3 处（flow 1、load 1、slo 1）」。**不带 spec 正文**：
一个改过 200 次的场景，列表里塞 200 份脚本既没人看，也把响应撑到几百 KB。

想看某一版的全文与逐条差异，`GET /api/v1/scenarios/{id}/revisions/{rev}`。
不存在的版本返回 404，不存在的场景也是 404——不能拿「最后一版」糊弄人。

控制台上就是场景页底部的一张卡：

- 版本 / 时间 / 人 / 说明 / 变化 五列；
- 最新一版的差异**默认展开**（人打开这页，十有八九想知道「刚才那次改了什么」），
  其余点「看差异」展开；
- 差异用三色：绿新增、红删除、黄修改。

![场景修订历史](assets/ui-revisions.png)

### 42.5 边界

- **只记 spec，不记「谁把项目改了」。** 项目改名、场景换项目归属都不进修订记录。
  这些是元数据，不是「被压的东西」。
- **不清理。** 一版约 2KB，一天改十次也才 20MB/年。真要清，按「保留最近 N 版」删，
  但那样「一年前那次为什么慢」就又答不上了——这是故意的取舍。
- **note 是自由文本。** 不填就是空，不强制。强制填的结果是一堆「update」。
- **不替代 Git。** 有人绕过控制台直接改数据库，修订记录就断了。
  平台的立场是：脚本的变更入口是 API，而 API 会留痕。

### 42.6 踩坑

97. **`UPDATE` 不看 `RowsAffected`，改不存在的场景会静默成功。** 加修订记录时才发现：
    以前 `PUT /scenarios/scn_不存在` 返回 200，什么都没改。现在 0 行直接 `ErrNotFound`——
    否则会留下「改了一个不存在的东西」的幽灵修订，历史里多出一条不存在的脚本。
98. **`store` 的 JSON 是大写键，`report`/`api` 是小写 tag。** CI 里断言 v1 快照的 VU 数时，
    `.revision.Spec.Load.VUs` 才是对的，`VUs` 写成小写拿到 `null`，而 `null != 2` 的
    断言会以「快照被覆盖了」的形式误报。这个大小写不一致是历史包袱，写断言时两个都兜一下。
99. **空集合必须留叶子。** 「把 flow 清空」在扁平化时如果不留 `flow: []`，
    两份快照会算出「只删了一个 id」——看起来像改了一行，实际整个流程没了。

### 42.7 测了什么

- `internal/specdiff`：真实形状的改动（vus、路径、加断言、放宽 slo）算出的 4 处差异；
  空数组清空；同一份快照零差异；摘要按顶层字段归组；排序稳定性（比 20 次结果一致）。
- `internal/api/revisions_test.go`：全链路（建 → 改两次 → 列表 3 版、actor/note/summary
  正确、v1 是起点、差异指向 `load.vus` 与 `flow[0].path` → 详情能拿回 v1 的 2 VU →
  不存在的版本/场景 404）；`UpdateScenario` 改不存在的场景返回 `ErrNotFound` 且不留修订。
- e2e（CI 第 29 步）：真起服务，alice 建、bob 改、alice 再改，
  断言三版、两处差异的具体字段、v1 快照仍是 2 VU、两个 404。

## 43. 槽位满了可以等：排队而不是让人守着重试

### 43.1 被拒之后，人只能隔一会儿再点一次

配额（§32、§37）的第一版是「满了就 429」。这个决定在当时是对的：拒绝是个明确信号，
谁都不该以为自己在跑。但它只解决了「不许超额」，没解决「超额之后怎么办」。

真实场景是这样：4 个人的团队，平台上限 2 个并发。某人下午两点想起来要跑一次回归，
点了发起，被拒；他下午三点再点一次，还是被拒；四点、五点……最后这件事变成了
「盯着别人的执行列表，等它变绿了再回来点一下」。平台把一件纯等待的事，
变成了一个人的轮询任务。

要补的东西很清楚：**满了可以选择等**，等着的那条得是条正经记录——可查、可取消、
到点自动开始，而不是一句「请稍后重试」。

### 43.2 默认不排队，排队要自己说

`POST /api/v1/runs` 多一个 `queue: true`：

```json
{"scenarioId": "scn_...", "shards": 2, "queue": true}
```

- 槽位够 → 照旧 `201`，立刻开始（`queue` 不影响顺利的路径）。
- 槽位不够 → `202 Accepted`，返回一条 `status: queued` 的执行记录。
- 不带 `queue` → 照旧 `429`。

为什么不让它默认排队：**「被拒」本身是有效信息**。一个人点了发起，两秒内知道自己
排在第五位、前面还有四个在跑，和他以为已经在压了，是两种完全不同的处境。
把默认改成排队，等于把所有「立刻知道」都换成「静默等待」，出问题时更难查。

只有一类拒绝可以排队——**并发槽位**：`active` / `project_active` / `user_active`。
这三条的共同点是「等一会儿会变好」。另外两类不行：

- `daily`（当天次数）：排队排到明天才变好，让人等 20 分钟再告诉他「今天没名额了」是骗人。
- `vus`（单次要得太多）：等多久都还是那么多，只能改脚本或调上限。

判定就一个函数：

```go
func queueableKind(kind string) bool {
	switch kind {
	case "active", "project_active", "user_active":
		return true
	}
	return false
}
```

### 43.3 queued 不算占槽位

这是整章最容易写错的一行。配额统计「当前有几个在跑」用的是
`status NOT IN ('completed','failed','sync_failed','aborted','orphaned')`。
如果 `queued` 也算在里面：

- 上限 1，第一条排队 → 队列自己占了那一格 → 永远轮不到；
- 排 5 条 → 用量 5/1，后面所有人连排队的资格都没有。

所以 `queued` 被显式排除在三处计数之外（全局 active、按项目、按人），
`ListActiveRuns` 的注释也把这件事写清楚了——它现在的语义是
「在算力上占着槽位的执行」，不再等于「所有非终态执行」。

顺带解决了两件事：崩溃恢复（§18）不会把排队的执行当成残留分片去清理（它连分片都没有），
而队列本身也不需要在重启时做任何恢复——它就在库里，后台循环重启后接着扫。

### 43.4 一个扫队循环，按先来先跑，但不做严格队头阻塞

`api.Server.RunQueue` 每 `-queue-tick`（默认 2 秒）扫一遍 `status = queued`
（按 `created_at` 升序，同一毫秒再按 id，保证顺序稳定），对每条：

1. **等超了 `-queue-max-wait`（默认 30 分钟）** → 转 `aborted`，
   原因写成「排队 12m30s 仍没轮到（在跑 1/1），本次放弃；想让它等到就调大 -queue-max-wait」。
2. **再查一次配额**：还是并发类挡住 → 跳过它，看下一条；变成 daily / vus 挡住 →
   转 `aborted`（规则变严了，等到明天也不会好）。
3. **放行** → 清掉排队原因，`orch.Start(run, run.Shards)`。

第 2 步不 `break` 是刻意的：**队头被自己项目的配额挡着，不该拖住别的项目**。
一个 checkout 项目占满了自己的 2/2，队里排着的 search 执行照样可以起。
严格 FIFO 看起来更「公平」，实际是把一个人的超额，变成了所有人的等待。

分片数从 `run.Shards` 取，不用请求里的——排队时还没建分片，而这个数可能存在库里。
这是新加的一列：

```sql
ALTER TABLE test_run ADD COLUMN shards INTEGER NOT NULL DEFAULT 0;
```

没有它，轮到那一刻只能猜一个默认值。一次要 8 片的压测悄悄变成 1 片，不报错、
不缺数据，只是结论全错——这是最难发现的那种错。

### 43.5 看得到位置，也随时能退出

`GET /api/v1/runs/{id}` 对排队中的执行多一个 `queue` 块：

```json
"queue": {"position": 1, "ahead": 0, "waitedSec": 7, "active": 1, "maxActive": 1,
          "blocked": "在跑 1/1", "tickSec": 2, "maxWaitSec": 1800}
```

`position` 只数队列本身，不数正在跑的执行：**排队位置是可数的，等多久是估算的**，
把估算塞进「第几位」只会让人以为那是承诺。

`POST /api/v1/runs/{id}/stop` 对排队中的执行走另一条路：没有分片可停，
状态直接 `aborted`，错误写「排队时被取消」，返回 `mode: dequeue`。
审计里记的是 `run.dequeue` 而不是 `run.stop`——事后要能把「停了」和「没开始」分开。

控制台上就是执行详情页的一张卡（排队时不再渲染空的 KPI / 曲线 / 分片表，
那些此刻全是空的，只会让人以为「跑了但没数据」）：

![排队中的执行](assets/ui-queue.png)

发起时被 429 挡住，控制台会追问一句「要排队等一个槽位吗？」——**追问而不是自动重试**：
替所有人做这个决定的后果是，本该立刻被看见的拒绝，变成了一条没人盯着的排队记录。

### 43.6 边界

- **不排队就不排队。** 默认行为一行没改，老调用方（CLI、定时、CI）看到的还是 429。
  定时执行的请求根本不带 `queue`：定时任务堆起来是配置问题，不该靠队列掩盖。
- **上限在服务端，单条执行不能自己要求等更久。** 请求体里没有 `maxWaitSec`：
  让调用方自己延长等待，等于绕开服务端的资源纪律。
- **队列不持久化排序权重。** 只有「先来先跑 + 被自己配额挡住就跳过」两条规则，
  没有优先级、没有抢占。真要做优先级，得先有「谁更重要」的口径，那是组织问题。
- **超时是放弃，不是失败。** 状态用 `aborted`：`failed` 表示「跑了但失败」，
  会被失败率、SLO 门禁、基线对比算进去。排了一小时没轮到的那次执行，
  一次请求都没发出去，不该污染任何一条曲线。

### 43.7 踩坑

100. **排队的执行进了 active 计数，队列会把自己锁死。** 上限 1 的时候，第一条排队就把
     唯一槽位占了，永远轮不到；这个 bug 不会报错，只会让「排队」这个功能看起来
     像是从来不生效。所有 `status NOT IN (...)` 的计数语句都要一起改，
     漏一处就是一处永久死锁。
101. **`errors.As` 的目标必须是 `*quota.Exceeded`。** `Exceeded.Error()` 是指针接收者，
     `var ex quota.Exceeded` 编译期就被 `go vet` 拦下；而如果当初没跑 vet，
     表现会是「排队永远不生效」——判定永远 false，代码看起来完全正常。
102. **分片数不落库，轮到时会静默降级。** 队列里存的是「一条还没开始的执行」，
     分片数、VU 数、项目都只有请求那一刻知道。VU 数和项目本来就在 `test_run` 里，
     分片数是新加的；少了它，重启后（或干脆在第一跳）就会用默认值起，
     结果是一次 8 片的压测按 1 片跑完，报告看着一切正常。
103. **CI 里断言「刚轮到就有 2 个分片」会失败。** 状态翻到 `running` 和分片被写入之间
     隔着一次编排调度，几百毫秒；改成轮询断言，而不是在 state 变化的瞬间断言。
     另外分片数会被 VU 数夹住（2 VU 最多 2 片），测试场景得给够 VU，
     否则测的其实是夹取逻辑，而不是「按当初要的分片数起」。

### 43.8 测了什么

单测（`internal/api/queue_test.go`，把「怎么起」换成替身，不碰 k6：

- `TestQueueWhenSlotsFull`：满槽时带 `queue` → `202` + `queued` + 原因里写明「上限 1」；
  不带 → `429`；排队中的执行不出现在 active 列表里；详情里 `position = 1`、
  `blocked` 含 `1/1`。
- `TestDispatchStartsWhenSlotFrees`：占位的完成后扫一次队 → 起 1 条、状态离开 `queued`、
  排队原因被清空；再扫一次不会重复起。
- `TestDispatchTimeoutAbandons`：`maxWait` 1 毫秒 → 转 `aborted`，
  原因含「放弃」和「1/1」。
- `TestDispatchProjectBlockedDoesNotBlockOthers`：checkout 满了，队里 checkout 在前、
  search 在后 → 起 search，checkout 继续排队。
- `TestCancelQueuedRun`：`stop` 一条排队中的执行 → `mode=dequeue`、状态 `aborted`、
  之后扫队不会再拉起来。
- `TestQueueRejectsNonTransientLimit`：单次 VU 超限带 `queue` 也是 `429`（这类等不到）。

e2e（CI 第 30 步「槽位满了可以排队」）：真起服务，`K6P_MAX_ACTIVE_RUNS=1`、
`-queue-tick 1s -queue-max-wait 8s`，真 k6：

1. 长跑占住唯一槽位 → 带 `queue` 的短跑拿到 `202 queued`，原因含「上限 1」；
2. 不带 `queue` 的照旧 `429`；
3. 详情里 `position = 1`、`blocked` 含 `1/1`、此刻没有分片；
4. 等到 8 秒上限 → 转 `aborted`，原因含「放弃」；
5. 再排一条、把占位的强制停掉 → 8 秒内自己接上（`running`），
   排队原因被清空，并按当初要的 2 个分片起；
6. 排队中的执行可以 `dequeue`，退出后不会被拉起来。

## 44. 别人的项目，我看不见也跑不了：成员与可见性

### 44.1 项目只是标签的时候，隔离是假的

§36 加了项目目录，§37 与 §39 让它变成配额与放置的单位。但直到这一章之前，
`projectId` 仍然只是一个**统计维度**：任何人对任何项目都有全部权限，场景列表里
所有人看到的是同一份，执行详情谁都能点开，曲线谁都能读。

这不是「还没做隔离」，而是**隔离看起来已经做了**——界面上有项目、有按项目的配额、
有按项目的用量。一个团队把它接进公司，会很自然地以为「checkout 是结算组的地盘」，
然后发现实习生能删掉它的场景。

所以这一章补的是那条边界：谁能看、谁能改、谁能管人。

### 44.2 默认宽松，严格要自己开

`K6P_TENANT_STRICT=1` 打开隔离，`K6P_TENANT_ADMINS=alice,bob` 指定管理员。
不开的时候，`role()` 一律返回 `owner`——**行为一行没变**，前面 30 个 e2e 步骤
一个都没改，这也是它能安全合进主干的前提。

为什么不做成默认严：绝大多数部署是「一个团队、一台平台、十来个人」，每个人都该能看
所有人的曲线。默认严的结果是每台新装都要先配人，配漏一个新人就是「你怎么什么都看不见」。
而一个真要隔离的组织，多打一行环境变量并不难。

**严格模式却没有管理员 → 自动退回宽松**，启动日志里会说明。这是为了避免一种死锁：
项目里一个人都没有时，谁都没资格加第一个成员。管理员是那个「总能加人」的兜底角色，
没有兜底的严格模式只是一个更贵的 403 生成器。

### 44.3 三档角色，是包含关系

```text
owner  ⊃  editor  ⊃  viewer
```

| 角色 | 看 | 改脚本 / 发起 / 停执行 / 删场景 | 管成员 / 改项目 / 删项目 |
| --- | --- | --- | --- |
| viewer | ✓ | | |
| editor | ✓ | ✓ | |
| owner | ✓ | ✓ | ✓ |

不做自定义权限矩阵。压测平台的动作就三类（看、跑、管人），再细的粒度会变成
一份没人读得懂的配置表；而真正需要细粒度的那种组织，一般已经有统一的权限系统了。

判定只有一个入口 `guard(w, r, project, need)`，`need` 取 `view / edit / admin`：

- 严格模式下没有 `X-K6P-Actor` → `401`「严格模式需要 X-K6P-Actor：没有身份就没有可见性」；
- 不是这个项目的成员 → `403`「你不是项目 checkout 的成员；找这个项目的 owner 把你加进去」；
- 是成员但角色不够 → `403`「你在项目 checkout 里是 viewer，这一步需要 edit」。

三句话分别回答「你是谁」「你能不能进这个项目」「你能不能做这件事」。
403 只说「forbidden」的接口，用起来只能靠猜。

调度器与队列没有请求对象，用同一套判定的无响应版本 `allowProject(ctx, actor, project, need)`。
**权限先于配额**：不是这个项目的人，连「槽位满了没满」都不该知道——配额错误里带着
「当前已有 2 个执行在跑」，那本身就是一条不该外泄的信息。

### 44.4 第一张表：project_member

```sql
CREATE TABLE project_member (
  project_id TEXT NOT NULL,
  actor      TEXT NOT NULL,
  role       TEXT NOT NULL,
  created_at TEXT NOT NULL,
  PRIMARY KEY (project_id, actor)
);
```

`AddMember` 是 upsert，只改 `role`，保留 `created_at`——「他是什么时候加入这个项目的」
不该因为一次提权就归零。

成员从哪来？两条路：

1. **owner / 管理员加人**（`POST /api/v1/projects/{id}/members`，`role` 缺省 `viewer`）。
2. **谁第一个在空项目里建场景，谁就是 owner**（审计动作 `project.claim`）。

第 2 条是这张表能自举的关键。没有它，一个新项目在严格模式下永远是「有目录、没人」：
建它的人不是成员，所以不能加成员，所以它永远没有成员。有了它，「我建了个项目」
和「我是这个项目的负责人」是同一件事——这也符合直觉。

已经有成员的项目不会被后来者认领：想进来得找 owner 加。

防锁死还有两条：**不能删自己**（409「先把别人提成 owner，再退出」），
**不能删掉最后一个 owner**（409「项目至少要留一个 owner，否则没人能再加人」）。
这两条都是「当时觉得多余、事后救了人」的那种检查。

### 44.5 列表要过滤，不只是详情要 403

这是本章最容易做半截的地方。只给详情接口加 `guard`，看起来「有权限了」，
实际是**列表照旧全量返回**：别人项目的场景名、执行记录、绿色红色的结论，全都看得见，
只是点进去会 403。那不是隔离，那是遮羞布。

所以三个列表都按可见性过滤（`visibleProjects` + 泛型 `filterByProject`）：

- `GET /api/v1/scenarios`、`GET /api/v1/runs`、`GET /api/v1/schedules`；
- `GET /api/v1/projects` 连「这个项目存在」都不透露：严格模式下进不去的项目直接不列出。

用泛型是因为三处的项目字段名不同（`ProjectID` 都在，但类型不同），而判定逻辑必须
一模一样——三处各写一遍，迟早有一处忘了加。

定时规则这一侧还要多一步：`schedule` 表本身没有项目，得从场景 join 出来
（`COALESCE(sc.project_id, 'default')`），否则「这条 cron 属于谁」无从判断。
cron 到点时用**规则的创建者**做权限判定（严格模式下建规则会把触发身份记成创建者），
用 `schedule:<id>` 做配额归属——判权用「人」，记账用「桶」。

控制台上，项目页每行多了「成员」：列出成员、加人、移出。严格模式下这张表就是可见性的
全部依据，所以界面上把三档的关系直接写在输入框旁边：

![项目成员](assets/ui-members.png)

浏览器没法自己加请求头，所以控制台加了两个深链参数：`?actor=alice` 把身份写进
`localStorage`（之后每个请求都带 `X-K6P-Actor`），`?members=checkout` 直接展开某个项目的
成员面板。它们是给演示和排查用的——真正的部署应该在反向代理上注入这个头。

### 44.6 边界

- **信任头不是登录。** `X-K6P-Actor` 只挡「手滑跑到别人项目」和「误看到别人的曲线」，
  挡不住「故意冒充」。真身份要等账号体系，那件事不能靠一个头，也不该在这一章偷偷做半套。
- **不隔离数据本身。** 同一个 SQLite 文件、同一套表；隔离发生在 API 层。真要物理隔离，
  是「一个组织一台平台」的事。
- **管理员不是审计豁免。** 管理员全可见、能管任何项目的成员，但他的每个动作照样进审计
  （`project.member_add` / `member_remove` / `claim`）。
- **宽松模式下成员表不影响行为。** 可以先在宽松模式把名单配好，再打开严格模式——
  但没人会自动获得权限：名单里没有的人，开关一开就看不见了。这一点必须写进升级说明。

### 44.7 踩坑

104. **严格模式必须有一个「总能加人」的角色，否则第一件事就卡住。** 新项目没有任何成员，
     建它的人也不是成员，于是没人有资格加第一个成员。两个补丁一起上：管理员名单 +
     「第一个建场景的人认领项目」。只做其中一个都不够——管理员没配的时候仍然死锁。
105. **只给详情加 guard 等于没隔离。** 列表接口返回的是场景名、项目名、执行结论，
     这些本身就是信息。本章的第一次自测就是「bob 的列表里还有 checkout」，
     补的是三个列表 + 项目目录的过滤，而不是再多写几个 403。
106. **cron 的 Actor 是 `schedule:<id>`，直接拿它判权会把所有定时任务判死。**
     定时器发起时 `Actor` 写的是规则桶（为了配额不互相挡），但这个字符串不是人。
     判权要用规则的 `TriggeredBy`（严格模式下建规则时记成创建者）。
     副作用是：老规则（`triggeredBy` 还是 `schedule`）在严格模式下一律不跑，
     日志里能看到原因——这是有意的，不是 bug。
107. **「删自己」是最好写的自锁。** 第一版 `removeProjectMember` 没有这两条检查，
     自测时一点就把自己删了，项目当场变成没人能管。加了两条 409。
108. **YAML 里的 `\"` 会被脚本吃掉。** e2e 第 31 步在 `ci.yml` 里写
     `-d "{\"scenarioId\":\"$A_SCN\"}"`，用脚本改文件时反斜杠被吞，变成
     `-d "{"scenarioId":"..."}"`，shell 拼出的 JSON 是坏的，服务端回 **400**。
     断言期望 403 却拿到 400，很容易被误读成「权限没生效」——
     先看响应体：`400 invalid body` 和 `403 不是成员` 是两件事。
     同一批改动里还有一处：`[0]['ID']` 取到的是别人的场景（管理员看得到全部），
     断言用的是「列表第一条」而不是「我刚建的那条」，同样会得到看似矛盾的结论。

### 44.8 测了什么

单测（`internal/api/tenant_test.go`，服务端直连 httptest，不起 k6：

- `TestTenantLooseModeIgnoresMembers`：宽松模式、不带身份头 → 两个项目的场景都列出来。
- `TestTenantStrictWithoutActor`：严格模式缺 `X-K6P-Actor` → `401`，话里带 `X-K6P-Actor`。
- `TestTenantStrictHidesOtherProjects`：bob 只看得到自己项目的 1 条；点别人的场景 → `403`「不是项目」。
- `TestTenantViewerCannotEditOrRun`：viewer 能看场景与修订；`PUT` → `403` 含 `viewer`；
  发起执行 → `403` 含「不能在这个项目里发起执行」。
- `TestTenantEditorCanRunButNotManageMembers`：editor 能起执行、能删场景；加人 → `403` 含 `admin`。
- `TestTenantOwnerManagesMembers`：加人不给角色默认 `viewer`；非法角色 `400`；列表 owner 在前。
- `TestTenantOwnerCannotLockItselfOut`：删自己 `409`；删最后一个 owner `409`。
- `TestTenantFirstWriterClaimsProject`：bob 在空项目里建场景 → 成为 owner；
  第二个人再来 → `403`。
- `TestTenantAdminSeesEverything`：管理员看得到全部，也能管任何项目的成员。
- `TestTenantStrictWithoutAdminsFallsBack`：`STRICT=1` 但管理员为空 → 严格模式关掉；
  配了名单则解析正确。

e2e（CI 第 31 步「别人的项目，我看不见也跑不了」）：真起服务，
`K6P_TENANT_STRICT=1 K6P_TENANT_ADMINS=alice`，真 k6：

1. 不带身份头 `GET /api/v1/scenarios` → `401`，响应体提到 `X-K6P-Actor`；
2. alice 建项目 `checkout` 并建场景；bob 在空项目 `payments` 里建场景（自动成为 owner）；
3. bob 的场景列表只有 1 条，项目列表里没有 `checkout`；
4. 点 alice 的场景 → `403`「不是项目 checkout 的成员」；发起执行 → `403`；
5. alice 把 bob 加成 viewer：bob 能看 2 条、`PUT` → `403` 含 `viewer`；
6. 提成 editor：发起执行 `201`，跑完 `completed`；carol（非成员）看这条执行 → `403`；
   bob 加人 → `403` 含 `admin`；
7. alice 删自己 → `409` 含「不能删掉自己」；
8. alice 把 bob 移出项目 → bob 再看那个场景立刻 `403`。

# 45. 账号与登录：真身份

第 44 章末尾留了一句实话：「这一层的边界是信任头，不是登录」。`X-K6P-Actor` 谁都能写：
填上别人的名字，执行就记在别人头上、按人配额也算给别人；严格模式下还能直接看别人的项目。
**可见性做得再细，身份是自报的，那道墙就是纸的。**

这一章补凭证：账号、密码、会话令牌。开关是 `K6P_AUTH=1`，默认关——与第 44 章同一个理由，
绝大多数部署是「一个团队一台平台」，不该先被登录挡住。

## 45.1 三件事变了

| | 之前 | 现在（`K6P_AUTH=1`） |
| --- | --- | --- |
| 身份来源 | `X-K6P-Actor` 请求头 | `Authorization: Bearer <会话令牌>`，每次请求回库校验 |
| 执行归属 | body 里 `actor` 想写谁写谁 | 由令牌决定；body 写别人 → `403` |
| 谁能看全部项目 | `K6P_TENANT_ADMINS` 名单 | 名单 ∪ 账号的 `admin` |

`X-K6P-Actor` 在开了账号体系之后**默认不再算数**。这是这一章最重要的一条：门装了锁
却一直开着，等于没装。要过渡期兼容，显式给 `K6P_TRUST_HEADER=1`，并在升级说明里写清楚
「这是临时状态」。

## 45.2 密码怎么存

不自造加密，也不引入依赖（标准库没有 PBKDF2，但三十行就能写完 RFC 8018）：

```
pbkdf2$120000$<salt hex>$<hash hex>
```

四个字段都必要：

- **算法名**在最前面，将来换算法时能一眼认出老记录；
- **迭代数**写进值里，以后从 12 万提到 60 万，老密码照样能验——不需要「强制所有人改密码」；
- **盐**每人 16 字节随机，同一个密码两个人散列不同，彩虹表失效；
- **比较**用 `subtle.ConstantTimeCompare`，不让「第几位开始不对」泄露出去。

代价是每次登录约 40 ms CPU。这个数字是故意的：够快到不烦人，够慢到让在线爆破不划算。

## 45.3 会话怎么存

令牌是 32 字节随机数的 base64url（43 个字符），**库里只存它的 SHA-256**。
理由很直接：库被拖走（备份、误传、SQL 注入）时，里面的字符串不能直接拿来登录。

会话还有三件事：

- **过期**：默认 7 天（`K6P_AUTH_TTL`）。过期不是「留着但拒绝」——查到过期就顺手删掉，
  否则会话表只增不减。
- **`last_seen_at` 限流**：每个请求都写一次会把 SQLite 的唯一连接占满，
  所以在内存里按令牌记一个时间，5 分钟才落一次库。重启丢了可以接受
  （它只是给人看「这台设备还活着吗」）。
- **失效是级联的**：退出删当前会话；改密码删这个人的全部会话；删账号连带删会话。
  改密码却留着旧令牌，等于密码泄露之后改了个寂寞。

## 45.4 引导：空库怎么进得去

第一个账号只能有一个来源：`POST /api/v1/auth/setup`。它**只在库里一个账号都没有时可用**，
之后永远 `409`。它不是注册接口，是「空库怎么进得去」的出口。

第一个账号自动是管理员。这条设计同时解掉了第 44 章的死锁：严格模式没有管理员名单就退回宽松，
是因为「没人有资格加第一个成员」。有了账号体系，第一账号就是管理员，死锁不存在——
所以 `TenantFromEnv` 里的回退改成「只在没开 `K6P_AUTH` 时生效」。

两条自锁守卫，与成员那一章对称：

```
409  不能删掉自己：先让另一个管理员删你，或者让别人先登录再动手
409  这是最后一个管理员：删了就没人能加人了
```

## 45.5 身份怎么进到每个 handler

只在入口解析一次，然后随 `context` 走：

```
中间件：identify(r) → identity{Actor, Admin, TokenHash, Source} → context
        ↓
tenantOf(r) / actorOf(r) / guard(...) / 审计 / 配额 / 执行归属
```

顺序是「会话令牌 → 信任头（若允许）→ 匿名」。`Source` 记着这次是靠什么认出来的，
它有两个用处：`/auth/status` 直接告诉控制台「你是登录来的还是头来的」；
执行入口据此决定「能不能改 actor」（只有 session 才锁死）。

一个必须处理的冲突：`K6P_API_TOKEN` 和应用令牌**共用 `Authorization: Bearer`**。
规则是——令牌等于 `K6P_API_TOKEN` 时按「机器令牌」走（只证明你能调 API，不说明你是谁），
否则去会话表查。开了账号体系且查到了会话，`/api/*` 的令牌校验也放行：
人已经证明过自己了，剩下能不能做某事由 tenant 判，不再要求他同时持有机器令牌。

## 45.6 控制台

- 启动先问 `/api/v1/auth/status`（公开接口）。开着账号体系且没登录，直接把登录框摆出来——
  否则用户先撞一串 401 才知道要登录。
- 登录成功后令牌进 `localStorage`，所有请求带 `Authorization`；**不再带** `X-K6P-Actor`
  （带了只会让人以为改个名字就能换身份）。手填名字的「未署名」按钮同时隐藏。
- 退出：`POST /auth/logout` 后清本地令牌并刷新。
- 401 分两种：账号体系开着 → 清令牌、弹登录框、提示「登录已失效」；
  只配了 `K6P_API_TOKEN` → 仍然弹令牌输入框。

![登录](assets/ui-login.png)

截这张图用的是 `?login=1`：浏览器里点不了按钮，深链参数是这类截图的唯一开关。

## 45.7 踩坑

109. **开了账号体系还认头，等于锁着装门。** 第一版 `AuthFromEnv` 想「默认怎么都兼容」，
     把 `TrustHeader` 默认设成 true；自测时 `-H 'X-K6P-Actor: alice'` 直接拿到了 alice 的视图。
     改成：`K6P_AUTH=1` 时默认不认头，要认得显式开 `K6P_TRUST_HEADER=1`。
110. **`/auth/status` 必须匿名可访问，于是它不能用来验「令牌失效」。** 它永远 200，
     过期令牌和已退出的令牌都会得到 `actor: "anonymous"`。第一版单测断言 `401`，
     五个用例一起红——错的是断言，不是实现。要验 401 得打受保护的接口。
111. **`actorOf` 在中间件之外还读头，等于在门旁边留了个洞。** 中间件已经算出「你是匿名」，
     `actorOf` 又去读 `X-K6P-Actor`，于是「不认头」只对一部分代码生效。
     改成「走过中间件就只认解析结果」，并用 `*identity` 放进 context——
     第一版放的是值类型，`identity{}` 与「context 里没有」无法区分，
     于是「结论是匿名」又被当成「还没问过」，洞还在。
112. **严格模式的回退逻辑会和账号体系打架。** `STRICT=1` 且管理员名单为空 → 退回宽松，
     这条在第 44 章是救命补丁；叠加账号体系之后变成「开了登录却没隔离」，而且没有任何提示。
     回退加上 `!K6P_AUTH` 条件。
113. **「最后一个管理员」这条守卫，用普通管理员账号永远打不到。** 账号形式下唯一管理员
     删自己，先撞上的是「不能删自己」；要构造「另一个人是最后一个管理员」，
     得存在第二个管理员——那又不是最后一个了。唯一能触发的路径是「名单里的管理员」
     （`K6P_TENANT_ADMINS`，不是账号）去删唯一的管理员账号。测试就照这条路写；
     不刻意构造，这段代码写了也等于没测。
114. **改密码只换散列、不收会话，是最常见的「改了等于没改」。** 顺手补了
     `DeleteSessionsOf`，并且控制台在 204 之后必须清本地令牌——
     否则页面还拿着一个「服务端已经删掉的令牌」到处 401，用户会以为是权限问题。
115. **e2e 脚本里 `pkill -f k6p-server` 会把执行它的 shell 自己杀掉**（退出码 143），
     因为那条命令行本身就含这个字符串；而上一轮失败时 `exit 1` 跳过了末尾的 `kill`，
     残留的服务占着端口和数据库，下一轮启动 `migrate` 直接 `disk I/O error (522)`
     ——看起来像代码坏了，其实是脏环境。清理用 `pkill -f 'bin/k6p[-]server'`，
     每轮开头都清一遍。

## 45.8 测了什么

单测（`internal/api/auth_test.go`，10 个用例）：

- `TestAuthDisabled`：没开账号体系 → `/auth/login` 返回 501 并提示 `K6P_AUTH`。
- `TestAuthSetupOnce`：弱密码 / 非法账号名 400；初始化拿到令牌且 `admin=true`；第二次 409。
- `TestAuthLoginWrongPassword`：错密码与不存在的账号返回**同一句话**（防账号枚举）。
- `TestAuthHeaderIgnored`：只带 `X-K6P-Actor` → 401；带令牌 → 200；令牌压过头里的名字。
- `TestAuthTrustHeaderMigration`：`TrustHeader=true` 时头仍生效，`source=header`。
- `TestAuthRunActorFromToken`：body 写别人 → 403 且点名当前登录者；不写则归属登录人。
- `TestAuthLogout`：退出 204，旧令牌立刻不认；匿名调退出 400。
- `TestAuthPasswordChange`：旧密码错 401；改成功后旧令牌失效、旧密码登不进、新密码能登。
- `TestAuthLoginLockout`：连错 5 次 → 429，锁定期内**用对的密码也 429**。
- `TestAuthSessionExpiry`：把会话改过期 → 不认，且那一行当场被删。
- `TestAuthUserAdmin`：普通成员看/加账号 403；列表不含密码散列；删自己 409；
  名单管理员删最后一个管理员 409；删账号让它的令牌立刻失效。
- `TestPasswordHash`：同密码两次散列不同、都能验；错一个字符验不过；
  迭代数 1000 的老格式照样能验。

e2e（CI 第 33 步「登录之后，名字不再由自己说」，`:18122`，`K6P_AUTH=1 K6P_TENANT_STRICT=1`，真 k6）：

1. `/auth/status` → `enabled=true actor=anonymous`；
2. 只带 `X-K6P-Actor: alice` 拿列表 → `401`，提示先登录；
3. 初始化 alice 拿到令牌；第二次初始化 `409`；`/auth/status` 认成 `alice/admin/session`；
4. 管理员建 bob，bob 错密码 `401`、对密码拿到令牌；
5. alice 建项目 `checkout` 与场景（第一个写者成为 owner）；
6. bob 的列表是 0 条，点名 alice 的场景 `403`；
7. 加为 editor 后 bob **用自己的令牌**发起 → `201`，`Actor=bob`，跑完 `completed`；
8. bob 发起时 body 写 `actor: alice` → `403` 且话里带 bob；
9. bob 退出 → 旧令牌 `401`；
10. carol 改密码：旧令牌 `401`、旧密码登不进、新密码能登；
11. alice 删自己 `409`；删 bob `204`，bob 再也登不进；
12. 起一个**没开账号体系**的实例（`:18124`）：`/auth/status.enabled=false`，
    `X-K6P-Actor` 仍然算数——确认这一章没有把老部署弄坏。

## 46. 审查：先证明它坏了，再修

用户在这之后说的是「先不做新功能，review 一下现有功能」。通读加探针下来，七个是真问题，
三个是观感/健壮性。这一节记的是「怎么被发现的」和「为什么会写成那样」——比结论有用。

### 46.1 配额能被一轮扫队突破

`dispatchQueue` 对每条排队执行先 `checkQuota` 再 `Start`，而 `Orchestrator.Start` 是
**异步**的：它只往内存 `active` 里塞，状态由 goroutine 稍后落库。于是这一条在库里还是
`queued`，而 `ListActiveRuns` 按设计把 `queued` 排除在「进行中」之外——同一轮的下一条
再查，看到的还是空位。

一次性探针（把替身换成「不写库」的版本，模拟真异步）在 `MaxActive=1` 下起了 **3 条**：

```
dispatch: started=3 aborted=0 (配额 MaxActive=1)
```

更值得记的是**为什么单测没抓到**：`queue_test.go` 的替身在 `launch` 里同步把状态写成
`provisioning`。替身比真身同步，正好把窗口盖住了。这种「测试替身让被测的时序问题消失」
的坑，光看覆盖率看不出来。

修法是「先占位再开跑」：

- store 新增 `ReserveQueuedRun`：`UPDATE ... SET status='provisioning', error=''
  WHERE id=? AND status='queued'`，`RowsAffected=1` 才算轮到；
- API 侧 `quotaGate` 一把锁罩住「查配额 + 落库/占位」两步（不罩 k6 启动）；
- HTTP 路径改成「先插 pending 再起」——`pending` 本身就算进行中，下一个请求复查时看得见它。

回归用例 `TestQueueRespectsQuotaWhenStartIsAsync` 用的就是那个异步替身。

### 46.2 开了登录之后，实时曲线必然断

`EventSource` 不能自定义请求头，前端只把 `K6P_API_TOKEN` 拼进 query；而 `identify()` 只读
`Authorization` 与 `X-K6P-Token`，**完全不看 query**。开了账号体系之后前端手里只有会话令牌，
于是流一律 401：

```
SSE（无 header）        -> 401
SSE（?token=<会话令牌>） -> 401
```

顺带一个隐藏分支：只配 `K6P_API_TOKEN`、不开账号体系时，`authorized` 认了 query 里的机器
令牌，`identify` 仍判匿名——严格模式下照样 401。

修法不是「让 identify 也认 query 里的长期令牌」：那会把会话令牌写进访问日志、浏览器历史
和 Referer。改成两步：`POST /runs/{id}/stream-ticket` 带正常身份换一张 **60 秒、只对这一条
执行有效** 的票，`?ticket=` 只携带这张短票。中间件先认票（票通过 `guard` 之后才发），
`stream` 再验「票绑的是不是这条 run」。前端在 `onerror` 里用新票重连——票据 60 秒就过期，
浏览器自带的自动重连会一直撞 401。

### 46.3 匿名就能往审计表里写行

`authLogin` 每次失败都写一条 `auth.login_fail` 审计，而失败节流表的键是请求体里的账号名。
随机名字 = 每次一行审计 + 一个永不回收的 map 条目：匿名者可以撑大审计表、拖慢 SQLite
唯一的写连接。

两条一起改：

- **只给真实存在的账号写审计**（账号不存在时连密码校验都没做，那不是安全信号，是噪音），
  且同一账号一分钟最多一条；
- 节流表加上限（4096）与 TTL（10 分钟），超限时只清「没锁的」——锁着的名额要留着，
  否则攻击者换几千个假名字就能把受害者的锁定挤掉。

### 46.4 其余四处

- `/api/v1/audit` 没有隔离：bob 不是任何项目成员，却能读到全部 21 行（含别人的动作和来源
  IP）。审计表没有项目列可分片，只能整体收口：开隔离或开登录后只给管理员。
- 过期会话没人清：`PruneSessions` 写好了但零调用。janitor 之前只在配了
  `K6P_RETAIN_*` 时才起——现在常开，顺手清会话（这件事跟保留期无关）。
- 按人配额被定时规则绕过：`Actor: "schedule:" + id` 让每条规则一个桶，一个人建 N 条规则
  就有 N 份人均额度。改成记创建者（`TriggeredBy`），老数据里还是 `ui/schedule` 的才退回按规则。
- 出站守卫只解析一次 DNS（见 §20.5 补的那段）：检查时解析一次、k6 执行时再解析一次，
  可控 DNS 下有 rebinding 的理论路径。这是应用层守卫的固有上限，写进文档比假装挡住诚实。

观感与健壮性三处：`stream` 对不存在的 run 回 200 并挂住（应 404）、`err == store.ErrExists`
改成 `errors.Is`（store 一旦包错误就静默失效）、`authSetup` 的「空库才能建」补了把锁
（两个并发 setup 会各建一个管理员）。还有一处：短于 2 秒的执行 ticker 一次都没跳，
报告有数字、回放是空曲线——收尾补一帧。

### 46.5 踩坑

116. **测试替身比真身同步，会掩盖时序 bug**：队列的 bug 不是「没测」，是测了但替身在
     `launch` 里顺手把状态写了库。替身只需要模拟「调用方依赖的那部分行为」——这里恰好
     是「返回之后库里还没变」。
117. **配额是「查-再-写」，不是一次事务**：单机靠一把 `quotaGate` 罩住两步就够了，
     但这也说明它不可跨实例——将来要多副本，得换成库里的唯一约束或行锁。
118. **`queued` 不算「进行中」是个有意的设计**（否则排队会把自己挡住），代价就是
     「检查完必须立刻占位」。两者要么一起改，要么谁都别改。
119. **EventSource 的身份只能走 URL**：任何「把长期令牌塞进 query」的方案都会进日志。
     短票是唯一两头都能接受的做法，代价是前端要处理「票过期 → 重连」。
120. **`/auth/status` 永远 200** 的老坑（109 的兄弟）：这次是反过来——`stream` 原来对
     不存在的 run 也回 200，客户端永远等不到数据。**「连接成功」不等于「你连对了」**。
121. **审计是全局表，没有项目维度**：一旦有多租户，它要么只给管理员，要么就得加
     `project_id` 列。现在选前者，因为审计的价值主要在「谁做了什么」而不是「项目内时间线」。
122. **按人配额的主体必须是「人」，不是「触发方式」**：cron 没有请求上下文，很容易顺手
     写成 `schedule:<id>`，看起来还很有道理（「别让几条规则挤在一个桶里」），实际上是
     给创建者开了后门。
123. **登录失败审计不能按请求写**：匿名接口 + 每请求一次 INSERT，等于把审计表做成
     公开的写入端点。审计的门槛应该是「这件事值得记」，不是「这件事发生了」。
