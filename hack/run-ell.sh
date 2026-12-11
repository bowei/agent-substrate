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

# Runs github.com/bowei/envoy-ll (ell) pinned by commit hash, building and
# caching the binary locally on first use.
#
# TODO: Pin ell via hack/tools/ell/go.mod and hack/run-tool.sh once
# github.com/bowei/envoy-ll aligns its go.mod module path (currently
# github.com/envoy-little-lang/ell) with its repository path and publishes
# tagged releases.

set -o errexit -o nounset -o pipefail

ELL_REPO="${ELL_REPO:-https://github.com/bowei/envoy-ll.git}"
ELL_COMMIT="${ELL_COMMIT:-aa74eebba8ea8b1ac823fe9a8fd3f4efab898051}"

PRINT_PATH=false
if [[ "${1:-}" == "--print-bin-path" ]]; then
  PRINT_PATH=true
  shift
fi

BUILD_TMP_DIR=""
cleanup() {
  if [[ -n "${BUILD_TMP_DIR}" && -d "${BUILD_TMP_DIR}" ]]; then
    rm -rf "${BUILD_TMP_DIR}"
  fi
}
trap cleanup EXIT

ELL_RESOLVED_BIN=""

ensure_ell_bin() {
  if [[ -n "${ELL_BIN:-}" ]]; then
    if [[ ! -x "${ELL_BIN}" ]]; then
      echo "ELL_BIN=${ELL_BIN} is not executable" >&2
      return 1
    fi
    ELL_RESOLVED_BIN="${ELL_BIN}"
    return 0
  fi

  local cache_root="${XDG_CACHE_HOME:-${HOME}/.cache}/substrate/ell"
  local bin_dir="${cache_root}/${ELL_COMMIT}"
  local bin_path="${bin_dir}/ell"

  if [[ -x "${bin_path}" ]]; then
    ELL_RESOLVED_BIN="${bin_path}"
    return 0
  fi

  mkdir -p "${bin_dir}"

  BUILD_TMP_DIR="$(mktemp -d "${cache_root}/.build-ell.XXXXXX")"

  echo "Building ell (${ELL_COMMIT:0:12}) from ${ELL_REPO}..." >&2
  git -C "${BUILD_TMP_DIR}" init -q
  git -C "${BUILD_TMP_DIR}" remote add origin "${ELL_REPO}"
  if ! git -C "${BUILD_TMP_DIR}" fetch -q --depth 1 origin "${ELL_COMMIT}" 2>/dev/null; then
    git -C "${BUILD_TMP_DIR}" fetch -q origin
  fi
  git -C "${BUILD_TMP_DIR}" checkout -q --detach "${ELL_COMMIT}"

  local tmp_bin="${BUILD_TMP_DIR}/ell"
  (
    cd "${BUILD_TMP_DIR}"
    go build -o "${tmp_bin}" ./cmd/ell
  )
  mv -f "${tmp_bin}" "${bin_path}"

  ELL_RESOLVED_BIN="${bin_path}"
}

ensure_ell_bin

if [[ "${PRINT_PATH}" == "true" ]]; then
  echo "${ELL_RESOLVED_BIN}"
  exit 0
fi

exec "${ELL_RESOLVED_BIN}" "$@"
