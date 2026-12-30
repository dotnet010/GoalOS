package test_pyramid

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// canonicalRacePrototypeRecipe 是 Makefile race 目标 prototype 行的唯一合法配方（不含前导 \t）。
	// 配方期 fail-closed 派生 skip_re（禁止 parse-time $(shell ...)），非空才追加 -skip，保留原包参数与 60s 预算。
	canonicalRacePrototypeRecipe = `@skip_re=$$(bash scripts/check_test_pyramid.sh --skip-regex) || { echo "make race: check_test_pyramid.sh --skip-regex failed" >&2; exit 1; }; set -- $(RACE_PACKAGE_FLAGS) -count=1 -timeout 60s -tags prototype; if [ -n "$$skip_re" ]; then set -- "$$@" -skip "$$skip_re"; fi; go test "$$@" ./prototype/`

	// canonicalS266SHAVerifyScript 是 s266-characterization 核对 checkout HEAD 与 GITHUB_SHA 的 bash 脚本。
	canonicalS266SHAVerifyScript = `actual=$(git rev-parse HEAD)
echo "dispatch_ref=${GITHUB_REF} workflow_run_sha=${GITHUB_SHA} checkout_head=$actual"
if [ "$actual" != "$GITHUB_SHA" ]; then
  echo "::error::checked out HEAD ($actual) does not match GITHUB_SHA ($GITHUB_SHA)" >&2
  exit 1
fi`

	specializedRunnerScriptName = "run_s266_specialized.sh"
)

// ValidateAll 执行完整 Test Pyramid 机检：
//  1. 注册表严格解析 + AST 测试发现集合/文件/build-tag 精确比对 + specialized 默认关闭门禁；
//  2. Makefile 与所有 workflow 不得在例行为 env 开启 S-266 专项门禁；make ci 必须执行本检查；
//     Makefile race prototype 必须配方期 fail-closed 派生 --skip-regex 并非空条件追加 -skip（排除注册 specialized 集）；
//  3. windows-daily.yml 保留 push/schedule/workflow_dispatch（无 inputs），例行 job windows-build-test 无 if/needs 依赖专项，
//     例行完整 prototype 排除项与注册 specialized 精确一致、保留 5 次/零 SKIP/30s/精确 PASS 集核验；
//  4. windows-daily.yml 恰有一个专项 job s266-characterization：job 级 if 精确为 workflow_dispatch，permissions contents: read，
//     timeout 15m，checkout persist-credentials:false 且核对 git rev-parse HEAD == GITHUB_SHA，步骤零 if/continue-on-error，
//     无 hypothesis 步，按序执行 setup-go(go.mod)、check_test_pyramid.sh 与 run_s266_specialized.sh characterize；
//  5. 独立 s266_winlogon_specialized.yml 或任何其它 workflow 调用 S-266 runner / 内联 S-266 门禁 / 硬编码专项测试名一律 fail-closed。
func ValidateAll(rootDir string) error {
	reg, err := LoadRegistry(filepath.Join(rootDir, filepath.FromSlash(RegistryRelPath)))
	if err != nil {
		return err
	}
	if err := Validate(rootDir, reg); err != nil {
		return err
	}
	if err := validateMakefileLanes(rootDir, reg); err != nil {
		return err
	}
	if err := validateWorkflowsLanes(rootDir, reg); err != nil {
		return err
	}
	scriptPath := filepath.Join(rootDir, "scripts", "run_s266_specialized.sh")
	scriptData, err := os.ReadFile(scriptPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", scriptPath, err)
	}
	if err := validateRunnerScript(string(scriptData)); err != nil {
		return err
	}
	return nil
}

func stripCommentLines(text string, prefix string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var b strings.Builder
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		b.WriteString(strings.TrimPrefix(line, prefix))
		b.WriteByte('\n')
	}
	return b.String()
}

func makefileTargetRecipe(mk, target string) string {
	lines := strings.Split(mk, "\n")
	inTarget := false
	var b strings.Builder
	for _, line := range lines {
		if !inTarget {
			if strings.HasPrefix(line, target+":") {
				inTarget = true
				b.WriteString(line)
				b.WriteByte('\n')
			}
			continue
		}
		if strings.HasPrefix(line, "\t") || strings.TrimSpace(line) == "" {
			b.WriteString(line)
			b.WriteByte('\n')
			continue
		}
		break
	}
	return b.String()
}

func validateMakefileLanes(rootDir string, reg *Registry) error {
	mk, err := os.ReadFile(filepath.Join(rootDir, "Makefile"))
	if err != nil {
		return fmt.Errorf("read Makefile: %w", err)
	}
	text := strings.ReplaceAll(string(mk), "\r\n", "\n")
	if strings.Contains(text, "GOALOS_S266_SPIKE") || strings.Contains(text, "GOALOS_S266_CHARACTERIZATION") {
		return fmt.Errorf("file Makefile must not reference S-266 specialized opt-in env vars in routine lanes")
	}
	if strings.Contains(text, "$(shell") {
		return fmt.Errorf("file Makefile must not use parse-time $(shell ...) (silent-failure risk; use recipe-time fail-closed command substitution)")
	}
	ciRecipe := makefileTargetRecipe(text, "ci")
	ciCode := stripCommentLines(ciRecipe, "\t")
	if !strings.Contains(ciCode, "bash scripts/check_test_pyramid.sh") {
		return fmt.Errorf("file Makefile ci target must run bash scripts/check_test_pyramid.sh")
	}
	codeOnly := stripCommentLines(text, "")
	if reg != nil {
		for _, e := range reg.Tests {
			if e.Lane == LaneSpecialized && strings.Contains(codeOnly, e.Name) {
				return fmt.Errorf("file Makefile must not hardcode specialized test name %s (exclusion must derive from registry via --skip-regex)", e.Name)
			}
		}
	}

	raceRecipe := makefileTargetRecipe(text, "race")
	if raceRecipe == "" {
		return fmt.Errorf("file Makefile race target recipe not found")
	}
	var protoLines []string
	for _, line := range strings.Split(raceRecipe, "\n") {
		if !strings.HasPrefix(line, "\t") {
			continue
		}
		trimmed := strings.TrimSpace(strings.TrimPrefix(line, "\t"))
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "./prototype/") || strings.Contains(trimmed, "-tags prototype") {
			protoLines = append(protoLines, strings.TrimPrefix(line, "\t"))
		}
	}
	if len(protoLines) != 1 {
		return fmt.Errorf("file Makefile race target must have exactly one prototype recipe line, found %d", len(protoLines))
	}
	if protoLines[0] != canonicalRacePrototypeRecipe {
		return fmt.Errorf("file Makefile race prototype recipe drifted from canonical registry-derived conditional -skip form (recipe-time skip_re=$(bash scripts/check_test_pyramid.sh --skip-regex) with fail-closed guard, conditional -skip, preserved RACE_PACKAGE_FLAGS/-count=1/-timeout 60s): got %q", protoLines[0])
	}

	return validateRegistrySkipRegexConsistency(reg)
}

func validateRegistrySkipRegexConsistency(reg *Registry) error {
	if reg == nil {
		return fmt.Errorf("nil registry in skip regex validation")
	}
	for _, goos := range []string{"windows", "linux", "darwin"} {
		skipStr, err := SpecializedSkipRegex(reg, goos)
		if err != nil {
			return err
		}
		if skipStr == "" {
			return fmt.Errorf("specialized skip regex (%s) must never return bare empty string (empty -skip regex hazard)", goos)
		}
		re, err := regexp.Compile(skipStr)
		if err != nil {
			return fmt.Errorf("compiled skip regex for goos=%s invalid: %w", goos, err)
		}
		for _, e := range reg.Tests {
			if !goosApplies(e.GOOS, goos) {
				continue
			}
			want := e.Lane == LaneSpecialized
			if got := re.MatchString(e.Name); got != want {
				return fmt.Errorf("routine skip regex for goos=%s mismatches registered specialized set for %s: match=%v lane=%s", goos, e.Name, got, e.Lane)
			}
		}
	}
	return nil
}

func asMap(v any) (map[string]any, bool) {
	if m, ok := v.(map[string]any); ok {
		return m, true
	}
	if m, ok := v.(map[any]any); ok {
		out := make(map[string]any, len(m))
		for k, val := range m {
			ks, ok := k.(string)
			if !ok {
				return nil, false
			}
			out[ks] = val
		}
		return out, true
	}
	return nil, false
}

func mapOrNil(v any) map[string]any {
	m, ok := asMap(v)
	if !ok {
		return nil
	}
	return m
}

func strOrEmpty(v any) string {
	s, ok := asString(v)
	if !ok {
		return ""
	}
	return s
}

func asSlice(v any) ([]any, bool) {
	s, ok := v.([]any)
	return s, ok
}

func asString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

func asBool(v any) (bool, bool) {
	switch b := v.(type) {
	case bool:
		return b, true
	case string:
		if b == "true" {
			return true, true
		}
		if b == "false" {
			return false, true
		}
	}
	return false, false
}

func asIntVal(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case uint64:
		if uint64(int(n)) == n {
			return int(n), true
		}
		return 0, false
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
		return 0, false
	}
	return 0, false
}

type workflowJobEntry struct {
	id    string
	job   map[string]any
	steps []map[string]any
}

func loadWorkflowJobs(path, fileRel string) (map[string]any, map[string]workflowJobEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read workflow %s: %w", fileRel, err)
	}
	var rawDoc any
	if err := yaml.Unmarshal(data, &rawDoc); err != nil {
		return nil, nil, fmt.Errorf("workflow %s YAML parse failed: %w", fileRel, err)
	}
	doc, ok := asMap(rawDoc)
	if !ok || doc == nil {
		return nil, nil, fmt.Errorf("workflow %s is empty", fileRel)
	}
	jobs, ok := asMap(doc["jobs"])
	if !ok || len(jobs) == 0 {
		return nil, nil, fmt.Errorf("workflow %s has no jobs map", fileRel)
	}
	out := make(map[string]workflowJobEntry, len(jobs))
	for jn, jv := range jobs {
		job, ok := asMap(jv)
		if !ok || job == nil {
			return nil, nil, fmt.Errorf("workflow %s job %s malformed", fileRel, jn)
		}
		var steps []map[string]any
		if stepsRaw, hasSteps := job["steps"]; hasSteps {
			sl, ok := asSlice(stepsRaw)
			if !ok {
				return nil, nil, fmt.Errorf("workflow %s job %s steps not a list", fileRel, jn)
			}
			for i, sv := range sl {
				st, ok := asMap(sv)
				if !ok || st == nil {
					return nil, nil, fmt.Errorf("workflow %s job %s step #%d not a map", fileRel, jn, i)
				}
				steps = append(steps, st)
			}
		}
		out[jn] = workflowJobEntry{id: jn, job: job, steps: steps}
	}
	return doc, out, nil
}

func sortedJobKeys(jobs map[string]workflowJobEntry) []string {
	keys := make([]string, 0, len(jobs))
	for k := range jobs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var s266InlineEnvRe = regexp.MustCompile(`GOALOS_S266_(SPIKE|CHARACTERIZATION)\s*=`)

func envHasSpecializedGate(env map[string]any) (string, bool) {
	for _, k := range []string{"GOALOS_S266_SPIKE", "GOALOS_S266_CHARACTERIZATION"} {
		if _, ok := env[k]; ok {
			return k, true
		}
	}
	return "", false
}

func validateWorkflowsLanes(rootDir string, reg *Registry) error {
	// 独立 S-266 workflow 文件禁止存在（GitHub workflow_dispatch 仅默认分支 workflow 可被手动触发）。
	legacyPath := filepath.Join(rootDir, filepath.FromSlash(ForbiddenStandaloneSpecializedWorkflowRel))
	if _, err := os.Stat(legacyPath); err == nil {
		return fmt.Errorf("standalone S-266 workflow %s is forbidden (deleted; manual dispatch must use windows-daily.yml job s266-characterization)", ForbiddenStandaloneSpecializedWorkflowRel)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat %s: %w", ForbiddenStandaloneSpecializedWorkflowRel, err)
	}

	patterns := []string{filepath.Join(rootDir, ".github", "workflows", "*.yml"), filepath.Join(rootDir, ".github", "workflows", "*.yaml")}
	var paths []string
	for _, p := range patterns {
		m, err := filepath.Glob(p)
		if err != nil {
			return err
		}
		paths = append(paths, m...)
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return fmt.Errorf("no workflow files found under .github/workflows (fail-closed)")
	}

	foundWindowsDaily := false
	for _, abs := range paths {
		rel, err := filepath.Rel(rootDir, abs)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		rawData, err := os.ReadFile(abs)
		if err != nil {
			return fmt.Errorf("read workflow %s: %w", relSlash, err)
		}
		if strings.Contains(string(rawData), "run_original_hypothesis") {
			return fmt.Errorf("workflow %s references forbidden run_original_hypothesis input/step (removed so SKIP can never masquerade as PASS)", relSlash)
		}
		doc, jobs, err := loadWorkflowJobs(abs, relSlash)
		if err != nil {
			return err
		}
		globalEnv := mapOrNil(doc["env"])

		// 所有 workflow（含 windows-daily）的 workflow/job/step env 与内联 run 均不得直接开启 S-266 门禁或硬编码专项测试名；
		// 专项 env 门禁只由 scripts/run_s266_specialized.sh 内部按模式设置。
		for _, jn := range sortedJobKeys(jobs) {
			j := jobs[jn]
			for label, env := range map[string]map[string]any{"workflow": globalEnv, "job": mapOrNil(j.job["env"])} {
				if env == nil {
					continue
				}
				if k, found := envHasSpecializedGate(env); found {
					return fmt.Errorf("specialized env gate %s set in %s env of job %s in %s (workflow env must never opt into S-266)", k, label, jn, relSlash)
				}
			}
			for _, st := range j.steps {
				if k, found := envHasSpecializedGate(mapOrNil(st["env"])); found {
					return fmt.Errorf("specialized env gate %s set in step env of job %s in %s", k, jn, relSlash)
				}
				if run, hasRun := asString(st["run"]); hasRun {
					code := stripCommentLines(run, "")
					if s266InlineEnvRe.MatchString(code) {
						return fmt.Errorf("workflow %s job %s run script assigns S-266 specialized env gate inline (must go through scripts/run_s266_specialized.sh)", relSlash, jn)
					}
					for _, e := range reg.Tests {
						if e.Lane == LaneSpecialized && strings.Contains(code, e.Name) {
							return fmt.Errorf("workflow %s job %s run script hardcodes specialized test name %s", relSlash, jn, e.Name)
						}
					}
				}
			}
		}

		if relSlash != WindowsDailyWorkflowRel {
			for _, jn := range sortedJobKeys(jobs) {
				if jn == SpecializedJobID {
					return fmt.Errorf("job %s is only allowed in %s (found in %s — standalone specialized workflow forbidden)", SpecializedJobID, WindowsDailyWorkflowRel, relSlash)
				}
				for _, st := range jobs[jn].steps {
					if run, hasRun := asString(st["run"]); hasRun {
						if strings.Contains(stripCommentLines(run, ""), specializedRunnerScriptName) {
							return fmt.Errorf("workflow %s job %s invokes %s outside %s job %s (standalone specialized lane forbidden)", relSlash, jn, specializedRunnerScriptName, WindowsDailyWorkflowRel, SpecializedJobID)
						}
					}
				}
			}
			continue
		}

		foundWindowsDaily = true
		if err := validateWindowsDailyTriggers(doc); err != nil {
			return err
		}
		if err := walkYAMLRejectKey(doc, "continue-on-error"); err != nil {
			return fmt.Errorf("windows-daily.yml forbids continue-on-error: %w", err)
		}
		if len(jobs) != 3 {
			return fmt.Errorf("windows-daily.yml must contain exactly three jobs (%s, %s and %s), found %d: %v", RoutineWindowsJobID, ReleaseSmokeJobID, SpecializedJobID, len(jobs), sortedJobKeys(jobs))
		}
		routineJob, ok := jobs[RoutineWindowsJobID]
		if !ok {
			return fmt.Errorf("windows-daily.yml missing routine job %s", RoutineWindowsJobID)
		}
		releaseJob, ok := jobs[ReleaseSmokeJobID]
		if !ok {
			return fmt.Errorf("windows-daily.yml missing release install smoke job %s", ReleaseSmokeJobID)
		}
		specJob, ok := jobs[SpecializedJobID]
		if !ok {
			return fmt.Errorf("windows-daily.yml missing manual specialized job %s", SpecializedJobID)
		}
		if err := validateRoutineWindowsJob(routineJob); err != nil {
			return err
		}
		if err := validateReleaseSmokeJob(releaseJob); err != nil {
			return err
		}
		if err := validateSpecializedJob(specJob); err != nil {
			return err
		}
	}
	if !foundWindowsDaily {
		return fmt.Errorf("%s not found under .github/workflows (must exist and be present on default branch)", WindowsDailyWorkflowRel)
	}
	return nil
}

func validateWindowsDailyTriggers(doc map[string]any) error {
	onMap := mapOrNil(doc["on"])
	if onMap == nil {
		return fmt.Errorf("windows-daily.yml must have mapping 'on' block with push, schedule and workflow_dispatch")
	}
	if onMap["push"] == nil {
		return fmt.Errorf("windows-daily.yml must preserve push trigger (not dispatch-only)")
	}
	if onMap["schedule"] == nil {
		return fmt.Errorf("windows-daily.yml must preserve schedule trigger (not dispatch-only)")
	}
	wdVal, hasWD := onMap["workflow_dispatch"]
	if !hasWD {
		return fmt.Errorf("windows-daily.yml must preserve workflow_dispatch trigger")
	}
	if wdVal != nil {
		wdMap := mapOrNil(wdVal)
		if wdMap == nil {
			return fmt.Errorf("windows-daily.yml workflow_dispatch must be null or mapping")
		}
		if _, hasInputs := wdMap["inputs"]; hasInputs {
			return fmt.Errorf("windows-daily.yml workflow_dispatch must not define inputs (no target_sha, no run_original_hypothesis)")
		}
	}
	return nil
}

func stepRunCode(st map[string]any) (string, bool) {
	run, ok := asString(st["run"])
	if !ok {
		return "", false
	}
	return stripCommentLines(run, ""), true
}

func validateRoutineWindowsJob(j workflowJobEntry) error {
	if ro := strOrEmpty(j.job["runs-on"]); ro != "windows-latest" {
		return fmt.Errorf("windows-daily %s runs-on must be windows-latest, got %v", j.id, j.job["runs-on"])
	}
	if _, hasIf := j.job["if"]; hasIf {
		return fmt.Errorf("windows-daily routine job %s must not carry job-level if (must run on push and schedule, not dispatch-only)", j.id)
	}
	if _, hasNeeds := j.job["needs"]; hasNeeds {
		return fmt.Errorf("windows-daily routine job %s must not carry needs (routine must not depend on specialized job that skips on push/schedule)", j.id)
	}

	hasDesignGateStep := false
	var fullRuns []string
	for _, st := range j.steps {
		code, hasRun := stepRunCode(st)
		if !hasRun {
			continue
		}
		if strings.Contains(code, specializedRunnerScriptName) {
			return fmt.Errorf("windows-daily routine job %s must not invoke %s", j.id, specializedRunnerScriptName)
		}
		trimmed := strings.TrimSpace(code)
		if trimmed == "bash scripts/check_test_pyramid.sh" {
			if _, hasIf := st["if"]; hasIf {
				return fmt.Errorf("windows-daily routine design gate step must not be conditional")
			}
			hasDesignGateStep = true
		}
		if !strings.Contains(code, "-tags prototype") || !strings.Contains(code, "./prototype/") {
			continue
		}
		for _, line := range strings.Split(code, "\n") {
			if strings.Contains(line, "go test") && strings.Contains(line, "-tags prototype") && strings.Contains(line, "./prototype/") && !strings.Contains(line, "-run") {
				fullRuns = append(fullRuns, code)
			}
		}
	}
	if !hasDesignGateStep {
		return fmt.Errorf("windows-daily routine job %s must include a standalone step running bash scripts/check_test_pyramid.sh", j.id)
	}
	if len(fullRuns) != 1 {
		return fmt.Errorf("windows-daily routine job %s must have exactly one routine full prototype go test step, found %d", j.id, len(fullRuns))
	}
	run := fullRuns[0]
	checks := []struct {
		ok  bool
		msg string
	}{
		{strings.Contains(run, `-skip "$skip_re"`), `routine full prototype go test must pass -skip "$skip_re"`},
		{strings.Contains(run, `if [ -n "$skip_re" ]`), "routine full prototype must guard skip_re non-empty"},
		{strings.Contains(run, "grep -q -- '--- SKIP:'"), "routine full prototype must reject unexpected --- SKIP:"},
		{strings.Contains(run, "--- PASS: TestAppContainer_DependencyLoad"), "routine full prototype must retain DependencyLoad PASS check"},
		{strings.Contains(run, `bash scripts/check_test_pyramid.sh --routine-log "$log_file"`), "routine full prototype must verify exact PASS set via --routine-log"},
		{strings.Contains(run, "value+0 <= 30.0"), "routine full prototype must retain <=30.0s package budget check"},
		{strings.Contains(run, "for i in 1 2 3 4 5; do"), "routine full prototype must retain 5 consecutive runs"},
	}
	for _, c := range checks {
		if !c.ok {
			return fmt.Errorf("windows-daily routine full prototype step invariant failed: %s", c.msg)
		}
	}
	var skipAssignLines []string
	for _, line := range strings.Split(run, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "skip_re=") {
			skipAssignLines = append(skipAssignLines, t)
		}
	}
	if len(skipAssignLines) != 1 || skipAssignLines[0] != "skip_re=$(bash scripts/check_test_pyramid.sh --skip-regex)" {
		return fmt.Errorf("skip_re must be computed exactly once from registry checker (--skip-regex), got %v", skipAssignLines)
	}
	return nil
}

func walkYAMLRejectKey(v any, badKey string) error {
	switch node := v.(type) {
	case map[string]any:
		for k, val := range node {
			if k == badKey {
				return fmt.Errorf("forbidden key %q present", badKey)
			}
			if err := walkYAMLRejectKey(val, badKey); err != nil {
				return err
			}
		}
	case map[any]any:
		for k, val := range node {
			if ks, ok := k.(string); ok && ks == badKey {
				return fmt.Errorf("forbidden key %q present", badKey)
			}
			if err := walkYAMLRejectKey(val, badKey); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range node {
			if err := walkYAMLRejectKey(item, badKey); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkReadOnlyPermissions(v any, where string) error {
	m, ok := asMap(v)
	if !ok || len(m) == 0 {
		return fmt.Errorf("%s permissions must be a non-empty map with contents: read", where)
	}
	contents, ok := asString(m["contents"])
	if !ok || contents != "read" {
		return fmt.Errorf("%s permissions.contents must be 'read'", where)
	}
	for k, val := range m {
		s, ok := asString(val)
		if !ok || s != "read" {
			return fmt.Errorf("%s permissions.%s must be 'read' (specialized job forbids write scopes)", where, k)
		}
	}
	if len(m) != 1 {
		return fmt.Errorf("%s permissions must be exactly {contents: read} (no extra scopes)", where)
	}
	return nil
}

func stepEnvAbsent(st map[string]any, where string) error {
	if _, hasEnv := st["env"]; hasEnv {
		return fmt.Errorf("%s step must not define env overrides (%s env kept clean)", where, where)
	}
	return nil
}

func validateReleaseSmokeJob(j workflowJobEntry) error {
	where := "windows-daily job " + j.id
	if ro := strOrEmpty(j.job["runs-on"]); ro != "ubuntu-latest" {
		return fmt.Errorf("%s runs-on must be ubuntu-latest, got %v", where, ro)
	}
	timeoutMin, ok := asIntVal(j.job["timeout-minutes"])
	if !ok || timeoutMin != 30 {
		return fmt.Errorf("%s timeout-minutes must be 30, got %v", where, timeoutMin)
	}
	if err := checkReadOnlyPermissions(j.job["permissions"], where); err != nil {
		return err
	}
	if _, hasIf := j.job["if"]; hasIf {
		return fmt.Errorf("%s must run on push, schedule and workflow_dispatch (job-level if forbidden)", where)
	}
	if _, hasNeeds := j.job["needs"]; hasNeeds {
		return fmt.Errorf("%s must not carry needs (release smoke must not be skipped via upstream result)", where)
	}
	for idx, st := range j.steps {
		if _, hasIf := st["if"]; hasIf {
			return fmt.Errorf("%s step #%d must execute unconditionally", where, idx)
		}
		if _, hasCOE := st["continue-on-error"]; hasCOE {
			return fmt.Errorf("%s step #%d must not carry continue-on-error", where, idx)
		}
		if code, hasRun := stepRunCode(st); hasRun && strings.Contains(code, "|| true") {
			return fmt.Errorf("%s step #%d uses forbidden '|| true'", where, idx)
		}
	}
	if len(j.steps) != 6 {
		return fmt.Errorf("%s must have exactly 6 unconditional steps (checkout, setup Go, bwrap prerequisite, design gate, package smoke, shell smoke), found %d", where, len(j.steps))
	}
	st0 := j.steps[0]
	if uses := strOrEmpty(st0["uses"]); !strings.HasPrefix(uses, "actions/checkout@") {
		return fmt.Errorf("%s step #0 must be actions/checkout, got %q", where, uses)
	}
	with0 := mapOrNil(st0["with"])
	pc, pcOK := asBool(with0["persist-credentials"])
	if !pcOK || pc {
		return fmt.Errorf("%s checkout must set persist-credentials: false", where)
	}
	st1 := j.steps[1]
	if uses := strOrEmpty(st1["uses"]); !strings.HasPrefix(uses, "actions/setup-go@") {
		return fmt.Errorf("%s step #1 must be actions/setup-go, got %q", where, uses)
	}
	if gv := strOrEmpty(mapOrNil(st1["with"])["go-version-file"]); gv != "go.mod" {
		return fmt.Errorf("%s setup-go must set go-version-file: go.mod, got %q", where, gv)
	}
	code2, hasRun2 := stepRunCode(j.steps[2])
	if strOrEmpty(j.steps[2]["shell"]) != "bash" || !hasRun2 ||
		!strings.Contains(code2, "sudo apt-get update") || !strings.Contains(code2, "sudo apt-get install -y bubblewrap") {
		return fmt.Errorf("%s step #2 must install the bubblewrap prerequisite explicitly", where)
	}
	code3, hasRun3 := stepRunCode(j.steps[3])
	if strOrEmpty(j.steps[3]["shell"]) != "bash" || !hasRun3 || strings.TrimSpace(code3) != "bash scripts/check_test_pyramid.sh" {
		return fmt.Errorf("%s step #3 must run bash scripts/check_test_pyramid.sh", where)
	}
	for idx, name := range []string{"TestReleaseSmoke_(PackageLayoutAndSignatures|RepoRootCanonicalizesSymlinkedCheckout|MissingPluginStartupFails|ZeroPluginStartupFails|BadSignatureStartupFails)", "TestReleaseSmoke_DaemonGoalShellExecution"} {
		stepIndex := idx + 4
		st := j.steps[stepIndex]
		code, hasRun := stepRunCode(st)
		if !hasRun || !strings.Contains(code, "go test") || !strings.Contains(code, name) {
			return fmt.Errorf("%s step #%d must run exact release smoke test %s", where, stepIndex, name)
		}
		if !strings.Contains(code, "SKIP|FAIL") || !strings.Contains(code, "--- PASS:") {
			return fmt.Errorf("%s step #%d must reject SKIP and require exact PASS markers", where, stepIndex)
		}
		env := mapOrNil(st["env"])
		if enabled, ok := asString(env["GOALOS_RELEASE_SMOKE"]); !ok || enabled != "1" {
			return fmt.Errorf("%s step #%d must explicitly set GOALOS_RELEASE_SMOKE=1", where, stepIndex)
		}
	}
	return nil
}

func validateSpecializedJob(j workflowJobEntry) error {
	where := "windows-daily job " + j.id
	cond, hasIf := j.job["if"].(string)
	if !hasIf || strings.TrimSpace(cond) != SpecializedJobIf {
		return fmt.Errorf("%s must carry job-level if exactly %s (got %v)", where, SpecializedJobIf, j.job["if"])
	}
	if ro := strOrEmpty(j.job["runs-on"]); ro != "windows-latest" {
		return fmt.Errorf("%s runs-on must be windows-latest, got %v", where, j.job["runs-on"])
	}
	timeoutMin, ok := asIntVal(j.job["timeout-minutes"])
	if !ok || timeoutMin != 15 {
		return fmt.Errorf("%s timeout-minutes must be 15, got %v", where, j.job["timeout-minutes"])
	}
	if err := checkReadOnlyPermissions(j.job["permissions"], where); err != nil {
		return err
	}
	if _, hasNeeds := j.job["needs"]; hasNeeds {
		return fmt.Errorf("%s must not carry needs (independent manual job so it is never skipped via upstream result)", where)
	}
	if _, hasEnv := j.job["env"]; hasEnv {
		return fmt.Errorf("%s must not carry job-level env", where)
	}
	if err := walkYAMLRejectKey(j.job, "continue-on-error"); err != nil {
		return fmt.Errorf("%s forbids continue-on-error: %w", where, err)
	}

	// 先对所有步骤做通用禁跳/禁吞错/禁 hypothesis 检查，保证手动运行内无任何可跳过步骤。
	for idx, st := range j.steps {
		stepWhere := fmt.Sprintf("%s step #%d", where, idx)
		if _, hasStepIf := st["if"]; hasStepIf {
			return fmt.Errorf("%s must not carry step-level if (every manual specialized step must execute unconditionally)", stepWhere)
		}
		if _, hasCOE := st["continue-on-error"]; hasCOE {
			return fmt.Errorf("%s must not carry continue-on-error", stepWhere)
		}
		if code, hasRun := stepRunCode(st); hasRun {
			if strings.Contains(code, "|| true") {
				return fmt.Errorf("%s run script uses forbidden '|| true'", stepWhere)
			}
			if strings.Contains(code, "go test") {
				return fmt.Errorf("%s must run tests only via scripts/%s (no inline go test)", stepWhere, specializedRunnerScriptName)
			}
			if strings.Contains(code, "hypothesis") {
				return fmt.Errorf("%s must not run hypothesis mode (runner hypothesis mode is local/future explicit use only)", stepWhere)
			}
		}
	}

	if len(j.steps) != 5 {
		return fmt.Errorf("%s must have exactly 5 unconditional steps (checkout, verify SHA, setup Go, design gate, characterize); found %d — hypothesis/optional steps are forbidden", where, len(j.steps))
	}

	// 1. Checkout：persist-credentials:false，不锁分支 ref（默认 checkout GITHUB_SHA，由下一步核对）。
	st0 := j.steps[0]
	uses0 := strOrEmpty(st0["uses"])
	if !strings.HasPrefix(uses0, "actions/checkout@") {
		return fmt.Errorf("%s step #0 must be actions/checkout (got %q)", where, uses0)
	}
	with0 := mapOrNil(st0["with"])
	pc, pcOK := asBool(with0["persist-credentials"])
	if !pcOK || pc {
		return fmt.Errorf("%s checkout must set persist-credentials: false", where)
	}
	if refVal, hasRef := with0["ref"]; hasRef && refVal != nil {
		if r := strOrEmpty(refVal); r != "" && r != "${{ github.sha }}" {
			return fmt.Errorf("%s checkout ref must be omitted (checkout GITHUB_SHA) or ${{ github.sha }}, got %q", where, r)
		}
	}
	if err := stepEnvAbsent(st0, where+" checkout"); err != nil {
		return err
	}

	// 2. 精确核对 git rev-parse HEAD == GITHUB_SHA 并记录 dispatch ref / run SHA / checkout head。
	st1 := j.steps[1]
	code1, hasRun1 := stepRunCode(st1)
	if strOrEmpty(st1["shell"]) != "bash" || !hasRun1 || strings.TrimSpace(code1) != canonicalS266SHAVerifyScript {
		return fmt.Errorf("%s step #1 must run exact GITHUB_SHA verification script via bash (git rev-parse HEAD == GITHUB_SHA, log dispatch_ref/workflow_run_sha/checkout_head, exit 1 on mismatch); got %q", where, code1)
	}
	if err := stepEnvAbsent(st1, where+" sha-verify"); err != nil {
		return err
	}

	// 3. Setup Go 从 go.mod 读取版本。
	st2 := j.steps[2]
	uses2 := strOrEmpty(st2["uses"])
	if !strings.HasPrefix(uses2, "actions/setup-go@") {
		return fmt.Errorf("%s step #2 must be actions/setup-go (got %q)", where, uses2)
	}
	if gv := strOrEmpty(mapOrNil(st2["with"])["go-version-file"]); gv != "go.mod" {
		return fmt.Errorf("%s setup-go must set go-version-file: go.mod, got %q", where, gv)
	}
	if err := stepEnvAbsent(st2, where+" setup-go"); err != nil {
		return err
	}

	// 4. Test Pyramid 设计闸。
	st3 := j.steps[3]
	code3, hasRun3 := stepRunCode(st3)
	if strOrEmpty(st3["shell"]) != "bash" || !hasRun3 || strings.TrimSpace(code3) != "bash scripts/check_test_pyramid.sh" {
		return fmt.Errorf("%s step #3 must run 'bash scripts/check_test_pyramid.sh' via bash, got %q", where, code3)
	}
	if err := stepEnvAbsent(st3, where+" design-gate"); err != nil {
		return err
	}

	// 5. S-266 特征化运行器（唯一允许的 run_s266_specialized.sh 调用模式）。
	st4 := j.steps[4]
	code4, hasRun4 := stepRunCode(st4)
	if strOrEmpty(st4["shell"]) != "bash" || !hasRun4 || strings.TrimSpace(code4) != "bash scripts/"+specializedRunnerScriptName+" characterize" {
		return fmt.Errorf("%s step #4 must run 'bash scripts/run_s266_specialized.sh characterize' via bash, got %q", where, code4)
	}
	if envVal, hasEnv := st4["env"]; hasEnv && envVal != nil {
		envMap := mapOrNil(envVal)
		if envMap == nil || len(envMap) > 1 {
			return fmt.Errorf("%s characterize step env may only contain S266_LOG_DIR", where)
		}
		if logDirVal, ok := envMap["S266_LOG_DIR"]; ok {
			ld := strOrEmpty(logDirVal)
			if !validRelativeLogDir(ld) {
				return fmt.Errorf("%s S266_LOG_DIR must be a clean relative path inside repo, got %q", where, ld)
			}
		}
	}
	return nil
}

func validRelativeLogDir(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") || strings.Contains(p, ":") {
		return false
	}
	norm := strings.ReplaceAll(p, "\\", "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func extractShellFuncBody(src, name string) (string, error) {
	startPat := name + "() {"
	idx := strings.Index(src, startPat)
	if idx < 0 {
		return "", fmt.Errorf("shell function %s not found", name)
	}
	rest := src[idx+len(startPat):]
	endIdx := strings.Index(rest, "\n}\n")
	if endIdx < 0 {
		return "", fmt.Errorf("shell function %s closing brace not found at column 0", name)
	}
	return rest[:endIdx], nil
}

func validateRunnerScript(src string) error {
	codeOnly := stripCommentLines(src, "")
	if strings.Contains(codeOnly, "|| true") || strings.Contains(codeOnly, "continue-on-error") {
		return fmt.Errorf("run_s266_specialized.sh code must not contain '|| true' or continue-on-error")
	}
	timeoutRe := regexp.MustCompile(`-timeout[ =]+([^ \t\n"']+)`)
	for _, m := range timeoutRe.FindAllStringSubmatch(codeOnly, -1) {
		if m[1] != "60s" {
			return fmt.Errorf("run_s266_specialized.sh timeout must stay 60s (no timeout increase), found -timeout %s", m[1])
		}
	}
	if !strings.Contains(codeOnly, "-timeout 60s") {
		return fmt.Errorf("run_s266_specialized.sh must pass -timeout 60s explicitly")
	}

	charBody, err := extractShellFuncBody(codeOnly, "run_characterize")
	if err != nil {
		return err
	}
	hypBody, err := extractShellFuncBody(codeOnly, "run_hypothesis")
	if err != nil {
		return err
	}
	charCode := charBody
	hypCode := hypBody

	commonReq := []string{"go test", "-p 1", "-count=1", "-timeout 60s", "-tags prototype", "./prototype/", `if [ "$status" -ne 0 ]; then`}
	charReq := append(append([]string{}, commonReq...),
		"GOALOS_S266_CHARACTERIZATION=1",
		`GOALOS_S266_SPIKE=""`,
		`-run '^TestWinLogonS266Characterization$'`,
		"s266verify -mode characterize",
	)
	hypReq := append(append([]string{}, commonReq...),
		"GOALOS_S266_SPIKE=1",
		`GOALOS_S266_CHARACTERIZATION=""`,
		`-run '^TestWinLogonZeroPrivilege$'`,
		"s266verify -mode hypothesis",
	)
	for _, req := range charReq {
		if !strings.Contains(charCode, req) {
			return fmt.Errorf("run_characterize missing required invariant %q", req)
		}
	}
	for _, req := range hypReq {
		if !strings.Contains(hypCode, req) {
			return fmt.Errorf("run_hypothesis missing required invariant %q (hypothesis mode retained for explicit local/future use)", req)
		}
	}
	// Characterize function must never opt into strict hypothesis test, nor vice versa.
	if strings.Contains(charCode, "GOALOS_S266_SPIKE=1") || strings.Contains(charCode, "TestWinLogonZeroPrivilege") {
		return fmt.Errorf("run_characterize must never set GOALOS_S266_SPIKE=1 or reference TestWinLogonZeroPrivilege")
	}
	if strings.Contains(hypCode, "TestWinLogonS266Characterization") {
		return fmt.Errorf("run_hypothesis must never reference TestWinLogonS266Characterization")
	}
	return nil
}
