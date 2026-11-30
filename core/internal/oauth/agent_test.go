package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	zkeyring "github.com/zalando/go-keyring"
	"golang.org/x/oauth2"

	"github.com/arqueon/dux-mail/core/internal/keyring"
)

func TestGmailMCPScopesAndProfiles(t *testing.T) {
	s, err := GmailMCPScopesForProfile("")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(s, "https://www.googleapis.com/auth/gmail.send") || !slices.Contains(s, "openid") {
		t.Fatalf("unexpected default MCP scopes: %v", s)
	}
	draft, err := GmailMCPScopesForProfile("draft")
	if err != nil || slices.Contains(draft, "https://www.googleapis.com/auth/gmail.send") {
		t.Fatalf("draft profile should exclude gmail.send: %v (%v)", draft, err)
	}
	ro, err := GmailMCPScopesForProfile("readonly")
	if err != nil || !slices.Contains(ro, "https://www.googleapis.com/auth/gmail.readonly") {
		t.Fatalf("readonly profile missing gmail.readonly: %v (%v)", ro, err)
	}
	if _, err := GmailMCPScopesForProfile("bogus"); err == nil {
		t.Fatal("expected invalid profile error")
	}
}

func TestResolveGoogleAgentClientNeverFallsBackToHumanClient(t *testing.T) {
	zkeyring.MockInit()
	tmpDir := t.TempDir()
	prevClients := clientsPathHook
	clientsPathHook = func() string { return filepath.Join(tmpDir, "oauth-clients.json") }
	defer func() { clientsPathHook = prevClients }()

	prevAgentPath := agentTokensPathHook
	agentTokensPathHook = func() string { return filepath.Join(tmpDir, "mcp-agent-tokens.json") }
	defer func() { agentTokensPathHook = prevAgentPath }()

	if err := SaveDefaultClientCreds("google", ClientCreds{ClientID: "human-id", ClientSecret: "human-sec"}); err != nil {
		t.Fatal(err)
	}

	if _, err := ResolveGoogleAgentClient(ClientCreds{}, "", ""); err == nil {
		t.Fatal("ResolveGoogleAgentClient must never fall back to the human 'google' desktop client")
	}

	// Reject colliding client ID.
	if err := CheckSeparateAgentClient(ClientCreds{ClientID: "human-id", ClientSecret: "other"}); err == nil {
		t.Fatal("expected CheckSeparateAgentClient to reject matching desktop client ID")
	}

	if err := SaveDefaultClientCreds("google-agent", ClientCreds{ClientID: "agent-id", ClientSecret: "agent-sec"}); err != nil {
		t.Fatal(err)
	}
	if err := CheckSeparateAgentClient(ClientCreds{ClientID: "agent-id", ClientSecret: "agent-sec"}); err != nil {
		t.Fatalf("distinct agent client should pass check: %v", err)
	}

	got, err := ResolveGoogleAgentClient(ClientCreds{}, "", "")
	if err != nil || got.ClientID != "agent-id" || got.ClientSecret != "agent-sec" {
		t.Fatalf("ResolveGoogleAgentClient = %+v, err=%v", got, err)
	}
}

func TestSaveAndLoadAgentAccountAndTokens(t *testing.T) {
	zkeyring.MockInit()
	tmpDir := t.TempDir()
	prevAgentPath := agentTokensPathHook
	tokensPath := filepath.Join(tmpDir, "mcp-agent-tokens.json")
	agentTokensPathHook = func() string { return tokensPath }
	defer func() { agentTokensPathHook = prevAgentPath }()

	tok := &oauth2.Token{
		AccessToken:  "access-secret-xyz",
		RefreshToken: "refresh-secret-xyz",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour).UTC(),
	}
	err := SaveAgentAccount(AgentAccount{
		AccountID:   "acct-1",
		Email:       "Ruben@Example.ORG",
		DisplayName: "Ruben",
		Endpoint:    "v1",
		Scopes:      GmailMCPScopes,
		Token:       tok,
		Client:      &ClientCreds{ClientID: "agent-cid", ClientSecret: "agent-csec"},
	})
	if err != nil {
		t.Fatalf("SaveAgentAccount: %v", err)
	}

	info, err := os.Stat(tokensPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 file permissions, got %o", info.Mode().Perm())
	}

	// Because mock keyring succeeded, the JSON index on disk must NOT leak secrets.
	raw, err := os.ReadFile(tokensPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "refresh-secret-xyz") || strings.Contains(string(raw), "agent-csec") {
		t.Fatalf("secrets leaked to disk index while keyring was available: %s", string(raw))
	}

	// Simulate keyring miss -> file fallback must also load cleanly.
	loadedTok, err := LoadAgentToken("acct-1")
	if err != nil || loadedTok.RefreshToken != "refresh-secret-xyz" {
		t.Fatalf("LoadAgentToken = %+v, err=%v", loadedTok, err)
	}
	loadedCli, err := LoadAgentClientCreds("acct-1")
	if err != nil || loadedCli.ClientID != "agent-cid" {
		t.Fatalf("LoadAgentClientCreds = %+v, err=%v", loadedCli, err)
	}
	if !HasAgentToken("acct-1") {
		t.Fatal("expected HasAgentToken=true")
	}

	list, err := ListAgentAccounts()
	if err != nil || len(list) != 1 || list[0].Email != "ruben@example.org" {
		t.Fatalf("ListAgentAccounts = %+v, err=%v", list, err)
	}

	// Headless file fallback round-trip when keyring has no entry.
	_ = zkeyring.Delete("duxmail", "acct-2/"+keyring.KeyAgentOAuthToken)
	rawFallback, _ := json.Marshal(map[string]AgentAccount{
		"acct-2": {
			AccountID: "acct-2",
			Email:     "headless@example.org",
			Token: &oauth2.Token{
				AccessToken:  "headless-access",
				RefreshToken: "headless-refresh",
			},
			Client: &ClientCreds{ClientID: "h-cid", ClientSecret: "h-sec"},
		},
	})
	if err := os.WriteFile(tokensPath, rawFallback, 0o600); err != nil {
		t.Fatal(err)
	}
	fbTok, err := LoadAgentToken("acct-2")
	if err != nil || fbTok.RefreshToken != "headless-refresh" {
		t.Fatalf("fallback LoadAgentToken = %+v, err=%v", fbTok, err)
	}
	fbCli, err := LoadAgentClientCreds("acct-2")
	if err != nil || fbCli.ClientID != "h-cid" {
		t.Fatalf("fallback LoadAgentClientCreds = %+v, err=%v", fbCli, err)
	}

	if err := DeleteAgentAccount("acct-2"); err != nil {
		t.Fatal(err)
	}
	if HasAgentToken("acct-2") {
		t.Fatal("expected acct-2 token deleted")
	}
}

func TestFetchOIDCUserInfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer tok-123" {
			t.Errorf("Authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"email":"Arqueo@Example.org","name":"Ruben Garcia"}`))
	}))
	defer srv.Close()

	prevURL := oidcUserInfoURL
	oidcUserInfoURL = srv.URL
	defer func() { oidcUserInfoURL = prevURL }()

	hc := oauth2.NewClient(context.Background(), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok-123"}))
	email, name, err := FetchOIDCUserInfo(context.Background(), hc)
	if err != nil {
		t.Fatal(err)
	}
	if email != "arqueo@example.org" || name != "Ruben Garcia" {
		t.Fatalf("got email=%q name=%q", email, name)
	}
}
