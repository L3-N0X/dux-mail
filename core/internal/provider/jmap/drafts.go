package jmap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	gojmap "git.sr.ht/~rockorager/go-jmap"
	jmapmail "git.sr.ht/~rockorager/go-jmap/mail"
	"git.sr.ht/~rockorager/go-jmap/mail/email"
	"git.sr.ht/~rockorager/go-jmap/mail/mailbox"

	"github.com/arqueon/dux-mail/core/errdefs"
	"github.com/arqueon/dux-mail/core/internal/mailmime"
	"github.com/arqueon/dux-mail/core/internal/mailtext"
	"github.com/arqueon/dux-mail/core/internal/provider"
)

const maxRemoteDrafts = 100

// ensureDraftsMailbox returns the Drafts mailbox ID, creating one on the server
// if the account does not yet have a Drafts mailbox.
func (p *Provider) ensureDraftsMailbox(ctx context.Context) (gojmap.ID, error) {
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return "", err
	}
	if roles.Drafts != "" {
		return roles.Drafts, nil
	}
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return "", err
	}
	req := &gojmap.Request{}
	callID := req.Invoke(&mailbox.Set{
		Account: acctID,
		Create: map[gojmap.ID]*mailbox.Mailbox{
			"drafts": {
				Name: "Drafts",
				Role: mailbox.RoleDrafts,
			},
		},
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return "", err
	}
	inv, err := findInvocation(resp, callID, "Mailbox/set")
	if err != nil {
		return "", err
	}
	setResp, ok := inv.Args.(*mailbox.SetResponse)
	if !ok {
		return "", fmt.Errorf("jmap: unexpected Mailbox/set response type %T", inv.Args)
	}
	if created, ok := setResp.Created["drafts"]; ok && created != nil && created.ID != "" {
		p.mbMu.Lock()
		if p.roles != nil {
			p.roles.Drafts = created.ID
		}
		p.mbMu.Unlock()
		return created.ID, nil
	}
	if se, ok := setResp.NotCreated["drafts"]; ok && se != nil {
		return "", &setErr{Method: "Mailbox/set", ID: "drafts", Err: se}
	}
	return "", errors.New("jmap: failed to create Drafts mailbox")
}

// ListDrafts implements provider.DraftManager by querying JMAP emails carrying
// the $draft keyword (excluding Trash), newest first.
func (p *Provider) ListDrafts(ctx context.Context) ([]provider.DraftItem, error) {
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return nil, classify(err)
	}
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return nil, classify(err)
	}

	var filter email.Filter = &email.FilterCondition{HasKeyword: "$draft"}
	if roles.Trash != "" {
		filter = &email.FilterOperator{
			Operator: gojmap.OperatorAND,
			Conditions: []email.Filter{
				&email.FilterCondition{HasKeyword: "$draft"},
				&email.FilterCondition{InMailboxOtherThan: []gojmap.ID{roles.Trash}},
			},
		}
	}

	maxBodyBytes := uint64(max(256*1024, p.bodyCap*8))
	req := &gojmap.Request{}
	qCall := req.Invoke(&email.Query{
		Account: acctID,
		Filter:  filter,
		Sort: []*email.SortComparator{
			{Property: "receivedAt", IsAscending: false},
		},
		Limit: maxRemoteDrafts,
	})
	gCall := req.Invoke(&email.Get{
		Account: acctID,
		Properties: []string{
			"id", "blobId", "threadId", "mailboxIds", "keywords",
			"receivedAt", "sentAt", "inReplyTo",
			"from", "to", "cc", "bcc", "subject", "preview",
			"textBody", "htmlBody", "bodyValues", "attachments", "hasAttachment",
		},
		BodyProperties: []string{
			"partId", "blobId", "size", "name", "type", "disposition", "cid",
		},
		FetchTextBodyValues: true,
		FetchHTMLBodyValues: true,
		MaxBodyValueBytes:   maxBodyBytes,
		ReferenceIDs: &gojmap.ResultReference{
			ResultOf: qCall,
			Name:     "Email/query",
			Path:     "/ids",
		},
	})

	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return nil, classify(err)
	}
	qInv, err := findInvocation(resp, qCall, "Email/query")
	if err != nil {
		return nil, classify(err)
	}
	qResp, ok := qInv.Args.(*email.QueryResponse)
	if !ok {
		return nil, errdefs.Wrap(errdefs.KindPermanent, fmt.Errorf("jmap: unexpected Email/query response type %T", qInv.Args))
	}
	if len(qResp.IDs) == 0 {
		return nil, nil
	}
	gInv, err := findInvocation(resp, gCall, "Email/get")
	if err != nil {
		return nil, classify(err)
	}
	gResp, ok := gInv.Args.(*email.GetResponse)
	if !ok {
		return nil, errdefs.Wrap(errdefs.KindPermanent, fmt.Errorf("jmap: unexpected Email/get response type %T", gInv.Args))
	}

	byID := make(map[gojmap.ID]*email.Email, len(gResp.List))
	for _, m := range gResp.List {
		byID[m.ID] = m
	}

	out := make([]provider.DraftItem, 0, len(qResp.IDs))
	for _, id := range qResp.IDs {
		m, ok := byID[id]
		if !ok || m == nil {
			continue
		}
		out = append(out, p.draftItem(m))
	}
	return out, nil
}

// SaveDraft implements provider.DraftManager. Because JMAP Email objects are
// immutable, updating an existing draft uploads the new RFC 5322 blob and
// imports it into Drafts with $draft. Only once that import has succeeded is
// the previous draft ID destroyed, in a separate request: method calls inside
// one JMAP request run sequentially and a failed Email/import does not stop a
// later Email/set (RFC 8620 Section 3.3), so bundling both would lose the
// server copy whenever the import is rejected (over quota, invalid message).
func (p *Provider) SaveDraft(ctx context.Context, d provider.DraftSave) (provider.DraftItem, error) {
	draftsMailbox, err := p.ensureDraftsMailbox(ctx)
	if err != nil {
		return provider.DraftItem{}, classify(err)
	}
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return provider.DraftItem{}, classify(err)
	}

	// If InReplyTo is a provider email ID rather than an RFC 822 Message-ID,
	// resolve its Message-ID header so the JMAP server threads the draft.
	draftForMIME := d
	if draftForMIME.InReplyTo != "" && !strings.Contains(draftForMIME.InReplyTo, "@") {
		if rfcID := p.lookupMessageID(ctx, acctID, gojmap.ID(draftForMIME.InReplyTo)); rfcID != "" {
			draftForMIME.InReplyTo = rfcID
		}
	}

	raw, err := mailmime.BuildDraft(p.draftFrom(ctx, d), draftForMIME)
	if err != nil {
		return provider.DraftItem{}, errdefs.Wrap(errdefs.KindPermanent, err)
	}
	uploaded, err := p.client.UploadBlob(ctx, "message/rfc822", raw)
	if err != nil {
		return provider.DraftItem{}, classify(err)
	}

	req := &gojmap.Request{}
	impCall := req.Invoke(&email.Import{
		Account: acctID,
		Emails: map[string]*email.EmailImport{
			"draft": {
				BlobID:     uploaded.ID,
				MailboxIDs: map[gojmap.ID]bool{draftsMailbox: true},
				Keywords:   map[string]bool{"$seen": true, "$draft": true},
			},
		},
	})

	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return provider.DraftItem{}, classify(err)
	}
	impInv, err := findInvocation(resp, impCall, "Email/import")
	if err != nil {
		return provider.DraftItem{}, classify(err)
	}
	impResp, ok := impInv.Args.(*email.ImportResponse)
	if !ok {
		return provider.DraftItem{}, errdefs.Wrap(errdefs.KindPermanent, fmt.Errorf("jmap: unexpected Email/import response type %T", impInv.Args))
	}
	if se, failed := impResp.NotCreated["draft"]; failed && se != nil {
		return provider.DraftItem{}, classify(&setErr{Method: "Email/import", ID: "draft", Err: se})
	}
	created, ok := impResp.Created["draft"]
	if !ok || created == nil || created.ID == "" {
		return provider.DraftItem{}, errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: Email/import returned no created draft"))
	}

	// The new copy exists on the server; now retire the superseded one. A
	// failure here leaves a duplicate draft rather than losing one, and the
	// caller still receives the new ID so the next save targets it.
	if old := gojmap.ID(d.ProviderDraftID); old != "" && old != created.ID {
		if derr := p.DeleteDraft(ctx, string(old)); derr != nil {
			slog.Warn("jmap: saved draft but could not remove previous version", "email", p.email, "draft", old, "err", derr)
		}
	}

	threadID := string(created.ThreadID)
	if threadID == "" {
		threadID = d.ProviderThreadID
	}
	return provider.DraftItem{
		ProviderDraftID:   string(created.ID),
		ProviderMessageID: string(created.ID),
		ProviderThreadID:  threadID,
		InReplyTo:         draftForMIME.InReplyTo,
		To:                d.To,
		Cc:                d.Cc,
		Bcc:               d.Bcc,
		Subject:           d.Subject,
		Body:              d.Body,
		HTMLBody:          d.HTMLBody,
		Format:            d.Format,
		UpdatedAt:         time.Now().UTC().Unix(),
		Attachments:       d.Attachments,
	}, nil
}

// DeleteDraft implements provider.DraftManager by destroying the remote draft
// email ID via Email/set. Not-found IDs are treated as already deleted.
func (p *Provider) DeleteDraft(ctx context.Context, providerDraftID string) error {
	if strings.TrimSpace(providerDraftID) == "" {
		return nil
	}
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return classify(err)
	}
	req := &gojmap.Request{}
	callID := req.Invoke(&email.Set{
		Account: acctID,
		Destroy: []gojmap.ID{gojmap.ID(providerDraftID)},
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return classify(err)
	}
	inv, err := findInvocation(resp, callID, "Email/set")
	if err != nil {
		return classify(err)
	}
	if setResp, ok := inv.Args.(*email.SetResponse); ok {
		if se, failed := setResp.NotDestroyed[gojmap.ID(providerDraftID)]; failed && se != nil && se.Type != "notFound" {
			return classify(&setErr{Method: "Email/set", ID: providerDraftID, Err: se})
		}
	}
	return nil
}

// draftFrom returns the From header for a draft: the sending identity the
// user picked when one is given and still exists on the server, otherwise the
// account's primary address. Drafts never fail over a stale alias; sending
// does the strict identity check.
func (p *Provider) draftFrom(ctx context.Context, d provider.DraftSave) string {
	if strings.TrimSpace(d.From) == "" && strings.TrimSpace(d.IdentityID) == "" {
		return p.email
	}
	_, from, err := p.resolveSendingIdentity(ctx, d.IdentityID, d.From)
	if err != nil || strings.TrimSpace(from) == "" {
		slog.Debug("jmap: draft sender identity unavailable; using account address", "email", p.email, "from", d.From, "err", err)
		return p.email
	}
	return from
}

func (p *Provider) lookupMessageID(ctx context.Context, acctID, emailID gojmap.ID) string {
	req := &gojmap.Request{}
	callID := req.Invoke(&email.Get{
		Account:    acctID,
		IDs:        []gojmap.ID{emailID},
		Properties: []string{"id", "messageId"},
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return ""
	}
	inv, err := findInvocation(resp, callID, "Email/get")
	if err != nil {
		return ""
	}
	if getResp, ok := inv.Args.(*email.GetResponse); ok && len(getResp.List) > 0 && len(getResp.List[0].MessageID) > 0 {
		return strings.Trim(strings.TrimSpace(getResp.List[0].MessageID[0]), "<>")
	}
	return ""
}

func (p *Provider) draftItem(m *email.Email) provider.DraftItem {
	var ts int64
	if m.ReceivedAt != nil {
		ts = m.ReceivedAt.Unix()
	} else if m.SentAt != nil {
		ts = m.SentAt.Unix()
	}

	var inReplyTo string
	if len(m.InReplyTo) > 0 {
		inReplyTo = strings.Trim(strings.TrimSpace(m.InReplyTo[0]), "<>")
	}

	var htmlParts, plainParts []string
	for _, part := range m.HTMLBody {
		if part == nil {
			continue
		}
		if bv, ok := m.BodyValues[part.PartID]; ok && bv != nil && bv.Value != "" {
			htmlParts = append(htmlParts, bv.Value)
		}
	}
	for _, part := range m.TextBody {
		if part == nil {
			continue
		}
		if bv, ok := m.BodyValues[part.PartID]; ok && bv != nil && bv.Value != "" {
			plainParts = append(plainParts, bv.Value)
		}
	}
	htmlBody := strings.Join(htmlParts, "\n")
	plainBody := strings.Join(plainParts, "\n")
	if strings.TrimSpace(plainBody) == "" && strings.TrimSpace(htmlBody) != "" {
		plainBody = mailtext.ExtractPreferredBody(htmlBody, "")
	}
	plainBody = mailtext.TruncateAtRune(plainBody, p.bodyCap)

	var atts []provider.AttachmentFile
	for _, part := range m.Attachments {
		if part == nil {
			continue
		}
		if strings.EqualFold(part.Disposition, "inline") && part.CID != "" && strings.TrimSpace(part.Name) == "" {
			continue
		}
		name := strings.TrimSpace(part.Name)
		if name == "" {
			name = "attachment"
		}
		atts = append(atts, provider.AttachmentFile{
			MessageID:    string(m.ID),
			AttachmentID: string(part.BlobID),
			Filename:     name,
			MimeType:     part.Type,
			Size:         int64(part.Size),
		})
	}

	item := provider.DraftItem{
		ProviderDraftID:   string(m.ID),
		ProviderMessageID: string(m.ID),
		ProviderThreadID:  string(m.ThreadID),
		InReplyTo:         inReplyTo,
		From:              draftSender(m.From),
		To:                formatAddresses(m.To),
		Cc:                formatAddresses(m.CC),
		Bcc:               formatAddresses(m.BCC),
		Subject:           m.Subject,
		Body:              plainBody,
		HTMLBody:          htmlBody,
		Snippet:           strings.TrimSpace(m.Preview),
		UpdatedAt:         ts,
		Attachments:       atts,
	}
	if strings.TrimSpace(htmlBody) != "" {
		item.Format = "html"
	}
	return item
}

// draftSender returns the bare address of a draft's first From entry.
func draftSender(list []*jmapmail.Address) string {
	for _, a := range list {
		if a != nil && strings.TrimSpace(a.Email) != "" {
			return strings.TrimSpace(a.Email)
		}
	}
	return ""
}
