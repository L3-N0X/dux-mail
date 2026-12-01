package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/oauth2"

	"github.com/arqueon/dux-mail/core/config"
	"github.com/arqueon/dux-mail/core/ent"
	entaccount "github.com/arqueon/dux-mail/core/ent/account"
	"github.com/arqueon/dux-mail/core/internal/gmailmcp"
	"github.com/arqueon/dux-mail/core/internal/keyring"
	"github.com/arqueon/dux-mail/core/internal/oauth"
	"github.com/arqueon/dux-mail/core/internal/paths"
	"github.com/arqueon/dux-mail/core/repo"
)

func mcpAuthCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Manage AI-agent OAuth credentials for official Google Workspace MCP (gmailmcp.googleapis.com)",
	}

	cmd.AddCommand(&cobra.Command{
		Use:   "guide",
		Short: "Print Google Cloud Console steps to configure the second AI-agent OAuth client",
		Args:  cobra.NoArgs,
		Run: func(_ *cobra.Command, _ []string) {
			fmt.Print(mcpAuthGuideText())
		},
	})

	setupCmd := &cobra.Command{
		Use:   "setup",
		Short: "Store the reusable AI-agent Google OAuth desktop client (kept separate from the desktop REST client)",
		Args:  cobra.NoArgs,
		RunE:  runMCPAuthSetup,
	}
	setupCmd.Flags().String("client-json", "", "path to the agent OAuth client_secret_*.json downloaded from Google Console")
	setupCmd.Flags().Bool("stdin-json", false, "read client JSON from standard input")
	setupCmd.Flags().String("client-id", "", "AI-agent OAuth desktop client ID")
	setupCmd.Flags().String("client-secret", "", "AI-agent OAuth desktop client secret")

	loginCmd := &cobra.Command{
		Use:   "login",
		Short: "Authorize a Gmail account for official Google Workspace MCP via OAuth PKCE",
		Args:  cobra.NoArgs,
		RunE:  runMCPAuthLogin,
	}
	loginCmd.Flags().String("client-json", "", "optional path to the AI-agent client_secret_*.json (uses saved default when omitted)")
	loginCmd.Flags().String("scopes", "full", "MCP scope profile: full|draft|readonly")
	loginCmd.Flags().String("endpoint", "auto", "preferred endpoint for this account: auto|v1|v1self")
	loginCmd.Flags().Bool("no-browser", false, "print the OAuth consent URL instead of launching xdg-open (for SSH/headless hosts)")

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show AI-agent OAuth client and per-account gmailmcp authorization status",
		Args:  cobra.NoArgs,
		RunE:  runMCPAuthStatus,
	}

	testCmd := &cobra.Command{
		Use:   "test [email-or-uuid]",
		Short: "Verify live connectivity, tools/list, and list_labels against gmailmcp.googleapis.com",
		Args:  cobra.MaximumNArgs(1),
		RunE:  runMCPAuthTest,
	}
	testCmd.Flags().String("endpoint", "", "override endpoint to test (v1 or v1self)")

	logoutCmd := &cobra.Command{
		Use:   "logout <email-or-uuid>",
		Short: "Remove AI-agent MCP credentials for one Gmail account without affecting desktop mail",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return runMCPAuthLogout(args[0])
		},
	}

	cmd.AddCommand(setupCmd, loginCmd, statusCmd, testCmd, logoutCmd)
	return cmd
}

func mcpAuthGuideText() string {
	return `Google Workspace Official MCP Setup (gmailmcp.googleapis.com)
================================================================

Per Google's Workspace AI Tools Addendum (effective February 1, 2027), AI agents
must access Gmail through Google's official MCP server (gmailmcp.googleapis.com)
with a dedicated OAuth client marked for an AI-powered agent. Your Dux Mail
desktop client keeps using its own human desktop OAuth client (including
opening attachments directly with xdg-open).

Do you need one or both Google OAuth clients?
- Desktop mail + dmail mcp  -> Configure BOTH clients (2 separate Desktop apps):
    Client 1 (human mail):   regular Desktop app ("Use this client for an
                             AI-powered agent" UNCHECKED) via the UI wizard or
                             ` + "`dmail account setup google`" + `
    Client 2 (AI-agent MCP): Desktop app with "Use this client for an AI-powered
                             agent" CHECKED via ` + "`dmail mcp auth setup`" + `
- Desktop mail only         -> Client 1 only (see docs/gmail-setup.md)
- Headless dmail mcp only   -> Client 2 only (--no-daemon; steps below)

Both clients can share one Google Cloud project or live in separate projects.
Keep Cloud Billing disabled to stay on Google's free Standard Tier (up to 5,000
MCP requests/day per project and product starting April 1, 2027).

1. Enable Google Cloud APIs in your project:
   - Gmail API (gmail.googleapis.com)
     https://console.cloud.google.com/apis/library/gmail.googleapis.com
   - Gmail MCP Service (gmailmcp.googleapis.com)
     https://console.cloud.google.com/apis/library/gmailmcp.googleapis.com

2. Set Consent Screen to External & In Production (avoids 7-day token expiry):
   - Branding (https://console.cloud.google.com/auth/branding): fill app name,
     support email, homepage URL, privacy policy URL, and authorized domain.
     Leave App logo empty so Google verification is not required.
   - Audience (https://console.cloud.google.com/auth/audience): set External
     and click "Publish app" -> confirm (do NOT submit for verification). Note:
     Google keeps "Publish app" disabled until those Branding URLs are saved.

3. Configure Data Access scopes (https://console.cloud.google.com/auth/scopes):
   - openid
   - https://www.googleapis.com/auth/userinfo.email
   - https://www.googleapis.com/auth/gmail.modify
   - https://www.googleapis.com/auth/gmail.labels
   - https://www.googleapis.com/auth/gmail.send   (optional if only using draft/v1self)

4. Create the SECOND Desktop OAuth client for AI agents:
   - Open Google Auth Platform -> Clients:
     https://console.cloud.google.com/auth/clients
   - Create client -> Application type: Desktop app (e.g. "Dux Mail Agent MCP")
   - Check the option: "Use this client for an AI-powered agent"
   - Download the client_secret_*.json file. (Do NOT reuse Client 1's ID.)

5. Save Client 2 (the AI-agent client) in Dux Mail:
   dmail mcp auth setup --client-json ~/Downloads/agent_client_secret.json

6. Authorize each Gmail account for AI-agent MCP access:
   dmail mcp auth login
   (On headless hosts / SSH such as sinope, pass --no-browser.)

7. Verify live connectivity:
   dmail mcp auth status
   dmail mcp auth test

8. Headless / Hermes configuration (/mcp/v1self without interactive prompts):
   dmail mcp --mode draft --gmail-endpoint v1self --no-daemon
`
}

func maskClientID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if len(id) <= 12 {
		return "***"
	}
	return id[:6] + "..." + id[len(id)-8:]
}

func runMCPAuthSetup(c *cobra.Command, _ []string) error {
	jsonPath, _ := c.Flags().GetString("client-json")
	stdinJSON, _ := c.Flags().GetBool("stdin-json")
	clientID, _ := c.Flags().GetString("client-id")
	clientSecret, _ := c.Flags().GetString("client-secret")

	creds, err := parseClientInputs(jsonPath, stdinJSON, clientID, clientSecret)
	if err != nil {
		return err
	}
	if err := oauth.CheckSeparateAgentClient(creds); err != nil {
		return err
	}
	if err := oauth.SaveDefaultClientCreds("google-agent", creds); err != nil {
		return err
	}
	fmt.Printf("Google AI-agent OAuth client saved (%s).\n", maskClientID(creds.ClientID))
	return nil
}

func parseClientInputs(jsonPath string, stdinJSON bool, clientID, clientSecret string) (oauth.ClientCreds, error) {
	switch {
	case stdinJSON:
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			return oauth.ClientCreds{}, err
		}
		return oauth.ParseClientJSON(raw)
	case jsonPath != "":
		raw, err := readUserFile(jsonPath)
		if err != nil {
			return oauth.ClientCreds{}, err
		}
		return oauth.ParseClientJSON(raw)
	case strings.TrimSpace(clientID) != "" && strings.TrimSpace(clientSecret) != "":
		return oauth.ClientCreds{
			ClientID:     strings.TrimSpace(clientID),
			ClientSecret: strings.TrimSpace(clientSecret),
		}, nil
	default:
		return oauth.ClientCreds{}, fmt.Errorf("pass --client-json <file>, --stdin-json, or --client-id + --client-secret")
	}
}

func runMCPAuthLogin(c *cobra.Command, _ []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	jsonPath, _ := c.Flags().GetString("client-json")
	scopeProfile, _ := c.Flags().GetString("scopes")
	endpointPref, _ := c.Flags().GetString("endpoint")
	noBrowser, _ := c.Flags().GetBool("no-browser")

	scopes, err := oauth.GmailMCPScopesForProfile(scopeProfile)
	if err != nil {
		return err
	}
	epPref := strings.TrimSpace(endpointPref)
	if epPref == "auto" {
		epPref = ""
	}
	if epPref != "" {
		if _, err := gmailmcp.ResolveEndpoint(epPref); err != nil {
			return err
		}
	}

	var explicit oauth.ClientCreds
	if jsonPath != "" {
		raw, rerr := readUserFile(jsonPath)
		if rerr != nil {
			return rerr
		}
		explicit, err = oauth.ParseClientJSON(raw)
		if err != nil {
			return err
		}
	}

	creds, err := oauth.ResolveGoogleAgentClient(explicit, cfg.GoogleAgentClientID, cfg.GoogleAgentClientSecret)
	if err != nil {
		return err
	}
	if err := oauth.CheckSeparateAgentClient(creds); err != nil {
		return err
	}
	if explicit.ClientID != "" && explicit.ClientSecret != "" {
		_ = oauth.SaveDefaultClientCreds("google-agent", creds)
	}

	ctx := context.Background()
	broker := oauth.NewAgentBroker(creds.ClientID, creds.ClientSecret, cfg.OAuthBindAddr, scopes)
	var tok *oauth2.Token
	if noBrowser {
		tok, err = broker.AuthorizeNoBrowser(ctx, func(authURL string) {
			fmt.Fprintf(os.Stderr, "Open this URL in your browser to authorize the AI-agent client:\n\n  %s\n\nWaiting for loopback callback...\n", authURL)
		})
	} else {
		fmt.Fprintln(os.Stderr, "Opening the browser to authorize Google Workspace MCP...")
		tok, err = broker.Authorize(ctx)
	}
	if err != nil {
		return err
	}

	// Resolve account email via Google OIDC userinfo (no Gmail REST API calls).
	hc := (&oauth2.Config{ClientID: creds.ClientID, ClientSecret: creds.ClientSecret}).Client(ctx, tok)
	email, displayName, err := oauth.FetchOIDCUserInfo(ctx, hc)
	if err != nil {
		return err
	}

	accountID := lookupExistingLocalGmailID(cfg, email)
	if accountID == "" {
		if existing, ok, _ := oauth.FindAgentAccountByEmail(email); ok && existing.AccountID != "" {
			accountID = existing.AccountID
		} else {
			accountID = uuid.NewString()
		}
	}

	if err := oauth.SaveAgentAccount(oauth.AgentAccount{
		AccountID:   accountID,
		Email:       email,
		DisplayName: displayName,
		Endpoint:    epPref,
		Scopes:      scopes,
		Token:       tok,
		Client:      &creds,
		UpdatedAt:   time.Now().UTC(),
	}); err != nil {
		return err
	}

	fmt.Printf("Authorized AI-agent Gmail MCP account %s (%s).\n", email, accountID)
	return nil
}

// lookupExistingLocalGmailID reads an existing local DB best-effort without creating one.
func lookupExistingLocalGmailID(cfg *config.Config, email string) string {
	dbPath := cfg.DatabasePath
	if dbPath == "" {
		dbPath = paths.DatabasePath()
	}
	if _, err := os.Stat(dbPath); err != nil {
		return ""
	}
	ctx := context.Background()
	db, err := repo.OpenFile(ctx, dbPath)
	if err != nil {
		return ""
	}
	defer db.Close()
	acct, err := db.Account.Query().
		Where(entaccount.EmailEQ(email), entaccount.TypeEQ(entaccount.TypeGmail)).
		Only(ctx)
	if err != nil {
		return ""
	}
	return acct.ID.String()
}

type mcpAuthStatusReport struct {
	AgentClientConfigured bool                  `json:"agentClientConfigured"`
	AgentClientIDMasked   string                `json:"agentClientIdMasked,omitempty"`
	TokensPath            string                `json:"tokensPath"`
	Accounts              []mcpAuthStatusEntry  `json:"accounts"`
}

type mcpAuthStatusEntry struct {
	AccountID string   `json:"accountId"`
	Email     string   `json:"email"`
	Status    string   `json:"status"`
	Ready     bool     `json:"ready"`
	Endpoint  string   `json:"endpoint,omitempty"`
	Scopes    []string `json:"scopes,omitempty"`
	Message   string   `json:"message,omitempty"`
}

func collectMCPAuthStatus(cfg *config.Config) (mcpAuthStatusReport, error) {
	return collectMCPAuthStatusWithDB(context.Background(), cfg, nil)
}

func collectMCPAuthStatusWithDB(ctx context.Context, cfg *config.Config, existingDB *ent.Client) (mcpAuthStatusReport, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	creds, err := oauth.ResolveGoogleAgentClient(oauth.ClientCreds{}, cfg.GoogleAgentClientID, cfg.GoogleAgentClientSecret)
	clientReady := err == nil && creds.ClientID != "" && creds.ClientSecret != ""

	gw := gmailmcp.NewGateway(gmailmcp.Options{
		EnvClientID:     cfg.GoogleAgentClientID,
		EnvClientSecret: cfg.GoogleAgentClientSecret,
		OAuthBindAddr:   cfg.OAuthBindAddr,
	})

	agentAccts, _ := oauth.ListAgentAccounts()
	seen := map[string]bool{}
	entries := make([]mcpAuthStatusEntry, 0, len(agentAccts))

	for _, a := range agentAccts {
		st := gw.AccountStatus(a.AccountID, a.Email)
		ep := a.Endpoint
		if ep == "" {
			ep = "auto"
		}
		entries = append(entries, mcpAuthStatusEntry{
			AccountID: a.AccountID,
			Email:     a.Email,
			Status:    st.Status,
			Ready:     st.Ready,
			Endpoint:  ep,
			Scopes:    a.Scopes,
			Message:   st.Message,
		})
		seen[strings.ToLower(a.Email)] = true
	}

	// Include local DB Gmail accounts not yet migrated to agent MCP.
	var dbAccts []*ent.Account
	if existingDB != nil {
		dbAccts, _ = existingDB.Account.Query().Where(entaccount.TypeEQ(entaccount.TypeGmail)).All(ctx)
	} else {
		dbPath := cfg.DatabasePath
		if dbPath == "" {
			dbPath = paths.DatabasePath()
		}
		if _, statErr := os.Stat(dbPath); statErr == nil {
			if db, derr := repo.OpenFile(ctx, dbPath); derr == nil {
				dbAccts, _ = db.Account.Query().Where(entaccount.TypeEQ(entaccount.TypeGmail)).All(ctx)
				_ = db.Close()
			}
		}
	}
	for _, a := range dbAccts {
		em := strings.ToLower(strings.TrimSpace(a.Email))
		if seen[em] {
			continue
		}
		seen[em] = true
		st := gw.AccountStatus(a.ID.String(), em)
		entries = append(entries, mcpAuthStatusEntry{
			AccountID: a.ID.String(),
			Email:     em,
			Status:    st.Status,
			Ready:     st.Ready,
			Endpoint:  "auto",
			Message:   st.Message,
		})
	}

	return mcpAuthStatusReport{
		AgentClientConfigured: clientReady,
		AgentClientIDMasked:   maskClientID(creds.ClientID),
		TokensPath:            oauth.AgentTokensPath(),
		Accounts:              entries,
	}, nil
}

func runMCPAuthStatus(_ *cobra.Command, _ []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	rep, err := collectMCPAuthStatus(cfg)
	if err != nil {
		return err
	}
	if flagJSON {
		raw, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println(string(raw))
		return nil
	}

	if rep.AgentClientConfigured {
		fmt.Printf("Agent OAuth client : configured (%s)\n", rep.AgentClientIDMasked)
	} else {
		fmt.Println("Agent OAuth client : missing (run 'dmail mcp auth guide' and 'dmail mcp auth setup --client-json <file>')")
	}
	fmt.Printf("Agent token index  : %s\n", rep.TokensPath)
	if len(rep.Accounts) == 0 {
		fmt.Println("Gmail MCP accounts : none configured yet (run 'dmail mcp auth login')")
		return nil
	}
	fmt.Println("Gmail MCP accounts :")
	for _, a := range rep.Accounts {
		note := ""
		if a.Message != "" {
			note = " — " + a.Message
		}
		fmt.Printf("  %-32s %-20s endpoint=%-6s id=%s%s\n", a.Email, a.Status, a.Endpoint, a.AccountID, note)
	}
	return nil
}

type mcpAuthTestResult struct {
	AccountID string `json:"accountId"`
	Email     string `json:"email"`
	Endpoint  string `json:"endpoint"`
	Tools     int    `json:"tools"`
	Labels    int    `json:"labels"`
	LatencyMs int64  `json:"latencyMs"`
	Latency   string `json:"latency,omitempty"`
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
}

func testMCPConnectivity(ctx context.Context, cfg *config.Config, accountRef, epOverride string) ([]mcpAuthTestResult, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	if epOverride == "auto" {
		epOverride = ""
	}
	gw := gmailmcp.NewGateway(gmailmcp.Options{
		DefaultEndpoint: epOverride,
		EnvClientID:     cfg.GoogleAgentClientID,
		EnvClientSecret: cfg.GoogleAgentClientSecret,
		OAuthBindAddr:   cfg.OAuthBindAddr,
	})

	var targets []oauth.AgentAccount
	all, err := gw.Accounts()
	if err != nil {
		return nil, err
	}
	if ref := strings.TrimSpace(accountRef); ref != "" {
		for _, a := range all {
			if a.AccountID == ref || strings.EqualFold(a.Email, ref) {
				targets = append(targets, a)
				break
			}
		}
		if len(targets) == 0 {
			return nil, fmt.Errorf("no authorized Gmail MCP account matches %q (run 'dmail mcp auth login')", ref)
		}
	} else {
		targets = all
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no authorized Gmail MCP accounts found; configure Client 2 and authorize at least one Gmail account first")
	}

	results := make([]mcpAuthTestResult, 0, len(targets))
	for _, t := range targets {
		start := time.Now()
		cli, acct, resolvedEP, err := gw.ClientFor(ctx, t.Email, epOverride)
		if err != nil {
			results = append(results, mcpAuthTestResult{
				AccountID: t.AccountID,
				Email:     t.Email,
				Endpoint:  t.Endpoint,
				LatencyMs: time.Since(start).Milliseconds(),
				OK:        false,
				Error:     fmt.Sprintf("%s: %v", t.Email, err),
			})
			continue
		}
		tools, err := cli.ListTools(ctx)
		if err != nil {
			results = append(results, mcpAuthTestResult{
				AccountID: acct.AccountID,
				Email:     acct.Email,
				Endpoint:  gmailmcp.EndpointName(resolvedEP),
				LatencyMs: time.Since(start).Milliseconds(),
				OK:        false,
				Error:     fmt.Sprintf("%s tools/list (%s): %v", acct.Email, resolvedEP, err),
			})
			continue
		}
		labels, err := cli.ListLabels(ctx)
		if err != nil {
			results = append(results, mcpAuthTestResult{
				AccountID: acct.AccountID,
				Email:     acct.Email,
				Endpoint:  gmailmcp.EndpointName(resolvedEP),
				LatencyMs: time.Since(start).Milliseconds(),
				OK:        false,
				Error:     fmt.Sprintf("%s list_labels (%s): %v", acct.Email, resolvedEP, err),
			})
			continue
		}
		elapsed := time.Since(start)
		results = append(results, mcpAuthTestResult{
			AccountID: acct.AccountID,
			Email:     acct.Email,
			Endpoint:  gmailmcp.EndpointName(resolvedEP),
			Tools:     len(tools),
			Labels:    len(labels),
			LatencyMs: elapsed.Milliseconds(),
			Latency:   elapsed.Round(time.Millisecond).String(),
			OK:        true,
		})
	}
	return results, nil
}

func runMCPAuthTest(c *cobra.Command, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	epOverride, _ := c.Flags().GetString("endpoint")
	ref := ""
	if len(args) == 1 {
		ref = args[0]
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	results, err := testMCPConnectivity(ctx, cfg, ref, epOverride)
	if err != nil {
		return err
	}
	for _, r := range results {
		if !r.OK {
			return fmt.Errorf("%s", r.Error)
		}
		fmt.Printf("OK %-32s endpoint=%-6s tools=%d labels=%d latency=%s\n",
			r.Email, r.Endpoint, r.Tools, r.Labels, r.Latency)
	}
	return nil
}

func deleteMCPAgentCredentials(ref string) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return fmt.Errorf("account email or id is required")
	}
	id := ref
	if acct, ok, _ := oauth.FindAgentAccountByEmail(ref); ok {
		id = acct.AccountID
	}
	// Make sure human token and account DB record stay untouched.
	if err := oauth.DeleteAgentAccount(id); err != nil {
		return err
	}
	_ = keyring.Delete(id, keyring.KeyAgentOAuthToken)
	_ = keyring.Delete(id, keyring.KeyAgentOAuthClient)
	return nil
}

func runMCPAuthLogout(ref string) error {
	if err := deleteMCPAgentCredentials(ref); err != nil {
		return err
	}
	fmt.Printf("Removed AI-agent MCP credentials for %s (desktop mail account untouched).\n", strings.TrimSpace(ref))
	return nil
}

// Keep a compile-time assertion that net/http stays available if needed for future diagnostics.
var _ = (*http.Client)(nil)
