// Package events 定义 GoalOS 所有系统事件类型和基础 Event 结构体。
// 这是事件定义的唯一权威来源——所有模块引用此包。
//
// 设计依据：05 架构文档 附录 A.7、07 事件注册表。
package events

import (
	"fmt"
	"time"
)

// NewEvent 创建一个带有必填字段的新 Event。
// 自动填充 Version、Timestamp。调用方需设置 Seq、Payload。
func NewEvent(typ, goalID, source string) Event {
	return Event{
		Type:      typ,
		Version:   "1.0",
		GoalID:    goalID,
		Source:    source,
		Timestamp: time.Now(),
	}
}

// WithAction 设置 Action 相关字段并返回 Event。
// 自动生成幂等键：{goalID}-{actionID}-{sessionID}（R-1373——重试幂等由
// {goal, action, session} 三元组承载，键不得含 seq：同三元组不同 seq 的重试
// 事件必须得到相同幂等键）。
func (e Event) WithAction(actionID string) Event {
	e.ActionID = &actionID
	e.ID = fmt.Sprintf("%s-%s-%s", e.GoalID, actionID, e.SessionID)
	return e
}

// WithPayload 设置 Payload 并返回 Event。
func (e Event) WithPayload(p map[string]interface{}) Event {
	e.Payload = p
	return e
}

// Event 是所有系统事件的基础结构体。
// 每个事件持久化到 events.jsonl，是 Source of Truth。
type Event struct {
	Seq       int                    `json:"seq"`                  // 全局递增序号
	Type      string                 `json:"type"`                 // 事件类型。见下方常量
	Version   string                 `json:"version"`              // 事件版本。"1.0"
	ID        string                 `json:"idempotency_key"`      // 幂等键：{goalID}-{actionID}-{sessionID}（R-1373，不得含 seq）。重放时去重
	Timestamp time.Time              `json:"timestamp"`            // 事件时间戳
	GoalID    string                 `json:"goal_id"`              // 所属 Goal
	MissionID *string                `json:"mission_id,omitempty"` // 所属 Mission。可选
	ActionID  *string                `json:"action_id,omitempty"`  // 所属 Action。可选
	Source    string                 `json:"source"`               // 发布者模块名
	SessionID string                 `json:"session_id,omitempty"` // R-772: 同一 Goal 的不同 Session。新 Session 重做时递增。
	Payload   map[string]interface{} `json:"payload"`              // 事件特定数据
	Metadata  map[string]interface{} `json:"metadata,omitempty"`   // 元数据。可选
	PrevHash  string                 `json:"prev_hash"`            // 第 13 字段（R-1393）：上一条目 SHA-256 hex；genesis=全零 32B
}

// ─── 事件类型常量 ──────────────────────────────────────────────

const (
	// ── Goal 生命周期 ──
	TypeGoalCreated      = "GoalCreated"      // 用户创建新 Goal。Publisher: daemon
	TypeMissionGenerated = "MissionGenerated" // Agent 产出 MissionGraph。Publisher: Mission Engine
	TypeUserConfirmed    = "UserConfirmed"    // 用户确认 MissionGraph。Publisher: Channel Adapter
	TypeUserRejected     = "UserRejected"     // 用户拒绝 MissionGraph。Publisher: Channel Adapter
	TypeGoalCompleted    = "GoalCompleted"    // Goal 完成。Publisher: GoalRunner（R-1365）
	TypeGoalFailed       = "GoalFailed"       // Goal 失败。Publisher: GoalRunner
	TypeGoalPaused       = "GoalPaused"       // Goal 已暂停。Publisher: Scheduler
	TypeGoalResumed      = "GoalResumed"      // Goal 已恢复。Publisher: Scheduler
	TypeGoalNeedsReview  = "GoalNeedsReview"  // Goal 需要审查（R-1376 唤醒集闭合——拒绝族事件入唤醒集）。Publisher: GoalRunner
	// 以下三常量系 W-06 补入（2026-09-11）：规格九态（R-1137）中的 Stopped/Cancelled
	// 此前**在 pkg/events 中完全没有常量** ⇒ 07 §4.13 的 Running/Planned→NeedsReview、
	// Running→Cancelled、Running/NeedsReview→Stopped 三族迁移无事件可依，不可达。
	TypeGoalStopped         = "GoalStopped"         // Goal 已停止（user_stopped 终态——R-1095 不伪装 Failed）。Publisher: GoalRunner（07 §5）
	TypeGoalCancelled       = "GoalCancelled"       // Goal 被治理裁决撤销（R-1137 九态之 Cancelled 终态）。Publisher: GoalRunner（07 §5）
	TypeGoalCancelRequested = "GoalCancelRequested" // 请求撤销 Goal（经 Governance 裁决）。Publisher: Channel Adapter

	// ── 规划调度 ──
	TypePlanRequested = "PlanRequested" // Scheduler 请求 Mission Engine 规划。Publisher: Scheduler
	// TypeFlowGenerationRequested — flow 无匹配时的确认流程请求（R-1368：
	// FlowRecommender 静默回退删除，确认流程唯一路径）。Publisher: Mission Engine
	TypeFlowGenerationRequested = "FlowGenerationRequested"

	// ── Action 调度 ──
	TypeActionScheduled = "ActionScheduled" // Scheduler 选出下一个 Action。Publisher: Scheduler

	// ── Governance 决策 ──
	TypeActionApproved        = "ActionApproved"        // Governance 批准。Publisher: Governance
	TypeActionRejected        = "ActionRejected"        // Governance 拒绝。Publisher: Governance
	TypeActionPendingApproval = "ActionPendingApproval" // 挂起等待人工审批。Publisher: Governance
	TypeUserApprovedAction    = "UserApprovedAction"    // 用户批准挂起的审批。Publisher: Channel Adapter
	TypeUserDecisionReceived  = "UserDecisionReceived"  // 用户决策接收（R-1161/R-1211——wait_more 经事件投递 GoalRunner）。Publisher: Channel Adapter

	// ── 执行与结果 ──
	// TypeActionExecutionRequested —— **S3a 补建**（2026-09-12）。
	// `07:409-413` 逐字注册：「**Publisher**: PipelineRunner」「**触发**: PipelineRunner.
	// **requestExecution()（原名 exec()）** 被调用，标记 Action 进入执行请求阶段」
	// 「**与 ActionScheduled 的区别**: …ActionExecutionRequested 由 PipelineRunner 发布
	// （确认 Action 已进入 Exec 原语）」。
	//
	// ⚠️ **本常量此前全仓不存在**——`git log --all -S "TypeActionExecutionRequested"` 全史为空。
	// 即：事件在 `07` 注册、接口在 `kernel` 声明，**常量与实现从未落地**（S3a 从未实现）。
	//
	// ⚠️ **与 ActionStarted 的语义分工（勿混）**：本事件 = 「**请求派发**」（PipelineRunner
	// 发出，早）；`ActionStarted` = 「**子进程真的开跑**」（`07:510-511` Publisher=Plugin
	// Runner、触发=子进程收到 execute 消息，晚）。两者是**不同时间点的不同事件**。
	TypeActionExecutionRequested = "ActionExecutionRequested" // Action 进入执行请求阶段。Publisher: PipelineRunner

	// TypeGoalSettlementRequested —— **收尾评估请求（信号，非终态事件）。Publisher: Scheduler**
	// S3b A 项缺口 1（2026-09-12）：Pre = 仅限 GoalRunner 主循环覆盖不到的超时类触发源；
	// Post = 必须走 terminalGate()（经唯一入口 finalizeGoal）；Inv = 同一 (goal, trigger) 不重复发。
	// 契约详见 internal/scheduler/goalrunner_settlement.go。
	TypeGoalSettlementRequested = "GoalSettlementRequested"
	TypeActionStarted           = "ActionStarted"   // 子进程开始执行。Publisher: Plugin Runner
	TypeActionCompleted         = "ActionCompleted" // 执行成功。Publisher: Plugin Runner
	TypeActionFailed            = "ActionFailed"    // 执行失败。Publisher: Plugin Runner
	TypeActionCancelled         = "ActionCancelled" // 执行被取消。Publisher: Scheduler

	// ── Recovery ──
	TypeActionRetryScheduled       = "ActionRetryScheduled"       // 定时重试。Publisher: Scheduler 定时器
	TypeActionRetrying             = "ActionRetrying"             // 正在重试。Publisher: Scheduler
	TypeActionRolledBack           = "ActionRolledBack"           // 已回滚。Publisher: Scheduler
	TypeActionReplanned            = "ActionReplanned"            // 已重规划。Publisher: Scheduler
	TypeHumanInterventionRequested = "HumanInterventionRequested" // 需要人工介入。Publisher: PipelineRunner / Scheduler / MissionEngine（三处发布点——2026-09-12 W-10 Finding 4 全仓 AST 扫描确认；⚠️ 与 `07事件注册表.md` §5「唯一发布者」及本行原记 `Scheduler` 均不符，待裁）
	TypeRecoveryFailed             = "RecoveryFailed"             // Recovery 失败。Publisher: Scheduler

	// ── 验证循环 ──
	TypeVerificationResult      = "VerificationResult"      // 验收结果。Publisher: Plugin Runner
	TypeVerificationFailed      = "VerificationFailed"      // 验收失败。Publisher: Scheduler
	TypeSelfCorrectionExhausted = "SelfCorrectionExhausted" // 自修正耗尽。Publisher: Scheduler

	// ── 用户请求事件 ──
	TypeGoalPauseRequested    = "GoalPauseRequested"    // 用户请求暂停。Publisher: Channel Adapter
	TypeGoalRollbackRequested = "GoalRollbackRequested" // 用户请求回滚。Publisher: Channel Adapter
	TypeGoalStopRequested     = "GoalStopRequested"     // 用户请求终止。Publisher: Channel Adapter

	// ── 产出物与经验 ──
	TypeArtifactCreated     = "ArtifactCreated"     // 新文件产出。Publisher: Plugin Runner
	TypeExperienceGenerated = "ExperienceGenerated" // 经验文件生成。Publisher: Context Engine
	TypePatternExtracted    = "PatternExtracted"    // 跨 Goal 模式提炼。Publisher: Context Engine

	// ── 快照与系统 ──
	TypeSnapshotCreated      = "SnapshotCreated"      // 快照写入。Publisher: State Store
	TypeTokenUsage           = "TokenUsage"           // Token 消耗记录。Publisher: Plugin Runner 汇总（R-1363）
	TypeSystemStarted        = "SystemStarted"        // Daemon 启动完成。Publisher: daemon
	TypeMissionGraphRejected = "MissionGraphRejected" // MissionGraph 校验失败。Publisher: Mission Engine
	// R-1058: 配置热重载完成事件——nginx 代际模型：新配置只影响"新一代"决策，
	// 进行中审批/执行继续按旧快照运行。Publisher: daemon（HTTP reload + SIGHUP 两条路径）
	TypeConfigReloaded = "ConfigReloaded"

	// ── 安全与治理（R-1385 注册——会议 #202~#204 批量传播）──
	// wire 值小写蛇形；payload shape 见 07 事件注册表 §4/X.8（R-1362）。
	TypeSecurityIncident           = "security_incident"           // 安全事件（密钥泄露/seccomp 违规/Provider 全超时/guard 不可用）。Publisher: 各核心模块。Payload: {severity: CRITICAL|WARN|INFO, module, detail}（07 X.8）
	TypeRequirementAdded           = "requirement_added"           // 追加需求软入口（不直接改 DAG）。Publisher: Channel Adapter。Payload: {goal_id, requirement_text, source, added_at}（07 §4 R-1362）
	TypeCompletionContractRecorded = "CompletionContractRecorded"  // 完成契约版本落账（版本链——R-1597/R-1613）。Publisher: Mission Engine。Payload=CompletionContractRecordedPayload（07 §4 R-1414——本注册=07 注册的代码级落地，会议 #249 存在论钉死）
	TypeBudgetAdjustmentRequested  = "budget_adjustment_requested" // 预算调整请求。Publisher: Channel Adapter。Payload: {goal_id, requested_delta, reason}（07 §4 R-1362）
	TypeStateMachineViolation      = "state_machine_violation"     // 非法迁移企图（终态后 wait_more 等）。Publisher: GoalRunner。Payload: {goal_id, event_type, current_state, expected_states, attempted_transition}（07 §4 R-1362）

	// ── 消息 ──
	TypeMessageReceived = "MessageReceived" // 收到用户消息。Publisher: Channel Adapter
	TypeMessageSent     = "MessageSent"     // 发送回复。Publisher: Channel Adapter

	// ── v0.1.0 Primitive 事件 ──
	TypeCheckPerformed = "CheckPerformed" // Check 原语完成。Publisher: PipelineRunner
	TypeGateEvaluated  = "GateEvaluated"  // Gate 评估完成。Publisher: PipelineRunner
	// TypeGateBypassedByOverride —— **B-04 甲**显式降级开关放行（2026-09-12）。Publisher: PipelineRunner。
	// 与 TypeGateEvaluated **刻意分立**：后者意为「真的评估过 Gate」，本类型意为「**没有**可评估的 Gate，
	// 经 policy.allow_ungated_actions_until_m20 显式放行」——共用类型即把「没评估」伪装成「评估过」
	// （B-04 甲③明禁）。**到期条件 = M-20 完成**（见 internal/scheduler/b04_alpha.go 与 stub追踪清单.md M-26）。
	TypeGateBypassedByOverride        = "GateBypassedByOverride"        // 空 GateSpec 经降级开关放行。Publisher: PipelineRunner（B-04 甲）
	TypeDecidePathSelected            = "DecidePathSelected"            // Decide 路径选择。Publisher: PipelineRunner
	TypePipelinePaused                = "PipelinePaused"                // Wait 暂停。Publisher: PipelineRunner
	TypePipelineResumed               = "PipelineResumed"               // Wait 恢复。Publisher: PipelineRunner
	TypeFlowStarted                   = "FlowStarted"                   // Flow 开始。Publisher: PipelineRunner
	TypeFlowCompleted                 = "FlowCompleted"                 // Flow 完成。Publisher: PipelineRunner
	TypeMultiLLMVerificationCompleted = "MultiLLMVerificationCompleted" // Multi-LLM 裁决完成。Publisher: Plugin Runner
	TypeInvariantViolated             = "InvariantViolated"             // 运行时不变式违反。Publisher: 各核心模块
	TypeTaskAnalysisCompleted         = "TaskAnalysisCompleted"         // Agent.Analyze() 完成。Publisher: Mission Engine

	// ── v0.1.0 副作用事件（EventBus 异步层投递）──
	TypeAuditLogWritten     = "AuditLogWritten"     // 审计日志刷盘完成。Publisher: Audit Engine
	TypeMetricsSnapshot     = "MetricsSnapshot"     // 定期指标采集。Publisher: PipelineRunner
	TypeNotificationSent    = "NotificationSent"    // 用户通知已发送。Publisher: Channel Adapter
	TypeResourceAvailable   = "ResourceAvailable"   // 资源可用。Publisher: Plugin Runner / OS Monitor
	TypeDataSharingApproved = "DataSharingApproved" // 用户批准外发数据。Publisher: Channel Adapter

	// ── Plugin 生命周期（v2 预留）──
	TypePluginProcessStarted    = "PluginProcessStarted"    // Plugin OS 进程 cmd.Start 成功。Publisher: Plugin Runner
	TypePluginProcessTerminated = "PluginProcessTerminated" // Plugin 进程终止。Publisher: Plugin Runner
	TypeActionExecutionEvidence = "ActionExecutionEvidence" // action  stdout/stderr/退出码与 OS 进程事实。Publisher: Plugin Runner
	TypeCapabilityRegistered    = "CapabilityRegistered"    // 动态能力注册。Publisher: Plugin Runner (v2)
	TypeCapabilityRevoked       = "CapabilityRevoked"       // 能力撤销。Publisher: Plugin Runner (v2)

	// ─── v0.2.0 Week 0 新增: Plugin Fan-Out (R-737) + Session (R-772) + Budget (R-773) ───
	TypePluginRegistered    = "PluginRegistered"    // Plugin 注册完成。Publisher: PluginRunner。layer: core
	TypePluginUnregistered  = "PluginUnregistered"  // Plugin 移除。Publisher: PluginRunner。layer: core
	TypeSessionCreated      = "SessionCreated"      // 新 Session 创建。Publisher: PipelineRunner。layer: core
	TypeTokenBudgetAdjusted = "TokenBudgetAdjusted" // Token 预算追加。Publisher: BudgetTracker。layer: core

	// ─── v0.3.1 Runtime 族十二事件（07 §4.14 注册——R-1489/R-1509/R-1573/R-1589/R-1602/R-1618；语义权威=05 §X.6）───
	TypeContractIssued           = "ContractIssued"           // 契约签发成功（治理层）。layer: core
	TypeContractRejected         = "ContractRejected"         // 契约验证失败（验证层——验签/时效/吊销/ProfileDigest/Nonce 任一失败）。layer: core
	TypeRuntimeSelected          = "RuntimeSelected"          // 解析命中唯一分级+Provider（Runtime Resolver）。layer: core
	TypeRuntimeSelectionRejected = "RuntimeSelectionRejected" // 无满足候选——严禁降档（含 i5_not_implemented 显式处置 R-1602）。layer: core
	TypeRuntimeAcquired          = "RuntimeAcquired"          // Acquire 返回句柄（Provider 经 ExecutionSession 转发）。layer: core
	TypeRuntimeAcquireFailed     = "RuntimeAcquireFailed"     // Acquire 错误。layer: core
	TypePrecheckFailed           = "PrecheckFailed"           // 边界建立但未生效——句柄销毁非归还热池。layer: core
	TypeRuntimeReleased          = "RuntimeReleased"          // Release 完成（热池归还或销毁）。layer: core
	TypeSessionEscalated         = "SessionEscalated"         // 升级完成=新会话挂同卷（escalation_signal 枚举=capability_proxy|risk_reeval——R-1560）。layer: core
	TypeProviderDegraded         = "ProviderDegraded"         // 部分能力探测失败但核心机制有效（降级证据显式化）。layer: core
	TypeProviderStateChanged     = "ProviderStateChanged"     // Provider 生命周期状态迁移（05 §X.6.7）。layer: core
	TypeEscalationSignaled       = "EscalationSignaled"       // 升级信号（能力代理层检测/治理 Risk 重评——触发集合封闭五值 R-1618）。layer: core
)
