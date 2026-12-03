package jmap

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	gojmap "git.sr.ht/~rockorager/go-jmap"
	"git.sr.ht/~rockorager/go-jmap/mail/email"
	"git.sr.ht/~rockorager/go-jmap/mail/mailbox"

	"github.com/arqueon/dux-mail/core/errdefs"
	"github.com/arqueon/dux-mail/core/internal/provider"
)

func isSystemMailboxRole(role mailbox.Role) bool {
	r := strings.ToLower(strings.TrimSpace(string(role)))
	switch r {
	case "inbox", "archive", "trash", "junk", "sent", "drafts",
		"all", "important", "flagged", "scheduled", "snoozed", "outbox":
		return true
	default:
		return false
	}
}

func isReservedSystemLabelToken(id string) bool {
	switch strings.ToUpper(strings.TrimSpace(id)) {
	case "INBOX", "SPAM", "TRASH", "UNREAD", "STARRED", "SENT", "DRAFT", "ARCHIVE":
		return true
	default:
		return false
	}
}

func (p *Provider) isSystemLabel(id string, roles mailboxRoles) bool {
	if strings.TrimSpace(id) == "" || isReservedSystemLabelToken(id) {
		return true
	}
	return roles.SystemIDs[gojmap.ID(id)]
}

// LabelPalette implements provider.LabelManager. Standard RFC 8621 mailboxes
// do not carry color metadata, so an empty palette hides color selection in UI.
func (p *Provider) LabelPalette() []provider.LabelColor {
	return nil
}

// buildMailboxPaths computes "/"-delimited hierarchical names for non-system
// mailboxes from their JMAP parentId links.
func buildMailboxPaths(list []*mailbox.Mailbox, roles mailboxRoles) ([]provider.Label, map[gojmap.ID]string) {
	byID := make(map[gojmap.ID]*mailbox.Mailbox, len(list))
	for _, mb := range list {
		if mb != nil && mb.ID != "" {
			byID[mb.ID] = mb
		}
	}

	paths := make(map[gojmap.ID]string, len(list))
	var resolvePath func(id gojmap.ID, depth int) string
	resolvePath = func(id gojmap.ID, depth int) string {
		if p, ok := paths[id]; ok {
			return p
		}
		if depth > 32 {
			return ""
		}
		mb, ok := byID[id]
		if !ok || mb == nil {
			return ""
		}
		name := strings.TrimSpace(mb.Name)
		if mb.ParentID != "" && !roles.SystemIDs[mb.ParentID] {
			if parent := resolvePath(mb.ParentID, depth+1); parent != "" {
				name = parent + "/" + name
			}
		}
		paths[id] = name
		return name
	}

	out := make([]provider.Label, 0, len(list))
	for _, mb := range list {
		if mb == nil || mb.ID == "" || roles.SystemIDs[mb.ID] {
			continue
		}
		fullName := resolvePath(mb.ID, 0)
		if fullName == "" {
			continue
		}
		out = append(out, provider.Label{
			ID:   string(mb.ID),
			Name: fullName,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, paths
}

// ListLabels implements provider.LabelManager by returning all non-system JMAP
// mailboxes with parentId hierarchy flattened to "/" names.
func (p *Provider) ListLabels(ctx context.Context) ([]provider.Label, error) {
	list, err := p.fetchMailboxes(ctx)
	if err != nil {
		return nil, classify(err)
	}
	roles := classifyMailboxes(list, p.cfg.RoleOverrides)
	p.mbMu.Lock()
	p.roles = &roles
	p.mbMu.Unlock()

	labels, _ := buildMailboxPaths(list, roles)
	return labels, nil
}

func splitLabelPath(name string) []string {
	parts := strings.Split(name, "/")
	out := make([]string, 0, len(parts))
	for _, seg := range parts {
		seg = strings.TrimSpace(seg)
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

// ensureParentMailbox resolves or creates the parent mailbox chain for a
// slash-delimited label path (e.g. ["Work", "2026"] -> ID of "Work/2026").
func (p *Provider) ensureParentMailbox(ctx context.Context, acctID gojmap.ID, parentSegments []string, existing []provider.Label) (gojmap.ID, error) {
	if len(parentSegments) == 0 {
		return "", nil
	}
	byPath := make(map[string]gojmap.ID, len(existing))
	for _, l := range existing {
		byPath[strings.ToLower(l.Name)] = gojmap.ID(l.ID)
	}

	var parentID gojmap.ID
	var curPath string
	for _, seg := range parentSegments {
		if curPath == "" {
			curPath = seg
		} else {
			curPath = curPath + "/" + seg
		}
		if id, ok := byPath[strings.ToLower(curPath)]; ok {
			parentID = id
			continue
		}
		mb := &mailbox.Mailbox{
			Name:     seg,
			ParentID: parentID,
		}
		req := &gojmap.Request{}
		callID := req.Invoke(&mailbox.Set{
			Account: acctID,
			Create: map[gojmap.ID]*mailbox.Mailbox{
				"parent": mb,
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
		if se, failed := setResp.NotCreated["parent"]; failed && se != nil {
			return "", &setErr{Method: "Mailbox/set", ID: "parent", Err: se}
		}
		created, ok := setResp.Created["parent"]
		if !ok || created == nil || created.ID == "" {
			return "", errors.New("jmap: Mailbox/set returned no created parent mailbox")
		}
		parentID = created.ID
		byPath[strings.ToLower(curPath)] = parentID
	}
	return parentID, nil
}

// CreateLabel implements provider.LabelManager by creating a custom JMAP
// mailbox (creating parent mailboxes when the name contains "/").
func (p *Provider) CreateLabel(ctx context.Context, l provider.Label) (provider.Label, error) {
	segments := splitLabelPath(l.Name)
	if len(segments) == 0 {
		return provider.Label{}, errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: label name is required"))
	}
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return provider.Label{}, classify(err)
	}

	var parentID gojmap.ID
	if len(segments) > 1 {
		existing, err := p.ListLabels(ctx)
		if err != nil {
			return provider.Label{}, err
		}
		parentID, err = p.ensureParentMailbox(ctx, acctID, segments[:len(segments)-1], existing)
		if err != nil {
			return provider.Label{}, classify(err)
		}
	}

	leafName := segments[len(segments)-1]
	req := &gojmap.Request{}
	callID := req.Invoke(&mailbox.Set{
		Account: acctID,
		Create: map[gojmap.ID]*mailbox.Mailbox{
			"lbl": {
				Name:     leafName,
				ParentID: parentID,
			},
		},
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return provider.Label{}, classify(err)
	}
	inv, err := findInvocation(resp, callID, "Mailbox/set")
	if err != nil {
		return provider.Label{}, classify(err)
	}
	setResp, ok := inv.Args.(*mailbox.SetResponse)
	if !ok {
		return provider.Label{}, errdefs.Wrap(errdefs.KindPermanent, fmt.Errorf("jmap: unexpected Mailbox/set response type %T", inv.Args))
	}
	if se, failed := setResp.NotCreated["lbl"]; failed && se != nil {
		return provider.Label{}, classify(&setErr{Method: "Mailbox/set", ID: "lbl", Err: se})
	}
	created, ok := setResp.Created["lbl"]
	if !ok || created == nil || created.ID == "" {
		return provider.Label{}, errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: Mailbox/set returned no created mailbox"))
	}
	p.invalidateMailboxes()
	return provider.Label{
		ID:   string(created.ID),
		Name: strings.Join(segments, "/"),
	}, nil
}

// UpdateLabel implements provider.LabelManager by renaming/reparenting a custom
// JMAP mailbox via Mailbox/set.
func (p *Provider) UpdateLabel(ctx context.Context, l provider.Label) (provider.Label, error) {
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return provider.Label{}, classify(err)
	}
	if p.isSystemLabel(l.ID, roles) {
		return provider.Label{}, errdefs.Wrap(errdefs.KindPermanent, fmt.Errorf("jmap: cannot modify system mailbox %q", l.ID))
	}
	segments := splitLabelPath(l.Name)
	if len(segments) == 0 {
		// Nothing to update (JMAP mailboxes have no color fields).
		labels, err := p.ListLabels(ctx)
		if err != nil {
			return provider.Label{}, err
		}
		for _, cur := range labels {
			if cur.ID == l.ID {
				return cur, nil
			}
		}
		return provider.Label{ID: l.ID}, nil
	}

	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return provider.Label{}, classify(err)
	}

	patch := gojmap.Patch{
		"name": segments[len(segments)-1],
	}
	if len(segments) > 1 {
		existing, err := p.ListLabels(ctx)
		if err != nil {
			return provider.Label{}, err
		}
		parentID, err := p.ensureParentMailbox(ctx, acctID, segments[:len(segments)-1], existing)
		if err != nil {
			return provider.Label{}, classify(err)
		}
		if string(parentID) == l.ID {
			return provider.Label{}, errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: mailbox cannot be its own parent"))
		}
		patch["parentId"] = string(parentID)
	} else {
		patch["parentId"] = nil
	}

	req := &gojmap.Request{}
	callID := req.Invoke(&mailbox.Set{
		Account: acctID,
		Update: map[gojmap.ID]gojmap.Patch{
			gojmap.ID(l.ID): patch,
		},
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return provider.Label{}, classify(err)
	}
	inv, err := findInvocation(resp, callID, "Mailbox/set")
	if err != nil {
		return provider.Label{}, classify(err)
	}
	if setResp, ok := inv.Args.(*mailbox.SetResponse); ok {
		if se, failed := setResp.NotUpdated[gojmap.ID(l.ID)]; failed && se != nil {
			return provider.Label{}, classify(&setErr{Method: "Mailbox/set", ID: l.ID, Err: se})
		}
	}
	p.invalidateMailboxes()
	return provider.Label{
		ID:   l.ID,
		Name: strings.Join(segments, "/"),
	}, nil
}

// DeleteLabel implements provider.LabelManager. To strictly satisfy the
// contract that DeleteLabel never deletes mail, any email belonging ONLY to
// labelID is moved to Archive before labelID is removed and destroyed.
func (p *Provider) DeleteLabel(ctx context.Context, labelID string) error {
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return classify(err)
	}
	if p.isSystemLabel(labelID, roles) {
		return errdefs.Wrap(errdefs.KindPermanent, fmt.Errorf("jmap: cannot delete system mailbox %q", labelID))
	}
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return classify(err)
	}
	mbID := gojmap.ID(labelID)

	// Detach every email from labelID first so destroying the mailbox never
	// removes mail even if the server enforces non-empty mailbox destruction.
	var archiveID gojmap.ID
	for {
		req := &gojmap.Request{}
		qCall := req.Invoke(&email.Query{
			Account: acctID,
			Filter:  &email.FilterCondition{InMailbox: mbID},
			Limit:   emailFetchBatch,
		})
		gCall := req.Invoke(&email.Get{
			Account:    acctID,
			Properties: []string{"id", "mailboxIds"},
			ReferenceIDs: &gojmap.ResultReference{
				ResultOf: qCall,
				Name:     "Email/query",
				Path:     "/ids",
			},
		})
		resp, err := p.client.Do(ctx, req)
		if err != nil {
			return classify(err)
		}
		qInv, err := findInvocation(resp, qCall, "Email/query")
		if err != nil {
			return classify(err)
		}
		qResp, ok := qInv.Args.(*email.QueryResponse)
		if !ok || len(qResp.IDs) == 0 {
			break
		}
		gInv, err := findInvocation(resp, gCall, "Email/get")
		if err != nil {
			return classify(err)
		}
		gResp, ok := gInv.Args.(*email.GetResponse)
		if !ok || len(gResp.List) == 0 {
			break
		}

		updates := make(map[gojmap.ID]gojmap.Patch, len(gResp.List))
		for _, m := range gResp.List {
			if !m.MailboxIDs[mbID] {
				continue
			}
			patch := gojmap.Patch{
				"mailboxIds/" + escapePointerSegment(labelID): nil,
			}
			if len(m.MailboxIDs) <= 1 {
				if archiveID == "" {
					archiveID, err = p.ensureArchiveMailbox(ctx)
					if err != nil {
						return classify(err)
					}
				}
				patch["mailboxIds/"+escapePointerSegment(string(archiveID))] = true
			}
			updates[m.ID] = patch
		}
		if len(updates) == 0 {
			break
		}
		if err := p.applyEmailPatches(ctx, updates); err != nil {
			return classify(err)
		}
		if len(qResp.IDs) < emailFetchBatch {
			break
		}
	}

	req := &gojmap.Request{}
	callID := req.Invoke(&mailbox.Set{
		Account:               acctID,
		Destroy:               []gojmap.ID{mbID},
		OnDestroyRemoveEmails: false,
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return classify(err)
	}
	inv, err := findInvocation(resp, callID, "Mailbox/set")
	if err != nil {
		return classify(err)
	}
	if setResp, ok := inv.Args.(*mailbox.SetResponse); ok {
		if se, failed := setResp.NotDestroyed[mbID]; failed && se != nil && se.Type != "notFound" {
			return classify(&setErr{Method: "Mailbox/set", ID: labelID, Err: se})
		}
	}
	p.invalidateMailboxes()
	return nil
}

// ModifyLabels implements provider.LabelManager by adding/removing custom
// mailbox memberships on every non-draft message of threadIDs. Respects
// maxMailboxesPerEmail (multi-mailbox assignment when >1 or unlimited; move
// semantics when ==1) and preserves at least one mailbox per message.
func (p *Provider) ModifyLabels(ctx context.Context, threadIDs []string, add, remove []string) error {
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return classify(err)
	}
	for _, id := range append(append([]string(nil), add...), remove...) {
		if p.isSystemLabel(id, roles) {
			return errdefs.Wrap(errdefs.KindPermanent, fmt.Errorf("jmap: %q is a system mailbox and cannot be modified as a label", id))
		}
	}
	if len(threadIDs) == 0 || (len(add) == 0 && len(remove) == 0) {
		return nil
	}

	mailCap, err := p.client.MailCapability(ctx)
	if err != nil {
		return classify(err)
	}
	singleMailboxOnly := mailCap != nil && mailCap.MaxMailboxesPerEmail == 1
	if singleMailboxOnly && len(add) > 1 {
		return errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: server allows at most one mailbox per email (maxMailboxesPerEmail=1)"))
	}

	msgs, err := p.threadEmailStates(ctx, threadIDs)
	if err != nil {
		return classify(err)
	}

	var archiveID gojmap.ID
	updates := map[gojmap.ID]gojmap.Patch{}
	for _, m := range msgs {
		if m.Keywords["$draft"] {
			continue
		}
		if singleMailboxOnly && len(add) == 1 {
			target := gojmap.ID(add[0])
			if len(m.MailboxIDs) == 1 && m.MailboxIDs[target] {
				continue
			}
			updates[m.ID] = gojmap.Patch{
				"mailboxIds": map[gojmap.ID]bool{target: true},
			}
			continue
		}

		// Simulate resulting mailbox set to ensure we don't drop the last mailbox.
		remaining := make(map[gojmap.ID]bool, len(m.MailboxIDs)+len(add))
		for id, present := range m.MailboxIDs {
			if present {
				remaining[id] = true
			}
		}
		patch := gojmap.Patch{}
		for _, id := range add {
			gid := gojmap.ID(id)
			if !m.MailboxIDs[gid] {
				patch["mailboxIds/"+escapePointerSegment(id)] = true
			}
			remaining[gid] = true
		}
		for _, id := range remove {
			gid := gojmap.ID(id)
			if m.MailboxIDs[gid] {
				patch["mailboxIds/"+escapePointerSegment(id)] = nil
				delete(remaining, gid)
			}
		}
		if len(patch) == 0 {
			continue
		}
		if len(remaining) == 0 {
			if archiveID == "" {
				archiveID, err = p.ensureArchiveMailbox(ctx)
				if err != nil {
					return classify(err)
				}
			}
			patch["mailboxIds/"+escapePointerSegment(string(archiveID))] = true
		}
		updates[m.ID] = patch
	}
	return classify(p.applyEmailPatches(ctx, updates))
}

// LabelPage implements provider.LabelPager, returning one page of threads in
// the custom mailbox labelID, newest first, as backfill.
func (p *Provider) LabelPage(ctx context.Context, labelID, pageToken string) (provider.Changes, string, error) {
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return provider.Changes{}, pageToken, classify(err)
	}
	if p.isSystemLabel(labelID, roles) {
		return provider.Changes{}, pageToken, errdefs.Wrap(errdefs.KindPermanent, fmt.Errorf("jmap: %q is not a user label", labelID))
	}
	pos, err := decodePageCursor(p.accountID, pageToken)
	if err != nil {
		return provider.Changes{}, pageToken, errdefs.Wrap(errdefs.KindPermanent, err)
	}
	return p.fetchMailboxPage(ctx, &email.FilterCondition{InMailbox: gojmap.ID(labelID)}, pos, roles)
}
