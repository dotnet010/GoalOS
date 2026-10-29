// Package ignitionkit 提供真实点火与 faux 场景共用的证据包和原六断言载体。
// 只被测试驱动引用，不接入生产 Provider 配置面。
package ignitionkit

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goalos/goalos/internal/statestore"
	"github.com/goalos/goalos/pkg/events"
)

const (
	RunDirEnv     = "GOALOS_EVIDENCE_RUN_DIR"
	DriverVersion = "ignition-evidence-v1"
	manifestName  = "manifest.sha256"
)

type runMetadata struct {
	RunID     string    `json:"run_id"`
	Scenario  string    `json:"scenario"`
	GoalID    string    `json:"goal_id"`
	CreatedAt time.Time `json:"created_at"`
	Driver    string    `json:"driver_version"`
}

// Pack 是一次运行的独立目录。work 可写；evidence 在 Seal 后只读且有全量哈希清单。
type Pack struct {
	RunDir              string
	Scenario            string
	GoalID              string
	RunID               string
	sealed              bool
	semanticWALRequired bool

	healthMu           sync.RWMutex
	liveHealthRequired bool
	liveHealth         *LiveHealthReport
}

func (p *Pack) markLiveHealthRequired() {
	p.healthMu.Lock()
	defer p.healthMu.Unlock()
	p.liveHealthRequired = true
}

func (p *Pack) setLiveHealth(report LiveHealthReport) {
	p.healthMu.Lock()
	defer p.healthMu.Unlock()
	copy := report
	p.liveHealth = &copy
}

func (p *Pack) LiveHealthEnabled() bool {
	p.healthMu.RLock()
	defer p.healthMu.RUnlock()
	return p.liveHealth != nil && p.liveHealth.Passed()
}

func (p *Pack) LiveHealthPassed() bool {
	return p.LiveHealthEnabled()
}

func (p *Pack) loadLiveHealth() error {
	data, err := os.ReadFile(p.EvidencePath(LiveHealthGateFile))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取 live 健康门报告: %w", err)
	}
	var report LiveHealthReport
	if err := json.Unmarshal(data, &report); err != nil {
		return fmt.Errorf("解析 live 健康门报告: %w", err)
	}
	p.markLiveHealthRequired()
	p.setLiveHealth(report)
	return nil
}

// DefaultRoot 返回独立于 t.TempDir 生命周期的显式绝对证据根目录。
func DefaultRoot() (string, error) {
	root := os.Getenv("GOALOS_EVIDENCE_ROOT")
	if root == "" {
		root = filepath.Join(os.TempDir(), "goalos-evidence")
	}
	return filepath.Abs(root)
}

func Create(root, scenario, goalID string) (*Pack, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("evidence root 必须是显式绝对路径: %q", root)
	}
	if scenario == "" || goalID == "" {
		return nil, fmt.Errorf("evidence scenario/goal_id 不能为空")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("创建证据根目录: %w", err)
	}
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, fmt.Errorf("生成 run id: %w", err)
	}
	runID := time.Now().UTC().Format("20060102T150405.000000000Z") + "-" + hex.EncodeToString(nonce[:])
	runDir := filepath.Join(root, runID)
	if err := os.Mkdir(runDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建唯一 run 目录: %w", err)
	}
	p := &Pack{RunDir: runDir, Scenario: scenario, GoalID: goalID, RunID: runID}
	for _, dir := range []string{p.WorkPath("home"), p.EvidenceDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("创建 run 子目录: %w", err)
		}
	}
	meta := runMetadata{RunID: runID, Scenario: scenario, GoalID: goalID, CreatedAt: time.Now().UTC(), Driver: DriverVersion}
	if err := p.writeJSONAt(runDir, "run.json", meta, 0o600); err != nil {
		return nil, err
	}
	return p, nil
}

// Open 供子测试进程打开父进程已经创建的 run；不会重建或覆盖既有证据。
func Open(runDir string) (*Pack, error) {
	if !filepath.IsAbs(runDir) {
		return nil, fmt.Errorf("run 目录必须是绝对路径: %q", runDir)
	}
	data, err := os.ReadFile(filepath.Join(runDir, "run.json"))
	if err != nil {
		return nil, fmt.Errorf("读取 run.json: %w", err)
	}
	var meta runMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("解析 run.json: %w", err)
	}
	if meta.RunID == "" || meta.GoalID == "" || meta.Driver != DriverVersion {
		return nil, fmt.Errorf("run.json 元数据不完整或驱动版本不符: %+v", meta)
	}
	pack := &Pack{RunDir: runDir, Scenario: meta.Scenario, GoalID: meta.GoalID, RunID: meta.RunID}
	if err := pack.loadLiveHealth(); err != nil {
		return nil, err
	}
	return pack, nil
}

func (p *Pack) EvidenceDir() string { return filepath.Join(p.RunDir, "evidence") }
func (p *Pack) WorkHome() string    { return p.WorkPath("home") }
func (p *Pack) WorkPath(rel string) string {
	return filepath.Join(p.RunDir, "work", filepath.Clean(rel))
}
func (p *Pack) EvidencePath(rel string) string {
	return filepath.Join(p.EvidenceDir(), filepath.Clean(rel))
}

func safeRelative(rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) {
		return "", fmt.Errorf("证据路径必须是非空相对路径: %q", rel)
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("证据路径越界: %q", rel)
	}
	return clean, nil
}

func createNew(path string, mode fs.FileMode) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("创建证据父目录: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return nil, fmt.Errorf("创建证据文件 %s（禁止覆盖）: %w", path, err)
	}
	return f, nil
}

func writeNew(path string, data []byte, mode fs.FileMode) error {
	f, err := createNew(path, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("写入证据 %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("fsync 证据 %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("关闭证据 %s: %w", path, err)
	}
	return nil
}

func (p *Pack) Write(rel string, data []byte) error {
	if p.sealed {
		return fmt.Errorf("证据包已封存，禁止写入: %s", rel)
	}
	clean, err := safeRelative(rel)
	if err != nil {
		return err
	}
	return writeNew(p.EvidencePath(clean), data, 0o644)
}

// WriteSensitive 对完整原始 LLM JSON 统一脱敏，以 0600 创建且禁止覆盖。
func (p *Pack) WriteSensitive(rel string, data []byte) error {
	if p.sealed {
		return fmt.Errorf("证据包已封存，禁止写入敏感记录: %s", rel)
	}
	clean, err := safeRelative(rel)
	if err != nil {
		return err
	}
	sanitized := events.SanitizeReasoning(string(data))
	return writeNew(p.EvidencePath(clean), []byte(sanitized), 0o600)
}

func (p *Pack) WriteJSON(rel string, value interface{}) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("编码证据 JSON %s: %w", rel, err)
	}
	return p.Write(rel, append(data, '\n'))
}

func (p *Pack) writeJSONAt(root, rel string, value interface{}, mode fs.FileMode) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return writeNew(filepath.Join(root, rel), append(data, '\n'), mode)
}

// ChildResult 是包装层观察到的测试子进程事实。
type ChildResult struct {
	ExitCode  int       `json:"exit_code"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}

// RunChild 用同一测试二进制运行指定子测试，分别捕获 stdout/stderr 和真实数字退出码。
// 子测试断言失败是运行结果，不是包装错误；包装/证据写入失败才返回 error。
func (p *Pack) RunChild(ctx context.Context, testName string, extraEnv ...string) (ChildResult, error) {
	var result ChildResult
	result.ExitCode = -1
	if err := p.recordEnvironment(testName); err != nil {
		return result, err
	}
	stdout, err := createNew(p.EvidencePath("stdout.log"), 0o644)
	if err != nil {
		return result, err
	}
	stderr, err := createNew(p.EvidencePath("stderr.log"), 0o644)
	if err != nil {
		stdout.Close()
		return result, err
	}
	exe, err := os.Executable()
	if err != nil {
		stdout.Close()
		stderr.Close()
		return result, fmt.Errorf("定位测试驱动二进制: %w", err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^"+testName+"$", "-test.count=1", "-test.v")
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = append(os.Environ(), RunDirEnv+"="+p.RunDir)
	cmd.Env = append(cmd.Env, extraEnv...)
	if err := cmd.Start(); err != nil {
		stdout.Close()
		stderr.Close()
		return result, fmt.Errorf("启动子测试进程: %w", err)
	}
	result.PID = cmd.Process.Pid
	result.StartedAt = time.Now().UTC()
	waitErr := cmd.Wait()
	closeOut := stdout.Close()
	closeErr := stderr.Close()
	if waitErr == nil {
		result.ExitCode = 0
	} else {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
		}
	}
	if err := p.WriteJSON("wrapper.json", result); err != nil {
		return result, err
	}
	if err := p.Write("exit-code.txt", []byte(strconv.Itoa(result.ExitCode)+"\n")); err != nil {
		return result, err
	}
	if closeOut != nil || closeErr != nil {
		return result, fmt.Errorf("关闭 stdout/stderr 证据失败: stdout=%v stderr=%v", closeOut, closeErr)
	}
	collectErr := p.Collect()
	if waitErr != nil && result.ExitCode == -1 {
		if collectErr != nil {
			return result, fmt.Errorf("子测试进程未提供数字退出码: %w；证据采集也失败: %v", waitErr, collectErr)
		}
		return result, fmt.Errorf("子测试进程未提供数字退出码: %w", waitErr)
	}
	if err := ctx.Err(); err != nil {
		if collectErr != nil {
			return result, fmt.Errorf("子测试运行无效: %w；证据采集也失败: %v", err, collectErr)
		}
		return result, fmt.Errorf("子测试运行无效: %w", err)
	}
	if collectErr != nil {
		return result, collectErr
	}
	return result, nil
}

type fileVersion struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

func hashFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func (p *Pack) recordEnvironment(testName string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	files := []fileVersion{}
	for _, path := range []string{exe} {
		sum, err := hashFile(path)
		if err != nil {
			return fmt.Errorf("驱动二进制哈希失败: %w", err)
		}
		files = append(files, fileVersion{Path: path, SHA256: sum})
	}
	pluginsDir := os.Getenv("GOALOS_PLUGINS_DIR")
	if pluginsDir != "" {
		err := filepath.WalkDir(pluginsDir, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			sum, err := hashFile(path)
			if err != nil {
				return err
			}
			files = append(files, fileVersion{Path: path, SHA256: sum})
			return nil
		})
		if err != nil {
			return fmt.Errorf("插件二进制版本清单失败: %w", err)
		}
	}
	goBinary := os.Getenv("GOALOS_GO_BINARY")
	if goBinary == "" {
		goBinary, err = exec.LookPath("go")
		if err != nil {
			return fmt.Errorf("go 探针失败：GOALOS_GO_BINARY 未设置且不在 PATH: %w", err)
		}
	}
	goOut, err := exec.Command(goBinary, "version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("go version 探针失败: %w; output=%q", err, goOut)
	}
	bashBinary, err := exec.LookPath("bash")
	if err != nil {
		return fmt.Errorf("bash 身份探针失败: %w", err)
	}
	bashOut, err := exec.Command(bashBinary, "-c", "uname -s").CombinedOutput()
	if err != nil {
		return fmt.Errorf("bash uname 探针失败: %w; output=%q", err, bashOut)
	}
	payload := map[string]interface{}{
		"driver_version": DriverVersion, "test_name": testName, "test_binary": exe,
		"runtime_version": runtime.Version(), "goos": runtime.GOOS, "goarch": runtime.GOARCH,
		"go_binary": goBinary, "go_version_output": strings.TrimSpace(string(goOut)),
		"bash_binary": bashBinary, "bash_identity_output": strings.TrimSpace(string(bashOut)),
		"files": files, "recorded_at": time.Now().UTC(),
	}
	return p.WriteJSON("environment.json", payload)
}

func copyNew(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("打开待归档文件 %s: %w", src, err)
	}
	defer in.Close()
	out, err := createNew(dst, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return fmt.Errorf("复制证据 %s: %w", src, err)
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return fmt.Errorf("fsync 复制证据 %s: %w", dst, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("关闭复制证据 %s: %w", dst, err)
	}
	return nil
}

// Collect 在子进程完全退出后复制稳定现场，并从 WAL 提取每个 action 的原始事实。
func (p *Pack) Collect() error {
	sourceDir := filepath.Join(p.WorkHome(), "events", p.GoalID)
	homeGoalDir := p.EvidencePath(filepath.Join("home", "events", p.GoalID))
	walSrc := filepath.Join(sourceDir, "events.jsonl")
	walCopy := p.EvidencePath(filepath.Join("wal", "events.jsonl"))
	if err := copyNew(walSrc, filepath.Join(homeGoalDir, "events.jsonl"), 0o600); err != nil {
		return err
	}
	if err := copyNew(walSrc, walCopy, 0o600); err != nil {
		return err
	}
	sum, err := hashFile(walCopy)
	if err != nil {
		return err
	}
	if err := p.Write(filepath.Join("wal", "events.jsonl.sha256"), []byte(sum+"  events.jsonl\n")); err != nil {
		return err
	}
	stateSrc := filepath.Join(sourceDir, "state.json")
	if err := copyNew(stateSrc, filepath.Join(homeGoalDir, "state.json"), 0o600); err != nil {
		return err
	}
	if err := copyNew(stateSrc, p.EvidencePath("state.json"), 0o600); err != nil {
		return err
	}
	verifyStore := statestore.New(p.EvidencePath(filepath.Join("home", "events")))
	if err := verifyStore.VerifyWAL(p.GoalID); err != nil {
		return fmt.Errorf("归档 WAL 校验失败: %w", err)
	}
	evts, err := p.Events()
	if err != nil {
		return err
	}
	for _, evt := range evts {
		actionID := ""
		if evt.ActionID != nil {
			actionID = *evt.ActionID
		}
		if actionID == "" {
			actionID, _ = evt.Payload["action_id"].(string)
		}
		if actionID == "" {
			continue
		}
		safeID := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(actionID)
		prefix := filepath.Join("actions", safeID, strconv.Itoa(evt.Seq))
		switch evt.Type {
		case events.TypeActionCompleted, events.TypeActionFailed:
			if err := p.WriteJSON(prefix+"-"+evt.Type+".json", evt); err != nil {
				return err
			}
		case events.TypeActionExecutionEvidence, events.TypePluginProcessStarted:
			if err := p.WriteJSON(prefix+"-"+evt.Type+".json", evt); err != nil {
				return err
			}
			if evt.Type == events.TypeActionExecutionEvidence {
				stdout, _ := evt.Payload["stdout"].(string)
				stderr, _ := evt.Payload["stderr"].(string)
				if err := p.Write(prefix+"-stdout.txt", []byte(stdout)); err != nil {
					return err
				}
				if err := p.Write(prefix+"-stderr.txt", []byte(stderr)); err != nil {
					return err
				}
				code, ok := evt.Payload["exit_code"].(float64)
				if !ok {
					return fmt.Errorf("action %s 缺数字退出码", actionID)
				}
				if err := p.Write(prefix+"-exit-code.txt", []byte(strconv.Itoa(int(code))+"\n")); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Events 只从归档 WAL 读取事件，使用 statestore 的权威 envelope 解析器。
func (p *Pack) Events() ([]events.Event, error) {
	f, err := os.Open(p.EvidencePath(filepath.Join("wal", "events.jsonl")))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []events.Event
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		if len(strings.TrimSpace(scanner.Text())) == 0 {
			continue
		}
		rec, err := statestore.ParseWALLine(scanner.Bytes(), lineNo)
		if err != nil {
			return nil, err
		}
		var evt events.Event
		if err := json.Unmarshal(rec.JSON, &evt); err != nil {
			return nil, fmt.Errorf("WAL 第 %d 行事件解码失败: %w", lineNo, err)
		}
		out = append(out, evt)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Seal 生成全量 SHA-256 清单后停止一切写入，并尽可能移除文件/目录写权限。
func (p *Pack) Seal() error {
	if p.sealed {
		return fmt.Errorf("证据包已封存: %s", p.RunDir)
	}
	manifest := p.EvidencePath(manifestName)
	if _, err := os.Stat(manifest); err == nil {
		return fmt.Errorf("证据清单已存在，禁止重复封存: %s", manifest)
	}
	p.healthMu.RLock()
	healthRequired := p.liveHealthRequired
	healthRecorded := p.liveHealth != nil
	p.healthMu.RUnlock()
	if healthRequired && !healthRecorded {
		return fmt.Errorf("live 健康门报告缺失，证据包无效且不得封存")
	}
	if p.semanticWALRequired {
		info, err := os.Stat(p.EvidencePath(semanticWALReport))
		if err != nil || info.IsDir() {
			return fmt.Errorf("semanticwal 报告缺失，证据包无效且不得封存: %v", err)
		}
	}
	var files []string
	err := filepath.WalkDir(p.EvidenceDir(), func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() && path != manifest {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("扫描封存证据: %w", err)
	}
	sort.Strings(files)
	var lines strings.Builder
	for _, path := range files {
		sum, err := hashFile(path)
		if err != nil {
			return fmt.Errorf("封存哈希失败 %s: %w", path, err)
		}
		rel, err := filepath.Rel(p.EvidenceDir(), path)
		if err != nil {
			return err
		}
		lines.WriteString(sum + "  " + filepath.ToSlash(rel) + "\n")
	}
	if err := writeNew(manifest, []byte(lines.String()), 0o444); err != nil {
		return err
	}
	// 先文件后目录；Windows 的目录写位语义有限，manifest 仍提供篡改检测锚点。
	for _, path := range files {
		if err := os.Chmod(path, 0o444); err != nil {
			return fmt.Errorf("证据只读化失败 %s: %w", path, err)
		}
	}
	var dirs []string
	_ = filepath.WalkDir(p.EvidenceDir(), func(path string, entry fs.DirEntry, _ error) error {
		if entry != nil && entry.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	})
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	for _, dir := range dirs {
		if err := os.Chmod(dir, 0o555); err != nil {
			return fmt.Errorf("证据目录只读化失败 %s: %w", dir, err)
		}
	}
	p.sealed = true
	return nil
}
