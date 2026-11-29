# MCP Client Authorization UX Prototype Kit

Isolated scratch Scion Hub + auto dev-auth loopback proxy for reviewing the MCP client authorization UX prototype (`prototype-brief.md`).

> **Prototype only:** No real OAuth credentials, provider callbacks, token exchange, OAuth client registration, or real agent starts/restarts exist in this kit.

## Files

- `start-prototype.sh` — Builds (if needed) a local `scion` binary, starts a detached (`setsid`) scratch Hub + Web SPA (no runtime broker, no real agents), seeds fictional project `Platform project` and `#release-planning` thread, and starts `proxy.mjs`.
- `seed.mjs` — Signs in via dev-auth, creates `Platform project` (`platform-mcp-ux`), creates `#release-planning`, and posts Pat's opening user prompt.
- `proxy.mjs` — Streaming HTTP reverse proxy (`127.0.0.1:18480 -> 127.0.0.1:18481`) with SSE support, server-side dev-auth sign-in (`SameSite=Strict` -> `SameSite=Lax`), stale-cookie / expired dev-signin recovery, and a self-contained `/prototype-info` helper page.
- `verify-phase1.mjs` — Playwright verification for the Phase 1 vertical slice and 4 fresh-context sign-in checks.
- `verify-prototype.mjs` — Full Playwright verification covering both chat and template entries, consent cancel/expiry/retry, stale/duplicate return rejection, restart confirmation, activation/access failures, wrong-user presentation, and hypothetical reuse isolation.

## Ports

| Port | Service |
|---|---|
| `127.0.0.1:18480` | `proxy.mjs` (exposed via `scion expose 18480` and tunneled by reviewers) |
| `127.0.0.1:18481` | Scratch `scion server start --enable-hub --enable-web --dev-auth` |

All ports are loopback-only, `>= 1024`, and avoid `9810` and `18380`.

## Quick Start

1. Build the web SPA from the repository root:
   ```bash
   (cd web && npm ci && npm run build)
   ```
2. Launch and seed the scratch Hub + proxy:
   ```bash
   ./hack/mcp-auth-prototype/start-prototype.sh
   ```
3. Expose the proxy port:
   ```bash
   scion expose 18480 --label "MCP Auth UX Prototype"
   ```
4. Verify all scenarios in headless Chromium:
   ```bash
   PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/usr/bin/chromium \
     node ./hack/mcp-auth-prototype/verify-prototype.mjs
   ```
5. Open from a reviewer machine via `scion tunnel` (required for the full SPA, History API routes, and SSE):
   ```bash
   scion tunnel mcp-auth-ux-proto-dev --port 18480 --local-port 18480
   ```
   - Chat entry (`#release-planning`, auto-signed-in): `http://127.0.0.1:18480/`
   - Private review view: `http://127.0.0.1:18480/prototype/mcp-auth/review`
   - Template authoring entry: `http://127.0.0.1:18480/prototype/mcp-auth/template`
   - Self-contained prototype info page: `http://127.0.0.1:18480/prototype-info`

## Teardown

```bash
scion unexpose 18480
pkill -f "^/tmp/mcp-ux-proto-scion server start.*--web-port 18481" || true
pkill -f "^node .*/hack/mcp-auth-prototype/proxy\.mjs" || true
rm -rf /tmp/mcp-auth-ux-proto
```
