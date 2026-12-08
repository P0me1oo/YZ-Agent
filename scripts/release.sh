#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$ROOT_DIR"

usage() {
  cat >&2 <<'EOF'
用法:
  scripts/release.sh bump <v主.次.修订>
  scripts/release.sh verify <v主.次.修订> [期望完整提交SHA]
EOF
  exit 1
}

validate_semver() {
  local tag="${1:-}"
  if [[ ! "$tag" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
    echo "错误: 正式版本必须采用 v<主版本>.<次版本>.<修订号> 格式，当前值: ${tag}" >&2
    exit 1
  fi
}

cmd_bump() {
  local tag="${1:-}"
  validate_semver "$tag"

  sed -i -E "s/^VERSION \?= v[0-9]+\.[0-9]+\.[0-9]+$/VERSION ?= ${tag}/" Makefile
  sed -i -E "s/^([[:space:]]*version[[:space:]]*=[[:space:]]*\")v[0-9]+\.[0-9]+\.[0-9]+(\")/\1${tag}\2/" cmd/yz-agent/main.go cmd/xbctl/main.go

  grep -Fq "VERSION ?= ${tag}" Makefile
  grep -Fq "version       = \"${tag}\"" cmd/yz-agent/main.go
  grep -Fq "version   = \"${tag}\"" cmd/xbctl/main.go

  echo "已同步版本号至 ${tag}: Makefile, cmd/yz-agent/main.go, cmd/xbctl/main.go"
  if ! grep -Fq "## ${tag} " CHANGELOG.md; then
    echo "提示: CHANGELOG.md 尚未包含 '## ${tag} - YYYY-MM-DD' 小节，提交前请补齐" >&2
  fi
}

cmd_verify() {
  local tag="${1:-}"
  validate_semver "$tag"
  local expected_sha="${2:-}"
  if [[ -z "$expected_sha" ]]; then
    expected_sha=$(git rev-parse "refs/tags/${tag}^{commit}")
  fi

  local repo
  repo=$(gh repo view --json nameWithOwner --jq .nameWithOwner)

  local run_info run_id run_status run_conclusion
  run_info=$(gh run list -R "$repo" --workflow ci.yml --branch "$tag" --limit 1 --json databaseId,status,conclusion,url)
  run_id=$(jq -r '.[0].databaseId // empty' <<< "$run_info")
  if [[ -n "$run_id" ]]; then
    run_status=$(jq -r '.[0].status' <<< "$run_info")
    if [[ "$run_status" != "completed" ]]; then
      echo "等待发布流水线完成: run ${run_id} ..."
      gh run watch "$run_id" -R "$repo" --exit-status
    else
      run_conclusion=$(jq -r '.[0].conclusion' <<< "$run_info")
      if [[ "$run_conclusion" != "success" ]]; then
        echo "错误: 标签 ${tag} 最近一次流水线 ${run_id} 结果为 ${run_conclusion}" >&2
        exit 1
      fi
    fi
  fi

  local tmpdir
  tmpdir=$(mktemp -d /tmp/yz-agent-release-verify.XXXXXX)
  trap "rm -rf '${tmpdir}'" RETURN

  gh release download "$tag" -R "$repo" --dir "$tmpdir"

  local expected_files=(
    yz-agent-linux-amd64
    yz-agent-linux-arm64
    xboard-node-linux-amd64
    xboard-node-linux-arm64
    xbctl-linux-amd64
    xbctl-linux-arm64
    install.sh
    SHA256SUMS
    yz-agent-linux-amd64.buildinfo.txt
    yz-agent-linux-arm64.buildinfo.txt
    xbctl-linux-amd64.buildinfo.txt
    xbctl-linux-arm64.buildinfo.txt
  )
  for f in "${expected_files[@]}"; do
    if [[ ! -s "${tmpdir}/${f}" ]]; then
      echo "错误: 缺少公开 Release 附件或文件为空: ${f}" >&2
      exit 1
    fi
  done

  (cd "$tmpdir" && sha256sum -c SHA256SUMS)
  cmp "${tmpdir}/yz-agent-linux-amd64" "${tmpdir}/xboard-node-linux-amd64"
  cmp "${tmpdir}/yz-agent-linux-arm64" "${tmpdir}/xboard-node-linux-arm64"

  local go_bin
  go_bin=$(command -v go || echo "/root/sdk/go1.27.3/bin/go")
  for arch in amd64 arm64; do
    for name in yz-agent xbctl; do
      local bin="${tmpdir}/${name}-linux-${arch}"
      local info
      info=$("$go_bin" version -m "$bin")
      grep -Fq "vcs.revision=${expected_sha}" <<< "$info"
      grep -Fq "vcs.modified=false" <<< "$info"
      grep -Fq "GOOS=linux" <<< "$info"
      grep -Fq "GOARCH=${arch}" <<< "$info"
      grep -Fq "CGO_ENABLED=0" <<< "$info"
    done
  done

  if [[ "$(uname -s)" == "Linux" && "$(uname -m)" == "x86_64" ]]; then
    chmod +x "${tmpdir}/yz-agent-linux-amd64" "${tmpdir}/xbctl-linux-amd64"
    local agent_ver ctl_ver
    agent_ver=$("${tmpdir}/yz-agent-linux-amd64" -v)
    ctl_ver=$("${tmpdir}/xbctl-linux-amd64" -v)
    grep -Fq "yz-agent ${tag} (built " <<< "$agent_ver"
    grep -Fq "commit ${expected_sha})" <<< "$agent_ver"
    grep -Fq "xbctl ${tag} (built " <<< "$ctl_ver"
    grep -Fq "commit ${expected_sha})" <<< "$ctl_ver"
  fi

  local amd64_sha arm64_sha sums_sha
  amd64_sha=$(sha256sum "${tmpdir}/yz-agent-linux-amd64" | awk '{print $1}')
  arm64_sha=$(sha256sum "${tmpdir}/yz-agent-linux-arm64" | awk '{print $1}')
  sums_sha=$(sha256sum "${tmpdir}/SHA256SUMS" | awk '{print $1}')

  echo ""
  echo "公开 Release 12 份附件核验通过:"
  echo "- 版本: ${tag}"
  echo "- 固定提交: ${expected_sha}"
  [[ -n "$run_id" ]] && echo "- 流水线: https://github.com/${repo}/actions/runs/${run_id}"
  echo ""
  echo "| 文件 | SHA-256 |"
  echo "| --- | --- |"
  echo "| \`yz-agent-linux-amd64\` | \`${amd64_sha}\` |"
  echo "| \`yz-agent-linux-arm64\` | \`${arm64_sha}\` |"
  echo "| \`SHA256SUMS\` | \`${sums_sha}\` |"
}

case "${1:-}" in
  bump)
    shift
    cmd_bump "$@"
    ;;
  verify)
    shift
    cmd_verify "$@"
    ;;
  *)
    usage
    ;;
esac
