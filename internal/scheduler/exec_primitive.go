package scheduler

// exec_primitive.go —— **Exec 原语的 `RequestExecution` 实现（S3a 补建，2026-09-12）**。
//
// ── 这是本工程立项要修的**核心病根**的第一块砖 ──────────────────────────
//
// 立项原点（`1-plan-2-bug-3-top3-goalos-scalable-goose.md` 头部）：2026-09-11 真机点火——
// **动作真实执行成功，但目标永不达终态**；彻查发现「系统在**设计层声明了一套完整执行架构**，
// 代码却走了**另一条从未被设计、也从未被授权的旁路**，**两条路径并发跑同一 Action**」。
// 按 S3a/S3b 拆分（`1-plan:293`），本文件即 **S3a**：**纯增量、无人调用、无行为变化**。
//
// **S3a 硬纪律——生产零调用点**（PM 裁定 2026-09-12）：
// 「从 `RequestExecution()` 被真正接入**生产调用路径**的那一刻起，到 S3b 订阅切换完成，
//  这两个改动必须在**同一次可回滚的提交**里交付」——中间态
// 「`RequestExecution()` 已被生产调用、而 PluginRunner 仍监听旧的 `ActionApproved`」
// **本身就是潜在的双路径窗口**（立项事故的形态），不允许存在于生产。
// ⇒ 本文件的方法**只被契约测试调用**；生产接入属 S3b，且必须与订阅切换同批。
//
// ── 事件与签名（`07:409-423` 单一权威）──────────────────────────────────
//
//	Publisher: **PipelineRunner**（`07:410`）
//	触发:      PipelineRunner.requestExecution()（**原名 exec()**）被调用（`07:411`）
//	payload:   action_id / action_type / target / params / session_token（`07:418-423`）
//
// 与 `ActionStarted` 的分工（**勿混**）：本方法发布的是「**请求派发**」（早）；
// `ActionStarted` 由 **PluginRunner** 在子进程真收到 `execute` 消息时发布（晚，`07:510-511`）。
// **本方法不发布 `ActionStarted`**——那是 PM 2026-09-12 裁定「方案二」的落点。

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"sync"

	"github.com/goalos/goalos/internal/kernel"
	"github.com/goalos/goalos/pkg/events"
)

// execRequestRegistry —— `RequestExecution` 的 **Post 守卫**（同一 (goal, action, session)
// 不重复派发）。
//
// ⚠️ **刻意做成独立小对象、而非裸挂在 PipelineRunner 上**：它是**结构体字段形态的可变
// 集合**，正是本工程 A11（`pageTableCache`）/ A12（`PluginDiscovery.cache`）两次事故的
// 同一形态——**`naked_map` 分析器覆盖不到**（它只查包级 var）。
// ⇒ 本对象**自带锁**，把「结构体字段集合必须自带锁」这条教训**前置应用**，而不是等它出事。
type execRequestRegistry struct {
	mu   sync.Mutex
	seen map[string]struct{} // key = "goal\x00action\x00session"
}

// tryAcquire 首次见到该三元组返回 true；重复返回 false（= 不重复派发）。
func (r *execRequestRegistry) tryAcquire(goalID, actionID, sessionID string) bool {
	key := goalID + "\x00" + actionID + "\x00" + sessionID
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = make(map[string]struct{})
	}
	if _, dup := r.seen[key]; dup {
		return false
	}
	r.seen[key] = struct{}{}
	return true
}

// newSessionToken —— 生成 `session_token`（`07:422`「用于 Plugin IPC HMAC。**PipelineRunner
// 生成**」；R-812：32 字节 crypto/rand，hex 编码 ⇒ 64 字符，entropy ≥ 256 bit）。
//
// 与 `pluginrunner` 侧的 `GenerateSessionToken` **同规格、同形态**——两处各自生成是**已知的
// 待收敛点**（S3b 须决定由谁生成、谁消费；见下方注记），此处**不擅自新增跨层 import**
// （`scheduler` 现无 `pluginrunner` 依赖，为本方法引入一条依赖不属 S3a 范围）。
//
// ⚠️ **S3b 待处置**：`pluginrunner/executor.go` 的 `Execute()` 目前**自己生成**一个 token，
// 与本次 payload 里的 `session_token` **是两个值**——切换订阅时必须收敛为一个来源，
// 否则「payload 里带了 token、执行时又换了另一个」将成为新的名实断裂。
func newSessionToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("pipelinerunner: session_token 生成失败: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// requestExecutionFromApproved —— `ActionApproved` → `RequestExecution` 的**唯一生产调用点**
// （S3b C 项第 2 步，2026-09-12）。
//
// **契约**：从**调用方已持有的** `ActionApproved` payload **逐值透传**到 `ExecRequest`——
// **不新建元数据源、不做二次查询**（PM 在 S3a 裁定 (a) 时给出的理由）。
// `session_token` **不在此取值**：它由 `RequestExecution` 生成（`07:422` 逐字），
// 与 payload 中的 `token`（Capability Token 本体）是**不同语义**。
//
// 失败**不吞**：`RequestExecution` 返回错误时记日志（`errCh` 不可用——本处为事件订阅）。
func (pr *PipelineRunner) requestExecutionFromApproved(evt events.Event) {
	req := kernel.ExecRequest{
		GoalID:     evt.GoalID,
		ActionID:   payloadStr(evt.Payload, "action_id"),
		ActionType: payloadStr(evt.Payload, "action_type"),
		Target:     payloadStr(evt.Payload, "target"),
		SessionID:  evt.SessionID,
	}
	if p, ok := evt.Payload["params"].(map[string]interface{}); ok {
		req.Params = p
	}
	req.RiskLevel = payloadStr(evt.Payload, "risk_level")
	req.DecisionPath = payloadStr(evt.Payload, "decision_path")
	if caps, ok := evt.Payload["required_capabilities"].([]interface{}); ok {
		for _, c := range caps {
			req.RequiredCapabilities = append(req.RequiredCapabilities, payloadStr(map[string]interface{}{"v": c}, "v"))
		}
	}
	req.Token = payloadStr(evt.Payload, "token") // Capability Token 本体（≠ session_token）

	if err := pr.RequestExecution(req); err != nil {
		log.Printf("[PipelineRunner] RequestExecution 失败 (goal=%s action=%s): %v",
			evt.GoalID, req.ActionID, err)
	}
}

// payloadStr 取字符串型载荷键；缺失/类型不符 ⇒ 空串。
//
// ⚠️ **刻意不用 `fmt.Sprint`**：后者对 `nil` 会产出**字面量 `"<nil>"`**——
// 非空 ⇒ 会被下游当作"有效值"，正是 Finding 4 那类「键缺失 ⇒ 消费端垃圾值」的成因。
// 本函数令缺失**显式为空**，交由各处的空值判定处理。
func payloadStr(m map[string]interface{}, k string) string {
	s, _ := m[k].(string)
	return s
}

// RequestExecution 提交 Action 到 PluginRunner 异步执行（Exec 原语，S3a 补建）。
//
// ── 契约（Pre / Post / Inv —— 与 `internal/kernel` 接口注释**同源**）──────
//
//	**Pre** : `actionID` 已通过 Check 原语（准入已裁决）。**本方法不重复做准入判断**；
//	         调用方（S3b 起为状态机的 Exec 分支）在调用前必须已完成 Check。
//	         防御性最低断言：`actionID` 非空——空 ID 无法定位已裁决的 Action。
//	**Post**: 同一 `(goal, action, session)` **不重复派发**（见 execRequestRegistry）。
//	**Inv** : **副作用至多发生一次**。本方法自身的副作用只有「发布一条事件」，
//	         由 Post 守卫保证至多一次；**真正的执行副作用在其订阅方**（PluginRunner），
//	         故 Inv 的完整兑现依赖 S3b 的订阅切换 + 其侧防重复派发（见 `07:510` 语义分工）。
//
// **幂等语义说明**：重复调用**不返回错误**（幂等成功），只是不产生第二次派发——
// 与 `events.NewEvent` 的幂等键 `{goal, action, session}`（`events.go:30`）同源。
// 返回错误会迫使调用方区分「已派发」与「失败」，而那正是双路径事故的温床。
func (pr *PipelineRunner) RequestExecution(req kernel.ExecRequest) error {
	if req.ActionID == "" {
		return fmt.Errorf("pipelinerunner: RequestExecution 拒绝空 actionID（Pre：需已通过 Check 的 Action）")
	}
	if pr.bus == nil {
		// R-815：nil bus 容忍（测试环境）——与既有发布路径一致的守卫形态。
		return nil
	}
	// 目标标识优先取请求携带值（订阅侧路径），空则回落 `currentGoalID`（状态机内部路径）。
	// **不在此写 `pr.currentGoalID`**——本方法可能被**发布方 goroutine** 调用（订阅 handler），
	// 而该字段另有读者（状态机 goroutine）⇒ 写它会构成跨 goroutine 数据竞争（C/D 项）。
	goalID := req.GoalID
	if goalID == "" {
		goalID = pr.currentGoalID
	}

	// Post：同一 (goal, action, session) 不重复派发。
	if !pr.execReqs.tryAcquire(goalID, req.ActionID, req.SessionID) {
		return nil // 幂等：不重复派发，且不报错
	}

	// `session_token` —— **IPC HMAC 密钥**，由 **PipelineRunner 生成**（`07:422` 逐字）。
	// ⚠️ **与 `req.Token` 是不同语义**（PM 缺口 3 要求 4）：`Token` = **Capability Token
	//    本体**（插件执行门），`session_token` = **daemon↔插件 IPC 的 HMAC 密钥**。
	//    二者**不得混淆、不得互相替代**。
	ipcSessionToken, err := newSessionToken()
	if err != nil {
		return err
	}

	pr.bus.Publish(events.Event{
		Type:      events.TypeActionExecutionRequested,
		GoalID:    goalID,
		SessionID: req.SessionID, // R-772：会话维度入**信封**（不入 payload）
		Source:    "pipelinerunner",
		Payload: map[string]interface{}{
			// 九键逐字对齐 `07:418-423` 注册 schema（S3a 五键 + 缺口 3 四键）——
			// 由调用方**透传**，不得篡改或遗漏（契约测试 ① 断言其与入参逐一相同）。
			"action_id":     req.ActionID,
			"action_type":   req.ActionType,
			"target":        req.Target,
			"params":        req.Params,
			"session_token": ipcSessionToken, // 07:422「PipelineRunner 生成」——IPC HMAC 密钥
			// ── 缺口 3 扩展 4 键（2026-09-12）──
			"risk_level":            req.RiskLevel,
			"decision_path":         req.DecisionPath,
			"required_capabilities": req.RequiredCapabilities,
			"token":                 req.Token, // Capability Token 本体（≠ session_token）
		},
	})
	return nil
}
