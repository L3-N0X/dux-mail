package jmap

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	gojmap "git.sr.ht/~rockorager/go-jmap"
	"git.sr.ht/~rockorager/go-jmap/mail/email"
	"git.sr.ht/~rockorager/go-jmap/mail/thread"

	"github.com/arqueon/dux-mail/core/internal/mailtext"
	"github.com/arqueon/dux-mail/core/internal/provider"
)

const (
	// initialMailboxLimit bounds how many threads per monitored mailbox are
	// pulled during an initial full sync so huge mailboxes load promptly.
	initialMailboxLimit = 200
	queryBatchSize      = 50
	threadFetchBatch    = 25
	emailFetchBatch     = 50
	changesBatchSize    = 200
)

// syncCursor is the durable JMAP state persisted in Account.sync_cursor.
type syncCursor struct {
	Account     string `json:"account"`
	EmailState  string `json:"emailState"`
	ThreadState string `json:"threadState"`
}

// Sync performs either an initial full snapshot (when cursor is empty or
// invalid/expired) or an incremental delta using Email/changes + Thread/changes.
func (p *Provider) Sync(ctx context.Context, cursor string) (provider.Changes, string, error) {
	roles, err := p.resolveMailboxes(ctx, cursor == "")
	if err != nil {
		return provider.Changes{}, cursor, classify(err)
	}

	if cursor != "" {
		var cur syncCursor
		if err := json.Unmarshal([]byte(cursor), &cur); err == nil &&
			cur.Account == p.accountID &&
			cur.EmailState != "" &&
			cur.ThreadState != "" {
			changes, nextCursor, err := p.incrementalSync(ctx, cur, roles)
			if err == nil {
				return changes, nextCursor, nil
			}
			if !isCannotCalculateChanges(err) {
				return provider.Changes{}, cursor, classify(err)
			}
			// Server pruned old state; fall through to full resync.
		}
	}

	return p.fullSync(ctx, roles)
}

func (p *Provider) fullSync(ctx context.Context, roles mailboxRoles) (provider.Changes, string, error) {
	// Capture the current Email & Thread states before querying so any email
	// arriving concurrently during the snapshot is picked up on the next
	// incremental sync rather than silently skipped.
	emailState, threadState, err := p.fetchCurrentStates(ctx)
	if err != nil {
		return provider.Changes{}, "", classify(err)
	}

	var monitored []gojmap.ID
	monSeen := map[gojmap.ID]bool{}
	addMon := func(id gojmap.ID) {
		if id != "" && !monSeen[id] {
			monSeen[id] = true
			monitored = append(monitored, id)
		}
	}
	addMon(roles.Inbox)
	addMon(roles.Junk)
	for _, lbl := range p.monitoredLabels {
		addMon(gojmap.ID(strings.TrimSpace(lbl)))
	}

	seenThreads := map[string]bool{}
	var allThreadIDs []string
	for _, mbID := range monitored {
		var pos int64
		for len(allThreadIDs) < initialMailboxLimit*len(monitored) && pos < initialMailboxLimit {
			if err := ctx.Err(); err != nil {
				return provider.Changes{}, "", classify(err)
			}
			limit := uint64(min(queryBatchSize, initialMailboxLimit-int(pos)))
			tids, rawCount, err := p.queryThreads(ctx, &email.FilterCondition{InMailbox: mbID}, pos, limit)
			if err != nil {
				return provider.Changes{}, "", classify(err)
			}
			for _, tid := range tids {
				if !seenThreads[tid] {
					seenThreads[tid] = true
					allThreadIDs = append(allThreadIDs, tid)
				}
			}
			if rawCount < int(limit) {
				break
			}
			pos += int64(rawCount)
		}
	}

	deltas, _, _, err := p.fetchThreads(ctx, allThreadIDs, roles)
	if err != nil {
		return provider.Changes{}, "", classify(err)
	}

	snapshotIDs := make([]string, 0, len(deltas))
	for _, d := range deltas {
		snapshotIDs = append(snapshotIDs, d.ThreadID)
	}

	p.recordSyncedState(emailState, threadState)
	nextCursor, _ := json.Marshal(syncCursor{
		Account:     p.accountID,
		EmailState:  emailState,
		ThreadState: threadState,
	})
	return provider.Changes{
		FullResync:        true,
		Upserted:          deltas,
		SnapshotThreadIDs: snapshotIDs,
	}, string(nextCursor), nil
}

func (p *Provider) incrementalSync(ctx context.Context, cur syncCursor, roles mailboxRoles) (provider.Changes, string, error) {
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return provider.Changes{}, "", err
	}

	// 1. Pull Email/changes until caught up (catches new mail, keyword flips,
	//    and mailbox moves).
	emailState := cur.EmailState
	var changedEmailIDs []gojmap.ID
	emailSeen := map[gojmap.ID]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return provider.Changes{}, "", err
		}
		req := &gojmap.Request{}
		callID := req.Invoke(&email.Changes{
			Account:    acctID,
			SinceState: emailState,
			MaxChanges: changesBatchSize,
		})
		resp, err := p.client.Do(ctx, req)
		if err != nil {
			return provider.Changes{}, "", err
		}
		inv, err := findInvocation(resp, callID, "Email/changes")
		if err != nil {
			return provider.Changes{}, "", err
		}
		chResp, ok := inv.Args.(*email.ChangesResponse)
		if !ok {
			return provider.Changes{}, "", fmt.Errorf("jmap: unexpected Email/changes response type %T", inv.Args)
		}
		for _, id := range chResp.Created {
			if !emailSeen[id] {
				emailSeen[id] = true
				changedEmailIDs = append(changedEmailIDs, id)
			}
		}
		for _, id := range chResp.Updated {
			if !emailSeen[id] {
				emailSeen[id] = true
				changedEmailIDs = append(changedEmailIDs, id)
			}
		}
		if chResp.NewState == "" || chResp.NewState == emailState {
			break
		}
		emailState = chResp.NewState
		if !chResp.HasMoreChanges {
			break
		}
	}

	// 2. Pull Thread/changes until caught up (catches destroyed threads and
	//    threads whose email membership changed due to deletions).
	threadState := cur.ThreadState
	affectedThreads := map[string]bool{}
	var affectedList []string
	var removedThreads []string
	removedSeen := map[string]bool{}
	addThread := func(tid string) {
		if tid != "" && !affectedThreads[tid] {
			affectedThreads[tid] = true
			affectedList = append(affectedList, tid)
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return provider.Changes{}, "", err
		}
		req := &gojmap.Request{}
		callID := req.Invoke(&thread.Changes{
			Account:    acctID,
			SinceState: threadState,
			MaxChanges: changesBatchSize,
		})
		resp, err := p.client.Do(ctx, req)
		if err != nil {
			return provider.Changes{}, "", err
		}
		inv, err := findInvocation(resp, callID, "Thread/changes")
		if err != nil {
			return provider.Changes{}, "", err
		}
		chResp, ok := inv.Args.(*thread.ChangesResponse)
		if !ok {
			return provider.Changes{}, "", fmt.Errorf("jmap: unexpected Thread/changes response type %T", inv.Args)
		}
		for _, id := range chResp.Created {
			addThread(string(id))
		}
		for _, id := range chResp.Updated {
			addThread(string(id))
		}
		for _, id := range chResp.Destroyed {
			sid := string(id)
			if sid != "" && !removedSeen[sid] {
				removedSeen[sid] = true
				removedThreads = append(removedThreads, sid)
			}
		}
		if chResp.NewState == "" || chResp.NewState == threadState {
			break
		}
		threadState = chResp.NewState
		if !chResp.HasMoreChanges {
			break
		}
	}

	// 3. Resolve threadIds for any created/updated emails.
	for start := 0; start < len(changedEmailIDs); start += emailFetchBatch {
		end := min(start+emailFetchBatch, len(changedEmailIDs))
		req := &gojmap.Request{}
		callID := req.Invoke(&email.Get{
			Account:    acctID,
			IDs:        changedEmailIDs[start:end],
			Properties: []string{"id", "threadId"},
		})
		resp, err := p.client.Do(ctx, req)
		if err != nil {
			return provider.Changes{}, "", err
		}
		inv, err := findInvocation(resp, callID, "Email/get")
		if err != nil {
			return provider.Changes{}, "", err
		}
		getResp, ok := inv.Args.(*email.GetResponse)
		if !ok {
			return provider.Changes{}, "", fmt.Errorf("jmap: unexpected Email/get response type %T", inv.Args)
		}
		for _, m := range getResp.List {
			if m.ThreadID != "" && !removedSeen[string(m.ThreadID)] {
				addThread(string(m.ThreadID))
			}
		}
	}

	// Filter out any thread that was subsequently destroyed.
	filtered := make([]string, 0, len(affectedList))
	for _, tid := range affectedList {
		if !removedSeen[tid] {
			filtered = append(filtered, tid)
		}
	}

	// 4. Hydrate affected threads.
	deltas, missing, _, err := p.fetchThreads(ctx, filtered, roles)
	if err != nil {
		return provider.Changes{}, "", err
	}
	for _, tid := range missing {
		if !removedSeen[tid] {
			removedSeen[tid] = true
			removedThreads = append(removedThreads, tid)
		}
	}

	p.recordSyncedState(emailState, threadState)
	nextCursor, _ := json.Marshal(syncCursor{
		Account:     p.accountID,
		EmailState:  emailState,
		ThreadState: threadState,
	})
	return provider.Changes{
		FullResync:       false,
		Upserted:         deltas,
		RemovedThreadIDs: removedThreads,
	}, string(nextCursor), nil
}

// fetchCurrentStates asks the server for current Email and Thread states via
// empty-ID get calls (RFC 8620 Section 5.1).
func (p *Provider) fetchCurrentStates(ctx context.Context) (string, string, error) {
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return "", "", err
	}
	req := &gojmap.Request{}
	eCall := req.Invoke(&email.Get{
		Account:    acctID,
		IDs:        []gojmap.ID{},
		Properties: []string{"id"},
	})
	tCall := req.Invoke(&thread.Get{
		Account: acctID,
		IDs:     []gojmap.ID{},
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return "", "", err
	}
	eInv, err := findInvocation(resp, eCall, "Email/get")
	if err != nil {
		return "", "", err
	}
	tInv, err := findInvocation(resp, tCall, "Thread/get")
	if err != nil {
		return "", "", err
	}
	eResp, ok := eInv.Args.(*email.GetResponse)
	if !ok {
		return "", "", fmt.Errorf("jmap: unexpected Email/get response type %T", eInv.Args)
	}
	tResp, ok := tInv.Args.(*thread.GetResponse)
	if !ok {
		return "", "", fmt.Errorf("jmap: unexpected Thread/get response type %T", tInv.Args)
	}
	return eResp.State, tResp.State, nil
}

// queryThreads executes Email/query (collapsed by thread, newest first) and
// resolves each returned email ID to its threadId in a single round-trip via
// JMAP back-reference. Returns deduplicated thread IDs and the raw email count
// returned by Email/query (for offset pagination).
func (p *Provider) queryThreads(ctx context.Context, filter email.Filter, position int64, limit uint64) ([]string, int, error) {
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return nil, 0, err
	}
	req := &gojmap.Request{}
	qCall := req.Invoke(&email.Query{
		Account: acctID,
		Filter:  filter,
		Sort: []*email.SortComparator{
			{Property: "receivedAt", IsAscending: false},
		},
		Position:        position,
		Limit:           limit,
		CollapseThreads: true,
	})
	gCall := req.Invoke(&email.Get{
		Account:    acctID,
		Properties: []string{"id", "threadId"},
		ReferenceIDs: &gojmap.ResultReference{
			ResultOf: qCall,
			Name:     "Email/query",
			Path:     "/ids",
		},
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return nil, 0, err
	}
	qInv, err := findInvocation(resp, qCall, "Email/query")
	if err != nil {
		return nil, 0, err
	}
	qResp, ok := qInv.Args.(*email.QueryResponse)
	if !ok {
		return nil, 0, fmt.Errorf("jmap: unexpected Email/query response type %T", qInv.Args)
	}
	if len(qResp.IDs) == 0 {
		return nil, 0, nil
	}
	gInv, err := findInvocation(resp, gCall, "Email/get")
	if err != nil {
		return nil, 0, err
	}
	gResp, ok := gInv.Args.(*email.GetResponse)
	if !ok {
		return nil, 0, fmt.Errorf("jmap: unexpected Email/get response type %T", gInv.Args)
	}

	byID := make(map[gojmap.ID]gojmap.ID, len(gResp.List))
	for _, m := range gResp.List {
		byID[m.ID] = m.ThreadID
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(qResp.IDs))
	for _, eid := range qResp.IDs {
		tid := string(byID[eid])
		if tid != "" && !seen[tid] {
			seen[tid] = true
			out = append(out, tid)
		}
	}
	return out, len(qResp.IDs), nil
}

// fetchThreads downloads full Thread and Email objects for threadIDs and
// converts them into provider.ThreadDelta values. Threads that no longer exist
// (or contain only drafts) are returned in missing.
func (p *Provider) fetchThreads(ctx context.Context, threadIDs []string, roles mailboxRoles) (deltas []provider.ThreadDelta, missing []string, threadState string, err error) {
	if len(threadIDs) == 0 {
		return nil, nil, "", nil
	}
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return nil, nil, "", err
	}

	maxBodyBytes := uint64(max(256*1024, p.bodyCap*8))

	for start := 0; start < len(threadIDs); start += threadFetchBatch {
		if err := ctx.Err(); err != nil {
			return nil, nil, "", err
		}
		end := min(start+threadFetchBatch, len(threadIDs))
		batchIDs := make([]gojmap.ID, 0, end-start)
		for _, id := range threadIDs[start:end] {
			batchIDs = append(batchIDs, gojmap.ID(id))
		}

		// Step A: Thread/get for this batch.
		tReq := &gojmap.Request{}
		tCall := tReq.Invoke(&thread.Get{
			Account: acctID,
			IDs:     batchIDs,
		})
		tResp, err := p.client.Do(ctx, tReq)
		if err != nil {
			return nil, nil, "", err
		}
		tInv, err := findInvocation(tResp, tCall, "Thread/get")
		if err != nil {
			return nil, nil, "", err
		}
		thGet, ok := tInv.Args.(*thread.GetResponse)
		if !ok {
			return nil, nil, "", fmt.Errorf("jmap: unexpected Thread/get response type %T", tInv.Args)
		}
		threadState = thGet.State
		for _, nf := range thGet.NotFound {
			missing = append(missing, string(nf))
		}

		// Collect all unique email IDs across this batch of threads.
		var emailIDs []gojmap.ID
		eSeen := map[gojmap.ID]bool{}
		for _, th := range thGet.List {
			for _, eid := range th.EmailIDs {
				if !eSeen[eid] {
					eSeen[eid] = true
					emailIDs = append(emailIDs, eid)
				}
			}
		}

		// Step B: Email/get in chunks for full message bodies & metadata.
		emailsByID := make(map[gojmap.ID]*email.Email, len(emailIDs))
		for eStart := 0; eStart < len(emailIDs); eStart += emailFetchBatch {
			if err := ctx.Err(); err != nil {
				return nil, nil, "", err
			}
			eEnd := min(eStart+emailFetchBatch, len(emailIDs))
			eReq := &gojmap.Request{}
			eCall := eReq.Invoke(&email.Get{
				Account: acctID,
				IDs:     emailIDs[eStart:eEnd],
				Properties: []string{
					"id", "blobId", "threadId", "mailboxIds", "keywords",
					"receivedAt", "sentAt", "messageId", "inReplyTo", "references",
					"from", "to", "cc", "replyTo", "subject", "preview",
					"textBody", "htmlBody", "bodyValues", "attachments", "hasAttachment",
				},
				BodyProperties: []string{
					"partId", "blobId", "size", "name", "type", "disposition", "cid",
				},
				FetchTextBodyValues: true,
				FetchHTMLBodyValues: true,
				MaxBodyValueBytes:   maxBodyBytes,
			})
			eResp, err := p.client.Do(ctx, eReq)
			if err != nil {
				return nil, nil, "", err
			}
			eInv, err := findInvocation(eResp, eCall, "Email/get")
			if err != nil {
				return nil, nil, "", err
			}
			emGet, ok := eInv.Args.(*email.GetResponse)
			if !ok {
				return nil, nil, "", fmt.Errorf("jmap: unexpected Email/get response type %T", eInv.Args)
			}
			for _, m := range emGet.List {
				emailsByID[m.ID] = m
			}
		}

		// Step C: Assemble ThreadDeltas.
		for _, th := range thGet.List {
			msgs := make([]*email.Email, 0, len(th.EmailIDs))
			for _, eid := range th.EmailIDs {
				if m, ok := emailsByID[eid]; ok {
					msgs = append(msgs, m)
				}
			}
			delta := p.threadDelta(string(th.ID), msgs, roles)
			if delta.MessageCount == 0 {
				missing = append(missing, string(th.ID))
				continue
			}
			deltas = append(deltas, delta)
		}
	}
	return deltas, missing, threadState, nil
}

func (p *Provider) threadDelta(threadID string, msgs []*email.Email, roles mailboxRoles) provider.ThreadDelta {
	d := provider.ThreadDelta{ThreadID: threadID}
	fromSeen := map[string]bool{}
	labelSeen := map[string]bool{}
	var newest *email.Email
	var newestDate int64

	for _, m := range msgs {
		// Drop unsent drafts per provider.MessageDelta contract.
		if m.Keywords["$draft"] {
			continue
		}
		if !m.Keywords["$seen"] {
			d.Unread = true
		}
		if m.Keywords["$flagged"] {
			d.Starred = true
		}
		if roles.Inbox != "" && m.MailboxIDs[roles.Inbox] {
			d.InInbox = true
		}
		if roles.Junk != "" && m.MailboxIDs[roles.Junk] && !labelSeen["SPAM"] {
			labelSeen["SPAM"] = true
			d.Labels = append(d.Labels, "SPAM")
		}
		if roles.Trash != "" && m.MailboxIDs[roles.Trash] && !labelSeen["TRASH"] {
			labelSeen["TRASH"] = true
			d.Labels = append(d.Labels, "TRASH")
		}
		for mbID, present := range m.MailboxIDs {
			if !present || roles.SystemIDs[mbID] {
				continue
			}
			sid := string(mbID)
			if !labelSeen[sid] {
				labelSeen[sid] = true
				d.Labels = append(d.Labels, sid)
			}
		}

		md := p.messageDelta(m, roles)
		if md.From != "" && !fromSeen[md.From] {
			fromSeen[md.From] = true
			d.Participants = append(d.Participants, md.From)
		}
		if newest == nil || md.Date >= newestDate {
			newest = m
			newestDate = md.Date
		}
		d.Messages = append(d.Messages, md)
	}

	d.MessageCount = len(d.Messages)
	if newest != nil {
		d.Subject = newest.Subject
		d.Snippet = strings.TrimSpace(newest.Preview)
		d.LastMessage = newestDate
	}
	return d
}

func (p *Provider) messageDelta(m *email.Email, roles mailboxRoles) provider.MessageDelta {
	var ts int64
	if m.ReceivedAt != nil {
		ts = m.ReceivedAt.Unix()
	} else if m.SentAt != nil {
		ts = m.SentAt.Unix()
	}

	var from string
	if len(m.From) > 0 {
		from = formatAddress(m.From[0])
	}

	var rfcID string
	if len(m.MessageID) > 0 {
		rfcID = strings.Trim(strings.TrimSpace(m.MessageID[0]), "<>")
	}

	body := p.extractBody(m)

	var atts []provider.AttachmentMeta
	for _, part := range m.Attachments {
		if part == nil {
			continue
		}
		// Skip unnamed inline CID images (HTML embedded signatures/trackers).
		if strings.EqualFold(part.Disposition, "inline") && part.CID != "" && strings.TrimSpace(part.Name) == "" {
			continue
		}
		name := strings.TrimSpace(part.Name)
		if name == "" {
			name = "attachment"
		}
		atts = append(atts, provider.AttachmentMeta{
			AttachmentID: string(part.BlobID),
			Filename:     name,
			MimeType:     part.Type,
			Size:         int64(part.Size),
		})
	}

	replyHeaders := map[string]string{}
	if m.Subject != "" {
		replyHeaders[provider.HeaderSubject] = m.Subject
	}
	if len(m.References) > 0 {
		refs := make([]string, 0, len(m.References))
		for _, r := range m.References {
			r = strings.Trim(strings.TrimSpace(r), "<>")
			if r != "" {
				refs = append(refs, "<"+r+">")
			}
		}
		if len(refs) > 0 {
			replyHeaders[provider.HeaderReferences] = strings.Join(refs, " ")
		}
	}
	if len(m.ReplyTo) > 0 {
		if rt := formatAddress(m.ReplyTo[0]); rt != "" {
			replyHeaders[provider.HeaderReplyTo] = rt
		}
	}
	if len(replyHeaders) == 0 {
		replyHeaders = nil
	}

	return provider.MessageDelta{
		MessageID:       string(m.ID),
		RFC822MessageID: rfcID,
		IsSent:          roles.Sent != "" && m.MailboxIDs[roles.Sent],
		From:            from,
		To:              formatAddresses(m.To),
		Cc:              formatAddresses(m.CC),
		Date:            ts,
		Snippet:         strings.TrimSpace(m.Preview),
		BodyText:        body,
		Attachments:     atts,
		ReplyHeaders:    replyHeaders,
	}
}

func (p *Provider) extractBody(m *email.Email) string {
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
	body := mailtext.ExtractPreferredBody(strings.Join(htmlParts, "\n"), strings.Join(plainParts, "\n"))
	if body == "" && m.Preview != "" {
		body = mailtext.CleanText(m.Preview)
	}
	return mailtext.TruncateAtRune(body, p.bodyCap)
}
