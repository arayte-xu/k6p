# k6p

**Distributed load testing platform built on k6.** Control plane + agent pool, TestSpec compiler,
barrier-synced multi-instance runs, per-task network isolation, and a Prometheus-based view into
the system under test.

k6 只负责施压，k6p 补的是仪表盘、变速箱和副驾：场景可视化编排、多机分片齐发、压测机与执行过程可观测、结果能落到具体瓶颈。

> 当前状态：**设计定稿 + 工程骨架**。核心链路尚未实现，进度见 [Roadmap](#roadmap)。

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

## 目录

```
cmd/k6p-server        控制面入口
cmd/k6p-agent         压测机 Agent 入口
internal/compiler     TestSpec -> k6 脚本（确定性模板，非 LLM）
internal/orchestrator 分片、T0 barrier、状态机          (P0)
internal/provisioner  静态池 / 云弹性 / K8s             (P1)
internal/aggregate    指标合并、全局 threshold、报告    (P0)
internal/observability MetricsProvider（Prometheus）    (P2)
internal/security     出站管控、DNS 锁定、密钥、审计    (P1)
internal/gate         CI 门禁判定                       (P1)
pkg/model             领域模型
pkg/api               OpenAPI 定义
web                   控制台
```

## 文档

- [设计方案（完整，19 章）](docs/k6-platform-design.md)
- [TestSpec JSON Schema](docs/specs/test-spec-schema.json)

## 快速开始

当前只有骨架，`docker compose` 依赖尚未全部联通：

```bash
go build ./...
go run ./cmd/k6p-server -addr :8080
curl localhost:8080/healthz
```

本地依赖（Postgres / VictoriaMetrics / MinIO / Redis）：

```bash
docker compose -f deploy/docker-compose.yml up -d
```

压测机 Agent（需先装好 k6）：

```bash
k6p-agent -server http://k6p.internal:8080 -labels region=sz,net=10g -max-vu 3000
```

## Roadmap

- **P0** 单机多实例、TestSpec 编译（含 signer / setup / teardown）、执行状态机、错误样本留存、基础报告
- **P1** Agent 池与静态 Provisioner、跨机分片与 T0 对齐、实时看板、出站管控、指标 WAL、CI 门禁
- **P1.5** 决策点：上线 4 周后看周活跃发起人数、自助发起占比、门禁拦截次数，不达标即停
- **P2** 被测系统观测接入、端到端归因、变点检测与拐点标注
- **P3** AI 脚本生成（Spec 模式 + 校验 + mock 干跑）
- **P4** AI 分析报告（强制证据断言）、soak 判据、自动熔断

## 贡献

Issue 和 PR 都欢迎。提交前请先读 [设计方案](docs/k6-platform-design.md) 的 §5（分布式执行）与 §16（踩坑清单），那里记录了最容易做错的十几件事。

## License

MIT。k6 本身是 AGPL-3.0，本项目不修改 k6，仅把它当作独立进程调用。
