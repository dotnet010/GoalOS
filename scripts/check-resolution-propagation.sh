#!/bin/bash
# =============================================================================
# GoalOS 决议传播完整性检查 — CI 自动化（两层验证）
# =============================================================================
#
# 目的:
#   确保每个架构决议（R-xxx）不仅在文档的"修改记录"中被引用（层1），
#   而且在文档正文中真正落地（层2——must_exist / must_not_exist）。
#
# 设计依据:
#   会议 #81 R-481: 决议传播完整性 CI 检查——根源修复 1
#   会议 #82 R-485: resolutions.yaml 作为机器可读的单一真相来源
#   会议 #84: 增强层2——正文内容一致性基于 grep 模式匹配
#   开发规范 §1.1: 三层正确性——代码正确 + 行为正确 + 设计正确
#
# 输入:
#   $1 — resolutions.yaml 路径（默认: GoalOS/resolutions.yaml）
#
# 输出:
#   stdout — 逐条检查结果（层1 + 层2）。每行: [✅/❌] 决议 → 文件 → 详情
#   stderr — 诊断信息和错误
#   exit 0 — 全部检查通过。可进入开发
#   exit 1 — 存在未传播的决议。开发阻塞
#   exit 2 — 脚本自身错误（配置文件不存在/YAML 格式错误/依赖缺失）
#
# 行为契约:
#   [MUST]     层1: 验证每个决议的 files 列表中所有文件的修改记录引用了该决议编号
#   [MUST]     层2: 验证每项 verify 规则——must_exist 模式在正文中存在 / must_not_exist 模式在正文中不存在
#   [MUST]     层2 must_not_exist 检查只扫描正文（跳过修改记录区域）
#   [MUST]     exit code 精确反映失败数量: 0=全通过, 1=有未传播项, 2=脚本错误
#   [MUST]     每项检查输出至少包含: 决议编号、文件名、通过/失败、失败时的详情（模式/原因/匹配行）
#   [MUST]     支持 --verbose 模式输出每步执行细节
#   [MUST]     支持 --help 输出使用说明
#   [MUST_NOT] 使用 subshell 导致 FAILED 计数丢失（Bug #1: pipe→临时文件替代）
#   [MUST_NOT] 将 IFS 设置为多字符分隔符，导致字段错误拆分（Bug #2: "|||"→TAB）
#   [MUST_NOT] 对修改记录区域执行 must_not_exist 检查，导致假阳性（Bug #3: 正文提取）
#
# 使用:
#   bash scripts/check-resolution-propagation.sh                  # 默认运行
#   bash scripts/check-resolution-propagation.sh --verbose        # 详细模式
#   bash scripts/check-resolution-propagation.sh --help           # 帮助
#   bash scripts/check-resolution-propagation.sh path/to/custom.yaml
#
# 维护者: GoalOS 架构团队
# 最后更新: 2026-08-13（会议 #190 R-1049——valid 集合锚定提取/删除 7 处噪音 echo/幽灵计数修正/排除 *.bak.md/脚本自路径 resolve 修复；
#                       会议 #190 R-1052——路径自适应(工作区/仓库/历史CWD 三布局)/编号连续性闸口(R-543-3)/
#                         repo-only 显式降级/显式前缀路径解析(GoalOS·开发文档)/空号豁免精确提取(仅声明部分)/
#                         补 R-566~567,R-569,R-966~972 空号注释——make ci 第 7 硬闸口全绿；
#                       会议 #195——归档 SKIP：文档移入 废弃文档回收站/ 后其决议追溯=历史记录
#                         可合法保留旧状态（与 check-doc-version.sh ARCHIVE_PATTERNS 同原则），
#                         层1/层2 对归档文件显式 ⏭️ SKIP 不追溯修订——02低保真原型/03高保真交互原型已归档；
#                       会议 #199 S-47 R-1242——幽灵检测豁免目录 test/fixtures/
#                         （注入样本自由文本与 R-[0-9]+ 决议编号空间结构性冲突，find -prune 豁免）；
#                       会议 #200 S'-22 R-1265——空号豁免 build_exempt_nums 扩展识别「已并入」模式；
#                       会议 #200 S'-31 R-1274 + 会议 #201 F-16 R-1298——S 决议 token 完备性机检接线：
#                         desc 字段须含 S-01~S-48 与 S'-01~S'-39 全部 87 token，
#                         检查锚定 desc 字段（python3+PyYAML 严格解析，整文件 grep 假绿禁止），
#                         解析失败=exit 2（前置：resolutions.yaml 已修复全部既有非法转义/结构错误）；
#                       会议 #201 F-17 R-1299——空号声明行删除扩展（已兼容，无新增逻辑））
# =============================================================================

set -euo pipefail

# ─── 编号提取纪律（PM 指令 2026-09-10——「绝不妥协」）───
# 钉 C locale = **提取语义的唯一保证**。置于一切提取之前。
#
# 根因实证（2026-09-10，goalos-test）: en_US.UTF-8 下 glibc collation 使 ERE 的
# `[0-9]` **范围表达式**越界匹配 Unicode 数字类字符（① 等）:
#   $ printf "R-1694①\n" | grep -ohE 'R-[0-9]+' | grep -oE '[0-9]+'
#   en_US.UTF-8 → "1694①"   （污染比较逻辑 → `[: 1694①: integer expression
#                             expected` + 幽灵决议虚报 48 条）
#   LC_ALL=C    → "1694"    （正确）
# 事故面：本地全量模式恒红、CI repo-only 降级不可见（工具缺陷非文档缺陷）。
export LC_ALL=C
export LANG=C

# ─── 常量 ───
readonly SCRIPT_NAME="$(basename "$0")"
readonly SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
readonly REPO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
readonly DELIM=$'\t'  # TAB——不会出现在 YAML 值或 grep 模式中
readonly GHOST_EXEMPTIONS="$SCRIPT_DIR/resolution-ghost-exemptions.tsv"

# ─── 路径自适应（R-1052）───
# 三种布局:
#   1. 工作区布局: <root>/GoalOS + <root>/开发文档 → DOC_DIR/REPO_DIR 绝对路径
#      （workspace 直跑与 make ci 从 GoalOS/ 运行结果一致）
#   2. 仓库布局（GitHub Actions）: 仅 GoalOS 仓库，无 开发文档 → repo-only 模式
#   3. 历史 CWD 相对布局: 向后兼容（找不到上述布局时回退）
if [ -d "$SCRIPT_DIR/../../开发文档" ]; then
    DOC_DIR="$SCRIPT_DIR/../../开发文档"
    DEFAULT_RESOLUTIONS="$REPO_DIR/resolutions.yaml"
    REPO_ONLY=false
elif [ -f "$REPO_DIR/resolutions.yaml" ]; then
    DOC_DIR=""
    DEFAULT_RESOLUTIONS="$REPO_DIR/resolutions.yaml"
    REPO_ONLY=true
else
    DOC_DIR="开发文档"
    DEFAULT_RESOLUTIONS="GoalOS/resolutions.yaml"
    REPO_ONLY=false
fi
readonly DOC_DIR DEFAULT_RESOLUTIONS REPO_ONLY

# 颜色（仅终端输出；CI 重定向时自动禁用）
if [ -t 1 ]; then
    readonly RED='\033[0;31m'
    readonly GREEN='\033[0;32m'
    readonly YELLOW='\033[1;33m'
    readonly BOLD='\033[1m'
    readonly NC='\033[0m'
else
    readonly RED='' GREEN='' YELLOW='' BOLD='' NC=''
fi

# ─── 状态变量 ───
VERBOSE=false
FAILED=0
CHECKS_TOTAL=0
SKIPPED=0    # 白名单绝缘计数（PM 指令 2026-09-10 ②——豁免必须可见，非静默跳过）
LAYER1_PASS=0;  LAYER1_FAIL=0
LAYER2_PASS=0;  LAYER2_FAIL=0
START_TIME=$(date +%s)

# =============================================================================
# 函数: log_info / log_verbose / log_error / log_success
# 用途: 统一日志输出。verbose 消息仅 --verbose 模式显示。
# =============================================================================

log_info()  { echo -e "$*"; }
log_verbose() { [ "$VERBOSE" = true ] && echo -e "  ${YELLOW}[verbose]${NC} $*" || true; }
log_error() { echo -e "${RED}[ERROR]${NC} $*" >&2; }
log_success() { echo -e "${GREEN}[OK]${NC} $*"; }

# 清理不得覆盖业务退出码：原状态非零时保留；原状态为 0 时清理失败才升级为 2。
cleanup_with_status() {
    local path="$1" intended="$2"
    if ! rm -f "$path"; then
        log_error "临时文件清理失败: $path"
        if [ "$intended" -eq 0 ]; then
            return 2
        fi
    fi
    return "$intended"
}

# =============================================================================
# 函数: usage
# 用途: 输出帮助文本。任何 --help 或非法参数触发。
# =============================================================================

usage() {
    cat <<'EOF'
GoalOS 决议传播完整性检查 — CI 自动化（两层验证）

用法:
  bash scripts/check-resolution-propagation.sh [选项] [resolutions.yaml路径]

选项:
  --verbose, -v    详细模式——输出每步执行细节（文件路径解析、grep 命令、匹配内容）
  --help, -h       显示此帮助

示例:
  bash scripts/check-resolution-propagation.sh
  bash scripts/check-resolution-propagation.sh --verbose
  bash scripts/check-resolution-propagation.sh GoalOS/resolutions.yaml

两层验证:
  层1（元数据追溯）: 每个文件的"修改记录"表必须引用决议编号（R-xxx）
  层2（正文内容一致性）: 文档正文必须满足 verify 规则——must_exist / must_not_exist

附加检查:
  编号连续性（R-543-3）: 所有编号必须注册或注释为空号——纯 yaml，任何布局均执行
  幽灵决议检测: 文档引用的 R-xxx 必须在 resolutions.yaml 中存在
  S 决议 token 完备性（S'-31）: desc 字段必须含 S-01~S-48 与 S'-01~S'-39 全部 87 个 token——
    锚定 desc 字段（python3+PyYAML 严格解析，F-16），纯 yaml，任何布局均执行

运行模式（路径自动检测）:
  工作区布局（开发文档存在）: 全量——层1+层2+幽灵+连续性
  仓库布局（开发文档不存在，如 GitHub Actions）: repo-only——连续性+YAML 格式；
    层1/层2/幽灵显式 SKIP（开发文档不在仓库，GIT-RULES 规则5）

退出码:
  0 — 全部通过。决议传播完整
  1 — 存在未传播的决议。必须在写代码前修复
  2 — 脚本自身错误（配置缺失/格式错误/依赖缺失）

配置:
  决议追踪配置: GoalOS/resolutions.yaml
  检查脚本:       GoalOS/scripts/check-resolution-propagation.sh
EOF
    exit 0
}

# =============================================================================
# 函数: resolve_path [filename]
# 用途: 将 resolutions.yaml 中的相对文件名解析为实际文件系统路径。
#       查找顺序: 开发文档/<f> → 开发文档/开发计划/v0.2.0/<f> → GoalOS/<f>
# 输入: $1 — 文件名（可能包含子目录前缀，如 "开发计划/v0.2.0/v0.2.0-4-开发计划.md"）
# 输出: stdout — 解析后的绝对/相对路径。如果文件不存在，输出空字符串
# =============================================================================

resolve_path() {
    local f="$1"

    # 显式前缀路径（R-1052）: GoalOS/xxx → $REPO_DIR/xxx; 开发文档/xxx → $DOC_DIR/xxx
    # 不依赖 CWD——make ci 从 GoalOS/ 运行时同样可解析
    if echo "$f" | grep -qE '^GoalOS/'; then
        echo "$REPO_DIR/${f#GoalOS/}"
        return
    fi
    if echo "$f" | grep -qE '^开发文档/'; then
        echo "$DOC_DIR/${f#开发文档/}"
        return
    fi

    # 开发计划子目录文件（v0.2.0-* 等）
    if echo "$f" | grep -qE '^开发计划/v[0-9]'; then
        echo "$DOC_DIR/$f"
        return
    fi

    # 基石文档（开发文档/ 目录下）
    case "$f" in
        01-prd产品需求文档.md|02低保真原型.md|03高保真交互原型.md|\
        04命令行界面设计规范.md|05软件架构文档.md|06安全模型文档.md|\
        07事件注册表.md|08沙箱隔离与进程通信规范.md|\
        00统一术语表.md|架构会议规范.md|会议纪要.md|\
        stub追踪清单.md|开发就绪检查清单.md)
            echo "$DOC_DIR/$f"
            ;;
        # 开发计划子目录文件（vX.Y.Z-N-*.md 等）
        v[0-9]*开发计划.md|v[0-9]*测试计划.md|v[0-9]*预期目标与验收标准.md|v[0-9]*顾问审计意见.md)
            echo "$DOC_DIR/开发计划/v0.2.0/$f"
            ;;
        # GoalOS/ 目录下的规范文档（REPO_DIR 绝对路径——不依赖 CWD，R-1052）
        测试规范.md|开发规范.md|发布规范.md|验收规范.md|用户手册.md|开发日志.md)
            echo "$REPO_DIR/$f"
            ;;
        check-anti-cheat.sh|check-cross-verification.sh|check-doc-completeness.sh|check-schema-consistency.sh|check-plugin-protocol.sh|export-glossary-yaml.sh|check-resolution-propagation.sh)
            echo "$REPO_DIR/scripts/$f"
            ;;
        *)
            # 模糊查找——尝试多个位置
            if [ -f "$DOC_DIR/$f" ]; then
                echo "$DOC_DIR/$f"
            elif [ -f "$f" ]; then
                echo "$f"
            else
                echo "WARNING:resolution_propagation:file_not_found:$f" >&2; echo ""
            fi
            ;;
    esac
}

# =============================================================================
# 函数: extract_body_start [file]
# 用途: 找到文档正文的起始行号（跳过 frontmatter + 修改记录）。
#       文档结构: frontmatter(版本/状态) → --- → 修改记录表 → --- → 正文
#       返回第二个 "---" 之后的第一行行号。
# 输入: $1 — 文档文件路径
# 输出: stdout — 正文起始行号。如果找不到第二个 "---"，返回 10（fallback）
# =============================================================================

extract_body_start() {
    local fp="$1"
    # R-1582/S-245-01 契约修复（会议 #245）：与 check-deprecated.sh body_start() 同算法——
    # 正文起点=「## 修改记录」表结束后首个 --- 的下一行；表后无 --- 时=表结束后第一个非表格行；
    # 无「## 修改记录」节时=前 30 行内首个 --- 的下一行；兜底=1（全扫）。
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

# =============================================================================
# 函数: check_layer1 [resolutions_yaml]
# 用途: 层1——元数据追溯。验证每个决议的 files 列表中所有文件的修改记录引用了决议编号。
#       逐行读取 YAML→提取决议和 files→对每个文件执行 grep 检查。
# 输入: $1 — resolutions.yaml 路径
# 副作用: 更新 LAYER1_PASS, LAYER1_FAIL, FAILED, CHECKS_TOTAL
# 输出: stdout — 逐条检查结果
# =============================================================================

check_layer1() {
    local yaml="$1"
    local current_r="" files=""

    log_info "── ${BOLD}层1: 元数据追溯${NC}（修改记录引用决议编号）──"
    log_info "  规则: resolutions.yaml 中每个决议的 files 列表 → 每个文件的修改记录必须引用决议编号"
    log_info ""

    while IFS= read -r line; do
        # 匹配决议行: "  R-xxx:"
        if echo "$line" | grep -qE '^  R-[0-9]+:$'; then
            current_r=$(echo "$line" | grep -oE 'R-[0-9]+')
            files=""
        fi

        # 匹配 files 行: "    files: [...]"
        if [ -n "${current_r:-}" ] && echo "$line" | grep -qE '^\s+files:\s*\['; then
            files=$(echo "$line" \
                | sed 's/.*files: \[//' \
                | sed 's/\].*//' \
                | tr ',' '\n' \
                | sed "s/['\"]//g" \
                | sed 's/^ *//' \
                | sed 's/ *$//')

            local file_count=0
            for f in $files; do
                [ -z "$f" ] && continue
                file_count=$((file_count + 1))
                local fp
                fp=$(resolve_path "$f")

                if [ -z "$fp" ] || [ ! -f "$fp" ]; then
                    # 白名单绝缘（PM 指令 2026-09-10 ②——「检索范围直接白名单化」）：
                    # 现行检索范围**严格限定**为「开发文档目录」与「项目源码目录及其
                    # 子目录」（resolve_path 的解析域）。决议指向的文件若不在该范围内
                    # ——已归档/已废弃/非现行——在**检索入口天然绝缘**，不计失败。
                    #
                    # 取代原「废弃文档回收站 路径特判」黑名单补丁：原实现枚举一个具体
                    # 归档目录，归档位置一变（或换布局）即失配 → 误报「文件不存在」。
                    # 白名单制下归档位置无关紧要——只要不在现行范围内即绝缘。
                    # 非静默：逐条输出 ⏭️ 行 + SKIPPED 计数（豁免必须可见）。
                    log_info "  ⏭️ $current_r → $f — 不在现行白名单范围（归档/废弃/非现行），检索入口绝缘"
                    SKIPPED=$((SKIPPED + 1))
                    CHECKS_TOTAL=$((CHECKS_TOTAL + 1))
                    continue
                fi

                CHECKS_TOTAL=$((CHECKS_TOTAL + 1))
                log_verbose "  检查: grep -qF -- '$current_r' '$fp'"

                local grep_rc=0 grep_err
                grep_err=$(mktemp)
                if [ -z "$grep_err" ] || [ ! -f "$grep_err" ]; then
                    log_error "无法创建层1错误临时文件"
                    return 2
                fi
                grep -qF -- "$current_r" "$fp" 2> "$grep_err" || grep_rc=$?
                case "$grep_rc" in
                    0)
                        echo -e "  ${GREEN}✅${NC} $current_r → $(basename "$fp")"
                        LAYER1_PASS=$((LAYER1_PASS + 1))
                        ;;
                    1)
                        echo -e "  ${RED}❌${NC} $current_r → $(basename "$fp") — ${RED}修改记录未引用 $current_r${NC}"
                        FAILED=$((FAILED + 1))
                        LAYER1_FAIL=$((LAYER1_FAIL + 1))
                        ;;
                    *)
                        cat "$grep_err" >&2
                        rm -f "$grep_err"
                        log_error "层1读取失败: $current_r -> $fp"
                        return 2
                        ;;
                esac
                rm -f "$grep_err"
            done
            log_verbose "  $current_r: 检查了 $file_count 个文件"
            current_r=""
            files=""
        fi
    done < "$yaml"

    echo -e "  ${BOLD}层1 结果${NC}: ${GREEN}$LAYER1_PASS 通过${NC} / ${RED}$LAYER1_FAIL 失败${NC}"
}

# =============================================================================
# 函数: extract_verify_rules [resolutions_yaml] → $temp_file
# 用途: 从 resolutions.yaml 中提取所有 verify 规则（must_exist / must_not_exist）。
#       使用 awk 解析 YAML——输出 TAB 分隔的标准化格式。
#       输出格式: CMD\tRESOLUTION\tPATTERN（CMD=MUST_EXIST|MUST_NOT_EXIST|IN_FILE|REASON）
# 输入: $1 — resolutions.yaml 路径
# 输出: stdout（重定向到临时文件）— TAB 分隔的 verify 规则
# =============================================================================

extract_verify_rules() {
    local yaml="$1"
    awk -v D="$DELIM" '
    /^  R-[0-9]+:/            { r=$1; gsub(/:/,"",r) }
    /^      - must_not_exist:/ { p=$0; gsub(/.*must_not_exist: "/,"",p); gsub(/".*/,"",p)
                                 print "MUST_NOT_EXIST" D r D p }
    /^      - must_exist:/     { p=$0; gsub(/.*must_exist: "/,"",p); gsub(/".*/,"",p)
                                 print "MUST_EXIST" D r D p }
    /^        in_file:/        { f=$0; gsub(/.*in_file: /,"",f)
                                 print "IN_FILE" D f }
    /^        reason:/         { rs=$0; gsub(/.*reason: "/,"",rs); gsub(/".*/,"",rs)
                                 print "REASON" D rs }
    ' "$yaml"
}

# =============================================================================
# 函数: check_layer2 [resolutions_yaml]
# 用途: 层2——正文内容一致性。验证每项 verify 规则:
#         must_exist: 正文中必须存在指定模式
#         must_not_exist: 正文中禁止存在指定模式（仅扫描正文——跳过修改记录）
#       从临时文件读取规则（避免 pipe subshell 导致变量丢失）。
# 输入: $1 — resolutions.yaml 路径
# 副作用: 更新 LAYER2_PASS, LAYER2_FAIL, FAILED, CHECKS_TOTAL
# 输出: stdout — 逐条检查结果
# =============================================================================

check_layer2() {
    local yaml="$1"
    local rules_file
    rules_file=$(mktemp)
    # shellcheck disable=SC2064
    trap "cleanup_with_status '$rules_file' \$?" EXIT

    log_info "── ${BOLD}层2: 正文内容一致性${NC}（文档正文满足 verify 规则）──"
    log_info "  规则: must_exist 模式在正文中必须存在 / must_not_exist 模式在正文中禁止出现"
    log_info "  正文定义: 第二个 '---' 分隔符之后的内容。修改记录中的历史描述不参与检查。"
    log_info ""

    # Step 1: 提取 verify 规则到临时文件
    extract_verify_rules "$yaml" > "$rules_file"
    local rule_count
    rule_count=$(wc -l < "$rules_file")
    log_verbose "提取了 $rule_count 行 verify 规则 → $rules_file"

    # Step 2: 逐行处理规则
    local rt="" rid="" pat="" inf="" rsn=""

    while IFS="$DELIM" read -r cmd r arg; do
        case "$cmd" in
            MUST_NOT_EXIST)
                rt="must_not_exist"
                rid="$r"
                pat="$arg"
                inf=""
                log_verbose "规则: $rid $rt — 模式: '$pat'"
                ;;
            MUST_EXIST)
                rt="must_exist"
                rid="$r"
                pat="$arg"
                inf=""
                log_verbose "规则: $rid $rt — 模式: '$pat'"
                ;;
            IN_FILE)
                inf="$r"  # IN_FILE\t<filename> — 两字段格式
                log_verbose "  in_file: $inf"
                ;;
            REASON)
                rsn="$r"  # REASON\t<reason_text> — 两字段格式

                # 确定检查目标文件
                local fp
                if [ -n "$inf" ]; then
                    fp=$(resolve_path "$inf")
                else
                    # 无 in_file——从 files 列表取第一个文件
                    local files_line first_file
                    files_line=$(grep -A20 "^  $rid:" "$yaml" | grep "files:" | head -1)
                    first_file=$(echo "$files_line" \
                        | sed 's/.*files: \[//' \
                        | sed 's/\].*//' \
                        | sed "s/['\"]//g" \
                        | cut -d',' -f1 \
                        | sed 's/^ *//')
                    fp=$(resolve_path "$first_file")
                fi

                # 验证目标文件
                if [ -z "$fp" ] || [ ! -f "$fp" ]; then
                    CHECKS_TOTAL=$((CHECKS_TOTAL + 1))
                    # 白名单绝缘（与层1同原则——PM 指令 2026-09-10 ②）:
                    # 不在现行白名单范围（归档/废弃/非现行）的文件在检索入口天然绝缘。
                    # 取代原「废弃文档回收站 路径特判」黑名单补丁（归档位置一变即失配）。
                    log_info "  ⏭️ $rid → ${inf:-$first_file} — 不在现行白名单范围（归档/废弃/非现行），检索入口绝缘"
                    SKIPPED=$((SKIPPED + 1))
                    continue
                fi

                CHECKS_TOTAL=$((CHECKS_TOTAL + 1))

                # 执行检查
                if [ "$rt" = "must_not_exist" ]; then
                    _check_must_not_exist "$rid" "$pat" "$fp" "$rsn"
                else
                    _check_must_exist "$rid" "$pat" "$fp" "$rsn"
                fi
                ;;
        esac
    done < "$rules_file"

    rm -f "$rules_file"
    trap - EXIT

    echo -e "  ${BOLD}层2 结果${NC}: ${GREEN}$LAYER2_PASS 通过${NC} / ${RED}$LAYER2_FAIL 失败${NC}"
}

# ─── 层2 子函数: _check_must_not_exist ───

_check_must_not_exist() {
    local rid="$1" pat="$2" fp="$3" rsn="$4"
    local body_start body_matches body_file err rc

    rc=0
    body_start=$(extract_body_start "$fp") || rc=$?
    if [ "$rc" -ne 0 ]; then
        log_error "读取正文失败（提取正文起始行）: $fp"
        return 2
    fi
    log_verbose "  正文起始行: $body_start（跳过修改记录区域）"
    log_verbose "  执行: tail -n +$body_start '$fp' | grep -nE '$pat'"

    body_file=$(mktemp)
    err=$(mktemp)
    rc=0
    tail -n +"$body_start" "$fp" > "$body_file" 2> "$err" || rc=$?
    if [ "$rc" -ne 0 ]; then
        cat "$err" >&2
        rm -f "$body_file" "$err"
        log_error "读取正文失败: $fp"
        return 2
    fi
    rc=0
    body_matches=$(grep -nE -- "$pat" "$body_file" 2> "$err") || rc=$?
    case "$rc" in
        0)
            echo -e "  ${RED}❌${NC} $rid → $(basename "$fp"): ${RED}禁止模式仍存在（正文）${NC}"
            echo "     模式: $pat"
            [ -n "$rsn" ] && echo "     原因: $rsn"
            echo "     正文行号(从第${body_start}行起):"
            printf '%s\n' "$body_matches" | sed -n '1,3p' | while IFS= read -r match_line; do
                echo "       → $match_line"
            done
            FAILED=$((FAILED + 1))
            LAYER2_FAIL=$((LAYER2_FAIL + 1))
            ;;
        1)
            local reason_str=""
            [ -n "$rsn" ] && reason_str=" — $rsn"
            echo -e "  ${GREEN}✅${NC} $rid → $(basename "$fp"): 禁止模式已清除$reason_str"
            LAYER2_PASS=$((LAYER2_PASS + 1))
            ;;
        *)
            cat "$err" >&2
            rm -f "$body_file" "$err"
            log_error "正文模式执行失败: $rid ($pat)"
            return 2
            ;;
    esac
    rm -f "$body_file" "$err"
}

# ─── 层2 子函数: _check_must_exist ───

_check_must_exist() {
    local rid="$1" pat="$2" fp="$3" rsn="$4"
    local err rc

    log_verbose "  执行: grep -qE '$pat' '$fp'"
    err=$(mktemp)
    rc=0
    grep -qE -- "$pat" "$fp" 2> "$err" || rc=$?
    case "$rc" in
        0)
            local reason_str=""
            [ -n "$rsn" ] && reason_str=" — $rsn"
            echo -e "  ${GREEN}✅${NC} $rid → $(basename "$fp"): 必需内容已存在$reason_str"
            LAYER2_PASS=$((LAYER2_PASS + 1))
            ;;
        1)
            echo -e "  ${RED}❌${NC} $rid → $(basename "$fp"): ${RED}必需内容缺失${NC}"
            echo "     模式: $pat"
            [ -n "$rsn" ] && echo "     原因: $rsn"
            FAILED=$((FAILED + 1))
            LAYER2_FAIL=$((LAYER2_FAIL + 1))
            ;;
        *)
            cat "$err" >&2
            rm -f "$err"
            log_error "必需模式执行失败: $rid ($pat) -> $fp"
            return 2
            ;;
    esac
    rm -f "$err"
}

# =============================================================================
# 函数: build_exempt_nums [yaml] [outfile]
# 用途: 从 resolutions.yaml 的空号注释行提取豁免编号集合（R-1049-1 延伸）。
#       仅从 '^  #' 注释行且含"空号"的行提取；区间 R-a~R-b 展开为逐号。
# 输入: $1 — resolutions.yaml 路径; $2 — 输出文件
# =============================================================================

build_exempt_nums() {
    local yaml="$1" out="$2"
    local raw err rc
    raw=$(mktemp)
    err=$(mktemp)
    # 单 awk 直接读 YAML：无匹配=合法空集，读取/区间错误=脚本错误 exit 2。
    rc=0
    awk '
        /^  #/ {
            if (match($0, /R-[0-9]+(~R-[0-9]+)?: 空号/)) {
                token = substr($0, RSTART, RLENGTH)
                if (token ~ /~/) {
                    split(token, parts, /~/)
                    first = substr(parts[1], 3) + 0
                    last = substr(parts[2], 3) + 0
                    if (last < first || last - first > 10000) {
                        print "invalid empty-number range: " token > "/dev/stderr"
                        exit 2
                    }
                    for (n = first; n <= last; n++) print n
                } else {
                    print substr(token, 3) + 0
                }
            }
        }
    ' "$yaml" > "$raw" 2> "$err" || rc=$?
    if [ "$rc" -ne 0 ]; then
        cat "$err" >&2
        rm -f "$raw" "$err"
        return 2
    fi
    rc=0
    sort -n -u "$raw" -o "$out" 2> "$err" || rc=$?
    if [ "$rc" -ne 0 ]; then
        cat "$err" >&2
        rm -f "$raw" "$err"
        return 2
    fi
    rm -f "$raw" "$err"
}

# 只向幽灵检测附加受控闸口豁免；编号连续性不得读取此清单。
# 格式：精确 R-token TAB 非空用途。缺失、拒读、重复、额外列均为脚本错误。
append_ghost_gate_exemptions() {
    local list="$1" out="$2"
    local err rc=0
    err=$(mktemp)
    if [ ! -r "$list" ]; then
        log_error "幽灵闸口豁免清单不可读: $list"
        rm -f "$err"
        return 2
    fi
    awk -F '\t' '
        {
            sub(/\r$/, "", $0)
            if (NF != 2) {
                print "ghost gate exemption requires exactly token TAB purpose at line " NR > "/dev/stderr"
                exit 2
            }
            if ($1 !~ /^R-[1-9][0-9]*$/) {
                print "invalid ghost gate exemption token at line " NR > "/dev/stderr"
                exit 2
            }
            if ($2 ~ /^[[:space:]]*$/) {
                print "empty ghost gate exemption purpose at line " NR > "/dev/stderr"
                exit 2
            }
            if (seen[$1]++) {
                print "duplicate ghost gate exemption token at line " NR > "/dev/stderr"
                exit 2
            }
            print substr($1, 3) + 0
        }
    ' "$list" >> "$out" 2> "$err" || rc=$?
    if [ "$rc" -ne 0 ]; then
        cat "$err" >&2
        rm -f "$err"
        return 2
    fi
    rc=0
    sort -n -u "$out" -o "$out" 2> "$err" || rc=$?
    if [ "$rc" -ne 0 ]; then
        cat "$err" >&2
        rm -f "$err"
        return 2
    fi
    rm -f "$err"
}

# =============================================================================
# 函数: check_s_token_coverage [resolutions_yaml]
# 用途: S 决议 token 完备性机检（会议 #200 S'-31 + 会议 #201 F-16 接线）。
#       resolutions.yaml 的 desc 字段必须含 S-01~S-48 与 S'-01~S'-39 全部 87 个 token 的引用。
#       检查锚定 desc 字段——用 python3+PyYAML 真正解析 YAML 后仅取各条目 desc 值拼接扫描；
#       整文件 grep 会假绿（token 可能出现在注释/文件列表等非 desc 位置——F-16 明确禁止）。
#       解析失败=YAML 格式错误 → exit 2（脚本错误类，与行为契约一致）。
#       纯 resolutions.yaml 检查——所有运行模式均执行（与编号连续性同列，R-1052 原则）。
# 输入: $1 — resolutions.yaml 路径
# 副作用: 更新 FAILED, STOKEN_FAIL
# =============================================================================

check_s_token_coverage() {
    local yaml="$1"
    local STOKEN_FAIL=0

    log_info "── ${BOLD}S 决议 token 完备性机检${NC}（S'-31: desc 字段须含 S-01~S-48 与 S'-01~S'-39 全部 87 token）──"
    log_info ""

    # 依赖检查：go 工具链（R-1666 同族纪律延伸至检查链——会议 #280：python3 退役。
    # WindowsApps Store stub=exit 49 静默死=本地测不出 CI 才见红的断层实机事故
    # （v0.3.3 yaml 转义首红）——Go 工具面=本地与 CI 同工具链同行为）
    if ! command -v go >/dev/null 2>&1; then
        log_error "缺少依赖: go（S-token 机检工具链——scripts/toolcheck）"
        exit 2
    fi

    # toolcheck 构建（模块根定位=脚本目录上级——工作区/repo-only 两布局同构）
    local script_dir module_root toolcheck_bin result
    script_dir=$(cd "$(dirname "$0")" && pwd)
    module_root=$(cd "$script_dir/.." && pwd)
    toolcheck_bin=$(mktemp)
    if ! (cd "$module_root" && go build -o "$toolcheck_bin" ./scripts/toolcheck/); then
        log_error "toolcheck 构建失败（scripts/toolcheck——go 工具链面）"
        rm -f "$toolcheck_bin"
        exit 2
    fi

    result=$("$toolcheck_bin" stoken "$yaml")
    cleanup_with_status "$toolcheck_bin" 0

    if [ -z "$result" ]; then
        log_error "S-token 机检: toolcheck 无输出（脚本错误）"
        exit 2
    fi

    local missing_tokens="" total_tokens="" missing_count=""
    while IFS= read -r line; do
        case "$line" in
            PARSE_ERROR:*)
                log_error "resolutions.yaml 无法严格解析（F-16 前置）: ${line#PARSE_ERROR:}"
                log_error "  修复 YAML 语法后重跑——check 锚定 desc 字段依赖严格解析"
                exit 2
                ;;
            COVERAGE:*)
                total_tokens=$(echo "${line#COVERAGE:}" | sed 's/.*total=\([0-9]*\).*/\1/')
                missing_count=$(echo "${line#COVERAGE:}" | sed 's/.*missing=\([0-9]*\)$/\1/')
                ;;
            MISSING:*)
                missing_tokens="$missing_tokens ${line#MISSING:}"
                ;;
        esac
    done <<< "$result"

    if [ -z "$total_tokens" ] || [ -z "$missing_count" ]; then
        log_error "S-token 机检: 输出格式异常"
        exit 2
    fi

    if [ "$missing_count" -gt 0 ]; then
        echo -e "  ${RED}❌${NC} desc 字段缺失 token ($missing_count 个):$missing_tokens"
        FAILED=$((FAILED + missing_count))
        STOKEN_FAIL=$((STOKEN_FAIL + missing_count))
    else
        echo -e "  ${GREEN}✅${NC} S-token 完备性通过——desc 字段含 S-01~S-48 与 S'-01~S'-39 全部 $total_tokens 个 token"
    fi
    echo -e "  ${BOLD}S-token 结果${NC}: ${GREEN}覆盖 $((total_tokens - missing_count))/$total_tokens${NC} / ${RED}缺失: $missing_count${NC}"
}

# =============================================================================
# 函数: check_ghost_resolutions [resolutions_yaml]
# 用途: 检测"幽灵决议"——在文档修改记录中被引用但在 resolutions.yaml 中不存在的 R-xxx 编号。
#       验证空号区间注释与实际文档引用之间的一致性（R-544）。
#       如果文档引用了一个空号区间内的号码但没有对应注释→可能是幽灵决议。
# 输入: $1 — resolutions.yaml 路径
# 副作用: 更新 FAILED, GHOST_FAIL
# =============================================================================

check_ghost_resolutions() {
    local yaml="$1"
    local GHOST_FAIL=0

    log_info "── ${BOLD}幽灵决议检测${NC}（文档引用的 R-xxx 必须在 resolutions.yaml 中存在）──"
    log_info ""

    local tmpdir
    tmpdir=$(mktemp -d)
    [ -n "$tmpdir" ] && [ -d "$tmpdir" ] || { log_error "无法创建幽灵检测临时目录"; return 2; }
    local valid_resolutions="$tmpdir/valid.txt"
    local exempt_nums="$tmpdir/exempt.txt"
    local candidates="$tmpdir/candidates.nul"
    local filtered="$tmpdir/filtered.nul"
    local all_refs="$tmpdir/all-refs.txt"
    local err="$tmpdir/error.log"

    # Step 1：已注册编号与空号集合均直接读文件，任何读取失败都必须 exit 2。
    local rc=0
    awk 'match($0, /^ *R-[0-9]+:/) { token = substr($0, RSTART, RLENGTH); sub(/^ */, "", token); sub(/:$/, "", token); print substr(token, 3) + 0 }' \
        "$yaml" > "$valid_resolutions" 2> "$err" || rc=$?
    if [ "$rc" -ne 0 ]; then
        cat "$err" >&2
        rm -rf "$tmpdir"
        return 2
    fi
    rc=0
    sort -n -u "$valid_resolutions" -o "$valid_resolutions" 2> "$err" || rc=$?
    if [ "$rc" -ne 0 ]; then
        cat "$err" >&2
        rm -rf "$tmpdir"
        return 2
    fi
    rc=0
    build_exempt_nums "$yaml" "$exempt_nums" || rc=$?
    if [ "$rc" -ne 0 ]; then
        rm -rf "$tmpdir"
        return 2
    fi
    rc=0
    append_ghost_gate_exemptions "$GHOST_EXEMPTIONS" "$exempt_nums" || rc=$?
    if [ "$rc" -ne 0 ]; then
        rm -rf "$tmpdir"
        return 2
    fi

    # Step 2：NUL 候选清单 + 明确既有排除项；不得新增目录/报告名通配剪枝。
    rc=0
    find "$DOC_DIR" "$REPO_DIR" \( -path "*/test/fixtures/*" -prune \) -o \
        \( -name "*.md" -o -name "*.yaml" \) ! -name "*.bak.md" -print0 > "$candidates" 2> "$err" || rc=$?
    if [ "$rc" -ne 0 ]; then
        cat "$err" >&2
        rm -rf "$tmpdir"
        return 2
    fi
    : > "$filtered"
    local fp candidate_count=0
    while IFS= read -r -d '' fp; do
        case "$fp" in
            */test/fixtures/*|*/resolutions.yaml|*/会议纪要.md|*.bak.md) continue ;;
        esac
        if ! printf '%s\0' "$fp" >> "$filtered"; then
            log_error "写入候选文件失败: $fp"
            rm -rf "$tmpdir"
            return 2
        fi
        candidate_count=$((candidate_count + 1))
    done < "$candidates"
    if [ "$candidate_count" -eq 0 ]; then
        log_error "幽灵检测候选文件为空（全量扫描不得退化为零命中）"
        rm -rf "$tmpdir"
        return 2
    fi

    # awk 无匹配也 exit 0；xargs/awk 的真实读取错误则原样打印并 exit 2。
    rc=0
    xargs -0 awk '
        {
            rest = $0
            while (match(rest, /R-[0-9]+/)) {
                token = substr(rest, RSTART, RLENGTH)
                print substr(token, 3) + 0
                rest = substr(rest, RSTART + RLENGTH - 1)
            }
        }
    ' < "$filtered" > "$tmpdir/refs.raw" 2> "$err" || rc=$?
    if [ "$rc" -ne 0 ]; then
        cat "$err" >&2
        rm -rf "$tmpdir"
        return 2
    fi
    rc=0
    sort -n -u "$tmpdir/refs.raw" -o "$all_refs" 2> "$err" || rc=$?
    if [ "$rc" -ne 0 ]; then
        cat "$err" >&2
        rm -rf "$tmpdir"
        return 2
    fi

    # Step 3：逐个分类。grep=1 仅表示不存在；grep>=2 是脚本错误。
    local ghost_count=0 num ref_files
    while IFS= read -r num; do
        case "$num" in
            ''|*[!0-9]*)
                log_error "非法决议编号 token: $num"
                rm -rf "$tmpdir"
                return 2
                ;;
        esac
        rc=0
        grep -q "^$num$" "$valid_resolutions" 2> "$err" || rc=$?
        if [ "$rc" -eq 0 ]; then
            continue
        elif [ "$rc" -gt 1 ]; then
            cat "$err" >&2
            rm -rf "$tmpdir"
            return 2
        fi
        if [ "$num" -le 393 ] || [ "$num" = "508" ]; then
            continue
        fi
        rc=0
        grep -q "^$num$" "$exempt_nums" 2> "$err" || rc=$?
        if [ "$rc" -eq 0 ]; then
            log_verbose "R-$num: 在幽灵检测显式豁免集合内"
            continue
        elif [ "$rc" -gt 1 ]; then
            cat "$err" >&2
            rm -rf "$tmpdir"
            return 2
        fi

        ghost_count=$((ghost_count + 1))
        rc=0
        xargs -0 awk -v wanted="$num" '
            {
                rest = $0
                while (match(rest, /R-[0-9]+/)) {
                    token = substr(rest, RSTART, RLENGTH)
                    value = substr(token, 3) + 0
                    if (value == wanted && !seen[FILENAME]++) {
                        print FILENAME
                        next
                    }
                    rest = substr(rest, RSTART + RLENGTH - 1)
                }
            }
        ' < "$filtered" > "$tmpdir/ref-files.txt" 2> "$err" || rc=$?
        if [ "$rc" -ne 0 ]; then
            cat "$err" >&2
            rm -rf "$tmpdir"
            return 2
        fi
        ref_files=$(sed -n '1,3p' "$tmpdir/ref-files.txt" | tr '\n' ' ')
        echo -e "  ${RED}❌ R-$num${NC}: ${RED}幽灵决议${NC}——被文档引用但不在 resolutions.yaml 中"
        echo "     引用文件: $ref_files"
        FAILED=$((FAILED + 1))
        GHOST_FAIL=$((GHOST_FAIL + 1))
    done < "$all_refs"

    local registered_count
    registered_count=$(awk 'END { print NR }' "$valid_resolutions")
    rm -rf "$tmpdir"

    if [ "$ghost_count" -eq 0 ]; then
        echo -e "  ${GREEN}✅${NC} 幽灵决议检测通过——所有文档引用的 R-xxx 均在 resolutions.yaml 中有定义"
    fi
    echo -e "  ${BOLD}幽灵检测结果${NC}: ${GREEN}注册条目: ${registered_count}${NC} / ${RED}幽灵: ${GHOST_FAIL}${NC}"
}

# =============================================================================
# 函数: check_numbering_continuity [resolutions_yaml]
# 用途: 编号纪律检查（R-543-3）：1..max(注册) 范围内每个编号要么已注册、
#       要么有空号注释（豁免集合）。另检查反向冲突——空号注释不得指向已注册编号。
#       纯 resolutions.yaml 检查——不依赖文档，仓库侧 CI（GitHub Actions）也可执行（R-1052）。
# 输入: $1 — resolutions.yaml 路径
# 副作用: 更新 FAILED
# =============================================================================

check_numbering_continuity() {
    local yaml="$1"
    local CONT_FAIL=0

    log_info "── ${BOLD}编号连续性检查${NC}（R-543-3：编号必须注册或注释为空号）──"

    local valid_resolutions
    valid_resolutions=$(mktemp)
    # 提取纪律（PM 指令 2026-09-10 ①）：正则**定死** `R-[0-9]+`，由 sed 精确剥离前缀——
    # 不用二次 `grep -oE '[0-9]+'`（locale 敏感的越界匹配面，见文首纪律注释）。
    sed -nE 's/^ *R-([0-9]+):.*/\1/p' "$yaml" | sort -n | uniq > "$valid_resolutions"

    local exempt_nums
    exempt_nums=$(mktemp)
    build_exempt_nums "$yaml" "$exempt_nums"

    local max_num
    max_num=$(tail -1 "$valid_resolutions")
    if [ -z "$max_num" ]; then
        log_error "resolutions.yaml 中未找到任何注册决议（锚定模式 '^  R-[0-9]+:' 无匹配）"
        rm -f "$valid_resolutions" "$exempt_nums"
        exit 2
    fi

    # 正向: 每个编号必须注册或注释为空号
    # R-1~R-393: 预 v0.2.0 决议——记录于会议纪要，合法不要求注册（与幽灵检测豁免一致）
    local n
    for n in $(seq 1 "$max_num"); do
        if [ "$n" -le 393 ]; then continue; fi
        if grep -q "^$n$" "$valid_resolutions" 2>/dev/null; then continue; fi
        if grep -q "^$n$" "$exempt_nums" 2>/dev/null; then continue; fi
        echo -e "  ${RED}❌ R-$n${NC}: 编号断档——既未注册也无空号注释（R-543-3）"
        FAILED=$((FAILED + 1))
        CONT_FAIL=$((CONT_FAIL + 1))
    done

    # 反向: 空号注释不得指向已注册编号
    while IFS= read -r n; do
        if grep -q "^$n$" "$valid_resolutions" 2>/dev/null; then
            echo -e "  ${RED}❌ R-$n${NC}: 空号注释与注册冲突——已注册编号被声明为空号"
            FAILED=$((FAILED + 1))
            CONT_FAIL=$((CONT_FAIL + 1))
        fi
    done < "$exempt_nums"

    rm -f "$valid_resolutions" "$exempt_nums"

    if [ "$CONT_FAIL" -eq 0 ]; then
        echo -e "  ${GREEN}✅${NC} 编号连续性通过——R-394~R-$max_num（v0.2.0 起）全部注册或已注释空号"
    fi
    echo -e "  ${BOLD}连续性结果${NC}: ${GREEN}通过${NC} / ${RED}失败: $CONT_FAIL${NC}"
}

# =============================================================================
# 函数: print_summary
# 用途: 输出最终总结——包括耗时、检查项数、通过/失败统计、修复建议。
# =============================================================================

print_summary() {
    local elapsed
    elapsed=$(($(date +%s) - START_TIME))

    echo "──────────────────────────────"
    if [ $FAILED -eq 0 ]; then
        echo -e "${GREEN}${BOLD}✅ 决议传播完整性检查通过（两层验证）${NC}"
    else
        echo -e "${RED}${BOLD}❌ $FAILED 项未通过${NC}"
    fi
    echo "  总检查项: $CHECKS_TOTAL"
    echo "  层1（修改记录引用）: ${GREEN}$LAYER1_PASS 通过${NC} / ${RED}$LAYER1_FAIL 失败${NC}"
    echo "  层2（正文内容一致性）: ${GREEN}$LAYER2_PASS 通过${NC} / ${RED}$LAYER2_FAIL 失败${NC}"
    echo "  白名单绝缘（不在现行范围=归档/废弃/非现行）: $SKIPPED 项"
    echo "  耗时: ${elapsed}s"

    if [ $FAILED -gt 0 ]; then
        echo "修复方法:"
        echo "  层1 失败 → 在文件的'修改记录'表中添加对应决议编号（如 R-xxx）"
        echo "  层2 must_exist 失败 → 文档正文缺少必需内容——将决议内容写入文档正文对应章节"
        echo "  层2 must_not_exist 失败 → 文档正文仍包含已废弃概念——在正文中清除旧概念"
        echo "  详细模式: 加 --verbose 查看每步执行细节"
    fi
}

# =============================================================================
# 函数: validate_environment
# 用途: 自检——验证脚本运行所需的依赖和文件是否存在。
#       失败 → exit 2（脚本自身错误）
# =============================================================================

validate_environment() {
    log_verbose "自检: 验证运行环境..."

    # 检查必需命令
    for cmd in grep awk sed tail head wc date mktemp seq sort uniq find xargs tr; do
        if ! command -v "$cmd" >/dev/null 2>&1; then
            log_error "缺少必需命令: $cmd"
            exit 2
        fi
    done
    log_verbose "  命令依赖: 全部就绪 (grep, awk, sed, tail, head, wc, date, mktemp, seq, sort, uniq, find, xargs, tr)"

    # 检查 resolutions.yaml
    if [ ! -f "$RESOLUTIONS" ]; then
        log_error "resolutions.yaml 不存在: $RESOLUTIONS"
        log_error "用法: bash $SCRIPT_NAME [resolutions.yaml路径]"
        exit 2
    fi
    log_verbose "  配置文件: $RESOLUTIONS"

    # 检查 resolutions.yaml 基本格式
    if ! grep -qE '^resolutions:' "$RESOLUTIONS" 2>/dev/null; then
        log_error "resolutions.yaml 格式错误——缺少 'resolutions:' 顶级键"
        exit 2
    fi

    # 幽灵闸口专用清单在两种布局下都必须可读且结构合法；repo-only 不得跳过校验。
    local ghost_gate_nums
    ghost_gate_nums=$(mktemp)
    if ! append_ghost_gate_exemptions "$GHOST_EXEMPTIONS" "$ghost_gate_nums"; then
        rm -f "$ghost_gate_nums"
        exit 2
    fi
    if ! rm -f "$ghost_gate_nums"; then
        log_error "无法清理幽灵闸口校验临时文件"
        exit 2
    fi

    # 检查文档目录（R-1052: 仓库布局下开发文档不存在 → repo-only 显式降级，而非报错）
    if [ ! -d "$DOC_DIR" ]; then
        if [ "$REPO_ONLY" = true ]; then
            log_info "  文档目录: 不存在（仓库布局——GIT-RULES 规则5 排除 开发文档）"
            log_info "  → repo-only 模式: 编号连续性 + YAML 格式硬闸口；层1/层2/幽灵显式 SKIP"
        else
            log_error "文档目录不存在: $DOC_DIR（当前目录: $(pwd)）"
            log_error "提示: 请在项目根目录运行此脚本"
            exit 2
        fi
    else
        log_verbose "  文档目录: $DOC_DIR（存在）"
    fi

    # 统计决议数量
    local resolution_count
    resolution_count=$(grep -cE '^  R-[0-9]+:' "$RESOLUTIONS" 2>/dev/null || echo 0)
    log_verbose "  决议总数: $resolution_count"
}

# =============================================================================
# main — 脚本入口
# =============================================================================

main() {
    # 参数解析
    RESOLUTIONS="$DEFAULT_RESOLUTIONS"
    while [ $# -gt 0 ]; do
        case "$1" in
            --verbose|-v) VERBOSE=true; shift ;;
            --help|-h)    usage ;;
            --*)          log_error "未知选项: $1。使用 --help 查看用法。"; exit 2 ;;
            *)            RESOLUTIONS="$1"; shift ;;
        esac
    done

    # Banner
    echo ""
    echo -e "${BOLD}=== GoalOS 决议传播完整性检查（两层验证） ===${NC}"
    echo "  配置: $RESOLUTIONS"
    echo "  时间: $(date '+%Y-%m-%d %H:%M:%S')"
    echo ""

    # 自检
    validate_environment

    if [ "$REPO_ONLY" = true ]; then
        echo ""
        echo -e "  ${BOLD}模式${NC}: repo-only（仓库布局——开发文档不在仓库）"
        echo ""
    else
        echo -e "  ${BOLD}模式${NC}: 全量（工作区布局）"
        echo ""
    fi

    # 编号连续性（纯 yaml——所有模式均执行，R-1052）
    check_numbering_continuity "$RESOLUTIONS"

    # S 决议 token 完备性机检（纯 yaml——所有模式均执行；S'-31 增补, F-16 接线）
    check_s_token_coverage "$RESOLUTIONS"

    if [ "$REPO_ONLY" = true ]; then
        # 仓库布局（GitHub Actions）: 开发文档不在仓库（GIT-RULES 规则5）
        echo ""
        log_info "── ${YELLOW}[SKIP]${NC} 层1/层2/幽灵检测 —— 开发文档不在本仓库（GIT-RULES 规则5）──"
        log_info "  机制: 仓库侧强制编号连续性+YAML格式；完整两层验证由本地 make ci 硬闸口执行"
        log_info "  说明: 此 SKIP 是显式降级，不是静默跳过——见 docker-publish.yml 步骤注释"
        echo ""
    else
        # 执行两层检查 + 幽灵决议检测
        check_layer1 "$RESOLUTIONS"
        check_layer2 "$RESOLUTIONS"
        check_ghost_resolutions "$RESOLUTIONS"
    fi

    # 总结
    print_summary

    # 退出码: 0=全通过, 1=有未传播项
    if [ $FAILED -eq 0 ]; then
        exit 0
    else
        exit 1
    fi
}

main "$@"
