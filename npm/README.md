# @milio48/rmte

Zero-config, real-time remote terminal sharing, lightweight Web IDE, headless exec CLI, and AI MCP gateway written in Go with AES-GCM 256-bit End-to-End Encryption (E2EE).

## Install & Run

```bash
# Install globally (exposes the `rmte` command)
npm install -g @milio48/rmte

# Or run directly with npx
npx @milio48/rmte
```

On install, `@milio48/rmte` downloads the matching prebuilt Go binary (`linux`/`darwin`/`win32`, `amd64`/`arm64`) directly from the matching tag in [GitHub Releases](https://github.com/milio48/rmte/releases) and verifies its SHA-256 hash against `checksums.txt` (failing installation if verification fails).

## Quick Usage

```bash
# Share current terminal via default public relay (my.rmte.biz.id)
rmte

# Allow remote headless exec and stdio MCP on the shared host
rmte share --allow-exec

# Run remote command headlessly
rmte exec --id="<session_id>" --pass="<password>" -- "uname -a"

# Start stdio MCP server for Claude Desktop / Cursor / AI agents
rmte mcp --id="<session_id>" --pass="<password>"
```

- Website & Command Builder: https://rmte.biz.id
- Documentation & Source: https://github.com/milio48/rmte
- Security Policy: https://github.com/milio48/rmte/blob/main/SECURITY.md
