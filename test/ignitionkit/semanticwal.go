package ignitionkit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/test/semanticwal"
)

const semanticWALReport = "semanticwal/report.json"

// RunSemanticWAL 对已归档的 WAL 副本和唯一结构化 plan_goal 响应执行 I1–I5。
// 校验结果即使含 FAIL 也会归档；无法读取输入、找不到计划或写入失败才使证据包无效。
func (p *Pack) RunSemanticWAL() error {
	p.semanticWALRequired = true
	events, err := semanticwal.LoadWAL(p.EvidencePath(filepath.Join("wal", "events.jsonl")))
	if err != nil {
		return fmt.Errorf("semanticwal 无法运行，证据包无效: %w", err)
	}
	planPath, err := p.uniqueArchivedPlan()
	if err != nil {
		return fmt.Errorf("semanticwal 无法运行，证据包无效: %w", err)
	}
	edges, err := semanticwal.LoadEdges(planPath)
	if err != nil {
		return fmt.Errorf("semanticwal 无法运行，证据包无效: %w", err)
	}
	report := semanticwal.Validate(events, edges)
	if err := p.WriteJSON(semanticWALReport, report); err != nil {
		return fmt.Errorf("semanticwal 报告写入失败，证据包无效: %w", err)
	}
	return nil
}

func (p *Pack) uniqueArchivedPlan() (string, error) {
	llmDir := p.EvidencePath("llm")
	entries, err := os.ReadDir(llmDir)
	if err != nil {
		return "", fmt.Errorf("读取 LLM 归档目录: %w", err)
	}
	var planPath string
	for _, entry := range entries {
		if entry.IsDir() || !archivedResponseName(entry.Name()) {
			continue
		}
		path := filepath.Join(llmDir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("读取 %s: %w", entry.Name(), err)
		}
		var response llm.ChatResponse
		if err := json.Unmarshal(data, &response); err != nil {
			return "", fmt.Errorf("解析 %s: %w", entry.Name(), err)
		}
		hasPlan := false
		for _, call := range response.ToolCalls {
			if call.Name == llm.PlanGoalToolName {
				hasPlan = true
				break
			}
		}
		if !hasPlan {
			continue
		}
		if planPath != "" {
			return "", fmt.Errorf("归档中存在多个 plan_goal 响应：%s 与 %s", planPath, path)
		}
		planPath = path
	}
	if planPath == "" {
		return "", fmt.Errorf("归档中找不到结构化 %s ToolCall；Content 不能替代计划", llm.PlanGoalToolName)
	}
	return planPath, nil
}

func archivedResponseName(name string) bool {
	if len(name) != len("001-response.json") || !strings.HasSuffix(name, "-response.json") {
		return false
	}
	_, err := strconv.Atoi(name[:3])
	return err == nil
}
