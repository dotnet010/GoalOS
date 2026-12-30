#!/usr/bin/env bash
# build_release_artifacts.sh — GoalOS 统一发布产物构建与打包脚本（唯一实现源）。
#
# 单一脚本供 Makefile（release / release-artifacts）、docker-publish.yml release 作业与
# internal/releasecheck 发布冒烟测试共同调用：
#   - 每个目标独立 staging 目录，直接以最终目标文件名编译 goalos-daemon 与 goalos（CLI）；
#   - 枚举 plugins/<type>/<name>/plugin.json（全部插件类型），构建对应插件最终目标二进制到
#     staging 最终路径（Windows 为 .exe 产物、manifest binary 保持无后缀逻辑名；Linux/麒麟裸名）；
#   - 所有二进制落盘完成后调用 scripts/update_plugin_signatures.go -root <stage>/plugins -goos <goos>
#     对精确最终目标构建字节签名（任一失败即终止，绝不部分签名放行）；
#   - 归档为无外层包装目录的 .tar.gz / .zip。
#   - Kylin 外包名保持 goalos-kylin-v10-sp1-amd64.tar.gz，内部 daemon/CLI 名为 goalos-daemon / goalos。
#
# 用法:
#   bash scripts/build_release_artifacts.sh [--out DIR] [--target SPEC ...] [--targets "SPEC ..."]
#   SPEC: linux/amd64 | linux/arm64 | darwin/amd64 | darwin/arm64 | windows/amd64 | kylin
#   不带 --target/--targets 时默认构建全部六个发布目标到 --out（默认 dist）。
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

usage() {
  printf '%s\n' \
    'Usage: bash scripts/build_release_artifacts.sh [--out DIR] [--target SPEC ...] [--targets "SPEC ..."]' \
    'SPEC: linux/amd64 | linux/arm64 | darwin/amd64 | darwin/arm64 | windows/amd64 | kylin' \
    'Default (no --target): build all six release targets into --out (default ./dist).'
}

to_native() {
  if command -v cygpath >/dev/null 2>&1; then
    cygpath -m "$1"
  else
    printf '%s\n' "$1"
  fi
}

OUT_DIR=""
TARGET_SPECS=()

while [ "$#" -gt 0 ]; do
  case "$1" in
    --out)
      [ "$#" -ge 2 ] || { echo "build_release_artifacts: --out requires a value" >&2; exit 2; }
      OUT_DIR="$2"
      shift 2
      ;;
    --target)
      [ "$#" -ge 2 ] || { echo "build_release_artifacts: --target requires a value" >&2; exit 2; }
      TARGET_SPECS+=("$2")
      shift 2
      ;;
    --targets)
      [ "$#" -ge 2 ] || { echo "build_release_artifacts: --targets requires a value" >&2; exit 2; }
      for spec in ${2//,/ }; do
        TARGET_SPECS+=("$spec")
      done
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "build_release_artifacts: unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

command -v go >/dev/null 2>&1 || { echo "build_release_artifacts: go toolchain not found in PATH" >&2; exit 1; }

if [ -z "$OUT_DIR" ]; then
  OUT_DIR="$REPO_ROOT/dist"
fi
mkdir -p "$OUT_DIR"
OUT_DIR="$(to_native "$(cd "$OUT_DIR" && pwd)")"

if [ "${#TARGET_SPECS[@]}" -eq 0 ]; then
  TARGET_SPECS=("darwin/amd64" "darwin/arm64" "linux/amd64" "linux/arm64" "windows/amd64" "kylin")
fi

WORK_DIR="$(mktemp -d)"
WORK_DIR="$(to_native "$WORK_DIR")"
trap 'rm -rf "$WORK_DIR"' EXIT INT TERM

GOEXE="$(go env GOEXE)"
ARCHIVE_TOOL="$WORK_DIR/release_archive$GOEXE"
TOOLCHECK="$WORK_DIR/toolcheck$GOEXE"

cd "$REPO_ROOT"
CGO_ENABLED=0 go build -trimpath -buildvcs=false -o "$ARCHIVE_TOOL" ./scripts/release_archive
CGO_ENABLED=0 go build -trimpath -buildvcs=false -o "$TOOLCHECK" ./scripts/toolcheck

shopt -s nullglob
SOURCE_MANIFESTS=(plugins/*/*/plugin.json)
shopt -u nullglob
if [ "${#SOURCE_MANIFESTS[@]}" -eq 0 ]; then
  echo "build_release_artifacts: no plugin manifests found under plugins/<type>/<name>/plugin.json (refuse to ship zero-plugin release)" >&2
  exit 1
fi

build_one_target() {
  local spec="$1"
  local goos goarch pkg_name format build_tags binext
  case "$spec" in
    linux/amd64)
      goos="linux"; goarch="amd64"; pkg_name="linux-amd64"; format="tar.gz"; build_tags=""; binext=""
      ;;
    linux/arm64)
      goos="linux"; goarch="arm64"; pkg_name="linux-arm64"; format="tar.gz"; build_tags=""; binext=""
      ;;
    darwin/amd64)
      goos="darwin"; goarch="amd64"; pkg_name="darwin-amd64"; format="tar.gz"; build_tags=""; binext=""
      ;;
    darwin/arm64)
      goos="darwin"; goarch="arm64"; pkg_name="darwin-arm64"; format="tar.gz"; build_tags=""; binext=""
      ;;
    windows/amd64)
      goos="windows"; goarch="amd64"; pkg_name="windows-amd64"; format="zip"; build_tags=""; binext=".exe"
      ;;
    kylin|kylin/amd64|kylin-v10-sp1-amd64)
      goos="linux"; goarch="amd64"; pkg_name="kylin-v10-sp1-amd64"; format="tar.gz"; build_tags="xinchuang"; binext=""
      ;;
    *)
      echo "build_release_artifacts: unsupported target spec: $spec" >&2
      exit 2
      ;;
  esac

  local stage="$WORK_DIR/stage_$pkg_name"
  rm -rf "$stage"
  mkdir -p "$stage"

  local build_flags=(-trimpath -buildvcs=false "-ldflags=-s -w")
  if [ -n "$build_tags" ]; then
    build_flags+=(-tags "$build_tags")
  fi

  echo "=== Building release target $spec ($goos/$goarch tags=${build_tags:-none}) ==="
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build "${build_flags[@]}" -o "$stage/goalos-daemon$binext" ./cmd/goalos/
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build "${build_flags[@]}" -o "$stage/goalos$binext" ./cmd/goalos-cli/

  for manifest in "${SOURCE_MANIFESTS[@]}"; do
    local plugin_name plugin_type manifest_name manifest_type manifest_binary rel_bin dest_rel bin_base src_name dest_bin manifest_dest
    plugin_name="$(basename "$(dirname "$manifest")")"
    plugin_type="$(basename "$(dirname "$(dirname "$manifest")")")"
    if ! manifest_name="$("$TOOLCHECK" jsonfield "$manifest" name)"; then
      echo "build_release_artifacts: failed to read name from $manifest" >&2
      exit 1
    fi
    if [ -z "$manifest_name" ] || [ "$manifest_name" != "$plugin_name" ]; then
      echo "build_release_artifacts: manifest name mismatch in $manifest: field=$manifest_name dir=$plugin_name" >&2
      exit 1
    fi
    if ! manifest_type="$("$TOOLCHECK" jsonfield "$manifest" type)"; then
      echo "build_release_artifacts: failed to read type from $manifest" >&2
      exit 1
    fi
    if ! manifest_binary="$("$TOOLCHECK" jsonfield "$manifest" binary)"; then
      echo "build_release_artifacts: failed to read binary from $manifest" >&2
      exit 1
    fi
    if [ -z "$manifest_type" ] || [ "$manifest_type" != "$plugin_type" ]; then
      echo "build_release_artifacts: manifest type mismatch in $manifest: field=$manifest_type dir=$plugin_type" >&2
      exit 1
    fi
    if [ -z "$manifest_binary" ]; then
      echo "build_release_artifacts: empty binary field in $manifest" >&2
      exit 1
    fi
    rel_bin="${manifest_binary#./}"
    rel_bin="${rel_bin//\\//}"
    case "/$rel_bin/" in
      *"/../"*|//*)
        echo "build_release_artifacts: unsafe binary path in $manifest: $manifest_binary" >&2
        exit 1
        ;;
    esac
    if [ -z "$rel_bin" ] || [ "$rel_bin" = "." ]; then
      echo "build_release_artifacts: invalid binary path in $manifest: $manifest_binary" >&2
      exit 1
    fi

    dest_rel="$rel_bin"
    if [ "$goos" = "windows" ]; then
      case "$dest_rel" in
        *.[eE][xX][eE]) ;;
        *) dest_rel="${dest_rel}.exe" ;;
      esac
    fi

    bin_base="$(basename "$dest_rel")"
    src_name="$bin_base"
    case "$src_name" in
      *.[eE][xX][eE]) src_name="${src_name:0:${#src_name}-4}" ;;
    esac
    if [ -z "$src_name" ] || [ ! -d "cmd/$src_name" ]; then
      echo "build_release_artifacts: cannot resolve plugin source package cmd/$src_name for $manifest (binary=$manifest_binary)" >&2
      exit 1
    fi

    dest_bin="$stage/plugins/$plugin_type/$plugin_name/$dest_rel"
    manifest_dest="$stage/plugins/$plugin_type/$plugin_name/plugin.json"
    mkdir -p "$(dirname "$dest_bin")"
    CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build "${build_flags[@]}" -o "$dest_bin" "./cmd/$src_name"
    cp "$manifest" "$manifest_dest"
  done

  # 精确最终目标字节签名（fail-closed；不得之后再修改任何插件二进制）。
  CGO_ENABLED=0 go run scripts/update_plugin_signatures.go -root "$stage/plugins" -goos "$goos"

  local archive_path="$OUT_DIR/goalos-$pkg_name.$format"
  "$ARCHIVE_TOOL" -format "$format" -src "$stage" -out "$archive_path"
  if [ ! -s "$archive_path" ]; then
    echo "build_release_artifacts: archive missing or empty after packaging: $archive_path" >&2
    exit 1
  fi
  echo "Packaged $archive_path"
}

for target_spec in "${TARGET_SPECS[@]}"; do
  if [ -z "$target_spec" ]; then
    echo "build_release_artifacts: empty target spec" >&2
    exit 2
  fi
  build_one_target "$target_spec"
done
