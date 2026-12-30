# Dux Mail for Dux Shell (DankMaterialShell)

This directory contains the **Dux Shell / DankMaterialShell bar companion for
[Dux Mail](https://github.com/arqueon/dux-mail)** (formerly `dankmail`). **Dux Mail** is a complete multi-account Linux mail application (supporting Gmail, Microsoft Graph, and IMAP/SMTP) with a native Go background daemon, a Quickshell desktop interface (labels, snooze, search, attachments, and a rich Markdown/HTML composer), a full CLI, and a built-in `dmail mcp` server supporting Google's official Workspace Gmail MCP gateway (`gmailmcp.googleapis.com`).

While the Dux Mail desktop app and `dmail` daemon are installed separately (for example, via the `dux-mail` package), this plugin (**Dux Mail**, internal ID `dankmailUnread`) brings Dux Mail into your Dux Shell panel with live unread counts, compact filterable per-account dots with unread tooltips, an Inbox/Starred/Drafts triage popout (up to 20 recent entries), triage actions, compose and sync controls, do-not-disturb status, and quick shortcuts into Dux Mail's quick reply and rich draft editor. Mail sync, storage, account state, MCP agent tools, and mutations remain owned by the `dmail` daemon.

## Requirements & Dependencies

If you install only this plugin from the Dux Shell plugin browser, `StartupCheck.qml` checks for `dmail` on startup and blocks activation with setup instructions until `dux-mail` is installed:

- **Dux Shell / DankMaterialShell:** `>= 2.0.0`
- **Dux Mail (`dux-mail`):** `dmail` binary on `PATH` (or `~/.local/bin/dmail`) with `systemctl --user enable --now dmail` running
- **Runtime dependencies for `dux-mail`:** `quickshell`, `xdg-utils`, and optionally `gnome-keyring` / Secret Service
- **Build dependencies (if compiling from source):** `go >= 1.25`, `git`, `make`
- **Mail accounts:** configured in Dux Mail (see **Account Setup vs. Gmail MCP** below)

## Installation

Install **Dux Mail** from the Dux Shell plugin browser (or `paru -S dms-shell-plugin-dux-mail` on Arch Linux alongside `paru -S dux-mail`). The registry entry points to this `dms-plugin/` directory in the main `dux-mail` repository, so plugin and daemon development stay together.

```sh
# Install Dux Mail + runtime dependencies on Arch Linux (AUR):
paru -S dux-mail dms-shell-plugin-dux-mail
systemctl --user enable --now dmail
```

*(Upgrading from `dms-shell-plugin-dankmail` replaces the legacy package automatically while preserving your `dankmailUnread` bar placement and settings.)*

The AUR plugin package installs to DMS's system plugin directory (`/etc/xdg/quickshell/dms-plugins/dankmailUnread`). An existing user-installed copy takes precedence; move that copy out of `~/.config/DankMaterialShell/plugins/` if you want to use the packaged version. Enable **Dux Mail** in DMS Settings → Plugins and add it to the bar.

For a source install:

```sh
git clone https://github.com/arqueon/dux-mail && cd dux-mail
make build
make install PREFIX=~/.local
make install-systemd PREFIX=~/.local
make install-dms-plugin
systemctl --user enable --now dmail
```

See the [main Dux Mail README](https://github.com/arqueon/dux-mail#readme) for
account setup, `dmail mcp` agent integration, packaging, and daemon documentation.

## Account Setup vs. Gmail MCP (Two Separate OAuth Clients)

Accounts are managed by the Dux Mail app / `dmail` daemon, not inside this panel plugin:

- **1. Desktop mail accounts (Client 1 — set up FIRST for human mail):** Add your Gmail, Microsoft Graph, or IMAP/SMTP accounts in Dux Mail (**Add account**) or via CLI (`dmail account setup google` then `dmail account add google`). For Gmail desktop sync, create a regular Desktop app OAuth client in Google Cloud Console (Google Auth Platform → Clients) with *"Use this client for an AI-powered agent"* **unchecked**. See [docs/gmail-setup.md](../docs/gmail-setup.md).
- **2. AI agents / `dmail mcp` (Client 2 — optional, set up AFTERWARDS for Gmail MCP):** Only needed if you connect AI agents to Gmail. Because Google forbids wrapping desktop Gmail REST or IMAP data into MCP, Gmail accounts used by AI agents require a **second** Desktop app OAuth client in Google Cloud Console (Google Auth Platform → Clients) with **"Use this client for an AI-powered agent" checked** and `gmailmcp.googleapis.com` enabled (both clients can share the same billing-free Google Cloud project). Configure Client 2 directly inside Dux Mail under **Settings → AI / MCP** (import JSON, authorize accounts, and test connection) or via CLI:

```sh
dmail mcp auth setup --client-json ~/Downloads/agent_client_secret.json
dmail mcp auth login   # once per Gmail account (--no-browser over SSH)
dmail mcp auth test    # verify live connectivity to gmailmcp.googleapis.com
```

Microsoft Graph and generic IMAP/SMTP accounts need **no** second OAuth client — they work in `dmail mcp` as soon as they are added in Dux Mail. See [docs/gmail-mcp-setup.md](../docs/gmail-mcp-setup.md).

## Source of truth

The canonical plugin source is this directory. Note that the internal DMS plugin
identifier remains `"dankmailUnread"` so existing user bar layouts and settings
migrate across the Dux Mail rename without manual reconfiguration.

## Controls and connection status

Left click opens the popout, middle click shows or hides the app, and right
click requests synchronization. Hover over an account dot or action button for its label.
Click an account dot to filter the popout to that account; click again to show all accounts.
The badge counts unread Inbox mail even when the popout shows Starred or Drafts.
On JMAP accounts it also counts new unread mail that a server filter filed straight
into a folder; the popout's Inbox view lists that mail until it is read.
English is the source language; the plugin includes Spanish translations
selected by DMS. The desktop application's language setting is separate.

If the daemon disconnects, the plugin clears its old mail rows and retries
over `$XDG_RUNTIME_DIR/duxmail.sock`.
A failed request shows an error instead of claiming that the mailbox is empty;
open Dux Mail to inspect the account and retry. The event subscription reconnects
independently if only that connection fails. A safety poll runs every minute.

Both `make install-dms-plugin` and the packaged plugin install `translations/`.
When updating a local copy or symlink, run `dms ipc plugin-scan reload dankmailUnread`.
