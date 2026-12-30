// main.go — GoalOS CI 语义分析器 vettool（W-08/GA-6）。
// 唯一用法：go vet -vettool=bin/goalos-vettool ./...
// unitchecker 直接实现 go vet 协议，避免 multichecker 的额外依赖面。
package main

import (
	"github.com/goalos/goalos/internal/analysis"
	"golang.org/x/tools/go/analysis/unitchecker"
)

func main() {
	unitchecker.Main(
		analysis.NakedMapAnalyzer,
		analysis.SkeletonComplianceAnalyzer,
	)
}
