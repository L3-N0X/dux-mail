package gmailmcp

import (
	"context"
	"fmt"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arqueon/dux-mail/core/internal/oauth"
)

// Options configures a Gateway connecting Dux Mail MCP tools to Google's
// hosted Gmail MCP endpoints across one or more authorized Gmail accounts.
type Options struct {
	DefaultEndpoint       string
	EnvClientID           string
	EnvClientSecret       string
	OAuthBindAddr         string
	AccountLister         func() ([]oauth.AgentAccount, error)
	ClientConfiguredCheck func() bool
	ClientFactory         func(ctx context.Context, acct oauth.AgentAccount, endpoint string) (*Client, error)
}

// AccountAuthStatus describes the AI-agent OAuth authorization state of a Gmail account.
type AccountAuthStatus struct {
	Ready    bool   `json:"ready"`
	Status   string `json:"status"` // "ready" | "missing_agent_token" | "missing_agent_client"
	Endpoint string `json:"endpoint,omitempty"`
	Message  string `json:"message,omitempty"`
}

// Gateway manages cached Gmail MCP clients and usage tracking across accounts.
type Gateway struct {
	opts  Options
	usage *UsageTracker

	mu      sync.Mutex
	clients map[string]*Client
}

// NewGateway creates a Gmail MCP Gateway with default OAuth keyring/file resolution.
func NewGateway(opts Options) *Gateway {
	if opts.AccountLister == nil {
		opts.AccountLister = oauth.ListAgentAccounts
	}
	if opts.OAuthBindAddr == "" {
		opts.OAuthBindAddr = "127.0.0.1:0"
	}
	return &Gateway{
		opts:    opts,
		usage:   NewUsageTracker(),
		clients: map[string]*Client{},
	}
}

// DefaultEndpoint returns the resolved default endpoint string configured on the gateway.
func (g *Gateway) DefaultEndpoint() string {
	return strings.TrimSpace(g.opts.DefaultEndpoint)
}

// Accounts lists stored AI-agent Gmail accounts.
func (g *Gateway) Accounts() ([]oauth.AgentAccount, error) {
	return g.opts.AccountLister()
}

// Invalidate drops cached HTTP/MCP clients so refreshed accounts or credentials take effect.
func (g *Gateway) Invalidate() {
	g.mu.Lock()
	g.clients = map[string]*Client{}
	g.mu.Unlock()
}

// UsageSnapshot returns daily UTC request counts and Standard Tier usage.
func (g *Gateway) UsageSnapshot() UsageSnapshot {
	return g.usage.Snapshot()
}

func (g *Gateway) hasAgentClientConfigured(accountIDs ...string) bool {
	if g.opts.ClientConfiguredCheck != nil {
		return g.opts.ClientConfiguredCheck()
	}
	_, err := oauth.ResolveGoogleAgentClient(oauth.ClientCreds{}, g.opts.EnvClientID, g.opts.EnvClientSecret, accountIDs...)
	return err == nil
}

// AccountStatus checks whether accountID/email has an AI-agent OAuth client and token.
func (g *Gateway) AccountStatus(accountID, email string) AccountAuthStatus {
	accts, _ := g.Accounts()
	var matched *oauth.AgentAccount
	for i := range accts {
		a := &accts[i]
		if (accountID != "" && a.AccountID == accountID) || (email != "" && strings.EqualFold(a.Email, email)) {
			matched = a
			break
		}
	}
	if matched != nil && g.opts.ClientFactory != nil {
		return AccountAuthStatus{Ready: true, Status: "ready", Endpoint: matched.Endpoint}
	}

	targetID := accountID
	if matched != nil {
		targetID = matched.AccountID
	}
	if targetID != "" && oauth.HasAgentToken(targetID) {
		ep := ""
		if matched != nil {
			ep = matched.Endpoint
		}
		if g.hasAgentClientConfigured(targetID) {
			return AccountAuthStatus{Ready: true, Status: "ready", Endpoint: ep}
		}
		return AccountAuthStatus{
			Status:  "missing_agent_client",
			Message: "run 'dmail mcp auth setup --client-json <file>' to configure the AI-agent OAuth client",
		}
	}

	if !g.hasAgentClientConfigured(targetID) {
		return AccountAuthStatus{
			Status:  "missing_agent_client",
			Message: "run 'dmail mcp auth guide' and 'dmail mcp auth setup --client-json <file>'",
		}
	}
	target := email
	if target == "" {
		target = accountID
	}
	return AccountAuthStatus{
		Status:  "missing_agent_token",
		Message: fmt.Sprintf("authorize %s for AI-agent MCP access with 'dmail mcp auth login'", target),
	}
}

// ClientFor resolves accountRef (email or UUID) and returns a cached *Client
// targeting the chosen endpoint (`v1`, `v1self`, or gateway default).
func (g *Gateway) ClientFor(ctx context.Context, accountRef, endpointOverride string) (*Client, oauth.AgentAccount, string, error) {
	accts, err := g.Accounts()
	if err != nil {
		return nil, oauth.AgentAccount{}, "", err
	}
	var acct *oauth.AgentAccount
	ref := strings.TrimSpace(accountRef)
	for i := range accts {
		if accts[i].AccountID == ref || strings.EqualFold(accts[i].Email, ref) {
			acct = &accts[i]
			break
		}
	}
	if acct == nil {
		return nil, oauth.AgentAccount{}, "", fmt.Errorf("Gmail account %q is not authorized for Google Workspace MCP; run 'dmail mcp auth login'", accountRef)
	}

	epSpec := strings.TrimSpace(endpointOverride)
	if epSpec == "" || strings.EqualFold(epSpec, "auto") {
		epSpec = strings.TrimSpace(acct.Endpoint)
	}
	if epSpec == "" || strings.EqualFold(epSpec, "auto") {
		epSpec = g.DefaultEndpoint()
	}
	resolvedEP, err := ResolveEndpoint(epSpec)
	if err != nil {
		return nil, oauth.AgentAccount{}, "", err
	}

	cacheKey := acct.AccountID + "\x00" + resolvedEP
	g.mu.Lock()
	if cli, ok := g.clients[cacheKey]; ok {
		g.mu.Unlock()
		return cli, *acct, resolvedEP, nil
	}
	g.mu.Unlock()

	var cli *Client
	if g.opts.ClientFactory != nil {
		cli, err = g.opts.ClientFactory(ctx, *acct, resolvedEP)
		if err != nil {
			return nil, oauth.AgentAccount{}, "", err
		}
	} else {
		creds, cerr := oauth.ResolveGoogleAgentClient(oauth.ClientCreds{}, g.opts.EnvClientID, g.opts.EnvClientSecret, acct.AccountID)
		if cerr != nil {
			return nil, oauth.AgentAccount{}, "", cerr
		}
		scopes := acct.Scopes
		if len(scopes) == 0 {
			scopes = oauth.GmailMCPScopes
		}
		broker := oauth.NewAgentBroker(creds.ClientID, creds.ClientSecret, g.opts.OAuthBindAddr, scopes)
		hc, herr := broker.AgentClient(ctx, acct.AccountID)
		if herr != nil {
			return nil, oauth.AgentAccount{}, "", fmt.Errorf("agent OAuth client for %s: %w (run 'dmail mcp auth login')", acct.Email, herr)
		}
		cli, err = NewClient(resolvedEP, hc)
		if err != nil {
			return nil, oauth.AgentAccount{}, "", err
		}
	}

	accountEmail := acct.Email
	cli.onToolCall = func(tool string) {
		g.usage.Record(accountEmail, tool)
	}

	g.mu.Lock()
	if existing, ok := g.clients[cacheKey]; ok {
		g.mu.Unlock()
		return existing, *acct, resolvedEP, nil
	}
	g.clients[cacheKey] = cli
	g.mu.Unlock()
	return cli, *acct, resolvedEP, nil
}

// --- Pure translation & identity helpers ------------------------------

// FormatScopedID constructs a self-routing ID (`gm:<email>:<providerID>`) so
// Gmail threads and drafts resolve unambiguously to their upstream account.
func FormatScopedID(email, providerID string) string {
	return "gm:" + strings.ToLower(strings.TrimSpace(email)) + ":" + strings.TrimSpace(providerID)
}

// ParseScopedID parses a `gm:<email>:<providerID>` identifier.
func ParseScopedID(raw string) (email, providerID string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "gm:") {
		return "", "", false
	}
	rest := trimmed[len("gm:"):]
	idx := strings.IndexByte(rest, ':')
	if idx <= 0 || idx >= len(rest)-1 {
		return "", "", false
	}
	email = strings.ToLower(strings.TrimSpace(rest[:idx]))
	providerID = strings.TrimSpace(rest[idx+1:])
	if email == "" || providerID == "" {
		return "", "", false
	}
	return email, providerID, true
}

var (
	reSinceDash  = regexp.MustCompile(`(?i)\b(since|after):(\d{4})-(\d{2})-(\d{2})\b`)
	reBeforeDash = regexp.MustCompile(`(?i)\bbefore:(\d{4})-(\d{2})-(\d{2})\b`)
	reHasAtt     = regexp.MustCompile(`(?i)\bhas:attachments\b`)
)

// BuildSearchQuery converts Dux Mail's local view/label/search parameters into a
// Gmail search query string for `search_threads`.
func BuildSearchQuery(view, labelName, userQuery string) string {
	var parts []string
	switch strings.ToLower(strings.TrimSpace(view)) {
	case "", "all":
	case "inbox":
		parts = append(parts, "in:inbox")
	case "unread":
		parts = append(parts, "in:inbox", "is:unread")
	case "starred":
		parts = append(parts, "is:starred")
	case "snoozed":
		parts = append(parts, "in:snoozed")
	case "archived":
		parts = append(parts, "in:archive")
	case "sent":
		parts = append(parts, "in:sent")
	case "spam":
		parts = append(parts, "in:spam")
	}

	if lbl := strings.TrimSpace(labelName); lbl != "" {
		if strings.ContainsAny(lbl, " \t\"/()") {
			parts = append(parts, `label:"`+strings.ReplaceAll(lbl, `"`, `\"`)+`"`)
		} else {
			parts = append(parts, "label:"+lbl)
		}
	}

	if q := normalizeSearchOperators(strings.TrimSpace(userQuery)); q != "" {
		parts = append(parts, q)
	}
	return strings.Join(parts, " ")
}

func normalizeSearchOperators(q string) string {
	if q == "" {
		return ""
	}
	// Preserve quoted phrases verbatim and only rewrite operators outside quotes.
	var out strings.Builder
	i := 0
	for i < len(q) {
		if q[i] == '"' {
			end := strings.IndexByte(q[i+1:], '"')
			if end < 0 {
				out.WriteString(q[i:])
				break
			}
			out.WriteString(q[i : i+end+2])
			i += end + 2
			continue
		}
		nextQuote := strings.IndexByte(q[i:], '"')
		seg := q[i:]
		if nextQuote >= 0 {
			seg = q[i : i+nextQuote]
		}
		seg = reSinceDash.ReplaceAllString(seg, "after:$2/$3/$4")
		seg = reBeforeDash.ReplaceAllString(seg, "before:$1/$2/$3")
		seg = reHasAtt.ReplaceAllString(seg, "has:attachment")
		out.WriteString(seg)
		if nextQuote < 0 {
			break
		}
		i += nextQuote
	}
	return strings.TrimSpace(out.String())
}

// ParseMessageTime parses Gmail MCP `date` / `internalDate` timestamps.
func ParseMessageTime(dateStr, internalDateStr string) time.Time {
	if s := strings.TrimSpace(internalDateStr); s != "" {
		if ms, err := strconv.ParseInt(s, 10, 64); err == nil && ms > 0 {
			return time.UnixMilli(ms).UTC()
		}
	}
	s := strings.TrimSpace(dateStr)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		time.RFC1123Z,
		time.RFC1123,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	if t, err := mail.ParseDate(s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

// FormatDisplayAddress combines an email address with its RFC 5322 display name when available.
func FormatDisplayAddress(email string, names []AddressDisplayName) string {
	email = strings.TrimSpace(email)
	if email == "" {
		return ""
	}
	for _, n := range names {
		if strings.EqualFold(strings.TrimSpace(n.EmailAddress), email) && strings.TrimSpace(n.DisplayName) != "" {
			addr := mail.Address{Name: strings.TrimSpace(n.DisplayName), Address: email}
			return addr.String()
		}
	}
	return email
}

var systemLabelIDs = map[string]bool{
	"INBOX": true, "SPAM": true, "TRASH": true, "UNREAD": true, "STARRED": true,
	"IMPORTANT": true, "SENT": true, "DRAFT": true, "CHAT": true,
	"SCHEDULED": true, "SNOOZED": true,
}

// IsSystemLabelID reports whether a Gmail label ID is a built-in system/category/star label.
func IsSystemLabelID(id string) bool {
	return systemLabelIDs[id] ||
		strings.HasPrefix(id, "CATEGORY_") ||
		strings.HasSuffix(id, "_STAR")
}
