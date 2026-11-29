#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

BASE="${MCP_PROTO_BASE:-/tmp/mcp-auth-ux-proto}"
SCION_BIN="${SCION_BIN:-/tmp/mcp-ux-proto-scion}"
BUILT_WEB="${BUILT_WEB:-${REPO_ROOT}/web/dist/client}"
PROXY_PORT="${PROXY_PORT:-18480}"
HUB_PORT="${HUB_PORT:-18481}"
HUB_URL="http://127.0.0.1:${HUB_PORT}"
E2E_HOME="${BASE}/home"
E2E_BIN="${BASE}/bin"
WEB_ASSETS="${BASE}/web-assets"
SERVER_LOG="${BASE}/server.log"
PROXY_LOG="${BASE}/proxy.log"
CHAT_PATH_FILE="${BASE}/default-chat-path.txt"

if [ ! -x "${SCION_BIN}" ]; then
  echo "Building scion binary to ${SCION_BIN}..."
  (cd "${REPO_ROOT}" && go build -buildvcs=false -o "${SCION_BIN}" ./cmd/scion)
fi

if [ ! -f "${BUILT_WEB}/.vite/manifest.json" ]; then
  echo "ERROR: Built web assets not found at ${BUILT_WEB}. Run 'cd web && npm run build' first." >&2
  exit 1
fi

pkill -f "^${SCION_BIN} server start.*--web-port ${HUB_PORT}" 2>/dev/null || true
pkill -f "^node ${SCRIPT_DIR}/proxy\.mjs" 2>/dev/null || true
sleep 0.5

rm -rf "${E2E_HOME}" "${E2E_BIN}" "${WEB_ASSETS}" "${SERVER_LOG}" "${PROXY_LOG}" "${CHAT_PATH_FILE}"
mkdir -p "${E2E_HOME}/.scion" "${E2E_BIN}" "${WEB_ASSETS}"
cp -a "${BUILT_WEB}/." "${WEB_ASSETS}/"

# Minimal docker probe stub so workstation onboarding detects a runtime without
# starting any runtime broker or container.
cat > "${E2E_BIN}/docker" <<'SH'
#!/usr/bin/env bash
case "${1:-}" in
  info|--version|version) echo "Docker stub (prototype onboarding probe only)"; exit 0 ;;
  *) echo "docker stub: container operations are disabled in MCP UX prototype" >&2; exit 1 ;;
esac
SH
chmod +x "${E2E_BIN}/docker"

cat > "${E2E_HOME}/.scion/settings.yaml" <<'YAML'
schema_version: "1"
image_registry: "example.invalid/scion"
server:
  auth:
    display_name: "Pat (MCP UX Prototype)"
YAML

# Launch isolated scratch Hub + Web SPA only (no runtime broker, no real agents).
setsid bash -c "
  cd /tmp
  exec env -i \
    HOME='${E2E_HOME}' \
    PATH='${E2E_BIN}:/usr/local/bin:/usr/bin:/bin' \
    SCION_IMAGE_REGISTRY='example.invalid/scion' \
    SCION_HOST_NETWORK_BLOCK_POLICY=allow \
    '${SCION_BIN}' server start \
      --enable-hub \
      --enable-web \
      --dev-auth \
      --session-secret 'mcp-auth-ux-proto-scratch-secret' \
      --host 127.0.0.1 \
      --web-port '${HUB_PORT}' \
      --web-assets-dir '${WEB_ASSETS}' \
      --foreground
" </dev/null >"${SERVER_LOG}" 2>&1 &

for _ in $(seq 1 60); do
  if curl -fsS "${HUB_URL}/healthz" >/dev/null 2>&1 && [ -s "${E2E_HOME}/.scion/dev-token" ]; then
    break
  fi
  sleep 0.5
done

if ! curl -fsS "${HUB_URL}/healthz" >/dev/null 2>&1; then
  echo "ERROR: Scratch Hub failed to start on ${HUB_URL}. Check ${SERVER_LOG}." >&2
  tail -n 40 "${SERVER_LOG}" >&2 || true
  exit 1
fi

node "${SCRIPT_DIR}/seed.mjs" "${HUB_URL}" "${E2E_HOME}/.scion/dev-token" "${CHAT_PATH_FILE}"

setsid env \
  LISTEN_PORT="${PROXY_PORT}" \
  UPSTREAM_PORT="${HUB_PORT}" \
  DEV_TOKEN_FILE="${E2E_HOME}/.scion/dev-token" \
  DEFAULT_CHAT_PATH_FILE="${CHAT_PATH_FILE}" \
  node "${SCRIPT_DIR}/proxy.mjs" </dev/null >"${PROXY_LOG}" 2>&1 &

for _ in $(seq 1 20); do
  if curl -fsS "http://127.0.0.1:${PROXY_PORT}/healthz" >/dev/null 2>&1; then
    break
  fi
  sleep 0.3
done

if ! curl -fsS "http://127.0.0.1:${PROXY_PORT}/healthz" >/dev/null 2>&1; then
  echo "ERROR: Prototype proxy failed to start on 127.0.0.1:${PROXY_PORT}. Check ${PROXY_LOG}." >&2
  tail -n 40 "${PROXY_LOG}" >&2 || true
  exit 1
fi

echo "MCP_AUTH_PROTOTYPE_READY on http://127.0.0.1:${PROXY_PORT} (chat: $(cat "${CHAT_PATH_FILE}"))"
