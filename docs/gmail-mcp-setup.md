# Official Google Workspace Gmail MCP Setup (`dmail mcp`)

Dux Mail separates **human desktop mail** from **AI-agent MCP access** so both comply with Google's **Workspace AI Tools Addendum** (effective **February 1, 2027**) and **Workspace MCP usage tiers** (effective **April 1, 2027**).

## Dual-Client Architecture

| Surface | Transport | OAuth Client | Desktop Attachments (`xdg-open`) |
|---|---|---|---|
| **Human desktop UI** (Quickshell, DMS bar, `dmail` human CLI) | Gmail REST API + SQLite cache | Desktop OAuth client (`provider/google`) | Unaffected (`attachments.open` → `ensureAttachmentCached` → `xdg-open`) |
| **AI agent MCP** (`dmail mcp`, default `--gmail-backend official`) | Streamable HTTP JSON-RPC 2.0 against `https://gmailmcp.googleapis.com/mcp/v1` (or `/mcp/v1self`) | **Dedicated AI-agent OAuth client** (`provider/google-agent`) | Agents inspect attachment metadata; `fetch_attachment` / `save_attachment` for Gmail return a clear error until Google exposes attachment RPCs |
| **Non-Google accounts** (IMAP, Microsoft Graph) | Local daemon IPC / SQLite | Per-account IMAP/Graph config | Daemon `attachments.fetch` / `attachments.saveAs` continue working normally |

> **Critical policy rule:** Google prohibits AI agents from wrapping Gmail REST API or IMAP data as an MCP server, and requires OAuth clients used by AI agents to have **"Use this client for an AI-powered agent"** enabled in Google Auth Platform. For applications serving both humans and agents, Google specifies using a second, separate OAuth client for agent traffic. `dmail mcp auth setup` enforces that the agent Client ID differs from the desktop REST Client ID.

## Setup Steps

1. In Google Cloud Console, enable **Gmail API** (`gmail.googleapis.com`) and **Gmail MCP Service** (`gmailmcp.googleapis.com`).
2. In **Google Auth Platform → Clients**, create a **second Desktop app OAuth client** (for example `"Dux Mail Agent MCP"`) and enable **"Use this client for an AI-powered agent"**.
3. Save the downloaded client JSON (only stored on agent OAuth slots, never shared with desktop REST):
   ```bash
   dmail mcp auth setup --client-json ~/Downloads/agent_client_secret.json
   ```
4. Authorize each Gmail account for AI-agent MCP (prints/opens PKCE OAuth consent and resolves your address via OIDC `userinfo`, without calling Gmail REST):
   ```bash
   dmail mcp auth login
   # On headless machines / SSH (e.g. sinope):
   dmail mcp auth login --no-browser
   ```
   Optional flags:
   - `--scopes full|draft|readonly` (`full` default; `draft` omits `gmail.send`; `readonly` requests `gmail.readonly`)
   - `--endpoint auto|v1|v1self`
5. Verify configuration and live upstream connectivity:
   ```bash
   dmail mcp auth status
   dmail mcp auth test
   ```

## Interactive (`/mcp/v1`) vs Headless (`/mcp/v1self` + `--no-daemon`)

- **`/mcp/v1` (30 tools):** Default in `--mode full` when `--gmail-endpoint auto` or `v1`. Exposes `send_message`, `reply`, and `forward`. When Google Workspace MCP returns `input_required` (HITL confirmation):
  - If the MCP host advertises `capabilities.elicitation`, `dmail mcp` proxies `elicitation/create` interactively over stdio and resumes the call with `requestState` + `inputResponses`.
  - Otherwise, `dmail mcp` returns `status: "approval_required"` with a single-use `approvalToken` so the agent can ask the user and call `confirm_gmail_action`.
- **`/mcp/v1self` (25 tools):** Automatically chosen when `--mode draft`, `draft-strict`, or `readonly` (or forced via `--gmail-endpoint v1self`). Omits outbound send/reply/forward tools; works unattended on headless servers such as Hermes on `sinope`:
  ```bash
  dmail mcp --mode draft --gmail-endpoint v1self --no-daemon
  ```

## Quotas & Standard Tier Accounting (April 1, 2027)

Starting **April 1, 2027**:
- **Standard Tier** provides up to **5,000 requests/day per project and product** on official MCP endpoints (`search_threads` and `list_drafts` count as `10` requests each; other tools count as `1`).
- **Scaled Tier** bills from the first request on `gmailmcp.googleapis.com`.

`mail_status` exposes `gmailMCP.usage` with per-account and total daily weighted counts (`DailyStandardLimit: 5000`), alongside desktop daemon REST counts in `apiUsage`.

## Known Upstream Parity Gaps (`gmailmcp.googleapis.com`)

In `--gmail-backend official` mode, operations with no upstream `gmailmcp.googleapis.com` equivalent return explicit errors for Gmail accounts (without falling back to REST/SQLite) while continuing to work for IMAP/Microsoft accounts:
- `delete_draft` (use `save_draft` to overwrite/clear content or delete in desktop/web Gmail)
- `delete_label` (delete in Dux Mail desktop UI or Gmail web UI)
- `fetch_attachment` / `save_attachment` (desktop attachment viewing via `xdg-open` remains unaffected)
- `snooze_threads` / `unsnooze_threads`
- Removing an existing label's color via `update_label(..., removeColor: true)`
- Numeric local `threadId` arguments on Gmail threads (agents must pass the scoped `gm:<email>:<id>` returned by `list_threads` and `search_mail`).
