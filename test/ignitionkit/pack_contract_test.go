package ignitionkit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/goalos/goalos/internal/llm"
	llmopenai "github.com/goalos/goalos/internal/llm/openai"
	"github.com/goalos/goalos/internal/statestore"
	"github.com/goalos/goalos/pkg/events"
	"github.com/goalos/goalos/test/semanticwal"
)

func newContractPack(t *testing.T) *Pack {
	t.Helper()
	root := t.TempDir()
	p, err := Create(root, "contract", "goal_evidence_contract")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() {
		// Seal 会移除写位；先恢复测试临时目录的可清理性。
		_ = filepath.WalkDir(p.RunDir, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if entry.IsDir() {
				_ = os.Chmod(path, 0o700)
			} else {
				_ = os.Chmod(path, 0o600)
			}
			return nil
		})
	})
	return p
}

func TestPackWriteSensitive_SanitizesAndRequests0600(t *testing.T) {
	p := newContractPack(t)
	const secret = "sk-or-contractSecret123"
	raw := []byte(`{"choices":[{"message":{"reasoning":"` + secret + `"}}]}`)
	if err := p.WriteSensitive(filepath.Join("llm", "001-response.json"), raw); err != nil {
		t.Fatalf("WriteSensitive: %v", err)
	}
	path := p.EvidencePath(filepath.Join("llm", "001-response.json"))
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), secret) || !strings.Contains(string(got), "[REDACTED]") {
		t.Fatalf("敏感响应未按 SanitizeReasoning 落盘：%q", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("敏感证据权限=%#o，期望 0600", info.Mode().Perm())
	}
	if runtime.GOOS == "windows" {
		t.Logf("Windows Go FileMode 不表达 POSIX 0600；创建参数为 0600，实际 Stat=%#o", info.Mode().Perm())
	}
}

func TestPackWrite_FailClosedOnOverwriteAndEscape(t *testing.T) {
	p := newContractPack(t)
	if err := p.Write("artifact.txt", []byte("original")); err != nil {
		t.Fatal(err)
	}
	if err := p.Write("artifact.txt", []byte("replacement")); err == nil {
		t.Fatal("重复证据路径必须失败，不得覆盖")
	}
	got, err := os.ReadFile(p.EvidencePath("artifact.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "original" {
		t.Fatalf("覆盖失败后原证据被改变：%q", got)
	}
	if err := p.Write(filepath.Join("..", "escape.txt"), []byte("bad")); err == nil {
		t.Fatal("证据路径越界必须失败")
	}
	if _, err := os.Stat(filepath.Join(p.RunDir, "escape.txt")); !os.IsNotExist(err) {
		t.Fatalf("越界文件不应存在，Stat err=%v", err)
	}
}

func TestPackSeal_ManifestAndNoFurtherWrites(t *testing.T) {
	p := newContractPack(t)
	payload := []byte("stable-evidence\n")
	if err := p.Write("nested/fact.txt", payload); err != nil {
		t.Fatal(err)
	}
	if err := p.Seal(); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if err := p.Write("after-seal.txt", []byte("bad")); err == nil {
		t.Fatal("Seal 后写入必须失败")
	}
	if err := p.Seal(); err == nil {
		t.Fatal("重复 Seal 必须失败")
	}
	manifest, err := os.ReadFile(p.EvidencePath(manifestName))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	line := hex.EncodeToString(sum[:]) + "  nested/fact.txt\n"
	if !strings.Contains(string(manifest), line) {
		t.Fatalf("manifest 缺证据哈希行 %q；实际：\n%s", line, manifest)
	}
	got, err := os.ReadFile(p.EvidencePath(filepath.Join("nested", "fact.txt")))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("Seal 改变证据内容：%q", got)
	}
}

func writeSemanticWALContractFixture(t *testing.T, p *Pack, eventTypes ...string) {
	t.Helper()
	store := statestore.New(filepath.Join(p.RunDir, "wal-source"))
	for _, eventType := range eventTypes {
		if err := store.Append(p.GoalID, events.NewEvent(eventType, p.GoalID, "contract")); err != nil {
			t.Fatalf("Append %s: %v", eventType, err)
		}
	}
	wal, err := os.ReadFile(filepath.Join(p.RunDir, "wal-source", p.GoalID, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(filepath.Join("wal", "events.jsonl"), wal); err != nil {
		t.Fatal(err)
	}
}

func writeSemanticPlanContractFixture(t *testing.T, p *Pack) {
	t.Helper()
	response := llm.ChatResponse{ToolCalls: []llm.ToolCall{{
		ID: "call-plan-contract", Name: llm.PlanGoalToolName, Arguments: `{"nodes":[{"id":"1"}],"edges":[]}`,
	}}}
	data, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.WriteSensitive(filepath.Join("llm", "002-response.json"), data); err != nil {
		t.Fatal(err)
	}
}

func TestPackSemanticWAL_ReportAndManifest(t *testing.T) {
	p := newContractPack(t)
	writeSemanticWALContractFixture(t, p, events.TypeGoalCompleted)
	writeSemanticPlanContractFixture(t, p)
	if err := p.RunSemanticWAL(); err != nil {
		t.Fatalf("RunSemanticWAL: %v", err)
	}
	data, err := os.ReadFile(p.EvidencePath(semanticWALReport))
	if err != nil {
		t.Fatal(err)
	}
	var report semanticwal.Report
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if !report.Passed() || len(report.Invariants) != 5 || report.Invariants[0].Status != semanticwal.StatusPass {
		t.Fatalf("良好 WAL 应产生实质 PASS 和五项三态矩阵：%+v", report)
	}
	if err := p.Seal(); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	manifest, err := os.ReadFile(p.EvidencePath(manifestName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(manifest), "  semanticwal/report.json\n") {
		t.Fatalf("semanticwal 报告未纳入 SHA-256：\n%s", manifest)
	}
}

func TestPackSemanticWAL_MissingPlanCannotSeal(t *testing.T) {
	p := newContractPack(t)
	writeSemanticWALContractFixture(t, p, events.TypeGoalCompleted)
	if err := p.RunSemanticWAL(); err == nil {
		t.Fatal("缺结构化计划时必须无法运行 semanticwal")
	}
	if err := p.Seal(); err == nil {
		t.Fatal("semanticwal 无法运行时证据包不得封存")
	}
	if _, err := os.Stat(p.EvidencePath(manifestName)); !os.IsNotExist(err) {
		t.Fatalf("无效证据包不应生成 manifest，Stat err=%v", err)
	}
}

func TestPackSemanticWAL_PreservesFirstViolationSeq(t *testing.T) {
	p := newContractPack(t)
	writeSemanticWALContractFixture(t, p, events.TypeGoalFailed, events.TypeMissionGenerated)
	writeSemanticPlanContractFixture(t, p)
	if err := p.RunSemanticWAL(); err != nil {
		t.Fatalf("含 FAIL 的可读证据仍应完成校验并归档: %v", err)
	}
	data, err := os.ReadFile(p.EvidencePath(semanticWALReport))
	if err != nil {
		t.Fatal(err)
	}
	var report semanticwal.Report
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	first := report.Invariants[0].FirstViolation
	if report.Invariants[0].Status != semanticwal.StatusFail || first == nil || first.TerminalSeq != 1 || first.ProgressSeq != 2 {
		t.Fatalf("I1 首个违例必须保留原始 seq 1→2：%+v", report.Invariants[0])
	}
}

type staticChatClient struct{}

func (staticChatClient) Chat(context.Context, *llm.ChatRequest) (*llm.ChatResponse, error) {
	return &llm.ChatResponse{Content: "ok", StopReason: llm.StopReasonStop}, nil
}

func (staticChatClient) ChatStream(context.Context, *llm.ChatRequest) (<-chan llm.ChatStreamEvent, error) {
	return nil, nil
}

func TestLLMRecorder_RequestWriteFailureAbortsCall(t *testing.T) {
	p := newContractPack(t)
	if err := p.Write(filepath.Join("llm", "001-request.json"), []byte("preexisting")); err != nil {
		t.Fatal(err)
	}
	recorder := NewLLMRecorder(p, staticChatClient{})
	response, err := recorder.Chat(context.Background(), &llm.ChatRequest{})
	if err == nil || response != nil {
		t.Fatalf("请求证据写失败必须中止调用：response=%+v err=%v", response, err)
	}
	if _, statErr := os.Stat(p.EvidencePath(filepath.Join("llm", "001-response.json"))); !os.IsNotExist(statErr) {
		t.Fatalf("请求证据失败后不得继续产生响应记录，Stat err=%v", statErr)
	}
}

func TestWireRecorder_PreservesSanitizedWireExchange(t *testing.T) {
	p := newContractPack(t)
	recorder := NewWireRecorder(p)
	err := recorder.Record(llmopenai.Exchange{
		RequestBody: []byte(`{"input":"sk-ant-wireSecret123"}`), ResponseBody: []byte("{\"raw\":true}\n"), StatusCode: 200,
	})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	request, err := os.ReadFile(p.EvidencePath(filepath.Join("llm", "wire-001-request.json")))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(request), "sk-ant-wireSecret123") || !strings.Contains(string(request), "[REDACTED]") {
		t.Fatalf("wire 请求未脱敏：%q", request)
	}
	response, err := os.ReadFile(p.EvidencePath(filepath.Join("llm", "wire-001-response.json")))
	if err != nil {
		t.Fatal(err)
	}
	if string(response) != "{\"raw\":true}\n" {
		t.Fatalf("wire 响应体被改写：%q", response)
	}
	meta, err := os.ReadFile(p.EvidencePath(filepath.Join("llm", "wire-001-meta.json")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(meta), `"status_code":200`) {
		t.Fatalf("wire 状态码未归档：%q", meta)
	}
}
