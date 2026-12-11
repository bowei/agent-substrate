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

# Runs Substrate's Envoy dataplane image locally (without Kubernetes or
# deploying Substrate) to either validate configs (`envoy --mode validate`) or
# boot live ingress/egress Envoy containers and inspect their live /config_dump
# and ADS endpoints with github.com/bowei/envoy-ll (ell).

set -o errexit -o nounset -o pipefail

usage() {
  cat <<'EOF'
Usage: hack/local-envoy-check.sh [flags]

Validate or run Substrate's Envoy proxies locally against dummy certificates
and a standalone --xds-only atenet server, without deploying Substrate.

Flags:
  --mode <validate|live>       Mode to run (default: validate)
  --proxy <all|ingress|egress> Which proxy to check (default: all)
  --ingress-profile <name>     Ingress profile (default: ingress-default)
  --egress-profile <name>      Egress profile (default: egress-default)
  --image <ref>                Envoy dataplane Docker image (default: envoy-dataplane:local)
  --rebuild                    Force rebuilding the envoy-dataplane image from cmd/dataplane/envoy
  --out <dir>                  Directory for live .ell dumps and fidelity diffs
                               (default: new /tmp/local-envoy-check.XXXXXX in live mode)
  -h, --help                   Show help
EOF
}

REPO_ROOT="$(git rev-parse --show-toplevel)"

MODE="validate"
PROXY="all"
INGRESS_PROFILE="ingress-default"
EGRESS_PROFILE="egress-default"
IMAGE="envoy-dataplane:local"
REBUILD=false
OUT_DIR=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode)
      MODE="${2:?--mode requires a value}"
      shift 2
      ;;
    --proxy)
      PROXY="${2:?--proxy requires a value}"
      shift 2
      ;;
    --ingress-profile)
      INGRESS_PROFILE="${2:?--ingress-profile requires a value}"
      shift 2
      ;;
    --egress-profile)
      EGRESS_PROFILE="${2:?--egress-profile requires a value}"
      shift 2
      ;;
    --image)
      IMAGE="${2:?--image requires a value}"
      shift 2
      ;;
    --rebuild)
      REBUILD=true
      shift
      ;;
    --out)
      OUT_DIR="${2:?--out requires a value}"
      shift 2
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

case "${MODE}" in
  validate|live) ;;
  *)
    echo "Invalid --mode ${MODE}: want validate or live" >&2
    exit 2
    ;;
esac

case "${PROXY}" in
  all|ingress|egress) ;;
  *)
    echo "Invalid --proxy ${PROXY}: want all, ingress, or egress" >&2
    exit 2
    ;;
esac

if ! command -v docker >/dev/null 2>&1; then
  echo "docker is required for hack/local-envoy-check.sh" >&2
  exit 1
fi
if ! command -v openssl >/dev/null 2>&1; then
  echo "openssl is required to generate dummy TLS certificates" >&2
  exit 1
fi

WORK_DIR="$(mktemp -d /tmp/local-envoy-work.XXXXXX)"
if [[ "${MODE}" == "live" ]]; then
  if [[ -z "${OUT_DIR}" ]]; then
    OUT_DIR="$(mktemp -d /tmp/local-envoy-check.XXXXXX)"
  else
    mkdir -p "${OUT_DIR}"
  fi
fi

PIDS=()
CONTAINERS=()

cleanup() {
  local cid pid
  for cid in "${CONTAINERS[@]}"; do
    docker rm -f "${cid}" >/dev/null 2>&1 || true
  done
  for pid in "${PIDS[@]}"; do
    kill "${pid}" >/dev/null 2>&1 || true
    wait "${pid}" >/dev/null 2>&1 || true
  done
  rm -rf "${WORK_DIR}"
}
trap cleanup EXIT

ensure_envoy_image() {
  if [[ "${REBUILD}" == "true" ]] || ! docker image inspect "${IMAGE}" >/dev/null 2>&1; then
    echo "Building ${IMAGE} from cmd/dataplane/envoy..." >&2
    docker buildx build --load -t "${IMAGE}" "${REPO_ROOT}/cmd/dataplane/envoy"
  fi
}

generate_dummy_certs() {
  local run_dir="${WORK_DIR}/run"
  mkdir -p \
    "${run_dir}/servicedns.podcert.ate.dev" \
    "${run_dir}/podidentity.podcert.ate.dev" \
    "${run_dir}/actor-id-ca-certs" \
    "${run_dir}/egress-upstream-ca"

  local cert="${WORK_DIR}/dummy.crt"
  local key="${WORK_DIR}/dummy.key"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
    -nodes -days 1 -subj "/CN=substrate-local-check" \
    -keyout "${key}" -out "${cert}" >/dev/null 2>&1

  local bundle="${WORK_DIR}/dummy-bundle.pem"
  cat "${cert}" "${key}" > "${bundle}"

  cp "${bundle}" "${run_dir}/servicedns.podcert.ate.dev/credential-bundle.pem"
  cp "${cert}"   "${run_dir}/servicedns.podcert.ate.dev/trust-bundle.pem"
  cp "${bundle}" "${run_dir}/podidentity.podcert.ate.dev/credential-bundle.pem"
  cp "${cert}"   "${run_dir}/podidentity.podcert.ate.dev/trust-bundle.pem"
  cp "${cert}"   "${run_dir}/actor-id-ca-certs/ca.crt"
  cp "${cert}"   "${run_dir}/egress-upstream-ca/ca-bundle.pem"

  chmod -R a+rX "${run_dir}"
}

wait_for_ready() {
  local url="$1"
  local name="$2"
  local _
  for _ in $(seq 1 60); do
    if [[ "$(curl -fsS "${url}" 2>/dev/null || true)" == "LIVE" ]]; then
      return 0
    fi
    sleep 0.5
  done
  echo "Timed out waiting for ${name} readiness at ${url}" >&2
  return 1
}

echo "Building atenet..." >&2
ATENET_BIN="${WORK_DIR}/atenet"
(
  cd "${REPO_ROOT}"
  go build -o "${ATENET_BIN}" ./cmd/atenet
)

ensure_envoy_image
generate_dummy_certs

if [[ "${MODE}" == "validate" ]]; then
  if [[ "${PROXY}" == "all" || "${PROXY}" == "ingress" ]]; then
    echo "Validating ingress bootstrap (${INGRESS_PROFILE})..." >&2
    mkdir -p "${WORK_DIR}/ingress/etc/envoy"
    "${ATENET_BIN}" dump-envoy-config --repo "${REPO_ROOT}" --profile "${INGRESS_PROFILE}" \
      --format bootstrap -o "${WORK_DIR}/ingress/etc/envoy/envoy.yaml"
    chmod -R a+rX "${WORK_DIR}/ingress"
    docker run --rm \
      -v "${WORK_DIR}/ingress/etc/envoy:/etc/envoy:ro" \
      -v "${WORK_DIR}/run:/run:ro" \
      "${IMAGE}" \
      /usr/local/bin/envoy --mode validate -c /etc/envoy/envoy.yaml
  fi

  if [[ "${PROXY}" == "all" || "${PROXY}" == "egress" ]]; then
    echo "Validating egress bootstrap + dynamic module (${EGRESS_PROFILE})..." >&2
    mkdir -p "${WORK_DIR}/egress/etc/envoy"
    "${ATENET_BIN}" dump-envoy-config --repo "${REPO_ROOT}" --profile "${EGRESS_PROFILE}" \
      --format bootstrap --write-sds-dir "${WORK_DIR}/egress/etc/envoy" \
      -o "${WORK_DIR}/egress/etc/envoy/envoy.yaml"
    chmod -R a+rX "${WORK_DIR}/egress"
    docker run --rm \
      -v "${WORK_DIR}/egress/etc/envoy:/etc/envoy:ro" \
      -v "${WORK_DIR}/run:/run:ro" \
      "${IMAGE}" \
      /usr/local/bin/envoy --mode validate -c /etc/envoy/envoy.yaml \
      --service-node atenet-egress --service-cluster atenet-egress
  fi

  echo "Validation succeeded." >&2
  exit 0
fi

# Live mode: boot local Envoy containers and inspect via ell.
ELL_BIN="$("${REPO_ROOT}/hack/run-ell.sh" --print-bin-path)"
if [[ ! -x "${ELL_BIN}" ]]; then
  echo "Failed to resolve ell binary" >&2
  exit 1
fi

if [[ "${PROXY}" == "all" || "${PROXY}" == "ingress" ]]; then
  echo "Starting standalone ingress xDS server (--xds-only) for ${INGRESS_PROFILE}..." >&2
  ROUTER_ARGS=()
  while IFS= read -r arg; do
    [[ -n "${arg}" ]] && ROUTER_ARGS+=("${arg}")
  done < <("${ATENET_BIN}" dump-envoy-config --repo "${REPO_ROOT}" --profile "${INGRESS_PROFILE}" --format router-args)

  "${ATENET_BIN}" "${ROUTER_ARGS[@]}" --xds-only >"${OUT_DIR}/atenet-xds.log" 2>&1 &
  PIDS+=("$!")

  mkdir -p "${WORK_DIR}/ingress/etc/envoy"
  "${ATENET_BIN}" dump-envoy-config --repo "${REPO_ROOT}" --profile "${INGRESS_PROFILE}" \
    --format bootstrap -o "${WORK_DIR}/ingress/etc/envoy/envoy.yaml"
  chmod -R a+rX "${WORK_DIR}/ingress"

  INGRESS_CID="substrate-local-ingress-$$"
  CONTAINERS+=("${INGRESS_CID}")
  docker run -d --name "${INGRESS_CID}" --network=host \
    -v "${WORK_DIR}/ingress/etc/envoy:/etc/envoy:ro" \
    -v "${WORK_DIR}/run:/run:ro" \
    "${IMAGE}" \
    /usr/local/bin/envoy -c /etc/envoy/envoy.yaml >/dev/null

  wait_for_ready "http://127.0.0.1:9901/ready" "ingress Envoy"

  echo "Inspecting live ingress Envoy (/config_dump and ADS)..." >&2
  "${ELL_BIN}" inspect --admin-url http://127.0.0.1:9901 -o "${OUT_DIR}/live-${INGRESS_PROFILE}.ell"
  "${ELL_BIN}" inspect --xds-server 127.0.0.1:18000 --node-id substrate-envoy-node -o "${OUT_DIR}/ads-${INGRESS_PROFILE}.ell"

  "${ATENET_BIN}" dump-envoy-config --repo "${REPO_ROOT}" --profile "${INGRESS_PROFILE}" \
    --format xds-snapshot -o "${OUT_DIR}/offline-${INGRESS_PROFILE}.xds-snapshot.json"
  "${ELL_BIN}" decompile "${OUT_DIR}/offline-${INGRESS_PROFILE}.xds-snapshot.json" \
    -o "${OUT_DIR}/offline-${INGRESS_PROFILE}.xds.ell"

  ads_rc=0
  "${ELL_BIN}" diff "${OUT_DIR}/offline-${INGRESS_PROFILE}.xds.ell" "${OUT_DIR}/ads-${INGRESS_PROFILE}.ell" \
    > "${OUT_DIR}/fidelity-ads-${INGRESS_PROFILE}.diff.txt" || ads_rc=$?
  echo "Ingress offline-xds vs live-ADS diff exit code: ${ads_rc} (expected 0; see ${OUT_DIR}/fidelity-ads-${INGRESS_PROFILE}.diff.txt)" >&2

  "${ATENET_BIN}" dump-envoy-config --repo "${REPO_ROOT}" --profile "${INGRESS_PROFILE}" \
    --format config-dump -o "${OUT_DIR}/offline-${INGRESS_PROFILE}.configdump.json"
  "${ELL_BIN}" decompile "${OUT_DIR}/offline-${INGRESS_PROFILE}.configdump.json" \
    -o "${OUT_DIR}/offline-${INGRESS_PROFILE}.ell"

  fidelity_rc=0
  "${ELL_BIN}" diff "${OUT_DIR}/offline-${INGRESS_PROFILE}.ell" "${OUT_DIR}/live-${INGRESS_PROFILE}.ell" \
    > "${OUT_DIR}/fidelity-${INGRESS_PROFILE}.diff.txt" || fidelity_rc=$?
  echo "Ingress offline-vs-live /config_dump diff exit code: ${fidelity_rc} (see ${OUT_DIR}/fidelity-${INGRESS_PROFILE}.diff.txt)" >&2
fi

if [[ "${PROXY}" == "all" || "${PROXY}" == "egress" ]]; then
  echo "Starting local egress Envoy for ${EGRESS_PROFILE} (with /config_dump enabled locally)..." >&2
  mkdir -p "${WORK_DIR}/egress/etc/envoy"
  "${ATENET_BIN}" dump-envoy-config --repo "${REPO_ROOT}" --profile "${EGRESS_PROFILE}" \
    --format bootstrap --relax-egress-admin-config-dump \
    --write-sds-dir "${WORK_DIR}/egress/etc/envoy" \
    -o "${WORK_DIR}/egress/etc/envoy/envoy.yaml"

  # Bind admin to 0.0.0.0 inside an isolated bridge container and publish ONLY
  # to host 127.0.0.1:15000 so egress can bind :443 in its own netns without
  # needing host privileges or colliding with host port 443. Match only the
  # first occurrence (under admin:) so the static envoy_admin cluster keeps
  # 127.0.0.1.
  sed -i '0,/socket_address: { address: 127\.0\.0\.1, port_value: 15000 }/s//socket_address: { address: 0.0.0.0, port_value: 15000 }/' \
    "${WORK_DIR}/egress/etc/envoy/envoy.yaml"
  chmod -R a+rX "${WORK_DIR}/egress"

  EGRESS_CID="substrate-local-egress-$$"
  CONTAINERS+=("${EGRESS_CID}")
  docker run -d --name "${EGRESS_CID}" \
    --sysctl net.ipv4.ip_unprivileged_port_start=0 \
    -p 127.0.0.1:15000:15000 \
    -v "${WORK_DIR}/egress/etc/envoy:/etc/envoy:ro" \
    -v "${WORK_DIR}/run:/run:ro" \
    "${IMAGE}" \
    /usr/local/bin/envoy -c /etc/envoy/envoy.yaml \
    --service-node atenet-egress --service-cluster atenet-egress >/dev/null

  wait_for_ready "http://127.0.0.1:15000/ready" "egress Envoy"

  echo "Inspecting live egress Envoy (/config_dump)..." >&2
  "${ELL_BIN}" inspect --admin-url http://127.0.0.1:15000 -o "${OUT_DIR}/live-${EGRESS_PROFILE}.ell"

  "${ATENET_BIN}" dump-envoy-config --repo "${REPO_ROOT}" --profile "${EGRESS_PROFILE}" \
    --format config-dump -o "${OUT_DIR}/offline-${EGRESS_PROFILE}.configdump.json"
  "${ELL_BIN}" decompile "${OUT_DIR}/offline-${EGRESS_PROFILE}.configdump.json" \
    -o "${OUT_DIR}/offline-${EGRESS_PROFILE}.ell"

  fidelity_rc=0
  "${ELL_BIN}" diff "${OUT_DIR}/offline-${EGRESS_PROFILE}.ell" "${OUT_DIR}/live-${EGRESS_PROFILE}.ell" \
    > "${OUT_DIR}/fidelity-${EGRESS_PROFILE}.diff.txt" || fidelity_rc=$?
  echo "Egress offline-vs-live diff exit code: ${fidelity_rc} (see ${OUT_DIR}/fidelity-${EGRESS_PROFILE}.diff.txt)" >&2
fi

echo "Live inspection artifacts written to ${OUT_DIR}" >&2
