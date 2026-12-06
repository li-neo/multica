# UI 方案 — NEOL-14 自定义运行时添加前验证

| 字段 | 值 |
| --- | --- |
| **作者** | 开发-UI设计（380ad2d6-fc83-41fb-8289-5924cd3995cb） |
| **日期** | 2026-12-06 |
| **版本** | v0.1 |
| **状态** | 待实现评审 |
| **上游** | PRD v0.1（issue 正文）、技术设计 v0.1（`design.md`，架构师） |
| **交付物** | 本文档、`mockups/*.png`（6 张标注稿）、`verification-locales.json`（9 locale 文案） |
| **边界** | 只出 UI 方案与文案，不写实现代码；不改需求 |

## 1. 结论

验证是**提交动作内部的一段状态**，不是新的向导步骤。`RuntimeProfilesDialog` 的现有两段式（创建：选族 → 填写；编辑：单页）保持不变，验证状态机全部落在共享的 `packages/views/runtimes` 表单里，web 与 desktop 走同一个组件，**没有任何平台分支**。

- 提交时先判断「这组参数是否需要验证」：创建必验；编辑只在 `daemon_id / command_name / fixed_args` 变化时验。只改显示名/描述直接保存（FR-6 / BR-1）。
- 需要验证 → 表单进入 `verifying`：所有输入锁定、主按钮禁用、状态区显示 `Verifying <command>…`。daemon 返回终态后：通过 → 带 `verification_id` 创建/更新；失败 → 面板给出机器名、失败阶段、可读原因、截断输出与「重新验证」。
- 机器离线、超时都是失败阶段，硬拦截（OP-1=A），面板上明确写出「在此之前无法创建/保存」。
- 老 daemon 返回 `409 daemon_verification_unsupported` → 明确警告 + 升级指引 + 显式「仍要创建 / 仍要保存」，走今天的异步注册链路（DECISION-1）。
- v1 探测深度（解析 + 版本探测 + 最低版本）**不产生 `auth_failed`**，因此 UI 不发这个阶段的文案；阶段集合按「一个映射项 + 一条 locale 文案」扩展，布局与组件不变。
- 唯一需要后端补的契约：验证响应 / unsupported 409 带上 `machine_name`（及 `daemon_id`），否则「从管理弹窗新建」这个入口拿不到机器名。详见第 10 节。

## 2. 输入前提

| 前提 | 取值 | 对 UI 的影响 |
| --- | --- | --- |
| OP-1 | **A 硬拦截** | 验证不过不落库；不存在「未验证/不可用」的列表态，也没有「稍后自动启用」的文案 |
| 探测深度 | v1：解析 + 版本探测 + 最低版本 | 失败阶段只有 5 类 + 未知兜底；不承诺认证/握手 |
| DECISION-1 | 老 daemon 放行 + 显式警告 + 旧失败链路兜底 | 需要 warning 面板与「仍要创建」 |
| DECISION-3 | 闸门先只对声明 `runtime-profile-verify-v1` 的客户端生效 | 老 UI 无感；新 UI 正常走验证 |
| 验证通道 | 心跳 pending + 服务端短 store + 客户端轮询 | UI 只看到 pending / 终态，不能显示虚假的阶段进度 |
| 超时 | 服务端 30s（BR-3 轻量档） | 文案写 30 秒；客户端 35s 兜底 |
| 范围 | Runtimes 页的自定义运行时创建/编辑 | 内置、远程、Qoder 流程不动（AC-9） |

## 3. 状态机

```mermaid
stateDiagram-v2
  [*] --> Idle
  Idle --> Verifying: submit · 需要验证
  Idle --> Passed: submit · 复用有效验证缓存
  Idle --> Saving: submit · tuple 未变（编辑）
  Verifying --> Passed: 探测通过
  Verifying --> Failed: 探测失败（stage）
  Verifying --> Unsupported: 409 daemon_verification_unsupported
  Verifying --> RequestError: 网络 / 权限 / 无机器
  Passed --> Saving: 带 verification_id 创建/更新
  Saving --> [*]: 成功 → 现有 toast + 关闭
  Saving --> Failed: 409 runtime_profile_verification_required
  Saving --> Idle: 重名 / 字段错误（验证结果仍缓存）
  Failed --> Verifying: Verify again
  Failed --> Idle: 修改 tuple
  Unsupported --> Saving: Create anyway（不带 verification_id）
  RequestError --> Verifying: 重试（网络 / 过期）
  RequestError --> Idle: 修改 tuple
```

### 3.1 迁移表

| 当前 | 触发 | 守卫 | 动作 | 下一状态 |
| --- | --- | --- | --- | --- |
| Idle | 表单 submit | 本地校验通过；创建，或编辑且 tuple 变化；无有效缓存 | POST 验证 → 1s 轮询 | Verifying |
| Idle | 表单 submit | 创建/编辑，同 tuple 的验证缓存在 5 分钟内 | 跳过 POST，直接带缓存 id | Passed → Saving |
| Idle | 表单 submit | 本地校验通过；编辑且 tuple 未变 | 直接 PATCH | Saving |
| Verifying | GET 返回 `passed` | — | 缓存 `verification_id`；调 create/update（带 id） | Passed → Saving |
| Verifying | GET 返回 `failed` | — | 保留表单值；面板 | Failed |
| Verifying | POST 409 `daemon_verification_unsupported` | — | 显示 warning 面板 | Unsupported |
| Verifying | POST 403/404、400、网络错误 | — | 错误面板（按 code） | RequestError |
| Verifying | 客户端 35s 仍 pending | 服务端 30s 未给终态 | 本地按 `timeout` 失败处理 | Failed |
| Verifying | 用户 Cancel / 关闭 | — | abort 请求；记录自然过期 | 关闭（Idle） |
| Passed | create/update 成功 | — | 现有 toast；`onSaved` / `onClose` | 关闭 |
| Passed | create/update 409 `verification_required` | 记录被消费 / 超 5 分钟 | 丢弃缓存 | Failed（过期文案） |
| Passed | create/update 重名 409 | — | 现有字段错误；保留缓存 | Idle |
| Failed | 点「重新验证」 | — | 用同一 tuple 新建验证 | Verifying |
| Failed | 改 command / fixed args / machine | — | 清空失败面板 | Idle |
| Failed | 只改显示名/描述 | — | 面板保留 | Failed |
| Unsupported | 点「仍要创建 / 仍要保存」 | — | create/update，**不带** `verification_id` | Saving |
| RequestError | 点「重新验证」 | 仅网络/过期 | 重新 POST | Verifying |

### 3.2 tuple 与缓存

- **验证 tuple** = `daemon_id + runtime_type + protocol_family + command_name + fixed_args`（`fixed_args` 顺序敏感）。`display_name`、`description` 不在其中（BR-1）。
- **客户端缓存**：`{ verificationId, signature }`。同签名、5 分钟内的重复提交（例如修完重名后再次保存）复用，不重新探测。
- 任何 tuple 字段变化 → 清缓存、回 Idle；只改显示名/描述 → 缓存保留。
- 服务端仍独立比较 tuple 并一次性消费记录；客户端缓存只影响体验，不构成信任边界。

## 4. 页面结构

验证状态区放在**页脚容器内部、按钮行上方**，不放进表单滚动区：

```
┌──────────────────────────────────────────────────────────────┐ 672px (sm:max-w-2xl)
│ Header  border-b  px-6 py-5                                  │
│  [server] New custom runtime / Edit custom runtime      [×]  │
│  Only <machine> will register this custom command.           │
│  View setup guide ↗                                          │
├──────────────────────────────────────────────────────────────┤
│ Form  overflow-y-auto  px-6 py-5  space-y-4                  │
│  STEP 2 OF 2 / Configure the runtime                         │
│  Base runtime   [Codex]  (locked)                            │
│  Display name   [________________________]                   │
│  Command        [________________________]                   │
│                 [Executable: … / Args: …]                    │
│  Description    [________________________]                   │
├──────────────────────────────────────────────────────────────┤
│ Footer  shrink-0  border-t  bg-muted/30  px-6 py-3  space-y-3│
│  ┌ Verification region (only when active) ────────────────┐  │
│  │ verifying / failed / unsupported / passed / request    │  │
│  └────────────────────────────────────────────────────────┘  │
│  [← Back]                            [Cancel] [Primary]      │
└──────────────────────────────────────────────────────────────┘
```

**为什么放页脚而不是表单里**

1. 用户刚点的按钮在页脚，结果出现在按钮正上方，视线不需要回到表单顶部。
2. `shrink-0`：表单再长也不会把失败原因滚出视野；失败面板的技术详情自己内部滚动。
3. 失败面板与提交按钮同属一个动作区：失败时页脚只留 Cancel，面板里的「重新验证」成为唯一主操作，不会出现两个主按钮。
4. 不改变现有表单结构（`handleSubmit`、字段、预览、页脚按钮都可原位复用）。

**布局约束**

- 面板最大高度约 220px（含技术详情展开），技术详情输出区 `max-h-24 overflow-y-auto`，永不撑破 88% 高的弹窗。
- 窄屏（`sm` 以下）与 web/desktop 无关：Dialog 本身已是单列，面板内容自然换行；机器名与阶段名一行放不下时，机器名换到下一行（mockup 2 已按换行后的形态标注）。
- 面板出现/消失只改变页脚高度，表单区域高度随之变化，滚动位置不重置。

## 5. 组件拆分

| 文件 / 组件 | 层 | 职责 | 是否共享 |
| --- | --- | --- | --- |
| `packages/views/runtimes/components/runtime-profiles-dialog.tsx`（改） | views | 状态机宿主：`ProfileDetailsForm` 持有验证状态、tuple 比较、提交编排；复用 `submitting` | web + desktop |
| `packages/views/runtimes/components/profile-verification-panel.tsx`（新） | views | 纯展示：verifying / failed / unsupported / passed / request error 五种面板；不做请求 | web + desktop |
| `packages/views/runtimes/components/profile-verification.ts`（新） | views | 纯函数：`verificationSignature()`、`needsVerification()`、`stageCopyKey()`、`errorCopyKey()`、状态 reducer/守卫 | web + desktop，可单测 |
| `packages/core/runtimes/profiles.ts`（改） | core | `useVerifyRuntimeProfile()`：POST + 1s 轮询 + 35s 兜底 + abort；返回终态与 `verification_id`；错误 code 归一 | web + desktop |
| `packages/core/types/agent.ts`、`api/schemas.ts`、`api/client.ts`（改） | core | `RuntimeProfileVerification` 类型/schema、两个接口方法；未知 stage 用 `.catch("unknown")` | web + desktop |
| `packages/views/locales/*/runtimes.json`（9 个，改） | views | `profiles.verification.*`（见第 9 节） | 9 locale |
| `apps/web` / `apps/desktop` | — | **不改**。两端已挂同一个 `RuntimesPage` / `RuntimeProfilesDialog`，desktop 只多注入 `localDaemonId` | — |

**组件契约（供实现对齐）**

```ts
type VerificationPanelState =
  | { kind: "verifying"; command: string; machine: string | null; slow: boolean }
  | { kind: "passed"; machine: string | null }
  | { kind: "failed"; stage: string; machine: string | null; version?: string | null; detail?: string | null; serverReason?: string | null }
  | { kind: "unsupported"; machine: string | null }
  | { kind: "error"; code: "network" | "permission" | "machine_missing" | "expired" | "generic"; machine: string | null };

<ProfileVerificationPanel
  state={panelState}
  mode={mode}                 // create | edit，只影响旧 daemon 的主按钮文案
  onRetry={startVerification}
  onContinueAnyway={createWithoutVerification}
/>
```

状态机的请求细节不放进展示组件，便于 views 测试只断言 UI 与回调。

## 6. 状态规格

### 6.1 Idle

- 无状态区。页脚保持今天的两按钮/三按钮布局。
- 编辑且 tuple 未变：不显示任何「将跳过验证」的提示。跳过是默认行为，不需要解释；解释反而让用户以为漏了一步。

### 6.2 Verifying（验证中）

| 元素 | 规格 |
| --- | --- |
| 状态区 | `role="status" aria-live="polite"`；`Loader2`（`text-info`，`size-4`，现有 spin）；标题 `Verifying {{command}}…`；副文案 `Waiting for {{machine}} to respond. This can take up to 30 seconds.` |
| 10s 后 | 副文案替换为 `Still waiting for {{machine}}…`（不新增一行，避免跳动） |
| 表单 | 全部输入 `disabled`：显示名、命令、描述、机器选择（编辑旧 profile 时）。验证记录绑定这组参数，不能让它在飞行中变化 |
| 主按钮 | `disabled` + spinner + `aria-busy` + `aria-describedby` 指向状态区；文案 `Verifying...` |
| Back | `disabled`；避免回到第 1 步丢失草稿与在途验证 |
| Cancel | **保持可用**；关闭即放弃，请求 abort，记录按 TTL 过期 |
| 焦点 | 开始验证时移到状态区（`tabIndex={-1}`） |
| 防重 | `handleSubmit` 顶部守卫 `verifying || submitting`；禁用按钮之外的 Enter 隐式提交也走同一守卫 |

### 6.3 Passed → Saving（通过并创建）

| 元素 | 规格 |
| --- | --- |
| 状态区 | `CircleCheck`（`text-success`）；标题 `Verification passed`；副文案 `The command runs on {{machine}}.`（只陈述探测结果，不承诺在线/可用） |
| 表单 | 保持 disabled（tuple 已锁定），避免「成功行说旧命令、输入框已改成新命令」的错位 |
| Back | `disabled`；不回到第 1 步，避免丢失正在提交的表单 |
| 主按钮 | 复用现有 `creating` / `saving` 文案 + spinner + disabled |
| Cancel | 与今天一致保持可用（不改变现有行为）；关闭不会取消已经发出的服务端写入。验证阶段的 30s 里同样保持可用 |
| 关闭 | 请求成功 → 现有 toast + `onSaved` + 关闭；不额外弹验证成功的 toast |
| 注册窗口 | 沿用 45s pending 语义；此窗口内不显示失败告警（FR-3） |
| 无最小展示时长 | 创建很快时成功行可能一闪而过，由 toast 兜底；不人为延迟关闭 |

### 6.4 Failed（验证失败）

**面板解剖**（从上到下）：

1. **标题行**：`AlertTriangle`（`text-destructive`）+ 阶段可读名（`text-body font-medium text-destructive`）。阶段名是标题，不是技术枚举。
2. **机器行**：`Machine · <machine>`（`text-caption text-muted-foreground`）。机器名缺失时显示「目标机器」，绝不猜。
3. **原因句**：一句本地化文案，给出下一步动作；`text-caption leading-[18px] text-foreground`。
4. **技术详情**（默认折叠）：`Stage: <raw>`、`Output:`（服务端已截断 ≤500 字符，UI `max-h-24` 内滚）、有版本时 `Detected version:`。原生 `<details>` 或 `Collapsible`，触发器是 ghost 文本按钮 + chevron。
5. **重新验证**：面板右下角，`Button size="sm"`（default）。失败态页脚不显示第二个主按钮。

**阶段映射（v1 实际产出）**

| stage | 标题 key | 原因 key | v1 产生 | AC |
| --- | --- | --- | --- | --- |
| `machine_offline` | `stage_machine_offline` | `reason_machine_offline` / `reason_machine_offline_edit` | 是（服务端立即判定） | AC-4 / FR-8 |
| `command_not_found` | `stage_command_not_found` | `reason_command_not_found` | 是 | AC-2 |
| `not_executable` | `stage_not_executable` | `reason_not_executable` | 是 | AC-3 |
| `version_too_low` | `stage_version_too_low` | `reason_version_too_low` | 是 | AC-3 |
| `timeout` | `stage_timeout` | `reason_timeout` | 是（30s） | AC-7 / BR-3 |
| 其它任意值 | `stage_unknown` | `reason_unknown` | 兜底 | — |
| `auth_failed` | — | — | **否**（v1 深度不产生；不发文案） | — |
| `protocol_handshake_failed` | — | — | **否**（保留，OP-2 选握手时再加） | — |

**服务端 `reason` 的处理**：主文案一律由 `stage` 映射到本地化 key；服务端的 `reason` 是诊断文本，只在「未知 stage」时作为兜底句，或放进技术详情。不要把服务端英文直接渲染在主面板上（9 locale 会穿帮）。

**交互细节**

- 修改 command / fixed args / machine → 面板立即消失、页脚主按钮恢复；不要求用户点「关闭」。
- 只改显示名/描述 → 面板保留（失败原因仍然成立）。
- 重试时表单值原样保留（FR-5）；重试期间字段再次锁定。
- `role="alert"`；失败时焦点移到面板标题（`tabIndex={-1}`）。

### 6.5 Unsupported（老 daemon）

| 元素 | 规格 |
| --- | --- |
| 面板 | `border-warning/40 bg-warning/5`；`Info`（`text-warning`）；标题 `This machine can't verify commands` |
| 正文 | 说明机器名、为什么不能验证、降级后会发生什么（后台注册；失败会在运行时列表显示注册错误） |
| 升级指引 | 文本链接 `How to upgrade the daemon`，新窗口打开 daemon-runtimes 文档 |
| 主按钮 | `Create anyway` / `Save anyway`（default）；创建/更新时**不带** `verification_id` |
| 重试 | 不提供（重试仍是 409） |
| 字段 | 保持可编辑；改命令/参数后面板保留（能力问题与参数无关）；**改归属机器则清空面板回 Idle**，因为新机器可能支持验证，不能沿用旧机器的「仍要保存」 |
| 焦点 | `role="alert"`；焦点移到面板标题 |

### 6.6 RequestError（请求层失败）

不是 daemon 阶段，不显示 stage 表；同一面板骨架，标题用 `failed_title` 或阶段通用标题，原因用对应 key：

| code | 触发 | 原因 key | 重试 | 主按钮 |
| --- | --- | --- | --- | --- |
| `network` | POST/GET 网络错误 | `error_network` | 有 | 面板内「重新验证」 |
| `permission` | 403/404 | `error_permission` | 无 | 禁用；页脚只留 Cancel |
| `machine_missing` | 400（无机器/无法解析归属） | `error_machine_missing` | 无 | 禁用；页脚只留 Cancel |
| `expired` | 409 `runtime_profile_verification_required` | `error_expired` | 有 | 面板内「重新验证」 |
| `generic` | 其它 | `error_generic` | 有 | 面板内「重新验证」 |

### 6.7 编辑：只改显示名

- 不出现状态区、不调验证接口、不增加等待。页脚就是今天的 `Save changes`。
- 改 command / fixed args / 归属机器 → 与创建完全相同的状态机。
- 判断在 `handleSubmit` 里用 `verificationSignature(profile) === verificationSignature(next)`；服务端仍独立比较，客户端判断只用于选路径（防绕过在服务端）。

## 7. 空态、加载态、无权限态

| 场景 | 表现 | 与本次改动的关系 |
| --- | --- | --- |
| 无自定义运行时 | 现有 `EmptyCustomState`（Create your first custom runtime）不变 | 不改 |
| profile 列表加载中 | 现有 `Loader2` 居中加载不变 | 不改 |
| 验证进行中 | 6.2 的 `verifying` 状态区；不是骨架屏 | 新增 |
| 无已注册机器 | 创建入口本身来自机器详情；管理弹窗创建若服务端无法解析机器 → `machine_missing` 错误面板，提示先连接该机器 daemon | 新增文案 |
| 无权限（普通成员） | 沿用现有 `canAddRuntime`：入口不展示；直连接口 403/404 → 防御性 `permission` 面板（无重试），表单不可提交 | 新增防御分支 |
| 内置 / 远程 / Qoder | 不受影响 | AC-9 |

## 8. 设计标注

### 8.1 尺寸与排版

| 元素 | 规格 | 依据 |
| --- | --- | --- |
| 状态区容器 | 页脚内 `display:flex; flex-direction:column; gap:12px`；随页脚 `px-6 py-3` | 现有页脚 `:1089-1115` |
| 面板 | `rounded-md border px-3 py-2.5`；内部 `gap-2`～`gap-2.5` | 现有 warning box（`delete-runtime-dialog.tsx:246-259`） |
| 面板标题 | `text-body`（14/20）`font-medium` | `--text-body` |
| 机器行 / 原因行 | `text-caption`（12/16 或 12/18） | `--text-caption` |
| 技术详情 | `text-micro`（11/15），值用 `font-mono`；输出块 `max-h-24 overflow-y-auto whitespace-pre-wrap break-words` | `--text-micro` |
| 主按钮 | `size="sm"`：h 28px，`text-label` 13/18，`px-2.5` | `--button-height-sm` |
| 面板内重试 | `size="sm"` default，右对齐 | Button 文档：一个 dialog 一个主操作 |
| 图标 | `size-4`（16px）；spinner 14px 与按钮内图标一致 | 现有 `Loader2` / `AlertTriangle` / `Info` / `CircleCheck` |

### 8.2 颜色与语义

| 状态 | 边框 | 背景 | 图标 | 标题文本 |
| --- | --- | --- | --- | --- |
| verifying | `border`（默认） | `bg-background` | `text-info` | `text-foreground` |
| failed | `border-destructive/30` | `bg-destructive/5` | `text-destructive` | `text-destructive` |
| unsupported | `border-warning/40` | `bg-warning/5` | `text-warning` | `text-foreground` |
| passed | `border-success/30` | `bg-success/5` | `text-success` | `text-foreground` |

- 正文不使用 `text-warning`（黄色小字在浅底对比度不足）；warning 只给图标与边框，正文用 `text-foreground`。
- 所有状态都同时有图标 + 文本，不靠颜色单独传达。
- 颜色全部来自 `packages/ui/styles` 的语义 token，不写十六进制。

### 8.3 动效

| 变化 | 做法 | reduced motion |
| --- | --- | --- |
| 状态区出现/消失（页脚高度变化） | motion 容器做 `height + opacity` 150–200ms `UI_EASE_OUT`，**只在尺寸变化期间** `overflow:hidden`，结束时 `transitionEnd: { overflow: "visible" }`（`ChatBarChip` 同款），避免永久裁掉重试按钮/详情触发器的焦点环 | 直接切换，同一帧到终态 |
| verifying → failed/passed 内容切换 | 同一槽位直接替换；高度由上面的容器补间 | 同一帧 |
| spinner | 复用现有 `Loader2` + `animate-spin`；不新增循环动画 | 文案 + `aria-busy` 仍表达忙碌 |
| 颜色状态变化 | `transition-colors` 150ms | 无过渡 |

不做进度条/百分比：服务端只暴露 pending 与终态，UI 不发明中间阶段。

### 8.4 可访问性

- verifying / passed：`role="status" aria-live="polite"`；failed / unsupported / request error：`role="alert"`。
- 开始验证、失败、降级三种情况都把焦点移到状态区标题（`tabIndex={-1}`）；成功不抢焦点，随后的 toast 由 sonner 播报。
- 主按钮禁用用 `disabled` + `aria-busy`，不只用视觉样式。
- 技术详情触发器是原生按钮/`<summary>`，有 `aria-expanded` 与可见焦点环。
- 字段锁定用 `disabled`（不只是 `readOnly`），确保 Tab 顺序跳过。
- 机器名、命令名作为文本出现，不用 placeholder 承载信息。

## 9. 9 个 locale 文案

- 位置：`packages/views/locales/<locale>/runtimes.json` → `profiles.verification`。
- 9 个 locale：`en`、`zh-Hans`、`zh-Hant`、`ja`、`ko`、`es`、`fr`、`pt-BR`、`ru`。
- 插值：`{{command}}`、`{{machine}}`；所有 locale 的占位符集合与英文一致（已用脚本校验）。
- 9 个 locale 的完整文案在 `verification-locales.json` 中集中给出，可直接按 locale 粘贴；`parity.test.ts` 会检查键集合。

### 9.1 键位说明

| key | 占位符 | 使用位置 |
| --- | --- | --- |
| `verifying_title` | `{{command}}` | 验证中标题（含命令） |
| `verifying_hint` | `{{machine}}` | 验证中副文案（机器名 + 30 秒） |
| `verifying_slow_hint` | `{{machine}}` | 超过 10 秒后替换副文案 |
| `verifying_button` | — | 主按钮验证中文案 |
| `passed_title` | — | 验证通过标题 |
| `passed_hint` | `{{machine}}` | 验证通过副文案（只陈述命令可运行） |
| `failed_title` | — | 通用失败标题 / 请求层错误标题 |
| `stage_machine_offline` | — | 阶段标题：机器离线 |
| `stage_command_not_found` | — | 阶段标题：命令未找到 |
| `stage_not_executable` | — | 阶段标题：命令无法运行 |
| `stage_version_too_low` | — | 阶段标题：版本过低 |
| `stage_timeout` | — | 阶段标题：验证超时 |
| `stage_unknown` | — | 阶段标题：未知/兜底 |
| `reason_machine_offline` | `{{machine}}` | 原因：机器离线（创建） |
| `reason_machine_offline_edit` | `{{machine}}` | 原因：机器离线（编辑） |
| `reason_command_not_found` | `{{command}}`, `{{machine}}` | 原因：命令未找到 |
| `reason_not_executable` | `{{command}}`, `{{machine}}` | 原因：命令无法运行 |
| `reason_version_too_low` | `{{command}}`, `{{machine}}` | 原因：版本过低 |
| `reason_timeout` | `{{machine}}` | 原因：验证超时 |
| `reason_unknown` | `{{command}}`, `{{machine}}` | 原因：未知 stage 兜底 |
| `machine_label` | — | 机器行标签 |
| `machine_unknown` | — | 机器名缺失时的占位 |
| `details_toggle` | — | 技术详情折叠触发器 |
| `details_stage` | — | 技术详情：阶段 |
| `details_output` | — | 技术详情：原始输出 |
| `details_version` | — | 技术详情：检测到的版本 |
| `retry` | — | 重新验证按钮 |
| `legacy_title` | — | 老 daemon 警告标题 |
| `legacy_body` | `{{machine}}` | 老 daemon 警告正文 |
| `legacy_upgrade` | — | 升级指引链接 |
| `legacy_create_anyway` | — | 老 daemon 显式创建 |
| `legacy_save_anyway` | — | 老 daemon 显式保存 |
| `error_network` | — | 请求层错误：网络 |
| `error_permission` | — | 请求层错误：无权限 |
| `error_machine_missing` | — | 请求层错误：无机器 |
| `error_expired` | — | 请求层错误：验证过期/已消费 |
| `error_generic` | — | 请求层错误：其它 |

### 9.2 各 locale 文案

以下对象直接放进对应 `runtimes.json` 的 `profiles.verification`（只取花括号内的内容）。

#### `en`

```json
{
  "verifying_title": "Verifying {{command}}…",
  "verifying_hint": "Waiting for {{machine}} to respond. This can take up to 30 seconds.",
  "verifying_slow_hint": "Still waiting for {{machine}}…",
  "verifying_button": "Verifying...",
  "passed_title": "Verification passed",
  "passed_hint": "The command runs on {{machine}}.",
  "failed_title": "Couldn't verify this command",
  "stage_machine_offline": "Machine offline",
  "stage_command_not_found": "Command not found",
  "stage_not_executable": "Command can't run",
  "stage_version_too_low": "Version too low",
  "stage_timeout": "Verification timed out",
  "stage_unknown": "Verification failed",
  "reason_machine_offline": "{{machine}} isn't online. Bring it online, then verify again. Until then the runtime can't be created.",
  "reason_machine_offline_edit": "{{machine}} isn't online. Bring it online, then verify again. Until then changes can't be saved.",
  "reason_command_not_found": "Multica couldn't find {{command}} on {{machine}}. Check the spelling or use an absolute path.",
  "reason_not_executable": "{{command}} couldn't be started on {{machine}}, or it exited with an error. Make sure it runs from a terminal there.",
  "reason_version_too_low": "{{command}} on {{machine}} is older than Multica requires. Update it, then verify again.",
  "reason_timeout": "{{machine}} didn't respond within 30 seconds. Check that its daemon is running, then try again.",
  "reason_unknown": "Multica couldn't verify {{command}} on {{machine}}.",
  "machine_label": "Machine",
  "machine_unknown": "Target machine",
  "details_toggle": "Technical details",
  "details_stage": "Stage",
  "details_output": "Output",
  "details_version": "Detected version",
  "retry": "Verify again",
  "legacy_title": "This machine can't verify commands",
  "legacy_body": "The daemon on {{machine}} is an older version, so Multica can't check the command before creating the runtime. It will still be registered in the background; if the command doesn't work, the runtime list shows a registration error.",
  "legacy_upgrade": "How to upgrade the daemon",
  "legacy_create_anyway": "Create anyway",
  "legacy_save_anyway": "Save anyway",
  "error_network": "Couldn't reach the server to verify the command. Check your connection and try again.",
  "error_permission": "You don't have permission to add custom runtimes.",
  "error_machine_missing": "No machine is available to verify this command. Connect the machine's daemon first.",
  "error_expired": "The verification expired before the runtime was saved. Verify again.",
  "error_generic": "The command couldn't be verified. Try again."
}
```

#### `zh-Hans`

```json
{
  "verifying_title": "正在验证 {{command}}…",
  "verifying_hint": "等待 {{machine}} 响应，最长需要 30 秒。",
  "verifying_slow_hint": "仍在等待 {{machine}} 响应…",
  "verifying_button": "正在验证...",
  "passed_title": "验证通过",
  "passed_hint": "命令可在 {{machine}} 上运行。",
  "failed_title": "无法验证此命令",
  "stage_machine_offline": "机器不在线",
  "stage_command_not_found": "未找到命令",
  "stage_not_executable": "命令无法运行",
  "stage_version_too_low": "版本过低",
  "stage_timeout": "验证超时",
  "stage_unknown": "验证失败",
  "reason_machine_offline": "{{machine}} 不在线。请让机器上线后重新验证；在此之前无法创建该运行时。",
  "reason_machine_offline_edit": "{{machine}} 不在线。请让机器上线后重新验证；在此之前无法保存更改。",
  "reason_command_not_found": "在 {{machine}} 上找不到 {{command}}。请检查拼写，或填写绝对路径。",
  "reason_not_executable": "{{command}} 在 {{machine}} 上无法启动，或启动后报错退出。请确认它能在该机器的终端中运行。",
  "reason_version_too_low": "{{machine}} 上的 {{command}} 版本低于 Multica 的要求。请升级后重新验证。",
  "reason_timeout": "{{machine}} 在 30 秒内没有响应。请确认其守护进程正在运行，然后重试。",
  "reason_unknown": "无法在 {{machine}} 上验证 {{command}}。",
  "machine_label": "机器",
  "machine_unknown": "目标机器",
  "details_toggle": "技术详情",
  "details_stage": "阶段",
  "details_output": "输出",
  "details_version": "检测到的版本",
  "retry": "重新验证",
  "legacy_title": "此机器无法验证命令",
  "legacy_body": "{{machine}} 上的守护进程版本过旧，无法在创建运行时前检查命令。运行时仍会在后台注册；如果命令不可用，运行时列表会显示注册错误。",
  "legacy_upgrade": "如何升级守护进程",
  "legacy_create_anyway": "仍要创建",
  "legacy_save_anyway": "仍要保存",
  "error_network": "无法连接服务器进行验证。请检查网络后重试。",
  "error_permission": "你没有添加自定义运行时的权限。",
  "error_machine_missing": "没有可用于验证的机器。请先连接该机器的守护进程。",
  "error_expired": "验证结果在保存运行时前已过期。请重新验证。",
  "error_generic": "无法验证此命令。请重试。"
}
```

#### `zh-Hant`

```json
{
  "verifying_title": "正在驗證 {{command}}…",
  "verifying_hint": "等待 {{machine}} 回應，最長需要 30 秒。",
  "verifying_slow_hint": "仍在等待 {{machine}} 回應…",
  "verifying_button": "正在驗證...",
  "passed_title": "驗證通過",
  "passed_hint": "命令可在 {{machine}} 上執行。",
  "failed_title": "無法驗證此命令",
  "stage_machine_offline": "機器離線",
  "stage_command_not_found": "找不到命令",
  "stage_not_executable": "命令無法執行",
  "stage_version_too_low": "版本過舊",
  "stage_timeout": "驗證逾時",
  "stage_unknown": "驗證失敗",
  "reason_machine_offline": "{{machine}} 離線。請讓機器上線後重新驗證；在此之前無法建立此執行時。",
  "reason_machine_offline_edit": "{{machine}} 離線。請讓機器上線後重新驗證；在此之前無法儲存變更。",
  "reason_command_not_found": "在 {{machine}} 上找不到 {{command}}。請檢查拼寫，或填寫絕對路徑。",
  "reason_not_executable": "{{command}} 在 {{machine}} 上無法啟動，或啟動後發生錯誤而結束。請確認它能在該機器的終端機中執行。",
  "reason_version_too_low": "{{machine}} 上的 {{command}} 版本低於 Multica 的要求。請更新後重新驗證。",
  "reason_timeout": "{{machine}} 在 30 秒內沒有回應。請確認其守護程序正在執行，然後再試一次。",
  "reason_unknown": "無法在 {{machine}} 上驗證 {{command}}。",
  "machine_label": "機器",
  "machine_unknown": "目標機器",
  "details_toggle": "技術詳細資料",
  "details_stage": "階段",
  "details_output": "輸出",
  "details_version": "偵測到的版本",
  "retry": "重新驗證",
  "legacy_title": "此機器無法驗證命令",
  "legacy_body": "{{machine}} 上的守護程序版本過舊，無法在建立執行時前檢查命令。執行時仍會在背景註冊；如果命令無法使用，執行時清單會顯示註冊錯誤。",
  "legacy_upgrade": "如何升級守護程序",
  "legacy_create_anyway": "仍要建立",
  "legacy_save_anyway": "仍要儲存",
  "error_network": "無法連線至伺服器進行驗證。請檢查網路後再試一次。",
  "error_permission": "你沒有新增自訂執行時的權限。",
  "error_machine_missing": "沒有可用於驗證的機器。請先連線該機器的守護程序。",
  "error_expired": "驗證結果在儲存執行時前已過期。請重新驗證。",
  "error_generic": "無法驗證此命令。請再試一次。"
}
```

#### `ja`

```json
{
  "verifying_title": "{{command}} を検証中…",
  "verifying_hint": "{{machine}} の応答を待っています。最大 30 秒かかります。",
  "verifying_slow_hint": "{{machine}} の応答を引き続き待っています…",
  "verifying_button": "検証中…",
  "passed_title": "検証に成功しました",
  "passed_hint": "コマンドは {{machine}} で実行できます。",
  "failed_title": "コマンドを検証できませんでした",
  "stage_machine_offline": "マシンがオフラインです",
  "stage_command_not_found": "コマンドが見つかりません",
  "stage_not_executable": "コマンドを実行できません",
  "stage_version_too_low": "バージョンが古すぎます",
  "stage_timeout": "検証がタイムアウトしました",
  "stage_unknown": "検証に失敗しました",
  "reason_machine_offline": "{{machine}} はオンラインではありません。オンラインにしてから再検証してください。それまではランタイムを作成できません。",
  "reason_machine_offline_edit": "{{machine}} はオンラインではありません。オンラインにしてから再検証してください。それまでは変更を保存できません。",
  "reason_command_not_found": "{{machine}} で {{command}} が見つかりません。綴りを確認するか、絶対パスを指定してください。",
  "reason_not_executable": "{{machine}} で {{command}} を起動できなかったか、エラーで終了しました。そのマシンのターミナルで実行できるか確認してください。",
  "reason_version_too_low": "{{machine}} の {{command}} は Multica の要件より古いバージョンです。更新してから再検証してください。",
  "reason_timeout": "{{machine}} から 30 秒以内に応答がありませんでした。Daemon が実行中か確認して、再試行してください。",
  "reason_unknown": "{{machine}} で {{command}} を検証できませんでした。",
  "machine_label": "マシン",
  "machine_unknown": "対象のマシン",
  "details_toggle": "技術的な詳細",
  "details_stage": "ステージ",
  "details_output": "出力",
  "details_version": "検出されたバージョン",
  "retry": "再検証",
  "legacy_title": "このマシンではコマンドを検証できません",
  "legacy_body": "{{machine}} の Daemon は古いバージョンのため、ランタイムを作成する前にコマンドを確認できません。バックグラウンドでの登録は行われます。コマンドが動作しない場合は、ランタイム一覧に登録エラーが表示されます。",
  "legacy_upgrade": "Daemon のアップグレード方法",
  "legacy_create_anyway": "このまま作成",
  "legacy_save_anyway": "このまま保存",
  "error_network": "検証のためにサーバーへ接続できませんでした。接続を確認して再試行してください。",
  "error_permission": "カスタムランタイムを追加する権限がありません。",
  "error_machine_missing": "このコマンドを検証できるマシンがありません。先にマシンの Daemon を接続してください。",
  "error_expired": "ランタイムを保存する前に検証の有効期限が切れました。もう一度検証してください。",
  "error_generic": "コマンドを検証できませんでした。再試行してください。"
}
```

#### `ko`

```json
{
  "verifying_title": "{{command}} 검증 중…",
  "verifying_hint": "{{machine}}의 응답을 기다리는 중입니다. 최대 30초 걸릴 수 있습니다.",
  "verifying_slow_hint": "{{machine}}의 응답을 계속 기다리는 중…",
  "verifying_button": "검증 중…",
  "passed_title": "검증 통과",
  "passed_hint": "{{machine}}에서 명령을 실행할 수 있습니다.",
  "failed_title": "명령을 검증하지 못했습니다",
  "stage_machine_offline": "머신 오프라인",
  "stage_command_not_found": "명령을 찾을 수 없음",
  "stage_not_executable": "명령을 실행할 수 없음",
  "stage_version_too_low": "버전이 너무 낮음",
  "stage_timeout": "검증 시간 초과",
  "stage_unknown": "검증 실패",
  "reason_machine_offline": "{{machine}}이(가) 온라인 상태가 아닙니다. 머신을 온라인으로 전환한 후 다시 검증하세요. 그전에는 런타임을 만들 수 없습니다.",
  "reason_machine_offline_edit": "{{machine}}이(가) 온라인 상태가 아닙니다. 머신을 온라인으로 전환한 후 다시 검증하세요. 그전에는 변경 사항을 저장할 수 없습니다.",
  "reason_command_not_found": "{{machine}}에서 {{command}}을(를) 찾을 수 없습니다. 철자를 확인하거나 절대 경로를 입력하세요.",
  "reason_not_executable": "{{machine}}에서 {{command}}을(를) 시작하지 못했거나 오류로 종료되었습니다. 해당 머신의 터미널에서 실행되는지 확인하세요.",
  "reason_version_too_low": "{{machine}}의 {{command}} 버전이 Multica 요구 사항보다 낮습니다. 업데이트한 후 다시 검증하세요.",
  "reason_timeout": "{{machine}}이(가) 30초 안에 응답하지 않았습니다. Daemon이 실행 중인지 확인한 후 다시 시도하세요.",
  "reason_unknown": "{{machine}}에서 {{command}}을(를) 검증하지 못했습니다.",
  "machine_label": "머신",
  "machine_unknown": "대상 머신",
  "details_toggle": "기술 세부 정보",
  "details_stage": "단계",
  "details_output": "출력",
  "details_version": "감지된 버전",
  "retry": "다시 검증",
  "legacy_title": "이 머신에서는 명령을 검증할 수 없습니다",
  "legacy_body": "{{machine}}의 Daemon이 이전 버전이라 런타임을 만들기 전에 명령을 확인할 수 없습니다. 그래도 백그라운드에서 등록되며, 명령이 작동하지 않으면 런타임 목록에 등록 오류가 표시됩니다.",
  "legacy_upgrade": "Daemon 업그레이드 방법",
  "legacy_create_anyway": "그래도 만들기",
  "legacy_save_anyway": "그래도 저장",
  "error_network": "검증을 위해 서버에 연결하지 못했습니다. 연결을 확인한 후 다시 시도하세요.",
  "error_permission": "사용자 지정 런타임을 추가할 권한이 없습니다.",
  "error_machine_missing": "이 명령을 검증할 머신이 없습니다. 먼저 머신의 Daemon을 연결하세요.",
  "error_expired": "런타임을 저장하기 전에 검증이 만료되었습니다. 다시 검증하세요.",
  "error_generic": "명령을 검증하지 못했습니다. 다시 시도하세요."
}
```

#### `es`

```json
{
  "verifying_title": "Verificando {{command}}…",
  "verifying_hint": "Esperando la respuesta de {{machine}}. Puede tardar hasta 30 segundos.",
  "verifying_slow_hint": "Seguimos esperando a {{machine}}…",
  "verifying_button": "Verificando…",
  "passed_title": "Verificación correcta",
  "passed_hint": "El comando se ejecuta en {{machine}}.",
  "failed_title": "No se ha podido verificar el comando",
  "stage_machine_offline": "Máquina sin conexión",
  "stage_command_not_found": "Comando no encontrado",
  "stage_not_executable": "El comando no se puede ejecutar",
  "stage_version_too_low": "Versión demasiado antigua",
  "stage_timeout": "Se agotó el tiempo de verificación",
  "stage_unknown": "Error de verificación",
  "reason_machine_offline": "{{machine}} no está en línea. Conéctala y vuelve a verificar. Hasta entonces no se puede crear el runtime.",
  "reason_machine_offline_edit": "{{machine}} no está en línea. Conéctala y vuelve a verificar. Hasta entonces no se pueden guardar los cambios.",
  "reason_command_not_found": "Multica no encuentra {{command}} en {{machine}}. Revisa la ortografía o usa una ruta absoluta.",
  "reason_not_executable": "{{command}} no se ha podido iniciar en {{machine}} o ha terminado con un error. Comprueba que funciona en el terminal de esa máquina.",
  "reason_version_too_low": "La versión de {{command}} en {{machine}} es anterior a la que requiere Multica. Actualízala y vuelve a verificar.",
  "reason_timeout": "{{machine}} no ha respondido en 30 segundos. Comprueba que su daemon está en ejecución y vuelve a intentarlo.",
  "reason_unknown": "Multica no ha podido verificar {{command}} en {{machine}}.",
  "machine_label": "Máquina",
  "machine_unknown": "Máquina de destino",
  "details_toggle": "Detalles técnicos",
  "details_stage": "Fase",
  "details_output": "Salida",
  "details_version": "Versión detectada",
  "retry": "Verificar de nuevo",
  "legacy_title": "Esta máquina no puede verificar comandos",
  "legacy_body": "El daemon de {{machine}} es una versión anterior y no puede comprobar el comando antes de crear el runtime. Aun así se registrará en segundo plano; si el comando no funciona, la lista de runtimes mostrará un error de registro.",
  "legacy_upgrade": "Cómo actualizar el daemon",
  "legacy_create_anyway": "Crear de todos modos",
  "legacy_save_anyway": "Guardar de todos modos",
  "error_network": "No se ha podido contactar con el servidor para verificar el comando. Comprueba la conexión y vuelve a intentarlo.",
  "error_permission": "No tienes permiso para añadir runtimes personalizados.",
  "error_machine_missing": "No hay ninguna máquina disponible para verificar este comando. Conecta primero el daemon de la máquina.",
  "error_expired": "La verificación caducó antes de guardar el runtime. Vuelve a verificar.",
  "error_generic": "No se ha podido verificar el comando. Vuelve a intentarlo."
}
```

#### `fr`

```json
{
  "verifying_title": "Vérification de {{command}}…",
  "verifying_hint": "En attente de la réponse de {{machine}}. Cela peut prendre jusqu'à 30 secondes.",
  "verifying_slow_hint": "Toujours en attente de {{machine}}…",
  "verifying_button": "Vérification…",
  "passed_title": "Vérification réussie",
  "passed_hint": "La commande s'exécute sur {{machine}}.",
  "failed_title": "Impossible de vérifier cette commande",
  "stage_machine_offline": "Machine hors ligne",
  "stage_command_not_found": "Commande introuvable",
  "stage_not_executable": "La commande ne peut pas s'exécuter",
  "stage_version_too_low": "Version trop ancienne",
  "stage_timeout": "Délai de vérification dépassé",
  "stage_unknown": "Échec de la vérification",
  "reason_machine_offline": "{{machine}} n'est pas en ligne. Remettez-la en ligne, puis relancez la vérification. D'ici là, le runtime ne peut pas être créé.",
  "reason_machine_offline_edit": "{{machine}} n'est pas en ligne. Remettez-la en ligne, puis relancez la vérification. D'ici là, les modifications ne peuvent pas être enregistrées.",
  "reason_command_not_found": "Multica ne trouve pas {{command}} sur {{machine}}. Vérifiez l'orthographe ou indiquez un chemin absolu.",
  "reason_not_executable": "{{command}} n'a pas pu démarrer sur {{machine}} ou s'est arrêté sur une erreur. Vérifiez qu'elle fonctionne dans un terminal sur cette machine.",
  "reason_version_too_low": "La version de {{command}} sur {{machine}} est antérieure à celle requise par Multica. Mettez-la à jour, puis relancez la vérification.",
  "reason_timeout": "{{machine}} n'a pas répondu en 30 secondes. Vérifiez que son daemon est en cours d'exécution, puis réessayez.",
  "reason_unknown": "Multica n'a pas pu vérifier {{command}} sur {{machine}}.",
  "machine_label": "Machine",
  "machine_unknown": "Machine cible",
  "details_toggle": "Détails techniques",
  "details_stage": "Étape",
  "details_output": "Sortie",
  "details_version": "Version détectée",
  "retry": "Vérifier à nouveau",
  "legacy_title": "Cette machine ne peut pas vérifier les commandes",
  "legacy_body": "Le daemon de {{machine}} est une version antérieure et ne peut pas vérifier la commande avant la création du runtime. Il sera tout de même enregistré en arrière-plan ; si la commande ne fonctionne pas, la liste des runtimes affichera une erreur d'enregistrement.",
  "legacy_upgrade": "Comment mettre à jour le daemon",
  "legacy_create_anyway": "Créer quand même",
  "legacy_save_anyway": "Enregistrer quand même",
  "error_network": "Impossible de joindre le serveur pour vérifier la commande. Vérifiez la connexion, puis réessayez.",
  "error_permission": "Vous n'avez pas l'autorisation d'ajouter des runtimes personnalisés.",
  "error_machine_missing": "Aucune machine n'est disponible pour vérifier cette commande. Connectez d'abord le daemon de la machine.",
  "error_expired": "La vérification a expiré avant l'enregistrement du runtime. Vérifiez à nouveau.",
  "error_generic": "Impossible de vérifier la commande. Réessayez."
}
```

#### `pt-BR`

```json
{
  "verifying_title": "Verificando {{command}}…",
  "verifying_hint": "Aguardando resposta de {{machine}}. Isso pode levar até 30 segundos.",
  "verifying_slow_hint": "Ainda aguardando {{machine}}…",
  "verifying_button": "Verificando...",
  "passed_title": "Verificação aprovada",
  "passed_hint": "O comando é executado em {{machine}}.",
  "failed_title": "Não foi possível verificar este comando",
  "stage_machine_offline": "Máquina offline",
  "stage_command_not_found": "Comando não encontrado",
  "stage_not_executable": "O comando não pode ser executado",
  "stage_version_too_low": "Versão muito antiga",
  "stage_timeout": "A verificação expirou",
  "stage_unknown": "Falha na verificação",
  "reason_machine_offline": "{{machine}} não está online. Coloque-a online e verifique novamente. Até lá, o runtime não pode ser criado.",
  "reason_machine_offline_edit": "{{machine}} não está online. Coloque-a online e verifique novamente. Até lá, as alterações não podem ser salvas.",
  "reason_command_not_found": "O Multica não encontrou {{command}} em {{machine}}. Verifique a grafia ou use um caminho absoluto.",
  "reason_not_executable": "{{command}} não iniciou em {{machine}} ou terminou com erro. Confirme que ele funciona no terminal dessa máquina.",
  "reason_version_too_low": "A versão de {{command}} em {{machine}} é anterior à exigida pelo Multica. Atualize-a e verifique novamente.",
  "reason_timeout": "{{machine}} não respondeu em 30 segundos. Verifique se o daemon está em execução e tente novamente.",
  "reason_unknown": "O Multica não conseguiu verificar {{command}} em {{machine}}.",
  "machine_label": "Máquina",
  "machine_unknown": "Máquina de destino",
  "details_toggle": "Detalhes técnicos",
  "details_stage": "Etapa",
  "details_output": "Saída",
  "details_version": "Versão detectada",
  "retry": "Verificar novamente",
  "legacy_title": "Esta máquina não pode verificar comandos",
  "legacy_body": "O daemon em {{machine}} é uma versão mais antiga e não consegue verificar o comando antes de criar o runtime. Ele ainda será registrado em segundo plano; se o comando não funcionar, a lista de runtimes mostrará um erro de registro.",
  "legacy_upgrade": "Como atualizar o daemon",
  "legacy_create_anyway": "Criar mesmo assim",
  "legacy_save_anyway": "Salvar mesmo assim",
  "error_network": "Não foi possível acessar o servidor para verificar o comando. Verifique sua conexão e tente novamente.",
  "error_permission": "Você não tem permissão para adicionar runtimes personalizados.",
  "error_machine_missing": "Nenhuma máquina está disponível para verificar este comando. Conecte o daemon da máquina primeiro.",
  "error_expired": "A verificação expirou antes de o runtime ser salvo. Verifique novamente.",
  "error_generic": "Não foi possível verificar o comando. Tente novamente."
}
```

#### `ru`

```json
{
  "verifying_title": "Проверка {{command}}…",
  "verifying_hint": "Ожидание ответа от {{machine}}. Это может занять до 30 секунд.",
  "verifying_slow_hint": "Всё ещё ждём ответа от {{machine}}…",
  "verifying_button": "Проверка…",
  "passed_title": "Проверка пройдена",
  "passed_hint": "Команда выполняется на {{machine}}.",
  "failed_title": "Не удалось проверить команду",
  "stage_machine_offline": "Машина не в сети",
  "stage_command_not_found": "Команда не найдена",
  "stage_not_executable": "Команду не удалось запустить",
  "stage_version_too_low": "Слишком старая версия",
  "stage_timeout": "Время проверки истекло",
  "stage_unknown": "Ошибка проверки",
  "reason_machine_offline": "{{machine}} не в сети. Включите машину и повторите проверку. До этого среду выполнения нельзя создать.",
  "reason_machine_offline_edit": "{{machine}} не в сети. Включите машину и повторите проверку. До этого изменения нельзя сохранить.",
  "reason_command_not_found": "Multica не нашла {{command}} на {{machine}}. Проверьте написание или укажите абсолютный путь.",
  "reason_not_executable": "{{command}} не запустилась на {{machine}} или завершилась с ошибкой. Убедитесь, что она работает в терминале этой машины.",
  "reason_version_too_low": "Версия {{command}} на {{machine}} ниже требуемой Multica. Обновите её и повторите проверку.",
  "reason_timeout": "{{machine}} не ответила за 30 секунд. Проверьте, что её демон запущен, и повторите попытку.",
  "reason_unknown": "Multica не удалось проверить {{command}} на {{machine}}.",
  "machine_label": "Машина",
  "machine_unknown": "Целевая машина",
  "details_toggle": "Технические подробности",
  "details_stage": "Этап",
  "details_output": "Вывод",
  "details_version": "Обнаруженная версия",
  "retry": "Проверить снова",
  "legacy_title": "Эта машина не может проверять команды",
  "legacy_body": "На {{machine}} установлен старый демон, поэтому Multica не может проверить команду до создания среды выполнения. Она всё равно будет зарегистрирована в фоне; если команда не работает, в списке сред появится ошибка регистрации.",
  "legacy_upgrade": "Как обновить демон",
  "legacy_create_anyway": "Всё равно создать",
  "legacy_save_anyway": "Всё равно сохранить",
  "error_network": "Не удалось связаться с сервером для проверки команды. Проверьте подключение и повторите попытку.",
  "error_permission": "У вас нет прав на добавление пользовательских сред выполнения.",
  "error_machine_missing": "Нет машины, доступной для проверки этой команды. Сначала подключите демон машины.",
  "error_expired": "Срок действия проверки истёк до сохранения среды выполнения. Проверьте снова.",
  "error_generic": "Не удалось проверить команду. Повторите попытку."
}
```


## 10. 契约依赖（UI 侧需要后端保证的字段/码）

| 项 | UI 需要 | 现状 / 设计 | 备注 |
| --- | --- | --- | --- |
| `verification.machine_name` | 失败面板、老 daemon 警告都要显示机器名 | 设计的响应只有 `id/status/stage?/reason?/detail?/version?` | **P0 补充**：服务端从该 daemon 的运行时行取展示名（与 `buildRuntimeMachines` 同源）。缺失时 UI 回退到 prop / profile 映射 /「目标机器」 |
| `verification.daemon_id` | 诊断与机器名映射 | 记录本身已有 `daemon_id` | 建议一并返回，纯增量 |
| 409 unsupported body | 老 daemon 警告里的机器名 | 设计只写了 `code` | 建议带 `daemon_id` + `machine_name`；否则「管理弹窗新建」入口只能显示泛称 |
| 错误 code | 区分网络/权限/无机器/过期 | 设计：`daemon_verification_unsupported`、`runtime_profile_verification_required` | 建议 400 无机器也带稳定 code（如 `runtime_profile_machine_unresolved`），UI 才能精确映射 `machine_missing` |
| stage 值 | 本地化映射 | `machine_offline / command_not_found / not_executable / version_too_low / timeout`；保留 `auth_failed`、`protocol_handshake_failed` | 未知值必须落到 `unknown` 兜底，不能白屏 |
| 30s | 文案写 30 秒；客户端 35s 兜底 | 设计：服务端 30s 惰性超时 | 两端都以服务端终态为准；客户端兜底只防请求悬挂 |
| `verification_id` | create/update 带通过记录 | 设计已定 | 失败重试、重名修复后复用缓存 |
| 老 daemon 创建 | 「仍要创建」不带 `verification_id` | 设计：无能力放行 | 服务端按能力位放行，不静默 |

## 11. AC 追溯

| 需求 | UI 落点 | 状态 / mockup |
| --- | --- | --- |
| FR-2 验证中禁用提交 | 全部输入 disabled；主按钮 disabled + spinner + aria-busy；`handleSubmit` 守卫 | 6.2 / mockup 1 |
| FR-3 通过后创建、注册中不报错 | 成功行 + 现有 creating；关闭后 45s pending 语义不变 | 6.3 / mockup 4 |
| FR-4 失败展示机器/阶段/截断原因 | 失败面板：标题=阶段名、机器行、原因句、技术详情（≤500 字符、内滚） | 6.4 / mockup 2、3 |
| FR-5 重新验证、保留表单 | 面板内「重新验证」；字段值不清空 | 6.4 / mockup 2 |
| FR-6 编辑同样验证 | tuple 比较；变化走同一状态机 | 3.2、6.7 / mockup 6 |
| FR-7 权限 | 入口沿用 `canAddRuntime`；防御性 permission 面板 | 第 7 节 |
| FR-8 机器离线明示 | `machine_offline` 阶段 + 「在此之前无法创建/保存」 | mockup 3 |
| BR-1 只验命令与参数 | tuple 不含显示名/描述 | 3.2 |
| BR-3 超时 | `timeout` 阶段 + 30s 文案 + 重试 | mockup 3 |
| BR-4 在线仍以心跳为准 | 成功文案只说「命令可运行」，不说「在线/可用」 | 6.3 |
| BR-5 / AC-8 老 daemon | warning + 升级指引 + 「仍要创建」；旧失败链路兜底 | 6.5 / mockup 5 |
| AC-1 成功 | verifying → passed → creating → toast；P90 ≤30s 由服务端决定 | mockup 1、4 |
| AC-2 命令不存在 | `command_not_found` 标题/原因/重试 | mockup 2 |
| AC-3 不可调用/版本低 | `not_executable` / `version_too_low` | mockup 3 |
| AC-4 机器离线 | `machine_offline` + 硬拦截文案 | mockup 3 |
| AC-5 编辑改坏命令 | 与创建同一失败面板；不允许保存 | 6.7 |
| AC-6 权限 | 入口隐藏；403 防御面板 | 第 7 节 |
| AC-7 超时 | `timeout` + 重试 | mockup 3 |
| AC-9 回归 | 组件共享、无平台分支；内置/远程/Qoder 未触碰 | 第 5 节 |
| RISK-4 通过≠永久可用 | 文案只承诺「命令可运行」；不写在线/额度/登录 | 6.3、第 9 节文案 |

## 12. 实现顺序建议（UI 部分）

1. core：类型 + zod schema（未知 stage `.catch("unknown")`）+ `useVerifyRuntimeProfile`（POST/轮询/35s/abort）+ create/update 的 `verification_id` 字段。
2. views 纯函数：`verificationSignature`、`needsVerification`、`stageCopyKey`、`errorCopyKey`（先写单测）。
3. `ProfileVerificationPanel` 五种状态 + 技术详情折叠。
4. `ProfileDetailsForm.handleSubmit` 编排：本地校验 → 判断是否需要验证 → 验证 → 终态 → create/update（带/不带 id）；失败重置规则。
5. 9 locale 文案。
6. 测试（见第 13 节）；`pnpm typecheck && pnpm lint && pnpm test`。
7. 文档：`daemon-runtimes` / `cli` 中英页（架构师步骤 13）补「创建前会验证」「老 daemon 降级」，UI 的升级链接指向该页。

## 13. 测试建议（views / core）

| 用例 | 断言 |
| --- | --- |
| 验证中锁定 | 提交后所有输入 disabled；主按钮 `disabled` + `aria-busy`；再次 Enter 不触发第二个 POST |
| 通过并创建 | create 只调用一次且带 `verification_id`；toast；`onClose` |
| 命令不存在 | 面板显示机器名 / `Command not found` / 原因；表单值保留；点「重新验证」再次 POST |
| 超时 | `timeout` 标题 + 重试；不出现「创建」主按钮 |
| 编辑只改显示名 | 不调用验证接口；PATCH 直接发出；无状态区 |
| 编辑改命令 | 调用验证；失败时 PATCH 不发出 |
| 老 daemon | 409 unsupported → warning 面板；「Create anyway」发 create 且无 `verification_id`；升级链接存在 |
| 未知 stage | 通用标题；raw stage 只在技术详情 |
| 详情截断 | 长 detail 在 96px 容器内滚动，不改变弹窗高度 |
| 权限 | permission 面板无重试、主按钮禁用 |
| 无障碍 | `role="status"/"alert"`、焦点移动、技术详情 `aria-expanded` |
| reduced motion | 面板出现/消失在同一帧（无过渡类生效） |
| locale parity | 9 locale 键集合一致、占位符一致（现有 `parity.test.ts`） |

## 14. 可复跑证据

以下锚点均在当前 checkout（`feat/doubao-runtime`，2026-12-06）实际读取，命令可复跑。

| 断言 | 命令 | 结果 |
| --- | --- | --- |
| 提交点与现有两段式 | `rg -n -e handleSubmit -e submitting -e ProfileDetailsForm packages/views/runtimes/components/runtime-profiles-dialog.tsx` | `handleSubmit` 在 `:813`；`submitting` 在 `:803`；表单在 `:747` |
| 创建/更新调用 | `sed -n '813,873p' packages/views/runtimes/components/runtime-profiles-dialog.tsx` | create `:829-840`、update `:841-853`、错误分支 `:855-872` |
| 页脚与按钮 | `sed -n '1089,1115p' packages/views/runtimes/components/runtime-profiles-dialog.tsx` | 页脚 `border-t bg-muted/30 px-6 py-3`；主按钮 disabled 逻辑 `:1102-1113` |
| 创建入口（机器详情） | `sed -n '435,452p' packages/views/runtimes/components/runtime-detail-page.tsx` | `intent="create"` + `daemonId` + `machineName` |
| 编辑入口（列表菜单） | `sed -n '484,494p' packages/views/runtimes/components/runtime-list.tsx` | `intent="edit"` + `initialProfile` |
| 旧注册失败链路 | `rg -n -e runtime_profile_registration_error -e PENDING_RUNTIME_WARNING_MS packages/views/runtimes/components/pending-runtime.ts` | `:43`、`:57` |
| 列表失败行 | `sed -n '227,236p' packages/views/runtimes/components/runtime-list.tsx` | 失败原因以 `text-destructive` + tooltip 展示 |
| 机器名来源 | `rg -n -e machineTitle -e custom_name -e device_info packages/views/runtimes/components/runtime-machines.ts` | `:105-109` 取机器标题 |
| 类型与 mutation | `rg -n -e RuntimeProfile -e useCreateRuntimeProfile -e useUpdateRuntimeProfile packages/core/runtimes/profiles.ts packages/core/types/agent.ts` | `profiles.ts:30/41`；类型 `agent.ts:168-211` |
| 字号 token | `rg -n -e '\-\-text-micro:' -e '\-\-text-caption:' -e '\-\-text-body:' packages/ui/styles/tokens.css` | `:99`、`:104`、`:111` |
| 语义色 | `rg -n -e '\-\-success:' -e '\-\-warning:' -e '\-\-info:' -e '\-\-destructive:' packages/ui/styles/tokens.css` | `:229`、`:260-262` |
| warning box 既有写法 | `rg -n -e warning/40 -e destructive/40 packages/views/runtimes/components/delete-runtime-dialog.tsx` | `:246`、`:372` |
| 标注稿可复跑 | `pnpm exec node docs/design/NEOL-14/mockups/capture.mjs` | 生成 6 张 PNG；依赖 `@playwright/test` + 本机 Chrome（`channel: "chrome"`） |
| 文案 JSON 校验 | `python3 -m json.tool docs/design/NEOL-14/verification-locales.json >/dev/null` | 通过；9 locale × 37 key，占位符一致 |

> 本棒为设计交付，未改产品代码，因此未运行 `pnpm typecheck / lint / test`；实现棒按仓库要求跑。`git diff --check` 见交付评论。

## 15. 风险与未决

| 项 | 说明 | 处置 |
| --- | --- | --- |
| OP-2 未决 | 若选协议握手，UI 多一个 `protocol_handshake_failed` 阶段 | 只加一个映射项 + 9 条文案；布局/组件/状态机不变。已在阶段表留位，未发文案 |
| 机器名契约 | `verification` 响应与 unsupported 409 需要 `machine_name` | 第 10 节 P0；缺失时回退到 prop/运行时列表/「目标机器」，管理弹窗创建入口会退化为泛称 |
| 创建很快 | 成功行可能只存在几十毫秒 | 不人为延迟；toast 是最终确认 |
| 重名冲突在验证之后 | 验证已通过但保存被同名拒绝 | 保留验证缓存 5 分钟；改显示名后直接重试，不重复探测 |
| 老 daemon 的「仍要创建」 | 用户知道会走后异步注册，但不知道结果 | 面板正文明确「失败会在运行时列表显示注册错误」；不新增第二套通知 |
| 30s 等待 | 极端情况下用户等 30 秒 | 10s 后副文案切换为「仍在等待」；Cancel 始终可用；不显示假进度 |
| 机器离线的硬拦截 | 无法给稍后上线的机器预配置（RISK-3） | 文案直说，不软化；这是 OP-1=A 的已知代价 |
| 双端一致 | desktop 只多注入 `localDaemonId` | 状态机全部在 views/core；测试只写一份，不写平台分支 |

## 16. 修订记录

| 日期 | 版本 | 变更 |
| --- | --- | --- |
| 2026-12-06 | v0.1 | 初稿：状态机、页脚状态区、组件拆分、五类面板、老 daemon 降级、编辑跳过、9 locale 文案、契约缺口与 AC 追溯 |
