#!/usr/bin/env bash
# =============================================================================
# check_test_pyramid.sh——Test Pyramid 分层与车道机检薄封装（核心判定=Go internal/test_pyramid，CLI 在 scripts/test_pyramid_cli，核心逻辑在 internal/test_pyramid）
#
# 覆盖闸口（全部 fail-closed）：
#   1. scripts/test_pyramid_registry.yaml 严格解析（未知字段/重复键/多文档/非法枚举/重复名全拒）；
#      与 scope 目录 *_test.go 的 AST 顶层测试函数精确双向比对（未分类/幽灵 stale/文件漂移/build tag goos 不符全红）；
#      specialized 测试函数体必须含 os.Getenv 门禁 + t.Skip（默认关闭，防漏 -skip 时在开发机建账户）。
#   2. 例行 lane 零泄漏：Makefile 与所有 workflow 的 env/内联 run 不得设置 S-266 专项 env 门禁，Makefile ci 必须调用本脚本；
#      Makefile race prototype 必须配方期 fail-closed 派生 --skip-regex 并非空条件追加 -skip（保留 RACE_PACKAGE_FLAGS/-count=1/-timeout 60s）；
#      windows-daily 例行完整 prototype 的 -skip 正则只由本脚本 --skip-regex 产出、精确排除注册 specialized 集，
#      且保留 5 次运行、零 SKIP、DependencyLoad PASS、<=30s 预算与精确 PASS 集核验（--routine-log）。
#   3. S-266 专项 CI 契约（见 internal/test_pyramid/lanes.go）：只允许 windows-daily.yml 内 s266-characterization job
#      在 job 级 if: ${{ github.event_name == 'workflow_dispatch' }} 下无条件执行全部 5 步（无 inputs、无 hypothesis 步、
#      无 continue-on-error、contents:read、15m、checkout 核对 HEAD==GITHUB_SHA）；独立 s266_winlogon_specialized.yml
#      或任何其它 workflow 调用 run_s266_specialized.sh 均判红；run_s266_specialized.sh 两种模式契约均保留核验。
#
# 用法（路径相对仓库根；脚本内部会 cd 到仓库根执行 Go 工具，兼容 Git Bash 与 Linux bash，无 GNU 专有选项）：
#   bash scripts/check_test_pyramid.sh                         # 完整机检（make ci / windows-daily / docker-publish）
#   bash scripts/check_test_pyramid.sh --skip-regex            # 机检通过后输出一行宿主 GOOS 的 specialized 排除正则（无适用项为 ^$，失败时 stdout 为空）
#   bash scripts/check_test_pyramid.sh --routine-log <file>    # 机检通过后核验单次例行 prototype go test -v 日志
#
# 退出码：0=通过；1=机检/日志核验失败；2=参数或工具构建错误。
# =============================================================================
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
MODULE_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT
PYRAMID_BIN="$TMP_DIR/test_pyramid_cli"

if ! (cd "$MODULE_ROOT" && go build -o "$PYRAMID_BIN" ./scripts/test_pyramid_cli/); then
    echo "check_test_pyramid: test_pyramid_cli 构建失败（go 工具链面）" >&2
    exit 2
fi

mode="${1:-}"
case "$mode" in
    "")
        (cd "$MODULE_ROOT" && "$PYRAMID_BIN" testpyramid check -root .)
        rc=$?
        exit "$rc"
        ;;
    --skip-regex)
        if [ "$#" -ne 1 ]; then
            echo "usage: $0 [--skip-regex | --routine-log <file>]" >&2
            exit 2
        fi
        (cd "$MODULE_ROOT" && "$PYRAMID_BIN" testpyramid check -root . -skip-regex)
        rc=$?
        exit "$rc"
        ;;
    --routine-log)
        if [ "$#" -ne 2 ]; then
            echo "usage: $0 --routine-log <repo-root-relative-log-file>" >&2
            exit 2
        fi
        (cd "$MODULE_ROOT" && "$PYRAMID_BIN" testpyramid check -root . -routine-log "$2")
        rc=$?
        exit "$rc"
        ;;
    *)
        echo "unknown argument: $mode" >&2
        echo "usage: $0 [--skip-regex | --routine-log <file>]" >&2
        exit 2
        ;;
esac
