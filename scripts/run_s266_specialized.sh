#!/usr/bin/env bash
# =============================================================================
# run_s266_specialized.sh——S-266 非发布特征化/严格原假设运行器
#
# CI 接线与边界：
#   - characterize 只由 .github/workflows/windows-daily.yml 的 s266-characterization job（手动 workflow_dispatch）调用；
#     独立 s266_winlogon_specialized.yml 已删除且禁止恢复（非默认分支文件不能被 GitHub workflow_dispatch 触发）。
#   - hypothesis（TestWinLogonZeroPrivilege 严格原假设）仅保留给未来/本地单独显式复核，不接入任何 CI workflow，
#     绝不作为可勾选后跳过的 CI 可选步骤；一旦显式运行必须真实 PASS 且零 SKIP。
#
# 两种互斥模式（绝不混跑，绝不吞退出码，绝不放宽断言）：
#   characterize（默认）：
#     - 仅设置 GOALOS_S266_CHARACTERIZATION=1 并显式清空 GOALOS_S266_SPIKE=""，只运行
#       TestWinLogonS266Characterization（-run '^TestWinLogonS266Characterization$'，-timeout 60s 不变）。
#     - 先要求 go test 退出码=0（A 管理员基线/B ELEVATED=0 硬断言已在测试内保证），再经 test_pyramid_cli s266verify
#       核验日志：零 SKIP/FAIL/panic、只运行且 PASS 了该测试、A/B 标记在场、数字 errno 与 S266_OUTCOME 一致。
#     - 分类为 available 或 unavailable errno=127 均可判「特征化已执行并分类」（exit 0），但输出明确语义声明：
#       127 分类绝不等于零特权成功，且明确 REFUTED_IN_THIS_CONTEXT。未知/混合 errno、缺标记、SKIP 一律非零退出。
#   hypothesis：
#     - 设置 GOALOS_S266_SPIKE=1 并清空 GOALOS_S266_CHARACTERIZATION=""，只严格运行 TestWinLogonZeroPrivilege。
#     - 原零特权假设（含 C 相嵌套成功）必须真实 PASS 且零 SKIP；127/SKIP/任何失败均非零退出（无 continue-on-error）。
#
# 环境变量 S266_LOG_DIR：可选，仓库根内的相对日志目录（默认 tmp/s266_specialized；禁止绝对路径与 .. 逃逸）。
# 退出码：0=对应模式核验通过；非 0=go test 或日志核验失败；2=参数/路径/工具构建错误。
# =============================================================================
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
MODULE_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT
PYRAMID_BIN="$TMP_DIR/test_pyramid_cli"
LOG_DIR_REL="${S266_LOG_DIR:-tmp/s266_specialized}"

case "$LOG_DIR_REL" in
    ""|/*|..|../*|*/../*|*/..)
        echo "run_s266_specialized: S266_LOG_DIR must be a relative directory inside repo root (got '$LOG_DIR_REL')" >&2
        exit 2
        ;;
esac

if ! (cd "$MODULE_ROOT" && go build -o "$PYRAMID_BIN" ./scripts/test_pyramid_cli/); then
    echo "run_s266_specialized: test_pyramid_cli 构建失败（go 工具链面）" >&2
    exit 2
fi

cd "$MODULE_ROOT"
mkdir -p "$LOG_DIR_REL"

run_characterize() {
    local log status verify_rc
    log="$LOG_DIR_REL/s266-characterization.log"
    status=0
    (export GOALOS_S266_CHARACTERIZATION=1 GOALOS_S266_SPIKE="" CI="true"; go test -p 1 -count=1 -v -timeout 60s -tags prototype -run '^TestWinLogonS266Characterization$' ./prototype/ >"$log" 2>&1) || status=$?
    cat "$log"
    if [ "$status" -ne 0 ]; then
        echo "run_s266_specialized characterize: go test failed exit=$status (A/B hard assertion or test failure — outcome marker not accepted)" >&2
        return "$status"
    fi
    verify_rc=0
    "$PYRAMID_BIN" s266verify -mode characterize -log "$log" || verify_rc=$?
    if [ "$verify_rc" -ne 0 ]; then
        echo "run_s266_specialized characterize: log verification failed exit=$verify_rc (SKIP/unknown errno/missing or contradictory marker)" >&2
        return "$verify_rc"
    fi
    echo "S266_WORKFLOW_CONCLUSION=characterization_executed_and_classified (non-release; see S266_CHARACTERIZATION_VERDICT above — never equate errno=127 with zero-privilege success)"
    return 0
}

run_hypothesis() {
    local log status verify_rc
    log="$LOG_DIR_REL/s266-hypothesis.log"
    status=0
    (export GOALOS_S266_SPIKE=1 GOALOS_S266_CHARACTERIZATION="" CI="true"; go test -p 1 -count=1 -v -timeout 60s -tags prototype -run '^TestWinLogonZeroPrivilege$' ./prototype/ >"$log" 2>&1) || status=$?
    cat "$log"
    if [ "$status" -ne 0 ]; then
        echo "run_s266_specialized hypothesis: strict TestWinLogonZeroPrivilege FAILED exit=$status (original zero-privilege hypothesis not confirmed in this context)" >&2
        return "$status"
    fi
    verify_rc=0
    "$PYRAMID_BIN" s266verify -mode hypothesis -log "$log" || verify_rc=$?
    if [ "$verify_rc" -ne 0 ]; then
        echo "run_s266_specialized hypothesis: strict log verification failed exit=$verify_rc (SKIP cannot substitute for hypothesis PASS)" >&2
        return "$verify_rc"
    fi
    echo "S266_HYPOTHESIS_CONCLUSION=strict_original_zero_privilege_hypothesis_passed_in_this_context"
    return 0
}

mode="${1:-characterize}"
if [ "$#" -gt 1 ]; then
    echo "usage: $0 [characterize|hypothesis]" >&2
    exit 2
fi
rc=0
case "$mode" in
    characterize) run_characterize || rc=$? ;;
    hypothesis) run_hypothesis || rc=$? ;;
    *)
        echo "unknown mode: $mode (expected characterize or hypothesis)" >&2
        exit 2
        ;;
esac
exit "$rc"
