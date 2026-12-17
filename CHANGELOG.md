# Changelog

## v0.9.2

Security hardening and scoped npm distribution release. Protocol version remains `0.8`; existing hosts, relays, Web UI sessions, and CLI clients stay compatible.

### Security & Host Hardening
- **Relay `session_id` verification:** Both WebSocket (`dialAndAuthHostWS`) and HTTPS long-polling (`connectHostPollClient`) host auth handlers now verify that `normalizeSessionID(authResp.SessionID)` matches the host's requested `sessionID` before proceeding, treating mismatches as terminal (`mismatched session_id` in `isTerminalHostReconnectError`) without polling fallback.
- **Session file constructor validation:** `openEventLogInDirs` (`rmte/host.go`), `safeMetaFilename` / `metaFilename` / `saveSessionMeta` / `loadSessionMeta` / `removeSessionMeta` (`rmte/meta.go`), and `writeSessionPidFiles` / `removeSessionPidFiles` (`rmte/daemon.go`) now validate normalized session IDs via `validateSessionID`, preventing malformed or traversal values from constructing `.log`, `.meta`, or `.pid` file paths.
- **Audit log directory & permission hardening:** `eventLogCandidateDirsFor` (`rmte/host.go`) no longer falls back to the shared `os.TempDir()` root (using only portable exe dir when non-npm, then `os.UserCacheDir()/rmte/logs`), and `openEventLogInDirs` calls `f.Chmod(0600)` so pre-existing `0644` logs are tightened on open.
- **Viewer `auth_success` ordering race fix:** Enqueued WebSocket viewer `auth_success` (`rmte/server.go`) before exposing the connection in `s.Viewers`, preventing concurrent host broadcasts from overtaking `auth_success` on active sessions.

### Packaging & CLI (`@milio48/rmte`)
- Renamed the npm wrapper package from `rmte` to **`@milio48/rmte`** (`npm install -g @milio48/rmte` / `npx @milio48/rmte`, exposing the `rmte` CLI binary) to satisfy npm registry naming rules; the unscoped `v0.9.1` npm publish did not succeed (`E403`).
- Updated `isNpmInstallPath` and `cmdUpdate` (`rmte/update.go`) to detect both `node_modules/@milio48/rmte/...` and `node_modules/rmte/...` and instruct `npm update -g @milio48/rmte`.

## v0.9.1

Non-breaking opt-in Remote MCP HTTP and trust boundary documentation release. Protocol version remains `0.8`; existing hosts, relays, Web UI sessions, and CLI clients stay compatible.

### CLI & Transport
- Changed the default `rmte mcp --name` bot presence label from `Claude-MCP` to `rmte-mcp` (display/audit label only; no protocol changes, and `--name` still overrides it).
- Added official npm distribution (`npm install -g rmte` / `npx rmte` via `npm/` zero-dependency wrapper) that downloads the matching GitHub Release binary, enforces SHA-256 verification against `checksums.txt`, and publishes automatically on `v*` release tags.
- `rmte update` / `rmte upgrade` now detects npm installations (`node_modules/rmte/...` via OS path separators) and prints `npm update -g rmte` cleanly with exit code `0` instead of replacing the binary in place.
- Host audit log `initEventLog` (`rmte/host.go`) now skips `node_modules/rmte/...` directories, falls back cleanly through `os.UserCacheDir()/rmte/logs` and `os.TempDir()` when the executable directory is read-only, and restricts created log file permissions to `0600`.

### Remote MCP HTTP (`/mcp-plaintext`)
- Added opt-in Streamable HTTP MCP endpoint directly on the single RMTE relay without OAuth or external tunnels (`rmte/mcp_http.go`), supporting both a **single static URL** (`POST /mcp-plaintext` routing multi-session `tools/call` via composite `mcp_token` argument `rmte_mcp_<id>.<token>`) and per-session `/mcp-plaintext/<mcp_id>` with `Authorization: Bearer <token>`.
- Disabled by default (`--mcp-http-plaintext`); host generates a 64-bit `mcp_id` and 256-bit `mcp_token`, registering only `sha256(mcp_token)` with the relay.
- Supports `Authorization: Bearer <token>` (recommended to keep secrets out of proxy/CDN URL logs) and `/mcp-plaintext/<mcp_id>/<token>` compatibility fallback, protected by constant-time hash comparison and dedicated `mcpAuthLimiter` rate limiting (isolated from E2EE session auth).
- Isolated from the main E2EE session via dedicated `mcp_plaintext_req`/`mcp_plaintext_resp` frames that work over both WebSocket and HTTPS long-polling host transports without sharing the session password or AES-GCM key.
- Added Web IDE `#share-modal` Remote MCP HTTP setup section (`get_mcp_http_info` over E2EE control channel; shows `Disabled`, `Unsupported`, `Revoked`, `Expired`, or active Bearer + Static URL/token copy boxes).
- Enforces host-side guardrails: default read-only (`rmte_get_info`, `rmte_list_files`, `rmte_read_file`), opt-in `--mcp-http-write` for file mutations (with anti-overwrite `prepareRenamePaths`, symlink/case-safe workspace root delete guard `resolveConfinedWorkDir`, and `[]` empty directory items), opt-in `--allow-exec` for shell execution, mandatory workspace path jail (`sanitizePathConfined` + `rmte-*` internal file block), 1 MB request / 4 MB response caps, `--mcp-http-ttl` (default `4h`), audit logging (`MCP_PLAINTEXT` / `via-relay-mcp`), and startup warning banner.
- Updated `README.md`, `SECURITY.md`, `docs/mcp.html`, `docs/index.html`, `docs/llms.txt`, and `docs/llms-full.txt` with explicit zero-knowledge vs plaintext trust boundaries.

## v0.9.0

Non-breaking host transport fallback and session authentication hardening release. Protocol version remains `0.8`; existing hosts, relays, Web UI sessions, and CLI clients stay compatible.

### Session Auth Hardening
- Added dedicated session auth failure throttling (`rmte/auth_ratelimit.go`, separate from admin login): per-`(clientIP, session_id)` exponential backoff (5 free failures, up to 15m, shared across viewer and host roles), per-IP 30/min scan cap, and global 60/min backstop returning HTTP `429` (polling) / JSON error `"too many failed attempts, try again later"` (WS).
- Unified viewer authentication rejections (`"session not found"` and `"invalid password"`) into `"invalid session or password"` across both WebSocket and HTTPS polling to eliminate session existence enumeration (intentional behavioral change; Web UI reconnect logic updated accordingly).

### Host HTTPS Long-Polling Fallback
- Extended automatic WebSocket → E2EE HTTPS long-polling fallback (`<ws-path>-poll/{auth,send,poll,close}`) to outbound hosts (`rmte share`) so hosts inside proxy/WAF/sandbox environments that block WebSocket upgrades can share sessions to browser viewers, `rmte join`, `rmte exec`, and `rmte mcp` while keeping `protocolVersion: "0.8"` and zero-knowledge E2EE intact.
- Generalized `Session.Host` to `relayConn` (`server.go`) and host transport callsites to `botTransport` (`ctl.go`, `host.go`, `host_ai.go`, `tab_unix.go`, `tab_windows.go`, `preview_host.go`, `banner.go`) with unified `registerOrResumeHost`, `detachHostToGrace`, and atomic `routeHostFrameIfActive` helpers.
- Added batched `X-RMTE-Batch: 1` client→relay uploads (`pollClient` in-flight pipelining up to 64 frames / 256 KB multi-frame target per POST; 512-frame / 8 MB pending backlog cap with single oversized frames permitted when empty and backpressure-safe FIFO `ctl` sealing; relay `parsePollBatchWithLimit` enforcing max 256 frames during parsing and concurrency guard on `/send`).
- Role-aware polling mailboxes on relay: host mailboxes keep terminal input + Tab 255 (4096 frames / 64 MB backlog cap, 60s expiry, abort-on-close so terminated/superseded hosts never drain queued commands, `410 Gone` + clean host shutdown on admin termination), while viewer mailboxes remain backwards-compatible with single large file frames up to `relayFrameReadLimit()`.
- `RMTE_TRANSPORT=auto|ws|https` now applies to `rmte share` as well as `rmte exec` and `rmte mcp` (embedded `serve` hosts stay on loopback WebSocket; `standalone` rejects polling hosts).
- Web Preview (`/p/...`) is unavailable on HTTPS polling host connections (`preview_enabled: false`, `preview_open` returns `ok: false`, and switching `WS → Polling` tears down `runHostProxy` / `SmuxSession` and rejects delayed stale proxy attachments).

## v0.8.2

Non-breaking transport fallback and reliability release. Protocol version remains `0.8`; existing hosts, relays, Web UI sessions, and CLI clients stay compatible.

### Transport & CLI
- Added E2EE HTTPS long-polling fallback transport (`<ws-path>-poll/{auth,send,poll,close}`) for `rmte exec` and `rmte mcp` when proxies or firewalls block WebSocket upgrades.
- `RMTE_TRANSPORT=auto|ws|https` controls transport selection (`auto` or unset tries WebSocket first with a 5s handshake timeout and falls back to HTTPS polling on dial/handshake failure; `ws` and `join` keep the default long dial timeout; auth rejections fail fast without fallback).
- Clear distinction on `POST .../auth` failures: JSON `{"type":"error"}` preserves exact relay rejection (`invalid password`, `session not found`, etc.), non-JSON `404` reports missing polling support, and non-JSON `403` reports an intermediary proxy/WAF block.
- Relay polling connections reject all `/auth` attempts under `--no-cli`, enforce `MaxViewers`, IP-ban, serialized `/send` ordering/deduplication (`X-RMTE-Seq`), `terminateSession` `session_closed` drain, and 90s idle sweeping while keeping `pollConn.mu` strictly leaf-locked.

### Docs
- Fixed `docs/index.html` command builder `--web-preview` checkbox defaults: public `share` and self-hosted `share` default to enabled (`--web-preview=false` when unchecked), while `standalone` and `hybrid` serve modes default to disabled (`--web-preview` when checked).
- Updated `README.md`, `SECURITY.md`, `AGENTS.md`, `docs/mcp.html`, `docs/llms.txt`, and `docs/llms-full.txt` for HTTPS long-polling fallback and `RMTE_TRANSPORT`.

## v0.8.1

Hardening and Web IDE overhaul release. No breaking changes; existing sessions, flags, and MCP clients keep working.

### Web IDE
- Open With viewers: PDF, audio, video, markdown, HTML, hex — remembered per extension, Preview⇄Code in one tab, context menu and touch entry point.
- Explorer: breadcrumb navigation, presence with viewer identity and a `(You)` badge, tab rename/delete sync, size refresh.
- Connection/session: reconnect backoff, host status, chat history merge with unread badges, theme polish.
- Admin dashboard: hardened polling, interaction robustness.
- Mobile: safe-area insets, 360px layout, dirty-state visibility.

### Data-loss guards
- Rename refuses to overwrite an existing file (case-only rename on Windows still allowed).
- Save detects external modification or deletion (SHA-256 base hash) and asks: Overwrite Anyway / Recreate File / Cancel.
- Binary/non-UTF-8 files open read-only in Code view; strict UTF-8 check with explicit "Open as Text Anyway".
- File-op timeouts, dirty protection, transfer-ID matching on errors; random transfer IDs, no wildcard hijack.

### MCP & headless exec
- MCP tools 7 → 11: added `rmte_mkdir`, `rmte_delete_file`, `rmte_rename_file`, `rmte_reset_ai_tab`.
- Required-argument validation with clear error messages.
- `rmte exec` multi-arg quoting fixed per host OS.
- Windows `--bg` now actually executes (ConPTY CRLF + banner wait).
- `rmte stop <session_id>` works from any directory; stopping a nonexistent PID errors instead of claiming success.

### Relay & performance
- Duplicate-host rejection, unique connection IDs, fail-closed admin token, cron lock guard, AI tab recovery.
- Host-side output coalescing before E2EE encryption; relay write queue 256 → 1024. Large bursts (10k lines) over WAN relays no longer drop viewers.
- CI runs tests on push/PR (Ubuntu + Windows); releases tag-only.
- Pre-auth WebSocket deadlines, bounded capture/coalescer buffers, and exec request correlation; audited pre-release.


### Docs
- Agent-readable documentation: `llms.txt`, `llms-full.txt`, `AGENTS.md`; MCP page lists all 11 tools with client configs.

## v0.8.0

A security release. Commands, file operations and chat are now end-to-end encrypted, password keys are derived with PBKDF2, and the relay is hardened against slow or hostile clients.

### ⚠️ Breaking changes

- **Protocol 0.8 is not compatible with v0.7.x.** Hosts, relays and clients must all run v0.8.0. The browser UI is served by the relay, so a relay must be upgraded together with the hosts that use it.
- **Relay operators** (including the public relay `my.rmte.biz.id`): upgrade the relay at the same time as you publish or install the new release, otherwise v0.8.0 hosts cannot log in.
- **`--max-buffer=0` now means 256 MB** instead of unlimited, and also bounds the WebSocket frame size.
- **Web Preview only forwards ports that were opened explicitly.** The Web UI opens a port automatically when you preview it; use `--preview-ports` to fix the allowed list.
- **Client IPs from proxy headers** (`CF-Connecting-IP`, `X-Forwarded-For`, `X-Real-IP`) are only trusted from `--trusted-proxies` (default `loopback`). A relay behind a proxy on another machine must list that proxy.

### Upgrade

1. Upgrade the relay (`rmte update --restart` for a background relay, or replace the binary and restart).
2. Upgrade every host: `rmte update --restart`. Restarting with the same `--id` and password resumes the session.
3. Reload open browser tabs and upgrade CLI / MCP clients (`rmte update`).

### Security

- All viewer↔host control messages (file operations, `ai_exec` and its output, tabs, presence, chat) travel in an encrypted, authenticated envelope with sequence numbers. A relay can no longer read or forge commands, delete files or replay messages.
- Terminal and file frames authenticate their header (direction, tab, transfer id), so frames cannot be redirected to another tab or reflected back.
- Keys are derived with PBKDF2-HMAC-SHA256 (600,000 iterations, salted with the session id) and split with HKDF into encryption, relay-auth and preview subkeys. The relay never sees the password, and every password guess costs a full PBKDF2 run. Nothing is stored on disk.
- Relay writes are queued per connection with a write deadline, so a client that stops reading can no longer stall the relay. Frames are limited to 64 KB before authentication.
- Web Preview cookies expire after 30 minutes (renewed while in use) and only explicitly opened ports are reachable.
- Admin dashboard: login rate limiting with backoff, `Secure` cookie over HTTPS.
- Browsers may only open relay WebSockets from the relay's own origin or `--ws-origins`.
- IP bans and login throttling can no longer be bypassed with forged proxy headers.
- DNS only falls back to public resolvers when no resolver is configured (`RMTE_DNS_FALLBACK=off` disables it).
- Releases are built only after tests pass, with GitHub Actions pinned to commit SHAs and signed build provenance (`gh attestation verify`).

### Fixes

- `rmte serve --sandbox` now actually enables the sandbox (the flag was not passed to the embedded host).
- Long `ai_exec` commands no longer block keystrokes and file operations of other viewers.
- Terminal tab ids no longer wrap around onto existing tabs after 254 tabs.
- Chat is no longer described as encrypted when it was not; it now is.

### New flags

- `--preview-ports` (`share`, `serve`): fixed Web Preview allowlist.
- `--trusted-proxies` (`serve`): proxies whose client-IP headers are trusted.
- `--ws-origins` (`serve`): extra browser origins allowed to connect.

### Docs

- README and SECURITY.md describe exactly what is and is not end-to-end encrypted, including that every password holder is fully trusted.
- The flag reference in README and on rmte.biz.id is now identical and complete.
