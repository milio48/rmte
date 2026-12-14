# AGENTS.md — Coding Agent Guide for RMTE

This repository builds **RMTE**, a single-binary Go remote terminal relay, Web IDE, headless exec CLI, and MCP server.

## Repository Layout

- `rmte/` — Main Go module & application source (`package main`).
  - `main.go`, `server.go`, `host.go`, `host_ai.go`, `bot_client.go`, `poll_relay.go`, `poll_client.go`, `mcp.go`, `crypto.go`, `safe_conn.go`, `preview.go`, `admin.go`, etc.
  - `rmte/ui/` — Static frontend (`index.html`, `app.js`, `app.css`, `tokens.css`, `admin.html`, `crypto_shim.js`, `rmte.svg`), embedded at compile time via `//go:embed ui/*` in `rmte/web.go`. No npm/bundler build step.
- `docs/` — GitHub Pages site (`https://rmte.biz.id`): `index.html`, `mcp.html`, `install.sh`, `install.ps1`, `llms.txt`, `llms-full.txt`. (Avoid committing temporary binaries/PIDs in `docs/`.)
- `README.md`, `CHANGELOG.md`, `SECURITY.md` — Top-level documentation.

## Build, Lint & Test Commands

Run from `rmte/`:
- Format: `gofmt -w .`
- Vet: `go vet ./...`
- Full Go tests: `go test -count=1 ./...`
- Build single binary: `go build -ldflags "-s -w" -o rmte`
- Frontend syntax check (zero-bundler vanilla JS): `node --check ui/app.js`

CI (`.github/workflows/publish.yml`) runs Go tests on Ubuntu + Windows on `push`/`pull_request` to `main`; release builds trigger on version tags (`v*`).

## Architectural & Security Invariants

1. **Zero-Knowledge E2EE Relay (Do Not Break):**
   - Terminal binary frames, Tab 255 file frames, and sealed control envelopes (`ctlChannel`) are encrypted/authenticated end-to-end with client-derived AES-256-GCM keys.
   - **Never** decrypt, parse, modify, or coalesce frames inside the relay (`server.go` / `safe_conn.go` / `poll_relay.go`). Terminal stream coalescing (`byteCoalescer`) lives host-side in `host.go` *before* `encryptBinary`. Note: for polling **viewers** (`role == "viewer"`), `pollConn` (`poll_relay.go`) checks only the unencrypted leading tab-id byte (`data[0] == 255`) on binary frames to drop terminal streams before buffering, without inspecting encrypted payloads; polling **hosts** (`role == "host"`) retain all viewer binary frames (terminal input + Tab 255).
   - Keep relay writes bounded and non-blocking (`SafeConn.startWriteQueue` and `pollConn`'s non-blocking mailbox); a stalled peer must disconnect rather than stall session locks, and `pollConn.mu` must never acquire `s.Mutex` or `sessionMu`.

2. **Web Preview vs File Viewer Sandbox Tradeoff (`C1`):**
   - Web Preview (`#preview-frame` in `rmte/ui/index.html`) intentionally keeps `sandbox="allow-scripts allow-forms allow-modals allow-downloads allow-same-origin"` alongside its explicit dismissible security warning so modern dev apps (HMR, `localStorage`, cookies) work cleanly. Do not remove `allow-same-origin` from `#preview-frame`.
   - In contrast, the File Explorer's untrusted HTML file viewer (`Open With → HTML`) intentionally omits `allow-same-origin` — keep those two sandboxes distinct.

3. **Single Binary & Dependency Discipline:**
   - All Web UI assets remain plain embedded static files in `rmte/ui/` (no Node runtime dependency or bundler).
   - Do not add new CDN dependencies; existing CDN scripts/styles in `rmte/ui/index.html` must retain SHA-384 Subresource Integrity (SRI) hashes.
