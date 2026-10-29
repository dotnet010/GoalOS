package semanticwal

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/internal/statestore"
	"github.com/goalos/goalos/pkg/events"
)

// LoadWAL 用权威 WAL parser 读取 JSON+CRC+version 行；损坏行一律 fail-closed。
func LoadWAL(path string) ([]events.Event, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("semanticwal: WAL 路径必须是显式绝对路径: %q", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("semanticwal: 打开 WAL: %w", err)
	}
	defer file.Close()

	var evts []events.Event
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		record, err := statestore.ParseWALLine(line, lineNo)
		if err != nil {
			return nil, fmt.Errorf("semanticwal: %s: %w", path, err)
		}
		var evt events.Event
		if err := json.Unmarshal(record.JSON, &evt); err != nil {
			return nil, fmt.Errorf("semanticwal: %s 第 %d 行 JSON: %w", path, lineNo, err)
		}
		evts = append(evts, evt)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("semanticwal: 扫描 WAL: %w", err)
	}
	return evts, nil
}

// LoadEdges 接受 {"edges":[...]} 或归档的高层 llm.ChatResponse。
// 对后者只读取唯一且带 ID 的 plan_goal ToolCall，不从 Content 推断计划。
func LoadEdges(path string) ([]Edge, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("semanticwal: 计划路径必须是显式绝对路径: %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("semanticwal: 读取计划: %w", err)
	}
	var direct struct {
		Edges []Edge `json:"edges"`
	}
	if err := json.Unmarshal(data, &direct); err == nil && direct.Edges != nil {
		return direct.Edges, nil
	}

	var response llm.ChatResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, fmt.Errorf("semanticwal: 计划既不是 edges 对象也不是 ChatResponse: %w", err)
	}
	var arguments string
	found := false
	for _, call := range response.ToolCalls {
		if call.Name != llm.PlanGoalToolName {
			continue
		}
		if found {
			return nil, fmt.Errorf("semanticwal: ChatResponse 含多个 %s ToolCall", llm.PlanGoalToolName)
		}
		found = true
		if strings.TrimSpace(call.ID) == "" {
			return nil, fmt.Errorf("semanticwal: %s ToolCall 缺 ID", llm.PlanGoalToolName)
		}
		arguments = call.Arguments
	}
	if !found || arguments == "" {
		return nil, fmt.Errorf("semanticwal: 找不到带参数的 %s ToolCall，且输入没有 edges 数组", llm.PlanGoalToolName)
	}
	if err := json.Unmarshal([]byte(arguments), &direct); err != nil {
		return nil, fmt.Errorf("semanticwal: 解析 %s arguments: %w", llm.PlanGoalToolName, err)
	}
	if direct.Edges == nil {
		return nil, fmt.Errorf("semanticwal: %s arguments 缺 edges 数组", llm.PlanGoalToolName)
	}
	return direct.Edges, nil
}
