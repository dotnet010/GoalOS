package missionengine

import (
	"reflect"
	"strings"
	"testing"

	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/test/ignitionkit"
)

func TestPlanNestedRawTypes_DetectsWithoutCoercing(t *testing.T) {
	tests := []struct {
		name       string
		arguments  string
		wantFields []string
		wantTypes  map[string]string
	}{
		{
			name:      "native arrays and objects",
			arguments: `{"nodes":[{"id":"1","type":"action"}],"edges":[]}`,
			wantTypes: map[string]string{"$.nodes": "array", "$.nodes[]": "object", "$.edges": "array"},
		},
		{
			name:       "stringified nodes requires candidate A",
			arguments:  `{"nodes":"[{\"id\":\"1\"}]","edges":[]}`,
			wantFields: []string{"$.nodes"},
			wantTypes:  map[string]string{"$.nodes": "string", "$.edges": "array"},
		},
		{
			name:       "stringified edge element requires candidate A",
			arguments:  `{"nodes":[],"edges":["{\"from\":\"1\",\"to\":\"2\"}"]}`,
			wantFields: []string{"$.edges[]"},
			wantTypes:  map[string]string{"$.nodes": "array", "$.edges": "array", "$.edges[]": "string"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			types, fields, err := planNestedRawTypes(tc.arguments)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(fields, tc.wantFields) {
				t.Fatalf("字符串化字段=%v，期望 %v", fields, tc.wantFields)
			}
			for path, want := range tc.wantTypes {
				if types[path] != want {
					t.Errorf("%s 原始类型=%q，期望 %q；全部=%v", path, types[path], want, types)
				}
			}
		})
	}
}

func TestPlanProductionSummary_SeparatesAvailabilityAndConditionalValidity(t *testing.T) {
	available := ignitionkit.ContextUsageReport{PromptEvalCountAvailable: true}
	results := []planProductionResult{
		{
			alignLiveResult: alignLiveResult{StatusCode: 200, ElapsedMS: 1000, ToolCalls: 1, ToolCallIDPresent: true, ToolName: llm.PlanGoalToolName, ContextUsage: available, Success: true},
			GoalIndex:       1, ProductionPlanPass: true, NestedRawTypes: map[string]string{"$.nodes": "array"},
		},
		{
			alignLiveResult: alignLiveResult{ElapsedMS: 300001, TransportError: "context deadline exceeded", ContextUsage: available},
			GoalIndex:       2,
		},
		{
			alignLiveResult: alignLiveResult{StatusCode: 200, ElapsedMS: 2000, ToolCalls: 1, ToolCallIDPresent: true, ToolName: llm.PlanGoalToolName, ContextUsage: available, SchemaError: "bad nested type"},
			GoalIndex:       3, NestedRawTypes: map[string]string{"$.nodes": "string"},
		},
	}
	summary := summarizePlanProduction("qwen3.8", "http://localhost:11434", 8192, results)
	if summary.ReturnedWithin300s != 2 || summary.RightCensored300s != 1 || summary.Successes != 1 {
		t.Fatalf("可用性/删失/完整成功计数错误: %+v", summary)
	}
	if summary.BudgetAvailabilityRate != 2.0/3.0 || summary.ConditionalValidityRate == nil || *summary.ConditionalValidityRate != 0.5 {
		t.Fatalf("可用性与条件有效性被混合: %+v", summary)
	}
	if summary.PerGoal["G2"].ConditionalValidityRate != nil || summary.PerGoal["G3"].ConditionalValidityRate == nil || *summary.PerGoal["G3"].ConditionalValidityRate != 0 {
		t.Fatalf("逐目标条件有效性分母错误: %+v", summary.PerGoal)
	}
	if summary.GoalNestedRawTypes["G3"]["$.nodes"]["string"] != 1 || summary.CoercedCalls != 0 {
		t.Fatalf("原始类型或 coercion 汇总错误: %+v", summary)
	}
}

func TestPlanProductionFailureForms_MissingContextIsFailClosed(t *testing.T) {
	forms := planProductionFailureForms(planProductionResult{})
	if !strings.Contains(strings.Join(forms, ","), "context_budget") {
		t.Fatalf("缺 prompt_eval_count 必须单列 context_budget: %v", forms)
	}
}

func TestPlanProductionFailureForms_RightCensorIsNotParseOrEnvelopeFailure(t *testing.T) {
	forms := strings.Join(planProductionFailureForms(planProductionResult{
		alignLiveResult: alignLiveResult{ElapsedMS: 300001, TransportError: "context deadline exceeded"},
	}), ",")
	if !strings.Contains(forms, "right_censored_300s") {
		t.Fatalf("300 秒取消必须单列右删失: %v", forms)
	}
	for _, forbidden := range []string{"production_parse", "schema", "tool_envelope", "protocol"} {
		if strings.Contains(forms, forbidden) {
			t.Fatalf("右删失不得伪装成 %s 失败: %v", forbidden, forms)
		}
	}
}
