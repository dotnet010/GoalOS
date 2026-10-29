package ignitionkit

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// 健康数据尚未取得；以下值只用于让门具备可执行的红/绿两侧，绝不是健康基线。
	PlaceholderMinVRAMRatio           = 0.90
	PlaceholderMinEvalTokensPerSecond = 10.0
	LiveHealthProbeNumPredict         = 64
	LiveHealthGateFile                = "health-gate.json"
	LiveHealthStatusPass              = "PASS"
	LiveHealthStatusSkip              = "SKIP_ENVIRONMENT_DEGRADED"
)

const (
	liveHealthPrewarmPrompt = "Reply with OK."
	liveHealthProbePrompt   = "Count from 1 to 20, separated by spaces."
)

type liveHealthCommandRunner func(context.Context, string, ...string) ([]byte, error)

// LiveHealthConfig 只描述本地 Ollama 健康门，不进入生产 Provider 配置。
// 默认阈值均为占位值；健康数据采集前不得把它们表述为 T_needed 推导结果。
type LiveHealthConfig struct {
	BaseURL                string
	Model                  string
	MinVRAMRatio           float64
	MinEvalTokensPerSecond float64
	ThresholdBasis         string
	HTTPClient             *http.Client

	commandRunner liveHealthCommandRunner
	lockPath      string
}

type LiveHealthThresholds struct {
	MinVRAMRatio           float64 `json:"min_vram_ratio"`
	MinEvalTokensPerSecond float64 `json:"min_eval_tokens_per_second"`
	Basis                  string  `json:"basis"`
	ContextRedAboveRatio   float64 `json:"context_red_above_ratio"`
}

type LiveHealthCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

type OllamaLoadedModel struct {
	Name          string `json:"name"`
	Model         string `json:"model"`
	Size          int64  `json:"size"`
	Digest        string `json:"digest"`
	ExpiresAt     string `json:"expires_at"`
	SizeVRAM      int64  `json:"size_vram"`
	ContextLength int64  `json:"context_length"`
	Processor     string `json:"processor,omitempty"`
	Runner        string `json:"runner,omitempty"`
}

type LiveHealthProbe struct {
	Kind                string  `json:"kind"`
	NumPredict          int     `json:"num_predict"`
	PromptEvalCount     *int64  `json:"prompt_eval_count"`
	EvalCount           int64   `json:"eval_count"`
	EvalDurationNS      int64   `json:"eval_duration_ns"`
	EvalTokensPerSecond float64 `json:"eval_tokens_per_second"`
	Error               string  `json:"error,omitempty"`
}

type LiveNvidiaCheck struct {
	Status             string `json:"status"`
	Command            string `json:"command"`
	Output             string `json:"output,omitempty"`
	Error              string `json:"error,omitempty"`
	OllamaProcessRows  int    `json:"ollama_process_rows"`
	OllamaUsedMemoryMB int64  `json:"ollama_used_memory_mb"`
}

type LiveHealthReport struct {
	Status                  string               `json:"status"`
	SkipCategory            string               `json:"skip_category,omitempty"`
	StartedAt               time.Time            `json:"started_at"`
	EndedAt                 time.Time            `json:"ended_at"`
	BaseURL                 string               `json:"base_url"`
	Model                   string               `json:"model"`
	OllamaVersion           string               `json:"ollama_version"`
	ModelDigest             string               `json:"model_digest"`
	NumCtx                  int64                `json:"num_ctx"`
	Thresholds              LiveHealthThresholds `json:"thresholds"`
	LoadedModel             *OllamaLoadedModel   `json:"loaded_model,omitempty"`
	VRAMRatio               float64              `json:"vram_ratio"`
	Nvidia                  LiveNvidiaCheck      `json:"nvidia_smi"`
	Prewarm                 LiveHealthProbe      `json:"prewarm"`
	Throughput              LiveHealthProbe      `json:"throughput"`
	ExclusiveLockPath       string               `json:"exclusive_lock_path"`
	ExclusiveLockScope      string               `json:"exclusive_lock_scope"`
	ExternalInflightVisible bool                 `json:"external_inflight_visible"`
	Checks                  []LiveHealthCheck    `json:"checks"`
	Failures                []string             `json:"failures,omitempty"`
}

func (r LiveHealthReport) Passed() bool { return r.Status == LiveHealthStatusPass }

// ContextUsageReport 对每次业务请求保留 prompt_eval_count 的可缺失语义。
// OpenAI 兼容响应的 usage.prompt_tokens 在此作为对应计数来源明确记录。
type ContextUsageReport struct {
	PromptEvalCount          *int64  `json:"prompt_eval_count"`
	PromptEvalCountAvailable bool    `json:"prompt_eval_count_available"`
	Source                   string  `json:"source"`
	NumCtx                   int64   `json:"num_ctx"`
	Ratio                    float64 `json:"ratio"`
	RedAbove90Percent        bool    `json:"red_above_90_percent"`
}

type liveHealthTest interface {
	Helper()
	Cleanup(func())
	Errorf(string, ...interface{})
	Fatalf(string, ...interface{})
	Skipf(string, ...interface{})
}

// RequireOllamaHealthy 是所有真实 Ollama 车道的唯一健康入口。
// 健康失败会先写 SKIP/无效证据并封存，再 Skip；业务请求不得在此之前发出。
func RequireOllamaHealthy(t liveHealthTest, pack *Pack, cfg LiveHealthConfig) LiveHealthReport {
	t.Helper()
	pack.markLiveHealthRequired()
	report, release, err := runOllamaHealthGate(pack, cfg)
	if err != nil {
		if release != nil {
			_ = release()
		}
		t.Fatalf("live 健康门证据无效: %v", err)
		return report
	}
	if !report.Passed() {
		invalid := map[string]interface{}{
			"status": "INVALID_ENVIRONMENT_SKIP", "reason": "live 健康门未通过，未发出业务请求",
			"health_gate": LiveHealthGateFile, "skip_is_not_pass_or_failure": true,
		}
		if err := pack.WriteJSON("run-invalid.json", invalid); err != nil {
			if release != nil {
				_ = release()
			}
			t.Fatalf("live 健康门失败且无效标记写失败: %v", err)
			return report
		}
		if err := pack.Seal(); err != nil {
			if release != nil {
				_ = release()
			}
			t.Fatalf("live 健康门失败且证据封存失败: %v", err)
			return report
		}
		if release != nil {
			if err := release(); err != nil {
				t.Fatalf("释放 live 独占锁失败: %v", err)
				return report
			}
		}
		t.Skipf("因环境降级跳过（不是通过也不是业务失败）：%s", strings.Join(report.Failures, "；"))
		return report
	}
	t.Cleanup(func() {
		if release != nil {
			if err := release(); err != nil {
				t.Errorf("释放 live 独占锁失败: %v", err)
			}
		}
	})
	return report
}

func normalizeLiveHealthConfig(cfg LiveHealthConfig) (LiveHealthConfig, error) {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "http://localhost:11434"
	}
	parsed, err := url.Parse(cfg.BaseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return cfg, fmt.Errorf("Ollama base URL 必须是无凭据/查询/片段的绝对 HTTP URL: %q", cfg.BaseURL)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return cfg, fmt.Errorf("Ollama base URL scheme 必须是 http/https: %q", cfg.BaseURL)
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Model == "" {
		cfg.Model = "qwen3.8"
	}
	if cfg.MinVRAMRatio < 0 || cfg.MinVRAMRatio > 1 || cfg.MinEvalTokensPerSecond < 0 {
		return cfg, fmt.Errorf("健康阈值越界: vram=%f tokens/s=%f", cfg.MinVRAMRatio, cfg.MinEvalTokensPerSecond)
	}
	if cfg.MinVRAMRatio == 0 {
		cfg.MinVRAMRatio = PlaceholderMinVRAMRatio
	}
	if cfg.MinEvalTokensPerSecond == 0 {
		cfg.MinEvalTokensPerSecond = PlaceholderMinEvalTokensPerSecond
	}
	if cfg.ThresholdBasis == "" {
		cfg.ThresholdBasis = "placeholder_pending_healthy_T_needed"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}
	if cfg.commandRunner == nil {
		cfg.commandRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		}
	}
	if cfg.lockPath == "" {
		cfg.lockPath = filepath.Join(os.TempDir(), "goalos-ollama-live-exclusive.lock")
	}
	cfg.lockPath, err = filepath.Abs(cfg.lockPath)
	if err != nil {
		return cfg, fmt.Errorf("live 锁路径必须可转为绝对路径: %w", err)
	}
	return cfg, nil
}

func runOllamaHealthGate(pack *Pack, cfg LiveHealthConfig) (LiveHealthReport, func() error, error) {
	cfg, err := normalizeLiveHealthConfig(cfg)
	if err != nil {
		return LiveHealthReport{}, nil, err
	}
	report := LiveHealthReport{
		Status: LiveHealthStatusSkip, SkipCategory: "因环境降级跳过",
		StartedAt: time.Now().UTC(), BaseURL: cfg.BaseURL, Model: cfg.Model,
		Thresholds: LiveHealthThresholds{
			MinVRAMRatio: cfg.MinVRAMRatio, MinEvalTokensPerSecond: cfg.MinEvalTokensPerSecond,
			Basis: cfg.ThresholdBasis, ContextRedAboveRatio: 0.90,
		},
		ExclusiveLockPath:       cfg.lockPath,
		ExclusiveLockScope:      "所有使用 ignitionkit 健康门的 GoalOS live 进程；锁持有至业务运行结束",
		ExternalInflightVisible: false,
		Nvidia:                  LiveNvidiaCheck{Status: "UNAVAILABLE", Command: "nvidia-smi --query-compute-apps=pid,process_name,used_memory --format=csv,noheader,nounits"},
	}
	lock, lockFailure, err := acquireLiveHealthLock(cfg.lockPath, pack.RunID, cfg.BaseURL)
	if err != nil {
		return report, nil, fmt.Errorf("创建 live 独占锁: %w", err)
	}
	if lockFailure != "" {
		report.Failures = append(report.Failures, lockFailure)
		report.Checks = append(report.Checks, LiveHealthCheck{Name: "exclusive_inflight", Status: "FAIL", Detail: lockFailure})
		return finishLiveHealthReport(pack, report, nil)
	}
	report.Checks = append(report.Checks, LiveHealthCheck{Name: "exclusive_inflight", Status: "PASS", Detail: "取得跨进程独占锁；外部非 GoalOS 客户端在途状态不可由 /api/ps 观测"})
	release := sync.OnceValue(lock.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var version struct {
		Version string `json:"version"`
	}
	if err := getLiveHealthJSON(ctx, cfg.HTTPClient, cfg.BaseURL+"/api/version", &version); err != nil {
		report.Failures = append(report.Failures, "读取 /api/version: "+err.Error())
		report.Checks = append(report.Checks, LiveHealthCheck{Name: "version", Status: "FAIL", Detail: err.Error()})
	} else {
		report.OllamaVersion = version.Version
		status := "PASS"
		if version.Version == "" {
			status = "FAIL"
			report.Failures = append(report.Failures, "Ollama 版本为空")
		}
		report.Checks = append(report.Checks, LiveHealthCheck{Name: "version", Status: status, Detail: version.Version})
	}

	var tags ollamaTagsResponse
	tagsErr := getLiveHealthJSON(ctx, cfg.HTTPClient, cfg.BaseURL+"/api/tags", &tags)
	var tagged *ollamaTagModel
	if tagsErr == nil {
		tagged = matchOllamaTag(tags.Models, cfg.Model)
		if tagged != nil {
			report.ModelDigest = tagged.Digest
			report.NumCtx = tagged.Details.ContextLength
		}
	}
	if tagsErr != nil || tagged == nil || tagged.Digest == "" {
		detail := "模型 digest 已记录"
		if tagsErr != nil {
			detail = tagsErr.Error()
		} else if tagged == nil {
			detail = "被测模型不在 /api/tags"
		} else {
			detail = "被测模型 digest 为空"
		}
		report.Failures = append(report.Failures, "模型身份: "+detail)
		report.Checks = append(report.Checks, LiveHealthCheck{Name: "model_digest", Status: "FAIL", Detail: detail})
	} else {
		report.Checks = append(report.Checks, LiveHealthCheck{Name: "model_digest", Status: "PASS", Detail: tagged.Digest})
	}

	prewarm, err := runLiveHealthChat(ctx, pack, cfg, "prewarm", liveHealthPrewarmPrompt, 1)
	if err != nil {
		return report, release, err
	}
	report.Prewarm = prewarm
	if prewarm.Error != "" {
		report.Failures = append(report.Failures, "预热: "+prewarm.Error)
		report.Checks = append(report.Checks, LiveHealthCheck{Name: "prewarm", Status: "FAIL", Detail: prewarm.Error})
	} else {
		report.Checks = append(report.Checks, LiveHealthCheck{Name: "prewarm", Status: "PASS", Detail: "原生 /api/chat 非流式预热完成"})
	}

	var ps struct {
		Models []OllamaLoadedModel `json:"models"`
	}
	psErr := getLiveHealthJSON(ctx, cfg.HTTPClient, cfg.BaseURL+"/api/ps", &ps)
	var loaded *OllamaLoadedModel
	if psErr == nil {
		loaded = matchOllamaLoadedModel(ps.Models, cfg.Model)
	}
	if loaded != nil {
		copy := *loaded
		report.LoadedModel = &copy
		if loaded.Size > 0 {
			report.VRAMRatio = float64(loaded.SizeVRAM) / float64(loaded.Size)
		}
		if loaded.ContextLength > 0 {
			report.NumCtx = loaded.ContextLength
		}
		if report.ModelDigest == "" {
			report.ModelDigest = loaded.Digest
		}
		digestPass := tagged == nil || loaded.Digest == tagged.Digest
		tagDigest := "<unavailable>"
		if tagged != nil {
			tagDigest = tagged.Digest
		}
		digestDetail := fmt.Sprintf("tags=%s ps=%s", tagDigest, loaded.Digest)
		if tagged == nil {
			digestDetail = "tags 模型不可用；ps digest=" + loaded.Digest
		}
		if !digestPass {
			report.Failures = append(report.Failures, "驻留模型 digest 不一致: "+digestDetail)
		}
		report.Checks = append(report.Checks, LiveHealthCheck{Name: "loaded_model_digest", Status: liveHealthPassFail(digestPass), Detail: digestDetail})
	}
	vramDetail := "被测模型未驻留"
	vramPass := false
	if psErr != nil {
		vramDetail = psErr.Error()
	} else if loaded != nil {
		vramDetail = fmt.Sprintf("size=%d size_vram=%d ratio=%.6f threshold=%.6f expires_at=%s", loaded.Size, loaded.SizeVRAM, report.VRAMRatio, cfg.MinVRAMRatio, loaded.ExpiresAt)
		vramPass = loaded.Size > 0 && loaded.SizeVRAM > 0 && report.VRAMRatio >= cfg.MinVRAMRatio
	}
	if !vramPass {
		report.Failures = append(report.Failures, "VRAM 驻留: "+vramDetail)
	}
	report.Checks = append(report.Checks, LiveHealthCheck{Name: "vram_residency", Status: liveHealthPassFail(vramPass), Detail: vramDetail})

	nvidia := checkLiveHealthNvidia(ctx, cfg)
	report.Nvidia = nvidia
	report.Checks = append(report.Checks, LiveHealthCheck{Name: "nvidia_smi_process", Status: nvidia.Status, Detail: nvidia.Error + nvidia.Output})
	if nvidia.Status == "FAIL" {
		report.Failures = append(report.Failures, "nvidia-smi 未核实 Ollama 显存占用")
	}

	throughput, err := runLiveHealthChat(ctx, pack, cfg, "throughput", liveHealthProbePrompt, LiveHealthProbeNumPredict)
	if err != nil {
		return report, release, err
	}
	report.Throughput = throughput
	throughputPass := throughput.Error == "" && throughput.EvalCount > 0 && throughput.EvalDurationNS > 0 && throughput.EvalTokensPerSecond >= cfg.MinEvalTokensPerSecond
	throughputDetail := fmt.Sprintf("eval_count=%d eval_duration_ns=%d tokens/s=%.6f threshold=%.6f", throughput.EvalCount, throughput.EvalDurationNS, throughput.EvalTokensPerSecond, cfg.MinEvalTokensPerSecond)
	if throughput.Error != "" {
		throughputDetail += " error=" + throughput.Error
	}
	if !throughputPass {
		report.Failures = append(report.Failures, "生成吞吐: "+throughputDetail)
	}
	report.Checks = append(report.Checks, LiveHealthCheck{Name: "native_generation_throughput", Status: liveHealthPassFail(throughputPass), Detail: throughputDetail})

	contextPass := report.NumCtx > 0
	contextDetail := fmt.Sprintf("num_ctx=%d", report.NumCtx)
	for _, probe := range []LiveHealthProbe{prewarm, throughput} {
		usage := contextUsage(report.NumCtx, probe.PromptEvalCount, "native /api/chat prompt_eval_count")
		contextDetail += fmt.Sprintf(" %s_prompt=%v ratio=%.6f", probe.Kind, probe.PromptEvalCount, usage.Ratio)
		if probe.Error == "" && probe.PromptEvalCount == nil {
			contextPass = false
			contextDetail += " " + probe.Kind + "_prompt_eval_count_missing"
		}
		if usage.RedAbove90Percent {
			contextPass = false
		}
	}
	if !contextPass {
		report.Failures = append(report.Failures, "上下文预算: "+contextDetail)
	}
	report.Checks = append(report.Checks, LiveHealthCheck{Name: "context_budget", Status: liveHealthPassFail(contextPass), Detail: contextDetail})
	return finishLiveHealthReport(pack, report, release)
}

func finishLiveHealthReport(pack *Pack, report LiveHealthReport, release func() error) (LiveHealthReport, func() error, error) {
	report.EndedAt = time.Now().UTC()
	if len(report.Failures) == 0 {
		report.Status = LiveHealthStatusPass
		report.SkipCategory = ""
	}
	if err := pack.WriteJSON(LiveHealthGateFile, report); err != nil {
		return report, release, fmt.Errorf("写健康门报告: %w", err)
	}
	pack.setLiveHealth(report)
	return report, release, nil
}

func liveHealthPassFail(pass bool) string {
	if pass {
		return "PASS"
	}
	return "FAIL"
}

func getLiveHealthJSON(ctx context.Context, client *http.Client, endpoint string, target interface{}) error {
	requestCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("JSON 解码: %w", err)
	}
	return nil
}

type ollamaTagsResponse struct {
	Models []ollamaTagModel `json:"models"`
}

type ollamaTagModel struct {
	Name    string `json:"name"`
	Model   string `json:"model"`
	Digest  string `json:"digest"`
	Details struct {
		ContextLength int64 `json:"context_length"`
	} `json:"details"`
}

func canonicalOllamaModel(name string) string {
	name = strings.TrimSpace(name)
	if name != "" && !strings.Contains(name, ":") {
		name += ":latest"
	}
	return name
}

func matchOllamaTag(models []ollamaTagModel, requested string) *ollamaTagModel {
	for i := range models {
		if canonicalOllamaModel(models[i].Model) == canonicalOllamaModel(requested) || canonicalOllamaModel(models[i].Name) == canonicalOllamaModel(requested) {
			return &models[i]
		}
	}
	return nil
}

func matchOllamaLoadedModel(models []OllamaLoadedModel, requested string) *OllamaLoadedModel {
	for i := range models {
		if canonicalOllamaModel(models[i].Model) == canonicalOllamaModel(requested) || canonicalOllamaModel(models[i].Name) == canonicalOllamaModel(requested) {
			return &models[i]
		}
	}
	return nil
}

type nativeHealthChatResponse struct {
	Done            bool   `json:"done"`
	Error           string `json:"error"`
	PromptEvalCount *int64 `json:"prompt_eval_count"`
	EvalCount       int64  `json:"eval_count"`
	EvalDuration    int64  `json:"eval_duration"`
}

func runLiveHealthChat(ctx context.Context, pack *Pack, cfg LiveHealthConfig, kind, prompt string, numPredict int) (LiveHealthProbe, error) {
	probe := LiveHealthProbe{Kind: kind, NumPredict: numPredict}
	requestBody, err := json.Marshal(map[string]interface{}{
		"model": cfg.Model, "stream": false, "think": false,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
		"options":  map[string]interface{}{"num_predict": numPredict, "temperature": 0},
	})
	if err != nil {
		return probe, err
	}
	if err := pack.WriteSensitive("health-"+kind+"-request.json", requestBody); err != nil {
		return probe, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, cfg.BaseURL+"/api/chat", bytes.NewReader(requestBody))
	if err != nil {
		probe.Error = err.Error()
		return probe, nil
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		probe.Error = err.Error()
		return probe, nil
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		probe.Error = err.Error()
		return probe, nil
	}
	if err := pack.WriteSensitive("health-"+kind+"-response.json", body); err != nil {
		return probe, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		probe.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		return probe, nil
	}
	var decoded nativeHealthChatResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		probe.Error = "原生响应 JSON 解码: " + err.Error()
		return probe, nil
	}
	probe.PromptEvalCount = decoded.PromptEvalCount
	probe.EvalCount = decoded.EvalCount
	probe.EvalDurationNS = decoded.EvalDuration
	if decoded.EvalDuration > 0 {
		probe.EvalTokensPerSecond = float64(decoded.EvalCount) / (float64(decoded.EvalDuration) / float64(time.Second))
	}
	if decoded.Error != "" {
		probe.Error = decoded.Error
	} else if !decoded.Done {
		probe.Error = "原生响应 done=false"
	}
	return probe, nil
}

func checkLiveHealthNvidia(ctx context.Context, cfg LiveHealthConfig) LiveNvidiaCheck {
	result := LiveNvidiaCheck{Status: "UNAVAILABLE", Command: "nvidia-smi --query-compute-apps=pid,process_name,used_memory --format=csv,noheader,nounits"}
	commandCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	output, err := cfg.commandRunner(commandCtx, "nvidia-smi", "--query-compute-apps=pid,process_name,used_memory", "--format=csv,noheader,nounits")
	result.Output = strings.TrimSpace(string(output))
	if err != nil {
		result.Error = err.Error()
		return result
	}
	reader := csv.NewReader(strings.NewReader(string(output)))
	reader.TrimLeadingSpace = true
	reader.FieldsPerRecord = -1
	rows, err := reader.ReadAll()
	if err != nil {
		result.Status = "FAIL"
		result.Error = "解析 nvidia-smi CSV: " + err.Error()
		return result
	}
	for _, row := range rows {
		if len(row) < 3 || !strings.Contains(strings.ToLower(row[1]), "ollama") {
			continue
		}
		memory, err := strconv.ParseInt(strings.TrimSpace(row[2]), 10, 64)
		if err != nil {
			result.Status = "FAIL"
			result.Error = "Ollama 显存字段不可解析: " + strings.TrimSpace(row[2])
			return result
		}
		result.OllamaProcessRows++
		result.OllamaUsedMemoryMB += memory
	}
	if result.OllamaProcessRows == 0 || result.OllamaUsedMemoryMB <= 0 {
		result.Status = "FAIL"
		result.Error = "nvidia-smi 可用，但没有带正显存占用的 Ollama 计算进程"
		return result
	}
	result.Status = "PASS"
	return result
}

type liveHealthLock struct {
	path string
	file *os.File
	once sync.Once
	err  error
}

func acquireLiveHealthLock(path, runID, baseURL string) (*liveHealthLock, string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, "", err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			held, _ := os.ReadFile(path)
			return nil, "另一 GoalOS live 运行持有独占锁: " + strings.TrimSpace(string(held)), nil
		}
		return nil, "", err
	}
	lock := &liveHealthLock{path: path, file: file}
	payload := fmt.Sprintf("pid=%d run_id=%s base_url=%s started_at=%s", os.Getpid(), runID, baseURL, time.Now().UTC().Format(time.RFC3339Nano))
	if _, err := file.WriteString(payload); err != nil {
		_ = lock.Close()
		return nil, "", err
	}
	return lock, "", nil
}

func (l *liveHealthLock) Close() error {
	l.once.Do(func() {
		if err := l.file.Close(); err != nil {
			l.err = err
		}
		if err := os.Remove(l.path); err != nil && !os.IsNotExist(err) {
			l.err = fmt.Errorf("删除 live 锁 %s: %w", l.path, err)
		}
	})
	return l.err
}

func contextUsage(numCtx int64, promptEvalCount *int64, source string) ContextUsageReport {
	report := ContextUsageReport{PromptEvalCount: promptEvalCount, Source: source, NumCtx: numCtx}
	if promptEvalCount != nil {
		report.PromptEvalCountAvailable = true
		if numCtx > 0 {
			report.Ratio = float64(*promptEvalCount) / float64(numCtx)
			report.RedAbove90Percent = report.Ratio > 0.90
		}
	}
	return report
}

// ContextUsage 供独立 live 探针把每次上下文占用嵌入逐次结果。
func (p *Pack) ContextUsage(promptEvalCount *int64) ContextUsageReport {
	p.healthMu.RLock()
	defer p.healthMu.RUnlock()
	if p.liveHealth == nil {
		return ContextUsageReport{PromptEvalCount: promptEvalCount, PromptEvalCountAvailable: promptEvalCount != nil, Source: "no live health report"}
	}
	return contextUsage(p.liveHealth.NumCtx, promptEvalCount, "OpenAI usage.prompt_tokens (Ollama prompt_eval_count)")
}

// NativeContextUsage 供原生 /api/chat 流式诊断记录同一上下文预算。
func (p *Pack) NativeContextUsage(promptEvalCount *int64) ContextUsageReport {
	p.healthMu.RLock()
	defer p.healthMu.RUnlock()
	if p.liveHealth == nil {
		return ContextUsageReport{PromptEvalCount: promptEvalCount, PromptEvalCountAvailable: promptEvalCount != nil, Source: "native /api/chat prompt_eval_count; no live health report"}
	}
	return contextUsage(p.liveHealth.NumCtx, promptEvalCount, "native /api/chat prompt_eval_count")
}

// RecordContextUsage 由共享 LLMRecorder 为每次真实业务交换单独落盘。
func (p *Pack) RecordContextUsage(rel string, promptEvalCount *int64) error {
	if !p.LiveHealthEnabled() {
		return nil
	}
	return p.WriteJSON(rel, p.ContextUsage(promptEvalCount))
}
