package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/oauth2"

	"github.com/arqueon/dux-mail/core/config"
	entaccount "github.com/arqueon/dux-mail/core/ent/account"
	"github.com/arqueon/dux-mail/core/internal/gmailmcp"
	"github.com/arqueon/dux-mail/core/internal/ipc"
	"github.com/arqueon/dux-mail/core/internal/oauth"
)

func (d *daemon) effectiveConfig() *config.Config {
	if d.cfg != nil {
		return d.cfg
	}
	return &config.Config{}
}

func (d *daemon) publishEvent(topic string, payload map[string]any) {
	if d.bus != nil {
		d.bus.Publish(topic, payload)
	}
}

// registerMCPIPC wires the GUI and tooling surface for Client 2 (official
// Gmail MCP gateway setup, browser consent, live test, and disconnect).
func (d *daemon) registerMCPIPC(srv *ipc.Server) {
	srv.Register("mcp.status", func(ctx context.Context, _ map[string]any) (any, error) {
		return collectMCPAuthStatusWithDB(ctx, d.effectiveConfig(), d.db)
	})

	srv.Register("mcp.auth.setup", func(ctx context.Context, p map[string]any) (any, error) {
		creds, err := parseClientCredsParams(p)
		if err != nil {
			return nil, err
		}
		if creds.ClientID == "" || creds.ClientSecret == "" {
			return nil, fmt.Errorf("pass a client JSON file or both clientId and clientSecret")
		}
		if err := oauth.CheckSeparateAgentClient(creds); err != nil {
			return nil, err
		}
		if err := oauth.SaveDefaultClientCreds("google-agent", creds); err != nil {
			return nil, err
		}
		d.publishEvent("mcp.changed", nil)
		return collectMCPAuthStatusWithDB(ctx, d.effectiveConfig(), d.db)
	})

	srv.Register("mcp.auth.start", func(ctx context.Context, p map[string]any) (any, error) {
		cfg := d.effectiveConfig()
		scopeProfile, _ := p["scopes"].(string)
		if strings.TrimSpace(scopeProfile) == "" {
			scopeProfile = "full"
		}
		scopes, err := oauth.GmailMCPScopesForProfile(scopeProfile)
		if err != nil {
			return nil, err
		}

		epPref, _ := p["endpoint"].(string)
		epPref = strings.TrimSpace(epPref)
		if epPref == "auto" {
			epPref = ""
		}
		if epPref != "" {
			if _, err := gmailmcp.ResolveEndpoint(epPref); err != nil {
				return nil, err
			}
		}

		creds, err := oauth.ResolveGoogleAgentClient(oauth.ClientCreds{}, cfg.GoogleAgentClientID, cfg.GoogleAgentClientSecret)
		if err != nil {
			return nil, err
		}
		if err := oauth.CheckSeparateAgentClient(creds); err != nil {
			return nil, err
		}

		broker := oauth.NewAgentBroker(creds.ClientID, creds.ClientSecret, cfg.OAuthBindAddr, scopes)
		flow, err := broker.StartFlow()
		if err != nil {
			return nil, err
		}
		d.flows.registerAgent(flow, creds, scopes, epPref)
		return map[string]any{
			"state":   flow.State(),
			"authUrl": flow.AuthURL(),
		}, nil
	})

	srv.Register("mcp.auth.complete", func(ctx context.Context, p map[string]any) (any, error) {
		state, _ := p["state"].(string)
		if state == "" {
			return nil, fmt.Errorf("state is required")
		}
		pending, ok := d.flows.take(state)
		if !ok {
			return nil, fmt.Errorf("no pending flow for that state")
		}
		if pending.kind != "gmail-mcp" {
			return nil, fmt.Errorf("flow state does not belong to gmail mcp")
		}

		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		tok, err := pending.flow.Wait(waitCtx)
		if err != nil {
			return nil, err
		}

		hc := (&oauth2.Config{
			ClientID:     pending.creds.ClientID,
			ClientSecret: pending.creds.ClientSecret,
		}).Client(ctx, tok)
		email, displayName, err := oauth.FetchOIDCUserInfo(ctx, hc)
		if err != nil {
			return nil, err
		}

		accountID := ""
		if d.db != nil {
			if accts, qerr := d.db.Account.Query().Where(entaccount.TypeEQ(entaccount.TypeGmail)).All(ctx); qerr == nil {
				for _, a := range accts {
					if strings.EqualFold(a.Email, email) {
						accountID = a.ID.String()
						break
					}
				}
			}
		}
		if accountID == "" {
			if existing, found, _ := oauth.FindAgentAccountByEmail(email); found && existing.AccountID != "" {
				accountID = existing.AccountID
			} else {
				accountID = uuid.NewString()
			}
		}

		if err := oauth.SaveAgentAccount(oauth.AgentAccount{
			AccountID:   accountID,
			Email:       email,
			DisplayName: displayName,
			Endpoint:    pending.endpoint,
			Scopes:      pending.scopes,
			Token:       tok,
			Client:      &pending.creds,
			UpdatedAt:   time.Now().UTC(),
		}); err != nil {
			return nil, err
		}

		d.publishEvent("mcp.changed", map[string]any{"accountId": accountID, "email": email})
		rep, _ := collectMCPAuthStatusWithDB(ctx, d.effectiveConfig(), d.db)
		return map[string]any{
			"accountId": accountID,
			"email":     email,
			"status":    rep,
		}, nil
	})

	srv.Register("mcp.auth.test", func(ctx context.Context, p map[string]any) (any, error) {
		email, _ := p["email"].(string)
		ep, _ := p["endpoint"].(string)
		tCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		results, err := testMCPConnectivity(tCtx, d.effectiveConfig(), email, ep)
		if err != nil {
			return nil, err
		}
		return map[string]any{"results": results}, nil
	})

	srv.Register("mcp.auth.logout", func(ctx context.Context, p map[string]any) (any, error) {
		ref, _ := p["ref"].(string)
		if strings.TrimSpace(ref) == "" {
			ref, _ = p["email"].(string)
		}
		if strings.TrimSpace(ref) == "" {
			ref, _ = p["accountId"].(string)
		}
		if err := deleteMCPAgentCredentials(ref); err != nil {
			return nil, err
		}
		d.publishEvent("mcp.changed", nil)
		return collectMCPAuthStatusWithDB(ctx, d.effectiveConfig(), d.db)
	})
}
