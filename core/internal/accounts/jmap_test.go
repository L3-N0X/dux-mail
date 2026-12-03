package accounts

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"github.com/arqueon/dux-mail/core/ent"
	"github.com/arqueon/dux-mail/core/internal/keyring"
	"github.com/arqueon/dux-mail/core/internal/oauth"
	zkeyring "github.com/zalando/go-keyring"
	"golang.org/x/oauth2"
)

func TestNormalizeJMAPSessionURL(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"mail.example.com", "https://mail.example.com/.well-known/jmap", false},
		{"https://mail.example.com", "https://mail.example.com/.well-known/jmap", false},
		{"https://mail.example.com/", "https://mail.example.com/.well-known/jmap", false},
		{"https://mail.example.com/.well-known/jmap", "https://mail.example.com/.well-known/jmap", false},
		{"https://api.fastmail.com/jmap/session", "https://api.fastmail.com/jmap/session", false},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080/.well-known/jmap", false},
		{"http://mail.example.com", "", true}, // plain HTTP rejected for non-loopback
		{"", "", true},
		{"ftp://mail.example.com", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeJMAPSessionURL(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeJMAPSessionURL(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeJMAPSessionURL(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeJMAPSessionURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func openTestDB(t *testing.T) *ent.Client {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared&_pragma=foreign_keys(ON)", uuid.NewString())
	sqldb, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	sqldb.SetMaxIdleConns(1)
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, sqldb)))
	if err := db.Schema.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestJMAPDiscoveryRedirectAndAddAccount(t *testing.T) {
	// Simulates Stalwart's exact discovery flow:
	// GET /.well-known/jmap -> 307 /jmap/session (with Basic auth preserved).
	var wantAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/jmap" {
			http.Redirect(w, r, "/jmap/session", http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path != "/jmap/session" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != wantAuth {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"capabilities": map[string]any{
				"urn:ietf:params:jmap:core":       map[string]any{},
				"urn:ietf:params:jmap:mail":       map[string]any{},
				"urn:ietf:params:jmap:submission": map[string]any{},
			},
			"accounts": map[string]any{
				"u123": map[string]any{
					"name":       "alice@example.com",
					"isPersonal": true,
					"accountCapabilities": map[string]any{
						"urn:ietf:params:jmap:mail": map[string]any{},
					},
				},
			},
			"primaryAccounts": map[string]string{
				"urn:ietf:params:jmap:mail": "u123",
			},
			"username":    "alice",
			"apiUrl":      "http://" + r.Host + "/jmap/",
			"downloadUrl": "http://" + r.Host + "/jmap/download/{accountId}/{blobId}/{name}?type={type}",
			"uploadUrl":   "http://" + r.Host + "/jmap/upload/{accountId}/",
			"state":       "s1",
		})
	}))
	defer srv.Close()

	// 1. Basic auth with explicit username (common on Stalwart).
	wantAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret-pass"))
	db := openTestDB(t)
	// In-memory keyring: never block on (or write to) the desktop Secret Service.
	zkeyring.MockInit()
	keyring.SetFallbackDB(db)
	t.Cleanup(func() { keyring.SetFallbackDB(nil) })

	res, err := AddJMAP(context.Background(), db, JMAPConfig{
		SessionURL: srv.URL,
		AuthMethod: JMAPAuthBasic,
		Username:   "alice",
		WebmailURL: "https://webmail.example.com",
	}, "Alice@Example.com", "secret-pass")
	if err != nil {
		t.Fatalf("AddJMAP(basic) failed: %v", err)
	}
	if !res.Created || res.Email != "alice@example.com" {
		t.Fatalf("unexpected AddJMAP result: %+v", res)
	}

	acct, err := db.Account.Get(context.Background(), uuid.MustParse(res.AccountID))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := JMAPConfigFromMap(acct.Config, acct.Email)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.SessionURL != srv.URL+"/.well-known/jmap" || decoded.AccountID != "u123" || decoded.Username != "alice" {
		t.Fatalf("unexpected stored config: %+v", decoded)
	}
	storedSecret, err := keyring.Get(res.AccountID, keyring.KeyJMAPSecret)
	if err != nil || storedSecret != "secret-pass" {
		t.Fatalf("keyring secret = %q, err=%v", storedSecret, err)
	}

	// 2. Bearer auth fails cleanly with bad token and updates cleanly with good token.
	wantAuth = "Bearer tok-42"
	if _, err := TestJMAP(context.Background(), JMAPConfig{
		SessionURL: srv.URL + "/jmap/session",
		AuthMethod: JMAPAuthBearer,
	}, "alice@example.com", "wrong-tok"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 auth error, got: %v", err)
	}

	res2, err := AddJMAP(context.Background(), db, JMAPConfig{
		SessionURL: srv.URL + "/jmap/session",
		AuthMethod: JMAPAuthBearer,
	}, "alice@example.com", "tok-42")
	if err != nil {
		t.Fatalf("AddJMAP(bearer update) failed: %v", err)
	}
	if res2.Created || res2.AccountID != res.AccountID {
		t.Fatalf("expected update of existing account, got %+v", res2)
	}

	// Monitored labels live in the same Account.Config map; re-authorising
	// below (OAuth and in-place secret update) must not drop them.
	{
		a, err := db.Account.Get(context.Background(), uuid.MustParse(res.AccountID))
		if err != nil {
			t.Fatal(err)
		}
		cfgMap := a.Config
		cfgMap["labels"] = []any{"mb-custom"}
		if _, err := db.Account.UpdateOne(a).SetConfig(cfgMap).Save(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	assertLabelsKept := func(step string) {
		t.Helper()
		a, err := db.Account.Get(context.Background(), uuid.MustParse(res.AccountID))
		if err != nil {
			t.Fatal(err)
		}
		labels, ok := a.Config["labels"].([]any)
		if !ok || len(labels) != 1 || labels[0] != "mb-custom" {
			t.Fatalf("%s dropped monitored labels: config=%v", step, a.Config)
		}
	}

	// 3. OAuth finish stores endpoints in config and token + client creds in keyring.
	wantAuth = "Bearer oauth-access-99"
	res3, err := FinishJMAPOAuth(context.Background(), db, JMAPConfig{
		SessionURL:    srv.URL + "/jmap/session",
		OAuthIssuer:   srv.URL,
		OAuthAuthURL:  srv.URL + "/authorize",
		OAuthTokenURL: srv.URL + "/token",
		OAuthScopes:   []string{"urn:ietf:params:jmap:mail", "offline_access"},
	}, "alice@example.com", oauth.ClientCreds{ClientID: "cid-1", ClientSecret: "csec-1"}, &oauth2.Token{
		AccessToken:  "oauth-access-99",
		RefreshToken: "oauth-refresh-99",
		TokenType:    "Bearer",
	})
	if err != nil {
		t.Fatalf("FinishJMAPOAuth failed: %v", err)
	}
	if res3.AccountID != res.AccountID {
		t.Fatalf("expected OAuth update of existing account, got %+v", res3)
	}
	assertLabelsKept("FinishJMAPOAuth")
	acct3, err := db.Account.Get(context.Background(), uuid.MustParse(res3.AccountID))
	if err != nil {
		t.Fatal(err)
	}
	dec3, err := JMAPConfigFromMap(acct3.Config, acct3.Email)
	if err != nil {
		t.Fatal(err)
	}
	if dec3.AuthMethod != JMAPAuthOAuth || dec3.OAuthAuthURL != srv.URL+"/authorize" || dec3.OAuthTokenURL != srv.URL+"/token" {
		t.Fatalf("unexpected OAuth JMAPConfig: %+v", dec3)
	}
	loadedTok, err := oauth.LoadToken(res3.AccountID)
	if err != nil || loadedTok.RefreshToken != "oauth-refresh-99" {
		t.Fatalf("loaded OAuth token = %+v, err=%v", loadedTok, err)
	}
	loadedCreds, err := oauth.LoadClientCreds(res3.AccountID)
	if err != nil || loadedCreds.ClientID != "cid-1" {
		t.Fatalf("loaded OAuth creds = %+v, err=%v", loadedCreds, err)
	}

	// 4. In-place credential update validates new secret, updates keyring, and clears auth_error.
	acctUUID := uuid.MustParse(res.AccountID)
	_, err = db.Account.UpdateOneID(acctUUID).
		SetStatus("auth_error").
		SetNeedsReauth(true).
		SetAuthError("expired").
		Save(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantAuth = "Bearer rotated-tok-77"
	if _, err := UpdateJMAPCredentials(context.Background(), db, acctUUID, "wrong-tok", "", JMAPAuthBearer); err == nil {
		t.Fatal("expected error for invalid rotated token")
	}
	updRes, err := UpdateJMAPCredentials(context.Background(), db, acctUUID, "rotated-tok-77", "", JMAPAuthBearer)
	if err != nil {
		t.Fatalf("UpdateJMAPCredentials failed: %v", err)
	}
	if updRes.AccountID != res.AccountID {
		t.Fatalf("unexpected UpdateJMAPCredentials result: %+v", updRes)
	}
	assertLabelsKept("UpdateJMAPCredentials")
	refreshed, err := db.Account.Get(context.Background(), acctUUID)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.Status != "active" || refreshed.NeedsReauth || refreshed.AuthError != "" {
		t.Fatalf("expected active cleared account after credential update, got status=%q needsReauth=%v authErr=%q", refreshed.Status, refreshed.NeedsReauth, refreshed.AuthError)
	}
	newSec, err := keyring.Get(res.AccountID, keyring.KeyJMAPSecret)
	if err != nil || newSec != "rotated-tok-77" {
		t.Fatalf("keyring rotated secret = %q, err=%v", newSec, err)
	}
}

func TestJMAPCustomCATLSAndConfigPatch(t *testing.T) {
	// Spin up a self-signed TLS JMAP session server and export its leaf cert as PEM.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/jmap" {
			http.Redirect(w, r, "/jmap/session", http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"capabilities": map[string]any{
				"urn:ietf:params:jmap:core": map[string]any{},
				"urn:ietf:params:jmap:mail": map[string]any{},
			},
			"accounts": map[string]any{
				"u1": map[string]any{"name": "lan@example.internal"},
			},
			"primaryAccounts": map[string]string{"urn:ietf:params:jmap:mail": "u1"},
			"username":        "lan@example.internal",
			"apiUrl":          tlsSrvURL(r) + "/jmap/",
		})
	}))
	defer tlsSrv.Close()

	caPath := filepath.Join(t.TempDir(), "lan-ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: tlsSrv.Certificate().Raw,
	})
	if err := os.WriteFile(caPath, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// BuildJMAPTLSConfig with valid PEM loads RootCAs and enforces verification (InsecureSkipVerify=false).
	tlsCfg, err := BuildJMAPTLSConfig("mail.lan.internal", caPath)
	if err != nil {
		t.Fatalf("BuildJMAPTLSConfig valid PEM: %v", err)
	}
	if tlsCfg.RootCAs == nil || tlsCfg.InsecureSkipVerify {
		t.Fatalf("expected RootCAs populated with strict verification, got rootCAs=%v insecure=%v", tlsCfg.RootCAs != nil, tlsCfg.InsecureSkipVerify)
	}

	// Invalid PEM and missing file must return clear errors.
	badPath := filepath.Join(t.TempDir(), "bad.pem")
	_ = os.WriteFile(badPath, []byte("not a cert"), 0o600)
	if _, err := BuildJMAPTLSConfig("mail.lan.internal", badPath); err == nil {
		t.Fatal("expected error for invalid PEM CA file")
	}
	if _, err := BuildJMAPTLSConfig("mail.lan.internal", filepath.Join(t.TempDir(), "missing.pem")); err == nil {
		t.Fatal("expected error for missing CA file")
	}

	// Verify TestJMAP succeeds against tlsSrv using the custom CA certificate (strict verification).
	info, err := TestJMAP(context.Background(), JMAPConfig{
		SessionURL: tlsSrv.URL,
		AuthMethod: JMAPAuthBearer,
		CACertPath: caPath,
	}, "lan@example.internal", "tok")
	if err != nil {
		t.Fatalf("TestJMAP with custom CA failed: %v", err)
	}
	if info.AccountID != "u1" {
		t.Fatalf("expected accountId u1, got %q", info.AccountID)
	}

	// OAuth traffic (discovery, code exchange, refresh) trusts the same custom CA.
	if hc, err := JMAPOAuthHTTPClient(JMAPConfig{SessionURL: tlsSrv.URL}); err != nil || hc != nil {
		t.Fatalf("JMAPOAuthHTTPClient without CA = %v, %v; want nil, nil", hc, err)
	}
	if _, err := JMAPOAuthHTTPClient(JMAPConfig{SessionURL: tlsSrv.URL, CACertPath: badPath}); err == nil {
		t.Fatal("expected JMAPOAuthHTTPClient to reject an invalid CA file")
	}
	oauthHC, err := JMAPOAuthHTTPClient(JMAPConfig{SessionURL: tlsSrv.URL, CACertPath: caPath})
	if err != nil || oauthHC == nil {
		t.Fatalf("JMAPOAuthHTTPClient with CA: %v", err)
	}
	resp, err := oauthHC.Get(tlsSrv.URL + "/jmap/session")
	if err != nil {
		t.Fatalf("OAuth HTTP client did not trust the custom CA: %v", err)
	}
	_ = resp.Body.Close()

	// Verify UpdateJMAPConfig patches roleOverrides, caCertPath, pushTransport, and preserves monitored labels.
	db := openTestDB(t)
	// In-memory keyring: never block on (or write to) the desktop Secret Service.
	zkeyring.MockInit()
	keyring.SetFallbackDB(db)
	t.Cleanup(func() { keyring.SetFallbackDB(nil) })

	added, err := AddJMAP(context.Background(), db, JMAPConfig{
		SessionURL: tlsSrv.URL,
		AuthMethod: JMAPAuthBearer,
		CACertPath: caPath,
	}, "lan@example.internal", "tok")
	if err != nil {
		t.Fatal(err)
	}
	acctID := uuid.MustParse(added.AccountID)
	acct, _ := db.Account.Get(context.Background(), acctID)
	cfgMap := acct.Config
	cfgMap["labels"] = []string{"mb-custom"}
	_, _ = db.Account.UpdateOne(acct).SetConfig(cfgMap).Save(context.Background())

	ws := "websocket"
	lim := 500
	ov := JMAPRoleOverrides{Archive: "mb-alt-arch", Trash: "mb-alt-trash"}
	updated, err := UpdateJMAPConfig(context.Background(), db, acctID, JMAPConfigPatch{
		PushTransport:       &ws,
		InitialMailboxLimit: &lim,
		RoleOverrides:       &ov,
	})
	if err != nil {
		t.Fatalf("UpdateJMAPConfig: %v", err)
	}
	if updated.PushTransport != "websocket" || updated.InitialMailboxLimit != 500 || updated.RoleOverrides.Archive != "mb-alt-arch" || updated.CACertPath != caPath {
		t.Fatalf("unexpected patched JMAPConfig: %+v", updated)
	}
	reloaded, _ := db.Account.Get(context.Background(), acctID)
	if _, hasLabels := reloaded.Config["labels"]; !hasLabels {
		t.Fatal("expected UpdateJMAPConfig to preserve monitored labels key")
	}
}

func tlsSrvURL(r *http.Request) string {
	return "https://" + r.Host
}
