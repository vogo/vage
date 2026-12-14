# 领域:service(运行时、事件、评测与召回)

| 元数据 | 值 |
|--------|----|
| 业务组 | platform |
| 一句话 | 把 Agent 作为 HTTP 服务运行,并提供事件总线、评测器与向量召回 |
| 负责人 | vogo 维护者 |
| 状态 | active |
| 依赖领域 | agent-core、memory、model(评测与召回) |
| 对外 API | 是(HTTP REST + Go 库 API) |
| 覆盖包 | `service`、`hook`、`eval`、`vector` |

## 概述

本领域让组装好的 Agent "跑起来、被观测、被度量、能召回"。

- `service`:HTTP 服务,以 REST 端点暴露 Agent 执行,支持同步、流式、异步三种语义。
- `hook`:事件总线 —— 把 Agent 生命周期事件分发给同步/异步订阅者。
- `eval`:评测器 —— 对 Agent 输出按多种标准打分(精确匹配、包含、LLM 裁判、工具调用、延迟、成本),可组合加权。
- `vector`:可插拔的向量召回面 —— 定义最小接口,自带内存实现,外部存储后端(qdrant)与嵌入器(OpenAI、Voyage)按厂商分层独立实现。

**边界(不做):** `service` 不做账户/计费/多租户;`vector` 不内置向量数据库,只定义接口;`eval` 不做训练,只做离线/在线评测打分。租户识别、凭证读取、以及「租户/凭证域 → `largemodel.BuildCaller` → `ComposeCaller` → TaskAgent」的绑定属于宿主/集成层:在调用 `Run` 之前完成,同一 Caller 按既有并发池语义复用。`service.Service` 不因此新增账户模型、鉴权或请求级 Caller 字段;`RunRequest` 也不携带 endpoint。可复用装配见 [`largemodel/example_test.go`](../../../../largemodel/example_test.go) 的 `ExampleBuildCaller_tenantBinding` 与 [router-design](../../capability/model/router-design.md)。

## 核心实体(概念层)

- **Service / Task**:HTTP 服务与异步任务;TaskStore 保存异步任务状态。
- **执行三语义**:sync(阻塞返回)、streaming(增量事件流)、async(提交任务 + 轮询/回调)。
- **Hook / AsyncHook**:事件订阅者;Manager 负责注册与分发。
- **Evaluator(评测器)**:对一个评测用例产出评分;家族含 ExactMatch、Contains、LLMJudge、ToolCall、Latency、Cost,及 Composite/Weighted 组合。
- **EvalCase / EvalResult / EvalReport**:评测的输入用例、单项结果、汇总报告(支持批量)。
- **VectorStore / Embedder**:向量存取与嵌入;MapVectorStore 为内存实现;archivehook/vectorhook 把会话内容归档进向量库。
- **Embedding Provider**:嵌入服务的厂商实现,当前为 OpenAI 与 Voyage 两家,各自独立、互不依赖;调用方要么按配置构造,要么直接用厂商包拿专属能力。

## 业务规则与不变式

| ID | 规则 |
|----|------|
| SVC-1 | **三语义齐全**:对外执行接口必须同时提供 sync、streaming、async(章程运维原则)。 |
| SVC-2 | **事件不丢主流程**:hook 分发失败不得打断 Agent 主流程;异步 hook 与主流程解耦。 |
| SVC-3 | **评测标准显式**:每个评测器有明确、可复现的判定标准;组合评测按权重汇总。 |
| SVC-4 | **向量接口最小化**:`vector` 只暴露最小接口,使多种后端可无扭曲实现;后端缺省时召回类功能可降级。 |
| SVC-6 | **嵌入厂商可换而不外溢**:召回链路只认 `Embedder`,换厂商不改调用方;厂商专属参数只在对应 provider 包暴露,不做跨厂商有损归一。 |
| SVC-7 | **嵌入配置显式**:provider 必须显式指定,构造期校验且不发网络请求;框架不读环境变量、不猜默认厂商、不为 Voyage 内置默认模型。 |
| SVC-5 | **Asynchronous lifecycle.** Tasks remain queryable by ID until eviction. A pending cancellation prevents dispatch. A running cancellation signals the worker. Completion, failure and cancellation are terminal, so late results cannot change the outcome. |

## 状态与转换

Tasks move from pending to running and then to completed or failed. Cancellation can win from either pending or running. Stream execution ends at EOF.

## 领域事件

hook 消费 `schema.Event`(Agent 全生命周期事件),向订阅者分发;可用于日志、指标、归档(vectorhook 把会话写入向量库)。

## 与其他领域的交互

- **agent-core**:service 调用 Agent 执行;hook 消费其生命周期事件。
- **model**:LLMJudge 评测器调用 `largemodel` 的聊天能力。嵌入不走这条路 —— Embedder 是独立的一层,不经 `largemodel`/`largemodel`,也不复用聊天的 schema、预算与路由语义。
- **Anthropic / Claude 生态**:Anthropic 不提供原生 embedding API,其官方文档把 Claude 应用指向 Voyage。因此本领域没有 anthropics 嵌入 provider,Claude 侧的答案就是 Voyage。
- **memory**:向量召回为上下文装配的 Source 提供检索(见 [memory](../../memory/memory/memory.md))。

技术实现(端点、任务存储、评测器与向量后端)见 [service-design](service-design.md)。

> **集成测试**:跨领域行为的集成矩阵位于仓库 `integrations/`(agent/context/eval/guard/largemodel/mcp/memory/metrics/orchestrate/service/skill/tool/vector 各一套),是本领域及全框架的端到端验证入口。其中 `vector_tests` 按嵌入厂商分子矩阵,某家 key 未配置时只跳过该家的实时用例。
