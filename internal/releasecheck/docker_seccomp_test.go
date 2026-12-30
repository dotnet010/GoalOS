package releasecheck_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

type dockerSeccompProfile struct {
	DefaultAction string                 `json:"defaultAction"`
	Syscalls      []dockerSeccompSyscall `json:"syscalls"`
}

type dockerSeccompSyscall struct {
	Names    []string              `json:"names"`
	Action   string                `json:"action"`
	Args     []dockerSeccompArg    `json:"args"`
	Includes dockerSeccompSelector `json:"includes"`
	Excludes dockerSeccompSelector `json:"excludes"`
}

type dockerSeccompArg struct {
	Index    uint   `json:"index"`
	Value    uint64 `json:"value"`
	ValueTwo uint64 `json:"valueTwo"`
	Op       string `json:"op"`
}

type dockerSeccompSelector struct {
	Caps   []string `json:"caps"`
	Arches []string `json:"arches"`
}

func loadDockerBwrapSeccomp(t *testing.T) dockerSeccompProfile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(smokeRepoRoot(t), "scripts", "docker_bwrap_seccomp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var profile dockerSeccompProfile
	if err := json.Unmarshal(raw, &profile); err != nil {
		t.Fatalf("Docker bwrap seccomp JSON 无效: %v", err)
	}
	return profile
}

func seccompSelectorEmpty(s dockerSeccompSelector) bool {
	return len(s.Caps) == 0 && len(s.Arches) == 0
}

// TestDockerBwrapSeccomp_AllowsOnlyMeasuredNamespaceDelta — layer: contract, lane: routine。
// Moby v27.5.1 默认 deny 策略保持不动；仅放开实测 bwrap 精确 clone flags 和三种挂载调用。
func TestDockerBwrapSeccomp_AllowsOnlyMeasuredNamespaceDelta(t *testing.T) {
	profile := loadDockerBwrapSeccomp(t)
	if profile.DefaultAction != "SCMP_ACT_ERRNO" {
		t.Fatalf("seccomp 默认动作必须 deny: %s", profile.DefaultAction)
	}
	const exactCloneFlags = uint64(0x7e020000 | 0x11)
	exactCloneRules := 0
	exactUserNamespaceRules := 0
	mountAllowCounts := map[string]int{}
	for _, block := range profile.Syscalls {
		for _, name := range []string{"mount", "pivot_root", "umount2"} {
			for _, present := range block.Names {
				if present != name || block.Action != "SCMP_ACT_ALLOW" {
					continue
				}
				mountAllowCounts[name]++
				if !seccompSelectorEmpty(block.Includes) || !seccompSelectorEmpty(block.Excludes) || len(block.Args) != 0 {
					t.Errorf("%s 必须只在无 capability/参数前提的 bwrap 窄规则出现: %+v", name, block)
				}
			}
		}
		for _, name := range []string{"setns", "clone3", "mount_setattr", "move_mount", "open_tree", "fsmount"} {
			for _, present := range block.Names {
				if present == name && block.Action == "SCMP_ACT_ALLOW" && len(block.Includes.Caps) == 0 {
					t.Errorf("%s 不得无条件放开: %+v", name, block)
				}
			}
		}
		for _, name := range block.Names {
			if name != "unshare" || block.Action != "SCMP_ACT_ALLOW" || len(block.Includes.Caps) != 0 {
				continue
			}
			if len(block.Args) != 1 || block.Args[0].Index != 0 || block.Args[0].Op != "SCMP_CMP_EQ" || block.Args[0].Value != 0x10000000 || block.Args[0].ValueTwo != 0 || !seccompSelectorEmpty(block.Excludes) {
				t.Errorf("unshare 只允许精确 CLONE_NEWUSER: %+v", block)
			} else {
				exactUserNamespaceRules++
			}
		}
		for _, name := range block.Names {
			if name != "clone" || block.Action != "SCMP_ACT_ALLOW" || len(block.Args) != 1 {
				continue
			}
			arg := block.Args[0]
			if arg.Op == "SCMP_CMP_EQ" {
				if arg.Value != exactCloneFlags || arg.ValueTwo != 0 || (arg.Index != 0 && arg.Index != 1) {
					t.Errorf("bwrap clone 规则必须精确匹配 0x%x: %+v", exactCloneFlags, block)
				} else {
					exactCloneRules++
				}
				continue
			}
			if arg.Op != "SCMP_CMP_MASKED_EQ" || arg.Value != 0x7e020000 || arg.ValueTwo != 0 {
				t.Errorf("普通 clone 只能保留 Moby 的零 namespace flags 规则: %+v", block)
			}
		}
	}
	for _, name := range []string{"mount", "pivot_root", "umount2"} {
		if mountAllowCounts[name] != 1 {
			t.Errorf("%s 的无条件允许规则数=%d，必须恰好为 1", name, mountAllowCounts[name])
		}
	}
	if exactUserNamespaceRules != 1 {
		t.Errorf("精确 unshare(CLONE_NEWUSER) 规则数=%d，必须恰好为 1", exactUserNamespaceRules)
	}
	if exactCloneRules != 2 {
		t.Fatalf("精确 bwrap clone 规则必须覆盖非 s390 与 s390 各一条，实际=%d", exactCloneRules)
	}
}

// TestDockerDaemonRunArgs_PreservesContainerSecurityBoundary — layer: unit, lane: routine。
func TestDockerDaemonRunArgs_PreservesContainerSecurityBoundary(t *testing.T) {
	args := dockerDaemonRunArgs("goalos-smoke", "/tmp/goalos-seccomp.json", "volume", "/tmp/daemon.yaml", "/tmp/Goals", "image:test", 23456)
	joined := strings.Join(args, " ")
	for _, required := range []string{
		"--cap-drop ALL",
		"--security-opt no-new-privileges:true",
		"--security-opt seccomp=/tmp/goalos-seccomp.json",
		"--env GOALOS_PORT=" + strconv.Itoa(23456),
	} {
		if !strings.Contains(joined, required) {
			t.Errorf("Docker 安全参数缺少 %q: %s", required, joined)
		}
	}
	for _, forbidden := range []string{"--privileged", "--cap-add", "SYS_ADMIN", "seccomp=unconfined"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("Docker 禁止提权参数 %q: %s", forbidden, joined)
		}
	}
}

const dockerMobyBaselineSHA256 = "9c1025c88ccaa517b648da571961838744ea2137f176bfe6a48b21294cae9c76"

const dockerMeasuredSeccompDeltaJSON = `[
  {
    "names":["clone"],"action":"SCMP_ACT_ALLOW",
    "args":[{"index":0,"value":2114060305,"op":"SCMP_CMP_EQ"}],
    "excludes":{"arches":["s390","s390x"]},
    "comment":"GoalOS bwrap --unshare-all: exact NEWNS|NEWCGROUP|NEWUTS|NEWIPC|NEWUSER|NEWPID|NEWNET|SIGCHLD only; based on Moby v27.5.1 default.json (Apache-2.0)."
  },
  {
    "names":["clone"],"action":"SCMP_ACT_ALLOW",
    "args":[{"index":1,"value":2114060305,"op":"SCMP_CMP_EQ"}],
    "includes":{"arches":["s390","s390x"]},
    "comment":"s390 clone argument ordering; exact GoalOS bwrap namespace flags only."
  },
  {
    "names":["unshare"],"action":"SCMP_ACT_ALLOW",
    "args":[{"index":0,"value":268435456,"op":"SCMP_CMP_EQ"}],
    "comment":"GoalOS bwrap full-layout final unshare(CLONE_NEWUSER) only; all other namespace flags remain denied without CAP_SYS_ADMIN."
  },
  {
    "names":["mount","pivot_root","umount2"],"action":"SCMP_ACT_ALLOW","args":[],
    "comment":"Unconditionally allowed at the seccomp layer. The container starts with ALL capabilities dropped; mount operations require CAP_SYS_ADMIN in an owned child user/mount namespace created through the exact namespace rules."
  }
]`

func loadSeccompDocument(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("解析 seccomp JSON %s: %v", path, err)
	}
	return doc
}

func dockerMeasuredSeccompDelta(t *testing.T) []any {
	t.Helper()
	var delta []any
	if err := json.Unmarshal([]byte(dockerMeasuredSeccompDeltaJSON), &delta); err != nil {
		t.Fatal(err)
	}
	return delta
}

func seccompStringSlice(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, _ := item.(string)
		out = append(out, s)
	}
	return out
}

// assertDockerSeccompExactBaselineDelta 对完整策略做逐字段比较，而不是只检查若干已知危险规则。
func assertDockerSeccompExactBaselineDelta(current, upstream map[string]any, delta []any) error {
	for key, currentValue := range current {
		if key == "syscalls" {
			continue
		}
		if !reflect.DeepEqual(currentValue, upstream[key]) {
			return fmt.Errorf("seccomp 顶层字段 %s 偏离 Moby 基线", key)
		}
	}
	for key := range upstream {
		if key != "syscalls" {
			if _, ok := current[key]; !ok {
				return fmt.Errorf("seccomp 缺少 Moby 顶层字段 %s", key)
			}
		}
	}

	upstreamRules, ok := upstream["syscalls"].([]any)
	if !ok {
		return fmt.Errorf("Moby 基线 syscalls 类型错误")
	}
	expectedRules := append([]any{}, delta...)
	capabilityBlocks := 0
	removedMount, removedUmount2 := 0, 0
	for _, rawRule := range upstreamRules {
		rule, ok := rawRule.(map[string]any)
		if !ok {
			return fmt.Errorf("Moby 基线包含非对象 syscall rule")
		}
		includes, _ := rule["includes"].(map[string]any)
		caps := seccompStringSlice(includes["caps"])
		isCapSysAdmin := len(caps) == 1 && caps[0] == "CAP_SYS_ADMIN"
		names := seccompStringSlice(rule["names"])
		if isCapSysAdmin && len(names) > 0 {
			filtered := make([]any, 0, len(names))
			matchedBlock := false
			for _, rawName := range rule["names"].([]any) {
				name, _ := rawName.(string)
				switch name {
				case "mount":
					removedMount++
					matchedBlock = true
					continue
				case "umount2":
					removedUmount2++
					matchedBlock = true
					continue
				}
				filtered = append(filtered, rawName)
			}
			if matchedBlock {
				capabilityBlocks++
				rule["names"] = filtered
			}
		}
		expectedRules = append(expectedRules, rawRule)
	}
	if capabilityBlocks != 1 || removedMount != 1 || removedUmount2 != 1 {
		return fmt.Errorf("Moby CAP_SYS_ADMIN mount 块形态漂移: blocks=%d mount=%d umount2=%d", capabilityBlocks, removedMount, removedUmount2)
	}
	currentRules, ok := current["syscalls"].([]any)
	if !ok {
		return fmt.Errorf("当前 syscalls 类型错误")
	}
	if len(currentRules) != len(expectedRules) {
		return fmt.Errorf("seccomp rule 数量=%d，基线加精确增量应为 %d", len(currentRules), len(expectedRules))
	}
	for i := range expectedRules {
		if !reflect.DeepEqual(currentRules[i], expectedRules[i]) {
			return fmt.Errorf("seccomp rule[%d] 不在 Moby 基线加精确增量内", i)
		}
	}
	return nil
}

func cloneSeccompDocument(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var cloned map[string]any
	if err := json.Unmarshal(raw, &cloned); err != nil {
		t.Fatal(err)
	}
	return cloned
}

func dockerMobyBaselineDigest(raw []byte) string {
	// 固定上游摘要绑定 LF 规范字节；Windows checkout 的 CRLF 表示不改变 JSON 规则。
	canonical := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	return fmt.Sprintf("%x", sha256.Sum256(canonical))
}

// TestDockerBwrapSeccomp_ExactMobyBaselineDelta — layer: contract, lane: routine。
// 完整策略必须等于固定 SHA 的 Moby v27.5.1 基线 + 已登记四条增量。
func TestDockerBwrapSeccomp_ExactMobyBaselineDelta(t *testing.T) {
	root := smokeRepoRoot(t)
	baselinePath := filepath.Join(root, "internal", "releasecheck", "testdata", "docker_moby_v27_5_1", "default.json")
	baselineRaw, err := os.ReadFile(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := dockerMobyBaselineDigest(baselineRaw); got != dockerMobyBaselineSHA256 {
		t.Fatalf("Moby 基线 SHA-256=%s，希望 %s", got, dockerMobyBaselineSHA256)
	}
	current := loadSeccompDocument(t, filepath.Join(root, "scripts", "docker_bwrap_seccomp.json"))
	upstream := loadSeccompDocument(t, baselinePath)
	if err := assertDockerSeccompExactBaselineDelta(current, upstream, dockerMeasuredSeccompDelta(t)); err != nil {
		t.Fatal(err)
	}
}

// TestDockerBwrapSeccomp_BaselineHashCanonicalizesCRLFOnly — layer: contract, lane: routine。
func TestDockerBwrapSeccomp_BaselineHashCanonicalizesCRLFOnly(t *testing.T) {
	root := smokeRepoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "internal", "releasecheck", "testdata", "docker_moby_v27_5_1", "default.json"))
	if err != nil {
		t.Fatal(err)
	}
	canonical := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	crlf := bytes.ReplaceAll(canonical, []byte("\n"), []byte("\r\n"))
	if got := dockerMobyBaselineDigest(crlf); got != dockerMobyBaselineSHA256 {
		t.Fatalf("CRLF 表示应归一到固定 LF 摘要，got=%s want=%s", got, dockerMobyBaselineSHA256)
	}
	mutated := append(append([]byte(nil), canonical...), byte(' '))
	if got := dockerMobyBaselineDigest(mutated); got == dockerMobyBaselineSHA256 {
		t.Fatal("非换行内容变异不得匹配固定 Moby 基线摘要")
	}
}

// TestDockerBwrapSeccomp_RejectsAdditionalAllowMutation — layer: contract, lane: routine。
// 旧抽查会漏掉无条件 clone；完整 diff 必须拒绝该变异。
func TestDockerBwrapSeccomp_RejectsAdditionalAllowMutation(t *testing.T) {
	root := smokeRepoRoot(t)
	current := loadSeccompDocument(t, filepath.Join(root, "scripts", "docker_bwrap_seccomp.json"))
	mutated := cloneSeccompDocument(t, current)
	mutated["syscalls"] = append(mutated["syscalls"].([]any), map[string]any{
		"names": []any{"clone"}, "action": "SCMP_ACT_ALLOW",
	})
	upstream := loadSeccompDocument(t, filepath.Join(root, "internal", "releasecheck", "testdata", "docker_moby_v27_5_1", "default.json"))
	if err := assertDockerSeccompExactBaselineDelta(mutated, upstream, dockerMeasuredSeccompDelta(t)); err == nil {
		t.Fatal("额外无条件 clone 放行绕过了完整 seccomp 基线 diff")
	}
}
