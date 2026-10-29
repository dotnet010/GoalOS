package statestore

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// mark_completed.go —— **S2 补建**：`CompletedNodes` 的生产写入点（2026-09-12）。
//
// ── 这是 S3b 的硬前置（立项原文两处互证）────────────────────────────────
//
// `goalos设计文档一致性重建执行手册.md §3.2.2`：「**S2 是 S3 的硬依赖**
//   （CompletedNodes 不写入，S3 切换后仍会恒派发同一 action），**不得并行**。」
// `1-plan-2-bug-3-top3-goalos-scalable-goose.md:295`：「**S2 不做完，S3 切过去仍然是
//   `getNextAction` 恒返回 node[0]。**」
//
// **修复前**：`CompletedNodes` 全仓**写入点 = 0** ⇒ `getNextAction` 的
// `if !containsStr(state.CompletedNodes, nid)` 恒真 ⇒ **恒返回 `NodeIDs[0]`**。
//
// ── 幂等语义（PM 裁定：复用「检查-插入落同一临界区」的思路）──────────────
//
// ⚠️ **规格核对**：PM 指示「复用 `Store.Claim` 那套思路」——**全仓无 `Store.Claim`**
//   （仅有 `TokenClaims` 等无关同名）。⇒ 采用**真实存在的**承载：`Store.mu`
//   （`statestore.go` `mu sync.Mutex`，R-1039「单一写入点=mu 串行」）。
//
// **朴素 load→check→save 不原子**：`SaveState` 取 `s.mu`，而 `LoadState` **不取**
//   ⇒ 两个写者可在 load 与 save 之间交错。故把读写内核抽为**不加锁**的
//   `loadStateLocked`/`saveStateLocked`，由本文件在同一 `s.mu` 临界区内串起
//   **检查 + 插入 + 落盘**。
//
// ── 终局集合（取规格，不取直觉）────────────────────────────────────────
//
// `05:1397` 逐字：「ActionState 维……**终态=Completed/Failed/Timeout/Cancelled**」。
// 调用方（`scheduler`）在两个**既有**消费点调本方法：`handleActionCompleted`
// 与 `handleActionFailed`（其中 **Timeout 经 `ActionFailed(error_type=timeout)`**
// 路径抵达，R-1256 S'-13）。
// ⚠️ **`ActionCancelled` 覆盖缺口已登记**（scheduler 无该事件的消费点，且取消后
// Goal 级管线终止 ⇒ 当前不会重派发；将来若支持「Action 级取消后继续」须补）。

// loadStateLocked —— `LoadState` 的**不加锁内核**（函数体逐字自 `LoadState` 抽出，
// 行为不变：文件不存在 ⇒ 返回空 `GoalState`，非错误）。
func (s *Store) loadStateLocked(goalID string) (*GoalState, error) {
	path := filepath.Join(s.baseDir, goalID, "state.json")
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return &GoalState{GoalID: goalID}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("statestore: 打开 state.json 失败: %w", err)
	}
	defer f.Close()

	var state GoalState
	if err := json.NewDecoder(f).Decode(&state); err != nil {
		return nil, fmt.Errorf("statestore: 解码 state.json 失败: %w", err)
	}
	return &state, nil
}

// saveStateLocked —— `SaveState` 的**不加锁内核**（函数体逐字自 `SaveState` 抽出，
// 行为不变：临时文件 + 原子 rename，崩溃安全）。
func (s *Store) saveStateLocked(goalID string, state *GoalState) error {
	dir := filepath.Join(s.baseDir, goalID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("statestore: 创建目录失败: %w", err)
	}

	path := filepath.Join(dir, "state.json")
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("statestore: 创建 state 临时文件失败: %w", err)
	}
	if err := json.NewEncoder(f).Encode(state); err != nil {
		f.Close()
		return fmt.Errorf("statestore: 编码 state 失败: %w", err)
	}
	f.Close()

	// 原子 rename——崩溃安全（renameWithRetry=Windows 瞬态锁防护，见该函数注记）
	return renameWithRetry(tmp, path)
}

// MarkNodeCompleted 幂等地把 `nodeID` 记入 `GoalState.CompletedNodes`。
//
// **幂等**：同一 `nodeID` 重复到达终局 ⇒ 不重复写入、不改动状态、不产生第二次副作用
// （「检查-插入-落盘」在**同一 `s.mu` 临界区**内完成）。
// **空值防御**：`goalID` 或 `nodeID` 为空 ⇒ 直接返回 nil（不写入，避免污染列表）。
func (s *Store) MarkNodeCompleted(goalID, nodeID string) error {
	if goalID == "" || nodeID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	state, err := s.loadStateLocked(goalID)
	if err != nil {
		return err
	}
	for _, n := range state.CompletedNodes {
		if n == nodeID {
			return nil // 幂等：已记入 ⇒ 不再写
		}
	}
	state.CompletedNodes = append(state.CompletedNodes, nodeID)
	return s.saveStateLocked(goalID, state)
}
