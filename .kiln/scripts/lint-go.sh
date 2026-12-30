#!/usr/bin/env bash
set -euo pipefail

MOD="${MOD:-github.com/hewenyu/kilnflow.dev}"
TARGETS="${TARGETS:-darwin/arm64 darwin/amd64 linux/arm64 linux/amd64 windows/amd64 windows/arm64}"
GOLANGCI_TOOL="${GOLANGCI_TOOL:--modfile=tools/golangci/go.mod golangci-lint}"
CROSS_LINTERS="${CROSS_LINTERS:-govet,unconvert,ineffassign,errcheck,gosec}"

read -r -a tool_args <<< "$GOLANGCI_TOOL"
bin="$(env -u GOOS -u GOARCH go tool -n "${tool_args[@]}")"

detect_cgroup_cpus() {
  local root="${1:-/sys/fs/cgroup}"
  local quota="" period=""
  if [ -r "$root/cpu.max" ]; then
    read -r quota period _ <"$root/cpu.max" || true
  elif [ -r "$root/cpu/cpu.cfs_quota_us" ] && [ -r "$root/cpu/cpu.cfs_period_us" ]; then
    read -r quota _ <"$root/cpu/cpu.cfs_quota_us" || true
    read -r period _ <"$root/cpu/cpu.cfs_period_us" || true
  fi
  case "$quota:$period" in
    *[!0-9:]*|:*|*:) return 1 ;;
  esac
  if [ "$quota" -le 0 ] || [ "$period" -le 0 ]; then
    return 1
  fi
  local c=$((quota / period))
  if [ "$c" -lt 1 ]; then
    c=1
  fi
  echo "$c"
}

cpus="${GOMAXPROCS:-${KILN_CPU_COUNT:-}}"
case "$cpus" in
  ''|*[!0-9]*|0)
    host_cpus="$(getconf _NPROCESSORS_ONLN 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null || echo 2)"
    cpus="$host_cpus"
    if cg_cpus="$(detect_cgroup_cpus /sys/fs/cgroup)" && [ "$cg_cpus" -lt "$cpus" ]; then
      cpus="$cg_cpus"
    fi
    ;;
esac

jobs="${LINT_JOBS:-}"
if [ -z "$jobs" ]; then
  jobs=$((cpus / 2))
fi
case "$jobs" in
  ''|*[!0-9]*|0) jobs=1 ;;
esac

per_job_cpus=$((cpus / jobs))
if [ "$per_job_cpus" -lt 1 ]; then
  per_job_cpus=1
fi

read -r -a target_list <<< "$TARGETS"
host="$(env -u GOOS -u GOARCH go env GOOS)/$(env -u GOOS -u GOARCH go env GOARCH)"
primary=""
for p in "${target_list[@]}"; do
  if [ "$p" = "$host" ]; then
    primary="$p"
    break
  fi
done
if [ -z "$primary" ]; then
  primary="${target_list[0]}"
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

platform_files() {
  GOOS="${1%/*}" GOARCH="${1#*/}" go list -f '{{.ImportPath}} {{.GoFiles}} {{.CgoFiles}} {{.TestGoFiles}} {{.XTestGoFiles}}' ./... | LC_ALL=C sort
}

platform_files "$primary" >"$tmp/base.files"

lint_target() {
  local p="$1"
  local idx="$2"
  local parallel_flag="$3"
  local os="${p%/*}"
  local arch="${p#*/}"
  local run_args=(run "--concurrency=$per_job_cpus")
  if [ -n "$parallel_flag" ]; then
    run_args+=("$parallel_flag")
  fi

  if [ "$p" = "$primary" ]; then
    GOOS="$os" GOARCH="$arch" "$bin" "${run_args[@]}" ./...
    return $?
  fi

  local rc=0
  GOOS="$os" GOARCH="$arch" "$bin" "${run_args[@]}" --enable-only "$CROSS_LINTERS" ./... || rc=1
  # 调用方用 || 汇总失败，函数内的命令不会因 set -e 自动退出。
  platform_files "$p" >"$tmp/plat.$idx" || return 1
  LC_ALL=C comm -13 "$tmp/base.files" "$tmp/plat.$idx" | awk -v mod="$MOD" '{
    pkg = $1
    if (pkg == mod) print "."
    else if (index(pkg, mod "/") == 1) print "." substr(pkg, length(mod) + 1)
  }' | LC_ALL=C sort -u >"$tmp/extra.$idx" || return 1
  local extra_pkgs=()
  while IFS= read -r pkg; do
    [ -n "$pkg" ] && extra_pkgs+=("$pkg")
  done <"$tmp/extra.$idx"
  if [ "${#extra_pkgs[@]}" -gt 0 ]; then
    GOOS="$os" GOARCH="$arch" "$bin" "${run_args[@]}" "${extra_pkgs[@]}" || rc=1
  fi
  return "$rc"
}

if [ "$jobs" -le 1 ]; then
  status=0
  idx=0
  for p in "${target_list[@]}"; do
    idx=$((idx + 1))
    echo "golangci-lint run ./... (GOOS/GOARCH=$p)"
    lint_target "$p" "$idx" "" || status=1
  done
  exit "$status"
fi

idx=0
running=0
for p in "${target_list[@]}"; do
  idx=$((idx + 1))
  (
    rc=0
    lint_target "$p" "$idx" "--allow-parallel-runners" >"$tmp/out.$idx" 2>&1 || rc=$?
    echo "$rc" >"$tmp/status.$idx"
  ) &
  running=$((running + 1))
  if [ "$running" -ge "$jobs" ]; then
    wait
    running=0
  fi
done
wait

status=0
idx=0
for p in "${target_list[@]}"; do
  idx=$((idx + 1))
  echo "golangci-lint run ./... (GOOS/GOARCH=$p)"
  cat "$tmp/out.$idx"
  [ "$(cat "$tmp/status.$idx")" = 0 ] || status=1
done
exit "$status"
