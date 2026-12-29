#!/bin/bash
# 对每条精确豁免执行一正一反自测；不得只验证总集合碰巧为绿。
set -euo pipefail
export LC_ALL=C.UTF-8
export LANG=C.UTF-8
SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
REPO_DIR=$(cd "$SCRIPT_DIR/.." && pwd)
EXEMPTIONS="$SCRIPT_DIR/deprecated-exemptions.tsv"
TMP_ROOT=$(mktemp -d)
trap 'rm -rf "$TMP_ROOT"' EXIT

fail() {
    echo "[SELFTEST-FAIL] $*" >&2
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
    fixtures=$((fixtures + 1))
    mkdir_p "$root/GoalOS/scripts" "$root/开发文档"
    cp "$SCRIPT_DIR/check-deprecated.sh" "$root/GoalOS/scripts/"
    cp "$SCRIPT_DIR/filter_deprecated_hits.awk" "$root/GoalOS/scripts/"
    cp "$EXEMPTIONS" "$root/GoalOS/scripts/"
}
run_expect() {
    local expected="$1" root="$2" label="$3"
    local log="$root/result.log" rc=0
    bash "$root/GoalOS/scripts/check-deprecated.sh" >"$log" 2>&1 || rc=$?
    if [ "$rc" -ne "$expected" ]; then
        cat "$log" >&2
        fail "$label: exit=$rc, expected=$expected"
    fi
}

positive=0
negative=0
exactness=0
path_errors=0
budget_errors=0
stale_errors=0
crlf_cases=0
fixtures=0
entry=0
while IFS=$'\t' read -r rel families budget expected_hash text extra || [ -n "$rel$families$budget$expected_hash$text$extra" ]; do
    text=${text%$'\r'}
    extra=${extra%$'\r'}
    entry=$((entry + 1))
    case "$families" in
        *L*) suffix=" 弹窗" ;;
        *POPUP*) suffix=" Dashboard" ;;
        *DASHBOARD*) suffix=" Watcher" ;;
        *WATCHER*) suffix=" PipelineWaiting" ;;
        *) suffix=" L1" ;;
    esac
    # 如果首选族也在清单中，按固定顺序选择第一个未登记族。
    for candidate in L POPUP DASHBOARD WATCHER DEPRECATED; do
        case ",$families," in *",$candidate,"*) continue ;; esac
        case "$candidate" in
            L) suffix=" L1" ;;
            POPUP) suffix=" 弹窗" ;;
            DASHBOARD) suffix=" Dashboard" ;;
            WATCHER) suffix=" Watcher" ;;
            DEPRECATED) suffix=" PipelineWaiting" ;;
        esac
        break
    done

    root="$TMP_ROOT/positive-$entry"
    make_fixture "$root"
    printf '%s\t%s\t%s\t%s\t%s\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    doc="$root/开发文档/$rel"
    mkdir_p "$(dirname "$doc")"
    printf '# fixture\n---\n%s\n' "$text" > "$doc"
    run_expect 0 "$root" "positive exemption $entry ($rel)"
    positive=$((positive + 1))

    root="$TMP_ROOT/negative-$entry"
    make_fixture "$root"
    printf '%s\t%s\t%s\t%s\t%s\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    doc="$root/开发文档/$rel"
    mkdir_p "$(dirname "$doc")"
    printf '# fixture\n---\n%s\n%s\n' "$text" "$text$suffix" > "$doc"
    run_expect 1 "$root" "negative exemption $entry ($rel$suffix)"
    negative=$((negative + 1))

    # 只改变全文，不添加未登记族：必须因精确文本不匹配而 exit 1。
    root="$TMP_ROOT/exactness-$entry"
    make_fixture "$root"
    printf '%s\t%s\t%s\t%s\t%s\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    doc="$root/开发文档/$rel"
    mkdir_p "$(dirname "$doc")"
    printf '# fixture\n---\n%sX\n' "$text" > "$doc"
    run_expect 2 "$root" "exact full-text mismatch $entry ($rel)"
    exactness=$((exactness + 1))

    # 正确全文出现在错误路径：必须被 unscanned/stale 路径检查 exit 2。
    root="$TMP_ROOT/path-$entry"
    make_fixture "$root"
    printf '%s\t%s\t%s\t%s\t%s\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    doc="$root/开发文档/UNLISTED.md"
    printf '# fixture\n---\n%s\n' "$text" > "$doc"
    run_expect 2 "$root" "wrong exemption path $entry ($rel)"
    grep -q 'stale exemption references unscanned file' "$root/result.log" || fail "missing stale-path marker $entry"
    path_errors=$((path_errors + 1))

    # 同一精确行出现 budget+1 次，必须超过预算 exit 2。
    root="$TMP_ROOT/budget-$entry"
    make_fixture "$root"
    printf '%s\t%s\t%s\t%s\t%s\r\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    doc="$root/开发文档/$rel"
    mkdir_p "$(dirname "$doc")"
    printf '# fixture\r\n---\r\n' > "$doc"
    for _ in $(seq 1 "$((budget + 1))"); do
        printf '%s\n' "$text"
    done >> "$doc"
    run_expect 2 "$root" "budget exceeded $entry ($rel)"
    budget_errors=$((budget_errors + 1))

    # 正文缺失使条目陈旧，必须 exit 2。
    root="$TMP_ROOT/stale-$entry"
    make_fixture "$root"
    printf '%s\t%s\t%s\t%s\t%s\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    doc="$root/开发文档/$rel"
    mkdir_p "$(dirname "$doc")"
    printf '# fixture\n---\n' > "$doc"
    run_expect 2 "$root" "stale missing line $entry ($rel)"
    stale_errors=$((stale_errors + 1))

    # CRLF 文档与 TSV 行尾必须在同一边界归一化。
    root="$TMP_ROOT/crlf-$entry"
    make_fixture "$root"
    printf '%s\t%s\t%s\t%s\t%s\r\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    doc="$root/开发文档/$rel"
    mkdir_p "$(dirname "$doc")"
    printf '# fixture\r\n---\r\n%s\r\n' "$text" > "$doc"
    run_expect 0 "$root" "CRLF exact exemption $entry ($rel)"
    crlf_cases=$((crlf_cases + 1))
done < "$EXEMPTIONS"
[ "$positive" -eq "$entry" ] || fail "positive coverage $positive/$entry"
[ "$negative" -eq "$entry" ] || fail "negative coverage $negative/$entry"
[ "$exactness" -eq "$entry" ] || fail "exactness coverage $exactness/$entry"
[ "$path_errors" -eq "$entry" ] || fail "path coverage $path_errors/$entry"
[ "$budget_errors" -eq "$entry" ] || fail "budget coverage $budget_errors/$entry"
[ "$stale_errors" -eq "$entry" ] || fail "stale coverage $stale_errors/$entry"
[ "$crlf_cases" -eq "$entry" ] || fail "CRLF coverage $crlf_cases/$entry"

# read 在 EOF 会清空字段；共享夹具统一改用第一条有效记录，避免生成目录路径。
IFS=$'\t' read -r rel families budget expected_hash text extra < "$EXEMPTIONS"

# 未登记文本与中文紧邻边界都必须失败。
for case_name in unlisted-l1 unicode-adjacent-l1; do
    root="$TMP_ROOT/$case_name"
    make_fixture "$root"
    head -n 1 "$EXEMPTIONS" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    doc="$root/开发文档/PROGRESS.md"
    if [ "$case_name" = unlisted-l1 ]; then
        printf '# fixture\n---\n未登记 L1\n' > "$doc"
    else
        printf '# fixture\n---\n风险L1\n' > "$doc"
    fi
    run_expect 2 "$root" "$case_name"
done

# 读取失败和全量零候选必须 exit 2，不能伪装为零命中。
root="$TMP_ROOT/missing-exemptions"
make_fixture "$root"
mv "$root/GoalOS/scripts/deprecated-exemptions.tsv" "$root/GoalOS/scripts/deprecated-exemptions.missing"
run_expect 2 "$root" "missing exemption file"

root="$TMP_ROOT/zero-candidates"
make_fixture "$root"
run_expect 2 "$root" "zero full-workspace candidates"

# 共享畸形 TSV：每条都必须 exit 2，不能由 AWK 部分应用。
for spec in bad-hash extra-tab budget-zero budget-alpha bad-family duplicate-family duplicate-key; do
    root="$TMP_ROOT/$spec"
    make_fixture "$root"
    case "$spec" in
        bad-hash) row="$rel\t$families\t$budget\t0000000000000000000000000000000000000000000000000000000000000000\t$text" ;;
        extra-tab) row="$rel\t$families\t$budget\t$expected_hash\t$text\tEXTRA" ;;
        budget-zero) row="$rel\t$families\t0\t$expected_hash\t$text" ;;
        budget-alpha) row="$rel\t$families\t1abc\t$expected_hash\t$text" ;;
        bad-family) row="$rel\tNOPE\t$budget\t$expected_hash\t$text" ;;
        duplicate-family) row="$rel\tL,L\t$budget\t$expected_hash\t$text" ;;
        duplicate-key) row="$rel\t$families\t$budget\t$expected_hash\t$text" ;;
    esac
    printf '%b\n' "$row" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    if [ "$spec" = duplicate-key ]; then
        printf '%b\n' "$row" >> "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    fi
    doc="$root/开发文档/$rel"
    mkdir_p "$(dirname "$doc")"
    printf '# fixture\n---\n%s\n' "$text" > "$doc"
    run_expect 2 "$root" "malformed TSV $spec"
done

# 未换行的最后一条 TSV 记录仍须被验证和应用。
root="$TMP_ROOT/unterminated-final-record"
make_fixture "$root"
printf '%s\t%s\t%s\t%s\t%s' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
doc="$root/开发文档/$rel"
mkdir_p "$(dirname "$doc")"
printf '# fixture\n---\n%s\n' "$text" > "$doc"
run_expect 0 "$root" "unterminated final TSV record"

# 缺失候选文件不能靠其他文件命中掩盖。
root="$TMP_ROOT/stale-unscanned"
make_fixture "$root"
printf 'UNLISTED.md\tL\t1\t%s\t%s\n' "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
doc="$root/开发文档/PROGRESS.md"
printf '# fixture\n---\n%s\n' "$text" > "$doc"
run_expect 2 "$root" "stale unscanned exemption"

# 真实读取失败：deny 后先验证确实不可读，再运行并恢复 ACL/权限。
run_denied_case() {
    local root="$1" target="$2" expected="$3" label="$4"
    local use_lock=false rc=0
    if command -v cygpath >/dev/null 2>&1 && command -v powershell >/dev/null 2>&1; then
        use_lock=true
        local win_target ready win_ready pid
        win_target=$(LC_ALL=C.UTF-8 cygpath -w "$target")
        ready="$target.lock-ready"
        win_ready=$(LC_ALL=C.UTF-8 cygpath -w "$ready")
        rm -f "$ready"
        # 以 FileShare.None 持有普通文件，后续 grep/awk 打开必然 sharing violation；无需修改 ACL。
        pid=$(powershell -NoProfile -Command "\$path='$win_target'; \$ready='$win_ready'; \$script='\$fs=[System.IO.File]::Open('''+\$path+''',''Open'',''ReadWrite'',''None''); Set-Content -Path '''+\$ready+''' -Value ready; Start-Sleep -Seconds 60; \$fs.Dispose()'; \$p=Start-Process powershell -ArgumentList '-NoProfile','-Command',\$script -PassThru; \$p.Id") || fail "unable to start file lock fixture: $label"
        printf '%s' "$pid" > "$target.lock-pid"
        for _ in $(seq 1 20); do
            [ -f "$ready" ] && break
            sleep 0.05
        done
        [ -f "$ready" ] || fail "file lock fixture not ready: $label"
    else
        chmod 000 "$target"
    fi
    if head -c 1 "$target" >/dev/null 2>&1; then
        if [ "$use_lock" = true ]; then
            pid=$(<"$target.lock-pid")
            powershell -NoProfile -Command "if(Get-Process -Id $pid -ErrorAction SilentlyContinue){Stop-Process -Id $pid -Force -Confirm:\$false}" >/dev/null
            rm -f "$target.lock-pid" "$target.lock-ready"
        else
            chmod 600 "$target"
        fi
        fail "unreadable precondition not met: $label"
    fi
    (cd "$root/GoalOS" && bash scripts/check-deprecated.sh) > "$root/denied.log" 2>&1 || rc=$?
    if [ "$use_lock" = true ]; then
        pid=$(<"$target.lock-pid")
        powershell -NoProfile -Command "if(Get-Process -Id $pid -ErrorAction SilentlyContinue){Stop-Process -Id $pid -Force -Confirm:\$false}" >/dev/null || fail "unable to stop file lock fixture: $label"
        rm -f "$target.lock-pid" "$target.lock-ready"
    else
        chmod 600 "$target"
    fi
    if [ "$rc" -ne "$expected" ]; then
        cat "$root/denied.log" >&2
        fail "$label: exit=$rc expected=$expected"
    fi
}

root="$TMP_ROOT/denied-document"
make_fixture "$root"
printf '%s\t%s\t%s\t%s\t%s\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
doc="$root/开发文档/$rel"
mkdir_p "$(dirname "$doc")"
printf '# fixture\n---\n%s\n' "$text" > "$doc"
run_denied_case "$root" "$doc" 2 "denied candidate document"

root="$TMP_ROOT/denied-exemptions"
make_fixture "$root"
printf '%s\t%s\t%s\t%s\t%s\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
doc="$root/开发文档/$rel"
mkdir_p "$(dirname "$doc")"
printf '# fixture\n---\n%s\n' "$text" > "$doc"
run_denied_case "$root" "$root/GoalOS/scripts/deprecated-exemptions.tsv" 2 "denied exemption file" dangling

# R-1695 可达文件豁免也有明确边界；相似文件名不得被豁免。
# red-evidence/* 与 resolutions.yaml 均不在当前候选范围，不把“未扫描”误写成豁免通过。
for spec in stub-ok stub-red; do
    root="$TMP_ROOT/$spec"
    make_fixture "$root"
    printf '%s\t%s\t%s\t%s\t%s\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    doc="$root/开发文档/$rel"
    mkdir_p "$(dirname "$doc")"
    printf '# fixture\n---\n%s\n' "$text" > "$doc"
    case "$spec" in
        stub-ok) target="$root/开发文档/stub追踪清单.md" expected=0 ;;
        stub-red) target="$root/开发文档/stub追踪清单-other.md" expected=1 ;;
    esac
    mkdir_p "$(dirname "$target")"
    printf '# fixture\n---\nL1\n' > "$target"
    run_expect "$expected" "$root" "$spec"
done

# 代码扫描排除同样要有反例，不得扩展为通用 Dashboard 白名单。
for spec in code-test-ok code-test-red code-comment-ok code-comment-red; do
    root="$TMP_ROOT/$spec"
    make_fixture "$root"
    printf '%s\t%s\t%s\t%s\t%s\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    doc="$root/开发文档/$rel"
    mkdir_p "$(dirname "$doc")"
    printf '# fixture\n---\n%s\n' "$text" > "$doc"
    case "$spec" in
        code-test-ok) target="$root/GoalOS/internal/daemon/dashboard_removed_contract_test.go" content='Dashboard' expected=0 ;;
        code-test-red) target="$root/GoalOS/internal/daemon/dashboard_other_test.go" content='Dashboard' expected=1 ;;
        code-comment-ok) target="$root/GoalOS/internal/daemon/example.go" content='// 已拆除 R-1372 Dashboard' expected=0 ;;
        code-comment-red) target="$root/GoalOS/internal/daemon/example.go" content='fmt.Println("Dashboard")' expected=1 ;;
    esac
    mkdir_p "$(dirname "$target")"
    printf '%s\n' "$content" > "$target"
    run_expect "$expected" "$root" "$spec"
done

extra_cases=$((fixtures - entry * 6))
# 合法前缀共存：不同全文不得被误判为重复键。
for order in ab ba; do
    root="$TMP_ROOT/prefix-$order"
    make_fixture "$root"
    hash_a=$(printf 'L1' | sha256sum); hash_a=${hash_a%% *}
    hash_b=$(printf 'L1 附加' | sha256sum); hash_b=${hash_b%% *}
    if [ "$order" = ab ]; then
        printf 'PROGRESS.md\tL\t1\t%s\tL1\n' "$hash_a" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
        printf 'PROGRESS.md\tL\t1\t%s\tL1 附加\n' "$hash_b" >> "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    else
        printf 'PROGRESS.md\tL\t1\t%s\tL1 附加\n' "$hash_b" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
        printf 'PROGRESS.md\tL\t1\t%s\tL1\n' "$hash_a" >> "$root/GoalOS/scripts/deprecated-exemptions.tsv"
    fi
    printf '# fixture\n---\nL1\nL1 附加\n' > "$root/开发文档/PROGRESS.md"
    run_expect 0 "$root" "valid prefix coexistence $order"
done

# stale 与未豁免命中同现时，错误优先级必须是 exit 2。
root="$TMP_ROOT/stale-and-unexempt"
make_fixture "$root"
printf '%s\t%s\t%s\t%s\t%s\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
doc="$root/开发文档/$rel"
mkdir_p "$(dirname "$doc")"
printf '# fixture\n---\n%s\n%s\n未登记 L1\n' "$text" "$text" > "$doc"
run_expect 2 "$root" "stale plus unexempt hit"

# R-1656 自身必须有独立命中与对照用例。
root="$TMP_ROOT/r1656-hit"
make_fixture "$root"
printf '%s\t%s\t%s\t%s\t%s\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
doc="$root/开发文档/$rel"
mkdir_p "$(dirname "$doc")"
printf '# fixture\n---\n%s\nWindows 已达真 I3\n' "$text" > "$doc"
run_expect 1 "$root" "R-1656 forbidden Windows claim"
grep -q 'Windows 已达真 I3' "$root/result.log" || fail "missing R-1656 hit"

root="$TMP_ROOT/r1656-control"
make_fixture "$root"
printf '%s\t%s\t%s\t%s\t%s\n' "$rel" "$families" "$budget" "$expected_hash" "$text" > "$root/GoalOS/scripts/deprecated-exemptions.tsv"
doc="$root/开发文档/$rel"
mkdir_p "$(dirname "$doc")"
printf '# fixture\n---\n%s\nWindows 功能正常\n' "$text" > "$doc"
run_expect 0 "$root" "R-1656 non-claim control"

printf 'DEPRECATED_EXEMPTION_SELFTEST_PASS entries=%d positive=%d negative=%d exactness=%d path_errors=%d budget_errors=%d stale_errors=%d crlf_cases=%d extra_cases=%d\n' "$entry" "$positive" "$negative" "$exactness" "$path_errors" "$budget_errors" "$stale_errors" "$crlf_cases" "$extra_cases"
