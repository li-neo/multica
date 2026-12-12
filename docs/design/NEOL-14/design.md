# 技术设计 — NEOL-14 自定义运行时添加时验证可用性（OP-1=A 硬拦截）

| 字段 | 值 |
| --- | --- |
| **创建者** | Architect-2609816a（开发-架构师） |
| **创建时间** | 2026-12-06 14:40 |
| **版本** | v0.1 |
| **状态** | 草稿（待队长/人类确认 DECISION-1/2/3） |
| **JIRA** | NEOL-14 |
| **上游 PRD** | NEOL-14 正文 PRD v0.1（issue 描述，revision 1） |

## 理解

现状（已读代码确认）：

- 创建接口 `CreateRuntimeProfile`（`server/internal/handler/runtime_profile.go:140`）只校验显示名、`command_name` 单 token、`fixed_args` 非凭据，以及「归属机器已注册」（`ListRuntimeProfileMachines`，`server/pkg/db/queries/runtime_profile.sql:87`）。它**不检查机器在线**，也不同步检查命令能否执行。
- 创建成功后只发两类通知：`requestDaemonRuntimeProfileRefresh`（`runtime_profile.go:780`，走 WS `daemon:runtime_profiles_changed`）和 `daemon:register` 广播。daemon 收到后**自己拉取** `GET /api/daemon/workspaces/{ws}/runtime-profiles?daemon_id=`（`server/internal/daemon/client.go:1304`），在 `appendProfileRuntimes`（`server/internal/daemon/daemon.go:3180`）里解析命令：per-machine override → PATH → 已发现的同族 provider 路径（3226–3268），再做一次版本探测 `detectAgentVersion`（3272–3283）。解析失败才通过注册请求的 `failed_profiles` 回报（`server/internal/handler/daemon.go:1022`），落成一条 `status=offline` + `runtime_profile_registration_error` 的运行时行（`daemon.go:1065–1082`），UI 在 `pending-runtime.ts:40–46` 展示。
- 因此失败最长要等 45s（`PENDING_RUNTIME_WARNING_MS`，`packages/views/runtimes/components/pending-runtime.ts:3`）才在列表里出现，且发生在创建之后。
- 服务端 → daemon **没有**同步请求/响应通道。`daemonws.Hub` 只有 server→daemon 的单向通知帧（`server/internal/daemonws/hub.go:481–578`）；`wsrpc.go` 的 RPC 方向是 daemon→server（`server/internal/daemon/wsrpc.go:38–50`）。
- 已有的 server→daemon「下发请求 + 回收结果」模式是 **heartbeat 携带的 pending work**（模型列表、local skills、环境命令）：`processHeartbeat` 探测 `HasPending` → `PopPending` → 写进 `DaemonHeartbeatAckPayload`（`server/internal/handler/daemon.go:1875–1960`；协议 `server/pkg/protocol/messages.go:201–226`、`533–550`）；daemon 在 `handleHeartbeatActions`（`server/internal/daemon/daemon.go:4766`）分发执行，用 `reportRuntimeResultWithRetry`（`daemon.go:5181`）回报；服务端把请求存在 store 里（`runtime_local_skills.go:84–131`，Redis 实现 `runtime_local_skills_redis_store.go`），客户端轮询结果。这是本设计复用的唯一模式。
- 能力协商已有成熟机制：daemon 在 `X-Client-Capabilities` 里声明能力（`server/internal/daemon/client.go:185–222`），注册时落库到 `agent_runtime.metadata.capabilities`（`server/internal/handler/daemon.go:817`），服务端用 `runtimeHasCapability`（`daemon.go:2100`）判断。这正好用来识别老 daemon。

目标（OP-1=A）：创建/编辑与「命令 + 固定参数 + 归属机器」相关的写操作，必须先拿到目标 daemon 对**同一组参数**的通过结论，否则不落库；机器离线即验证失败、禁止创建/保存；老 daemon 无法验证时显式降级、不阻塞创建。

## 非目标

- 不做 OP-4（存量 profile 回溯验证）；不改 `agent_runtime.status` / health 口径（BR-4），不新增第二套在线状态。
- 不在 Agent 创建/编辑时二次校验所选运行时（OP-6 范围外）。
- 不改内置运行时、远程/Qoder 连接流程（BR-6）。
- 不引入数据库表/迁移；验证记录是短生命周期的过程数据，走现有 Redis / 内存 store 模式。
- 不做深度探测（真实最小调用）与额度/登录态检查（RISK-4）；探测深度见 DECISION-2。
- 不改 `fixed_args` 的 CLI 参数化现状。

## 建议改动

### 决策 A：验证能力落在「heartbeat 携带的 pending work + 服务端短生命周期 store」，客户端轮询

不采用同步长连接等待（服务端在 create 请求里阻塞 30s）：多副本/代理超时、请求取消与重试语义、无阶段反馈，且 daemon 投递本身依赖最长 15s 的心跳周期，30s 预算过紧。

不采用 server→daemon 的 WS RPC：现有 `wsrpc` 只有 daemon→server 方向，新增反向通道是协议级大改。

采用（与 local skills 完全同构）：

```
浏览器/桌面
  │ 1 POST /api/workspaces/{id}/runtime-profile-verifications   (admin, human)
  ▼
服务端 handler ── store.Create(status=pending) ── requestDaemonPendingWork(runtime, "runtime_profile_verify")
  │                                                      │ (WS 提示，丢包也无妨)
  │ 2 GET .../{verificationId}  每 1s 轮询                 ▼
  │◀──────────── status: pending → passed / failed      目标机器 daemon 的下一次心跳
  │                                                        (提示命中约 0.2s；丢失则 ≤15s)
  │ 3 POST /runtime-profiles {..., verification_id}          ack 带 pending_runtime_profile_verification
  ▼                                                        daemon 解析命令 + 版本探测
落库（tuple 与验证记录逐字段比对）                            │
                                                            └▶ POST /api/daemon/workspaces/{ws}/
                                                                 runtime-profile-verifications/{id}/result
```

- 网络不可靠时的正确性：提示只是加速，心跳是正确性路径（与 `handlePendingWorkHint` 的注释语义一致，`daemon.go:4812–4830`）。
- 超时：`30s`（BR-3 的轻量档），由 GET 读取时惰性判定（照抄 `applyLocalSkillListTimeout`，`runtime_local_skills.go:133–145`）。到期时若该 daemon 已无在线运行时，阶段记 `machine_offline`，否则 `timeout`。
- 机器离线：POST 阶段就不排队，直接返回终态 `failed/machine_offline`，UI 无需等 30s（AC-4）。
- 探测深度（OP-2）：daemon 侧 `verifyRuntimeProfile` 与注册共用解析链，v1 覆盖「解析 + 版本探测 + 最低版本」，与内置运行时判 online 的深度一致；协议握手作为同一函数的下一阶段（新 stage 值 `protocol_handshake_failed`），契约不变。见 DECISION-2。

### 决策 B：服务端用 verification 记录做「硬闸门」，而不是信任客户端

- `runtime_profile_verification` 记录字段：`id / workspace_id / daemon_id / profile_id(可选，编辑时用于 per-machine override) / created_by / runtime_type / protocol_family / command_name / fixed_args / status / stage / reason / detail / version / consumed_by_profile_id / created_at / completed_at`。
- 通过条件（`CreateRuntimeProfile` / `UpdateRuntimeProfile` 落库前逐条比对）：记录存在、`status=passed`、`workspace_id` 一致、`daemon_id` 一致、`created_by == 当前用户`、`runtime_type/protocol_family/command_name/fixed_args` 逐字段一致（`fixed_args` 按 JSON 字节序比较，顺序敏感）、`completed_at` 在 5 分钟内、`consumed_by_profile_id` 为空。
- 单次消费：落库成功后写 `consumed_by_profile_id`；同一条记录不能再用于第二次写入。
- 编辑只在 tuple **确实变化**时才要求：先读当前 profile 行，再叠加 patch 比较 `daemon_id / command_name / fixed_args`；仅改显示名/描述时跳过验证（AC-5 只约束改命令的情况）。
- 老客户端仍发不带 `verification_id` 的写请求时，服务端按 `X-Client-Capabilities` 判断：未声明 `runtime-profile-verify-v1` 的调用方走今天的行为（异步注册 + `failed_profiles` 兜底）。见 DECISION-3。

### 决策 C：老 daemon 降级（BR-5 / AC-8）

判定唯一来源：`agent_runtime.metadata.capabilities` 里是否有 `runtime-profile-verify-v1`（新常量），复用 `runtimeHasCapability`。取该 `(workspace_id, daemon_id)` 下所有本地运行时行的任一条命中即可（daemon 升级重启会重新注册、刷新 metadata）。

三条路径互斥：

| 条件 | 创建/保存 | UI |
| --- | --- | --- |
| 有能力的 daemon | **必须**有通过记录，否则 409 `runtime_profile_verification_required` | 提交前验证；失败阻断，可重试 |
| 无能力的 daemon（老 daemon） | 允许，不带 `verification_id` | 验证接口返回 409 `daemon_verification_unsupported` → 表单显示「该机器 daemon 版本过低，无法创建前验证，将按旧机制在注册时校验」，并提供显式「仍要创建」按钮 + 升级指引 |
| 老客户端（无 capability header） | 允许（保持今天语义） | 老 UI 无变化 |

降级路径**不是静默的**：老 daemon 若命令解析失败，仍走现有 `failed_profiles` → `runtime_profile_registration_error` → 列表 pending 行的失败告警（`daemon.go:1065–1082`、`pending-runtime.ts:40–46`）。因此硬拦截对「可验证的机器」100% 生效，对「不可验证的机器」退化为今天已有的显式异步失败，符合 AC-8「不得永久阻塞创建」。

### 影响面一览（详见「受影响组件」）

后端 6 个文件（2 新）、daemon 3 个、协议 1 个、CLI 1 个、前端 5 个（+9 个 locale）、文档 4 个。无迁移、无新依赖。

## 受影响组件

| 文件 / 模块 | 变更类型 | 说明 |
| --- | --- | --- |
| `server/pkg/protocol/messages.go` | 改 | 新常量 `DaemonCapabilityRuntimeProfileVerifyV1`、`AppCapabilityRuntimeProfileVerifyV1`、`PendingWorkKindRuntimeProfileVerify`；新 ack 结构 `DaemonHeartbeatPendingRuntimeProfileVerification`（ID/WorkspaceID/ProfileID/RuntimeType/ProtocolFamily/CommandName/FixedArgs）；`DaemonHeartbeatAckPayload` 增字段 |
| `server/internal/handler/runtime_profile_verification.go` | 新 | `CreateRuntimeProfileVerification` / `GetRuntimeProfileVerification`（admin 组）、`DaemonReportRuntimeProfileVerification`（daemon 组）、tuple 比对与消费 |
| `server/internal/handler/runtime_profile_verification_store.go` | 新 | `RuntimeProfileVerificationStore` 接口 + in-memory + Redis 实现（照 `runtime_local_skills_redis_store.go`：pending 列表 + 记录 hash + TTL + 原子 pop） |
| `server/internal/handler/runtime_profile.go` | 改 | 抽取 `resolveRuntimeProfileMachine`（现 202–226 行）；`CreateRuntimeProfile` / `UpdateRuntimeProfile` 增加闸门；update 先读旧行比较 tuple |
| `server/internal/handler/daemon.go` | 改 | `processHeartbeat` 增 `workspaceID/daemonID` 入参与 `HasPending`/`PopPending`；HTTP ack map（~1640–1660）补字段；`runtimeHasCapability` 复用 |
| `server/internal/handler/handler.go` + `server/cmd/server/router.go` | 改 | 新 store 字段与 Redis 装配（对照 593 行）；admin 组两条路由（~2056）、daemon 组一条路由（~1819） |
| `server/pkg/db/queries/runtime_profile.sql` | 改 | 新查询：`ListRuntimeProfileMachineRuntimes(workspace_id, daemon_id)` → `status / metadata / last_seen_at / id`（用于在线判定、能力判定、挑选被提示的 runtime） |
| `server/internal/daemon/daemon.go` | 改 | 从 `appendProfileRuntimes` 抽取 `resolveProfileCommand`；新增 `handleRuntimeProfileVerification`；`handleHeartbeatActions`（4766）分发 |
| `server/internal/daemon/client.go` | 改 | `daemonCommonCapabilities`（206）加新能力；ack 类型别名；`ReportRuntimeProfileVerification` 方法 |
| `server/cmd/multica/cmd_runtime_profile.go` | 改 | create/update 前调用验证接口并轮询；遇到 unsupported 打印降级提示 |
| `packages/core/types/agent.ts` | 改 | `RuntimeProfileVerification`、请求类型、`verification_id` 字段 |
| `packages/core/api/schemas.ts` + `client.ts` | 改 | zod schema（未知 stage 用 `.catch("unknown")`）+ 两个方法；create/update 带 `X-Client-Capabilities` |
| `packages/core/runtimes/profiles.ts` | 改 | query key、`runtimeProfileVerificationOptions`、`useVerifyRuntimeProfile`（轮询或用 query + effect） |
| `packages/views/runtimes/components/runtime-profiles-dialog.tsx` | 改 | 提交状态机（验证中/通过/失败/超时）、失败面板、重试、tuple 未变跳过、老 daemon 提示与「仍要创建」 |
| `packages/views/locales/*/runtimes.json`（9 个） | 改 | 新文案 |
| `apps/docs/content/docs/daemon-runtimes.mdx` / `.zh.mdx`、`cli.mdx` / `.zh.mdx` | 改 | 「创建 profile 会先验证」「老 daemon 降级」「CLI 行为」 |

## 数据与状态

验证记录状态机：

```
pending ──pop(心跳认领)──▶ running ──daemon 回报──▶ passed
   │                          │                     failed(stage)
   └────────── 30s 惰性超时 ──┴────────────────────▶ failed(timeout / machine_offline)
```

- 终态不可逆；重复回报按「已在终态 → 200 忽略」处理（照 `ReportLocalSkillListResult`，`runtime_local_skills.go:754–758`），保证 daemon 重试幂等。
- TTL 10 分钟（Redis），过期即不可用于写入；通过记录另有 5 分钟的写入窗口。
- 不落库为 profile 字段，因此不需要迁移；`RuntimeProfileResponse` 不变（老客户端响应兼容）。
- 失败阶段枚举：`machine_offline` / `command_not_found` / `not_executable` / `version_too_low` / `auth_failed`（保留，v1 深度下不产生）/ `timeout` / `protocol_handshake_failed`（保留）。UI 对未知值兜底为通用「无法验证」。

## 接口与契约边界

1. `POST /api/workspaces/{id}/runtime-profile-verifications`（admin + human）
   请求：`{daemon_id?, runtime_type, command_name, fixed_args?, profile_id?}`；机器解析复用创建接口的同一函数，保证「不传 daemon_id 时的唯一机器推断」一致。
   响应：`202 {verification: {id, status, stage?, reason?, detail?, version?, created_at, completed_at?}}`；老 daemon 时 `409 {code:"daemon_verification_unsupported"}`；无机器/非本工作区机器 `400`。
2. `GET /api/workspaces/{id}/runtime-profile-verifications/{verificationId}`（admin）
   校验 `workspace_id` 与 `created_by`；读取时判超时并落终态。
3. `POST /api/daemon/workspaces/{workspaceId}/runtime-profile-verifications/{verificationId}/result`（daemon 组）
   `requireDaemonWorkspaceAccess` + `middleware.DaemonIDFromContext` 必须等于记录的 `daemon_id`（无 daemon 身份 403）。body：`{status:"passed"|"failed", stage, reason, version, detail}`；`detail` 服务端截断到 500 字符。
4. `POST /runtime-profiles` / `PATCH /runtime-profiles/{id}` 新增可选 `verification_id`；不满足闸门 → `409 {code:"runtime_profile_verification_required"}`。
5. 权限：新接口全部在现有 admin 组（`router.go:2028` `RequireWorkspaceRoleFromURL(owner, admin)` + `RequireHumanActor`），沿用 U-2/AC-6，普通成员无入口且直接调用 403。

## 实现步骤

**后端**
1. 协议常量与 ack 结构；`processHeartbeat` 增加 `workspaceID/daemonID` 入参（两个调用点均已持有，无需额外 DB 读），实现 `HasPending → PopPending → ack`，HTTP 响应 map 补字段。
2. 新增 store（接口 + in-memory + Redis），装配进 `Handler` 与 router（有 Redis 用 Redis，无则内存，与 local skills 一致）。
3. 抽取 `resolveRuntimeProfileMachine`；新增验证创建/读取/回报 handler；新增 SQL 查询用于在线、能力、被提示 runtime 的挑选。
4. 在 Create/Update 落库前接入闸门：Create 用解析后的 daemon + tuple；Update 先 `GetRuntimeProfileForWorkspace` 读旧行，仅 tuple 变化时要求。
5. 单测：见「验证计划」。

**daemon**
6. `daemonCommonCapabilities` 加能力；`handleHeartbeatActions` 分发 `PendingRuntimeProfileVerification`。
7. 从 `appendProfileRuntimes` 抽出 `resolveProfileCommand(ctx, {commandName, runtimeType, fixedArgs, profileID})`，返回 `{path, version, stage, reason, detail}`；注册路径改为调用它（行为不变，仅去重），验证路径用同一实现；`runtime_type=="dsh"` 时追加 `probeDshMulticaProfile`（`agents_probe.go:488`）。
8. 新增 `handleRuntimeProfileVerification`：单次探测、10s 上限、`reportRuntimeResultWithRetry` 回报。

**前端**
9. core：类型 + schema + api 方法（create/update 附能力头）+ query key + 轮询 query。
10. views：`ProfileDetailsForm.handleSubmit` 拆成「需要验证 → 起验证 → 终态判断 → 调 create/update」；提交态复用 `submitting`，按钮显示「正在验证…」；失败面板列出机器名、阶段、截断原因与「重新验证」；编辑时 tuple 未变直接保存；老 daemon 的 `daemon_verification_unsupported` 切换为警告 + 显式「仍要创建」。
11. 9 个 locale 文案。

**CLI**
12. `runRuntimeProfileCreate` / `runRuntimeProfileUpdate`：先验证（含 tuple 未变跳过）、轮询至终态；unsupported 打印降级提示后继续；失败打印阶段与原因并退出非零。

**文档**
13. `daemon-runtimes` 与 `cli` 的中英页同步更新。

## 非功能需求

- **时延**：提示命中 ≈ 0.2s + 探测 ≤10s；提示丢失 ≤15s + 探测。P90 目标 ≤30s（AC-1）。
- **心跳热路径**：每 runtime 每 15s 增加一次 `HasPending`（Redis EXISTS / 内存 map），按现有 `heartbeatHasPendingTimeout` 做有界探测，禁止 Pop 阻塞。
- **安全**：验证接口在 admin 组；回报接口要求 daemon 身份且 daemon_id 匹配；`detail` 截断 500 字符，仅 admin 可见且 TTL 10 分钟；`fixed_args` 复用 `marshalFixedArgs` 的凭据检查，不把疑似密钥写进记录。
- **可观测**：`slog` 记录 `verification_id / stage / elapsed_ms`；不建议新增指标（内部工具，量小）。
- **跨端一致**：状态机全部在 `packages/views` + `packages/core`，web 与 desktop 只注入已有的 `localDaemonId`，无平台分支。

## 迁移与回滚

- 无数据库迁移；无新依赖。
- 回滚：服务端撤掉 Create/Update 的闸门即回到今天行为；daemon 侧新增字段/分发对旧服务端无害（纯增量）；Redis 记录 TTL 自然过期。
- 灰度：闸门以 `X-Client-Capabilities` 为界（老客户端不受影响），可先只对 web 生效。

## 验证计划

| 验证项 | 方式 | 对应 |
| --- | --- | --- |
| 成功路径 | handler 测试 + daemon 测试：在线 + 可解析 → passed → create 成功 | AC-1 / FR-1 / FR-3 |
| 命令不存在 | daemon 测试 `lookPath` 失败 → `command_not_found`；UI 测试失败面板 | AC-2 / FR-4 |
| 启动即失败 | 版本探测非 0/不可执行 → `not_executable` + 截断 detail | AC-3 |
| 机器离线 | handler 测试：无在线 runtime → 立即 `failed/machine_offline`；create 409 | AC-4 / FR-8 |
| 编辑改坏命令 | update 测试：tuple 变化无验证 → 409；有验证 → 通过 | AC-5 / FR-6 |
| 权限 | 非 admin 调用三个新接口 → 403/404 | AC-6 / FR-7 |
| 超时 | store 假时钟：pending 超 30s → failed/timeout；UI 展示重试 | AC-7 / BR-3 |
| 老 daemon | metadata 无能力 → 允许创建；验证接口 409 unsupported；UI 警告 | AC-8 / BR-5 |
| 回归 | `pnpm typecheck && pnpm lint && pnpm test`、`make test`；内置/远程/Qoder 用例 | AC-9 |

新增测试文件：`server/internal/handler/runtime_profile_verification_test.go`、`server/internal/daemon/runtime_profile_verify_test.go`、`packages/core/runtimes/profiles.test.ts`（扩充）、`runtime-profiles-dialog.test.tsx`（扩充），另在 update 现有测试中补 tuple 分支。

## 需求追溯

| 需求 | 设计决策 | 实现步骤 |
| --- | --- | --- |
| FR-1 a/b/c | 决策 A：心跳下发 + daemon 解析/探测；机器在线在服务端判定 | 1,3,6,7 |
| FR-2 | UI 提交态（`submitting` 复用），轮询期间禁用 | 10 |
| FR-3 | 通过后正常创建；沿用 pending 注册语义 | 4,10 |
| FR-4 | 失败阶段 + 截断原因；detail ≤500 | 3,8,10 |
| FR-5 | 重新验证 = 新记录；表单值保留 | 3,10 |
| FR-6 | Update 读旧行比较 tuple | 4,10 |
| FR-7 | admin 组 + workspace/daemon 校验 | 3,5 |
| FR-8 / OP-3 | 离线立即 `machine_offline`，禁止创建；UI 明示 | 3,10 |
| BR-1 | 闸门只比较 command/fixed_args（+机器/类型） | 4 |
| BR-3 | 30s 惰性超时 | 2,3 |
| BR-4 | 不改 status/health | — |
| BR-5 | 决策 C：能力判定 + 显式降级 | 3,10,12 |
| BR-7 | 不回溯存量 | 非目标 |
| AC-1..AC-9 | 见验证计划 | 1–13 |

## 风险与边界

| 风险 | 说明 | 缓解 |
| --- | --- | --- |
| RISK-1 daemon 版本偏斜 | 老 daemon 不认新 ack 字段 | 能力判定后**不排队**，直接走降级；新字段纯增量，旧 daemon JSON 忽略 |
| RISK-2 探测副作用 | 版本探测会启动 CLI | 仅 `--version`（现有深度），10s 上限；不做真实调用 |
| RISK-3 离线不可预配置 | OP-1=A 的明示代价 | UI 文案直说「机器上线后才能验证/创建」 |
| RISK-4 通过≠永久可用 | 登录过期、额度耗尽 | 文案不承诺；BR-4 在线仍以心跳为准 |
| RISK-5 同步等待 | 已用异步 + 轮询规避 | 服务端不持长请求 |
| 新-1 capability 陈旧 | daemon 升级后未重新注册前仍被判为老 | 失败开放（允许创建），升级重启即刷新；可接受 |
| 新-2 验证记录重放 | 同一结论被重复使用 | 一次性消费 + 创建者绑定 + 5 分钟窗口 |
| 新-3 detail 泄漏 | CLI 失败输出可能含敏感信息 | 截断 + admin-only + TTL |
| 新-4 老客户端写接口 | 新服务端要求 verification_id 会让老 UI/CLI 创建失败 | DECISION-3 的 capability 分界；升级后再收紧 |
| 新-5 心跳额外探测 | 热路径多一次 store 读 | 有界 `HasPending`，空队列快速返回 |
| 新-6 DSH 类 profile | 解析+版本通过仍可能不可用 | `runtime_type=="dsh"` 复用 `probeDshMulticaProfile` |

## 待决事项

- **DECISION-1（需人类/队长确认）**：老 daemon 降级的落点。本设计为「无能力即放行 + UI 显式警告 + 旧失败链路兜底」。若要求「老 daemon 也必须先验证」，则 BR-5/AC-8 无法同时满足（服务端无法在远端机器上解析命令），必须二选一。建议维持本设计。
- **DECISION-2（OP-2 未决）**：探测深度。v1 建议「解析 + 版本探测 + 最低版本」，复用内置运行时判 online 的同一深度；协议握手放进同一函数的下一阶段，契约不变。深度会影响 `auth_failed` 是否可产生——v1 不产生该阶段，UI 不应承诺。
- **DECISION-3（老客户端）**：闸门是否只对声明 `runtime-profile-verify-v1` 的客户端生效（推荐，保留一个版本的兼容窗口，之后收紧为无条件），还是立即无条件要求（旧桌面端/CLI 的创建会失败）。

## 修订记录

| 日期 | 版本 | 作者 | 变更摘要 |
| --- | --- | --- | --- |
| 2026-12-06 | v0.1 | Architect-2609816a | 初稿：A 硬拦截下的验证链路、闸门、老 daemon 降级、影响面与验证计划 |
