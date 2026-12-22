#!/usr/bin/env bash
# E2E test for `airgapper helm images`.
# Pulls real public Helm charts (no auth required) and validates both output
# modes: the extraction-only image list and the generated image sync config.
#
# Usage:
#   ./tests/integration/helm-images.sh
#
# Requires: network access, Go toolchain
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
BINARY="${ROOT_DIR}/airgapper-e2e-bin"
CONFIG="${SCRIPT_DIR}/configs/helm.config.airgapper.yaml"
WORK_DIR="$(mktemp -d /tmp/helm-images-test.XXXXXX)"
LIST_FILE="${WORK_DIR}/images.yaml"
OUTPUT_FILE="${WORK_DIR}/images.config.airgapper.yaml"
CREDS_FILE="${WORK_DIR}/target.creds.airgapper.yaml"
TARGET_REGISTRY="registry.test.local/mirror"
TARGET_CRED="demo-harbor"

GREEN='\033[0;32m'
RED='\033[0;31m'
CYAN='\033[0;36m'
NC='\033[0m'

pass() { echo -e "${GREEN}[PASS]${NC} $*"; }
fail() { echo -e "${RED}[FAIL]${NC} $*"; exit 1; }
log()  { echo -e "${CYAN}[INFO]${NC} $*"; }

cleanup() { rm -rf "${BINARY}" "${WORK_DIR}"; }
trap cleanup EXIT

# ── Build ─────────────────────────────────────────────────────────────────────
log "Building binary..."
go build -o "${BINARY}" "${ROOT_DIR}/cmd/airgapper"
pass "Binary built"

# ── Run: extraction only ──────────────────────────────────────────────────────
# Public charts need neither a credentials file nor a target.
log "Running helm images, extraction only (pulling public charts — may take ~30s)..."
"${BINARY}" helm images \
    --config "${CONFIG}" \
    --output "${LIST_FILE}"

grep -q "^images:" "${LIST_FILE}" \
    || fail "Image list misses the 'images:' key"
pass "Image list has 'images:' key"

if grep -q "destination:" "${LIST_FILE}"; then
    fail "Image list must not contain destinations"
fi
pass "Image list has no destinations"

grep -q "bitnami/nginx" "${LIST_FILE}" \
    || fail "Expected bitnami/nginx in the image list"
pass "Image list has bitnami/nginx"

# ── Run: sync config ──────────────────────────────────────────────────────────
# The credential reference is only written into the output; it need not exist.
log "Running helm images with --target-registry..."
"${BINARY}" helm images \
    --config "${CONFIG}" \
    --target-registry "${TARGET_REGISTRY}" \
    --target-credentials-ref "${TARGET_CRED}" \
    --output "${OUTPUT_FILE}"

# ── Assertions ────────────────────────────────────────────────────────────────
[[ -s "${OUTPUT_FILE}" ]] \
    || fail "Output file is empty or missing"
pass "Output file created"

grep -q "^resources:" "${OUTPUT_FILE}" \
    || fail "Missing 'resources:' key"
pass "Has 'resources:' key"

grep -q "type: image" "${OUTPUT_FILE}" \
    || fail "No 'type: image' entries"
pass "Has 'type: image' entries"

grep -q "target_credentials_ref: ${TARGET_CRED}" "${OUTPUT_FILE}" \
    || fail "Wrong or missing target_credentials_ref"
pass "target_credentials_ref correct"

grep -q "destination: ${TARGET_REGISTRY}/" "${OUTPUT_FILE}" \
    || fail "Destinations not prefixed with '${TARGET_REGISTRY}/'"
pass "Destination prefix correct"

if grep -q "destination: ${TARGET_CRED}/" "${OUTPUT_FILE}"; then
    fail "Credential name leaked into the destination"
fi
pass "Credential name does not change the destination"

grep -q "# from helm:" "${OUTPUT_FILE}" \
    || fail "Missing inline '# from helm:' comments"
pass "Inline chart-source comments present"

# Bitnami nginx chart (OCI, public) must produce image entries.
grep -q "bitnami/nginx" "${OUTPUT_FILE}" \
    || fail "Expected bitnami/nginx images not found — chart pull likely failed"
pass "bitnami/nginx images present"

# Bitnami redis/valkey chart (OCI, public) must produce image entries.
grep -qE "bitnami/(redis|valkey)" "${OUTPUT_FILE}" \
    || fail "Expected bitnami/redis or bitnami/valkey images not found"
pass "bitnami redis-family images present"

# Tags must carry double-quoted strings.
grep -qE '"[0-9]+\.[0-9]' "${OUTPUT_FILE}" \
    || fail "No quoted version tags found"
pass "Version tags are double-quoted"

# The generated config must load and validate as a sync config once the
# referenced credential exists as an image credential, as it must at sync time.
cat > "${CREDS_FILE}" <<EOF
image:
  - name: "${TARGET_CRED}"
    username: ""
    password: ""
EOF
"${BINARY}" validate --config "${OUTPUT_FILE}" --credentials "${CREDS_FILE}" >/dev/null \
    || fail "Generated sync config does not validate"
pass "Generated sync config validates"

# ── Preview ───────────────────────────────────────────────────────────────────
echo ""
log "Output (first 50 lines):"
head -50 "${OUTPUT_FILE}"
echo ""
pass "All assertions passed"
