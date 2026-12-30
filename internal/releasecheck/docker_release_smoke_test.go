package releasecheck_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/llm"
)

const dockerSmokeGateEnv = "GOALOS_DOCKER_SMOKE"

// dockerDaemonRunArgs 固定容器安全边界；默认 seccomp 只允许精确 bwrap 所需增量，绝不添加宿主 capability。
func dockerDaemonRunArgs(container, profilePath, volume, configPath, goalsDir, image string, port int) []string {
	return []string{
		"run", "--detach", "--name", container,
		"--network", "host",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges:true",
		"--security-opt", "seccomp=" + profilePath,
		"--env", "GOALOS_PORT=" + strconv.Itoa(port),
		"--mount", "type=volume,src=" + volume + ",dst=/root/.goalos",
		"--mount", "type=bind,src=" + configPath + ",dst=/root/.goalos/config/daemon.yaml,readonly",
		"--mount", "type=bind,src=" + goalsDir + ",dst=/root/Goals",
		image,
	}
}

func dockerSmokeOutput(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func dockerSmokeLogs(name string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	console, consoleErr := dockerSmokeOutput(ctx, "logs", name)
	daemonLog, daemonErr := dockerSmokeOutput(ctx, "exec", name, "cat", "/root/.goalos/logs/daemon.log")
	return fmt.Sprintf("=== docker logs (err=%v) ===\n%s\n=== daemon.log (err=%v) ===\n%s", consoleErr, console, daemonErr, daemonLog)
}

// TestDockerReleaseSmoke_DaemonGoalShellExecution — layer: release, lane: platform release。
// 默认关闭；显式车道必须真实构建镜像、启动全新卷、发现 2 插件并由本机 fake 模型驱动 shell 写文件。
func TestDockerReleaseSmoke_DaemonGoalShellExecution(t *testing.T) {
	requireReleaseSmoke(t)
	if os.Getenv(dockerSmokeGateEnv) != "1" {
		t.Skipf("Docker release smoke disabled (set %s=1 to enable)", dockerSmokeGateEnv)
	}
	if runtime.GOOS != "linux" {
		t.Skip("Docker host-network release smoke is Linux-only")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatalf("Docker release smoke 显式启用但 docker 不可用: %v", err)
	}

	root := smokeRepoRoot(t)
	id := fmt.Sprintf("goalos-release-smoke-%d", os.Getpid())
	image, container, volume := id+":test", id, id+"-volume"
	cleanup := func() {
		for _, item := range []struct {
			name string
			args []string
		}{
			{name: "stale-volume helper container", args: []string{"rm", "-f", container + "-stale"}},
			{name: "daemon container", args: []string{"rm", "-f", container}},
			{name: "plugin volume", args: []string{"volume", "rm", volume}},
			{name: "test image", args: []string{"image", "rm", image}},
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			out, err := dockerSmokeOutput(ctx, item.args...)
			cancel()
			if err != nil {
				t.Errorf("Docker cleanup %s failed: %v\n%s", item.name, err, out)
			}
		}
	}
	t.Cleanup(cleanup)

	buildCtx, buildCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer buildCancel()
	if out, err := dockerSmokeOutput(buildCtx, "buildx", "build", "--load", "--tag", image, root); err != nil {
		writeEvidenceFile(t, "docker_build_failure.log", []byte(out))
		t.Fatalf("docker buildx build --load: %v\n%s", err, tailString(out, 6000))
	}

	const proofFileName = "release_smoke_proof.txt"
	const marker = "release_smoke_shell_output_ok"
	fakeSrv, fakeState := startFakeOpenAIServer(t, "echo "+marker+" > "+proofFileName)
	port := freeTCPPort(t)
	configHome := smokeTempDir(t, "dockerconfig")
	writeSmokeDaemonConfig(t, configHome, port, fakeSrv.URL+"/v1")
	configPath := filepath.Join(configHome, ".goalos", "config", "daemon.yaml")
	goalsDir := smokeTempDir(t, "dockergoals")

	runCtx, runCancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer runCancel()
	profilePath := filepath.Join(root, "scripts", "docker_bwrap_seccomp.json")
	out, err := dockerSmokeOutput(runCtx, dockerDaemonRunArgs(container, profilePath, volume, configPath, goalsDir, image, port)...)
	if err != nil {
		t.Fatalf("docker run: %v\n%s", err, out)
	}

	client := httpClientSmoke()
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(45 * time.Second)
	healthy := false
	for time.Now().Before(deadline) {
		resp, err := client.Get(baseURL + "/api/health")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && strings.Contains(string(body), `"status":"ok"`) {
				healthy = true
				break
			}
		}
		inspectCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		state, _ := dockerSmokeOutput(inspectCtx, "inspect", "--format", "{{.State.Running}}", container)
		cancel()
		if strings.TrimSpace(state) == "false" {
			logs := dockerSmokeLogs(container)
			writeEvidenceFile(t, "docker_startup_failure.log", []byte(logs))
			t.Fatalf("container exited before health: %s", logs)
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !healthy {
		logs := dockerSmokeLogs(container)
		writeEvidenceFile(t, "docker_startup_failure.log", []byte(logs))
		t.Fatalf("container daemon did not become healthy: %s", logs)
	}

	discovered := false
	discoverDeadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(discoverDeadline) {
		if strings.Contains(dockerSmokeLogs(container), "[PluginRunner] started, discovered 2 plugins") {
			discovered = true
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !discovered {
		logs := dockerSmokeLogs(container)
		writeEvidenceFile(t, "docker_discovery_failure.log", []byte(logs))
		t.Fatalf("container must discover exactly 2 plugins: %s", logs)
	}
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer checkCancel()
	const installedCheck = `set -eu
count=$(find /root/.goalos/plugins -type f -name plugin.json | wc -l)
[ "$count" -eq 2 ]
test -x /root/.goalos/plugins/capability/shell-executor/plugin-shell
test -x /root/.goalos/plugins/capability/websearch/plugin-websearch
test ! -x /usr/local/go/bin/go
if find /app /root/.goalos -type f -name '*.go' -print -quit | grep -q .; then exit 1; fi`
	if out, err := dockerSmokeOutput(checkCtx, "exec", container, "sh", "-c", installedCheck); err != nil {
		t.Fatalf("container installed plugin/runtime-tree check: %v\n%s", err, out)
	}

	resp, err := client.Post(baseURL+"/api/goals", "application/json", bytes.NewBufferString(`{"goal":"Write the Docker release smoke shell proof file using shell.execute"}`))
	if err != nil {
		t.Fatalf("POST Docker /api/goals: %v", err)
	}
	rawCreate, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("Docker create goal status=%d body=%s", resp.StatusCode, rawCreate)
	}
	var created struct {
		GoalID string `json:"goal_id"`
	}
	if err := json.Unmarshal(rawCreate, &created); err != nil || created.GoalID == "" {
		t.Fatalf("invalid Docker goal response=%s err=%v", rawCreate, err)
	}
	expectedProof := filepath.Join(goalsDir, created.GoalID, proofFileName)
	goalDeadline := time.Now().Add(60 * time.Second)
	var lastGoal, lastEvents, proof string
	for time.Now().Before(goalDeadline) {
		proof = ""
		if body, err := os.ReadFile(expectedProof); err == nil {
			proof = string(body)
		}
		lastGoal, _ = getURLString(client, baseURL+"/api/goals/"+created.GoalID)
		lastEvents, _ = getURLString(client, baseURL+"/api/goals/"+created.GoalID+"/events")
		var status struct {
			Result struct {
				Status string `json:"status"`
			} `json:"result"`
		}
		_ = json.Unmarshal([]byte(lastGoal), &status)
		if strings.Contains(lastEvents, "GoalFailed") || strings.Contains(lastEvents, "ActionFailed") {
			time.Sleep(500 * time.Millisecond)
			break
		}
		if strings.Contains(proof, marker) && status.Result.Status == "success" {
			calls := fakeState.toolCalls()
			hasAlign, hasPlan := false, false
			for _, call := range calls {
				if call == llm.AlignAnalyzeToolName {
					hasAlign = true
				}
				if call == llm.PlanGoalToolName {
					hasPlan = true
				}
			}
			if !hasAlign || !hasPlan {
				t.Fatalf("Docker goal did not use local fake align/plan tools: %v", calls)
			}
			writeEvidenceFile(t, "docker_goal_pass.json", []byte(fmt.Sprintf(`{"goal_id":%q,"proof":%q,"content":%q,"tool_calls":%q}`, created.GoalID, expectedProof, proof, strings.Join(calls, ","))))
			t.Logf("Docker discovered 2 plugins and produced shell proof %s content=%q", expectedProof, proof)

			resp, err = client.Post(baseURL+"/api/system/restart", "application/json", nil)
			if err != nil {
				t.Fatalf("Docker restart request: %v", err)
			}
			restartBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotImplemented || !strings.Contains(string(restartBody), "RESTART_NOT_SUPPORTED") {
				t.Fatalf("Docker restart must be honest 501: status=%d body=%s", resp.StatusCode, restartBody)
			}
			resp, err = client.Post(baseURL+"/api/system/stop", "application/json", nil)
			if err != nil {
				t.Fatalf("Docker stop request: %v", err)
			}
			stopBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusAccepted {
				t.Fatalf("Docker stop status=%d body=%s", resp.StatusCode, stopBody)
			}
			waitCtx, waitCancel := context.WithTimeout(context.Background(), 20*time.Second)
			waitOut, waitErr := dockerSmokeOutput(waitCtx, "wait", container)
			waitCancel()
			if waitErr != nil || strings.TrimSpace(waitOut) != "0" {
				t.Fatalf("Docker graceful stop wait=%q err=%v logs=%s", waitOut, waitErr, dockerSmokeLogs(container))
			}

			// 真实复用同一命名卷模拟升级：注入退役插件和非插件状态，重启后必须精确对账为 2 插件。
			staleCtx, staleCancel := context.WithTimeout(context.Background(), 30*time.Second)
			staleOut, staleErr := dockerSmokeOutput(staleCtx, "run", "--name", container+"-stale",
				"--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
				"--mount", "type=volume,src="+volume+",dst=/root/.goalos",
				"--entrypoint", "sh", image, "-c", `set -eu
mkdir -p /root/.goalos/plugins/capability/retired /root/.goalos/config
printf '{"binary":"retired"}' > /root/.goalos/plugins/capability/retired/plugin.json
printf stale > /root/.goalos/plugins/capability/retired/retired
printf preserve > /root/.goalos/config/reuse-volume-keeper`)
			staleCancel()
			if staleErr != nil {
				t.Fatalf("Docker reused-volume fixture failed: %v\n%s", staleErr, staleOut)
			}
			startCtx, startCancel := context.WithTimeout(context.Background(), 30*time.Second)
			startOut, startErr := dockerSmokeOutput(startCtx, "start", container)
			startCancel()
			if startErr != nil {
				t.Fatalf("Docker restart on reused volume failed: %v\n%s", startErr, startOut)
			}
			healthy = false
			reuseDeadline := time.Now().Add(45 * time.Second)
			for time.Now().Before(reuseDeadline) {
				resp, getErr := client.Get(baseURL + "/api/health")
				if getErr == nil {
					body, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if resp.StatusCode == http.StatusOK && strings.Contains(string(body), `"status":"ok"`) {
						healthy = true
						break
					}
				}
				time.Sleep(250 * time.Millisecond)
			}
			if !healthy {
				t.Fatalf("Docker daemon unhealthy after reused-volume restart: %s", dockerSmokeLogs(container))
			}
			reuseCtx, reuseCancel := context.WithTimeout(context.Background(), 20*time.Second)
			reuseOut, reuseErr := dockerSmokeOutput(reuseCtx, "exec", container, "sh", "-c", `set -eu
count=$(find /root/.goalos/plugins -type f -name plugin.json | wc -l)
[ "$count" -eq 2 ]
test ! -e /root/.goalos/plugins/capability/retired
test -f /root/.goalos/config/reuse-volume-keeper
test -x /root/.goalos/plugins/capability/shell-executor/plugin-shell
test -x /root/.goalos/plugins/capability/websearch/plugin-websearch`)
			reuseCancel()
			if reuseErr != nil {
				t.Fatalf("Docker reused volume was not reconciled: %v\n%s", reuseErr, reuseOut)
			}
			writeEvidenceFile(t, "docker_volume_reuse_pass.json", []byte(`{"installed_manifest_count":2,"retired_plugin_removed":true,"non_plugin_state_preserved":true}`))

			resp, err = client.Post(baseURL+"/api/system/stop", "application/json", nil)
			if err != nil {
				t.Fatalf("Docker reused-volume stop request: %v", err)
			}
			stopBody, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusAccepted {
				t.Fatalf("Docker reused-volume stop status=%d body=%s", resp.StatusCode, stopBody)
			}
			waitCtx, waitCancel = context.WithTimeout(context.Background(), 20*time.Second)
			waitOut, waitErr = dockerSmokeOutput(waitCtx, "wait", container)
			waitCancel()
			if waitErr != nil || strings.TrimSpace(waitOut) != "0" {
				t.Fatalf("Docker reused-volume graceful stop wait=%q err=%v logs=%s", waitOut, waitErr, dockerSmokeLogs(container))
			}
			return
		}
		time.Sleep(400 * time.Millisecond)
	}
	logs := dockerSmokeLogs(container)
	writeEvidenceFile(t, "docker_goal_failure.log", []byte(fmt.Sprintf("goal=%s\nlast=%s\nevents=%s\ntools=%v\n%s", created.GoalID, lastGoal, lastEvents, fakeState.toolCalls(), logs)))
	t.Fatalf("Docker fake-goal shell execution failed proof=%s goal=%s events=%s tools=%v\nlogs=%s", expectedProof, lastGoal, tailString(lastEvents, 1200), fakeState.toolCalls(), tailString(logs, 6000))
}
