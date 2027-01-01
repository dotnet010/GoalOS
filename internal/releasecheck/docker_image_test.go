package releasecheck_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestDockerfile_InstallsSignedPluginsAndEntrypoint — layer: contract, lane: routine。
// Docker 是与归档不同的安装路径，必须显式构建、签名并安装两个插件，不能只复制 daemon/CLI。
func TestDockerfile_InstallsSignedPluginsAndEntrypoint(t *testing.T) {
	root := smokeRepoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(raw)
	for _, forbidden := range []string{"go mod download 2>/dev/null || true"} {
		if strings.Contains(dockerfile, forbidden) {
			t.Errorf("Dockerfile 不得吞掉依赖下载失败: %q", forbidden)
		}
	}
	for _, required := range []string{
		"./cmd/plugin-shell",
		"./cmd/plugin-websearch",
		"go run scripts/update_plugin_signatures.go",
		"for manifest in plugins/*/*/plugin.json",
		"bubblewrap",
		"/build/bin/plugins",
		"/app/plugins",
		"goalos-docker-entrypoint",
		"http://localhost:${GOALOS_PORT}/api/health",
	} {
		if !strings.Contains(dockerfile, required) {
			t.Errorf("Dockerfile 缺少插件运行契约 %q", required)
		}
	}
	dockerignore, err := os.ReadFile(filepath.Join(root, ".dockerignore"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dockerignore), "bin/") {
		t.Error("Docker build context must exclude host bin artifacts")
	}
	entrypoint, err := os.ReadFile(filepath.Join(root, "scripts", "docker_entrypoint.sh"))
	if err != nil {
		t.Fatalf("读取 Docker entrypoint: %v", err)
	}
	for _, required := range []string{"/app/plugins/.", "/root/.goalos/plugins/", "rm -rf /root/.goalos/plugins", "exec goalos-daemon"} {
		if !strings.Contains(string(entrypoint), required) {
			t.Errorf("Docker entrypoint 缺少安装/启动契约 %q", required)
		}
	}
}

const dockerReleaseSmokeStepName = "Docker installed-plugin and fake-goal shell smoke（禁止 SKIP，推送镜像前硬闸）"

type dockerWorkflowStep struct {
	Name            string            `yaml:"name"`
	Run             string            `yaml:"run"`
	Uses            string            `yaml:"uses"`
	If              any               `yaml:"if"`
	With            map[string]any    `yaml:"with"`
	Env             map[string]string `yaml:"env"`
	ContinueOnError any               `yaml:"continue-on-error"`
}

type dockerWorkflowDocument struct {
	Jobs map[string]struct {
		Steps []dockerWorkflowStep `yaml:"steps"`
	} `yaml:"jobs"`
}

func loadDockerWorkflow(t *testing.T) dockerWorkflowDocument {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(smokeRepoRoot(t), ".github", "workflows", "docker-publish.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc dockerWorkflowDocument
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("docker-publish.yml YAML 解析失败: %v", err)
	}
	return doc
}

func dockerWorkflowStepPushesImage(step dockerWorkflowStep) bool {
	if strings.Contains(step.Uses, "docker/build-push-action") {
		push, ok := step.With["push"]
		return ok && (push == true || strings.EqualFold(fmt.Sprint(push), "true"))
	}
	run := strings.Join(strings.Fields(step.Run), " ")
	return strings.Contains(run, "docker push ") || strings.Contains(run, "docker image push ") ||
		(strings.Contains(run, "docker buildx build ") && strings.Contains(run, " --push"))
}

func dockerWorkflowWithReleaseSteps(doc dockerWorkflowDocument, steps []dockerWorkflowStep) dockerWorkflowDocument {
	release := doc.Jobs["release"]
	release.Steps = steps
	doc.Jobs["release"] = release
	return doc
}

func validateDockerReleaseWorkflow(doc dockerWorkflowDocument) error {
	release, ok := doc.Jobs["release"]
	if !ok {
		return fmt.Errorf("docker-publish.yml 缺少 release job")
	}
	smokeIndex, pushIndex := -1, -1
	pushSteps := 0
	for i, step := range release.Steps {
		if step.Name == dockerReleaseSmokeStepName {
			if smokeIndex >= 0 {
				return fmt.Errorf("Docker release smoke 步骤重复")
			}
			smokeIndex = i
			if step.If != nil {
				return fmt.Errorf("Docker release smoke 必须无条件执行，if=%v", step.If)
			}
			if step.Env[releaseSmokeGateEnv] != "1" || step.Env[dockerSmokeGateEnv] != "1" {
				return fmt.Errorf("Docker release smoke 必须显式开启两个门禁，env=%v", step.Env)
			}
			if step.ContinueOnError != nil {
				return fmt.Errorf("Docker release smoke 禁止 continue-on-error: %v", step.ContinueOnError)
			}
			for _, required := range []string{
				"-run '^TestDockerReleaseSmoke_DaemonGoalShellExecution$'",
				"^--- PASS: TestDockerReleaseSmoke_DaemonGoalShellExecution",
				"--- (SKIP|FAIL):",
				"^(FAIL|panic:)",
			} {
				if !strings.Contains(step.Run, required) {
					return fmt.Errorf("Docker release smoke 缺少硬闸 %q", required)
				}
			}
		}
		if dockerWorkflowStepPushesImage(step) {
			pushSteps++
			if pushIndex < 0 {
				pushIndex = i
			}
			if !strings.Contains(step.Uses, "docker/build-push-action") && step.Name != "Build and push Docker image" {
				return fmt.Errorf("未登记的镜像推送步骤 %q", step.Name)
			}
		}
	}
	if smokeIndex < 0 {
		return fmt.Errorf("缺少 Docker release smoke")
	}
	if pushSteps != 1 || pushIndex < 0 {
		return fmt.Errorf("release job 镜像推送步骤数=%d，必须恰好为 1", pushSteps)
	}
	if smokeIndex >= pushIndex {
		return fmt.Errorf("Docker smoke 必须位于唯一镜像推送之前：smoke=%d push=%d", smokeIndex, pushIndex)
	}
	return nil
}

// TestDockerWorkflow_RunsReleaseSmokeBeforePush — layer: contract, lane: routine。
// 容器安装路径的永久回归闸不得只存在于测试源码；发布 workflow 必须显式执行且拒绝 SKIP。
func TestDockerWorkflow_RunsReleaseSmokeBeforePush(t *testing.T) {
	if err := validateDockerReleaseWorkflow(loadDockerWorkflow(t)); err != nil {
		t.Fatal(err)
	}
}

// TestDockerWorkflow_RejectsConditionalSmokeAndEarlierPush — layer: contract, lane: routine。
func TestDockerWorkflow_RejectsConditionalSmokeAndEarlierPush(t *testing.T) {
	doc := loadDockerWorkflow(t)
	steps := doc.Jobs["release"].Steps
	smokeAt := -1
	for i := range steps {
		if steps[i].Name == dockerReleaseSmokeStepName {
			smokeAt = i
			break
		}
	}
	if smokeAt < 0 {
		t.Fatal("测试前置：缺少 smoke step")
	}

	conditionalSteps := append([]dockerWorkflowStep(nil), steps...)
	conditionalSteps[smokeAt].If = false
	conditional := dockerWorkflowWithReleaseSteps(loadDockerWorkflow(t), conditionalSteps)
	if err := validateDockerReleaseWorkflow(conditional); err == nil {
		t.Fatal("if: false 禁用了 smoke，却绕过 workflow 契约")
	}

	earlierSteps := append([]dockerWorkflowStep(nil), steps...)
	earlierSteps = append(earlierSteps, dockerWorkflowStep{})
	copy(earlierSteps[1:], earlierSteps[:len(earlierSteps)-1])
	earlierSteps[0] = dockerWorkflowStep{
		Name: "unauthorized earlier push", Uses: "docker/build-push-action@v7", With: map[string]any{"push": true},
	}
	earlierPush := dockerWorkflowWithReleaseSteps(loadDockerWorkflow(t), earlierSteps)
	if err := validateDockerReleaseWorkflow(earlierPush); err == nil {
		t.Fatal("更早的额外镜像推送绕过了 workflow 契约")
	}
}

// TestDockerReleaseSmoke_ReusedVolumeHelperHasSingleCleanupOwner — layer: contract, lane: routine。
// 辅助容器不能同时依赖 --rm 自动删除和 defer docker rm；否则成功路径会把 No such container 误报为测试失败。
func TestDockerReleaseSmoke_ReusedVolumeHelperHasSingleCleanupOwner(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(smokeRepoRoot(t), "internal", "releasecheck", "docker_release_smoke_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"run", "--rm", "--name", container+"-stale"`) {
		t.Fatal("复用卷辅助容器同时使用 --rm 与显式 cleanup 删除，清理责任冲突")
	}
}
