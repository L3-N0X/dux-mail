package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	gosync "sync"
	"time"

	entaccount "github.com/arqueon/dux-mail/core/ent/account"
	"github.com/arqueon/dux-mail/core/internal/accounts"
	"github.com/arqueon/dux-mail/core/internal/ipc"
	"github.com/arqueon/dux-mail/core/internal/keyring"
	"github.com/arqueon/dux-mail/core/internal/oauth"
	"golang.org/x/oauth2"
)

// flowRegistry tracks pending OAuth consents between the "start" and
// "complete" IPC calls of the account wizard (pattern from dankcalendar).
type flowRegistry struct {
	mu    gosync.Mutex
	flows map[string]*pendingFlow
}

type pendingFlow struct {
	flow     *oauth.Flow
	creds    oauth.ClientCreds
	// kind selects the finisher on complete: "gmail", "microsoft", "jmap", or "gmail-mcp".
	kind      string
	scopes    []string
	endpoint  string
	jmapCfg   accounts.JMAPConfig
	jmapEmail string
}

func newFlowRegistry() *flowRegistry {
	return &flowRegistry{flows: map[string]*pendingFlow{}}
}

// readUserFile reads a file path coming from the GUI: file:// URLs and a
// leading ~ are both accepted so drag-and-drop payloads work verbatim.
func readUserFile(path string) ([]byte, error) {
	path = strings.TrimPrefix(path, "file://")
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(home, strings.TrimPrefix(path[1:], "/"))
	}
	return os.ReadFile(path)
}

func parseClientCredsParams(p map[string]any) (oauth.ClientCreds, error) {
	explicit := oauth.ClientCreds{}
	explicit.ClientID, _ = p["clientId"].(string)
	explicit.ClientSecret, _ = p["clientSecret"].(string)
	// Accept downloaded client_secret_*.json content directly…
	if raw, _ := p["clientJson"].(string); raw != "" {
		parsed, err := oauth.ParseClientJSON([]byte(raw))
		if err != nil {
			return oauth.ClientCreds{}, err
		}
		return parsed, nil
	}
	// …or a path to that file (picked or dropped in the GUI).
	if path, _ := p["clientJsonPath"].(string); path != "" {
		raw, err := readUserFile(path)
		if err != nil {
			return oauth.ClientCreds{}, err
		}
		parsed, err := oauth.ParseClientJSON(raw)
		if err != nil {
			return oauth.ClientCreds{}, fmt.Errorf("%s: %w", path, err)
		}
		return parsed, nil
	}
	return oauth.ClientCreds{
		ClientID:     strings.TrimSpace(explicit.ClientID),
		ClientSecret: strings.TrimSpace(explicit.ClientSecret),
	}, nil
}

func (r *flowRegistry) register(f *oauth.Flow, creds oauth.ClientCreds, kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flows[f.State()] = &pendingFlow{flow: f, creds: creds, kind: kind}
}

func (r *flowRegistry) registerAgent(f *oauth.Flow, creds oauth.ClientCreds, scopes []string, endpoint string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flows[f.State()] = &pendingFlow{
		flow:     f,
		creds:    creds,
		kind:     "gmail-mcp",
		scopes:   append([]string(nil), scopes...),
		endpoint: endpoint,
	}
}

func (r *flowRegistry) registerJMAP(f *oauth.Flow, creds oauth.ClientCreds, cfg accounts.JMAPConfig, email string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flows[f.State()] = &pendingFlow{
		flow:      f,
		creds:     creds,
		kind:      "jmap",
		jmapCfg:   cfg,
		jmapEmail: email,
	}
}

func (r *flowRegistry) take(state string) (*pendingFlow, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.flows[state]
	if ok {
		delete(r.flows, state)
	}
	return p, ok
}

// registerAccountIPC wires the account-wizard surface:
//
//	accounts.gmail.setupGuide → []SetupStep + env-default client creds
//	accounts.gmail.start      → {state, authUrl}; the GUI opens the browser
//	accounts.gmail.complete   → waits for consent, stores account+secrets
//	accounts.reauth           → {state, authUrl} for an existing account
//	                            (stored client creds); completed via
//	                            accounts.gmail.complete like a fresh add
//	accounts.flow.cancel      → abort a pending consent
//	accounts.remove           → drop account + its keyring secrets
func (d *daemon) registerAccountIPC(srv *ipc.Server) {
	srv.Register("accounts.gmail.setupGuide", func(ctx context.Context, _ map[string]any) (any, error) {
		var accts []string
		if d.db != nil {
			rows, _ := d.db.Account.Query().Where(entaccount.TypeEQ(entaccount.TypeGmail)).All(ctx)
			accts = accountIDStringsByType(rows, entaccount.TypeGmail)
		}
		resolved, err := oauth.ResolveGoogleClient(oauth.ClientCreds{}, d.cfg.GoogleClientID, d.cfg.GoogleClientSecret, accts...)
		hasDefault := err == nil && resolved.ClientID != "" && resolved.ClientSecret != ""
		return map[string]any{
			"steps": accounts.GmailSetupSteps(),
			// Pre-fill/enable 1-click consent when reusable credentials exist
			// (never expose the secret value itself).
			"defaultClientId": resolved.ClientID,
			"hasDefaultCreds": hasDefault,
		}, nil
	})

	srv.Register("accounts.gmail.start", func(ctx context.Context, p map[string]any) (any, error) {
		explicit, err := parseClientCredsParams(p)
		if err != nil {
			return nil, err
		}
		var accts []string
		if d.db != nil {
			rows, _ := d.db.Account.Query().Where(entaccount.TypeEQ(entaccount.TypeGmail)).All(ctx)
			accts = accountIDStringsByType(rows, entaccount.TypeGmail)
		}
		creds, err := oauth.ResolveGoogleClient(explicit, d.cfg.GoogleClientID, d.cfg.GoogleClientSecret, accts...)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(explicit.ClientID) != "" && strings.TrimSpace(explicit.ClientSecret) != "" {
			_ = oauth.SaveDefaultClientCreds("google", creds)
		}

		broker := oauth.NewBroker(creds.ClientID, creds.ClientSecret, d.cfg.OAuthBindAddr)
		flow, err := broker.StartFlow()
		if err != nil {
			return nil, err
		}
		d.flows.register(flow, creds, "gmail")
		return map[string]any{
			"state":   flow.State(),
			"authUrl": flow.AuthURL(),
		}, nil
	})

	srv.Register("accounts.microsoft.setupGuide", func(ctx context.Context, _ map[string]any) (any, error) {
		var accts []string
		if d.db != nil {
			rows, _ := d.db.Account.Query().Where(entaccount.TypeEQ(entaccount.TypeMicrosoft)).All(ctx)
			accts = accountIDStringsByType(rows, entaccount.TypeMicrosoft)
		}
		resolved, err := oauth.ResolveMicrosoftClient("", d.cfg.MicrosoftClientID, accts...)
		hasDefault := err == nil && resolved.ClientID != ""
		return map[string]any{
			"steps":           accounts.MicrosoftSetupSteps(),
			"defaultClientId": resolved.ClientID,
			"hasDefaultCreds": hasDefault,
		}, nil
	})

	srv.Register("accounts.microsoft.start", func(ctx context.Context, p map[string]any) (any, error) {
		explicitID, _ := p["clientId"].(string)
		var accts []string
		if d.db != nil {
			rows, _ := d.db.Account.Query().Where(entaccount.TypeEQ(entaccount.TypeMicrosoft)).All(ctx)
			accts = accountIDStringsByType(rows, entaccount.TypeMicrosoft)
		}
		creds, err := oauth.ResolveMicrosoftClient(explicitID, d.cfg.MicrosoftClientID, accts...)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(explicitID) != "" {
			_ = oauth.SaveDefaultClientCreds("microsoft", creds)
		}
		// Public client: no secret, PKCE carries the proof.
		broker := oauth.NewBrokerFor(oauth.MicrosoftEndpoints, creds.ClientID, "", d.cfg.OAuthBindAddr)
		flow, err := broker.StartFlow()
		if err != nil {
			return nil, err
		}
		d.flows.register(flow, creds, "microsoft")
		return map[string]any{
			"state":   flow.State(),
			"authUrl": flow.AuthURL(),
		}, nil
	})

	// accounts.gmail.complete finishes ANY pending consent (the name
	// predates multi-provider; the flow's kind picks the finisher, so
	// the GUI needs a single completion call for add and re-auth alike).
	srv.Register("accounts.gmail.complete", func(ctx context.Context, p map[string]any) (any, error) {
		state, _ := p["state"].(string)
		if state == "" {
			return nil, fmt.Errorf("state is required")
		}
		pending, ok := d.flows.take(state)
		if !ok {
			return nil, fmt.Errorf("no pending flow for that state")
		}

		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		if pending.kind == "jmap" {
			// The code exchange hits the server's token endpoint, which
			// may only be trusted through the account's custom CA.
			jctx, jerr := accounts.WithJMAPOAuthHTTPClient(waitCtx, pending.jmapCfg)
			if jerr != nil {
				return nil, jerr
			}
			waitCtx = jctx
		}
		tok, err := pending.flow.Wait(waitCtx)
		if err != nil {
			return nil, err
		}
		var res accounts.Result
		switch pending.kind {
		case "microsoft":
			res, err = accounts.FinishMicrosoft(ctx, d.db, pending.creds, tok)
		case "jmap":
			res, err = accounts.FinishJMAPOAuth(ctx, d.db, pending.jmapCfg, pending.jmapEmail, pending.creds, tok)
		default:
			res, err = accounts.FinishGmail(ctx, d.db, pending.creds, tok)
		}
		if err != nil {
			return nil, err
		}
		d.requestReload()
		d.bus.Publish("accounts.changed", map[string]any{"accountId": res.AccountID})
		return res, nil
	})

	srv.Register("accounts.reauth", func(ctx context.Context, p map[string]any) (any, error) {
		idStr, _ := p["id"].(string)
		id, err := parseUUID(idStr)
		if err != nil {
			return nil, fmt.Errorf("bad account id")
		}
		acct, err := d.db.Account.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		explicit, _ := oauth.LoadClientCreds(idStr)
		allAccts, _ := d.db.Account.Query().All(ctx)
		var creds oauth.ClientCreds
		var broker *oauth.Broker
		var kind string
		switch acct.Type {
		case entaccount.TypeGmail:
			creds, err = oauth.ResolveGoogleClient(explicit, d.cfg.GoogleClientID, d.cfg.GoogleClientSecret, accountIDStringsByType(allAccts, entaccount.TypeGmail)...)
			if err != nil {
				return nil, err
			}
			broker = oauth.NewBroker(creds.ClientID, creds.ClientSecret, d.cfg.OAuthBindAddr)
			kind = "gmail"
		case entaccount.TypeMicrosoft:
			creds, err = oauth.ResolveMicrosoftClient(explicit.ClientID, d.cfg.MicrosoftClientID, accountIDStringsByType(allAccts, entaccount.TypeMicrosoft)...)
			if err != nil {
				return nil, err
			}
			broker = oauth.NewBrokerFor(oauth.MicrosoftEndpoints, creds.ClientID, "", d.cfg.OAuthBindAddr)
			kind = "microsoft"
		case entaccount.TypeJmap:
			jmapCfg, jerr := accounts.JMAPConfigFromMap(acct.Config, acct.Email)
			if jerr != nil {
				return nil, jerr
			}
			if jmapCfg.AuthMethod != accounts.JMAPAuthOAuth {
				return nil, fmt.Errorf("re-authentication via OAuth applies to OAuth accounts only; update the password/token in Settings")
			}
			if strings.TrimSpace(explicit.ClientID) == "" || jmapCfg.OAuthAuthURL == "" || jmapCfg.OAuthTokenURL == "" {
				return nil, fmt.Errorf("missing JMAP OAuth configuration for %s", acct.Email)
			}
			ep := oauth.Endpoints{
				Endpoint: oauth2.Endpoint{
					AuthURL:  jmapCfg.OAuthAuthURL,
					TokenURL: jmapCfg.OAuthTokenURL,
				},
				Scopes: jmapCfg.OAuthScopes,
			}
			flow, ferr := oauth.NewBrokerFor(ep, explicit.ClientID, explicit.ClientSecret, d.cfg.OAuthBindAddr).StartFlow()
			if ferr != nil {
				return nil, ferr
			}
			d.flows.registerJMAP(flow, explicit, jmapCfg, acct.Email)
			return map[string]any{
				"state":   flow.State(),
				"authUrl": flow.AuthURL(),
			}, nil
		default:
			return nil, fmt.Errorf("re-authentication applies to OAuth accounts only; re-add an IMAP account to change its password")
		}
		flow, err := broker.StartFlow()
		if err != nil {
			return nil, err
		}
		d.flows.register(flow, creds, kind)
		return map[string]any{
			"state":   flow.State(),
			"authUrl": flow.AuthURL(),
		}, nil
	})

	srv.Register("accounts.flow.cancel", func(ctx context.Context, p map[string]any) (any, error) {
		state, _ := p["state"].(string)
		if state == "" {
			return nil, fmt.Errorf("state is required")
		}
		pending, ok := d.flows.take(state)
		if ok {
			pending.flow.Close()
		}
		return map[string]any{"cancelled": ok}, nil
	})

	srv.Register("accounts.imap.presets", func(ctx context.Context, _ map[string]any) (any, error) {
		return accounts.IMAPPresets(), nil
	})

	srv.Register("accounts.imap.add", func(ctx context.Context, p map[string]any) (any, error) {
		email, _ := p["email"].(string)
		password, _ := p["password"].(string)
		cfg := accounts.IMAPConfig{}
		cfg.Host, _ = p["host"].(string)
		if port, ok := p["port"].(float64); ok {
			cfg.Port = int(port)
		}
		cfg.Security, _ = p["security"].(string)
		cfg.Username, _ = p["username"].(string)
		cfg.SMTPHost, _ = p["smtpHost"].(string)
		if port, ok := p["smtpPort"].(float64); ok {
			cfg.SMTPPort = int(port)
		}
		cfg.WebmailURL, _ = p["webmailUrl"].(string)

		res, err := accounts.AddIMAP(ctx, d.db, cfg, email, password)
		if err != nil {
			return nil, err
		}
		d.requestReload()
		d.bus.Publish("accounts.changed", map[string]any{"accountId": res.AccountID})
		return res, nil
	})

	srv.Register("accounts.jmap.presets", func(ctx context.Context, _ map[string]any) (any, error) {
		return accounts.JMAPPresets(), nil
	})

	srv.Register("accounts.jmap.oauthDiscover", func(ctx context.Context, p map[string]any) (any, error) {
		server, _ := p["sessionUrl"].(string)
		if server == "" {
			server, _ = p["server"].(string)
		}
		norm, err := accounts.NormalizeJMAPSessionURL(server)
		if err != nil {
			return nil, err
		}
		caCertPath, _ := p["caCertPath"].(string)
		oauthHC, err := accounts.JMAPOAuthHTTPClient(accounts.JMAPConfig{SessionURL: norm, CACertPath: strings.TrimSpace(caCertPath)})
		if err != nil {
			return nil, err
		}
		discCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		meta, err := oauth.DiscoverJMAPOAuth(discCtx, norm, oauthHC)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"issuer":   meta.Issuer,
			"authUrl":  meta.AuthorizationEndpoint,
			"tokenUrl": meta.TokenEndpoint,
			"scopes":   oauth.DefaultJMAPScopes(meta),
			"resource": meta.Resource,
		}, nil
	})

	srv.Register("accounts.jmap.oauthStart", func(ctx context.Context, p map[string]any) (any, error) {
		email, _ := p["email"].(string)
		server, _ := p["sessionUrl"].(string)
		if server == "" {
			server, _ = p["server"].(string)
		}
		clientID, _ := p["clientId"].(string)
		clientSecret, _ := p["clientSecret"].(string)
		clientID = strings.TrimSpace(clientID)
		clientSecret = strings.TrimSpace(clientSecret)
		if clientID == "" {
			return nil, fmt.Errorf("OAuth client ID is required")
		}
		norm, err := accounts.NormalizeJMAPSessionURL(server)
		if err != nil {
			return nil, err
		}
		authURL, _ := p["authUrl"].(string)
		tokenURL, _ := p["tokenUrl"].(string)
		issuer, _ := p["issuer"].(string)
		scopes := stringList(p["scopes"])
		caCertPath, _ := p["caCertPath"].(string)
		caCertPath = strings.TrimSpace(caCertPath)
		// Validates the CA file up front so a typo fails here, not after
		// the browser consent.
		oauthHC, err := accounts.JMAPOAuthHTTPClient(accounts.JMAPConfig{SessionURL: norm, CACertPath: caCertPath})
		if err != nil {
			return nil, err
		}

		var meta oauth.JMAPOAuthMetadata
		if strings.TrimSpace(authURL) == "" || strings.TrimSpace(tokenURL) == "" {
			discCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			meta, err = oauth.DiscoverJMAPOAuth(discCtx, norm, oauthHC)
			if err != nil {
				return nil, err
			}
			authURL = meta.AuthorizationEndpoint
			tokenURL = meta.TokenEndpoint
			if issuer == "" {
				issuer = meta.Issuer
			}
		} else {
			meta = oauth.JMAPOAuthMetadata{
				Issuer:                strings.TrimSpace(issuer),
				AuthorizationEndpoint: strings.TrimSpace(authURL),
				TokenEndpoint:         strings.TrimSpace(tokenURL),
			}
		}
		ep := oauth.JMAPEndpoints(meta, scopes)

		acctIDParam, _ := p["accountId"].(string)
		webmailParam, _ := p["webmailUrl"].(string)
		cfg := accounts.JMAPConfig{
			SessionURL:    norm,
			AuthMethod:    accounts.JMAPAuthOAuth,
			AccountID:     strings.TrimSpace(acctIDParam),
			WebmailURL:    strings.TrimSpace(webmailParam),
			CACertPath:    caCertPath,
			OAuthIssuer:   strings.TrimSpace(issuer),
			OAuthAuthURL:  ep.Endpoint.AuthURL,
			OAuthTokenURL: ep.Endpoint.TokenURL,
			OAuthScopes:   ep.Scopes,
		}
		creds := oauth.ClientCreds{ClientID: clientID, ClientSecret: clientSecret}
		broker := oauth.NewBrokerFor(ep, clientID, clientSecret, d.cfg.OAuthBindAddr)
		flow, err := broker.StartFlow()
		if err != nil {
			return nil, err
		}
		d.flows.registerJMAP(flow, creds, cfg, strings.TrimSpace(email))
		return map[string]any{
			"state":   flow.State(),
			"authUrl": flow.AuthURL(),
		}, nil
	})

	srv.Register("accounts.jmap.add", func(ctx context.Context, p map[string]any) (any, error) {
		email, _ := p["email"].(string)
		secret, _ := p["secret"].(string)
		if secret == "" {
			secret, _ = p["password"].(string)
		}
		cfg := accounts.JMAPConfig{}
		cfg.SessionURL, _ = p["sessionUrl"].(string)
		if cfg.SessionURL == "" {
			cfg.SessionURL, _ = p["server"].(string)
		}
		cfg.AuthMethod, _ = p["authMethod"].(string)
		cfg.Username, _ = p["username"].(string)
		cfg.AccountID, _ = p["accountId"].(string)
		cfg.WebmailURL, _ = p["webmailUrl"].(string)
		cfg.CACertPath, _ = p["caCertPath"].(string)
		cfg.PushTransport, _ = p["pushTransport"].(string)
		if lim, ok := p["initialMailboxLimit"].(float64); ok && int(lim) > 0 {
			cfg.InitialMailboxLimit = int(lim)
		}
		if ro, ok := p["roleOverrides"].(map[string]any); ok {
			cfg.RoleOverrides.Inbox, _ = ro["inbox"].(string)
			cfg.RoleOverrides.Archive, _ = ro["archive"].(string)
			cfg.RoleOverrides.Trash, _ = ro["trash"].(string)
			cfg.RoleOverrides.Junk, _ = ro["junk"].(string)
			cfg.RoleOverrides.Sent, _ = ro["sent"].(string)
			cfg.RoleOverrides.Drafts, _ = ro["drafts"].(string)
		}

		res, err := accounts.AddJMAP(ctx, d.db, cfg, email, secret)
		if err != nil {
			return nil, err
		}
		d.requestReload()
		d.bus.Publish("accounts.changed", map[string]any{"accountId": res.AccountID})
		return res, nil
	})

	srv.Register("accounts.jmap.updateCredentials", func(ctx context.Context, p map[string]any) (any, error) {
		idStr, _ := p["id"].(string)
		id, err := parseUUID(idStr)
		if err != nil {
			return nil, fmt.Errorf("bad account id")
		}
		secret, _ := p["secret"].(string)
		if secret == "" {
			secret, _ = p["password"].(string)
		}
		username, _ := p["username"].(string)
		authMethod, _ := p["authMethod"].(string)

		res, err := accounts.UpdateJMAPCredentials(ctx, d.db, id, secret, username, authMethod)
		if err != nil {
			return nil, err
		}
		d.requestReload()
		d.bus.Publish("accounts.changed", map[string]any{"accountId": res.AccountID})
		return res, nil
	})

	srv.Register("accounts.jmap.updateConfig", func(ctx context.Context, p map[string]any) (any, error) {
		idStr, _ := p["id"].(string)
		id, err := parseUUID(idStr)
		if err != nil {
			return nil, fmt.Errorf("bad account id")
		}
		var patch accounts.JMAPConfigPatch
		if v, ok := p["webmailUrl"].(string); ok {
			patch.WebmailURL = &v
		}
		if v, ok := p["caCertPath"].(string); ok {
			patch.CACertPath = &v
		}
		if v, ok := p["pushTransport"].(string); ok {
			patch.PushTransport = &v
		}
		if v, ok := p["initialMailboxLimit"].(float64); ok {
			lim := int(v)
			patch.InitialMailboxLimit = &lim
		}
		if ro, ok := p["roleOverrides"].(map[string]any); ok {
			var ov accounts.JMAPRoleOverrides
			ov.Inbox, _ = ro["inbox"].(string)
			ov.Archive, _ = ro["archive"].(string)
			ov.Trash, _ = ro["trash"].(string)
			ov.Junk, _ = ro["junk"].(string)
			ov.Sent, _ = ro["sent"].(string)
			ov.Drafts, _ = ro["drafts"].(string)
			patch.RoleOverrides = &ov
		}
		cfg, err := accounts.UpdateJMAPConfig(ctx, d.db, id, patch)
		if err != nil {
			return nil, err
		}
		d.requestReload()
		d.bus.Publish("accounts.changed", map[string]any{"accountId": idStr})
		return cfg, nil
	})

	srv.Register("accounts.remove", func(ctx context.Context, p map[string]any) (any, error) {
		idStr, _ := p["id"].(string)
		id, err := parseUUID(idStr)
		if err != nil {
			return nil, fmt.Errorf("bad account id")
		}
		if err := d.db.Account.DeleteOneID(id).Exec(ctx); err != nil {
			return nil, err
		}
		for _, key := range []string{
			keyring.KeyOAuthToken,
			keyring.KeyOAuthClient,
			keyring.KeyAgentOAuthToken,
			keyring.KeyAgentOAuthClient,
			keyring.KeyIMAPPassword,
			keyring.KeySMTPPassword,
			keyring.KeyJMAPSecret,
		} {
			_ = keyring.Delete(idStr, key)
		}
		_ = oauth.DeleteAgentAccount(idStr)
		d.requestReload()
		d.bus.Publish("accounts.changed", map[string]any{"accountId": idStr})
		return "ok", nil
	})
}
