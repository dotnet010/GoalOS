// main.go — GoalOS CI 语义分析器 vettool（W-08 / GA-6）。
//
// 本二进制**只有一种用法**——作为 `go vet` 的分析器后端：
//
//	go build -o bin/goalos-vettool ./cmd/goalos-vettool    # 或 make build-analyzers
//	go vet -vettool=bin/goalos-vettool ./...
//
// **为什么是 unitchecker 而不是 multichecker/singlechecker**（实机核验结论，非推断）：
// multichecker 额外拉入 `go/analysis/internal/checker` → `go/packages` 与
// `internal/analysisflags` 之外的一整条依赖链；而 multichecker 多出来的能力
// （standalone 模式=直接传包路径）在本工程**零使用场景**——闸口形态就是 `go vet`。
// 最小依赖面 = 最小供应链面（R-931/C-EXEC-04 vendor pin 的同一取向）。
//
// **为什么不是 `go run ./internal/analysis/`（目录形态）**：实机核验
// `go run ./internal/analysis/ ./internal/daemon/` ⇒
// `package github.com/goalos/goalos/internal/analysis is not a main package`
// ——该目录下的 `main.go` 带 `//go:build ignore`，目录形态被构建约束排除。
// 见 `scripts/red-evidence/2026-09-12-w08-nakedmap-red.txt`。
package main

import (
	"github.com/goalos/goalos/internal/analysis"
	"golang.org/x/tools/go/analysis/unitchecker"
)

func main() {
	unitchecker.Main(
		// 裸可变 map 检测（R-1461 方案 3 / R-1449 迁移）——替代 check-naked-map.sh。
		analysis.NakedMapAnalyzer,
		// Skeleton[T] 合规检测（R-1473）——**覆盖有界**，边界见该文件头注释。
		analysis.SkeletonComplianceAnalyzer,
		// presence ≠ correctness 检测（AT-7 系统性修复，2026-09-14）。
		//
		// **本分析器能接线，恰是因为它有范围收紧的基线**（`internal/analysis/presence-baseline.yaml`），
		// 与下方 `EmptyBodyAnalyzer` 的情形**相反**：后者把「真违规」与「合法豁免」走同一
		// 诊断渠道且无坐标化豁免 ⇒ 接线即恒红。本分析器的豁免按 `file:line` 坐标
		// 显式点名、签入审查，**对未知新违规仍是硬红**——故接线是安全的。
		analysis.PresenceComplianceAnalyzer,
	)
	// ⚠️ **`EmptyBodyAnalyzer`（R-568 Layer B/B2）刻意不在本二进制内**——曾纳入后收回。
	//
	// 原因（2026-09-12 实测，非推断）：该分析器把「真违规」与「有理由的显式豁免」
	// **走同一诊断渠道**（均 `pass.Reportf`），而 `go vet` 对**任何**诊断一律非零退出：
	//     $ go vet -vettool=bin/goalos-vettool ./pkg/seccomp/    # 该包仅有 1 条豁免诊断
	//       pkg\seccomp\seccomp_other.go:9:6: 空壳函数豁免 Apply（理由：…）
	//       EXIT=1                                              ← 豁免单独致红
	// 全仓 7 处合法豁免 ⇒ 闸口**恒红**。若把本分析器纳入而让闸口加 `-emptybody=false`
	// 绕开，则等于在 CI 里立一个**可关断的闸口**——正是 B-04 甲那类需要四条约束约束的
	// 形状，**不得**在无裁定前自行设立（铁律 2/8/9）。
	//
	// ⇒ 这是 W-01 的「豁免须打印、不得静默」契约 与 vettool 协议之间的**规格空白**，
	// 待 PM 裁定后接线（候选设计见 `PROGRESS.md` W-08 汇报节）。**不预留半接线的中间态**。
}
