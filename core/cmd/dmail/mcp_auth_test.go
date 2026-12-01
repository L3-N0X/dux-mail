package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	zkeyring "github.com/zalando/go-keyring"
	"golang.org/x/oauth2"

	"github.com/arqueon/dux-mail/core/config"
	"github.com/arqueon/dux-mail/core/internal/oauth"
	"github.com/arqueon/dux-mail/core/repo"
)

func TestMCPAuthSetupRejectsHumanDesktopCollisionAndStatusHidesSecrets(t *testing.T) {
	zkeyring.MockInit()
	tmp := t.TempDir()
	t.Setenv("DMAIL_OAUTH_CLIENTS_PATH", filepath.Join(tmp, "oauth-clients.json"))
	t.Setenv("DMAIL_MCP_TOKENS_PATH", filepath.Join(tmp, "mcp-agent-tokens.json"))
	t.Setenv("DMAIL_DB_PATH", filepath.Join(tmp, "missing.db"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))

	// Seed a human desktop Google client.
	humanJSON := filepath.Join(tmp, "human.json")
	if err := os.WriteFile(humanJSON, []byte(`{"installed":{"client_id":"human-shared-client-id","client_secret":"human-super-secret"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := oauth.SaveDefaultClientCreds("google", oauth.ClientCreds{
		ClientID:     "human-shared-client-id",
		ClientSecret: "human-super-secret",
	}); err != nil {
		t.Fatal(err)
	}

	// Setup with the same desktop client ID must be rejected.
	cmd := mcpAuthCmd()
	cmd.SetArgs([]string{"setup", "--client-json", humanJSON})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected dmail mcp auth setup to reject reusing human desktop client ID")
	}

	// Setup with a separate AI-agent client succeeds.
	agentJSON := filepath.Join(tmp, "agent.json")
	if err := os.WriteFile(agentJSON, []byte(`{"installed":{"client_id":"agent-99998888.apps.googleusercontent.com","client_secret":"agent-secret-do-not-print"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd2 := mcpAuthCmd()
	cmd2.SetArgs([]string{"setup", "--client-json", agentJSON})
	if err := cmd2.Execute(); err != nil {
		t.Fatalf("dmail mcp auth setup failed: %v", err)
	}

	// Save one agent account and verify collectMCPAuthStatus never exposes secrets.
	if err := oauth.SaveDefaultClientCreds("google-agent", oauth.ClientCreds{
		ClientID:     "agent-test-id",
		ClientSecret: "agent-test-secret",
	}); err != nil {
		t.Fatal(err)
	}

	if err := oauth.SaveAgentAccount(oauth.AgentAccount{
		AccountID: "acct-uuid-1",
		Email:     "arqueo@example.org",
		Endpoint:  "v1self",
		Scopes:    oauth.GmailMCPDraftScopes,
		Token: &oauth2.Token{
			AccessToken:  "access-secret-do-not-print",
			RefreshToken: "refresh-secret-do-not-print",
			Expiry:       time.Now().Add(time.Hour),
		},
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := collectMCPAuthStatus(cfg)
	if err != nil {
		t.Fatalf("collectMCPAuthStatus: %v", err)
	}
	if !rep.AgentClientConfigured || len(rep.Accounts) != 1 || !rep.Accounts[0].Ready || rep.Accounts[0].Endpoint != "v1self" {
		t.Fatalf("unexpected status report: %+v", rep)
	}
	raw, _ := json.Marshal(rep)
	for _, secret := range []string{"agent-secret-do-not-print", "access-secret-do-not-print", "refresh-secret-do-not-print", "human-super-secret"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("status report leaked secret %q: %s", secret, string(raw))
		}
	}

	// Logout clears agent account cleanly.
	if err := runMCPAuthLogout("arqueo@example.org"); err != nil {
		t.Fatalf("runMCPAuthLogout: %v", err)
	}
	if oauth.HasAgentToken("acct-uuid-1") {
		t.Fatal("expected agent token removed after logout")
	}
}

func TestMCPAuthGuideContainsRequiredSetupDetails(t *testing.T) {
	guide := mcpAuthGuideText()
	for _, want := range []string{
		"gmailmcp.googleapis.com",
		"Use this client for an AI-powered agent",
		"dmail mcp auth setup",
		"dmail mcp auth login",
		"--gmail-endpoint v1self --no-daemon",
		"xdg-open",
	} {
		if !strings.Contains(guide, want) {
			t.Errorf("guide missing %q", want)
		}
	}
}

func TestCollectMCPAuthStatusWithDBIncludesUnmigratedAccount(t *testing.T) {
	zkeyring.MockInit()
	tmp := t.TempDir()
	t.Setenv("DMAIL_OAUTH_CLIENTS_PATH", filepath.Join(tmp, "oauth-clients.json"))
	t.Setenv("DMAIL_MCP_TOKENS_PATH", filepath.Join(tmp, "mcp-agent-tokens.json"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	db, err := repo.OpenFile(ctx, filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	readyAcct, err := db.Account.Create().SetType("gmail").SetEmail("ready@example.org").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Account.Create().SetType("gmail").SetEmail("pending@example.org").Save(ctx); err != nil {
		t.Fatal(err)
	}

	if err := oauth.SaveDefaultClientCreds("google-agent", oauth.ClientCreds{
		ClientID:     "agent-test-id",
		ClientSecret: "agent-test-secret",
	}); err != nil {
		t.Fatal(err)
	}

	if err := oauth.SaveAgentAccount(oauth.AgentAccount{
		AccountID: readyAcct.ID.String(),
		Email:     "ready@example.org",
		Endpoint:  "v1",
		Scopes:    oauth.GmailMCPDraftScopes,
		Token: &oauth2.Token{
			AccessToken:  "secret-access-token",
			RefreshToken: "secret-refresh-token",
			Expiry:       time.Now().Add(time.Hour),
		},
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := collectMCPAuthStatusWithDB(ctx, cfg, db)
	if err != nil {
		t.Fatalf("collectMCPAuthStatusWithDB: %v", err)
	}
	if len(rep.Accounts) != 2 {
		t.Fatalf("expected 2 Gmail accounts, got %d: %+v", len(rep.Accounts), rep.Accounts)
	}
	byEmail := map[string]mcpAuthStatusEntry{}
	for _, a := range rep.Accounts {
		byEmail[a.Email] = a
	}
	if !byEmail["ready@example.org"].Ready || byEmail["pending@example.org"].Ready {
		t.Fatalf("unexpected readiness flags: %+v", byEmail)
	}
	raw, _ := json.Marshal(rep)
	for _, secret := range []string{"secret-access-token", "secret-refresh-token", "agent-test-secret"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("status leaked secret %q", secret)
		}
	}
}
