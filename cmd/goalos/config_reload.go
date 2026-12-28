package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sync"

	"github.com/goalos/goalos/internal/config"
	"github.com/goalos/goalos/internal/daemon"
	"github.com/goalos/goalos/internal/eventbus"
	"github.com/goalos/goalos/internal/missionengine"
	"github.com/goalos/goalos/pkg/events"
)

// configReloadCoordinator 用顺序令牌串行化 HTTP 与 SIGHUP 重载。
// 后一代在前一代同步事件完成前不得修改配置、替换 Agent 或自增代际。
// orderMu 只在链接令牌时短暂持有；ConfigReloaded Publish 期间不持任何协调器锁。
// 禁止从同步 ConfigReloaded handler 内同步发起新重载；异步 handoff 必须等待上一代完成。
type configReloadCoordinator struct {
	api           *daemon.Handler
	cfg           *config.Config
	bus           *eventbus.EventBus
	missionEng    *missionengine.Engine
	configPath    string
	orderMu       sync.Mutex
	publishTail   chan struct{}
	beforeWait    func() // 仅供并发测试观察令牌等待点；生产保持 nil。
	beforePublish func() // 仅供并发测试观察实际 Publish；生产保持 nil。
}

func newConfigReloadCoordinator(api *daemon.Handler, cfg *config.Config, bus *eventbus.EventBus,
	missionEng *missionengine.Engine, configPath string) *configReloadCoordinator {
	tail := make(chan struct{})
	close(tail)
	return &configReloadCoordinator{
		api: api, cfg: cfg, bus: bus, missionEng: missionEng,
		configPath: configPath, publishTail: tail,
	}
}

// Reload 在上一代完成后执行候选提交、Agent 对换、代际自增和事件发布。
// 失败重载不修改 live config、不换 Agent、不自增、不发布事件。
func (r *configReloadCoordinator) Reload() (*config.Config, int64, error) {
	r.orderMu.Lock()
	turn := r.publishTail
	done := make(chan struct{})
	r.publishTail = done
	r.orderMu.Unlock()
	defer close(done)

	if r.beforeWait != nil {
		r.beforeWait()
	}
	if turn != nil {
		<-turn
	}
	if err := r.cfg.Reload(r.configPath); err != nil {
		return nil, 0, err
	}
	snapshot := r.cfg.Snapshot()
	primary, fallback := buildReloadAgents(snapshot, r.bus)
	if r.missionEng != nil {
		// main 启动与 reload 使用同一 Agent/fallback 构造结果，并同代更新 autoConfirm。
		r.missionEng.SetAgentsAndAutoConfirm(primary, fallback, snapshot.Daemon.AutonomyLevel == "autonomous")
	}
	generation := r.api.IncrementConfigGeneration()
	if r.beforePublish != nil {
		r.beforePublish()
	}
	r.bus.Publish(events.Event{
		Type:   events.TypeConfigReloaded,
		Source: "daemon",
		Payload: map[string]interface{}{
			"approval_timeout_seconds": float64(snapshot.Policy.ApprovalTimeout),
			"token_ttl_seconds":        float64(snapshot.Policy.TokenTTL),
			"autonomy_level":           snapshot.Daemon.AutonomyLevel,
		},
	})
	return snapshot, generation, nil
}

// reloadFromSIGHUP 是生产 SIGHUP 循环的直接入口；测试可调用同一函数而不发送 OS 信号。
func reloadFromSIGHUP(r *configReloadCoordinator) (*config.Config, error) {
	snapshot, _, err := r.Reload()
	return snapshot, err
}

// buildReloadAgents 是 main 启动与 reload 共用的纯构造器；不发送模型请求。
func buildReloadAgents(snapshot *config.Config, bus *eventbus.EventBus) (missionengine.Agent, missionengine.Agent) {
	llm := snapshot.LLM
	apiKey := os.Getenv(llm.APIKeyEnv)
	if apiKey == "" {
		apiKey = os.Getenv("GOALOS_LLM_API_KEY")
	}
	if apiKey == "" {
		apiKey = llm.APIKey
	}
	model := llm.Model
	if value := os.Getenv("GOALOS_LLM_MODEL"); value != "" {
		model = value
	}
	maxTokens := llm.MaxTokens
	if maxTokens == 0 {
		maxTokens = 16384
	}

	var primary missionengine.Agent
	switch {
	case llm.Provider == "ollama" || os.Getenv("OLLAMA_MODEL") != "":
		if value := os.Getenv("OLLAMA_MODEL"); value != "" {
			model = value
		}
		baseURL := llm.BaseURL
		if baseURL == "" {
			baseURL = "http://localhost:11434"
		}
		primary = missionengine.NewGoalAgentWithBus(missionengine.NewOllamaClient(model, baseURL, maxTokens), bus)
	case llm.BaseURL != "" || os.Getenv("GOALOS_LLM_BASE_URL") != "":
		baseURL := llm.BaseURL
		if value := os.Getenv("GOALOS_LLM_BASE_URL"); value != "" {
			baseURL = value
		}
		primary = missionengine.NewGoalAgentWithBus(missionengine.NewCloudLLMClient(baseURL, apiKey, model, maxTokens), bus)
	default:
		// 与 main 的 fresh-start 默认行为一致：未配置 Provider/端点时保持 StubAgent。
		primary = missionengine.NewStubAgent()
	}
	if goalAgent, ok := primary.(*missionengine.GoalAgent); ok {
		goalAgent.SetPlanTimeout(llm.PlanTimeout)
	}

	var fallback missionengine.Agent
	// 与 fresh-start 一致：Provider 列表第二项即启动 fallback；不得残留上一代 reload fallback。
	if len(snapshot.MultiLLM.Providers) > 1 {
		provider := snapshot.MultiLLM.Providers[1]
		fallbackTokens := provider.MaxTokens
		if fallbackTokens == 0 {
			fallbackTokens = 16384
		}
		client := missionengine.NewCloudLLMClient(provider.BaseURL, provider.APIKey, provider.Model, fallbackTokens)
		fallback = missionengine.NewGoalAgentWithBus(client, bus)
	}
	return primary, fallback
}

func writeReloadJSON(w http.ResponseWriter, status int, payload interface{}) {
	data, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[Daemon] reload JSON marshal failed: %v", err)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(data); err != nil {
		log.Printf("[Daemon] reload JSON write failed: %v", err)
	}
}
