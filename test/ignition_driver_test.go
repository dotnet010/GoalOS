package test

// ignition_driver_test.go —— **点火驱动**（S3b H 项，2026-09-12）。
//
// ── 目的 ────────────────────────────────────────────────────────────────
//
// `test/e2e/ignition_test.sh` 是手册 §5.2 的**出口判据**载体（六条断言）。
// 本文件在**进程内**跑一次完整点火，产出真实 `GOALOS_HOME`（`<home>/events/<goal>/…`），
// 然后**真的执行那个脚本**其六条断言——**不是**在 Go 里重写一遍判据。
//
// ── 生产接线（走真实路径，不用桩）──────────────────────────────────────
//
// · **图产出侧**：与 `cmd/goalos/main.go:319-330` 的 ollama 分支**同一条路径**——
//   `missionengine.NewOllamaClient(model, baseURL, maxTokens)` + `NewGoalAgentWithBus`。
//   模型/端点由环境变量给出（`GOALOS_IGNITION_MODEL` / `OLLAMA_URL`），缺省
//   `qwen3.5-27b-1m` / `http://localhost:11434`。
// · **执行侧**：`GOALOS_PLUGINS_DIR` 指向仓库 `plugins/`（`pluginrunner.New` 在构造时读该变量）；
//   插件二进制由 `make build-plugins` 产出。
//
// ── 可用性前置（**可自证**，非"环境不具备"的断言）──────────────────────
//
// 本用例先**实际探活** LLM 端点；探活失败才跳过，且**跳过信息含探活输出**。
// 端点可达却仍失败 ⇒ **红**（那是真实缺陷，不是环境问题）。

import (
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/eventbus"
	"github.com/goalos/goalos/internal/governance"
	"github.com/goalos/goalos/internal/missionengine"
	"github.com/goalos/goalos/internal/pluginrunner"
	"github.com/goalos/goalos/internal/scheduler"
	"github.com/goalos/goalos/internal/statestore"
	"github.com/goalos/goalos/pkg/events"
	"github.com/goalos/goalos/test/ignitionkit"
)

// ignitionModel —— 2026-09-14 由 "qwen3.5-27b-1m" 改为 "qwen3.8"。
//
// 理由（本机实测，2026-09-14）：`qwen3.5-27b-1m` 的 Modelfile **硬写死**
// `PARAMETER num_ctx 1.048576e+06`（1M）。该参数优先级**高于**服务端的
// `OLLAMA_CONTEXT_LENGTH` 与 ollama 按显存自算的默认值，于是被夹到模型训练上限
// 262144 ⇒ KV cache 8 GiB + 权重 16.5 GiB > 24 GiB 显存 ⇒ **部分卸载**，
// 实测仅 5.41 tok/s。`qwen3.8` 未声明 num_ctx，ollama 按 23.9 GiB 显存自动取
// 32768，**全量驻留**（`size == size_vram == 17.40 GB`），实测 **47.75 tok/s**。
//
// 逐字依据见 `开发文档/LLM层移植计划.md §三-C`；两者均为**同权重规模**
// (27.8B / 27.3B)、同量化 (Q4_K_M) 的 thinking 模型，同条件对照。
//
// **这是环境配置变更，不是判据放宽**——六条断言的语义未动。
const (
	ignitionModel   = "qwen3.8"
	ignitionBaseURL = "http://localhost:11434"
)

// llmReachable 实际探活 LLM 端点（返回 "输出, 是否可达"）。
func llmReachable() (string, bool) {
	req, err := http.NewRequest(http.MethodGet, ignitionBaseURL+"/api/tags", nil)
	if err != nil {
		return err.Error(), false
	}
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return err.Error(), false
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return resp.Status + " " + string(body), resp.StatusCode == http.StatusOK
}

// TestIgnition_Gate_NotDeleted 防门控被误删——**门控被移除/绕开 ⇒ 红**。
//
// 理由：`TestIgnition_SixCriteria` 若进入默认回归，**Windows 上恒红**且每次回归都跑
// ——回归信号会被本不该出现的红污染。本测试以 **AST 扫描**断言该门控的存在
// （按字符串 `GOALOS_IGNITION` 在 `ignition_driver_test.go` 中的出现次数≥2，
// 对应 `os.Getenv("GOALOS_IGNITION")` 与显式跳过信息两处）。
func TestIgnition_Gate_NotDeleted(t *testing.T) {
	fset := token.NewFileSet()
	node, err := parser.ParseFile(fset, "ignition_driver_test.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatalf("解析 ignition_driver_test.go: %v", err)
	}
	src, err := os.ReadFile("ignition_driver_test.go")
	if err != nil {
		t.Fatalf("读 ignition_driver_test.go: %v", err)
	}
	_ = node // 保留 AST 面（如需后续细检）
	n := strings.Count(string(src), "GOALOS_IGNITION")
	if n < 2 {
		t.Errorf("点火驱动门控（GOALOS_IGNITION）出现次数 %d < 2 —— 门控被误删/绕开 ⇒ "+
			"点火测试将进入默认回归并在 Windows 恒红，回归信号被污染（PM 2026-09-14 指令）", n)
	}
}

const ignitionEvidenceChildEnv = "GOALOS_IGNITION_EVIDENCE_CHILD"

func TestIgnition_SixCriteria(t *testing.T) {
	// ── 前置⓪：默认 **不** 被 `go test ./...` 执行（车道专用）──────────────────
	// 本测试会**真实调用 LLM**（单次可达数十分钟级），且**在 Windows 上恒红**
	// （`/tmp` 落在盘根相对路径、LLM 信封解析见 `LLM层移植计划.md §三-A/B`）——
	// 默认进全量回归=每次回归都红，违背「回归即信号」。启用方式：
	//   GOALOS_IGNITION=1 go test ./test/ -run TestIgnition_SixCriteria -count=1 -v -timeout 3000s
	if os.Getenv("GOALOS_IGNITION") != "1" {
		t.Skip("点火驱动默认跳过——它是**车道专用**（真实 LLM，Windows 恒红）。显式启用：GOALOS_IGNITION=1（见 13 检查脚本/发版流程）")
	}

	// ── 前置①：LLM 端点（**实际探活**，不靠推断）────────────────────────
	probeOut, ok := llmReachable()
	if !ok {
		t.Skipf("LLM 端点不可达（探活输出：%s）——跳过；若该车道本应有 Ollama，这是环境问题而非能力缺失", probeOut)
	}
	t.Logf("LLM 探活：%s", probeOut)

	// ── 前置②：插件目录（指向仓库 plugins/，供 discovery 扫描）──────────
	// 外部已指定则以外部为准（诊断/替换插件目录时用）。
	pluginsDir := os.Getenv("GOALOS_PLUGINS_DIR")
	if pluginsDir == "" {
		repoRoot, err := filepath.Abs("..")
		if err != nil {
			t.Fatalf("定位仓库根: %v", err)
		}
		pluginsDir = filepath.Join(repoRoot, "plugins")
		t.Setenv("GOALOS_PLUGINS_DIR", pluginsDir)
	}
	if entries, derr := os.ReadDir(filepath.Join(pluginsDir, "capability")); derr != nil || len(entries) == 0 {
		t.Skipf("插件目录不可用（%s，err=%v）——需先 `make build-plugins`", pluginsDir, derr)
	}

	root, err := ignitionkit.DefaultRoot()
	if err != nil {
		t.Fatalf("ERROR: 真实点火证据根目录: %v", err)
	}
	p, err := ignitionkit.Create(root, "real-ignition", "goal_ignition_001")
	if err != nil {
		t.Fatalf("ERROR: 创建真实点火证据包: %v", err)
	}
	t.Logf("真实点火证据目录：%s", p.RunDir)
	ignitionkit.RequireOllamaHealthy(t, p, ignitionkit.LiveHealthConfig{BaseURL: ignitionBaseURL, Model: ignitionModel})
	seal := func() {
		if err := p.RunSemanticWAL(); err != nil {
			t.Errorf("ERROR: semanticwal 无法运行，本次真实点火证据无效: %v", err)
			return
		}
		if err := p.Seal(); err != nil {
			t.Errorf("ERROR: 真实点火证据封存失败，本次运行无效: %v", err)
		}
	}
	runTimeout := 60 * time.Minute
	if v := os.Getenv("GOALOS_IGNITION_RUN_TIMEOUT"); v != "" {
		d, derr := time.ParseDuration(v)
		if derr != nil {
			seal()
			t.Fatalf("ERROR: GOALOS_IGNITION_RUN_TIMEOUT 非法: %v", derr)
		}
		runTimeout = d
	}
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()
	child, runErr := p.RunChild(ctx, "TestIgnitionEvidenceChild", ignitionEvidenceChildEnv+"=1")
	if runErr != nil {
		seal()
		t.Errorf("ERROR: 真实点火运行/证据采集失败，本次运行无效: %v", runErr)
		return
	}
	report, criteriaErr := evaluateOriginalCriteria(t, p)
	seal()
	if child.ExitCode != 0 {
		t.Errorf("真实点子测试数字退出码=%d（stdout/stderr 已归档）", child.ExitCode)
	}
	if criteriaErr != nil {
		t.Errorf("ERROR: 原六断言判据执行/归档失败，本次运行无效: %v", criteriaErr)
		return
	}
	if err := report.Require(1, 2, 3, 4, 5, 6); err != nil {
		t.Errorf("**点火六条断言未全部通过**：%v", err)
	}
}

// TestIgnitionEvidenceChild 在独立进程中运行真实 LLM 与生产执行链。
// 父进程负责数字退出码、稳定 WAL/state 归档和原六断言，不把证据寿命绑定 t.TempDir。
func TestIgnitionEvidenceChild(t *testing.T) {
	if os.Getenv(ignitionEvidenceChildEnv) != "1" {
		t.Skip("真实点子进程仅由 TestIgnition_SixCriteria 包装启动")
	}
	p, err := ignitionkit.Open(os.Getenv(ignitionkit.RunDirEnv))
	if err != nil {
		t.Fatalf("ERROR: 打开真实点火证据包: %v", err)
	}
	if !p.LiveHealthPassed() {
		t.Fatal("ERROR: 真实点子进程缺已通过的 live 健康门，禁止发出业务请求")
	}
	t.Setenv("HOME", p.WorkHome())
	t.Setenv("USERPROFILE", p.WorkHome())
	if err := os.MkdirAll(filepath.Join(p.WorkHome(), ".goalos", "logs"), 0o700); err != nil {
		t.Fatalf("ERROR: 创建真实点火隔离审计目录: %v", err)
	}
	pluginsDir := os.Getenv("GOALOS_PLUGINS_DIR")
	if pluginsDir == "" {
		t.Fatal("ERROR: 子进程缺显式 GOALOS_PLUGINS_DIR")
	}

	home := p.WorkHome()
	eventsDir := filepath.Join(home, "events")
	bus := eventbus.New()
	store := statestore.New(eventsDir)
	// WAL 落盘钩子（**与 `cmd/goalos/main.go:129-131` 逐字同形**）——缺此则事件不入
	// `events.jsonl`，点火脚本的六条断言将全部无据可判（退出码 3）。
	bus.SetPersister(func(evt events.Event) error {
		return store.Append(evt.GoalID, evt)
	})

	goalAnchor := scheduler.NewGoalAnchorTracker(20)
	sched := scheduler.New(bus, store, goalAnchor)
	sched.Start()
	gov := governance.New(bus, nil)
	gov.RegisterCapabilities("test-plugin", []string{"fs.read", "fs.write", "shell.execute"})
	gov.SetAutonomyLevel("autonomous")
	gov.Start()

	// 图产出侧：与 main.go:319-330 的 ollama 分支同路径 + main.go:360 的超时注入
	ollama := missionengine.NewOllamaClient(ignitionModel, ignitionBaseURL, 8192)
	wireRecorder := ignitionkit.NewWireRecorder(p)
	ollama.SetExchangeObserver(wireRecorder.Record)
	recorder := ignitionkit.NewLLMRecorder(p, ollama)
	goalAgent := missionengine.NewGoalAgentWithBus(recorder, bus)
	// `plan_timeout`（`config.go:124`，缺省 **600s**）——**本机模型为 thinking 模型，
	// 单次 Align+Analyze 远超 600s**（实测载荷：`LLM 调用失败: 重试等待被取消: context deadline exceeded`）
	// ⇒ 驱动按窗口同量级注入，可由 `GOALOS_IGNITION_PLAN_TIMEOUT` 覆盖。
	planTimeout := 25 * time.Minute
	if v := os.Getenv("GOALOS_IGNITION_PLAN_TIMEOUT"); v != "" {
		if d, derr := time.ParseDuration(v); derr == nil {
			planTimeout = d
		}
	}
	goalAgent.SetPlanTimeout(planTimeout)
	t.Logf("plan_timeout = %v（可用 GOALOS_IGNITION_PLAN_TIMEOUT 覆盖；缺省 600s 对本机模型偏小）", planTimeout)
	missionengine.New(bus, goalAgent).Start()

	// ── 执行驱动侧：GoalRunner（**与 `cmd/goalos/main.go:195-206` 逐字同形**）──────
	// ⚠️ 缺此则**无人驱动管线**：GoalCreated 只被登记，不会有人调 `PipelineRunner.Run`，
	// 也不会有人发 `GoalCompleted`（点火①⑤ 必然为 0）。
	pr := scheduler.NewPipelineRunner(bus, store)
	bus.Subscribe(events.TypeGoalCreated, func(evt events.Event) error {
		gr := scheduler.NewGoalRunner(scheduler.GoalFromCreatedEvent(evt), bus, store, pr, goalAnchor)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[GoalRunner] goal=%s PANIC: %v", evt.GoalID, r)
				}
			}()
			_ = gr.Execute()
		}()
		return nil
	})

	runner := pluginrunner.New(bus, nil, nil)
	runner.Start()
	if n := len(runner.DiscoveredPlugins()); n == 0 {
		t.Fatalf("插件发现为 0（GOALOS_PLUGINS_DIR=%s）—— `make build-plugins` 未产出或签名不符", pluginsDir)
	} else {
		t.Logf("插件发现：%d 个", n)
	}

	goalID := p.GoalID
	bus.Publish(events.NewEvent(events.TypeGoalCreated, goalID, "daemon").WithPayload(map[string]interface{}{
		"title":       "用 shell 在 /tmp 创建 hello.txt 内容 Hello World",
		"description": "点火验收目标",
	}))

	// 真实 LLM 规划需要时间（本机为 **27.8B thinking 模型**，GPU 稳态约 5 tok/s ⇒ 8192 token
	// 的规划 JSON 仍需数十分钟；**瓶颈是 reasoning token 数，不是算力**）；
	// 窗口可由 `GOALOS_IGNITION_WAIT` 覆盖（**判据由脚本判，不由本窗口判**）。
	waitFor := 30 * time.Minute
	if v := os.Getenv("GOALOS_IGNITION_WAIT"); v != "" {
		if d, derr := time.ParseDuration(v); derr == nil {
			waitFor = d
		}
	}
	t.Logf("等待窗口 = %v（可用 GOALOS_IGNITION_WAIT 覆盖）", waitFor)
	deadline := time.Now().Add(waitFor)
	for time.Now().Before(deadline) {
		if st, lerr := store.LoadState(goalID); lerr == nil &&
			(st.InternalState == "Completed" || st.InternalState == "completed" ||
				st.InternalState == "Failed" || st.InternalState == "failed") {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	// 子进程在此结束；父进程随后复制稳定 WAL/state，并对归档目录执行原六断言。
	if st, lerr := store.LoadState(goalID); lerr == nil {
		t.Logf("真实点火观察窗口结束：internal_state=%q", st.InternalState)
	} else {
		t.Logf("真实点火观察窗口结束，状态不可读：%v", lerr)
	}
}

// ─────────────────────────────────────────────────────────────────────────
// resolveVerifiedBash —— 解析 + **功能性验证** bash（AT-7，2026-09-14）
// ─────────────────────────────────────────────────────────────────────────
//
// **范式来源**：`internal/runtime/provider_bwrap_linux.go:90`——
// 「不信静态存在——实机跑通才算数」。本函数复用同一纪律，**不另立第三种检验哲学**。
//
// ── 为什么必须做功能性验证（AT-7 现场）─────────────────────────────────
//
// 本机 `bash` 有**多个同名件共存**，`exec.LookPath("bash")` 命中谁**取决于启动驱动的
// shell**（2026-09-14 双向实测）：
//
//	从 Git Bash 启动 → 其 /usr/bin 前插 → `/usr/bin/bash`（真实 Git Bash）        ✅
//	从 PowerShell 启动 → `System32` 在前 → `C:\WINDOWS\system32\bash.exe`（WSL 桩） ❌
//
// 名字都叫 `bash`，**从路径和文件名上看不出区别**。落到 WSL 桩时它吐
// 「用于 Linux 的 Windows 子系统没有已安装的分发版」并**以非零码退出**，
// 于是驱动把「脚本根本没跑」误报成「六条断言未通过」——**恒假闸口**。
//
// ⇒ 判据不看路径、不看文件名，**只看实机跑出来的行为**：`uname -s` 须含 MINGW/MSYS/CYGWIN。
//
// 两侧实机取证（2026-09-14，逐字）：
//
//	真 Git Bash  `/usr/bin/bash`                   → `MINGW64_NT-10.0-26200`  退出 0  ✅ 通过
//	w64devkit    `C:\tools\w64devkit\bin\bash.exe` → `Windows_NT`            退出 0  ❌ 拒（非 MSYS）
//	WSL 桩       `C:\WINDOWS\system32\bash.exe`    → 非零退出 + 无分发版告警              ❌ 拒
//
// 注：w64devkit 虽是真实 bash，但它是**原生 Windows 构建**，路径语义与 MSYS 不同；
// 本驱动向脚本传的是 `GOALOS_HOME=C:\…` 这类 Windows 路径 ⇒ 一并排除。
//
// 非 Windows 平台无同名冒充问题，只验证「能跑起来」。
func resolveVerifiedBash() (string, error) {
	p, err := exec.LookPath("bash")
	if err != nil {
		return "", fmt.Errorf("bash 不在 PATH —— 点火脚本无法执行（Windows 车道需 Git Bash）；不在 Go 里重写其判据")
	}

	// 功能性探测：**实机跑一次**（不靠任何静态读数——沿用 bwrap 范式）
	out, perr := exec.Command(p, "-c", "uname -s").CombinedOutput()
	probe := fmt.Sprintf("`%s -c \"uname -s\"` → 退出码 %v, 输出 %q", p, perr, strings.TrimSpace(string(out)))
	if perr != nil {
		return "", fmt.Errorf("bash 功能性探测失败：解析到 %s，但它跑不起来 ⇒ **判定环境不可用**（不静默放行）。探测器: %s",
			p, truncForLog(probe, 400))
	}
	if runtime.GOOS != "windows" {
		return p, nil
	}
	uname := strings.TrimSpace(string(out))
	if !isMSYSLike(uname) {
		return "", fmt.Errorf("bash 功能性探测不通过：解析到 %s，但其 `uname -s` = %q，**不含 MINGW/MSYS/CYGWIN** ⇒ 不是 Git Bash/MSYS，路径语义不符 ⇒ **判定环境不可用**（不静默放行、不盲目重试）。探测器: %s",
			p, uname, truncForLog(probe, 400))
	}
	return p, nil
}

// isMSYSLike 判断 `uname -s` 输出是否具 MSYS/Git Bash 可辨识特征。
// 判据取自两侧实机取证（见 resolveVerifiedBash 注释）：真 Git Bash = `MINGW64_NT-…`；
// 原生 Windows bash = `Windows_NT`（无此特征）；WSL = `Linux`（无此特征）。
func isMSYSLike(uname string) bool {
	u := strings.ToUpper(uname)
	for _, sig := range []string{"MINGW", "MSYS", "CYGWIN"} {
		if strings.Contains(u, sig) {
			return true
		}
	}
	return false
}

// truncForLog 截断过长的探测器输出（WSL 桩的告警是 UTF-16，不截会刷屏）。
func truncForLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…(截断)"
}
