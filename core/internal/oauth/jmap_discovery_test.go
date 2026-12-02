package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestDiscoverJMAPOAuthProtectedResourceAndASMetadata(t *testing.T) {
	// Separate OIDC/OAuth authorization server (e.g. Authentik / Keycloak / Stalwart IdP).
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/realms/mail/.well-known/openid-configuration":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 "http://" + r.Host + "/realms/mail",
				"authorization_endpoint": "http://" + r.Host + "/realms/mail/authorize",
				"token_endpoint":         "http://" + r.Host + "/realms/mail/token",
				"scopes_supported":       []string{"openid", "email", "offline_access"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer authSrv.Close()

	// JMAP resource server advertising RFC 9728 /.well-known/oauth-protected-resource.
	jmapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              "http://" + r.Host,
				"authorization_servers": []string{authSrv.URL + "/realms/mail"},
				"scopes_supported": []string{
					"urn:ietf:params:jmap:core",
					"urn:ietf:params:jmap:mail",
					"urn:ietf:params:jmap:submission",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer jmapSrv.Close()

	meta, err := DiscoverJMAPOAuth(context.Background(), jmapSrv.URL+"/.well-known/jmap", nil)
	if err != nil {
		t.Fatalf("DiscoverJMAPOAuth: %v", err)
	}
	if meta.AuthorizationEndpoint != authSrv.URL+"/realms/mail/authorize" {
		t.Fatalf("unexpected authorization_endpoint: %q", meta.AuthorizationEndpoint)
	}
	if meta.TokenEndpoint != authSrv.URL+"/realms/mail/token" {
		t.Fatalf("unexpected token_endpoint: %q", meta.TokenEndpoint)
	}
	scopes := DefaultJMAPScopes(meta)
	for _, want := range []string{"urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail", "urn:ietf:params:jmap:submission", "offline_access"} {
		if !slices.Contains(scopes, want) {
			t.Errorf("expected scope %q in %v", want, scopes)
		}
	}
}

func TestDiscoverJMAPOAuthDirectRFC8414Fallback(t *testing.T) {
	// Self-hosted Stalwart hosting both JMAP and OAuth AS on the same origin.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 "http://" + r.Host,
				"authorization_endpoint": "http://" + r.Host + "/auth/authorize",
				"token_endpoint":         "http://" + r.Host + "/auth/token",
				"scopes_supported":       []string{"openid", "email", "offline_access"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	meta, err := DiscoverJMAPOAuth(context.Background(), srv.URL, nil)
	if err != nil {
		t.Fatalf("DiscoverJMAPOAuth direct: %v", err)
	}
	if meta.AuthorizationEndpoint != srv.URL+"/auth/authorize" || meta.TokenEndpoint != srv.URL+"/auth/token" {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	ep := JMAPEndpoints(meta, nil)
	if ep.Endpoint.AuthURL != meta.AuthorizationEndpoint || !slices.Contains(ep.Scopes, "offline_access") {
		t.Fatalf("unexpected JMAPEndpoints: %+v", ep)
	}
}
