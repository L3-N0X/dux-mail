package jmap

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"

	gojmap "git.sr.ht/~rockorager/go-jmap"
	"git.sr.ht/~rockorager/go-jmap/mail/identity"

	"github.com/arqueon/dux-mail/core/internal/provider"
)

func (p *Provider) fetchIdentities(ctx context.Context, forceRefresh bool) ([]*identity.Identity, error) {
	p.mbMu.Lock()
	if !forceRefresh && len(p.identities) > 0 {
		out := append([]*identity.Identity(nil), p.identities...)
		p.mbMu.Unlock()
		return out, nil
	}
	p.mbMu.Unlock()

	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return nil, err
	}
	req := &gojmap.Request{}
	callID := req.Invoke(&identity.Get{Account: acctID})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return nil, err
	}
	inv, err := findInvocation(resp, callID, "Identity/get")
	if err != nil {
		return nil, err
	}
	getResp, ok := inv.Args.(*identity.GetResponse)
	if !ok {
		return nil, fmt.Errorf("jmap: unexpected Identity/get response type %T", inv.Args)
	}
	if len(getResp.List) == 0 {
		return nil, errors.New("jmap: no sending identity configured on server")
	}

	p.mbMu.Lock()
	p.identities = append([]*identity.Identity(nil), getResp.List...)
	p.mbMu.Unlock()
	return getResp.List, nil
}

// ListIdentities implements provider.IdentityLister, surfacing all JMAP
// Identity/get entries (aliases + server text/HTML signatures).
func (p *Provider) ListIdentities(ctx context.Context) ([]provider.Identity, error) {
	list, err := p.fetchIdentities(ctx, true)
	if err != nil {
		return nil, classify(err)
	}
	defaultID := pickDefaultIdentity(list, p.email)
	out := make([]provider.Identity, 0, len(list))
	for _, id := range list {
		if id == nil || id.ID == "" {
			continue
		}
		out = append(out, provider.Identity{
			ID:            string(id.ID),
			Name:          strings.TrimSpace(id.Name),
			Email:         strings.TrimSpace(id.Email),
			TextSignature: id.TextSignature,
			HTMLSignature: id.HTMLSignature,
			IsDefault:     id.ID == defaultID,
		})
	}
	return out, nil
}

func pickDefaultIdentity(list []*identity.Identity, acctEmail string) gojmap.ID {
	emailLower := strings.ToLower(strings.TrimSpace(acctEmail))
	domain := ""
	if at := strings.LastIndex(emailLower, "@"); at >= 0 {
		domain = emailLower[at:]
	}
	var matched gojmap.ID
	for _, id := range list {
		if id == nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(id.Email), emailLower) {
			return id.ID
		}
		if matched == "" && domain != "" && strings.EqualFold(strings.TrimSpace(id.Email), "*"+domain) {
			matched = id.ID
		}
	}
	if matched == "" && len(list) > 0 && list[0] != nil {
		matched = list[0].ID
	}
	return matched
}

func formatIdentityFrom(name, emailAddr string) string {
	name = strings.TrimSpace(name)
	emailAddr = strings.TrimSpace(emailAddr)
	if name == "" {
		return emailAddr
	}
	if emailAddr == "" {
		return name
	}
	return fmt.Sprintf("%s <%s>", name, emailAddr)
}

func bareEmail(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if addr, err := mail.ParseAddress(raw); err == nil && addr.Address != "" {
		return strings.ToLower(strings.TrimSpace(addr.Address))
	}
	return strings.ToLower(raw)
}

// resolveSendingIdentity selects the JMAP Identity ID and formatted RFC 5322
// From header for an outgoing message, honoring explicit identityId or from
// alias overrides (including wildcard *@domain identities).
func (p *Provider) resolveSendingIdentity(ctx context.Context, requestedID, requestedFrom string) (gojmap.ID, string, error) {
	list, err := p.fetchIdentities(ctx, false)
	if err != nil {
		return "", "", err
	}

	reqID := gojmap.ID(strings.TrimSpace(requestedID))
	reqFrom := strings.TrimSpace(requestedFrom)
	reqBare := bareEmail(reqFrom)
	reqDomain := ""
	if at := strings.LastIndex(reqBare, "@"); at >= 0 {
		reqDomain = reqBare[at:]
	}

	var chosen *identity.Identity
	if reqID != "" {
		for _, id := range list {
			if id != nil && id.ID == reqID {
				chosen = id
				break
			}
		}
	}
	if chosen == nil && reqBare != "" {
		for _, id := range list {
			if id == nil {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(id.Email), reqBare) {
				chosen = id
				break
			}
			if chosen == nil && reqDomain != "" && strings.EqualFold(strings.TrimSpace(id.Email), "*"+reqDomain) {
				chosen = id
			}
		}
	}
	if chosen == nil {
		defID := pickDefaultIdentity(list, p.email)
		for _, id := range list {
			if id != nil && id.ID == defID {
				chosen = id
				break
			}
		}
	}
	if chosen == nil {
		return "", "", errors.New("jmap: no matching sending identity found")
	}

	// Build the RFC 5322 From header.
	fromEmail := strings.TrimSpace(chosen.Email)
	if reqBare != "" && !strings.HasPrefix(reqBare, "*@") {
		fromEmail = reqBare
	} else if strings.HasPrefix(fromEmail, "*@") || fromEmail == "" {
		fromEmail = p.email
	}
	if reqFrom != "" && strings.Contains(reqFrom, "<") {
		return chosen.ID, reqFrom, nil
	}
	return chosen.ID, formatIdentityFrom(chosen.Name, fromEmail), nil
}
