// Package oauth runs the OAuth 2.0 desktop (loopback) flow for Gmail
// accounts: it opens the consent URL in the browser, listens on a
// localhost redirect for the code, exchanges it, and hands the token to
// the keyring. Mail scopes stay minimal (gmail.modify + gmail.send —
// never the full https://mail.google.com/ scope); see GmailScopes for
// the read-only contacts extension.
package oauth

import (
	"fmt"
	"strings"
)

// GmailScopes is the exact scope set requested at consent for the human desktop app.
// Mail access stays minimal per spec §3.2 (gmail.modify + gmail.send, NEVER full
// mailbox); the two read-only contacts scopes feed the compose
// autocomplete (People API) and were a deliberate, user-approved
// extension. Accounts consented before the extension keep working —
// only Google-contact suggestions require a re-consent.
var GmailScopes = []string{
	"https://www.googleapis.com/auth/gmail.modify",
	"https://www.googleapis.com/auth/gmail.send",
	"https://www.googleapis.com/auth/contacts.readonly",
	"https://www.googleapis.com/auth/contacts.other.readonly",
}

// GmailMCPScopes is the default OAuth scope set for the official Google
// Workspace Gmail MCP server (`gmailmcp.googleapis.com`) using a dedicated
// AI-agent OAuth client. openid + userinfo.email resolve the account address
// via OIDC without calling the legacy Gmail REST API.
var GmailMCPScopes = []string{
	"https://www.googleapis.com/auth/gmail.modify",
	"https://www.googleapis.com/auth/gmail.send",
	"https://www.googleapis.com/auth/gmail.labels",
	"openid",
	"https://www.googleapis.com/auth/userinfo.email",
}

// GmailMCPDraftScopes covers triage, search, labels, and draft authoring
// on gmailmcp.googleapis.com without outbound send permissions (for
// `/mcp/v1self` or `--mode draft` headless agents).
var GmailMCPDraftScopes = []string{
	"https://www.googleapis.com/auth/gmail.modify",
	"https://www.googleapis.com/auth/gmail.labels",
	"openid",
	"https://www.googleapis.com/auth/userinfo.email",
}

// GmailMCPReadOnlyScopes covers read-only search and inspection on
// gmailmcp.googleapis.com.
var GmailMCPReadOnlyScopes = []string{
	"https://www.googleapis.com/auth/gmail.readonly",
	"openid",
	"https://www.googleapis.com/auth/userinfo.email",
}

// GmailMCPScopesForProfile resolves a CLI scope preset ("full", "draft", or
// "readonly") into a fresh scope slice.
func GmailMCPScopesForProfile(profile string) ([]string, error) {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "", "full":
		return append([]string(nil), GmailMCPScopes...), nil
	case "draft":
		return append([]string(nil), GmailMCPDraftScopes...), nil
	case "readonly":
		return append([]string(nil), GmailMCPReadOnlyScopes...), nil
	default:
		return nil, fmt.Errorf("invalid Gmail MCP scope profile %q (want full, draft, or readonly)", profile)
	}
}

// GraphScopes is the Microsoft Graph equivalent, same minimality rule:
// mailbox read/write + send, the profile (for the account's address),
// and offline_access for the refresh token. Never Mail.ReadWrite.Shared
// or directory scopes.
var GraphScopes = []string{
	"https://graph.microsoft.com/Mail.ReadWrite",
	"https://graph.microsoft.com/Mail.Send",
	"https://graph.microsoft.com/User.Read",
	"offline_access",
}
