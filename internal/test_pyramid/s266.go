package test_pyramid

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	// ErrnoProcNotFound 是 Windows ERROR_PROC_NOT_FOUND(127) 数字错误码。
	// 历史裁决（2026-09-07 S-266-04 存证）证明非管理员嵌套 CreateProcessWithLogonW 在部分上下文返回 127，
	// 语义是「本上下文已知不可用」，绝不是零特权能力成功。
	ErrnoProcNotFound = 127

	S266OutcomeAvailable   = "available"
	S266OutcomeUnavailable = "unavailable"

	S266HypothesisSupported = "SUPPORTED_IN_THIS_CONTEXT"
	S266HypothesisRefuted   = "REFUTED_IN_THIS_CONTEXT"
)

// S266Classification 是嵌套 CreateProcessWithLogonW 特征化分类结果。
type S266Classification struct {
	Outcome    string
	Errno      int
	Hypothesis string
	Reason     string
}

// ChildEvidence 是受限子进程写入 marker 文件的严格结构化证据。
type ChildEvidence struct {
	Elevated         string
	ElevatedQueryErr string
	NestedOK         string
	Flags1Errno      string
	Flags0Errno      string
}

func isChildEvidenceKey(key string) bool {
	switch key {
	case "ELEVATED", "ELEVATED_QUERY_ERR", "NESTED_OK", "NESTED_FLAGS1_ERRNO", "NESTED_FLAGS0_ERRNO":
		return true
	}
	return false
}

// ParseChildEvidence 解析子进程 marker 文件（严格 KEY=VALUE：未知键/重复键/缺关键键/坏行均报错）。
// TokenElevation 查询失败时文件含 ELEVATED_QUERY_ERR 而非 ELEVATED——此时 Elevated 为空，
// 调用方 B 硬断言（必须 Elevated == "0"）仍必红，绝不会把取证失败当作非管理员实锤。
func ParseChildEvidence(data string) (ChildEvidence, error) {
	var ev ChildEvidence
	seen := map[string]bool{}
	for _, raw := range strings.Split(data, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			return ChildEvidence{}, fmt.Errorf("malformed evidence line %q (expected KEY=VALUE)", line)
		}
		key, val := line[:idx], line[idx+1:]
		if !isChildEvidenceKey(key) {
			return ChildEvidence{}, fmt.Errorf("unexpected evidence key %q", key)
		}
		if seen[key] {
			return ChildEvidence{}, fmt.Errorf("duplicate evidence key %q", key)
		}
		if val == "" {
			return ChildEvidence{}, fmt.Errorf("empty evidence value for key %q", key)
		}
		seen[key] = true
		switch key {
		case "ELEVATED":
			ev.Elevated = val
		case "ELEVATED_QUERY_ERR":
			ev.ElevatedQueryErr = val
		case "NESTED_OK":
			ev.NestedOK = val
		case "NESTED_FLAGS1_ERRNO":
			ev.Flags1Errno = val
		case "NESTED_FLAGS0_ERRNO":
			ev.Flags0Errno = val
		}
	}
	if (ev.Elevated == "") == (ev.ElevatedQueryErr == "") {
		return ChildEvidence{}, fmt.Errorf("evidence must contain exactly one of ELEVATED or ELEVATED_QUERY_ERR")
	}
	if ev.Elevated != "" {
		if _, err := parseCanonicalUint32(ev.Elevated); err != nil {
			return ChildEvidence{}, fmt.Errorf("ELEVATED must be numeric: %w", err)
		}
	} else if _, err := parseCanonicalUint32(ev.ElevatedQueryErr); err != nil {
		return ChildEvidence{}, fmt.Errorf("ELEVATED_QUERY_ERR must be numeric: %w", err)
	}
	if ev.NestedOK == "" || ev.Flags1Errno == "" || ev.Flags0Errno == "" {
		return ChildEvidence{}, fmt.Errorf("evidence missing NESTED_OK or NESTED_FLAGS*_ERRNO fields")
	}
	if ev.NestedOK != "0" && ev.NestedOK != "1" {
		return ChildEvidence{}, fmt.Errorf("NESTED_OK must be 0 or 1, got %q", ev.NestedOK)
	}
	return ev, nil
}

func parseCanonicalUint32(s string) (uint32, error) {
	if !canonicalNum.MatchString(s) {
		return 0, fmt.Errorf("non-numeric errno %q (must be decimal digits, not locale text)", s)
	}
	if len(s) > 1 && s[0] == '0' {
		return 0, fmt.Errorf("non-canonical leading-zero errno %q", s)
	}
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("errno out of uint32 range %q: %w", s, err)
	}
	return uint32(n), nil
}

// ClassifyS266Nested 将两次嵌套调用的数字 errno 分类为 honest 结果：
//   - available：flags=1 成功（f1=0, f0=NA）或 flags=0 不载蜂巢成功（f0=0）——本上下文嵌套能力可用。
//   - unavailable（仅当两形态均返回数字 127）：已知不可用 errno=127——绝不等于零特权成功。
//   - 其余一切 errno（5/1326/1385 等）、混合 errno（如 127+5）、缺失/非数字标记、标记自相矛盾：返回 error（fail-closed）。
func ClassifyS266Nested(flags1, flags0 string) (S266Classification, error) {
	f1, err := parseCanonicalUint32(flags1)
	if err != nil {
		return S266Classification{}, fmt.Errorf("flags1 errno invalid: %w", err)
	}
	if f1 == 0 {
		if flags0 != "NA" {
			return S266Classification{}, fmt.Errorf("flags1 succeeded (errno=0) but flags0 marker is %q (expected NA — flags0 not attempted)", flags0)
		}
		return S266Classification{
			Outcome:    S266OutcomeAvailable,
			Errno:      0,
			Hypothesis: S266HypothesisSupported,
			Reason:     "nested CreateProcessWithLogonW succeeded from non-elevated token with LOGON_WITH_PROFILE (flags=1, errno=0)",
		}, nil
	}

	if flags0 == "NA" {
		return S266Classification{}, fmt.Errorf("flags1 failed with errno=%d but flags0 fallback was not attempted (NA)", f1)
	}
	f0, err := parseCanonicalUint32(flags0)
	if err != nil {
		return S266Classification{}, fmt.Errorf("flags0 errno invalid: %w", err)
	}
	if f0 == 0 {
		return S266Classification{
			Outcome:    S266OutcomeAvailable,
			Errno:      0,
			Hypothesis: S266HypothesisSupported,
			Reason:     fmt.Sprintf("nested CreateProcessWithLogonW succeeded with flags=0 (no profile hive) after flags=1 failed with errno=%d", f1),
		}, nil
	}
	if f1 == ErrnoProcNotFound && f0 == ErrnoProcNotFound {
		return S266Classification{
			Outcome:    S266OutcomeUnavailable,
			Errno:      ErrnoProcNotFound,
			Hypothesis: S266HypothesisRefuted,
			Reason:     "both nested forms (flags=1 and flags=0) failed with numeric errno=127 (ERROR_PROC_NOT_FOUND): known-unavailable in this context, NOT zero-privilege capability",
		}, nil
	}
	return S266Classification{}, fmt.Errorf("unknown or non-uniform nested errno pair flags1=%d flags0=%d: fail closed (only available or uniform 127 are classified)", f1, f0)
}
