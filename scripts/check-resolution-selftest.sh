#!/bin/bash
# 真实 check-resolution-propagation.sh 的小型全工作区反例集。
set -euo pipefail
export LC_ALL=C.UTF-8
export LANG=C.UTF-8
SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
REPO_DIR=$(cd "$SCRIPT_DIR/.." && pwd)
TMP_ROOT=$(mktemp -d)
trap 'rm -rf "$TMP_ROOT"' EXIT

fail() {
    echo "[RESOLUTION-SELFTEST-FAIL] $*" >&2
    exit 1
}

mkdir_p() {
    if command -v cygpath >/dev/null 2>&1 && command -v powershell >/dev/null 2>&1; then
        local dir win_path
        for dir in "$@"; do
            case "$dir" in
                *[!-~]*)
                    win_path=$(LC_ALL=C.UTF-8 cygpath -w "$dir")
                    case "$win_path" in
                        *" "*)
                            powershell -NoProfile -Command "& cmd.exe /c mkdir '$win_path'" || fail "unable to create fixture directory: $dir"
                            ;;
                        *)
                            MSYS_NO_PATHCONV=1 cmd.exe /c "if not exist $win_path mkdir $win_path" || fail "unable to create fixture directory: $dir"
                            ;;
                    esac
                    ;;
                *)
                    mkdir -p "$dir"
                    ;;
            esac
        done
    else
        mkdir -p "$@"
    fi
}

make_fixture() {
    local root="$1"
    mkdir_p "$root/GoalOS/scripts/toolcheck" "$root/GoalOS/vendor/gopkg.in/yaml.v3" "$root/开发文档"
    cp "$SCRIPT_DIR/check-resolution-propagation.sh" "$root/GoalOS/scripts/"
    cp "$SCRIPT_DIR/resolution-ghost-exemptions.tsv" "$root/GoalOS/scripts/"
    cp "$REPO_DIR/go.mod" "$root/GoalOS/go.mod"
    cp "$REPO_DIR/vendor/modules.txt" "$root/GoalOS/vendor/modules.txt"
    cp "$REPO_DIR/vendor/gopkg.in/yaml.v3"/*.go "$root/GoalOS/vendor/gopkg.in/yaml.v3/"
    cp "$REPO_DIR/scripts/toolcheck"/*.go "$root/GoalOS/scripts/toolcheck/"
}

write_resolutions() {
    local root="$1" empty_comments="$2" verify="$3" file_target="${4:-PROGRESS.md}"
    local tokens="" i
    for i in $(seq 1 48); do tokens="$tokens S-$(printf '%02d' "$i")"; done
    for i in $(seq 1 39); do tokens="$tokens S'-$(printf '%02d' "$i")"; done
    {
        printf 'resolutions:\n'
        if [ "$empty_comments" != "yes" ]; then
            printf '  # R-3291: 空号——历史行号锚点误写\n'
        fi
        printf '  R-394:\n'
        printf '    desc: "%s"\n' "$tokens"
        if [ -n "$verify" ]; then
            if [ "$file_target" = "NONE" ]; then
                printf '    files: []\n'
            else
                printf '    files: [%s]\n' "$file_target"
            fi
            printf '    verify:\n%s\n        reason: ["selftest"]\n' "$verify"
        else
            printf '    files: []\n'
        fi
    } > "$root/GoalOS/resolutions.yaml"
}

run_expect() {
    local expected="$1" root="$2" label="$3"
    shift 3
    local log="$root/result.log" rc=0
    (cd "$root/GoalOS" && bash scripts/check-resolution-propagation.sh "$@") >"$log" 2>&1 || rc=$?
    if [ "$rc" -ne "$expected" ]; then
        cat "$log" >&2
        fail "$label: exit=$rc expected=$expected"
    fi
    cases=$((cases + 1))
}

deny_file() {
    local target="$1"
    use_lock=false
    if command -v cygpath >/dev/null 2>&1 && command -v powershell >/dev/null 2>&1; then
        use_lock=true
        local win_target ready win_ready pid
        win_target=$(LC_ALL=C.UTF-8 cygpath -w "$target")
        ready="$target.lock-ready"
        win_ready=$(LC_ALL=C.UTF-8 cygpath -w "$ready")
        rm -f "$ready"
        # 以 FileShare.None 持有普通文件，后续 grep/awk 打开必然 sharing violation；无需修改 ACL。
        pid=$(powershell -NoProfile -Command "\$path='$win_target'; \$ready='$win_ready'; \$script='\$fs=[System.IO.File]::Open('''+\$path+''',''Open'',''ReadWrite'',''None''); Set-Content -Path '''+\$ready+''' -Value ready; Start-Sleep -Seconds 60; \$fs.Dispose()'; \$p=Start-Process powershell -ArgumentList '-NoProfile','-Command',\$script -PassThru; \$p.Id") || fail "unable to start file lock fixture: $target"
        printf '%s' "$pid" > "$target.lock-pid"
        for _ in $(seq 1 20); do
            [ -f "$ready" ] && break
            sleep 0.05
        done
        [ -f "$ready" ] || fail "file lock fixture not ready: $target"
    else
        chmod 000 "$target"
    fi
}

restore_file() {
    local target="$1"
    if [ "$use_lock" = true ]; then
        local pid
        pid=$(<"$target.lock-pid")
        powershell -NoProfile -Command "if(Get-Process -Id $pid -ErrorAction SilentlyContinue){Stop-Process -Id $pid -Force -Confirm:\$false}" >/dev/null || fail "unable to stop file lock fixture: $target"
        rm -f "$target.lock-pid" "$target.lock-ready"
    else
        chmod 600 "$target"
    fi
}

assert_unreadable() {
    local target="$1"
    if head -c 1 "$target" >/dev/null 2>&1; then
        restore_file "$target"
        fail "unreadable precondition not met: $target"
    fi
}

run_denied() {
    local expected="$1" root="$2" label="$3" mode="${4:-dangling}"
    local rc=0
    deny_file "$root/开发文档/PROGRESS.md" "$mode"
    assert_unreadable "$root/开发文档/PROGRESS.md"
    (cd "$root/GoalOS" && bash scripts/check-resolution-propagation.sh) >"$root/result.log" 2>&1 || rc=$?
    restore_file "$root/开发文档/PROGRESS.md"
    if [ "$rc" -ne "$expected" ]; then
        cat "$root/result.log" >&2
        fail "$label: exit=$rc expected=$expected"
    fi
    cases=$((cases + 1))
    read_errors=$((read_errors + 1))
}

cases=0
read_errors=0
pattern_errors=0
ghost_removals=0
gate_list_errors=0

# 真实正本范围：受控测试号只能在单行闸口清单中，不得回流 resolutions.yaml。
if ! awk 'index($0, "R-999999") { bad = 1 } END { exit bad ? 1 : 0 }' "$REPO_DIR/resolutions.yaml"; then
    fail "controlled ghost token leaked into resolutions.yaml"
fi
if ! awk -F '\t' 'NF == 2 && $1 == "R-999999" && $2 != "" { count++ } END { exit !(NR == 1 && count == 1) }' "$SCRIPT_DIR/resolution-ghost-exemptions.tsv"; then
    fail "ghost gate list must contain exactly the approved single row with purpose"
fi

# 空格路径 + 两个精确空号 + 完整脚本其他阶段。
root="$TMP_ROOT/whitespace-exemptions"
make_fixture "$root"
write_resolutions "$root" no ""
mkdir_p "$root/开发文档/移植Pi LLM层到Go"
printf '# historical\n---\nR-3291 R-999999\n' > "$root/开发文档/移植Pi LLM层到Go/historical report.md"
run_expect 0 "$root" "whitespace and exact empty-number exemptions"
grep -q '模式: 全量（工作区布局）' "$root/result.log" || fail "full workspace mode not asserted"

# 未注册新号与 token 前缀不得被既有空号遮蔽。
for token in R-999998 R-32910; do
    root="$TMP_ROOT/fresh-$token"
    make_fixture "$root"
    write_resolutions "$root" no ""
    printf '# fixture\n---\n%s\n' "$token" > "$root/开发文档/PROGRESS.md"
    run_expect 1 "$root" "fresh ghost $token"
    grep -q "$token" "$root/result.log" || fail "missing ghost token in output: $token"
done

# 零空号注释是合法输入，不得被 pipefail 杀死。
root="$TMP_ROOT/zero-empty-comments"
make_fixture "$root"
write_resolutions "$root" yes ""
printf '# fixture\n---\nR-394\n' > "$root/开发文档/PROGRESS.md"
run_expect 0 "$root" "zero empty-number comments"

# 候选读取失败必须 exit 2（仅对测试文件临时拒绝读取，并在断言后恢复）。
root="$TMP_ROOT/unreadable-candidate"
make_fixture "$root"
write_resolutions "$root" no ""
printf 'R-999998\n' > "$root/开发文档/PROGRESS.md"
run_denied 2 "$root" "unreadable candidate"

# must_exist / must_not_exist 的 ERE 执行错误必须 exit 2，不能伪装为缺失或清除。
for rule_kind in must_exist must_not_exist; do
    root="$TMP_ROOT/$rule_kind-error"
    make_fixture "$root"
    write_resolutions "$root" no "      - $rule_kind: [\"(\"]"
    printf '# fixture\n---\nR-394 content\n' > "$root/开发文档/PROGRESS.md"
    run_expect 2 "$root" "$rule_kind execution error"
    pattern_errors=$((pattern_errors + 1))
done

# 逐个移除单个豁免，保留另一个：对应编号必须重新成为幽灵（逐条反例）。
# R-3291 来自 resolutions 空号注释；受控测试号只来自闸口专用清单。
for token in R-3291 R-999999; do
    root="$TMP_ROOT/remove-$token"
    make_fixture "$root"
    write_resolutions "$root" no ""
    if [ "$token" = "R-3291" ]; then
        grep -v "^  # $token:" "$root/GoalOS/resolutions.yaml" > "$root/GoalOS/resolutions.filtered"
        mv "$root/GoalOS/resolutions.filtered" "$root/GoalOS/resolutions.yaml"
    else
        # 清单只有这个受控条目；显式置空模拟该条目被移除，避免 grep 无剩余行 rc=1 抢跑。
        : > "$root/GoalOS/scripts/resolution-ghost-exemptions.tsv"
    fi
    printf '# fixture\n---\nR-3291 R-999999\n' > "$root/开发文档/PROGRESS.md"
    run_expect 1 "$root" "removed only $token exemption"
    grep -q "$token" "$root/result.log" || fail "missing ghost after removing only $token"
    other="R-3291"
    [ "$token" = "R-3291" ] && other="R-999999"
    if grep -q "❌ $other" "$root/result.log"; then
        fail "other exemption was not preserved: $other"
    fi
    ghost_removals=$((ghost_removals + 1))
done

# 闸口专用清单本身必须 fail-closed：缺失、 malformed、不可读均为脚本错误。
for list_case in missing malformed unreadable; do
    root="$TMP_ROOT/ghost-list-$list_case"
    make_fixture "$root"
    write_resolutions "$root" no ""
    printf '# fixture\n---\nR-394\n' > "$root/开发文档/PROGRESS.md"
    case "$list_case" in
        missing)
            rm "$root/GoalOS/scripts/resolution-ghost-exemptions.tsv"
            run_expect 2 "$root" "missing ghost gate exemption list"
            ;;
        malformed)
            printf 'R-999999\n' > "$root/GoalOS/scripts/resolution-ghost-exemptions.tsv"
            run_expect 2 "$root" "malformed ghost gate exemption list"
            ;;
        unreadable)
            target="$root/GoalOS/scripts/resolution-ghost-exemptions.tsv"
            deny_file "$target"
            assert_unreadable "$target"
            run_expect 2 "$root" "unreadable ghost gate exemption list"
            restore_file "$target"
            ;;
    esac
    gate_list_errors=$((gate_list_errors + 1))
done

# repo-only 也必须在 SKIP 前校验清单，不能用开发文档缺失掩盖闸口错误。
for list_case in missing malformed unreadable; do
    root="$TMP_ROOT/repo-only-ghost-list-$list_case"
    make_fixture "$root"
    write_resolutions "$root" no ""
    rm -rf "$root/开发文档"
    case "$list_case" in
        missing)
            rm "$root/GoalOS/scripts/resolution-ghost-exemptions.tsv"
            run_expect 2 "$root" "repo-only missing ghost gate exemption list"
            ;;
        malformed)
            printf 'R-999999\n' > "$root/GoalOS/scripts/resolution-ghost-exemptions.tsv"
            run_expect 2 "$root" "repo-only malformed ghost gate exemption list"
            ;;
        unreadable)
            target="$root/GoalOS/scripts/resolution-ghost-exemptions.tsv"
            deny_file "$target"
            assert_unreadable "$target"
            run_expect 2 "$root" "repo-only unreadable ghost gate exemption list"
            restore_file "$target"
            ;;
    esac
    gate_list_errors=$((gate_list_errors + 1))
done

# Layer 1 读取失败必须 exit 2 并带层1标记。
root="$TMP_ROOT/layer1-unreadable"
make_fixture "$root"
write_resolutions "$root" no "      - must_exist: [\"R-394\"]"
printf '# fixture\n---\nR-394\n' > "$root/开发文档/PROGRESS.md"
run_denied 2 "$root" "Layer 1 unreadable target" existing
grep -q '层1读取失败' "$root/result.log" || fail "missing Layer 1 read-error marker"

# Layer 2 两种规则读取失败必须 exit 2；files 为空避免层1先行短路。
for rule_kind in must_exist must_not_exist; do
    root="$TMP_ROOT/layer2-$rule_kind-unreadable"
    make_fixture "$root"
    write_resolutions "$root" no "      - $rule_kind: [\"R-394\"]"$'\n        in_file: PROGRESS.md' NONE
    printf '# fixture\n---\nR-394\n' > "$root/开发文档/PROGRESS.md"
    run_denied 2 "$root" "Layer 2 $rule_kind unreadable target" existing
    if [ "$rule_kind" = must_exist ]; then
        if ! grep -q '必需模式执行失败' "$root/result.log"; then
            cat "$root/result.log" >&2
            fail "missing must_exist read-error marker"
        fi
    else
        if ! grep -q '读取正文失败' "$root/result.log"; then
            cat "$root/result.log" >&2
            fail "missing must_not_exist read-error marker"
        fi
    fi
done

# 全量零候选必须 exit 2。
root="$TMP_ROOT/zero-candidates"
make_fixture "$root"
write_resolutions "$root" no ""
run_expect 2 "$root" "zero full-workspace candidates"

# 配置读取失败必须 exit 2。
root="$TMP_ROOT/missing-yaml"
make_fixture "$root"
write_resolutions "$root" no ""
run_expect 2 "$root" "missing resolutions YAML" "$root/GoalOS/definitely-missing.yaml"

printf 'RESOLUTION_SELFTEST_PASS cases=%d ghost_removals=%d gate_list_errors=%d read_errors=%d pattern_errors=%d\n' "$cases" "$ghost_removals" "$gate_list_errors" "$read_errors" "$pattern_errors"
