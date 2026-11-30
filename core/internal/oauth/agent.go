package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/arqueon/dux-mail/core/errdefs"
	"github.com/arqueon/dux-mail/core/internal/keyring"
	"github.com/arqueon/dux-mail/core/internal/paths"
)

// AgentAccount represents a Google account authorized specifically with the
// dedicated AI-agent OAuth client for `gmailmcp.googleapis.com`.
// On desktop sessions with Secret Service, secrets (Token, Client) live in the
// keyring and stay omitted from mcp-agent-tokens.json; in headless environments
// (e.g. Hermes over SSH) they fall back to 0600 file storage.
type AgentAccount struct {
	AccountID   string        `json:"accountId"`
	Email       string        `json:"email"`
	DisplayName string        `json:"displayName,omitempty"`
	Endpoint    string        `json:"endpoint,omitempty"` // "", "v1", "v1self"
	Scopes      []string      `json:"scopes,omitempty"`
	Token       *oauth2.Token `json:"token,omitempty"`
	Client      *ClientCreds  `json:"client,omitempty"`
	UpdatedAt   time.Time     `json:"updatedAt"`
}

var (
	agentFileMu         sync.Mutex
	agentTokensPathHook = func() string {
		if p := strings.TrimSpace(os.Getenv("DMAIL_MCP_TOKENS_PATH")); p != "" {
			return p
		}
		return paths.MCPTokensPath()
	}
	oidcUserInfoURL = "https://openidconnect.googleapis.com/v1/userinfo"
)

// AgentTokensPath returns the resolved path to mcp-agent-tokens.json.
func AgentTokensPath() string {
	return agentTokensPathHook()
}

func readAgentAccountMapLocked() (map[string]AgentAccount, error) {
	p := agentTokensPathHook()
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]AgentAccount{}, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]AgentAccount{}, nil
	}
	out := map[string]AgentAccount{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func writeAgentAccountMapLocked(all map[string]AgentAccount) error {
	p := agentTokensPathHook()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	out, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// SaveAgentAccount persists an AI-agent Gmail account record, storing OAuth
// secrets in the system keyring when available and falling back to 0600 JSON.
func SaveAgentAccount(acct AgentAccount) error {
	acct.AccountID = strings.TrimSpace(acct.AccountID)
	acct.Email = strings.ToLower(strings.TrimSpace(acct.Email))
	if acct.AccountID == "" {
		return errors.New("agent account ID is required")
	}
	if acct.Email == "" {
		return errors.New("agent account email is required")
	}
	if acct.UpdatedAt.IsZero() {
		acct.UpdatedAt = time.Now().UTC()
	}

	var tokenFallback *oauth2.Token
	if acct.Token != nil {
		rawTok, err := json.Marshal(acct.Token)
		if err != nil {
			return err
		}
		if err := keyring.Set(acct.AccountID, keyring.KeyAgentOAuthToken, string(rawTok)); err != nil {
			tokCopy := *acct.Token
			tokenFallback = &tokCopy
		}
	}

	var clientFallback *ClientCreds
	if acct.Client != nil && strings.TrimSpace(acct.Client.ClientID) != "" {
		c := ClientCreds{
			ClientID:     strings.TrimSpace(acct.Client.ClientID),
			ClientSecret: strings.TrimSpace(acct.Client.ClientSecret),
		}
		rawCli, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if err := keyring.Set(acct.AccountID, keyring.KeyAgentOAuthClient, string(rawCli)); err != nil {
			clientFallback = &c
		}
	}

	agentFileMu.Lock()
	defer agentFileMu.Unlock()

	all, err := readAgentAccountMapLocked()
	if err != nil {
		return err
	}
	// Preserve existing disk fallback secrets if this call is a metadata-only update,
	// and deduplicate older entries with the same email under a stale UUID.
	for oldID, existing := range all {
		if oldID == acct.AccountID {
			if acct.Token == nil && existing.Token != nil {
				tokenFallback = existing.Token
			}
			if acct.Client == nil && existing.Client != nil {
				clientFallback = existing.Client
			}
			continue
		}
		if strings.EqualFold(existing.Email, acct.Email) {
			delete(all, oldID)
			_ = keyring.Delete(oldID, keyring.KeyAgentOAuthToken)
			_ = keyring.Delete(oldID, keyring.KeyAgentOAuthClient)
		}
	}

	diskEntry := AgentAccount{
		AccountID:   acct.AccountID,
		Email:       acct.Email,
		DisplayName: strings.TrimSpace(acct.DisplayName),
		Endpoint:    strings.TrimSpace(acct.Endpoint),
		Scopes:      append([]string(nil), acct.Scopes...),
		Token:       tokenFallback,
		Client:      clientFallback,
		UpdatedAt:   acct.UpdatedAt,
	}
	all[acct.AccountID] = diskEntry
	return writeAgentAccountMapLocked(all)
}

// LoadAgentAccount loads an AI-agent Gmail account record by account ID.
func LoadAgentAccount(accountID string) (AgentAccount, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AgentAccount{}, errors.New("agent account ID is required")
	}
	agentFileMu.Lock()
	defer agentFileMu.Unlock()

	all, err := readAgentAccountMapLocked()
	if err != nil {
		return AgentAccount{}, err
	}
	acct, ok := all[accountID]
	if !ok {
		return AgentAccount{}, fmt.Errorf("agent account %q not found", accountID)
	}
	return acct, nil
}

// FindAgentAccountByEmail looks up an AI-agent Gmail account by email address.
func FindAgentAccountByEmail(email string) (AgentAccount, bool, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return AgentAccount{}, false, nil
	}
	agentFileMu.Lock()
	defer agentFileMu.Unlock()

	all, err := readAgentAccountMapLocked()
	if err != nil {
		return AgentAccount{}, false, err
	}
	for _, acct := range all {
		if strings.EqualFold(acct.Email, email) {
			return acct, true, nil
		}
	}
	return AgentAccount{}, false, nil
}

// ListAgentAccounts returns all stored AI-agent Gmail accounts ordered by email.
func ListAgentAccounts() ([]AgentAccount, error) {
	agentFileMu.Lock()
	defer agentFileMu.Unlock()

	all, err := readAgentAccountMapLocked()
	if err != nil {
		return nil, err
	}
	out := make([]AgentAccount, 0, len(all))
	for _, acct := range all {
		out = append(out, acct)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Email == out[j].Email {
			return out[i].AccountID < out[j].AccountID
		}
		return out[i].Email < out[j].Email
	})
	return out, nil
}

// DeleteAgentAccount removes an AI-agent Gmail account record and its keyring secrets
// without touching the human desktop account or human OAuth tokens.
func DeleteAgentAccount(accountID string) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil
	}
	krErr1 := keyring.Delete(accountID, keyring.KeyAgentOAuthToken)
	krErr2 := keyring.Delete(accountID, keyring.KeyAgentOAuthClient)

	agentFileMu.Lock()
	defer agentFileMu.Unlock()

	all, err := readAgentAccountMapLocked()
	if err != nil {
		return err
	}
	if _, ok := all[accountID]; ok {
		delete(all, accountID)
		if err := writeAgentAccountMapLocked(all); err != nil {
			return err
		}
	}
	if krErr1 != nil {
		return krErr1
	}
	return krErr2
}

// SaveAgentToken persists the refreshed AI-agent OAuth token for accountID.
func SaveAgentToken(accountID string, tok *oauth2.Token) error {
	if tok == nil {
		return errors.New("oauth agent token is nil")
	}
	raw, err := json.Marshal(tok)
	if err != nil {
		return err
	}
	keyringErr := keyring.Set(accountID, keyring.KeyAgentOAuthToken, string(raw))

	agentFileMu.Lock()
	defer agentFileMu.Unlock()

	all, err := readAgentAccountMapLocked()
	if err != nil {
		if keyringErr == nil {
			return nil
		}
		return err
	}
	entry, exists := all[accountID]
	if !exists && keyringErr == nil {
		return nil
	}
	if !exists {
		entry = AgentAccount{AccountID: accountID}
	}
	if keyringErr == nil {
		entry.Token = nil
	} else {
		tokCopy := *tok
		entry.Token = &tokCopy
	}
	entry.UpdatedAt = time.Now().UTC()
	all[accountID] = entry
	if werr := writeAgentAccountMapLocked(all); werr != nil && keyringErr != nil {
		return werr
	}
	return nil
}

// LoadAgentToken retrieves the AI-agent OAuth token from the keyring or 0600 fallback file.
func LoadAgentToken(accountID string) (*oauth2.Token, error) {
	if raw, err := keyring.Get(accountID, keyring.KeyAgentOAuthToken); err == nil && raw != "" {
		var tok oauth2.Token
		if jerr := json.Unmarshal([]byte(raw), &tok); jerr == nil && (tok.AccessToken != "" || tok.RefreshToken != "") {
			return &tok, nil
		}
	}

	agentFileMu.Lock()
	defer agentFileMu.Unlock()

	all, err := readAgentAccountMapLocked()
	if err == nil {
		if acct, ok := all[accountID]; ok && acct.Token != nil {
			tokCopy := *acct.Token
			return &tokCopy, nil
		}
	}
	return nil, errdefs.Wrap(errdefs.KindAuth, fmt.Errorf("missing AI-agent OAuth token for %s; run 'dmail mcp auth login'", accountID))
}

// SaveAgentClientCreds persists per-account AI-agent OAuth client credentials.
func SaveAgentClientCreds(accountID string, c ClientCreds) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	keyringErr := keyring.Set(accountID, keyring.KeyAgentOAuthClient, string(raw))

	agentFileMu.Lock()
	defer agentFileMu.Unlock()
	all, err := readAgentAccountMapLocked()
	if err != nil {
		return keyringErr
	}
	entry, exists := all[accountID]
	if !exists {
		if keyringErr != nil {
			return keyringErr
		}
		return nil
	}
	if keyringErr == nil {
		entry.Client = nil
	} else {
		cCopy := c
		entry.Client = &cCopy
	}
	all[accountID] = entry
	return writeAgentAccountMapLocked(all)
}

// LoadAgentClientCreds retrieves per-account AI-agent OAuth client credentials.
func LoadAgentClientCreds(accountID string) (ClientCreds, error) {
	if raw, err := keyring.Get(accountID, keyring.KeyAgentOAuthClient); err == nil && raw != "" {
		var c ClientCreds
		if jerr := json.Unmarshal([]byte(raw), &c); jerr == nil && c.ClientID != "" {
			return c, nil
		}
	}
	agentFileMu.Lock()
	defer agentFileMu.Unlock()

	all, err := readAgentAccountMapLocked()
	if err != nil {
		return ClientCreds{}, err
	}
	if acct, ok := all[accountID]; ok && acct.Client != nil && acct.Client.ClientID != "" {
		return *acct.Client, nil
	}
	return ClientCreds{}, fmt.Errorf("agent OAuth client not stored for %s", accountID)
}

// HasAgentToken reports whether an AI-agent OAuth token exists for accountID.
func HasAgentToken(accountID string) bool {
	tok, err := LoadAgentToken(accountID)
	return err == nil && tok != nil && (tok.RefreshToken != "" || tok.AccessToken != "")
}

// FetchOIDCUserInfo resolves the authorized Google email and display name via
// Google's OIDC userinfo endpoint so agent logins never call the Gmail REST API.
func FetchOIDCUserInfo(ctx context.Context, hc *http.Client) (email, displayName string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, oidcUserInfoURL, nil)
	if err != nil {
		return "", "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("oidc userinfo HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", "", fmt.Errorf("parse oidc userinfo: %w", err)
	}
	email = strings.ToLower(strings.TrimSpace(payload.Email))
	if email == "" {
		return "", "", errors.New("oidc userinfo did not return an email address (ensure 'openid' and 'userinfo.email' scopes are granted)")
	}
	return email, strings.TrimSpace(payload.Name), nil
}
