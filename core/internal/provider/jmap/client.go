package jmap

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	gosync "sync"

	gojmap "git.sr.ht/~rockorager/go-jmap"
	jmapmail "git.sr.ht/~rockorager/go-jmap/mail"
	"git.sr.ht/~rockorager/go-jmap/mail/emailsubmission"

	"github.com/arqueon/dux-mail/core/internal/accounts"
)

const websocketCapURI gojmap.URI = "urn:ietf:params:jmap:websocket"

// WebSocketCapability represents the RFC 8887 session capability object.
type WebSocketCapability struct {
	URL          string `json:"url"`
	SupportsPush bool   `json:"supportsPush"`
}

// Client wraps go-jmap wire types with context-aware session discovery,
// RFC 7807 / RFC 8620 error decoding, and authenticated blob upload/download.
// Safe for concurrent use across the sync loop and pending-op executor.
type Client struct {
	cfg            accounts.JMAPConfig
	secret         string
	httpClient     *http.Client
	authHeaderFunc func(ctx context.Context) (string, error)

	mu        gosync.Mutex
	session   *gojmap.Session
	accountID gojmap.ID
	onSession func(sess *gojmap.Session, acctID gojmap.ID)
}

// NewClient creates a JMAP client using the given config and secret.
// An optional custom *http.Client may be passed (nil builds the default
// authenticated client via accounts.NewJMAPHTTPClient).
func NewClient(cfg accounts.JMAPConfig, secret string, hc *http.Client) (*Client, error) {
	if hc == nil {
		var err error
		hc, err = accounts.NewJMAPHTTPClient(cfg, secret)
		if err != nil {
			return nil, err
		}
	}
	return &Client{
		cfg:        cfg,
		secret:     secret,
		httpClient: hc,
	}, nil
}

// ensureSession fetches and caches the JMAP Session object (and resolves the
// primary mail accountId) if not already loaded.
func (c *Client) ensureSession(ctx context.Context) (*gojmap.Session, gojmap.ID, error) {
	c.mu.Lock()
	if c.session != nil && c.accountID != "" {
		sess, acctID := c.session, c.accountID
		c.mu.Unlock()
		return sess, acctID, nil
	}
	c.mu.Unlock()
	return c.refreshSession(ctx)
}

func (c *Client) refreshSession(ctx context.Context) (*gojmap.Session, gojmap.ID, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.SessionURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", decodeHTTPError(resp)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, "", err
	}
	sess := &gojmap.Session{}
	if err := json.Unmarshal(data, sess); err != nil {
		return nil, "", fmt.Errorf("jmap: decode session: %w", err)
	}
	if sess.APIURL == "" {
		return nil, "", errors.New("jmap: session missing apiUrl")
	}
	if _, ok := sess.RawCapabilities[jmapmail.URI]; !ok {
		return nil, "", fmt.Errorf("jmap: server lacks %s capability", jmapmail.URI)
	}

	acctID := gojmap.ID(c.cfg.AccountID)
	if acctID == "" {
		acctID = sess.PrimaryAccounts[jmapmail.URI]
	}
	if acctID == "" {
		for id, acct := range sess.Accounts {
			if _, ok := acct.RawCapabilities[jmapmail.URI]; ok {
				acctID = id
				break
			}
		}
	}
	if acctID == "" {
		return nil, "", errors.New("jmap: no mail account found in session")
	}

	c.mu.Lock()
	c.session = sess
	c.accountID = acctID
	cb := c.onSession
	c.mu.Unlock()
	if cb != nil {
		cb(sess, acctID)
	}
	return sess, acctID, nil
}

// AccountID returns the resolved JMAP accountId, fetching the session if needed.
func (c *Client) AccountID(ctx context.Context) (gojmap.ID, error) {
	_, acctID, err := c.ensureSession(ctx)
	return acctID, err
}

// ContactsAccountID returns the JMAP accountId advertising
// urn:ietf:params:jmap:contacts (RFC 9610), or "" if the server does not
// support JMAP Contacts.
func (c *Client) ContactsAccountID(ctx context.Context) (gojmap.ID, error) {
	sess, mailAcctID, err := c.ensureSession(ctx)
	if err != nil {
		return "", err
	}
	if _, ok := sess.RawCapabilities[jmapmail.ContactsURI]; !ok {
		return "", nil
	}
	if id := sess.PrimaryAccounts[jmapmail.ContactsURI]; id != "" {
		return id, nil
	}
	if acct, ok := sess.Accounts[mailAcctID]; ok {
		if _, hasCap := acct.RawCapabilities[jmapmail.ContactsURI]; hasCap {
			return mailAcctID, nil
		}
	}
	for id, acct := range sess.Accounts {
		if _, hasCap := acct.RawCapabilities[jmapmail.ContactsURI]; hasCap {
			return id, nil
		}
	}
	return mailAcctID, nil
}

// HasSubmission reports whether the JMAP server and resolved account advertise
// urn:ietf:params:jmap:submission (and the account is not read-only).
func (c *Client) HasSubmission(ctx context.Context) (bool, error) {
	sess, acctID, err := c.ensureSession(ctx)
	if err != nil {
		return false, err
	}
	return sessionHasSubmission(sess, acctID), nil
}

func sessionHasSubmission(sess *gojmap.Session, acctID gojmap.ID) bool {
	if sess == nil {
		return false
	}
	if _, ok := sess.RawCapabilities[emailsubmission.URI]; !ok {
		return false
	}
	if acct, ok := sess.Accounts[acctID]; ok {
		if acct.IsReadOnly {
			return false
		}
		if len(acct.RawCapabilities) > 0 {
			_, ok = acct.RawCapabilities[emailsubmission.URI]
			return ok
		}
	}
	return true
}

func sessionIsReadOnly(sess *gojmap.Session, acctID gojmap.ID) bool {
	if sess == nil {
		return false
	}
	if acct, ok := sess.Accounts[acctID]; ok {
		return acct.IsReadOnly
	}
	return false
}

// MailCapability returns the decoded urn:ietf:params:jmap:mail account
// capability for the resolved mail account (or nil if absent).
func (c *Client) MailCapability(ctx context.Context) (*jmapmail.Mail, error) {
	sess, acctID, err := c.ensureSession(ctx)
	if err != nil {
		return nil, err
	}
	acct, ok := sess.Accounts[acctID]
	if !ok {
		return nil, nil
	}
	if capVal, ok := acct.Capabilities[jmapmail.URI].(*jmapmail.Mail); ok {
		return capVal, nil
	}
	return nil, nil
}

// EventSourceInfo returns the session's EventSource URL template and primary
// mail accountId, refreshing the session if refresh is true or unset.
func (c *Client) EventSourceInfo(ctx context.Context, refresh bool) (string, gojmap.ID, error) {
	var (
		sess   *gojmap.Session
		acctID gojmap.ID
		err    error
	)
	if refresh {
		sess, acctID, err = c.refreshSession(ctx)
	} else {
		sess, acctID, err = c.ensureSession(ctx)
	}
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(sess.EventSourceURL), acctID, nil
}

// PushEndpoints returns both the EventSource URL template and any RFC 8887
// WebSocket push URL advertised by the session, along with the accountId.
func (c *Client) PushEndpoints(ctx context.Context, refresh bool) (eventSourceURL string, wsURL string, acctID gojmap.ID, err error) {
	var sess *gojmap.Session
	if refresh {
		sess, acctID, err = c.refreshSession(ctx)
	} else {
		sess, acctID, err = c.ensureSession(ctx)
	}
	if err != nil {
		return "", "", "", err
	}
	eventSourceURL = strings.TrimSpace(sess.EventSourceURL)
	if raw, ok := sess.RawCapabilities[websocketCapURI]; ok && len(raw) > 0 {
		var wsCap WebSocketCapability
		if json.Unmarshal(raw, &wsCap) == nil && wsCap.SupportsPush && strings.TrimSpace(wsCap.URL) != "" {
			wsURL = strings.TrimSpace(wsCap.URL)
		}
	}
	return eventSourceURL, wsURL, acctID, nil
}

// AuthHeader returns the HTTP Authorization header value for authenticating
// out-of-band transports such as JMAP over WebSocket (RFC 8887).
func (c *Client) AuthHeader(ctx context.Context) (string, error) {
	if c.authHeaderFunc != nil {
		return c.authHeaderFunc(ctx)
	}
	switch c.cfg.AuthMethod {
	case accounts.JMAPAuthBearer:
		if c.secret != "" {
			return "Bearer " + c.secret, nil
		}
	case accounts.JMAPAuthBasic, "":
		if c.secret != "" {
			cred := base64.StdEncoding.EncodeToString([]byte(c.cfg.Username + ":" + c.secret))
			return "Basic " + cred, nil
		}
	}
	return "", nil
}

// TLSConfigForHost returns a TLS config consistent with this client's HTTP
// transport, including any user-configured LAN CA certificate.
func (c *Client) TLSConfigForHost(host string) *tls.Config {
	if tlsCfg, err := accounts.BuildJMAPTLSConfig(host, c.cfg.CACertPath); err == nil {
		return tlsCfg
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: accounts.IsLoopbackHost(host),
	}
}

// StreamClient returns a shallow copy of the authenticated HTTP client with
// Timeout disabled for long-lived Server-Sent Events (EventSource) streams.
func (c *Client) StreamClient() *http.Client {
	cp := *c.httpClient
	cp.Timeout = 0
	return &cp
}

// Do executes a JMAP method-call batch against the session's apiUrl.
func (c *Client) Do(ctx context.Context, req *gojmap.Request) (*gojmap.Response, error) {
	sess, _, err := c.ensureSession(ctx)
	if err != nil {
		return nil, err
	}

	hasCore := false
	for _, uri := range req.Using {
		if uri == gojmap.CoreURI {
			hasCore = true
			break
		}
	}
	if !hasCore {
		req.Using = append(req.Using, gojmap.CoreURI)
	}
	for _, uri := range req.Using {
		if _, ok := sess.RawCapabilities[uri]; !ok {
			return nil, &httpError{
				Status: http.StatusBadRequest,
				Type:   "urn:ietf:params:jmap:error:unknownCapability",
				Detail: fmt.Sprintf("server does not advertise capability %s", uri),
			}
		}
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, sess.APIURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode != http.StatusOK {
		return nil, decodeHTTPError(httpResp)
	}

	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	resp := &gojmap.Response{}
	if err := json.Unmarshal(raw, resp); err != nil {
		return nil, fmt.Errorf("jmap: decode response: %w", err)
	}

	// If session state drifted, invalidate cached session so the next call refreshes it.
	if resp.SessionState != "" && sess.State != "" && resp.SessionState != sess.State {
		c.mu.Lock()
		if c.session == sess {
			c.session = nil
		}
		c.mu.Unlock()
	}

	return resp, nil
}

// UploadBlob uploads binary content (e.g. an RFC 5322 message) to the JMAP
// uploadUrl with the given Content-Type.
func (c *Client) UploadBlob(ctx context.Context, contentType string, data []byte) (*gojmap.UploadResponse, error) {
	sess, acctID, err := c.ensureSession(ctx)
	if err != nil {
		return nil, err
	}
	if sess.UploadURL == "" {
		return nil, &httpError{Status: http.StatusNotImplemented, Detail: "server session has no uploadUrl"}
	}
	target := strings.ReplaceAll(sess.UploadURL, "{accountId}", url.PathEscape(string(acctID)))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, decodeHTTPError(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	out := &gojmap.UploadResponse{}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, fmt.Errorf("jmap: decode upload response: %w", err)
	}
	return out, nil
}

// DownloadBlob fetches raw bytes for blobID using the session's downloadUrl template.
func (c *Client) DownloadBlob(ctx context.Context, blobID gojmap.ID, name, mimeType string) ([]byte, error) {
	sess, acctID, err := c.ensureSession(ctx)
	if err != nil {
		return nil, err
	}
	if sess.DownloadURL == "" {
		return nil, &httpError{Status: http.StatusNotImplemented, Detail: "server session has no downloadUrl"}
	}
	if name == "" {
		name = "attachment"
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	repl := strings.NewReplacer(
		"{accountId}", url.PathEscape(string(acctID)),
		"{blobId}", url.PathEscape(string(blobID)),
		"{name}", url.PathEscape(name),
		"{type}", url.QueryEscape(mimeType),
	)
	target := repl.Replace(sess.DownloadURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, decodeHTTPError(resp)
	}
	// Cap single attachment download at 64 MiB.
	return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
}

func decodeHTTPError(resp *http.Response) error {
	he := &httpError{
		Status: resp.StatusCode,
		Until:  parseRetryAfter(resp.Header.Get("Retry-After")),
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "json") {
		var problem struct {
			Type   string `json:"type"`
			Title  string `json:"title"`
			Detail string `json:"detail"`
		}
		if json.Unmarshal(body, &problem) == nil {
			he.Type = problem.Type
			he.Detail = problem.Detail
			if he.Detail == "" {
				he.Detail = problem.Title
			}
		}
	}
	if he.Detail == "" {
		he.Detail = strings.TrimSpace(string(body))
	}
	return he
}

// findInvocation locates the response invocation matching callID and surfaces
// any JMAP method-level error as *methodErr.
func findInvocation(resp *gojmap.Response, callID gojmap.CallID, expectedMethod string) (*gojmap.Invocation, error) {
	for _, inv := range resp.Responses {
		if inv.CallID != callID {
			continue
		}
		if me, ok := inv.Args.(*gojmap.MethodError); ok {
			return nil, &methodErr{Method: expectedMethod, Err: me}
		}
		return inv, nil
	}
	return nil, fmt.Errorf("jmap: missing response for %s (call %s)", expectedMethod, callID)
}
