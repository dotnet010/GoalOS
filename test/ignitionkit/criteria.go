package ignitionkit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// CriterionResult 是原脚本一个编号断言的原样输出与通过状态。
type CriterionResult struct {
	ID     int    `json:"id"`
	Passed bool   `json:"passed"`
	Output string `json:"output"`
}

// CriteriaReport 保存原六断言脚本的独立 stdout/stderr 和数字退出码。
type CriteriaReport struct {
	ExitCode   int               `json:"exit_code"`
	StdoutPath string            `json:"stdout_path"`
	StderrPath string            `json:"stderr_path"`
	Results    []CriterionResult `json:"results"`
}

var criterionMarkers = []string{"── ①", "── ②", "── ③", "── ④", "── ⑤", "── ⑥"}

// EvaluateSixCriteria 对证据目录执行唯一既有六断言载体，不重写判据。
// bashPath/scriptPath 均转成显式绝对路径，避免 Windows 对 /tmp 等路径的歧义。
func EvaluateSixCriteria(p *Pack, bashPath, scriptPath string) (CriteriaReport, error) {
	report := CriteriaReport{ExitCode: -1}
	var err error
	bashPath, err = filepath.Abs(bashPath)
	if err != nil {
		return report, err
	}
	scriptPath, err = filepath.Abs(scriptPath)
	if err != nil {
		return report, err
	}
	stdout, err := createNew(p.EvidencePath(filepath.Join("criteria", "stdout.log")), 0o644)
	if err != nil {
		return report, err
	}
	stderr, err := createNew(p.EvidencePath(filepath.Join("criteria", "stderr.log")), 0o644)
	if err != nil {
		stdout.Close()
		return report, err
	}
	cmd := exec.Command(bashPath, scriptPath)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = append(os.Environ(),
		"GOALOS_HOME="+p.EvidencePath("home"),
		"GOAL_ID="+p.GoalID,
		"GOALOS_IGNITION_ENABLED=1",
	)
	runErr := cmd.Run()
	closeOut := stdout.Close()
	closeErr := stderr.Close()
	if runErr == nil {
		report.ExitCode = 0
	} else if exitErr, ok := runErr.(*exec.ExitError); ok {
		report.ExitCode = exitErr.ExitCode()
	}
	if err := p.Write(filepath.Join("criteria", "exit-code.txt"), []byte(strconv.Itoa(report.ExitCode)+"\n")); err != nil {
		return report, err
	}
	if closeOut != nil || closeErr != nil {
		return report, fmt.Errorf("关闭判据 stdout/stderr 失败: %v / %v", closeOut, closeErr)
	}
	if runErr != nil && report.ExitCode == -1 {
		return report, fmt.Errorf("六断言脚本未产生数字退出码: %w", runErr)
	}
	out, err := os.ReadFile(p.EvidencePath(filepath.Join("criteria", "stdout.log")))
	if err != nil {
		return report, err
	}
	text := string(out)
	for i, marker := range criterionMarkers {
		start := strings.Index(text, marker)
		if start < 0 {
			return report, fmt.Errorf("六断言输出缺第 %d 节，判据无效", i+1)
		}
		end := len(text)
		if i+1 < len(criterionMarkers) {
			next := strings.Index(text[start+len(marker):], criterionMarkers[i+1])
			if next < 0 {
				return report, fmt.Errorf("六断言输出缺第 %d 节边界，判据无效", i+2)
			}
			end = start + len(marker) + next
		} else if summary := strings.Index(text[start:], "\n=== ignition_test.sh:"); summary >= 0 {
			end = start + summary
		}
		section := text[start:end]
		report.Results = append(report.Results, CriterionResult{
			ID: i + 1, Passed: strings.Contains(section, "✅") && !strings.Contains(section, "❌"), Output: section,
		})
	}
	report.StdoutPath = p.EvidencePath(filepath.Join("criteria", "stdout.log"))
	report.StderrPath = p.EvidencePath(filepath.Join("criteria", "stderr.log"))
	if err := p.WriteJSON(filepath.Join("criteria", "report.json"), report); err != nil {
		return report, err
	}
	return report, nil
}

// Require 只改变调用方选择哪些既有断言计入该场景，不改变任何断言本身。
func (r CriteriaReport) Require(ids ...int) error {
	var failed []string
	for _, id := range ids {
		found := false
		for _, result := range r.Results {
			if result.ID == id {
				found = true
				if !result.Passed {
					failed = append(failed, strconv.Itoa(id))
				}
			}
		}
		if !found {
			return fmt.Errorf("判据报告缺断言 %d", id)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("原六断言未通过编号: %s（完整输出见 criteria/stdout.log）", strings.Join(failed, ","))
	}
	return nil
}
