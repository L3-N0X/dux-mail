package jmap

import (
	"context"
	"fmt"
	"sort"
	"strings"

	gojmap "git.sr.ht/~rockorager/go-jmap"
	"git.sr.ht/~rockorager/go-jmap/mail/contactcard"

	"github.com/arqueon/dux-mail/core/internal/provider"
)

const contactsQueryBatch = 100

// FetchContacts implements provider.ContactsFetcher over RFC 9610 JMAP
// Contacts (ContactCard/get, falling back to paginated ContactCard/query when
// the server caps direct ContactCard/get calls). Returns nil without error
// when the server does not advertise urn:ietf:params:jmap:contacts.
func (p *Provider) FetchContacts(ctx context.Context) ([]provider.ContactEntry, error) {
	contactsAcctID, err := p.client.ContactsAccountID(ctx)
	if err != nil {
		return nil, classify(err)
	}
	if contactsAcctID == "" {
		return nil, nil
	}

	props := []string{"id", "name", "fullName", "nickNames", "emails"}
	req := &gojmap.Request{}
	callID := req.Invoke(&contactcard.Get{
		Account:    contactsAcctID,
		Properties: props,
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return nil, classify(err)
	}
	inv, err := findInvocation(resp, callID, "ContactCard/get")
	if err != nil {
		// Some servers enforce request limits on unfiltered ContactCard/get;
		// fall back to paginated ContactCard/query + ContactCard/get.
		var me *methodErr
		if err != nil && isTooLargeOrLimitMethodErr(err, &me) {
			return p.fetchContactsPaged(ctx, contactsAcctID, props)
		}
		return nil, classify(err)
	}
	getResp, ok := inv.Args.(*contactcard.GetResponse)
	if !ok {
		return nil, classify(fmt.Errorf("jmap: unexpected ContactCard/get response type %T", inv.Args))
	}
	return contactCardsToEntries(getResp.List), nil
}

func isTooLargeOrLimitMethodErr(err error, target **methodErr) bool {
	if err == nil {
		return false
	}
	if me, ok := err.(*methodErr); ok && me.Err != nil {
		*target = me
		return me.Err.Type == "requestTooLarge" || me.Err.Type == "tooManyRecords" || me.Err.Type == "invalidArguments"
	}
	return false
}

func (p *Provider) fetchContactsPaged(ctx context.Context, acctID gojmap.ID, props []string) ([]provider.ContactEntry, error) {
	var all []*contactcard.ContactCard
	var pos int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, classify(err)
		}
		req := &gojmap.Request{}
		qCall := req.Invoke(&contactcard.Query{
			Account:  acctID,
			Position: pos,
			Limit:    contactsQueryBatch,
		})
		gCall := req.Invoke(&contactcard.Get{
			Account:    acctID,
			Properties: props,
			ReferenceIDs: &gojmap.ResultReference{
				ResultOf: qCall,
				Name:     "ContactCard/query",
				Path:     "/ids",
			},
		})
		resp, err := p.client.Do(ctx, req)
		if err != nil {
			return nil, classify(err)
		}
		qInv, err := findInvocation(resp, qCall, "ContactCard/query")
		if err != nil {
			return nil, classify(err)
		}
		qResp, ok := qInv.Args.(*contactcard.QueryResponse)
		if !ok || len(qResp.IDs) == 0 {
			break
		}
		gInv, err := findInvocation(resp, gCall, "ContactCard/get")
		if err != nil {
			return nil, classify(err)
		}
		if gResp, ok := gInv.Args.(*contactcard.GetResponse); ok {
			all = append(all, gResp.List...)
		}
		if len(qResp.IDs) < contactsQueryBatch {
			break
		}
		pos += int64(len(qResp.IDs))
	}
	return contactCardsToEntries(all), nil
}

func contactCardsToEntries(cards []*contactcard.ContactCard) []provider.ContactEntry {
	var out []provider.ContactEntry
	seen := map[string]bool{}
	for _, c := range cards {
		if c == nil || len(c.Emails) == 0 {
			continue
		}
		name := extractContactCardName(c)
		// Sort email map keys for deterministic ordering.
		keys := make([]string, 0, len(c.Emails))
		for k := range c.Emails {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			em := c.Emails[k]
			if em == nil {
				continue
			}
			addr := strings.ToLower(strings.TrimSpace(em.Address))
			if addr == "" || !strings.Contains(addr, "@") || seen[addr] {
				continue
			}
			seen[addr] = true
			out = append(out, provider.ContactEntry{
				Name:  name,
				Email: addr,
			})
		}
	}
	return out
}

func extractContactCardName(c *contactcard.ContactCard) string {
	if c.FullName != nil && strings.TrimSpace(c.FullName.Value) != "" {
		return strings.TrimSpace(c.FullName.Value)
	}
	if c.Name != nil && len(c.Name.Components) > 0 {
		sep := c.Name.DefaultSeparator
		if sep == "" {
			sep = " "
		}
		var parts []string
		for _, comp := range c.Name.Components {
			if comp == nil {
				continue
			}
			v := strings.TrimSpace(comp.Value)
			if v != "" {
				parts = append(parts, v)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, sep)
		}
	}
	if len(c.NickNames) > 0 {
		keys := make([]string, 0, len(c.NickNames))
		for k := range c.NickNames {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if nn := c.NickNames[k]; nn != nil && strings.TrimSpace(nn.Name) != "" {
				return strings.TrimSpace(nn.Name)
			}
		}
	}
	return ""
}
