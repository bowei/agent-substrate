#!/usr/bin/env bash

# Copyright 2026 The Agent Substrate Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Compares effective Substrate Envoy (ingress and egress) configurations across
# two git revisions (default: upstream/main..WORKTREE) using atenet
# dump-envoy-config and github.com/bowei/envoy-ll (ell).

set -o errexit -o nounset -o pipefail

usage() {
  cat <<'EOF'
Usage: hack/diff-envoy-config.sh [flags]

Semantically compare Substrate's ingress and egress Envoy configurations across
a change using github.com/bowei/envoy-ll (ell).

Flags:
  --base <ref>         Base git ref (default: upstream/main, else origin/main, else main)
  --head <ref>         Head git ref or WORKTREE for current working tree (default: WORKTREE)
  --out <dir>          Output directory for .ell, .diff.txt, .diff.json, -diff.html, and summary.md
                       (default: new /tmp/envoy-diff.XXXXXX directory)
  --profile <name>     Profile to compare (repeatable; default: all profiles)
  --no-html            Skip generating interactive *-diff.html files
  --fail-on-diff       Exit with code 3 when any compared profile has semantic differences
  -h, --help           Show help
EOF
}

REPO_ROOT="$(git rev-parse --show-toplevel)"

default_base_ref() {
  local candidate
  for candidate in upstream/main origin/main main; do
    if git -C "${REPO_ROOT}" rev-parse --verify --quiet "${candidate}^{commit}" >/dev/null; then
      echo "${candidate}"
      return 0
    fi
  done
  echo "HEAD~1"
}

BASE_REF=""
HEAD_REF="WORKTREE"
OUT_DIR=""
NO_HTML=false
FAIL_ON_DIFF=false
PROFILES=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    --base)
      BASE_REF="${2:?--base requires a value}"
      shift 2
      ;;
    --head)
      HEAD_REF="${2:?--head requires a value}"
      shift 2
      ;;
    --out)
      OUT_DIR="${2:?--out requires a value}"
      shift 2
      ;;
    --profile)
      PROFILES+=("${2:?--profile requires a value}")
      shift 2
      ;;
    --no-html)
      NO_HTML=true
      shift
      ;;
    --fail-on-diff)
      FAIL_ON_DIFF=true
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown flag: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ -z "${BASE_REF}" ]]; then
  BASE_REF="$(default_base_ref)"
fi

if ! git -C "${REPO_ROOT}" rev-parse --verify --quiet "${BASE_REF}^{commit}" >/dev/null; then
  echo "Base ref ${BASE_REF} does not resolve to a commit" >&2
  exit 1
fi
BASE_SHA="$(git -C "${REPO_ROOT}" rev-parse --short "${BASE_REF}^{commit}")"

if [[ "${HEAD_REF}" != "WORKTREE" ]]; then
  if ! git -C "${REPO_ROOT}" rev-parse --verify --quiet "${HEAD_REF}^{commit}" >/dev/null; then
    echo "Head ref ${HEAD_REF} does not resolve to a commit" >&2
    exit 1
  fi
  HEAD_SHA="$(git -C "${REPO_ROOT}" rev-parse --short "${HEAD_REF}^{commit}")"
else
  HEAD_SHA="worktree ($(git -C "${REPO_ROOT}" rev-parse --short HEAD))"
fi

if [[ -z "${OUT_DIR}" ]]; then
  OUT_DIR="$(mktemp -d /tmp/envoy-diff.XXXXXX)"
else
  mkdir -p "${OUT_DIR}"
fi
mkdir -p "${OUT_DIR}/base" "${OUT_DIR}/head"

TMP_DIR="$(mktemp -d /tmp/envoy-diff-wt.XXXXXX)"
BASE_WT="${TMP_DIR}/base-wt"
HEAD_WT=""

cleanup() {
  if [[ -d "${BASE_WT}" ]]; then
    git -C "${REPO_ROOT}" worktree remove --force "${BASE_WT}" >/dev/null 2>&1 || true
  fi
  if [[ -n "${HEAD_WT}" && -d "${HEAD_WT}" ]]; then
    git -C "${REPO_ROOT}" worktree remove --force "${HEAD_WT}" >/dev/null 2>&1 || true
  fi
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

# Resolve ell binary up front so build errors fail loudly before diffing.
ELL_BIN="$("${REPO_ROOT}/hack/run-ell.sh" --print-bin-path)"
if [[ ! -x "${ELL_BIN}" ]]; then
  echo "Failed to resolve ell binary" >&2
  exit 1
fi

echo "Preparing worktree for base (${BASE_REF} @ ${BASE_SHA})..." >&2
git -C "${REPO_ROOT}" worktree add --quiet --detach "${BASE_WT}" "${BASE_REF}"

if [[ "${HEAD_REF}" == "WORKTREE" ]]; then
  HEAD_DIR="${REPO_ROOT}"
else
  HEAD_WT="${TMP_DIR}/head-wt"
  echo "Preparing worktree for head (${HEAD_REF} @ ${HEAD_SHA})..." >&2
  git -C "${REPO_ROOT}" worktree add --quiet --detach "${HEAD_WT}" "${HEAD_REF}"
  HEAD_DIR="${HEAD_WT}"
fi

echo "Building atenet for head..." >&2
ATENET_HEAD="${TMP_DIR}/atenet-head"
(
  cd "${HEAD_DIR}"
  go build -o "${ATENET_HEAD}" ./cmd/atenet
)

BASE_HAS_DUMPER=false
ATENET_BASE=""
if [[ -f "${BASE_WT}/cmd/atenet/internal/router/dump.go" ]]; then
  BASE_HAS_DUMPER=true
  echo "Building atenet for base..." >&2
  ATENET_BASE="${TMP_DIR}/atenet-base"
  (
    cd "${BASE_WT}"
    go build -o "${ATENET_BASE}" ./cmd/atenet
  )
else
  echo "Note: base (${BASE_REF} @ ${BASE_SHA}) predates 'atenet dump-envoy-config'; egress profiles will be diffed in full and ingress profiles will diff static bootstrap only." >&2
fi

if [[ ${#PROFILES[@]} -eq 0 ]]; then
  while IFS= read -r line; do
    [[ -n "${line}" ]] && PROFILES+=("${line}")
  done < <("${ATENET_HEAD}" dump-envoy-config --list-profiles)
fi

summarize_diff_json() {
  local json_path="$1"
  if command -v python3 >/dev/null 2>&1; then
    python3 - "${json_path}" <<'PY'
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as f:
    data = json.load(f)
diffs = data.get("differences") or []
summary = data.get("summary") or f"{len(diffs)} difference(s)"
print(summary.replace("|", "\\|"))
PY
    return 0
  fi
  echo "semantic differences detected"
}

SUMMARY_MD="${OUT_DIR}/summary.md"
{
  echo "# Envoy Configuration Diff"
  echo
  echo "- **Base**: \`${BASE_REF}\` (\`${BASE_SHA}\`)"
  echo "- **Head**: \`${HEAD_REF}\` (\`${HEAD_SHA}\`)"
  echo "- **Artifacts**: \`${OUT_DIR}\`"
  echo
  echo "| Profile | Scope | Status | Summary | Artifacts |"
  echo "| --- | --- | --- | --- | --- |"
} > "${SUMMARY_MD}"

ANY_CHANGED=false

for profile in "${PROFILES[@]}"; do
  scope="full"
  dump_format="config-dump"
  ext=".configdump.json"

  if [[ "${BASE_HAS_DUMPER}" == "true" ]]; then
    "${ATENET_BASE}" dump-envoy-config --repo "${BASE_WT}" --profile "${profile}" --format config-dump -o "${OUT_DIR}/base/${profile}${ext}"
    "${ATENET_HEAD}" dump-envoy-config --repo "${HEAD_DIR}" --profile "${profile}" --format config-dump -o "${OUT_DIR}/head/${profile}${ext}"
  elif [[ "${profile}" == egress-* ]]; then
    # Egress is pure manifest + overlays, so the head dumper can render base's manifests directly.
    "${ATENET_HEAD}" dump-envoy-config --repo "${BASE_WT}" --profile "${profile}" --format config-dump -o "${OUT_DIR}/base/${profile}${ext}"
    "${ATENET_HEAD}" dump-envoy-config --repo "${HEAD_DIR}" --profile "${profile}" --format config-dump -o "${OUT_DIR}/head/${profile}${ext}"
  else
    # Ingress dynamic xDS depends on base's Go code, which predates dump-envoy-config;
    # fall back to diffing the static bootstrap ConfigMap.
    scope="bootstrap-only (base lacks dumper)"
    dump_format="bootstrap"
    ext=".bootstrap.yaml"
    "${ATENET_HEAD}" dump-envoy-config --repo "${BASE_WT}" --profile "${profile}" --format "${dump_format}" -o "${OUT_DIR}/base/${profile}${ext}"
    "${ATENET_HEAD}" dump-envoy-config --repo "${HEAD_DIR}" --profile "${profile}" --format "${dump_format}" -o "${OUT_DIR}/head/${profile}${ext}"
  fi

  "${ELL_BIN}" decompile "${OUT_DIR}/base/${profile}${ext}" -o "${OUT_DIR}/base/${profile}.ell"
  "${ELL_BIN}" decompile "${OUT_DIR}/head/${profile}${ext}" -o "${OUT_DIR}/head/${profile}.ell"

  diff_rc=0
  "${ELL_BIN}" diff --json "${OUT_DIR}/base/${profile}.ell" "${OUT_DIR}/head/${profile}.ell" > "${OUT_DIR}/${profile}.diff.json" || diff_rc=$?

  case "${diff_rc}" in
    0)
      echo "| \`${profile}\` | ${scope} | unchanged | equivalent | \`${profile}.ell\` |" >> "${SUMMARY_MD}"
      ;;
    3)
      ANY_CHANGED=true
      txt_rc=0
      "${ELL_BIN}" diff "${OUT_DIR}/base/${profile}.ell" "${OUT_DIR}/head/${profile}.ell" > "${OUT_DIR}/${profile}.diff.txt" || txt_rc=$?
      if [[ "${txt_rc}" -ne 0 && "${txt_rc}" -ne 3 ]]; then
        echo "ell diff (text) failed for ${profile} with exit code ${txt_rc}" >&2
        exit "${txt_rc}"
      fi

      artifact_links="\`${profile}.diff.txt\`"
      if [[ "${NO_HTML}" == "false" ]]; then
        html_rc=0
        "${ELL_BIN}" diff --html -o "${OUT_DIR}/${profile}-diff.html" "${OUT_DIR}/base/${profile}.ell" "${OUT_DIR}/head/${profile}.ell" || html_rc=$?
        if [[ "${html_rc}" -ne 0 && "${html_rc}" -ne 3 ]]; then
          echo "ell diff --html failed for ${profile} with exit code ${html_rc}" >&2
          exit "${html_rc}"
        fi
        artifact_links="\`${profile}-diff.html\`, \`${profile}.diff.txt\`"
      fi

      summary_text="$(summarize_diff_json "${OUT_DIR}/${profile}.diff.json")"
      echo "| \`${profile}\` | ${scope} | **changed** | ${summary_text} | ${artifact_links} |" >> "${SUMMARY_MD}"
      ;;
    *)
      echo "ell diff --json failed for ${profile} with exit code ${diff_rc}" >&2
      exit "${diff_rc}"
      ;;
  esac
done

cat "${SUMMARY_MD}"

if [[ "${ANY_CHANGED}" == "true" && "${FAIL_ON_DIFF}" == "true" ]]; then
  exit 3
fi
