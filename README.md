# RMTE — Remote Terminal Relay & Cloud IDE (v0.9.1)

RMTE is a single-binary Go remote terminal sharing system, lightweight Web IDE, and AI MCP gateway that works with **zero open inbound ports** on the host. Its core relay was originally designed as **zero-knowledge** with **AES-GCM 256-bit E2EE** for terminals, files, and control channels; as browser-native features (**Web Preview** and opt-in **Remote MCP HTTP**) were added, those specific channels became plaintext at the relay—see [Security & Trust Boundaries](#security--trust-boundaries) and [`SECURITY.md`](SECURITY.md).

**Links:** [Website & Command Builder](https://rmte.biz.id/) · [AI & MCP Guide](https://rmte.biz.id/mcp.html) · [Security Policy](SECURITY.md) · [Changelog](CHANGELOG.md) · AI Docs: [`docs/llms.txt`](docs/llms.txt) / [`docs/llms-full.txt`](docs/llms-full.txt)

## Showcase

| Workspaces & Mobile UI | Relay Admin Dashboard | Client-Side E2EE Auth |
| :---: | :---: | :---: |
| <a href="screenshots/overview.jpg" target="_blank"><img src="screenshots/overview.jpg" width="220" alt="Overview Showcase"></a> | <a href="screenshots/admin.jpg" target="_blank"><img src="screenshots/admin.jpg" width="340" alt="Admin Dashboard"></a> | <a href="screenshots/login.jpeg" target="_blank"><img src="screenshots/login.jpeg" width="340" alt="Login Page"></a> |
| <sub><i>Multi-tab terminal, split File Explorer &amp; CodeMirror IDE</i></sub> | <sub><i>Live traffic, bandwidth, sessions &amp; IP bans</i></sub> | <sub><i>PBKDF2 + HKDF key derivation in browser</i></sub> |

## Key Capabilities

- **E2EE Terminal, Files & Control:** Multi-tab PTY (Linux, macOS, Windows ConPTY), zero-copy binary file transfers (Tab `255`), CodeMirror editor with `SHA-256` save conflict guards, Open With viewers (PDF, media, Markdown, Hex), real-time chat, and host audit logs (`rmte-<session_id>.log`).
- **Automatic HTTPS Long-Polling Fallback:** `rmte share`, `rmte exec`, and `rmte mcp` try WebSocket first and automatically fall back to E2EE HTTPS long-polling (`<ws-path>-poll/`) behind strict proxies (`RMTE_TRANSPORT=auto|ws|https`).
- **Embedded Web Preview:** Inspect local dev servers (Vite, Next.js, Go, Python) inside the Web IDE via `/p/<session>/<port>/` over multiplexed `smux v2` with WebSocket HMR support (disabled on polling transport).
- **AI Agent Gateway (MCP & Headless Exec):** Connect local coding agents via **E2EE stdio (`rmte mcp`)**, cloud AI web connectors via **opt-in Remote MCP HTTP (`/mcp-plaintext`)**, or CI scripts via **`rmte exec`** with exact exit code propagation.
- **Self-Hostable Relay & Admin Dashboard:** Run `rmte serve` in `standalone`, `hybrid`, or `relay` mode with optional `/admin` monitoring, session termination, IP banning, adaptive buffer clamping, and rate limiting.

## Installation

**Linux & macOS:**
```bash
# Install system-wide (~/.local/bin or /usr/local/bin)
curl -sSf https://rmte.biz.id/install.sh | sh -s install

# Or run immediately without installing (uses /tmp)
curl -sSf https://rmte.biz.id/install.sh | sh -s run
```

**Windows (PowerShell):**
```powershell
# Install to ~/.local/bin and add to User PATH
& ([scriptblock]::Create((irm https://rmte.biz.id/install.ps1))) install

# Or run immediately from temp folder
& ([scriptblock]::Create((irm https://rmte.biz.id/install.ps1))) run
```

Pre-built binaries are available on [GitHub Releases](https://github.com/milio48/rmte/releases). To build from source (Go 1.25+):
```bash
git clone https://github.com/milio48/rmte.git
cd rmte/rmte && go build -ldflags "-s -w" -o rmte
```

## Quick Start

```bash
# 1. Instant outbound share via public relay (my.rmte.biz.id)
rmte                     # add -q to run in background; stop with `rmte stop <id|pid>`

# 2. Self-hosted single VPS (relay + local host, rejects external hosts)
rmte serve --public --public-url="https://rmte.example.com" --pass="supersecret123"

# 3. Dedicated relay + multiple outbound hosts (no open ports on hosts)
rmte serve --mode=relay --public --public-url="https://relay.example.com" --admin-pass="adminsecret"
rmte share --server-relay="wss://relay.example.com/ws-rmte" --pass="supersecret123"

# 4. Join interactively from another terminal (TUI)
rmte join --server-relay="wss://relay.example.com/ws-rmte" --id="a1b2c3d4" --pass="supersecret123"
```

## AI Agents, MCP & Headless Exec

RMTE supports two MCP transports plus headless shell automation:

| Mode | Best For | Transport & Encryption | Host Opt-In Flags |
| :--- | :--- | :--- | :--- |
| **Stdio MCP (`rmte mcp`)** | Claude Desktop, Cursor, Claude Code, Antigravity | Local stdio JSON-RPC → **E2EE** WS / HTTPS poll (all 11 tools) | `--allow-exec` (optional `--sandbox`) |
| **Remote MCP HTTP (`/mcp-plaintext`)** | Gemini Web, Claude Web (no local binary, no OAuth) | Streamable HTTP JSON-RPC → **Plaintext at relay** (default 3 read-only tools, always path-jailed to `--dir`) | `--mcp-http-plaintext` (+ `--mcp-http-write`, `--allow-exec`, `--mcp-http-ttl=1h`) |
| **Headless CLI (`rmte exec`)** | Shell scripts, CI/CD, cron jobs | **E2EE** WS / HTTPS poll with exit-code propagation (`--bg` for background tabs) | `--allow-exec` |

**Quick examples:**
```bash
# Headless command execution (returns remote exit code; timeouts exit 124)
rmte exec --id="myserver" --pass="secret" -- "go test ./..."

# Start host with opt-in Remote MCP HTTP (read-only default, 1h TTL)
rmte share --mcp-http-plaintext --mcp-http-ttl=1h
```

Copy-paste configs for Claude Desktop, Cursor, Claude Code, Gemini Web (Static 1-URL & Per-Session Bearer), Web IDE `#share-modal` setup, and the full 11-tool reference live in the **[RMTE AI & MCP Guide](https://rmte.biz.id/mcp.html)** ([`docs/mcp.html`](docs/mcp.html)).

## Security & Trust Boundaries

RMTE's relay originally started as strictly **zero-knowledge**: terminal frames, Tab `255` file transfers, and viewer↔host control envelopes (`rmte join`, `rmte exec`, stdio `rmte mcp`) are encrypted end-to-end with **AES-256-GCM** using keys derived locally via `PBKDF2-HMAC-SHA256` (600,000 iterations) + `HKDF-SHA256`. The session password never leaves the host or client.

However, adding two browser-native convenience features means **the relay is no longer strictly zero-knowledge across every feature**:

1. **Web Preview (`/p/<session>/<port>/`)** is not E2EE: the browser talks HTTP/WebSocket to the relay's reverse proxy, which sees preview requests, responses, and cookies.
2. **Opt-in Remote MCP HTTP (`/mcp-plaintext`)** is not E2EE: cloud AI web connectors terminate TLS at the relay (and any CDN/reverse proxy). Once the first request arrives with the 256-bit MCP token, the relay can read/modify MCP JSON-RPC calls and invoke allowed MCP tools until the token expires or is revoked. Combining `--mcp-http-plaintext` with `--allow-exec` grants full OS-user shell control outside the file path jail.

| Channel / Feature | Host | Client / AI | Relay Operator | CDN / Proxy |
| :--- | :---: | :---: | :---: | :---: |
| Terminal, Tab 255 files, sealed control (`join`, `exec`, stdio `rmte mcp`) | Plaintext | Plaintext | Ciphertext only | Ciphertext only |
| **Web Preview (`/p/<session>/<port>/`)** | Plaintext | Plaintext | **Plaintext** | **Plaintext** (if proxied) |
| **Remote MCP HTTP (`/mcp-plaintext`, opt-in)** | Plaintext | Plaintext | **Plaintext** | **Plaintext** (if proxied) |

> **Community Relay Warning:** Do **not** enable `--mcp-http-plaintext` (especially with `--allow-exec`) or sensitive Web Previews on an untrusted third-party/community relay. Also note that the Web IDE UI (`app.js`) is served by the relay. For sensitive workloads, self-host `rmte serve` or use CLI/stdio clients (`rmte join`, `rmte exec`, `rmte mcp`).

**Credential precedence:** `--pass` CLI flag > `--pass-file <path>` (`0600` checked on Unix, recommended for services) > `RMTE_PASS` env var (triggers host warning banner) > auto-generated 12-char random password. Full threat model, rate limits, and sandbox boundaries (`--sandbox` confines files only, not shell) are documented in [`SECURITY.md`](SECURITY.md).

## Commands, Modes & Reference

| Command | Role | Opens Port | Local Host |
| :--- | :--- | :---: | :---: |
| `rmte` / `rmte share` | Outbound host to public or custom relay | No | Yes |
| `rmte serve --mode=standalone` | Self-contained relay + local host *(default)* | Yes (`8048`) | Yes |
| `rmte serve --mode=hybrid` | Relay + local host + accepts external hosts | Yes (`8048`) | Yes |
| `rmte serve --mode=relay` | Dedicated router only (optional `/admin` via `--admin-pass`) | Yes (`8048`) | No |
| `rmte join` / `exec` / `mcp` | Interactive TUI / headless exec / stdio MCP client | No | No |
| `rmte stop` / `rmte update` | Stop `-q` daemon / SHA-256 verified self-update | No | No |

For the complete flag reference, environment variables (`RMTE_PASS`, `RMTE_SERVER`, `RMTE_ID`, `RMTE_ADMIN_PASS`, `RMTE_TRANSPORT`, `RMTE_DNS_FALLBACK`), and interactive command generator, use **[rmte.biz.id](https://rmte.biz.id/#cheatsheet)** or [`docs/llms-full.txt`](docs/llms-full.txt).

<details>
<summary><strong>Development &amp; Testing</strong></summary>

RMTE has zero frontend build dependencies—all assets in `rmte/ui/` are embedded directly into the Go binary via `//go:embed ui/*`.

```bash
cd rmte/rmte
go run . serve --dir="../"                       # run locally without building
go test -race -count=1 ./...                      # run full test suite
go build -ldflags "-s -w -X main.appVersion=0.9.1" -o rmte
```

</details>
