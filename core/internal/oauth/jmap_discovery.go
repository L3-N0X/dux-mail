package oauth

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// JMAPOAuthMetadata holds OAuth 2.0 / OIDC endpoints discovered for a JMAP
// server via RFC 9728 (/.well-known/oauth-protected-resource), RFC 8414
// (/.well-known/oauth-authorization-server), or OIDC Discovery
// (/.well-known/openid-configuration).
type JMAPOAuthMetadata struct {
	Issuer                string   `json:"issuer,omitempty"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	RegistrationEndpoint  string   `json:"registration_endpoint,omitempty"`
	ScopesSupported       []string `json:"scopes_supported,omitempty"`
	Resource              string   `json:"resource,omitempty"`
}

type protectedResourceDoc struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

func isLoopbackHost(host string) bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func validateEndpointURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid OAuth endpoint URL %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && !(scheme == "http" && isLoopbackHost(u.Hostname())) {
		return fmt.Errorf("OAuth endpoint %q must use https://", raw)
	}
	return nil
}

func fetchWellKnownJSON(ctx context.Context, hc *http.Client, targetURL string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("HTTP %d from %s", resp.StatusCode, targetURL)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return resp.StatusCode, fmt.Errorf("decode %s: %w", targetURL, err)
	}
	return resp.StatusCode, nil
}

// DiscoverJMAPOAuth discovers OAuth 2.0 / OIDC endpoints for a JMAP server
// starting from its session or base URL.
func DiscoverJMAPOAuth(ctx context.Context, rawServerURL string, hc *http.Client) (JMAPOAuthMetadata, error) {
	s := strings.TrimSpace(rawServerURL)
	if s == "" {
		return JMAPOAuthMetadata{}, errors.New("JMAP server URL is required for OAuth discovery")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return JMAPOAuthMetadata{}, fmt.Errorf("invalid JMAP server URL %q", rawServerURL)
	}
	if err := validateEndpointURL(u.String()); err != nil {
		return JMAPOAuthMetadata{}, err
	}

	if hc == nil {
		hc = &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
				TLSClientConfig: &tls.Config{
					MinVersion:         tls.VersionTLS12,
					InsecureSkipVerify: isLoopbackHost(u.Hostname()),
				},
			},
		}
	}

	origin := u.Scheme + "://" + u.Host
	var pr protectedResourceDoc
	prCandidates := []string{origin + "/.well-known/oauth-protected-resource"}
	if p := strings.TrimRight(u.Path, "/"); p != "" && p != "/.well-known/jmap" {
		prCandidates = append([]string{origin + "/.well-known/oauth-protected-resource" + p}, prCandidates...)
	}
	for _, candidate := range prCandidates {
		if _, err := fetchWellKnownJSON(ctx, hc, candidate, &pr); err == nil && (len(pr.AuthorizationServers) > 0 || pr.Resource != "") {
			break
		}
	}

	authBases := make([]string, 0, len(pr.AuthorizationServers)+1)
	for _, as := range pr.AuthorizationServers {
		as = strings.TrimRight(strings.TrimSpace(as), "/")
		if as != "" {
			authBases = append(authBases, as)
		}
	}
	if len(authBases) == 0 {
		authBases = append(authBases, origin)
	}

	var meta JMAPOAuthMetadata
	var lastErr error
	for _, base := range authBases {
		if err := validateEndpointURL(base); err != nil {
			lastErr = err
			continue
		}
		bu, err := url.Parse(base)
		if err != nil {
			lastErr = err
			continue
		}
		asOrigin := bu.Scheme + "://" + bu.Host
		asPath := strings.TrimRight(bu.Path, "/")
		candidates := []string{
			asOrigin + "/.well-known/oauth-authorization-server" + asPath,
			asOrigin + "/.well-known/openid-configuration" + asPath,
		}
		if asPath != "" {
			// RFC 8414 / OIDC issuer with path (e.g. Keycloak /realms/foo/.well-known/openid-configuration).
			candidates = append(candidates,
				base+"/.well-known/openid-configuration",
				base+"/.well-known/oauth-authorization-server",
			)
		}
		for _, cand := range candidates {
			var doc JMAPOAuthMetadata
			if _, err := fetchWellKnownJSON(ctx, hc, cand, &doc); err == nil && doc.AuthorizationEndpoint != "" && doc.TokenEndpoint != "" {
				meta = doc
				break
			} else if err != nil {
				lastErr = err
			}
		}
		if meta.AuthorizationEndpoint != "" {
			break
		}
	}

	if meta.AuthorizationEndpoint == "" || meta.TokenEndpoint == "" {
		if lastErr != nil {
			return JMAPOAuthMetadata{}, fmt.Errorf("OAuth discovery failed for %s: %w", origin, lastErr)
		}
		return JMAPOAuthMetadata{}, fmt.Errorf("no OAuth/OIDC authorization server metadata found for %s", origin)
	}
	if err := validateEndpointURL(meta.AuthorizationEndpoint); err != nil {
		return JMAPOAuthMetadata{}, err
	}
	if err := validateEndpointURL(meta.TokenEndpoint); err != nil {
		return JMAPOAuthMetadata{}, err
	}
	if pr.Resource != "" {
		meta.Resource = pr.Resource
	}
	if len(pr.ScopesSupported) > 0 {
		seen := map[string]bool{}
		merged := make([]string, 0, len(pr.ScopesSupported)+len(meta.ScopesSupported))
		for _, sc := range append(append([]string(nil), pr.ScopesSupported...), meta.ScopesSupported...) {
			if sc != "" && !seen[sc] {
				seen[sc] = true
				merged = append(merged, sc)
			}
		}
		meta.ScopesSupported = merged
	}
	return meta, nil
}

// DefaultJMAPScopes selects a minimal, refreshable scope list based on the
// server's advertised scopes_supported.
func DefaultJMAPScopes(meta JMAPOAuthMetadata) []string {
	supported := meta.ScopesSupported
	has := func(s string) bool { return slices.Contains(supported, s) }

	var scopes []string
	// JMAP-specific scopes (e.g. Stalwart / RFC 8620).
	for _, s := range []string{
		"urn:ietf:params:jmap:core",
		"urn:ietf:params:jmap:mail",
		"urn:ietf:params:jmap:submission",
	} {
		if has(s) {
			scopes = append(scopes, s)
		}
	}
	// Standard OIDC scopes when JMAP URIs are not explicitly listed.
	if len(scopes) == 0 {
		for _, s := range []string{"openid", "email"} {
			if len(supported) == 0 || has(s) {
				scopes = append(scopes, s)
			}
		}
	}
	if len(supported) == 0 || has("offline_access") {
		if !slices.Contains(scopes, "offline_access") {
			scopes = append(scopes, "offline_access")
		}
	}
	return scopes
}

// JMAPEndpoints constructs an oauth.Endpoints descriptor for a JMAP OAuth/OIDC
// authorization server.
func JMAPEndpoints(meta JMAPOAuthMetadata, scopes []string) Endpoints {
	resolved := scopes
	if len(resolved) == 0 {
		resolved = DefaultJMAPScopes(meta)
	}
	return Endpoints{
		Endpoint: oauth2.Endpoint{
			AuthURL:  meta.AuthorizationEndpoint,
			TokenURL: meta.TokenEndpoint,
		},
		Scopes: resolved,
	}
}
