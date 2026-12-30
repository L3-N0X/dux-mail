# JMAP accounts (Stalwart, Fastmail and other JMAP servers)

Dux Mail talks to JMAP servers natively ([RFC 8620](https://www.rfc-editor.org/rfc/rfc8620) core,
[RFC 8621](https://www.rfc-editor.org/rfc/rfc8621) mail). There is no IMAP or SMTP involved: sync,
search, drafts, sending, labels and push notifications all go over JMAP.

## Adding an account

**In the app:** Add account → JMAP. Pick a preset (Stalwart, Fastmail or custom), enter the
server URL and your email, then choose an authentication method:

| Method   | Use it for                                                                  |
|----------|-----------------------------------------------------------------------------|
| `basic`  | Mailbox password or app password (Stalwart and most self-hosted servers)    |
| `bearer` | API tokens (Fastmail: Settings → Privacy & Security → Integrations → API tokens) |
| `oauth`  | Servers that publish OAuth 2.0 / OpenID Connect metadata (PKCE login)       |

A host name such as `mail.example.com` is enough: Dux Mail discovers the session through
`/.well-known/jmap`. The connection is tested before anything is saved, and the password or
token is stored in your system keyring.

**From the CLI:**

```sh
# Stalwart with a password (read from a TTY prompt, or stdin with --secret-stdin)
dmail account add jmap you@example.com --preset stalwart --server https://mail.example.com

# Fastmail with an API token
dmail account add jmap you@fastmail.com --preset fastmail --auth bearer

# A server with OAuth (endpoints are discovered from the server)
dmail account add jmap you@example.com --server https://mail.example.com --auth oauth --client-id <client-id>
```

## Self-hosted servers with a private CA

For a LAN server whose TLS certificate is signed by your own certificate authority, point Dux
Mail at the CA's PEM file instead of disabling verification. It is trusted in addition to the
system certificates for the JMAP API, push connections and, with OAuth, for discovery, the login
code exchange and token refresh.

- In the app: the "Custom CA certificate" field of the JMAP form (password, token and OAuth modes).
- CLI: `--ca-cert /path/to/ca.pem`.

Servers on `localhost` / loopback addresses are accepted without a CA file.

## Changing settings later

Changing a setting doesn't require re-adding the account:

- **Password or token:** Settings → Accounts → key icon, or
  `dmail account jmap-credentials <account-id>` (tested before it is saved).
- **OAuth accounts:** the key icon, or `dmail account reauth <account-id>`, re-runs the login.
- **Connection settings:** Settings → Accounts → tune icon, or `dmail account jmap-config <account-id>`:

| Setting | CLI flag | Default |
|---|---|---|
| Push transport | `--push-transport auto\|eventsource\|websocket` | `auto`: EventSource, falling back to WebSocket ([RFC 8887](https://www.rfc-editor.org/rfc/rfc8887)) when the server rejects it |
| Initial sync limit | `--sync-limit N` | 200 threads per monitored mailbox |
| Custom CA | `--ca-cert PATH` | none |
| Webmail link | `--webmail URL` | none (Fastmail preset sets it) |
| Mailbox overrides | `--inbox-mailbox`, `--archive-mailbox`, `--trash-mailbox`, `--junk-mailbox`, `--sent-mailbox`, `--drafts-mailbox` | detected from each mailbox's server role |

With `jmap-config`, only the flags you pass are changed, and an empty value (`--webmail ""`)
clears a setting. Mailbox overrides take JMAP mailbox IDs; use them when a server doesn't set
roles on its mailboxes. Monitored labels are kept when these settings change.

## What works

- **Sync:** the first sync is resumable (checkpointed in batches), later syncs use
  `Email/changes` and `Thread/changes`. A label deleted on the server during the first sync is
  skipped.
- **Push:** new mail arrives through EventSource or WebSocket push. A revoked password or
  token is reported as a sign-in problem instead of being retried in the background.
- **Notifications:** new Inbox mail notifies, and so does new unread mail that a server filter
  (e.g. Sieve) files straight into a folder. Mail filed into Archive, Junk or Trash, or marked
  read by the filter, stays silent.
- **Labels:** custom mailboxes appear as labels. Deleting a label never deletes mail.
- **Drafts:** drafts sync both ways and keep the sending alias they were written from. If a
  save fails on the server (for example over quota), the previous server copy of the draft is
  kept.
- **Sending:** uses JMAP submission with the identity you pick. A From address that doesn't
  match any server identity (exact address or `*@domain` wildcard) is refused.
- **Read-only accounts** and servers without submission support hide compose and reply.
- **Search:** server-side full-history search with highlighted excerpts when the server
  supports `SearchSnippet/get`.
- **Contacts:** recipient autocomplete uses JMAP Contacts
  ([RFC 9610](https://www.rfc-editor.org/rfc/rfc9610)) when the server offers it.
