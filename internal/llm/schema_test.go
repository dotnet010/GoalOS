package llm_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/goalos/goalos/internal/llm"
	"github.com/sashabaranov/go-openai/jsonschema"
)

func TestAlignAnalyzeTool_DirectNestedObjectsRejectJSONStrings(t *testing.T) {
	tool, err := llm.AlignAnalyzeTool()
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Definition
	if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
		t.Fatal(err)
	}
	if len(schema.Defs) != 0 {
		t.Errorf("顶层嵌套对象展开后不应保留无用 $defs: %+v", schema.Defs)
	}
	for _, key := range []string{"criteria", "analysis"} {
		property, ok := schema.Properties[key]
		if !ok {
			t.Fatalf("schema 缺少 %s", key)
		}
		if property.Ref != "" || property.Type != jsonschema.Object || len(property.Properties) == 0 {
			t.Errorf("%s 必须是带显式 properties 的直接 object: %+v", key, property)
		}
		if !strings.Contains(property.Description, "JSON 对象") || !strings.Contains(property.Description, "字符串") {
			t.Errorf("%s 描述必须明确对象而非字符串: %q", key, property.Description)
		}
		if disabled, ok := property.AdditionalProperties.(bool); !ok || disabled {
			t.Errorf("%s 必须保留 additionalProperties=false", key)
		}
	}

	valid := `{"criteria":{"goal_type":"automation","success_definition":"完成固定目标","acceptance_criteria":["结果可验证"],"constraints":[],"must_have":["结果"],"complexity":"low"},"analysis":{"complexity":"low","required_capabilities":["shell.execute"],"suggested_flow":"generic-v1","risk_assessment":"L1","estimated_steps":1,"reasoning":"确定性测试"}}`
	var decoded interface{}
	if err := schema.Unmarshal(valid, &decoded); err != nil {
		t.Fatalf("真实好输入不得被误拒: %v", err)
	}
	doubleEncoded := `{"criteria":"{\"goal_type\":\"automation\"}","analysis":{}}`
	if err := schema.Unmarshal(doubleEncoded, &decoded); err == nil {
		t.Fatal("schema 声明 object 的 JSON 字符串必须被拒绝")
	}
	if !strings.Contains(tool.Description, "不得是字符串") {
		t.Errorf("工具描述必须明确禁止嵌套 JSON 字符串: %q", tool.Description)
	}
}
