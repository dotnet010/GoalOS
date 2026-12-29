package test_pyramid

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestS266OutcomeParser_AvailableFormsClassifiedAsAvailable(t *testing.T) {
	cases := []struct {
		name   string
		f1, f0 string
	}{
		{"flags1_profile_success", "0", "NA"},
		{"flags0_no_profile_success_after_flags1_err", "5", "0"},
		{"flags0_success_after_127_flags1", "127", "0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := ClassifyS266Nested(tc.f1, tc.f0)
			if err != nil {
				t.Fatalf("ClassifyS266Nested(%q, %q) err=%v", tc.f1, tc.f0, err)
			}
			if c.Outcome != S266OutcomeAvailable || c.Errno != 0 || c.Hypothesis != S266HypothesisSupported {
				t.Fatalf("unexpected classification: %+v", c)
			}
			if c.Reason == "" {
				t.Fatal("classification must carry human-readable reason")
			}
		})
	}
}

func TestS266OutcomeParser_KnownUnavailable127NotZeroPrivilegeSuccess(t *testing.T) {
	c, err := ClassifyS266Nested("127", "127")
	if err != nil {
		t.Fatalf("127,127 must be classified (not an unknown error): %v", err)
	}
	if c.Outcome != S266OutcomeUnavailable || c.Errno != 127 {
		t.Fatalf("expected unavailable errno=127, got %+v", c)
	}
	if c.Hypothesis != S266HypothesisRefuted {
		t.Fatalf("127 must refute zero-privilege hypothesis in this context, got %q", c.Hypothesis)
	}
	if !strings.Contains(c.Reason, "127") {
		t.Fatalf("reason must cite numeric errno 127: %q", c.Reason)
	}
}

func TestS266OutcomeParser_UnknownMixedAndMalformedErrnosFailClosed(t *testing.T) {
	cases := []struct {
		name   string
		f1, f0 string
	}{
		{"access_denied_5_both", "5", "5"},
		{"mixed_127_and_5", "127", "5"},
		{"mixed_5_and_127", "5", "127"},
		{"logon_failure_1326", "1326", "1326"},
		{"logon_type_1385", "1385", "1385"},
		{"zero_errno_zero_code", "0", "0"},
		{"flags1_zero_flags0_attempted", "0", "127"},
		{"flags1_failed_but_flags0_na", "1", "NA"},
		{"no_creds_none_errno", "NONE", "NA"},
		{"empty_strings", "", ""},
		{"locale_text_not_numeric", "The system cannot find the file specified.", "127"},
		{"negative_errno", "-1", "127"},
		{"hex_errno_rejected", "0x7f", "0x7f"},
		{"float_errno_rejected", "127.0", "127"},
		{"space_padded_errno", " 127", "127"},
		{"uint32_overflow_errno", "4294967296", "127"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := ClassifyS266Nested(tc.f1, tc.f0)
			if err == nil {
				t.Fatalf("ClassifyS266Nested(%q, %q) unexpectedly succeeded: %+v", tc.f1, tc.f0, c)
			}
		})
	}
}

func TestChildEvidenceParser_StrictKeysAndTokenEvidence(t *testing.T) {
	valid := "ELEVATED=0\r\nNESTED_OK=0\r\nNESTED_FLAGS1_ERRNO=127\r\nNESTED_FLAGS0_ERRNO=127\r\n"
	ev, err := ParseChildEvidence(valid)
	if err != nil {
		t.Fatalf("valid evidence parse failed: %v", err)
	}
	if ev.Elevated != "0" || ev.NestedOK != "0" || ev.Flags1Errno != "127" || ev.Flags0Errno != "127" {
		t.Fatalf("parsed fields mismatch: %+v", ev)
	}

	// Token query failure is parsed cleanly but Elevated is empty so B hard assertion fails.
	// Structural parser accepts NESTED_OK/Nested errno fields; cross-field numeric consistency is checked by ClassifyS266Nested.
	ev2, err := ParseChildEvidence("ELEVATED_QUERY_ERR=5\nNESTED_OK=0\nNESTED_FLAGS1_ERRNO=127\nNESTED_FLAGS0_ERRNO=127\n")
	if err != nil {
		t.Fatalf("query-err evidence should parse structurally: %v", err)
	}
	if ev2.Elevated == "0" || ev2.ElevatedQueryErr != "5" {
		t.Fatalf("query error must not masquerade as ELEVATED=0: %+v", ev2)
	}

	badInputs := map[string]string{
		"missing_token_line":   "NESTED_OK=0\nNESTED_FLAGS1_ERRNO=127\nNESTED_FLAGS0_ERRNO=127\n",
		"missing_nested_ok":    "ELEVATED=0\nNESTED_FLAGS1_ERRNO=127\nNESTED_FLAGS0_ERRNO=127\n",
		"missing_flags1_errno": "ELEVATED=0\nNESTED_OK=0\nNESTED_FLAGS0_ERRNO=127\n",
		"missing_flags0_errno": "ELEVATED=0\nNESTED_OK=0\nNESTED_FLAGS1_ERRNO=127\n",
		"duplicate_elevated":   "ELEVATED=0\nELEVATED=0\nNESTED_OK=0\nNESTED_FLAGS1_ERRNO=0\nNESTED_FLAGS0_ERRNO=NA\n",
		"unknown_key":          "ELEVATED=0\nNESTED_OK=1\nNESTED_FLAGS1_ERRNO=0\nNESTED_FLAGS0_ERRNO=NA\nEXTRA=1\n",
		"line_without_equals":  "ELEVATED=0\njunkline\nNESTED_OK=0\nNESTED_FLAGS1_ERRNO=0\nNESTED_FLAGS0_ERRNO=NA\n",
		"empty_file":           "",
	}
	for name, in := range badInputs {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseChildEvidence(in); err == nil {
				t.Fatalf("ParseChildEvidence(%q) must fail closed", name)
			}
		})
	}

	// Elevated token value 1 parses, but B hard-assertion value check must distinguish it.
	evAdmin, err := ParseChildEvidence("ELEVATED=1\nNESTED_OK=1\nNESTED_FLAGS1_ERRNO=0\nNESTED_FLAGS0_ERRNO=NA\n")
	if err != nil {
		t.Fatalf("elevated token evidence parses structurally: %v", err)
	}
	if evAdmin.Elevated == "0" {
		t.Fatal("ELEVATED=1 must not equal 0 for B assertion")
	}
}

func characterizationFixtureLog(nestedOK, f1, f0, outcome, errnoLine, hyp string) string {
	var b strings.Builder
	b.WriteString("=== RUN   TestWinLogonS266Characterization\n")
	b.WriteString("    winlogon_windows_test.go:100: S266_OUTCOME=spoof_indented_log_line\n")
	b.WriteString("S266_A_ADMIN=PASS\nS266_B_ELEVATED=0\n")
	b.WriteString("S266_NESTED_OK=" + nestedOK + "\n")
	b.WriteString("S266_FLAGS1_ERRNO=" + f1 + "\n")
	b.WriteString("S266_FLAGS0_ERRNO=" + f0 + "\n")
	if outcome != "" {
		b.WriteString("S266_OUTCOME=" + outcome + "\n")
	}
	if errnoLine != "" {
		b.WriteString(errnoLine + "\n")
	}
	if hyp != "" {
		b.WriteString("S266_HYPOTHESIS_ZERO_PRIVILEGE=" + hyp + "\n")
	}
	b.WriteString("--- PASS: TestWinLogonS266Characterization (3.12s)\n")
	b.WriteString("ok  \tgithub.com/goalos/goalos/prototype\t4.567s\n")
	return b.String()
}

func TestS266LogVerifier_CharacterizationValidOutcomesAccepted(t *testing.T) {
	availLog := characterizationFixtureLog("1", "0", "NA", "available", "", S266HypothesisSupported)
	c, err := VerifyS266CharacterizationLog([]byte(availLog))
	if err != nil {
		t.Fatalf("available characterization log rejected: %v", err)
	}
	if c.Outcome != S266OutcomeAvailable || c.Hypothesis != S266HypothesisSupported {
		t.Fatalf("wrong available class: %+v", c)
	}

	unavailLog := characterizationFixtureLog("0", "127", "127", "unavailable", "S266_ERRNO=127", S266HypothesisRefuted)
	c2, err := VerifyS266CharacterizationLog([]byte(unavailLog))
	if err != nil {
		t.Fatalf("known-127 characterization log rejected: %v", err)
	}
	if c2.Outcome != S266OutcomeUnavailable || c2.Errno != 127 || c2.Hypothesis != S266HypothesisRefuted {
		t.Fatalf("wrong unavailable class: %+v", c2)
	}
}

func TestS266LogVerifier_CharacterizationForgedSkipMissingUnknownRejected(t *testing.T) {
	base := characterizationFixtureLog("1", "0", "NA", "available", "", S266HypothesisSupported)
	unavailBase := characterizationFixtureLog("0", "127", "127", "unavailable", "S266_ERRNO=127", S266HypothesisRefuted)

	cases := []struct {
		name string
		log  string
	}{
		{"skip_even_with_forged_markers", strings.Replace(base, "--- PASS: TestWinLogonS266Characterization (3.12s)", "--- SKIP: TestWinLogonS266Characterization (0.00s)", 1)},
		{"skip_without_pass", strings.Replace(base, "--- PASS: TestWinLogonS266Characterization (3.12s)", "--- SKIP: TestWinLogonS266Characterization (0.00s)\nFAIL", 1)},
		{"missing_pass_marker", strings.Replace(base, "--- PASS: TestWinLogonS266Characterization (3.12s)\n", "", 1)},
		{"other_test_ran_alongside", base + "=== RUN   TestWinLogonZeroPrivilege\n--- PASS: TestWinLogonZeroPrivilege (2.0s)\n"},
		{"strict_test_passed_in_char_lane", base + "--- PASS: TestWinLogonZeroPrivilege (2.0s)\n"},
		{"fail_line_present", base + "--- FAIL: TestOther (0.01s)\nFAIL\n"},
		{"panic_present", strings.Replace(base, "--- PASS: TestWinLogonS266Characterization (3.12s)", "panic: boom\n--- PASS: TestWinLogonS266Characterization (3.12s)", 1)},
		{"package_fail_line", strings.Replace(base, "ok  \tgithub.com/goalos/goalos/prototype\t4.567s", "FAIL\tgithub.com/goalos/goalos/prototype\t4.567s", 1)},
		{"missing_package_ok", strings.Replace(base, "ok  \tgithub.com/goalos/goalos/prototype\t4.567s\n", "", 1)},
		{"missing_outcome_marker", characterizationFixtureLog("1", "0", "NA", "", "", S266HypothesisSupported)},
		{"duplicate_outcome_marker", strings.Replace(base, "S266_OUTCOME=available\n", "S266_OUTCOME=available\nS266_OUTCOME=available\n", 1)},
		{"unavailable_without_errno127_marker", strings.Replace(unavailBase, "S266_ERRNO=127\n", "", 1)},
		{"unavailable_with_wrong_errno_marker", strings.Replace(unavailBase, "S266_ERRNO=127", "S266_ERRNO=5", 1)},
		{"available_outcome_despite_127_errnos", characterizationFixtureLog("0", "127", "127", "available", "", S266HypothesisSupported)},
		{"unavailable_outcome_despite_zero_errno", characterizationFixtureLog("1", "0", "NA", "unavailable", "S266_ERRNO=127", S266HypothesisRefuted)},
		{"unknown_errno_5_with_unavailable_label", characterizationFixtureLog("0", "5", "5", "unavailable", "S266_ERRNO=5", S266HypothesisRefuted)},
		{"unknown_errno_127_5_mixed_with_unavailable_label", characterizationFixtureLog("0", "127", "5", "unavailable", "S266_ERRNO=127", S266HypothesisRefuted)},
		{"missing_a_admin_marker", strings.Replace(base, "S266_A_ADMIN=PASS\n", "", 1)},
		{"a_admin_not_pass", strings.Replace(base, "S266_A_ADMIN=PASS", "S266_A_ADMIN=FAIL", 1)},
		{"missing_b_elevated_zero", strings.Replace(base, "S266_B_ELEVATED=0\n", "", 1)},
		{"b_elevated_is_one", strings.Replace(base, "S266_B_ELEVATED=0", "S266_B_ELEVATED=1", 1)},
		{"hypothesis_supported_paired_with_127", strings.Replace(unavailBase, "S266_HYPOTHESIS_ZERO_PRIVILEGE="+S266HypothesisRefuted, "S266_HYPOTHESIS_ZERO_PRIVILEGE="+S266HypothesisSupported, 1)},
		{"hypothesis_refuted_paired_with_available", strings.Replace(base, "S266_HYPOTHESIS_ZERO_PRIVILEGE="+S266HypothesisSupported, "S266_HYPOTHESIS_ZERO_PRIVILEGE="+S266HypothesisRefuted, 1)},
		{"outcome_only_in_indented_log_line", strings.Replace(base, "S266_OUTCOME=available\n", "", 1)},
		{"nested_ok_inconsistent_with_errnos", strings.Replace(base, "S266_NESTED_OK=1", "S266_NESTED_OK=0", 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if c, err := VerifyS266CharacterizationLog([]byte(tc.log)); err == nil {
				t.Fatalf("forged/invalid log unexpectedly accepted: %+v", c)
			}
		})
	}
}

func hypothesisFixtureLog() string {
	return strings.Join([]string{
		"=== RUN   TestWinLogonZeroPrivilege",
		"S266_A_ADMIN=PASS",
		"S266_B_ELEVATED=0",
		"S266_NESTED_OK=1",
		"S266_FLAGS1_ERRNO=0",
		"S266_FLAGS0_ERRNO=NA",
		"S266_HYPOTHESIS_ZERO_PRIVILEGE=" + S266HypothesisSupported,
		"--- PASS: TestWinLogonZeroPrivilege (4.00s)",
		"ok  \tgithub.com/goalos/goalos/prototype\t5.00s",
		"",
	}, "\n")
}

func TestS266LogVerifier_OriginalHypothesisStrictlySeparate(t *testing.T) {
	if err := VerifyS266HypothesisLog([]byte(hypothesisFixtureLog())); err != nil {
		t.Fatalf("valid strict hypothesis log rejected: %v", err)
	}

	// Realistic strict failure on 127: even a forged --- PASS must be caught by numeric errno cross-check.
	badCases := map[string]string{
		"skip_hypothesis": strings.Replace(hypothesisFixtureLog(), "--- PASS: TestWinLogonZeroPrivilege (4.00s)", "--- SKIP: TestWinLogonZeroPrivilege (0.00s)", 1),
		"forged_pass_with_127": strings.NewReplacer(
			"S266_NESTED_OK=1", "S266_NESTED_OK=0",
			"S266_FLAGS1_ERRNO=0", "S266_FLAGS1_ERRNO=127",
			"S266_FLAGS0_ERRNO=NA", "S266_FLAGS0_ERRNO=127",
			"S266_HYPOTHESIS_ZERO_PRIVILEGE="+S266HypothesisSupported, "S266_HYPOTHESIS_ZERO_PRIVILEGE="+S266HypothesisRefuted,
		).Replace(hypothesisFixtureLog()),
		"missing_a_marker":                    strings.Replace(hypothesisFixtureLog(), "S266_A_ADMIN=PASS\n", "", 1),
		"missing_b_marker":                    strings.Replace(hypothesisFixtureLog(), "S266_B_ELEVATED=0\n", "", 1),
		"char_test_ran_too":                   hypothesisFixtureLog() + "=== RUN   TestWinLogonS266Characterization\n--- PASS: TestWinLogonS266Characterization (1.0s)\n",
		"char_outcome_leaked_into_hypothesis": hypothesisFixtureLog() + "S266_OUTCOME=available\n",
	}
	for name, logText := range badCases {
		t.Run(name, func(t *testing.T) {
			if err := VerifyS266HypothesisLog([]byte(logText)); err == nil {
				t.Fatalf("invalid hypothesis log %s unexpectedly accepted", name)
			}
		})
	}
}

func routineFixtureLog(t *testing.T, names []string, pkgSeconds string) string {
	t.Helper()
	var b strings.Builder
	for _, n := range names {
		b.WriteString("=== RUN   " + n + "\n")
		b.WriteString("--- PASS: " + n + " (0.50s)\n")
	}
	fmt.Fprintf(&b, "ok  \tgithub.com/goalos/goalos/prototype\t%ss\n", pkgSeconds)
	return b.String()
}

func TestRoutinePrototypeLogVerifier_ExactExpectedPassSetAnd30sBudget(t *testing.T) {
	reg, err := LoadRegistry(filepath.Join(realRepoRoot(t), filepath.FromSlash("scripts/test_pyramid_registry.yaml")))
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	expected, err := ExpectedRoutineTests(reg, "windows")
	if err != nil {
		t.Fatalf("ExpectedRoutineTests: %v", err)
	}
	if len(expected) == 0 {
		t.Fatal("expected routine tests must be non-empty")
	}
	for _, specName := range []string{"TestWinLogonZeroPrivilege", "TestWinLogonS266Characterization"} {
		for _, n := range expected {
			if n == specName {
				t.Fatalf("specialized test %s leaked into expected routine set", specName)
			}
		}
	}

	valid := routineFixtureLog(t, expected, "19.25")
	if err := VerifyRoutinePrototypeLog(reg, "windows", []byte(valid)); err != nil {
		t.Fatalf("valid routine log rejected: %v", err)
	}
	atLimit := routineFixtureLog(t, expected, "30.0")
	if err := VerifyRoutinePrototypeLog(reg, "windows", []byte(atLimit)); err != nil {
		t.Fatalf("exact 30.0s boundary must pass (<=30.0 unchanged): %v", err)
	}

	// Red cases.
	over := routineFixtureLog(t, expected, "30.001")
	if err := VerifyRoutinePrototypeLog(reg, "windows", []byte(over)); err == nil {
		t.Fatal("package duration >30s must fail")
	}
	skipped := strings.Replace(valid, "--- PASS: "+expected[0]+" (0.50s)", "--- SKIP: "+expected[0]+" (0.00s)", 1)
	if err := VerifyRoutinePrototypeLog(reg, "windows", []byte(skipped)); err == nil {
		t.Fatal("unexpected SKIP in routine log must fail")
	}
	missing := strings.Replace(valid, "=== RUN   "+expected[0]+"\n--- PASS: "+expected[0]+" (0.50s)\n", "", 1)
	if err := VerifyRoutinePrototypeLog(reg, "windows", []byte(missing)); err == nil {
		t.Fatal("missing expected routine PASS must fail (silent coverage drop)")
	}
	extraSpecial := valid + "=== RUN   TestWinLogonZeroPrivilege\n--- PASS: TestWinLogonZeroPrivilege (1.00s)\n"
	if err := VerifyRoutinePrototypeLog(reg, "windows", []byte(extraSpecial)); err == nil {
		t.Fatal("specialized test running in routine lane must fail")
	}
	dupPass := strings.Replace(valid, "--- PASS: "+expected[0]+" (0.50s)", "--- PASS: "+expected[0]+" (0.50s)\n--- PASS: "+expected[0]+" (0.50s)", 1)
	if err := VerifyRoutinePrototypeLog(reg, "windows", []byte(dupPass)); err == nil {
		t.Fatal("duplicate PASS for same top-level test must fail")
	}
	noPkgOk := strings.Replace(valid, "ok  \tgithub.com/goalos/goalos/prototype\t19.25s\n", "", 1)
	if err := VerifyRoutinePrototypeLog(reg, "windows", []byte(noPkgOk)); err == nil {
		t.Fatal("missing package ok line must fail")
	}
}

func TestS266VerifyCLI_ModesAndExitCodes(t *testing.T) {
	dir := t.TempDir()
	availFile := filepath.Join(dir, "avail.log")
	if err := writeTestFile(availFile, characterizationFixtureLog("1", "0", "NA", "available", "", S266HypothesisSupported)); err != nil {
		t.Fatal(err)
	}
	skipFile := filepath.Join(dir, "skip.log")
	if err := writeTestFile(skipFile, "=== RUN   TestWinLogonS266Characterization\n--- SKIP: TestWinLogonS266Characterization (0.00s)\nPASS\nok  \tgithub.com/goalos/goalos/prototype\t0.5s\n"); err != nil {
		t.Fatal(err)
	}
	unknownFile := filepath.Join(dir, "unknown.log")
	if err := writeTestFile(unknownFile, characterizationFixtureLog("0", "5", "5", "unavailable", "S266_ERRNO=5", S266HypothesisRefuted)); err != nil {
		t.Fatal(err)
	}

	var out, errOut strings.Builder
	if code := S266VerifyCLI([]string{"-mode", "characterize", "-log", availFile}, &out, &errOut); code != 0 {
		t.Fatalf("avail CLI exit=%d err=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "S266_CHARACTERIZATION_VERDICT=available") || !strings.Contains(out.String(), "NOT") {
		t.Fatalf("avail CLI must print explicit classification and non-zero-privilege semantics: %s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if code := S266VerifyCLI([]string{"-mode", "characterize", "-log", skipFile}, &out, &errOut); code == 0 {
		t.Fatal("SKIP log must fail s266verify CLI")
	}
	out.Reset()
	errOut.Reset()
	if code := S266VerifyCLI([]string{"-mode", "characterize", "-log", unknownFile}, &out, &errOut); code == 0 {
		t.Fatal("unknown errno log must fail s266verify CLI")
	}
	out.Reset()
	errOut.Reset()
	if code := S266VerifyCLI([]string{"-mode", "bogus", "-log", availFile}, &out, &errOut); code == 0 {
		t.Fatal("unknown mode must fail closed")
	}
}

func writeTestFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0644)
}
