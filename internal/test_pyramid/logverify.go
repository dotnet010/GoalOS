package test_pyramid

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var pkgOKRe = regexp.MustCompile(`^ok\s+github\.com/goalos/goalos/prototype\s+([0-9]+(?:\.[0-9]+)?)s$`)

type parsedGoTestLog struct {
	runs        []string
	passes      []string
	markers     map[string][]string
	anySkip     bool
	anyFail     bool
	badLines    []string
	pkgOKSecs   []float64
	malformedMk []string
}

func parseGoTestLog(data []byte) parsedGoTestLog {
	res := parsedGoTestLog{markers: make(map[string][]string)}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSuffix(raw, "\r")
		switch {
		case strings.HasPrefix(line, "=== RUN   "):
			name := strings.TrimPrefix(line, "=== RUN   ")
			if !strings.Contains(name, "/") && !strings.Contains(name, " ") {
				res.runs = append(res.runs, name)
			}
		case strings.HasPrefix(line, "--- PASS: "):
			name := strings.TrimPrefix(line, "--- PASS: ")
			if idx := strings.IndexByte(name, ' '); idx > 0 {
				res.passes = append(res.passes, name[:idx])
			}
		case strings.HasPrefix(line, "--- FAIL: "):
			res.anyFail = true
		case strings.HasPrefix(line, "--- SKIP: "):
			res.anySkip = true
		case strings.HasPrefix(line, "S266_"):
			eq := strings.IndexByte(line, '=')
			if eq <= len("S266_") {
				res.malformedMk = append(res.malformedMk, line)
			} else {
				key := line[:eq]
				if !validMarkerKey(key) {
					res.malformedMk = append(res.malformedMk, line)
				} else {
					res.markers[key] = append(res.markers[key], line[eq+1:])
				}
			}
		}
		// 任意层级（含缩进子测试/日志）出现 SKIP/FAIL 证据或 panic 均使零 SKIP/严格专项核验失败。
		if strings.Contains(line, "--- SKIP:") {
			res.anySkip = true
		}
		if strings.Contains(line, "--- FAIL:") {
			res.anyFail = true
		}
		if strings.HasPrefix(line, "FAIL") || strings.Contains(line, "panic:") {
			res.badLines = append(res.badLines, line)
		}
		if m := pkgOKRe.FindStringSubmatch(line); m != nil {
			secs, err := strconv.ParseFloat(m[1], 64)
			if err != nil {
				res.badLines = append(res.badLines, "unparseable duration: "+line)
			} else {
				res.pkgOKSecs = append(res.pkgOKSecs, secs)
			}
		}
	}
	return res
}

func validMarkerKey(key string) bool {
	if !strings.HasPrefix(key, "S266_") || len(key) <= 5 {
		return false
	}
	for _, r := range key[5:] {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			continue
		}
		return false
	}
	return true
}

func singleMarker(m map[string][]string, key string) (string, error) {
	vals := m[key]
	if len(vals) != 1 {
		return "", fmt.Errorf("marker %s must appear exactly once at column 0 (found %d times)", key, len(vals))
	}
	return vals[0], nil
}

func exactNameSet(got []string, want []string) error {
	gotSet := make(map[string]bool, len(got))
	for _, n := range got {
		if gotSet[n] {
			return fmt.Errorf("duplicate top-level occurrence of test %s", n)
		}
		gotSet[n] = true
	}
	wantSet := make(map[string]bool, len(want))
	for _, n := range want {
		wantSet[n] = true
	}
	var missing, extra []string
	for n := range wantSet {
		if !gotSet[n] {
			missing = append(missing, n)
		}
	}
	for n := range gotSet {
		if !wantSet[n] {
			extra = append(extra, n)
		}
	}
	if len(missing) > 0 || len(extra) > 0 {
		sort.Strings(missing)
		sort.Strings(extra)
		return fmt.Errorf("test set mismatch: missing=%v unexpected=%v", missing, extra)
	}
	return nil
}

func checkCleanTestLog(l parsedGoTestLog, wantOKCount int) error {
	if l.anySkip {
		return fmt.Errorf("log contains --- SKIP: (SKIP masquerading or unexcluded specialized test is forbidden in this lane)")
	}
	if l.anyFail {
		return fmt.Errorf("log contains --- FAIL marker")
	}
	if len(l.badLines) > 0 {
		return fmt.Errorf("log contains FAIL/panic/error lines: %v", l.badLines[:min(3, len(l.badLines))])
	}
	if len(l.malformedMk) > 0 {
		return fmt.Errorf("log contains malformed S266_ marker lines: %v", l.malformedMk[:min(3, len(l.malformedMk))])
	}
	if len(l.pkgOKSecs) != wantOKCount {
		return fmt.Errorf("expected %d package ok line(s) for prototype, found %d", wantOKCount, len(l.pkgOKSecs))
	}
	return nil
}

// VerifyRoutinePrototypeLog 核验 windows-daily 例行完整 prototype 单次运行日志：
// 零 SKIP/FAIL/panic、无包超时超支（<=30.0s 原预算不变）、实际运行的测试集与 PASS 集精确等于
// 注册表中全部适用该 GOOS 的非 specialized 测试（既不允许 specialized 混入，也不允许非 specialized 被静默漏跑）。
func VerifyRoutinePrototypeLog(reg *Registry, goos string, data []byte) error {
	l := parseGoTestLog(data)
	if err := checkCleanTestLog(l, 1); err != nil {
		return err
	}
	if l.pkgOKSecs[0] < 0 || l.pkgOKSecs[0] > 30.0 {
		return fmt.Errorf("routine prototype package duration %.3fs exceeds 30.0s budget", l.pkgOKSecs[0])
	}
	want, err := ExpectedRoutineTests(reg, goos)
	if err != nil {
		return err
	}
	if err := exactNameSet(l.runs, want); err != nil {
		return fmt.Errorf("routine === RUN set mismatch: %w", err)
	}
	if err := exactNameSet(l.passes, want); err != nil {
		return fmt.Errorf("routine --- PASS set mismatch: %w", err)
	}
	return nil
}

// VerifyS266CharacterizationLog 核验 S-266 专项特征化日志：
// 只运行了 TestWinLogonS266Characterization 且实际 PASS、零 SKIP；A（管理员基线）与 B（ELEVATED=0）标记在；
// 数字 errno 标记与 S266_OUTCOME/S266_ERRNO/S266_HYPOTHESIS_ZERO_PRIVILEGE 完全一致且可分类。
// 返回分类结果——unavailable(errno=127) 仅代表「本上下文特征化为已知不可用」，绝不代表零特权可用。
func VerifyS266CharacterizationLog(data []byte) (S266Classification, error) {
	l := parseGoTestLog(data)
	if err := checkCleanTestLog(l, 1); err != nil {
		return S266Classification{}, err
	}
	only := []string{"TestWinLogonS266Characterization"}
	if err := exactNameSet(l.runs, only); err != nil {
		return S266Classification{}, fmt.Errorf("characterization must run ONLY TestWinLogonS266Characterization: %w", err)
	}
	if err := exactNameSet(l.passes, only); err != nil {
		return S266Classification{}, fmt.Errorf("characterization must have explicit PASS for TestWinLogonS266Characterization: %w", err)
	}

	aAdmin, err := singleMarker(l.markers, "S266_A_ADMIN")
	if err != nil || aAdmin != "PASS" {
		return S266Classification{}, fmt.Errorf("hard assertion A evidence invalid (S266_A_ADMIN=%q err=%v)", aAdmin, err)
	}
	bElev, err := singleMarker(l.markers, "S266_B_ELEVATED")
	if err != nil || bElev != "0" {
		return S266Classification{}, fmt.Errorf("hard assertion B evidence invalid (S266_B_ELEVATED=%q err=%v)", bElev, err)
	}
	nestedOK, err := singleMarker(l.markers, "S266_NESTED_OK")
	if err != nil {
		return S266Classification{}, err
	}
	f1, err := singleMarker(l.markers, "S266_FLAGS1_ERRNO")
	if err != nil {
		return S266Classification{}, err
	}
	f0, err := singleMarker(l.markers, "S266_FLAGS0_ERRNO")
	if err != nil {
		return S266Classification{}, err
	}
	outcome, err := singleMarker(l.markers, "S266_OUTCOME")
	if err != nil {
		return S266Classification{}, err
	}
	hyp, err := singleMarker(l.markers, "S266_HYPOTHESIS_ZERO_PRIVILEGE")
	if err != nil {
		return S266Classification{}, err
	}

	class, err := ClassifyS266Nested(f1, f0)
	if err != nil {
		return S266Classification{}, fmt.Errorf("numeric errno cross-check failed (unknown/unclassified result): %w", err)
	}
	if outcome != class.Outcome {
		return S266Classification{}, fmt.Errorf("S266_OUTCOME=%q contradicts numeric errno classification %q", outcome, class.Outcome)
	}
	if hyp != class.Hypothesis {
		return S266Classification{}, fmt.Errorf("S266_HYPOTHESIS_ZERO_PRIVILEGE=%q contradicts classification %q", hyp, class.Hypothesis)
	}
	if class.Outcome == S266OutcomeAvailable {
		if nestedOK != "1" {
			return S266Classification{}, fmt.Errorf("available outcome requires NESTED_OK=1, got %q", nestedOK)
		}
		if len(l.markers["S266_ERRNO"]) != 0 {
			return S266Classification{}, fmt.Errorf("available outcome must not emit S266_ERRNO")
		}
		return class, nil
	}

	if class.Outcome == S266OutcomeUnavailable {
		if class.Errno != ErrnoProcNotFound {
			return S266Classification{}, fmt.Errorf("unavailable outcome only defined for errno=127, got %d", class.Errno)
		}
		errnoMarker, err := singleMarker(l.markers, "S266_ERRNO")
		if err != nil || errnoMarker != "127" {
			return S266Classification{}, fmt.Errorf("unavailable outcome requires explicit S266_ERRNO=127 marker (got %q err=%v)", errnoMarker, err)
		}
		if nestedOK != "0" {
			return S266Classification{}, fmt.Errorf("unavailable outcome requires NESTED_OK=0, got %q", nestedOK)
		}
		return class, nil
	}
	return S266Classification{}, fmt.Errorf("unhandled classification outcome %q (fail-closed)", class.Outcome)
}

// VerifyS266HypothesisLog 严格核验原零特权假设测试 TestWinLogonZeroPrivilege 的复核运行：
// 只有真实 PASS（A/B/C 全部硬断言绿、数字 errno 证实嵌套成功、零 SKIP）才通过；
// 127、SKIP、缺失标记、伪造 PASS 但 errno 非成功均 fail-closed。
func VerifyS266HypothesisLog(data []byte) error {
	l := parseGoTestLog(data)
	if err := checkCleanTestLog(l, 1); err != nil {
		return err
	}
	only := []string{"TestWinLogonZeroPrivilege"}
	if err := exactNameSet(l.runs, only); err != nil {
		return fmt.Errorf("hypothesis check must run ONLY TestWinLogonZeroPrivilege: %w", err)
	}
	if err := exactNameSet(l.passes, only); err != nil {
		return fmt.Errorf("hypothesis check requires explicit --- PASS: TestWinLogonZeroPrivilege: %w", err)
	}
	if len(l.markers["S266_OUTCOME"]) != 0 {
		return fmt.Errorf("strict hypothesis log must not contain S266_OUTCOME (characterization marker must not leak into hypothesis verdict)")
	}
	aAdmin, err := singleMarker(l.markers, "S266_A_ADMIN")
	if err != nil || aAdmin != "PASS" {
		return fmt.Errorf("hypothesis A hard assertion evidence invalid")
	}
	bElev, err := singleMarker(l.markers, "S266_B_ELEVATED")
	if err != nil || bElev != "0" {
		return fmt.Errorf("hypothesis B hard assertion evidence invalid")
	}
	nestedOK, err := singleMarker(l.markers, "S266_NESTED_OK")
	if err != nil || nestedOK != "1" {
		return fmt.Errorf("hypothesis C requires NESTED_OK=1")
	}
	hyp, err := singleMarker(l.markers, "S266_HYPOTHESIS_ZERO_PRIVILEGE")
	if err != nil || hyp != S266HypothesisSupported {
		return fmt.Errorf("hypothesis S266_HYPOTHESIS_ZERO_PRIVILEGE marker invalid")
	}
	f1, err := singleMarker(l.markers, "S266_FLAGS1_ERRNO")
	if err != nil {
		return err
	}
	f0, err := singleMarker(l.markers, "S266_FLAGS0_ERRNO")
	if err != nil {
		return err
	}
	class, err := ClassifyS266Nested(f1, f0)
	if err != nil || class.Outcome != S266OutcomeAvailable {
		return fmt.Errorf("hypothesis numeric errno cross-check failed (errno does not prove nested success): err=%v class=%+v", err, class)
	}
	return nil
}
