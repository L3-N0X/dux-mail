# Official Google Workspace Gmail MCP Setup (`dmail mcp`)

Dux Mail separates **human desktop mail** from **AI-agent MCP access** so both comply with Google's **Workspace AI Tools Addendum** (effective **February 1, 2027**) and **Workspace MCP usage tiers** (effective **April 1, 2027**).

## Do you need both OAuth clients?

**Yes, if you read/triage Gmail in Dux Mail (desktop UI, DMS bar, or human CLI) AND connect AI agents via `dmail mcp`**, you must configure **two separate Desktop app OAuth clients**:

1. **Client 1 — Human desktop mail** (`provider/google`): regular **Desktop app** client with **"Use this client for an AI-powered agent" UNCHECKED** (see [Gmail account setup](gmail-setup.md)).
2. **Client 2 — AI-agent MCP** (`provider/google-agent`): second **Desktop app** client with **"Use this client for an AI-powered agent" CHECKED** (configured below via `dmail mcp auth setup` + `dmail mcp auth login`).

Only in single-surface setups do you need just one:
- **Desktop mail only** (no `dmail mcp` on Gmail): only **Client 1** ([`gmail-setup.md`](gmail-setup.md)).
- **Headless MCP-only server** (`dmail mcp --no-daemon`, no desktop UI/daemon sync): only **Client 2** (steps below).

Both clients can live in the **same** Google Cloud project or in separate projects. Keeping billing disabled ensures the project stays in Google's free **Standard Tier**.

## Dual-Client Architecture

| Surface | Transport | OAuth Client | Desktop Attachments (`xdg-open`) |
|---|---|---|---|
| **Human desktop UI** (Quickshell, DMS bar, `dmail` human CLI) | Gmail REST API + SQLite cache | **Client 1:** Desktop OAuth client (`provider/google`, AI-agent box **unchecked**) | Unaffected (`attachments.open` → `ensureAttachmentCached` → `xdg-open`) |
| **AI agent MCP** (`dmail mcp`, default `--gmail-backend official`) | Streamable HTTP JSON-RPC 2.0 against `https://gmailmcp.googleapis.com/mcp/v1` (or `/mcp/v1self`) | **Client 2:** Dedicated AI-agent Desktop OAuth client (`provider/google-agent`, **"Use this client for an AI-powered agent" checked**) | Agents inspect attachment metadata; `fetch_attachment` / `save_attachment` for Gmail return a clear error until Google exposes attachment RPCs |
| **Non-Google accounts** (IMAP, Microsoft Graph) | Local daemon IPC / SQLite | Per-account IMAP/Graph config | Daemon `attachments.fetch` / `attachments.saveAs` continue working normally |

> **Critical policy rule:** Google prohibits AI agents from wrapping Gmail REST API or IMAP data as an MCP server, and requires OAuth clients used by AI agents to have **"Use this client for an AI-powered agent"** enabled in Google Auth Platform. For applications serving both humans and agents, Google specifies using a second, separate OAuth client for agent traffic. `dmail mcp auth setup` enforces that the agent Client ID differs from the desktop REST Client ID.

## Setup Steps (Client 2: AI-Agent MCP)

If you have not already configured human desktop mail in Dux Mail, also follow [Gmail account setup](gmail-setup.md) to set up **Client 1** (`dmail account setup google`).

1. **Enable APIs in Google Cloud Console** (you can reuse Client 1's project or create a separate project with billing disabled to stay in Standard Tier):
   - **Gmail API** (`gmail.googleapis.com`): <https://console.cloud.google.com/apis/library/gmail.googleapis.com>
   - **Gmail MCP Service** (`gmailmcp.googleapis.com`): <https://console.cloud.google.com/apis/library/gmailmcp.googleapis.com>
2. **Ensure Consent Screen is External & In Production** (avoids the 7-day refresh token expiration in Testing mode):
   - On **Branding** (<https://console.cloud.google.com/auth/branding>), set an app name, user support email, homepage URL, privacy policy URL, and authorized domain — **leave App logo empty** so Google verification is not required.
   - On **Audience** (<https://console.cloud.google.com/auth/audience>), keep **External** and click **Publish app** → confirm (do **not** submit for verification). Note: Google disables **"Publish app"** until those Branding URLs/domain are filled in.
3. **Add Data Access Scopes** (<https://console.cloud.google.com/auth/scopes>):
   - `openid`
   - `https://www.googleapis.com/auth/userinfo.email` *(used by `dmail mcp auth login` to resolve the account address via OIDC without calling Gmail REST)*
   - `https://www.googleapis.com/auth/gmail.modify`
   - `https://www.googleapis.com/auth/gmail.labels`
   - `https://www.googleapis.com/auth/gmail.send` *(required for `--scopes full` / `/mcp/v1`; omitted if using `--scopes draft` / `/mcp/v1self`)*
4. **Create the SECOND Desktop OAuth client**:
   - Open **Google Auth Platform → Clients** (<https://console.cloud.google.com/auth/clients>) → **+ Create client** → **Desktop app** (for example `"Dux Mail Agent MCP"`). Do **not** edit or reuse Client 1.
   - Check **"Use this client for an AI-powered agent"** (Spanish UI: *"Usar este cliente para un agente potenciado por IA"*).
   - Download the `client_secret_*.json` file immediately.
5. **Save the agent OAuth client in Dux Mail** (stored only on `provider/google-agent` and never shared with desktop REST):
   ```bash
   dmail mcp auth setup --client-json ~/Downloads/agent_client_secret.json
   ```
6. **Authorize each Gmail account for AI-agent MCP** (runs PKCE consent and resolves your address via OIDC `userinfo`, without calling Gmail REST; accepts the *"Google hasn't verified this app"* prompt via **Advanced → Go to ... (unsafe)**):
   ```bash
   dmail mcp auth login
   # On headless machines / SSH (e.g. sinope):
   dmail mcp auth login --no-browser
   ```
   Optional flags:
   - `--scopes full|draft|readonly` (`full` default; `draft` omits `gmail.send`; `readonly` requests `gmail.readonly`)
   - `--endpoint auto|v1|v1self`
7. **Verify configuration and live upstream connectivity** *(or check live Client 2 and per-account status inside Dux Mail under **Settings → AI / MCP**)*:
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
