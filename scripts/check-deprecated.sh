#!/bin/bash
# GoalOS 废弃语义残留检测——fail-closed + 精确清单豁免。
#
# 规则保持 R-1099/R-1114/R-1164/R-1173/R-1333/R-1372/R-1516。
# 豁免不再接受行内自我声明：只认 scripts/deprecated-exemptions.tsv 中
# 相对路径 + 模式族 + 次数预算 + SHA-256 + 精确全文。每条记录均有独立反例。
set -euo pipefail
export LC_ALL=C
export LANG=C

readonly SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
readonly REPO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
readonly EXEMPTIONS="$SCRIPT_DIR/deprecated-exemptions.tsv"

if [ -d "$SCRIPT_DIR/../../开发文档" ]; then
    DOC_DIR="$SCRIPT_DIR/../../开发文档"
    REPO_ONLY=false
elif [ -f "$REPO_DIR/resolutions.yaml" ]; then
    DOC_DIR=""
    REPO_ONLY=true
else
    DOC_DIR="开发文档"
    REPO_ONLY=false
fi
readonly DOC_DIR REPO_ONLY

readonly DEPRECATED_PATTERNS=(
    "物理文件不撤销"
    "零值合法"
    "Failed(user_stopped)"
    "(^|[^[:alnum:]_])goalos +(status|list|log)([^[:alnum:]_]|$)"
    "(^|[^[:alnum:]_])PipelineWaiting([^[:alnum:]_]|$)"
    # R-1656（会议 #262——顾问复审(5)采纳加牙）: Windows+真I3/已达I3/双面齐备 组合禁称——
    # 06 §1.3 修订落稿前，任何文档不得声称 Windows 已达真 I3（T1-WinAC 无 seccomp
    # 等价物——R-1652 v2）。阶梯语义收口=06 §1.3 修订任务（届时本模式随修订移除）。
    "Windows[^\n]*(真 ?I3|已达 ?I3|双面齐备)"
)
readonly L_PATTERN='(^|[^[:alnum:]_])L[0-5]([^[:alnum:]_]|$)'
readonly WATCHER_PATTERN='(^|[^[:alnum:]_])Watcher([^[:alnum:]_]|$)'
readonly DASHBOARD_PATTERN='(^|[^[:alnum:]_])Dashboard([^[:alnum:]_]|$)'
readonly POPUP_PATTERN='弹窗'
readonly VAGUE_PATTERN='尽可能|原则上|必要时|适当处理|根据需要|合理重试|视情况而定'
readonly IGNORE_GLOBS=(
    "*/stub追踪清单.md"
    "*/red-evidence/*"
    "*/resolutions.yaml"
)

if [ -t 1 ]; then
    readonly RED='\033[0;31m' GREEN='\033[0;32m' YELLOW='\033[1;33m' BOLD='\033[1m' NC='\033[0m'
else
    readonly RED='' GREEN='' YELLOW='' BOLD='' NC=''
fi

usage() {
    cat <<'EOF'
用法: bash scripts/check-deprecated.sh [--help]

退出码: 0=无未豁免命中; 1=存在正文/代码违规; 2=读取、结构或执行错误。
repo-only（无 开发文档）保持 R-1052 显式降级；不得冒充全量工作区通过。
EOF
}
if [ "${1:-}" = "--help" ] || [ "${1:-}" = "-h" ]; then
    usage
    exit 0
fi
if [ "$REPO_ONLY" = true ]; then
    echo "[skip] repo-only 模式——无 开发文档 目录，废弃语义检测跳过（R-1052 显式降级）"
    exit 0
fi

TMP_DIR=$(mktemp -d)
trap 'rm -rf "$TMP_DIR"' EXIT
fail2() {
    echo "[ERROR] $*" >&2
    exit 2
}
run_checked() {
    local output="$1" error="$2"
    shift 2
    local rc=0
    "$@" >"$output" 2>"$error" || rc=$?
    if [ "$rc" -ne 0 ]; then
        cat "$error" >&2
        fail2 "command failed (exit=$rc): $*"
    fi
}

is_ignored() {
    local p="$1" base="${1##*/}" g
    for g in "${IGNORE_GLOBS[@]}"; do
        case "$p" in $g) return 0 ;; esac
        case "$base" in $g) return 0 ;; esac
    done
    return 1
}

body_start() {
    local fp="$1"
    awk '
        /^```/ { in_fence = !in_fence; next }
        done { next }
        !in_fence && /^## 修改记录/ { in_mod = 1; next }
        !in_fence && in_mod && /^---$/ && in_table { print NR + 1; done = 1; next }
        !in_fence && in_mod && in_table && !/^[|]/ && !table_done { table_done = 1; body_line = NR; next }
        !in_fence && in_mod && /^[|]/ { in_table = 1; next }
        !in_fence && !in_mod && /^---$/ && NR <= 30 && first_sep == 0 { first_sep = NR; next }
        END {
            if (done) exit
            if (in_mod && table_done) { print body_line; exit }
            if (first_sep) { print first_sep + 1; exit }
            print 1
        }
    ' "$fp"
}

# 启动时逐条验证 TSV 结构和全文哈希；任何异常均为脚本错误。
[ -r "$EXEMPTIONS" ] || fail2 "cannot read exemption list: $EXEMPTIONS"
if ! exec 6< "$EXEMPTIONS"; then
    fail2 "cannot open exemption list for reading: $EXEMPTIONS"
fi
exec 6<&-
: > "$TMP_DIR/exemption-keys.txt"
entry_count=0
while IFS=$'\t' read -r rel families budget expected text extra || [ -n "$rel$families$budget$expected$text$extra" ]; do
    text=${text%$'\r'}
    extra=${extra%$'\r'}
    entry_count=$((entry_count + 1))
    case "$rel" in
        ''|/*|*..*|*\\*) fail2 "invalid relative exemption path at line $entry_count: $rel" ;;
    esac
    case "$expected" in
        ''|*[!0-9a-f]*) fail2 "invalid exemption hash at line $entry_count" ;;
    esac
    [ "${#expected}" -eq 64 ] || fail2 "exemption hash must be 64 lowercase hex characters at line $entry_count"
    case "$budget" in ''|*[!0-9]*) fail2 "invalid exemption budget at line $entry_count" ;; esac
    [ "$budget" -gt 0 ] || fail2 "zero exemption budget at line $entry_count"
    [ -z "${extra:-}" ] || fail2 "unexpected tab in exemption at line $entry_count"

    seen_families=""
    old_ifs=$IFS
    IFS=,
    for family in $families; do
        case " DEPRECATED L WATCHER DASHBOARD POPUP " in
            *" $family "*) ;;
            *) fail2 "unknown exemption family at line $entry_count: $family" ;;
        esac
        case " $seen_families " in
            *" $family "*) fail2 "duplicate exemption family at line $entry_count: $family" ;;
        esac
        seen_families="$seen_families $family"
    done
    IFS=$old_ifs
    [ -n "$seen_families" ] || fail2 "empty exemption family at line $entry_count"

    key="$rel"$'\t'"$text"
    rc=0
    grep -qFx -- "$key" "$TMP_DIR/exemption-keys.txt" 2>/dev/null || rc=$?
    if [ "$rc" -eq 0 ]; then
        fail2 "duplicate (relative path, full text) exemption at line $entry_count: $rel"
    elif [ "$rc" -ne 1 ]; then
        fail2 "cannot validate duplicate exemption keys at line $entry_count"
    fi
    printf '%s\n' "$key" >> "$TMP_DIR/exemption-keys.txt"

    actual=$(printf '%s' "$text" | sha256sum)
    actual=${actual%% *}
    [ "$actual" = "$expected" ] || fail2 "exemption hash mismatch at line $entry_count ($rel)"
done < "$EXEMPTIONS"
[ "$entry_count" -gt 0 ] || fail2 "empty exemption list"

PATTERN=""
for p in "${DEPRECATED_PATTERNS[@]}"; do
    [ -z "$PATTERN" ] && PATTERN="$p" || PATTERN="$PATTERN|$p"
done

DOC_FILES=()
run_checked "$TMP_DIR/docs-top.nul" "$TMP_DIR/find-top.err" \
    find "$DOC_DIR" -maxdepth 1 -name '*.md' -type f ! -name '*.bak.md' \
    ! -name '会议纪要.md' ! -name '顾问报告存档*.md' -print0
run_checked "$TMP_DIR/docs-top-sorted.nul" "$TMP_DIR/sort-top.err" \
    sort -z "$TMP_DIR/docs-top.nul"
while IFS= read -r -d '' fp; do DOC_FILES+=("$fp"); done < "$TMP_DIR/docs-top-sorted.nul"

if [ -d "$DOC_DIR/开发计划" ]; then
    run_checked "$TMP_DIR/docs-plan.nul" "$TMP_DIR/find-plan.err" \
        find "$DOC_DIR/开发计划" \( -path '*/开发计划/v0.2.*' -o -path '*/开发计划/v0.3.0*' \) -prune -o \
        -name '*.md' -type f ! -name '*.bak.md' -print0
    run_checked "$TMP_DIR/docs-plan-sorted.nul" "$TMP_DIR/sort-plan.err" \
        sort -z "$TMP_DIR/docs-plan.nul"
    while IFS= read -r -d '' fp; do DOC_FILES+=("$fp"); done < "$TMP_DIR/docs-plan-sorted.nul"
fi
[ "${#DOC_FILES[@]}" -gt 0 ] || fail2 "full workspace scan found zero candidate documents"

# 每条豁免必须仍指向真实候选文件；缺失/退出候选集的陈旧条目立即 exit 2。
while IFS= read -r key; do
    rel=${key%%$'\t'*}
    found=false
    for fp in "${DOC_FILES[@]}"; do
        candidate_rel="${fp#"$DOC_DIR"/}"
        if [ "$candidate_rel" = "$rel" ]; then
            found=true
            break
        fi
    done
    [ "$found" = true ] || fail2 "stale exemption references unscanned file: $rel"
done < "$TMP_DIR/exemption-keys.txt"

scan_family() {
    local family="$1" pattern="$2" body="$3" output="$4"
    run_checked "$output" "$TMP_DIR/scan-family.err" \
        awk -v family="$family" -v pattern="$pattern" \
        '$0 ~ pattern { printf "%s\t%d\t%s\n", family, NR, $0 }' "$body"
}

FAILED=0
CHECKED=0
IGNORED=0
EXEMPTED=0
index=0
for fp in "${DOC_FILES[@]}"; do
    index=$((index + 1))
    [ -f "$fp" ] || fail2 "candidate disappeared: $fp"
    [ -r "$fp" ] || fail2 "candidate is not readable: $fp"
    rel="${fp#"$DOC_DIR"/}"
    if is_ignored "$fp"; then
        IGNORED=$((IGNORED + 1))
        echo -e "  ${YELLOW}[skip]${NC} $rel——历史存证豁免（R-1695 白名单）"
        continue
    fi

    rc=0
    start=$(body_start "$fp") || rc=$?
    if [ "$rc" -ne 0 ]; then
        fail2 "cannot extract body start for $rel"
    fi
    case "$start" in ''|*[!0-9]*) fail2 "invalid body start for $rel: $start" ;; esac
    [ "$start" -ge 1 ] || fail2 "invalid zero body start for $rel"
    body="$TMP_DIR/body-$index.txt"
    run_checked "$body" "$TMP_DIR/tail.err" tail -n +"$start" "$fp"
    hits="$TMP_DIR/hits-$index.tsv"
    : > "$hits"
    for family in DEPRECATED L WATCHER DASHBOARD POPUP; do
        case "$family" in
            DEPRECATED) pattern="$PATTERN" ;;
            L) pattern="$L_PATTERN" ;;
            WATCHER) pattern="$WATCHER_PATTERN" ;;
            DASHBOARD) pattern="$DASHBOARD_PATTERN" ;;
            POPUP) pattern="$POPUP_PATTERN" ;;
        esac
        run_checked "$TMP_DIR/family-$index-$family.tsv" "$TMP_DIR/family.err" \
            scan_family "$family" "$pattern" "$body" "$TMP_DIR/family-$index-$family.tsv"
        run_checked "$TMP_DIR/hits-$index.next" "$TMP_DIR/concat.err" \
            cat "$hits" "$TMP_DIR/family-$index-$family.tsv"
        mv "$TMP_DIR/hits-$index.next" "$hits"
    done

    filtered="$TMP_DIR/filtered-$index.tsv"
    summary="$TMP_DIR/summary-$index.txt"
    rc=0
    awk -v relative_file="$rel" -v body_file="$body" -v summary_file="$summary" \
        -f "$SCRIPT_DIR/filter_deprecated_hits.awk" "$EXEMPTIONS" "$hits" \
        > "$filtered" 2> "$TMP_DIR/filter-$index.err" || rc=$?
    case "$rc" in
        0)
            CHECKED=$((CHECKED + 1))
            echo -e "  ${GREEN}[OK]${NC} $rel"
            ;;
        1)
            FAILED=$((FAILED + 1))
            cat "$TMP_DIR/filter-$index.err" >&2
            echo -e "  ${RED}[FAIL]${NC} $rel 正文残留废弃语义:"
            while IFS= read -r line; do
                family=${line%%:*}
                rest=${line#*:}
                lineno=${rest%%:*}
                text=${rest#*:}
                abs=$((start + lineno - 1))
                echo -e "    ${RED}$rel:$abs${NC} [$family]: $text"
            done < "$filtered"
            ;;
        *)
            cat "$TMP_DIR/filter-$index.err" >&2
            fail2 "exemption/body processing failed for $rel (exit=$rc)"
            ;;
    esac
    if [ -f "$summary" ]; then
        read -r summary_line < "$summary"
        count=${summary_line#EXEMPTED_LINES=}
        case "$count" in ''|*[!0-9]*) fail2 "invalid exemption summary for $rel" ;; esac
        if [ "$count" -gt 0 ]; then
            EXEMPTED=$((EXEMPTED + count))
            echo -e "  ${YELLOW}[精确豁免]${NC} $rel：$count 条（全文+族+预算）"
        fi
    fi
done

# 代码目录 Dashboard 扫描保留独立边界；不使用文档豁免清单。
CODE_HITS="$TMP_DIR/code-dashboard.txt"
: > "$CODE_HITS"
code_roots=()
[ -d "$REPO_DIR/internal" ] && code_roots+=("$REPO_DIR/internal")
[ -d "$REPO_DIR/cmd" ] && code_roots+=("$REPO_DIR/cmd")
if [ "${#code_roots[@]}" -gt 0 ]; then
    run_checked "$TMP_DIR/code-files.nul" "$TMP_DIR/find-code.err" \
        find "${code_roots[@]}" \( -name '*.go' -o -name '*.html' \) -type f -print0
    while IFS= read -r -d '' cpf; do
        case "$cpf" in
            *dashboard_removed_contract_test.go) continue ;;
        esac
        run_checked "$TMP_DIR/code-one.txt" "$TMP_DIR/code-one.err" \
            awk -v pattern="$DASHBOARD_PATTERN" '
                /已拆除 R-1372/ { next }
                /^[[:space:]]*\/\// { next }
                $0 ~ pattern { printf "%s:%d:%s\n", FILENAME, FNR, $0 }
            ' "$cpf"
        run_checked "$TMP_DIR/code-next.txt" "$TMP_DIR/code-concat.err" cat "$CODE_HITS" "$TMP_DIR/code-one.txt"
        mv "$TMP_DIR/code-next.txt" "$CODE_HITS"
    done < "$TMP_DIR/code-files.nul"
fi
if [ -s "$CODE_HITS" ]; then
    FAILED=$((FAILED + 1))
    echo -e "  ${RED}[FAIL]${NC} 代码目录（internal/cmd）残留 Dashboard 引用（R-1372/C-UI-01）:"
    sed -n '1,20p' "$CODE_HITS"
fi

# 模糊词只警告，仍严格区分无匹配与读取失败。
for fp in "${DOC_FILES[@]}"; do
    rel="${fp#"$DOC_DIR"/}"
    is_ignored "$fp" && continue
    start=$(body_start "$fp")
    case "$start" in ''|*[!0-9]*) fail2 "invalid vague-scan body start for $rel" ;; esac
    body="$TMP_DIR/vague-body.txt"
    run_checked "$body" "$TMP_DIR/vague-tail.err" tail -n +"$start" "$fp"
    run_checked "$TMP_DIR/vague-hits.txt" "$TMP_DIR/vague.err" \
        awk -v pattern="$VAGUE_PATTERN" '$0 ~ pattern { printf "%d:%s\n", NR, $0 }' "$body"
    while IFS= read -r line; do
        lineno=${line%%:*}
        abs=$((start + lineno - 1))
        echo -e "  ${YELLOW}[WARN]${NC} $rel:$abs [模糊词警示 R-1516]: ${line#*:}"
    done < "$TMP_DIR/vague-hits.txt"
done

[ "$((CHECKED + FAILED + IGNORED))" -gt 0 ] || fail2 "zero documents were actually processed"
echo "── 检查完成：${GREEN}$CHECKED 通过${NC} / ${RED}$FAILED 失败${NC} / ${YELLOW}$IGNORED 文件豁免${NC} / ${YELLOW}$EXEMPTED 精确行豁免${NC} ──"
if [ "$FAILED" -gt 0 ]; then
    echo "[ERROR] 活动规范文档或代码存在未豁免废弃语义" >&2
    exit 1
fi
echo "=== DEPRECATED CHECK ALL GREEN ==="
exit 0
