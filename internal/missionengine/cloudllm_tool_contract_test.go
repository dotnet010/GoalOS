package missionengine_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/internal/missionengine"
)

func TestCloudLLMContract_RequiredUsesCallerTools(t *testing.T) {
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-custom-1","choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-custom-1","type":"function","function":{"name":"record_result","arguments":"{\"ok\":true}"}}]},"finish_reason":"tool_calls"}]}`)
	}))
	t.Cleanup(server.Close)
	client := missionengine.NewCloudLLMClient(server.URL, "test-key", "cloud-model", 4096)

	response, err := client.Chat(context.Background(), &llm.ChatRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "记录结果"}},
		Tools: []llm.Tool{{
			Name:        "record_result",
			Description: "记录调用方结果",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`),
		}},
		ToolChoice: llm.ToolChoice{Mode: llm.ToolChoiceRequired},
	})
	if err != nil {
		t.Fatalf("CloudLLM Chat: %v", err)
	}
	var payload struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
		ToolChoice  string  `json:"tool_choice"`
		Temperature float32 `json:"temperature"`
		Seed        *int    `json:"seed"`
	}
	if err := json.Unmarshal(<-captured, &payload); err != nil {
		t.Fatalf("解析 wire 请求: %v", err)
	}
	if len(payload.Tools) != 1 || payload.Tools[0].Function.Name != "record_result" {
		t.Errorf("CloudLLM 必须发送调用方工具而非硬编码 plan_goal: %+v", payload.Tools)
	}
	if payload.Temperature != 0.3 || payload.Seed == nil || *payload.Seed != 42 {
		t.Errorf("迁移不得丢失 CloudLLM 既有采样配置: temperature=%v seed=%v", payload.Temperature, payload.Seed)
	}
	if payload.ToolChoice != "required" {
		t.Errorf("ToolChoice = %q，期望 required", payload.ToolChoice)
	}
	if response.Content != "" {
		t.Errorf("工具参数不得混入 Content: %q", response.Content)
	}
	if len(response.ToolCalls) != 1 || response.ToolCalls[0].ID != "call-custom-1" || response.ToolCalls[0].Name != "record_result" {
		t.Errorf("结构化响应未保留调用方 tool call: %+v", response.ToolCalls)
	}
}

func TestCloudLLMContract_ToolChoiceNoneKeepsCallerTools(t *testing.T) {
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"VERDICT: PASS"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(server.Close)
	client := missionengine.NewCloudLLMClient(server.URL, "test-key", "cloud-model", 4096)
	planTool, err := llm.PlanGoalTool()
	if err != nil {
		t.Fatal(err)
	}

	response, err := client.Chat(context.Background(), &llm.ChatRequest{
		Messages:   []llm.Message{{Role: llm.RoleUser, Content: "审查代码"}},
		Tools:      []llm.Tool{planTool},
		ToolChoice: llm.ToolChoice{Mode: llm.ToolChoiceNone},
	})
	if err != nil {
		t.Fatalf("CloudLLM Chat: %v", err)
	}
	var payload struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
		ToolChoice string `json:"tool_choice"`
	}
	if err := json.Unmarshal(<-captured, &payload); err != nil {
		t.Fatalf("解析 wire 请求: %v", err)
	}
	if payload.ToolChoice != "none" {
		t.Errorf("ToolChoice = %q，期望 none", payload.ToolChoice)
	}
	if len(payload.Tools) != 1 || payload.Tools[0].Function.Name != llm.PlanGoalToolName {
		t.Errorf("none 只控制选择，不得删除调用方工具: %+v", payload.Tools)
	}
	if response.Content != "VERDICT: PASS" || len(response.ToolCalls) != 0 {
		t.Errorf("纯文本投票响应被误改: %+v", response)
	}
}
