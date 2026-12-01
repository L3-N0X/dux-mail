package main

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	zkeyring "github.com/zalando/go-keyring"
	"golang.org/x/oauth2"

	"github.com/arqueon/dux-mail/core/config"
	"github.com/arqueon/dux-mail/core/internal/bus"
	"github.com/arqueon/dux-mail/core/internal/ipc"
	"github.com/arqueon/dux-mail/core/internal/oauth"
	"github.com/arqueon/dux-mail/core/repo"
)

func startTestMCPDaemonIPC(t *testing.T) (*daemon, *ipc.Client, context.Context) {
	t.Helper()
	zkeyring.MockInit()
	tmp := t.TempDir()
	t.Setenv("DMAIL_OAUTH_CLIENTS_PATH", filepath.Join(tmp, "oauth-clients.json"))
	t.Setenv("DMAIL_MCP_TOKENS_PATH", filepath.Join(tmp, "mcp-agent-tokens.json"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	db, err := repo.OpenFile(ctx, filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	d := &daemon{
		cfg:   &config.Config{OAuthBindAddr: "127.0.0.1:0"},
		db:    db,
		repo:  repo.New(db),
		bus:   bus.New(),
		flows: newFlowRegistry(),
	}

	sock := filepath.Join(tmp, "dmail.sock")
	srv := ipc.NewServer(sock, d.bus)
	d.registerAccountIPC(srv)
	d.registerMCPIPC(srv)

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ctx)
	}()

	var cli *ipc.Client
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cli, err = ipc.Dial(sock)
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("ipc.Dial: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return d, cli, ctx
}

func TestMCPIPCSetupStartCancelAndLogout(t *testing.T) {
	d, cli, ctx := startTestMCPDaemonIPC(t)
	tmp := t.TempDir()

	// Seed Client 1 (human desktop mail) and an existing Gmail DB account.
	if err := oauth.SaveDefaultClientCreds("google", oauth.ClientCreds{
		ClientID:     "client1-human.apps.googleusercontent.com",
		ClientSecret: "human-secret-do-not-leak",
	}); err != nil {
		t.Fatal(err)
	}
	acct, err := d.db.Account.Create().SetType("gmail").SetEmail("user@example.org").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Reusing Client 1 must fail.
	if _, err := cli.Call("mcp.auth.setup", map[string]any{
		"clientId":     "client1-human.apps.googleusercontent.com",
		"clientSecret": "different-secret",
	}); err == nil {
		t.Fatal("expected mcp.auth.setup to reject Client 1 ID reuse")
	}

	// Setup via file:// JSON path succeeds and masks Client ID while hiding secret.
	agentJSON := filepath.Join(tmp, "agent_client_secret.json")
	if err := os.WriteFile(agentJSON, []byte(`{"installed":{"client_id":"agent-client2-123456.apps.googleusercontent.com","client_secret":"agent-super-secret-value"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rawSetup, err := cli.Call("mcp.auth.setup", map[string]any{
		"clientJsonPath": "file://" + agentJSON,
	})
	if err != nil {
		t.Fatalf("mcp.auth.setup(clientJsonPath): %v", err)
	}
	if strings.Contains(string(rawSetup), "agent-super-secret-value") {
		t.Fatalf("mcp.auth.setup leaked clientSecret: %s", string(rawSetup))
	}
	var rep mcpAuthStatusReport
	if err := json.Unmarshal(rawSetup, &rep); err != nil {
		t.Fatalf("unmarshal status report: %v", err)
	}
	if !rep.AgentClientConfigured || rep.AgentClientIDMasked == "" {
		t.Fatalf("expected AgentClientConfigured=true with masked ID, got %+v", rep)
	}

	// Setup via explicit clientId + clientSecret also succeeds.
	if _, err := cli.Call("mcp.auth.setup", map[string]any{
		"clientId":     "agent-client2-999999.apps.googleusercontent.com",
		"clientSecret": "agent-second-secret-value",
	}); err != nil {
		t.Fatalf("mcp.auth.setup(explicit): %v", err)
	}

	// Start agent consent flow and confirm authUrl + scopes, then cancel via accounts.flow.cancel.
	rawStart, err := cli.Call("mcp.auth.start", map[string]any{})
	if err != nil {
		t.Fatalf("mcp.auth.start: %v", err)
	}
	var startRes struct {
		State   string `json:"state"`
		AuthURL string `json:"authUrl"`
	}
	if err := json.Unmarshal(rawStart, &startRes); err != nil {
		t.Fatalf("unmarshal startRes: %v", err)
	}
	if startRes.State == "" {
		t.Fatal("expected non-empty state from mcp.auth.start")
	}
	u, err := url.Parse(startRes.AuthURL)
	if err != nil {
		t.Fatalf("parse authUrl %q: %v", startRes.AuthURL, err)
	}
	if u.Host != "accounts.google.com" || !strings.HasPrefix(u.Path, "/o/oauth2") {
		t.Fatalf("unexpected authUrl: %s", startRes.AuthURL)
	}
	scopeParam := u.Query().Get("scope")
	for _, want := range []string{"openid", "gmail.modify", "gmail.labels"} {
		if !strings.Contains(scopeParam, want) {
			t.Fatalf("authUrl scope %q missing %q", scopeParam, want)
		}
	}

	rawCancel, err := cli.Call("accounts.flow.cancel", map[string]any{"state": startRes.State})
	if err != nil {
		t.Fatalf("accounts.flow.cancel: %v", err)
	}
	var cancelRes struct {
		Cancelled bool `json:"cancelled"`
	}
	if err := json.Unmarshal(rawCancel, &cancelRes); err != nil || !cancelRes.Cancelled {
		t.Fatalf("expected cancelled=true, got err=%v body=%s", err, string(rawCancel))
	}

	// Seed an authorized agent account matching the desktop DB account, then logout via IPC.
	if err := oauth.SaveAgentAccount(oauth.AgentAccount{
		AccountID: acct.ID.String(),
		Email:     "user@example.org",
		Endpoint:  "v1",
		Scopes:    oauth.GmailMCPDraftScopes,
		Token: &oauth2.Token{
			AccessToken:  "agent-access-secret",
			RefreshToken: "agent-refresh-secret",
			Expiry:       time.Now().Add(time.Hour),
		},
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if !oauth.HasAgentToken(acct.ID.String()) {
		t.Fatal("expected seeded agent token to exist before logout")
	}

	rawLogout, err := cli.Call("mcp.auth.logout", map[string]any{"ref": "user@example.org"})
	if err != nil {
		t.Fatalf("mcp.auth.logout: %v", err)
	}
	if oauth.HasAgentToken(acct.ID.String()) {
		t.Fatal("expected agent token removed after mcp.auth.logout")
	}
	var afterLogout mcpAuthStatusReport
	if err := json.Unmarshal(rawLogout, &afterLogout); err != nil {
		t.Fatalf("unmarshal logout status: %v", err)
	}
	if len(afterLogout.Accounts) != 1 || afterLogout.Accounts[0].Ready {
		t.Fatalf("expected desktop Gmail account still listed as not ready after MCP logout, got %+v", afterLogout.Accounts)
	}
}
