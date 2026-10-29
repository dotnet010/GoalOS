// Package kernel 定义 GoalOS Kernel 的架构约束接口。
//
// 这些接口不是功能接口——它们是架构约束的编译器级强制执行。
// 违反这些约束 = 编译失败 = 架构违规被阻止。
//
// 设计依据:
//   会议 #81 R-482: 根源修复——架构约束从自然语言文档迁移到 Go 编译器
//   会议 #84 R-490: PluginRunner 显式 interface 提取
//   会议 #84 R-495: EventBus 核心层 Invariant (handler < 1ms)
//   会议 #84 R-499: pkg/events → goalos/events 路径迁移
//   会议 #84 R-500: EventPayload interface 统一事件验证
//
// 使用方式:
//   每个 internal/ 下的 package 必须实现 Layered 接口。
//   CI 静态分析 pass (R-496, Week 4) 扫描 import 路径——低层 import 高层 → 编译失败。
//   在静态分析就位前，constraints.go 的 interface 提供编译期类型安全检查。
package kernel

// ─── 约束 1: Event 边界 ───

// Event 是 Kernel 理解的系统事件基本结构。
// 定义在 kernel 包而非 events 包——消除循环依赖。
// 具体事件类型的 payload 定义在 goalos/events/ (R-499)。
type Event struct {
	Type      string
	GoalID    string
	Timestamp string
	Payload   interface{}
}

// StateChangeNotifier 是跨 package 状态变更的唯一出口。
// 任何 package 需要通知其他 package 状态变更时，必须通过此接口。
// 禁止跨 package 直接修改对方的状态。
//
// 设计依据: 产品原则 2 "Event over Call" + 会议 #79 R-452 + 会议 #80 F5。
// 边界标准: 跨 Go package 状态变更 → EventBus。同 package 内部可直接调用。
type StateChangeNotifier interface {
	// PublishStateChange 发布状态变更事件。仅用于跨 package 通信。
	// 同 package 内部调用不通过此接口。
	PublishStateChange(evt Event)
}

// ─── 约束 2: 分层依赖 ───

// Layer 定义架构分层。数字越小，层级越高。
// 上层可以依赖下层。下层禁止依赖上层。
//
// 分层铁律 (会议 #76 A1):
//   API(0) → Scheduler(1) → GoalRunner(2) → PipelineRunner(3) → PluginRunner(4)
//   EventBus = 横向通道。MissionEngine/Governance/ContextEngine 作为同级模块通过 EventBus 通信。
//   （R-1372: Dashboard 层已拆除 R-1372——CLI 是唯一软件入口 R-1123）
type Layer int

const (
	LayerAPI            Layer = iota // 0: HTTP API (daemon/api.go)
	LayerScheduler                   // 1: Scheduler (Goal 级事件路由)
	LayerGoalRunner                  // 2: GoalRunner (Goal 生命周期管理)
	LayerPipelineRunner              // 3: PipelineRunner (Action 级三原语执行)
	LayerPluginRunner                // 4: PluginRunner (子进程启动/IPC/生命周期)
)

// Layered 是所有架构分层模块必须实现的接口。
// CI lint 规则 (R-496, Week 4) 检查：模块只能 import 同层或更低层的 package。
type Layered interface {
	// Layer 返回此模块的架构层级。
	Layer() Layer
}

// ─── 约束 3: Primitive 边界 (会议 #78 第一性原理 + #79 E1) ───

// Primitive 是 Kernel 理解的原子操作。
// 当前只有 3 种：Check、Exec、Decide。
// Wait 不是 Primitive——它是 PipelineRunner 的中间状态。
type Primitive interface {
	// PrimitiveName 返回原语名称："Check" | "Exec" | "Decide"
	PrimitiveName() string
}

// CheckPrimitive 验证原语：暂停执行流→评估→返回 PASS/WARN/BLOCK/REJECT。
// 接口在 Kernel，实现在 Governance (PolicyGate/RiskGate) 和 ContextEngine (QualityGate)。
type CheckPrimitive interface {
	Primitive
	// Check 评估 Action 的准入条件。返回 PASS/WARN/BLOCK/REJECT 之一。
	Check(actionID string) CheckResult
}

// ExecPrimitive 执行原语：启动 Plugin 子进程→执行实际操作→产出 Artifact。
//
// ⚠️ **状态纠正（2026-09-12 · W-10 A8 核实）**：原注释写「v0.2.0 W1: exec() 已修复
// ——发布 ActionScheduled 事件。StateMachineRun 接入生产路径。」——**该声明与事实不符**：
// `exec()` 仍是空壳（只发 `ActionStarted` 后 `return nil`）、**零生产调用点**、
// 也**从未发布过 `ActionScheduled`**（那是 Scheduler 的事件）。原文保留于
// `P7_RECORDS.md` P7-04 的关联记录中；此处按 §4.0.7「不静默改写」纪律**标注为不成立**。
type ExecPrimitive interface {
	Primitive
	// RequestExecution 提交 Action 到 PluginRunner 异步执行。
	//
	// ── 契约（S3a 补建，2026-09-12 —— 依 `1-plan…md:396`「Jobs：RequestExecution 契约
	//    写进接口注释｜采纳，写入 S3a」；三段式写法套用本工程 Meyer 的 Pre/Post/Inv 先例）──
	//
	// **Pre（前置条件）**：`actionID` **已通过 Check 原语**（准入已裁决）。
	//   未过 Check 而调用 = 违反本契约；本方法**不重复做准入判断**。
	//
	// **Post（后置条件）**：同一 `(goal, action, session)` **不重复派发**。
	//   重复调用同一三元组**不得**产生第二次派发。
	//
	// **Inv（不变量）**：**副作用至多发生一次**（at-most-once side effect）。
	//
	// **事件**：成功派发时发布 `ActionExecutionRequested`（`07:409-413`，Publisher=
	//   PipelineRunner）。PluginRunner 订阅该事件后启动子进程；结果由 PluginRunner
	//   经 EventBus 回传（`ActionCompleted`/`ActionFailed`）。
	//
	// ⚠️ **与 `ActionStarted` 的分工**：本方法发布的是**请求**事件（早）；
	//   `ActionStarted` 由 **PluginRunner** 在子进程真收到 `execute` 消息时发布（晚，
	//   `07:510-511`）。**本方法不发布 `ActionStarted`**。
	//
	// R-503: session_token 使用 crypto/rand 生成，32 字节，entropy ≥ 256 bit。
	//
	// ⚠️ **落地面（S3a 范围内）**：实现已就位但**生产零调用点**——「接入生产路径」属
	//   **S3b**，且须与「PluginRunner 订阅改 `ActionExecutionRequested`」**同批交付**
	//   （中间态 = 潜在双路径窗口，不允许存在于生产）。
	//
	// ── 签名（S3a 裁定 (a)「扩签名」，2026-09-12）────────────────────────────
	//
	// 原声明 `RequestExecution(actionID string) error` **装不下** `07:418-423` 注册的
	// 五键 payload（缺 `action_type`/`target`/`params` 的来源）。PM 裁定扩签名，
	// **由调用方透传其已持有的值**（不新建元数据源——避免制造第二份真相源）。
	//
	// 形式取**扁平形参**：与本接口族既有惯例一致（`Check(actionID string)`、
	// `Decide(actionID string, execErr error)` 均为扁平）。扁平形参的**位置错配风险**
	// 由契约测试的「透传完整性」断言封死（`s3a_request_execution_test.go` ①——
	// `action_type` 与 `target` 相邻，若被写反该断言立即转红）。
	//
	// `sessionID` 入参的依据：Meyer 的 Post 身份三元组是 **(goal, action, session)**。
	// `session` 不入 payload——它属于**信封**（`events.Event.SessionID`，R-772「同一 Goal
	// 的不同 Session，新 Session 重做时递增」）。**不传它则 Post 无法按契约建键**，
	// 而按 (goal, action) 建键会**永久阻断 R-771 的新 Session 重做**。
	//
	// ⚠️ `session_token` **不入参**：`07:422` 逐字「session_token: string  # 用于 Plugin
	//   IPC HMAC. **PipelineRunner 生成**」——由实现生成。
	RequestExecution(req ExecRequest) error
}

// ExecRequest —— `RequestExecution` 的输入（**缺口 3 扩展，2026-09-12**）。
//
// ── 为何由扁平形参改为具名结构体（**形式判断，非重新决策**）──────────────
//
// PM 已在 S3a 将「五个独立参数 vs 结构体」的**形式选择**授权给实现（原文：「你判断，
// 不需要我再选一次，这是实现细节不是设计决定」）。S3a 选扁平是因为当时 arity=5 且
// 与本接口族惯例（`Check(actionID)` / `Decide(actionID, execErr)`）一致。
//
// **缺口 3 使 arity 由 5 → 9** ⇒ 位置错配风险随参数数**显著增长**（S3a 的**变异 D**
// 已实证该风险真实：`action_type`/`target` 写反时唯有契约测试能拦）。
// ⇒ 改用具名结构体：**命名即校验**，且让 `Token` 与 `SessionToken` 的语义区分
// 在**类型层面**清晰可辨（PM 缺口 3 要求 4）。
//
// ── 字段来源（PM 要求 2：从调用方已持有的 ActionApproved payload 透传）────
//
// 全部字段由调用方**透传其已持有的值**——**不新建元数据源**（S3a 裁定 (a) 的理由）。
type ExecRequest struct {
	// GoalID —— 目标标识（**C/D 项补入，2026-09-12**）。
	// 订阅侧 handler 跑在**发布方 goroutine**上，若靠写 `pr.currentGoalID` 传递目标，
	// 会与该字段的另一读者（状态机 goroutine）构成**跨 goroutine 写** ⇒ 数据竞争。
	// ⇒ 由调用方**随请求携带**，`RequestExecution` 优先取本字段（空则回落 `currentGoalID`，
	//    兼容状态机内部调用路径）。
	GoalID string

	// ── 执行基本面（S3a 原有 5 项）──
	ActionID   string
	ActionType string
	Target     string
	Params     map[string]any
	SessionID  string // R-772 会话维度（信封；非 payload）

	// ── 缺口 3 扩展 4 项（2026-09-12）：`ActionExecutionRequested` 原注册块缺此 4 键，
	//    而消费端 `pluginrunner.handleActionApproved`/`executeAction` **依赖它们**——
	//    硬切订阅会静默丢失输入（详见 `stub追踪清单.md §三-AH`）。──
	RiskLevel   string // 决定 exec 超时 / 沙箱档位
	DecisionPath string // 签发裁决路径（治理侧产出）
	RequiredCapabilities []string // InitMessage 能力集
	Token       string // **Capability Token 本体**——用于签名验证 + 撤销检查
}

// DecidePrimitive 决策原语：分析失败→选择路径（CONTINUE/RETRY/REPLAN/ESCALATE/ABORT）。
// R-504: 超时副作用决策表——Exec 超时时根据 idempotency_token 状态选择路径。
type DecidePrimitive interface {
	Primitive
	// Decide 分析执行结果，选择下一步路径。
	// R-502: Multi-LLM WARN 决策矩阵覆盖 4×4=16 种组合。
	Decide(actionID string, execErr error) DecidePath
}

// CheckResult 是 Check 原语的返回枚举。
// 合法值: PASS, WARN, BLOCK, REJECT (B4: 枚举值验证)
type CheckResult string

const (
	CheckPASS   CheckResult = "PASS"
	CheckWARN   CheckResult = "WARN"
	CheckBLOCK  CheckResult = "BLOCK"
	CheckREJECT CheckResult = "REJECT"
)

// DecidePath 是 Decide 原语的路径枚举。
// 合法值: CONTINUE, RETRY, REPLAN, ESCALATE, ABORT (B3: 常量化)
type DecidePath string

const (
	DecideCONTINUE  DecidePath = "CONTINUE"
	DecideRETRY     DecidePath = "RETRY"
	DecideREPLAN    DecidePath = "REPLAN"
	DecideESCALATE  DecidePath = "ESCALATE"
	DecideABORT     DecidePath = "ABORT"
)

// ─── 约束 4: Projection 只读 ───

// Projection 是只读状态视图。
// 状态从 events.jsonl 推导（Projection over State 原则 4）。
// 禁止 Projection 修改业务状态或发布领域决策事件。
type Projection interface {
	// IsProjection 标记此类型为只读投影。
	IsProjection() bool
}

// ─── 约束 5: PluginRunner 显式接口 (会议 #84 R-490) ───

// PluginRunner 是 daemon 与 Plugin 子进程之间的桥。
// 订阅 ActionExecutionRequested → os/exec 启动子进程 → 返回 ResultMessage → 发布 ActionCompleted/ActionFailed。
//
// 设计依据: Week 0 提取为显式 Go interface。Mock 和 Real 都实现此 interface。
// v0.2.0 W1: exec() 空壳已修复。TestExecRedTest→GREEN。
// TestIntegration_ExecRedTest 用 Mock 验证当前 exec() 已发布 ActionScheduled。
type PluginRunner interface {
	Layered // PluginRunner 属于 Layer 5 (最底层)

	// Execute 启动 Plugin 子进程执行 Action。
	// sessionToken 由 PipelineRunner 通过 crypto/rand 生成 (R-503)。
	// 子进程通过 FD3 控制通道通信 (会议 #80 F1)。
	// 返回的 Result 由 PluginRunner 通过 EventBus 以 ActionCompleted/ActionFailed 事件发布。
	// 超时→SIGTERM→5s→SIGKILL (R-504)。
	// macOS: 使用 sandbox-exec + .sb 规则文件 (R-493)。
	// Linux: 使用 seccomp BPF (R-492)。
	// Execute(ctx context.Context, action Action, sessionToken []byte) (*Result, error)
}

// ─── 约束 6: EventBus 核心层 Invariant (会议 #84 R-495) ───

// CoreLayerHandler 标记 EventBus 核心层的同步 handler。
// 核心层 handler 必须在 < 1ms 内返回 (P95)。
// 禁止 I/O、禁止锁等待、禁止网络调用、禁止启动 goroutine。
//
// L5 基准测试: TestBenchmark_EventBusCoreLayerLatency 验证 P95 < 1ms。
// 违反 → CI 失败。
type CoreLayerHandler interface {
	// IsCoreLayerHandler 标记此 handler 运行在 EventBus 核心层。
	IsCoreLayerHandler() bool
}

// ─── 约束 7: Hot Path 标注 (会议 #84 R-491) ───

// HotPath 标记 PipelineRunner/GoalRunner/Scheduler 中的关键执行路径。
// Hot path 中的 EventBus Publish 必须显式标注目标层:
//   - 状态变更事件 (ActionStarted/Completed/Failed, GoalCompleted/Failed, PipelinePaused/Resumed)
//     → 核心层同步 (handler < 1ms)。
//   - 审计/指标/通知事件 (TokenUsage, Metrics, Notification, CheckPerformed, GateEvaluated)
//     → 副作用层异步 (goroutine pool)。
//
// 设计依据: 05-架构 §2.2 EventBus 两层架构 + S4 标准补充。
type HotPath interface {
	// IsHotPath 标记此代码路径为 hot path。
	// Hot path 中的操作必须标注延迟特性 (O(1), < 1ms)。
	IsHotPath() bool
}

// ─── 约束 8: EventPayload 统一验证 (会议 #84 R-500) ───

// EventPayload 是所有事件 payload 的统一接口。
// 每个事件类型必须实现此接口。
// M1-M8 契约闸口在 Validate() 中统一验证。
//
// 定义位置: goalos/events/payload.go (R-499: pkg/events → goalos/events)
// v0.2.0 W1: EventPayload 接口已实现——16 typed payload 全部实现 Validate()。
// 定义位置: internal/scheduler/typed_events.go + typed_events_peripheral.go
//
// 示例:
//   type GoalCreatedPayload struct { Title string `json:"title"` }
//   func (p GoalCreatedPayload) EventType() string { return "GoalCreated" }
//   func (p GoalCreatedPayload) Validate() error {
//       if p.Title == "" { return fmt.Errorf("GoalCreatedPayload: Title is required (M4)") }
//       return nil
//   }
type EventPayload interface {
	// EventType 返回事件类型字符串。必须与 07-事件注册表中的 type 字段一致。
	EventType() string
	// Validate 执行 M1-M8 契约闸口验证。验证失败 → 拒绝发布事件。
	Validate() error
}
