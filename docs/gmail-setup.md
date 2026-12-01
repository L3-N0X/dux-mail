# Gmail account setup

Dux Mail (`dux-mail`) talks to Gmail using **your own free Google OAuth Desktop client(s)** created in Google Cloud Console.

## One or two Google OAuth clients?

Under Google's **Workspace AI Tools Addendum** (effective **February 1, 2027**), AI agents cannot access Gmail through a human desktop REST client or wrap Gmail REST/IMAP data as an MCP server — agent traffic must go through Google's official `gmailmcp.googleapis.com` endpoint using a dedicated OAuth client marked **"Use this client for an AI-powered agent"**.

| How you use Dux Mail | What to configure |
|---|---|
| **Desktop mail only** (Quickshell UI, DMS bar, `dmail` human CLI) | **Client 1 only** — one regular Desktop app OAuth client (leave **"Use this client for an AI-powered agent" unchecked**), set up via the in-app wizard or `dmail account setup google`. |
| **Desktop mail + AI agents (`dmail mcp`)** | **Both clients (2 separate Desktop app OAuth clients)** — **Client 1** for human desktop mail (AI-agent box **unchecked**) **plus** **Client 2** for `dmail mcp` (**"Use this client for an AI-powered agent" checked** via `dmail mcp auth setup` + `dmail mcp auth login`). |
| **Headless MCP-only server** (`dmail mcp --no-daemon`, no desktop UI) | **Client 2 only** — the AI-agent Desktop client + `gmailmcp.googleapis.com` (see [`gmail-mcp-setup.md`](gmail-mcp-setup.md)). |

> **Tip:** Both clients can live in the **same** Google Cloud project (or in two separate projects). Keeping billing disabled on the project uses Google's **Standard Tier** (up to **5,000 MCP requests/day** per project and product starting April 1, 2027). `dmail mcp auth setup` enforces that Client 2's Client ID differs from Client 1's Client ID.

---

## Client 1: Human desktop mail (UI, DMS bar & `dmail` CLI)

The app starts in testing mode with you as the only test user; the last step publishes it to production **without** submitting it for Google verification — for personal use none is needed.

**The easiest path is the in-app wizard** (tray → Open Dux Mail → the person-add button, or the "Add a Gmail account" button when no account exists): it walks you through the exact steps below with direct links, takes the Client ID/Secret (or `client_secret_*.json`), and runs the OAuth consent — no environment variables needed. Credentials and tokens land in your system keyring (`provider/google` and per-account slots). The steps are served by the daemon over IPC (`accounts.gmail.setupGuide`), same pattern as `dankcalendar`.

APIs to enable:

- **Gmail API** (`gmail.googleapis.com`) — mail triage, replies, compose, and attachments (`xdg-open`)
- **People API** (`people.googleapis.com`) — read-only recipient autocomplete

Scopes requested:

- `gmail.modify` — read messages, change labels (read/star/archive/trash)
- `gmail.send` — send replies and new messages
- `contacts.readonly` — suggest saved Google contacts
- `contacts.other.readonly` — suggest Google "Other contacts"

The full-access scope (`https://mail.google.com/`) is never used.

### Steps (what the wizard walks you through)

1. Create a project at <https://console.cloud.google.com/projectcreate> (any name, e.g. `"dux-mail"`).
2. Enable the **Gmail API**: <https://console.cloud.google.com/apis/library/gmail.googleapis.com>.
   ⚠️ Ignore the "Create credentials" button the console offers right after enabling — it steers you toward a **service account** or API key, neither of which works for a personal mailbox. Dux Mail needs an **OAuth client ID (Desktop app)**, created in step 7 once the consent screen exists.
3. Enable the **People API**: <https://console.cloud.google.com/apis/library/people.googleapis.com>.
4. Configure the Google Auth Platform (<https://console.cloud.google.com/auth/overview>): app name anything (e.g. `"Dux Mail"`), user support email your own address, audience **External**.
5. On **Data Access** (<https://console.cloud.google.com/auth/scopes>), add `gmail.modify`, `gmail.send`, `contacts.readonly`, and `contacts.other.readonly`. The configured scopes must match those requested during sign-in.
6. Add yourself as a **test user** on the Audience page (<https://console.cloud.google.com/auth/audience>).
7. Create an OAuth client of type **Desktop app** (<https://console.cloud.google.com/auth/clients>) and copy or download the JSON (Client ID and Client Secret):
   - Leave **"Use this client for an AI-powered agent" unchecked** for this human desktop mail client.
8. **Publish the app** on the Audience page (<https://console.cloud.google.com/auth/audience> → **"Publish app"** → confirm; do **not** submit for verification):
   - If **"Publish app"** is disabled, first complete **Branding** (<https://console.cloud.google.com/auth/branding>): set an app name, user support email, homepage URL, privacy policy URL, and authorized domain (leave **App logo** empty so verification is not triggered), click **Save**, then return to **Audience** and publish.
   - Google expires refresh tokens of testing-mode apps every **7 days**, which would force weekly re-auth. After publishing, the consent screen shows *"Google hasn't verified this app"* — click **Advanced → Go to Dux Mail (unsafe)**; that warning is expected and only appears during consent.
9. Enter the credentials in the wizard and authorize in the browser — or use the CLI:
   ```bash
   # Save Client 1 once for reuse across all Gmail accounts:
   dmail account setup google --client-json ~/Downloads/client_secret_desktop.json
   # Connect each Gmail account in the browser:
   dmail account add google
   ```
   *(Or run `dmail account add-gmail --client-json client_secret.json` directly.)*

If a token does expire or is revoked (`auth_error` on the account), the key button in Settings → Accounts re-runs the consent with the stored client — no need to re-enter credentials. CLI: `dmail account reauth`.

The account's address is read from the authorized Gmail profile (you never type it), and the token plus your OAuth client are stored in your system keyring and protected local store (`0600`) — so token refresh works no matter how the daemon is started (`systemd`, terminal, etc.).

---

## Client 2: Adding AI-agent access (`dmail mcp`)

If you connect Gmail accounts to `dmail mcp` (Claude Code, Gemini CLI / Antigravity, Codex, OpenCode, Hermes, etc.), configure this **second** Desktop app OAuth client alongside Client 1:

1. In Google Cloud Console (same project or another project with billing disabled for Standard Tier), enable **Gmail MCP Service** (`gmailmcp.googleapis.com`): <https://console.cloud.google.com/apis/library/gmailmcp.googleapis.com>.
2. On **Data Access** (<https://console.cloud.google.com/auth/scopes>), make sure these scopes are also present alongside `gmail.modify` and `gmail.send` (required unless using `--scopes draft` / `/mcp/v1self`):
   - `openid`
   - `https://www.googleapis.com/auth/userinfo.email`
   - `https://www.googleapis.com/auth/gmail.labels`
   *(If this is a separate project, complete Branding, Audience **External**, and **Publish app** without verification here too.)*
3. On **Clients** (<https://console.cloud.google.com/auth/clients>), create a **second Desktop app** client (for example `"Dux Mail Agent MCP"`) with **"Use this client for an AI-powered agent" checked**, and download its JSON.
4. Register Client 2 and authorize each Gmail account **directly in the desktop app under Settings → AI / MCP** (import `client_secret_agent.json` and click **Authorize Gmail account**), or via CLI (stored separately in `provider/google-agent` and `mcp-agent-tokens.json`, never touching Client 1):
   ```bash
   dmail mcp auth setup --client-json ~/Downloads/client_secret_agent.json
   dmail mcp auth login   # once per Gmail account (--no-browser on SSH/headless hosts)
   dmail mcp auth status
   dmail mcp auth test
   ```

See [Official Google Workspace Gmail MCP Setup](gmail-mcp-setup.md) (or run `dmail mcp auth guide`) for full details on `/mcp/v1` HITL approvals vs. headless `/mcp/v1self --no-daemon`, quotas, and non-Google IMAP/Microsoft accounts.

## Synchronization and quota errors

A quota-specific 403 or 429 is a temporary usage limit, not a request for new consent. Dux Mail paces requests and retries the failing read while retaining progress in memory. See [Gmail synchronization and quota limits](gmail-sync-limits.md).

If Gmail rejects an expired access token with 401, Dux Mail attempts one renewal before requesting consent again. A revoked refresh token still requires reconnecting the account.
