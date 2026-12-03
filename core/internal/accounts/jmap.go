package accounts

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	gojmap "git.sr.ht/~rockorager/go-jmap"
	jmapmail "git.sr.ht/~rockorager/go-jmap/mail"
	"git.sr.ht/~rockorager/go-jmap/mail/emailsubmission"

	"github.com/arqueon/dux-mail/core/ent"
	entaccount "github.com/arqueon/dux-mail/core/ent/account"
	"github.com/arqueon/dux-mail/core/internal/keyring"
	"github.com/arqueon/dux-mail/core/internal/oauth"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

const (
	// JMAPAuthBasic authenticates with HTTP Basic (username + password/app password).
	JMAPAuthBasic = "basic"
	// JMAPAuthBearer authenticates with an HTTP Bearer API or OAuth access token.
	JMAPAuthBearer = "bearer"
	// JMAPAuthOAuth authenticates with an auto-refreshing OAuth 2.0 / OIDC token.
	JMAPAuthOAuth = "oauth"
)

// JMAPRoleOverrides allows pinning explicit JMAP mailbox IDs per special-use
// role when a server omits RFC 8621 roles or uses non-standard folder names.
type JMAPRoleOverrides struct {
	Inbox   string `json:"inbox,omitempty"`
	Archive string `json:"archive,omitempty"`
	Trash   string `json:"trash,omitempty"`
	Junk    string `json:"junk,omitempty"`
	Sent    string `json:"sent,omitempty"`
	Drafts  string `json:"drafts,omitempty"`
}

func (o JMAPRoleOverrides) isEmpty() bool {
	return o.Inbox == "" && o.Archive == "" && o.Trash == "" && o.Junk == "" && o.Sent == "" && o.Drafts == ""
}

func (o *JMAPRoleOverrides) normalize() {
	o.Inbox = strings.TrimSpace(o.Inbox)
	o.Archive = strings.TrimSpace(o.Archive)
	o.Trash = strings.TrimSpace(o.Trash)
	o.Junk = strings.TrimSpace(o.Junk)
	o.Sent = strings.TrimSpace(o.Sent)
	o.Drafts = strings.TrimSpace(o.Drafts)
}

func (o JMAPRoleOverrides) toMap() map[string]any {
	m := map[string]any{}
	if o.Inbox != "" {
		m["inbox"] = o.Inbox
	}
	if o.Archive != "" {
		m["archive"] = o.Archive
	}
	if o.Trash != "" {
		m["trash"] = o.Trash
	}
	if o.Junk != "" {
		m["junk"] = o.Junk
	}
	if o.Sent != "" {
		m["sent"] = o.Sent
	}
	if o.Drafts != "" {
		m["drafts"] = o.Drafts
	}
	return m
}

func roleOverridesFromAny(raw any) JMAPRoleOverrides {
	var o JMAPRoleOverrides
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return o
	}
	o.Inbox, _ = m["inbox"].(string)
	o.Archive, _ = m["archive"].(string)
	o.Trash, _ = m["trash"].(string)
	o.Junk, _ = m["junk"].(string)
	o.Sent, _ = m["sent"].(string)
	o.Drafts, _ = m["drafts"].(string)
	o.normalize()
	return o
}

// JMAPConfig is the non-secret connection config stored in Account.config.
// The password or bearer token lives in the keyring only (KeyJMAPSecret).
type JMAPConfig struct {
	// SessionURL is the JMAP session or discovery URL (e.g.
	// "https://mail.example.com/.well-known/jmap" or
	// "https://api.fastmail.com/jmap/session"). Bare hosts/origins are
	// normalized to https://<host>/.well-known/jmap.
	SessionURL string `json:"sessionUrl"`
	// AuthMethod is "basic" (default) or "bearer".
	AuthMethod string `json:"authMethod"`
	// Username is the login identifier for Basic auth (defaults to email
	// when empty; Stalwart installations sometimes use the local-part only).
	Username string `json:"username,omitempty"`
	// AccountID pins a specific JMAP accountId from the session. When empty,
	// the session's primary urn:ietf:params:jmap:mail account is used.
	AccountID string `json:"accountId,omitempty"`
	// WebmailURL optionally opens the server's webmail in the browser.
	WebmailURL string `json:"webmailUrl,omitempty"`
	// InitialMailboxLimit bounds how many threads per monitored mailbox are
	// pulled during an initial full sync (0 uses the provider default of 200).
	InitialMailboxLimit int `json:"initialMailboxLimit,omitempty"`
	// PushTransport selects the JMAP push transport: "auto" (default, SSE with
	// WebSocket fallback), "eventsource", or "websocket" (RFC 8887).
	PushTransport string `json:"pushTransport,omitempty"`
	// CACertPath optionally points to a PEM-encoded CA certificate file to
	// trust for private-LAN / self-hosted JMAP servers (e.g. Stalwart on LAN).
	CACertPath string `json:"caCertPath,omitempty"`
	// RoleOverrides optionally pins explicit JMAP mailbox IDs for special-use
	// roles (Inbox, Archive, Trash, Junk, Sent, Drafts).
	RoleOverrides JMAPRoleOverrides `json:"roleOverrides,omitempty"`
	// ReadOnly caches whether the JMAP account reported isReadOnly=true.
	ReadOnly bool `json:"readOnly,omitempty"`
	// NoSubmission caches whether the JMAP server/account lacked urn:ietf:params:jmap:submission.
	NoSubmission bool `json:"noSubmission,omitempty"`
	// OAuth 2.0 / OIDC endpoint metadata for authMethod == "oauth".
	// Client secrets and tokens are stored only in the keyring.
	OAuthIssuer   string   `json:"oauthIssuer,omitempty"`
	OAuthAuthURL  string   `json:"oauthAuthUrl,omitempty"`
	OAuthTokenURL string   `json:"oauthTokenUrl,omitempty"`
	OAuthScopes   []string `json:"oauthScopes,omitempty"`
}

// JMAPPreset pre-fills the JMAP setup form for well-known servers.
type JMAPPreset struct {
	Key        string `json:"key"`
	Label      string `json:"label"`
	SessionURL string `json:"sessionUrl"`
	AuthMethod string `json:"authMethod"`
	WebmailURL string `json:"webmailUrl,omitempty"`
	Note       string `json:"note,omitempty"`
	NoteURL    string `json:"noteUrl,omitempty"`
}

// JMAPPresets returns built-in JMAP server presets.
func JMAPPresets() []JMAPPreset {
	return []JMAPPreset{
		{
			Key:        "stalwart",
			Label:      "Stalwart (self-hosted)",
			SessionURL: "",
			AuthMethod: JMAPAuthBasic,
			Note:       "Enter your Stalwart server URL (e.g. https://mail.example.com) — /.well-known/jmap is discovered automatically. Use your mailbox password or app password (and username if different from your email).",
			NoteURL:    "https://stalw.art/docs/jmap/overview",
		},
		{
			Key:        "fastmail",
			Label:      "Fastmail",
			SessionURL: "https://api.fastmail.com/jmap/session",
			AuthMethod: JMAPAuthBearer,
			WebmailURL: "https://app.fastmail.com",
			Note:       "Fastmail JMAP uses an API token (Settings -> Privacy & Security -> Integrations -> API tokens) with Mail access.",
			NoteURL:    "https://www.fastmail.help/hc/en-us/articles/5254602856719",
		},
		{
			Key:        "custom",
			Label:      "Custom JMAP server",
			AuthMethod: JMAPAuthBasic,
		},
	}
}

// NormalizeJMAPSessionURL turns a user-entered server host or URL into a valid
// JMAP session/discovery URL (RFC 8620 Section 2.2):
//   - "mail.example.com" -> "https://mail.example.com/.well-known/jmap"
//   - "https://mail.example.com" -> "https://mail.example.com/.well-known/jmap"
//   - "https://mail.example.com/jmap/session" -> unchanged
func NormalizeJMAPSessionURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("JMAP server URL is required")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid JMAP server URL %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("unsupported URL scheme %q (expected https or http)", u.Scheme)
	}
	if scheme == "http" && !IsLoopbackHost(u.Hostname()) {
		return "", errors.New("plain HTTP is only allowed for loopback hosts; use https://")
	}
	u.Scheme = scheme
	if u.Path == "" || u.Path == "/" {
		u.Path = "/.well-known/jmap"
	}
	return u.String(), nil
}

func (c *JMAPConfig) normalize(email string) error {
	normalizedURL, err := NormalizeJMAPSessionURL(c.SessionURL)
	if err != nil {
		return err
	}
	c.SessionURL = normalizedURL
	switch strings.ToLower(strings.TrimSpace(c.AuthMethod)) {
	case "", JMAPAuthBasic:
		c.AuthMethod = JMAPAuthBasic
	case JMAPAuthBearer:
		c.AuthMethod = JMAPAuthBearer
	case JMAPAuthOAuth:
		c.AuthMethod = JMAPAuthOAuth
	default:
		return fmt.Errorf("unknown JMAP auth method %q (basic|bearer|oauth)", c.AuthMethod)
	}
	c.Username = strings.TrimSpace(c.Username)
	if c.AuthMethod == JMAPAuthBasic && c.Username == "" {
		c.Username = strings.TrimSpace(email)
	}
	c.AccountID = strings.TrimSpace(c.AccountID)
	c.WebmailURL = strings.TrimSpace(c.WebmailURL)
	c.OAuthIssuer = strings.TrimSpace(c.OAuthIssuer)
	c.OAuthAuthURL = strings.TrimSpace(c.OAuthAuthURL)
	c.OAuthTokenURL = strings.TrimSpace(c.OAuthTokenURL)
	c.CACertPath = expandLocalPath(c.CACertPath)
	c.RoleOverrides.normalize()
	if c.InitialMailboxLimit < 0 {
		c.InitialMailboxLimit = 0
	}
	switch strings.ToLower(strings.TrimSpace(c.PushTransport)) {
	case "", "auto":
		c.PushTransport = ""
	case "eventsource", "sse":
		c.PushTransport = "eventsource"
	case "websocket", "ws":
		c.PushTransport = "websocket"
	default:
		return fmt.Errorf("unknown JMAP push transport %q (auto|eventsource|websocket)", c.PushTransport)
	}
	return nil
}

func (c *JMAPConfig) toMap() map[string]any {
	m := map[string]any{
		"sessionUrl": c.SessionURL,
		"authMethod": c.AuthMethod,
	}
	if c.Username != "" {
		m["username"] = c.Username
	}
	if c.AccountID != "" {
		m["accountId"] = c.AccountID
	}
	if c.WebmailURL != "" {
		m["webmailUrl"] = c.WebmailURL
	}
	if c.InitialMailboxLimit > 0 {
		m["initialMailboxLimit"] = c.InitialMailboxLimit
	}
	if c.PushTransport != "" {
		m["pushTransport"] = c.PushTransport
	}
	if c.CACertPath != "" {
		m["caCertPath"] = c.CACertPath
	}
	if !c.RoleOverrides.isEmpty() {
		m["roleOverrides"] = c.RoleOverrides.toMap()
	}
	if c.ReadOnly {
		m["readOnly"] = true
	}
	if c.NoSubmission {
		m["noSubmission"] = true
	}
	if c.OAuthIssuer != "" {
		m["oauthIssuer"] = c.OAuthIssuer
	}
	if c.OAuthAuthURL != "" {
		m["oauthAuthUrl"] = c.OAuthAuthURL
	}
	if c.OAuthTokenURL != "" {
		m["oauthTokenUrl"] = c.OAuthTokenURL
	}
	if len(c.OAuthScopes) > 0 {
		m["oauthScopes"] = c.OAuthScopes
	}
	return m
}

// jmapConfigKeys lists every Account.Config key owned by JMAPConfig.toMap.
// Keys outside this set (such as the monitored "labels" list shared with the
// other providers) belong to other settings and must survive a config save.
var jmapConfigKeys = []string{
	"sessionUrl", "authMethod", "username", "accountId", "webmailUrl",
	"initialMailboxLimit", "pushTransport", "caCertPath", "roleOverrides",
	"readOnly", "noSubmission", "oauthIssuer", "oauthAuthUrl",
	"oauthTokenUrl", "oauthScopes",
}

// mergeJMAPConfig returns existing with every JMAPConfig-owned key replaced
// by cfg's values (absent ones cleared) and all other keys kept as they are.
func mergeJMAPConfig(existing map[string]any, cfg *JMAPConfig) map[string]any {
	merged := make(map[string]any, len(existing)+len(jmapConfigKeys))
	for k, v := range existing {
		merged[k] = v
	}
	for _, k := range jmapConfigKeys {
		delete(merged, k)
	}
	for k, v := range cfg.toMap() {
		merged[k] = v
	}
	return merged
}

// JMAPConfigFromMap decodes Account.Config back into a normalized JMAPConfig.
func JMAPConfigFromMap(m map[string]any, email string) (JMAPConfig, error) {
	var cfg JMAPConfig
	if m != nil {
		cfg.SessionURL, _ = m["sessionUrl"].(string)
		cfg.AuthMethod, _ = m["authMethod"].(string)
		cfg.Username, _ = m["username"].(string)
		cfg.AccountID, _ = m["accountId"].(string)
		cfg.WebmailURL, _ = m["webmailUrl"].(string)
		switch v := m["initialMailboxLimit"].(type) {
		case float64:
			cfg.InitialMailboxLimit = int(v)
		case int:
			cfg.InitialMailboxLimit = v
		}
		cfg.PushTransport, _ = m["pushTransport"].(string)
		cfg.CACertPath, _ = m["caCertPath"].(string)
		cfg.RoleOverrides = roleOverridesFromAny(m["roleOverrides"])
		cfg.ReadOnly, _ = m["readOnly"].(bool)
		cfg.NoSubmission, _ = m["noSubmission"].(bool)
		cfg.OAuthIssuer, _ = m["oauthIssuer"].(string)
		cfg.OAuthAuthURL, _ = m["oauthAuthUrl"].(string)
		cfg.OAuthTokenURL, _ = m["oauthTokenUrl"].(string)
		switch sc := m["oauthScopes"].(type) {
		case []any:
			for _, item := range sc {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					cfg.OAuthScopes = append(cfg.OAuthScopes, strings.TrimSpace(s))
				}
			}
		case []string:
			cfg.OAuthScopes = append([]string(nil), sc...)
		}
	}
	if err := cfg.normalize(email); err != nil {
		return JMAPConfig{}, err
	}
	return cfg, nil
}

// jmapAuthTransport attaches Basic or Bearer credentials to outbound requests
// while blocking HTTPS-to-HTTP credential downgrades on redirects.
type jmapAuthTransport struct {
	base       http.RoundTripper
	authHeader string
	requireTLS bool
}

func (t *jmapAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.requireTLS && !strings.EqualFold(req.URL.Scheme, "https") && !IsLoopbackHost(req.URL.Hostname()) {
		return nil, errors.New("refusing to send JMAP credentials over insecure HTTP redirect")
	}
	cloned := req.Clone(req.Context())
	if t.authHeader != "" {
		cloned.Header.Set("Authorization", t.authHeader)
	}
	return t.base.RoundTrip(cloned)
}

func expandLocalPath(raw string) string {
	p := strings.TrimPrefix(strings.TrimSpace(raw), "file://")
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p[1:], "/"))
		}
	}
	return p
}

// BuildJMAPTLSConfig builds a TLS 1.2+ config for host, trusting caCertPath
// (PEM) in addition to the system root pool when provided, and relaxing
// verification only for loopback hosts without an explicit CA cert.
func BuildJMAPTLSConfig(host, caCertPath string) (*tls.Config, error) {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	caPath := expandLocalPath(caCertPath)
	if caPath != "" {
		pemBytes, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("read custom CA certificate %s: %w", caPath, err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("custom CA certificate %s contains no valid PEM certificates", caPath)
		}
		tlsCfg.RootCAs = pool
		return tlsCfg, nil
	}
	tlsCfg.InsecureSkipVerify = IsLoopbackHost(host)
	return tlsCfg, nil
}

// JMAPOAuthHTTPClient returns the plain (unauthenticated) HTTP client to use
// for a JMAP account's OAuth traffic: metadata discovery, the authorization
// code exchange and token refresh. With a custom CA certificate configured it
// trusts that CA on top of the system pool, so a self-hosted LAN server whose
// OAuth endpoints share the private CA works. Without one it returns nil and
// callers keep their default client.
func JMAPOAuthHTTPClient(cfg JMAPConfig) (*http.Client, error) {
	if strings.TrimSpace(cfg.CACertPath) == "" {
		return nil, nil
	}
	u, err := url.Parse(cfg.SessionURL)
	if err != nil {
		return nil, err
	}
	tlsCfg, err := BuildJMAPTLSConfig(u.Hostname(), cfg.CACertPath)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Timeout: 45 * time.Second,
		Transport: &http.Transport{
			Proxy:           http.ProxyFromEnvironment,
			TLSClientConfig: tlsCfg,
		},
	}, nil
}

// WithJMAPOAuthHTTPClient returns ctx carrying JMAPOAuthHTTPClient(cfg) for
// golang.org/x/oauth2 (code exchange and refresh), or ctx unchanged when the
// account has no custom CA.
func WithJMAPOAuthHTTPClient(ctx context.Context, cfg JMAPConfig) (context.Context, error) {
	hc, err := JMAPOAuthHTTPClient(cfg)
	if err != nil || hc == nil {
		return ctx, err
	}
	return context.WithValue(ctx, oauth2.HTTPClient, hc), nil
}

// NewJMAPHTTPClient constructs an *http.Client configured with JMAP auth
// (Basic or Bearer), redirect handling compatible with /.well-known/jmap,
// optional custom CA certificate trust, and loopback TLS relaxation.
func NewJMAPHTTPClient(cfg JMAPConfig, secret string) (*http.Client, error) {
	u, err := url.Parse(cfg.SessionURL)
	if err != nil {
		return nil, err
	}
	var authHeader string
	switch cfg.AuthMethod {
	case JMAPAuthBearer:
		authHeader = "Bearer " + secret
	default:
		cred := base64.StdEncoding.EncodeToString([]byte(cfg.Username + ":" + secret))
		authHeader = "Basic " + cred
	}

	tlsCfg, err := BuildJMAPTLSConfig(u.Hostname(), cfg.CACertPath)
	if err != nil {
		return nil, err
	}
	baseTransport := &http.Transport{
		Proxy:           http.ProxyFromEnvironment,
		TLSClientConfig: tlsCfg,
	}

	return &http.Client{
		Timeout: 45 * time.Second,
		Transport: &jmapAuthTransport{
			base:       baseTransport,
			authHeader: authHeader,
			requireTLS: strings.EqualFold(u.Scheme, "https"),
		},
	}, nil
}

// JMAPSessionInfo summarizes the validated JMAP session discovered during login.
type JMAPSessionInfo struct {
	Username      string
	AccountID     string
	APIURL        string
	HasSubmission bool
	IsReadOnly    bool
}

// TestJMAP fetches the JMAP session resource, validates credentials, and
// checks that the server advertises urn:ietf:params:jmap:mail with a usable
// mail account ID.
func TestJMAP(ctx context.Context, cfg JMAPConfig, email, secret string) (JMAPSessionInfo, error) {
	if err := cfg.normalize(email); err != nil {
		return JMAPSessionInfo{}, err
	}
	if secret == "" {
		if cfg.AuthMethod == JMAPAuthBearer {
			return JMAPSessionInfo{}, errors.New("API or bearer token is required")
		}
		return JMAPSessionInfo{}, errors.New("password (or app password) is required")
	}

	hc, err := NewJMAPHTTPClient(cfg, secret)
	if err != nil {
		return JMAPSessionInfo{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.SessionURL, nil)
	if err != nil {
		return JMAPSessionInfo{}, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		return JMAPSessionInfo{}, fmt.Errorf("cannot reach %s: %w", cfg.SessionURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return JMAPSessionInfo{}, fmt.Errorf("JMAP authentication failed (HTTP %d) — check username and password/token", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		detail := strings.TrimSpace(string(body))
		if detail != "" {
			return JMAPSessionInfo{}, fmt.Errorf("JMAP session request failed (HTTP %d): %s", resp.StatusCode, detail)
		}
		return JMAPSessionInfo{}, fmt.Errorf("JMAP session request failed (HTTP %d)", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return JMAPSessionInfo{}, fmt.Errorf("read JMAP session: %w", err)
	}
	var session gojmap.Session
	if err := json.Unmarshal(data, &session); err != nil {
		return JMAPSessionInfo{}, fmt.Errorf("invalid JMAP session JSON from %s: %w", cfg.SessionURL, err)
	}
	if session.APIURL == "" {
		return JMAPSessionInfo{}, fmt.Errorf("JMAP session from %s is missing apiUrl", cfg.SessionURL)
	}
	if _, ok := session.RawCapabilities[jmapmail.URI]; !ok {
		return JMAPSessionInfo{}, fmt.Errorf("JMAP server does not advertise %s capability", jmapmail.URI)
	}

	accountID := cfg.AccountID
	if accountID == "" {
		accountID = string(session.PrimaryAccounts[jmapmail.URI])
	}
	if accountID == "" {
		// Fall back to the first account advertising urn:ietf:params:jmap:mail.
		for id, acct := range session.Accounts {
			if _, ok := acct.RawCapabilities[jmapmail.URI]; ok {
				accountID = string(id)
				break
			}
		}
	}
	if accountID == "" {
		return JMAPSessionInfo{}, errors.New("JMAP session contains no mail-capable account")
	}
	if _, ok := session.Accounts[gojmap.ID(accountID)]; len(session.Accounts) > 0 && !ok {
		return JMAPSessionInfo{}, fmt.Errorf("JMAP account %q not found in session", accountID)
	}

	_, hasSub := session.RawCapabilities[emailsubmission.URI]
	isReadOnly := false
	if acct, ok := session.Accounts[gojmap.ID(accountID)]; ok {
		isReadOnly = acct.IsReadOnly
		if hasSub && len(acct.RawCapabilities) > 0 {
			_, hasSub = acct.RawCapabilities[emailsubmission.URI]
		}
	}
	return JMAPSessionInfo{
		Username:      session.Username,
		AccountID:     accountID,
		APIURL:        session.APIURL,
		HasSubmission: hasSub,
		IsReadOnly:    isReadOnly,
	}, nil
}

// AddJMAP validates the JMAP connection and session, then stores the account:
// non-secret config in Account.config and the password/token in the keyring.
// Re-adding the same email updates config + secret and re-activates the account.
func AddJMAP(ctx context.Context, db *ent.Client, cfg JMAPConfig, email, secret string) (Result, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" || !strings.Contains(email, "@") {
		return Result{}, errors.New("a valid email address is required")
	}
	if err := cfg.normalize(email); err != nil {
		return Result{}, err
	}

	testCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	info, err := TestJMAP(testCtx, cfg, email, secret)
	if err != nil {
		return Result{}, err
	}
	if cfg.AccountID == "" {
		cfg.AccountID = info.AccountID
	}
	cfg.ReadOnly = info.IsReadOnly
	cfg.NoSubmission = !info.HasSubmission

	acct, err := db.Account.Query().
		Where(entaccount.EmailEQ(email), entaccount.TypeEQ(entaccount.TypeJmap)).
		Only(ctx)
	created := false
	switch {
	case ent.IsNotFound(err):
		acct, err = db.Account.Create().
			SetType(entaccount.TypeJmap).
			SetEmail(email).
			SetConfig(cfg.toMap()).
			Save(ctx)
		if err != nil {
			return Result{}, err
		}
		created = true
	case err != nil:
		return Result{}, err
	default:
		if _, err := db.Account.UpdateOne(acct).
			SetConfig(mergeJMAPConfig(acct.Config, &cfg)).
			SetStatus(entaccount.StatusActive).
			SetNeedsReauth(false).
			SetAuthError("").
			SetLastError("").
			Save(ctx); err != nil {
			return Result{}, err
		}
	}

	if err := keyring.Set(acct.ID.String(), keyring.KeyJMAPSecret, secret); err != nil {
		return Result{}, err
	}
	return Result{AccountID: acct.ID.String(), Email: email, Created: created}, nil
}

// FinishJMAPOAuth validates the OAuth access token against the JMAP session
// endpoint, upserts the JMAP account with OAuth endpoint metadata, and
// persists the OAuth client credentials and refreshable token in the keyring.
func FinishJMAPOAuth(ctx context.Context, db *ent.Client, cfg JMAPConfig, email string, creds oauth.ClientCreds, tok *oauth2.Token) (Result, error) {
	if tok == nil || strings.TrimSpace(tok.AccessToken) == "" {
		return Result{}, errors.New("OAuth token is missing access token")
	}
	cfg.AuthMethod = JMAPAuthOAuth
	if err := cfg.normalize(email); err != nil {
		return Result{}, err
	}
	if cfg.OAuthAuthURL == "" || cfg.OAuthTokenURL == "" {
		return Result{}, errors.New("JMAP OAuth authorization and token URLs are required")
	}

	// Validate the access token against the JMAP session endpoint using Bearer auth.
	probeCfg := cfg
	probeCfg.AuthMethod = JMAPAuthBearer
	testCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	info, err := TestJMAP(testCtx, probeCfg, email, tok.AccessToken)
	if err != nil {
		return Result{}, err
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" && strings.Contains(info.Username, "@") {
		email = strings.ToLower(strings.TrimSpace(info.Username))
	}
	if email == "" || !strings.Contains(email, "@") {
		return Result{}, errors.New("a valid email address is required (server session username is not an email)")
	}
	if cfg.AccountID == "" {
		cfg.AccountID = info.AccountID
	}
	cfg.ReadOnly = info.IsReadOnly
	cfg.NoSubmission = !info.HasSubmission

	acct, err := db.Account.Query().
		Where(entaccount.EmailEQ(email), entaccount.TypeEQ(entaccount.TypeJmap)).
		Only(ctx)
	created := false
	switch {
	case ent.IsNotFound(err):
		acct, err = db.Account.Create().
			SetType(entaccount.TypeJmap).
			SetEmail(email).
			SetConfig(cfg.toMap()).
			Save(ctx)
		if err != nil {
			return Result{}, err
		}
		created = true
	case err != nil:
		return Result{}, err
	default:
		if _, err := db.Account.UpdateOne(acct).
			SetConfig(mergeJMAPConfig(acct.Config, &cfg)).
			SetStatus(entaccount.StatusActive).
			SetNeedsReauth(false).
			SetAuthError("").
			SetLastError("").
			Save(ctx); err != nil {
			return Result{}, err
		}
	}

	if err := oauth.SaveClientCreds(acct.ID.String(), creds); err != nil {
		return Result{}, err
	}
	if err := oauth.SaveToken(acct.ID.String(), tok); err != nil {
		return Result{}, err
	}
	return Result{AccountID: acct.ID.String(), Email: email, Created: created}, nil
}

// UpdateJMAPCredentials validates a new password or bearer token against an
// existing JMAP account's server and updates the keyring and account state
// in place (clearing needsReauth/authError) without requiring re-adding.
func UpdateJMAPCredentials(ctx context.Context, db *ent.Client, accountID uuid.UUID, secret, username, authMethod string) (Result, error) {
	acct, err := db.Account.Get(ctx, accountID)
	if err != nil {
		return Result{}, err
	}
	if acct.Type != entaccount.TypeJmap {
		return Result{}, fmt.Errorf("account %s is not a JMAP account", acct.Email)
	}
	cfg, err := JMAPConfigFromMap(acct.Config, acct.Email)
	if err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(authMethod) != "" {
		cfg.AuthMethod = strings.ToLower(strings.TrimSpace(authMethod))
	} else if cfg.AuthMethod == JMAPAuthOAuth {
		// Switching an OAuth account via manual secret entry implies bearer token.
		cfg.AuthMethod = JMAPAuthBearer
	}
	if strings.TrimSpace(username) != "" {
		cfg.Username = strings.TrimSpace(username)
	}
	if err := cfg.normalize(acct.Email); err != nil {
		return Result{}, err
	}

	testCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	info, err := TestJMAP(testCtx, cfg, acct.Email, secret)
	if err != nil {
		return Result{}, err
	}
	if cfg.AccountID == "" {
		cfg.AccountID = info.AccountID
	}
	cfg.ReadOnly = info.IsReadOnly
	cfg.NoSubmission = !info.HasSubmission

	if _, err := db.Account.UpdateOne(acct).
		SetConfig(mergeJMAPConfig(acct.Config, &cfg)).
		SetStatus(entaccount.StatusActive).
		SetNeedsReauth(false).
		SetAuthError("").
		SetLastError("").
		Save(ctx); err != nil {
		return Result{}, err
	}
	if err := keyring.Set(acct.ID.String(), keyring.KeyJMAPSecret, secret); err != nil {
		return Result{}, err
	}
	return Result{AccountID: acct.ID.String(), Email: acct.Email, Created: false}, nil
}

// JMAPConfigPatch updates non-secret JMAP account settings (custom CA cert,
// mailbox role overrides, push transport, initial sync limit, webmail URL)
// in place. Nil pointer fields keep their existing value.
type JMAPConfigPatch struct {
	WebmailURL          *string
	CACertPath          *string
	PushTransport       *string
	InitialMailboxLimit *int
	RoleOverrides       *JMAPRoleOverrides
}

// UpdateJMAPConfig patches an existing JMAP account's non-secret config in place,
// validating any custom CA certificate file and normalized settings before saving.
func UpdateJMAPConfig(ctx context.Context, db *ent.Client, accountID uuid.UUID, patch JMAPConfigPatch) (JMAPConfig, error) {
	acct, err := db.Account.Get(ctx, accountID)
	if err != nil {
		return JMAPConfig{}, err
	}
	if acct.Type != entaccount.TypeJmap {
		return JMAPConfig{}, fmt.Errorf("account %s is not a JMAP account", acct.Email)
	}
	cfg, err := JMAPConfigFromMap(acct.Config, acct.Email)
	if err != nil {
		return JMAPConfig{}, err
	}
	if patch.WebmailURL != nil {
		cfg.WebmailURL = *patch.WebmailURL
	}
	if patch.CACertPath != nil {
		cfg.CACertPath = *patch.CACertPath
	}
	if patch.PushTransport != nil {
		cfg.PushTransport = *patch.PushTransport
	}
	if patch.InitialMailboxLimit != nil {
		cfg.InitialMailboxLimit = *patch.InitialMailboxLimit
	}
	if patch.RoleOverrides != nil {
		cfg.RoleOverrides = *patch.RoleOverrides
	}
	if err := cfg.normalize(acct.Email); err != nil {
		return JMAPConfig{}, err
	}
	if cfg.CACertPath != "" {
		u, err := url.Parse(cfg.SessionURL)
		if err != nil {
			return JMAPConfig{}, err
		}
		if _, err := BuildJMAPTLSConfig(u.Hostname(), cfg.CACertPath); err != nil {
			return JMAPConfig{}, err
		}
	}
	// Preserve any extra keys (such as monitored "labels") already in Account.Config.
	if _, err := db.Account.UpdateOne(acct).SetConfig(mergeJMAPConfig(acct.Config, &cfg)).Save(ctx); err != nil {
		return JMAPConfig{}, err
	}
	return cfg, nil
}
