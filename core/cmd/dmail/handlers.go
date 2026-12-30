package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/arqueon/dux-mail/core/api/server"
	"github.com/arqueon/dux-mail/core/ent/thread"
	"github.com/arqueon/dux-mail/core/internal/contacts"
	"github.com/arqueon/dux-mail/core/internal/drafts"
	"github.com/arqueon/dux-mail/core/internal/ipc"
	"github.com/arqueon/dux-mail/core/internal/mailmime"
	"github.com/arqueon/dux-mail/core/internal/paths"
	"github.com/arqueon/dux-mail/core/internal/provider"
	"github.com/arqueon/dux-mail/core/internal/provider/gmail"
	dsync "github.com/arqueon/dux-mail/core/internal/sync"
	"github.com/arqueon/dux-mail/core/models"
	"github.com/arqueon/dux-mail/core/repo"
)

func parseUUID(s string) (uuid.UUID, error) { return uuid.Parse(s) }

// registerIPC wires every daemon-side method. Mutations flow through the
// queue; reads go through repo.
func (d *daemon) registerIPC(srv *ipc.Server) {
	deps := server.Deps{Repo: d.repo, Version: Version, Commit: Commit, BuildTime: BuildTime, DND: d.dnd.Load, APIUsage: gmail.UsageSnapshot}

	srv.Register("accounts.list", func(ctx context.Context, _ map[string]any) (any, error) {
		return d.accountViews(ctx)
	})

	srv.Register("accounts.identities", func(ctx context.Context, p map[string]any) (any, error) {
		accountStr, _ := p["account"].(string)
		accountID, err := uuid.Parse(accountStr)
		if err != nil {
			return nil, fmt.Errorf("bad account id")
		}
		if d.registry != nil {
			if prov, ok := d.registry.Provider(accountID); ok {
				if lister, ok := prov.(provider.IdentityLister); ok {
					list, err := lister.ListIdentities(ctx)
					if err == nil && len(list) > 0 {
						return list, nil
					}
				}
			}
		}
		acct, err := d.db.Account.Get(ctx, accountID)
		if err != nil {
			return nil, err
		}
		return []provider.Identity{{
			Email:     acct.Email,
			IsDefault: true,
		}}, nil
	})
	d.registerLabelIPC(srv)

	srv.Register("threads.list", func(ctx context.Context, p map[string]any) (any, error) {
		d.touchActivity()
		f := repo.ThreadFilter{}
		f.UnreadOnly, _ = p["unread"].(bool)
		f.Starred, _ = p["starred"].(bool)
		f.InboxOnly, _ = p["inbox"].(bool)
		f.WithFolderUnread, _ = p["folderUnread"].(bool)
		f.ArchivedOnly, _ = p["archived"].(bool)
		f.SentOnly, _ = p["sent"].(bool)
		f.SnoozedOnly, _ = p["snoozed"].(bool)
		f.Label, _ = p["label"].(string)
		f.LabelName, _ = p["labelName"].(string)
		f.Query, _ = p["query"].(string)
		if f.SnoozedOnly {
			// Snoozed threads are archived locally until their wake timer fires.
			f.InboxOnly = false
		}
		if f.Query != "" {
			// A search sweeps the whole cache, not just the inbox.
			f.InboxOnly = false
		}
		if f.Label != "" {
			// Labeled views (e.g. spam) live outside the inbox.
			f.InboxOnly = false
		}
		if f.LabelName != "" {
			f.InboxOnly = false
		}
		if f.Label == "SPAM" {
			// Mixed threads (one spam message, thread still in the
			// inbox) are inbox mail, not spam to review.
			f.ExcludeInbox = true
		}
		if limit, ok := p["limit"].(float64); ok {
			f.Limit = int(limit)
		}
		if offset, ok := p["offset"].(float64); ok && offset > 0 {
			f.Offset = int(offset)
		}
		if s, ok := p["account"].(string); ok && s != "" {
			id, err := uuid.Parse(s)
			if err != nil {
				return nil, fmt.Errorf("bad account id")
			}
			f.AccountID = &id
		}
		return d.repo.ListThreads(ctx, f)
	})

	srv.Register("threads.get", func(ctx context.Context, p map[string]any) (any, error) {
		d.touchActivity()
		id, err := intParam(p, "id")
		if err != nil {
			return nil, err
		}
		return d.repo.GetThread(ctx, id)
	})

	// threads.previewOpened drives the mark-read-on-preview hook.
	srv.Register("threads.previewOpened", func(ctx context.Context, p map[string]any) (any, error) {
		d.touchActivity()
		if !d.settings.Get().MarkReadOnPreview {
			return "ok", nil
		}
		accountID, ptids, err := d.resolveThreads(ctx, p)
		if err != nil {
			return nil, err
		}
		return "ok", d.queue.Enqueue(ctx, dsync.Op{AccountID: accountID, Type: dsync.OpMarkRead, ThreadIDs: ptids})
	})

	for method, opType := range map[string]dsync.OpType{
		"ops.markRead":   dsync.OpMarkRead,
		"ops.markUnread": dsync.OpMarkUnread,
		"ops.star":       dsync.OpStar,
		"ops.unstar":     dsync.OpUnstar,
		"ops.archive":    dsync.OpArchive,
		"ops.unarchive":  dsync.OpUnarchive,
		"ops.unsnooze":   dsync.OpSnoozeWake,
		"ops.trash":      dsync.OpTrash,
		"ops.unspam":     dsync.OpUnspam,
		"ops.spam":       dsync.OpSpam,
	} {
		srv.Register(method, d.simpleOpHandler(opType))
	}

	srv.Register("ops.snooze", func(ctx context.Context, p map[string]any) (any, error) {
		d.touchActivity()
		until, err := timeParam(p, "until")
		if err != nil {
			return nil, err
		}
		return "ok", d.enqueueThreadOp(ctx, p, dsync.OpSnooze, dsync.OpPayload{Snooze: &dsync.SnoozePayload{Until: until, MarkUnread: true}})
	})

	// ops.snoozePreset snoozes using the configured preset (settings
	// snoozePreset/snoozeMinutes) — the time math stays server-side so
	// bar widgets don't reimplement it.
	srv.Register("ops.snoozePreset", func(ctx context.Context, p map[string]any) (any, error) {
		d.touchActivity()
		return "ok", d.enqueueThreadOp(ctx, p, dsync.OpSnooze, dsync.OpPayload{Snooze: &dsync.SnoozePayload{Until: d.settings.Get().SnoozeUntil(time.Now()), MarkUnread: true}})
	})

	srv.Register("ops.reply", func(ctx context.Context, p map[string]any) (any, error) {
		d.touchActivity()
		id, err := intParam(p, "id")
		if err != nil {
			return nil, err
		}
		body, _ := p["body"].(string)
		htmlBody, _ := p["htmlBody"].(string)
		format, _ := p["format"].(string)
		provAtts, viewAtts := parseAttachments(p["attachments"])
		if body == "" && htmlBody == "" && len(provAtts) == 0 {
			return nil, fmt.Errorf("empty reply body")
		}
		replyAll, _ := p["replyAll"].(bool)
		draftID, _ := p["draftId"].(string)
		fromAddr, _ := p["from"].(string)
		identityID, _ := p["identityId"].(string)

		detail, err := d.repo.GetThread(ctx, id)
		if err != nil {
			return nil, err
		}
		if len(detail.Messages) == 0 {
			return nil, fmt.Errorf("thread has no messages to reply to")
		}
		last := detail.Messages[len(detail.Messages)-1]
		accountID, err := uuid.Parse(detail.AccountID)
		if err != nil {
			return nil, err
		}
		if len(provAtts) > 0 {
			provAtts, _, err = d.hydrateOutgoingAttachments(ctx, accountID, draftID, provAtts, viewAtts)
			if err != nil {
				return nil, err
			}
		}
		err = d.queue.Enqueue(ctx, dsync.Op{
			AccountID: accountID, Type: dsync.OpSendReply,
			ThreadIDs: []string{detail.ProviderThreadID},
			Payload: dsync.OpPayload{Reply: &provider.ReplyDraft{
				InReplyToMessageID: last.ProviderMessageID,
				From:               strings.TrimSpace(fromAddr),
				IdentityID:         strings.TrimSpace(identityID),
				Body:               body,
				HTMLBody:           htmlBody,
				Format:             format,
				ReplyAll:           replyAll,
				Attachments:        provAtts,
			}},
		})
		if err != nil {
			return nil, err
		}
		if draftID != "" {
			d.removeDraftByID(ctx, draftID)
		}
		return "ok", nil
	})

	srv.Register("ops.compose", func(ctx context.Context, p map[string]any) (any, error) {
		d.touchActivity()
		accountStr, _ := p["account"].(string)
		accountID, err := uuid.Parse(accountStr)
		if err != nil {
			return nil, fmt.Errorf("bad account id")
		}
		draft := provider.ComposeDraft{}
		draft.From, _ = p["from"].(string)
		draft.From = strings.TrimSpace(draft.From)
		draft.IdentityID, _ = p["identityId"].(string)
		draft.IdentityID = strings.TrimSpace(draft.IdentityID)
		draft.Subject, _ = p["subject"].(string)
		draft.Body, _ = p["body"].(string)
		draft.HTMLBody, _ = p["htmlBody"].(string)
		draft.Format, _ = p["format"].(string)
		draft.To = parseStringSlice(p["to"])
		draft.Cc = parseStringSlice(p["cc"])
		draft.Bcc = parseStringSlice(p["bcc"])
		provAtts, viewAtts := parseAttachments(p["attachments"])
		draftID, _ := p["draftId"].(string)
		if len(draft.To) == 0 && len(draft.Cc) == 0 && len(draft.Bcc) == 0 {
			return nil, fmt.Errorf("no recipients")
		}
		if len(provAtts) > 0 {
			provAtts, _, err = d.hydrateOutgoingAttachments(ctx, accountID, draftID, provAtts, viewAtts)
			if err != nil {
				return nil, err
			}
		}
		draft.Attachments = provAtts
		if err := d.queue.Enqueue(ctx, dsync.Op{
			AccountID: accountID, Type: dsync.OpCompose,
			Payload: dsync.OpPayload{Compose: &draft},
		}); err != nil {
			return nil, err
		}
		if draftID != "" {
			d.removeDraftByID(ctx, draftID)
		}
		return "ok", nil
	})

	srv.Register("drafts.list", func(ctx context.Context, p map[string]any) (any, error) {
		accountStr, _ := p["account"].(string)
		query, _ := p["query"].(string)
		if remote, _ := p["remote"].(bool); remote {
			d.syncRemoteDrafts(ctx, accountStr)
		}
		return d.draftsStore().List(accountStr, query), nil
	})

	srv.Register("drafts.save", func(ctx context.Context, p map[string]any) (any, error) {
		accountStr, _ := p["account"].(string)
		if accountStr == "" {
			accounts, err := d.repo.Accounts(ctx)
			if err == nil && len(accounts) > 0 {
				accountStr = accounts[0].ID
			}
		}
		if accountStr == "" {
			return nil, fmt.Errorf("missing account for draft")
		}
		id, _ := p["id"].(string)
		subject, _ := p["subject"].(string)
		body, _ := p["body"].(string)
		htmlBody, _ := p["htmlBody"].(string)
		format, _ := p["format"].(string)
		to := parseStringSlice(p["to"])
		cc := parseStringSlice(p["cc"])
		bcc := parseStringSlice(p["bcc"])
		provAtts, viewAtts := parseAttachments(p["attachments"])
		threadID, _ := intParam(p, "threadId")
		inReplyTo, _ := p["inReplyTo"].(string)
		providerThreadID, _ := p["providerThreadId"].(string)
		fromAddr, hasFrom := p["from"].(string)
		fromAddr = strings.TrimSpace(fromAddr)
		identityID, hasIdentity := p["identityId"].(string)
		identityID = strings.TrimSpace(identityID)

		store := d.draftsStore()
		var providerDraftID, providerMessageID string
		if id != "" {
			if existing, ok := store.Get(id); ok {
				providerDraftID = existing.ProviderDraftID
				providerMessageID = existing.ProviderMessageID
				if providerThreadID == "" {
					providerThreadID = existing.ProviderThreadID
				}
				if inReplyTo == "" {
					inReplyTo = existing.InReplyTo
				}
				if threadID == 0 {
					threadID = existing.ThreadID
				}
				if format == "" {
					if _, hasFmt := p["format"]; !hasFmt {
						format = existing.Format
					}
				}
				// Callers that don't know about identities (MCP, older
				// shells) keep whatever sender the draft already had.
				if !hasFrom && !hasIdentity {
					fromAddr = existing.From
					identityID = existing.IdentityID
				}
			}
		}
		if threadID > 0 && (providerThreadID == "" || inReplyTo == "") {
			if detail, err := d.repo.GetThread(ctx, threadID); err == nil {
				providerThreadID = detail.ProviderThreadID
				if len(detail.Messages) > 0 && inReplyTo == "" {
					inReplyTo = detail.Messages[len(detail.Messages)-1].ProviderMessageID
				}
			}
		}

		if acctUUID, err := parseUUID(accountStr); err == nil && len(provAtts) > 0 {
			provAtts, viewAtts, err = d.hydrateOutgoingAttachments(ctx, acctUUID, id, provAtts, viewAtts)
			if err != nil {
				return nil, err
			}
		}

		// Sync with remote provider when available (non-fatal if offline).
		if acctUUID, err := parseUUID(accountStr); err == nil && d.registry != nil {
			if prov, ok := d.registry.Provider(acctUUID); ok {
				if dm, ok := prov.(provider.DraftManager); ok {
					if rItem, err := dm.SaveDraft(ctx, provider.DraftSave{
						ProviderDraftID:  providerDraftID,
						ProviderThreadID: providerThreadID,
						InReplyTo:        inReplyTo,
						From:             fromAddr,
						IdentityID:       identityID,
						To:               to,
						Cc:               cc,
						Bcc:              bcc,
						Subject:          subject,
						Body:             body,
						HTMLBody:         htmlBody,
						Format:           format,
						Attachments:      provAtts,
					}); err == nil && rItem.ProviderDraftID != "" {
						providerDraftID = rItem.ProviderDraftID
						if rItem.ProviderThreadID != "" {
							providerThreadID = rItem.ProviderThreadID
						}
						if rItem.ProviderMessageID != "" {
							if rItem.ProviderMessageID != providerMessageID {
								for i := range viewAtts {
									viewAtts[i].MessageID = rItem.ProviderMessageID
									viewAtts[i].AttachmentID = ""
								}
							}
							providerMessageID = rItem.ProviderMessageID
						}
					}
				}
			}
		}

		saved, err := store.Save(models.DraftView{
			ID:                id,
			AccountID:         accountStr,
			ProviderDraftID:   providerDraftID,
			ProviderMessageID: providerMessageID,
			ProviderThreadID:  providerThreadID,
			ThreadID:          threadID,
			InReplyTo:         inReplyTo,
			From:              fromAddr,
			IdentityID:        identityID,
			To:                to,
			Cc:                cc,
			Bcc:               bcc,
			Subject:           subject,
			Body:              body,
			HTMLBody:          htmlBody,
			Format:            format,
			UpdatedAt:         time.Now().UTC(),
			Attachments:       viewAtts,
		})
		if err != nil {
			return nil, err
		}
		d.bus.Publish("drafts.changed", map[string]any{"accountId": accountStr, "id": saved.ID})
		return saved, nil
	})

	srv.Register("drafts.delete", func(ctx context.Context, p map[string]any) (any, error) {
		id, _ := p["id"].(string)
		if id == "" {
			return nil, fmt.Errorf("missing draft id")
		}
		d.removeDraftByID(ctx, id)
		return "ok", nil
	})

	srv.Register("ui.editDraft", func(ctx context.Context, p map[string]any) (any, error) {
		id, _ := p["id"].(string)
		if id == "" {
			return nil, fmt.Errorf("missing draft id")
		}
		d.ensureUIVisible()
		d.bus.Publish("ui.editDraft", map[string]any{"id": id})
		return "ok", nil
	})

	srv.Register("ui.openUrl", func(ctx context.Context, p map[string]any) (any, error) {
		rawURL, _ := p["url"].(string)
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			return nil, fmt.Errorf("empty url")
		}
		parsed, err := url.Parse(rawURL)
		if err != nil {
			return nil, fmt.Errorf("invalid url")
		}
		scheme := strings.ToLower(parsed.Scheme)
		if scheme == "mailto" {
			intent, err := parseMailtoURI(rawURL)
			if err != nil {
				return nil, err
			}
			d.touchActivity()
			d.ensureUIVisible()
			d.bus.Publish("ui.compose", intent.composePayload())
			return "ok", nil
		}
		if scheme != "http" && scheme != "https" {
			return nil, fmt.Errorf("unsupported url scheme %q", scheme)
		}
		_ = exec.Command("xdg-open", rawURL).Start()
		return "ok", nil
	})

	srv.Register("fs.list", func(ctx context.Context, p map[string]any) (any, error) {
		dirPath, _ := p["path"].(string)
		showHidden, _ := p["showHidden"].(bool)
		return listDirectory(dirPath, showHidden)
	})

	srv.Register("attachments.fetch", func(ctx context.Context, p map[string]any) (any, error) {
		att, err := d.fetchAttachmentDetails(ctx, p)
		if err != nil {
			return nil, err
		}
		return att, nil
	})

	srv.Register("attachments.open", func(ctx context.Context, p map[string]any) (any, error) {
		cachedPath, _, err := d.ensureAttachmentCached(ctx, p)
		if err != nil {
			return nil, err
		}
		if err := exec.Command("xdg-open", cachedPath).Start(); err != nil {
			return nil, fmt.Errorf("xdg-open failed: %w", err)
		}
		return map[string]any{"path": cachedPath}, nil
	})

	srv.Register("attachments.saveAs", func(ctx context.Context, p map[string]any) (any, error) {
		cachedPath, cleanName, err := d.ensureAttachmentCached(ctx, p)
		if err != nil {
			return nil, err
		}
		destDir, _ := p["destDir"].(string)
		destDir = expandUserDir(destDir)
		if destDir == "" {
			return nil, fmt.Errorf("destination directory is required")
		}
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			return nil, err
		}
		destName, _ := p["destName"].(string)
		if strings.TrimSpace(destName) != "" {
			cleanName = sanitizeAttachmentFilename(destName)
		}
		outPath := uniqueDestPath(destDir, cleanName)
		raw, err := os.ReadFile(cachedPath)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(outPath, raw, 0o600); err != nil {
			return nil, err
		}
		return map[string]any{"path": outPath}, nil
	})

	// ops.forward sends the thread's latest message to new recipients as a
	// fresh compose (not threaded): "Fwd:" subject, an optional note, then
	// the quoted original. Plain text only — attachments stay in the
	// webmail, same as reply.
	srv.Register("ops.forward", func(ctx context.Context, p map[string]any) (any, error) {
		d.touchActivity()
		id, err := intParam(p, "id")
		if err != nil {
			return nil, err
		}
		var to []string
		if arr, ok := p["to"].([]any); ok {
			for _, t := range arr {
				if s, ok := t.(string); ok && strings.TrimSpace(s) != "" {
					to = append(to, strings.TrimSpace(s))
				}
			}
		}
		if len(to) == 0 {
			return nil, fmt.Errorf("no recipients")
		}
		note, _ := p["body"].(string)
		noteHTML, _ := p["htmlBody"].(string)
		format, _ := p["format"].(string)

		detail, err := d.repo.GetThread(ctx, id)
		if err != nil {
			return nil, err
		}
		if len(detail.Messages) == 0 {
			return nil, fmt.Errorf("thread has no messages to forward")
		}
		last := detail.Messages[len(detail.Messages)-1]
		accountID, err := uuid.Parse(detail.AccountID)
		if err != nil {
			return nil, err
		}

		subject := detail.Subject
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(subject)), "fwd:") {
			subject = "Fwd: " + subject
		}
		var b strings.Builder
		if strings.TrimSpace(note) != "" {
			b.WriteString(note)
			b.WriteString("\n\n")
		}
		b.WriteString("---------- Forwarded message ----------\n")
		b.WriteString("From: " + last.From + "\n")
		b.WriteString("Date: " + last.Date.Format("Mon, 2 Jan 2006 15:04") + "\n")
		b.WriteString("Subject: " + detail.Subject + "\n")
		if len(last.To) > 0 {
			b.WriteString("To: " + strings.Join(last.To, ", ") + "\n")
		}
		b.WriteString("\n")
		b.WriteString(last.BodyText)

		var fullHTML string
		fmtLower := strings.ToLower(strings.TrimSpace(format))
		if strings.TrimSpace(noteHTML) != "" || (fmtLower != "plain" && (fmtLower == "markdown" || fmtLower == "html" || mailmime.HasMarkdownFormatting(note))) {
			var hb strings.Builder
			if strings.TrimSpace(noteHTML) != "" {
				hb.WriteString(noteHTML)
			} else if fmtLower == "html" {
				hb.WriteString(note)
			} else if strings.TrimSpace(note) != "" {
				hb.WriteString(mailmime.RenderMarkdownHTML(note))
			}
			hb.WriteString(`<hr style="border:none;border-top:1px solid #d0d7de;margin:16px 0;">`)
			hb.WriteString(`<div style="color:#57606a;font-size:13px;">`)
			hb.WriteString("<strong>Forwarded message</strong><br>")
			hb.WriteString("From: " + html.EscapeString(last.From) + "<br>")
			hb.WriteString("Date: " + html.EscapeString(last.Date.Format("Mon, 2 Jan 2006 15:04")) + "<br>")
			hb.WriteString("Subject: " + html.EscapeString(detail.Subject) + "<br>")
			if len(last.To) > 0 {
				hb.WriteString("To: " + html.EscapeString(strings.Join(last.To, ", ")) + "<br>")
			}
			hb.WriteString("</div>")
			hb.WriteString(`<blockquote style="margin:10px 0;padding:4px 12px;border-left:3px solid #d0d7de;">`)
			hb.WriteString(mailmime.RenderMarkdownHTML(last.BodyText))
			hb.WriteString(`</blockquote>`)
			fullHTML = hb.String()
		}

		draft := provider.ComposeDraft{To: to, Subject: subject, Body: b.String(), HTMLBody: fullHTML, Format: format}
		return "ok", d.queue.Enqueue(ctx, dsync.Op{
			AccountID: accountID, Type: dsync.OpCompose,
			Payload: dsync.OpPayload{Compose: &draft},
		})
	})

	srv.Register("dnd.on", func(ctx context.Context, _ map[string]any) (any, error) {
		d.dnd.Store(true)
		d.bus.Publish("dnd.changed", map[string]any{"enabled": true})
		return "on", nil
	})
	srv.Register("dnd.off", func(ctx context.Context, _ map[string]any) (any, error) {
		d.dnd.Store(false)
		d.bus.Publish("dnd.changed", map[string]any{"enabled": false})
		return "off", nil
	})
	srv.Register("dnd.status", func(ctx context.Context, _ map[string]any) (any, error) {
		return map[string]bool{"enabled": d.dnd.Load()}, nil
	})

	srv.Register("ui.show", func(ctx context.Context, _ map[string]any) (any, error) {
		d.touchActivity()
		if !d.ensureUIVisible() {
			d.bus.Publish("ui.show", nil)
		}
		return "ok", nil
	})
	srv.Register("ui.toggle", func(ctx context.Context, _ map[string]any) (any, error) {
		d.touchActivity()
		if !d.ensureUIVisible() {
			d.bus.Publish("ui.toggle", nil)
		}
		return "ok", nil
	})
	// ui.compose shows the window with the compose modal open (bar
	// widgets and scripts: `dmail ipc` or the plugin popout), optionally
	// pre-filled from a mailto URI or explicit draft fields.
	srv.Register("ui.compose", func(ctx context.Context, p map[string]any) (any, error) {
		payload, err := extractComposePayload(p)
		if err != nil {
			return nil, err
		}
		d.touchActivity()
		d.ensureUIVisible()
		d.bus.Publish("ui.compose", payload)
		return "ok", nil
	})
	// ui.showThread shows the window focused on one thread (local id). The
	// optional reply intent opens the existing quick-reply composer; older
	// daemons ignore that extra parameter and still open the thread safely.
	srv.Register("ui.showThread", func(ctx context.Context, p map[string]any) (any, error) {
		d.touchActivity()
		id, err := intParam(p, "id")
		if err != nil {
			return nil, err
		}
		d.ensureUIVisible()
		topic := "ui.showThread"
		if reply, _ := p["reply"].(bool); reply {
			topic = "ui.replyThread"
		}
		d.bus.Publish(topic, map[string]any{"id": id})
		return "ok", nil
	})
	// threads.searchRemote sweeps the FULL mailbox history server-side
	// (providers implementing RemoteSearcher, i.e. Gmail) and ingests the
	// results as cache backfill — old threads become previewable and
	// triageable locally, with notifications suppressed.
	srv.Register("threads.searchRemote", d.searchRemote)
	srv.Register("threads.fetchArchived", d.fetchArchived)
	srv.Register("threads.fetchSent", d.fetchSent)

	// ui.openSearch continues a local search in the account's webmail
	// (full history lives there; the local cache only spans retention).
	srv.Register("ui.openSearch", func(ctx context.Context, p map[string]any) (any, error) {
		query, _ := p["query"].(string)
		if strings.TrimSpace(query) == "" {
			return nil, fmt.Errorf("empty query")
		}
		accounts, err := d.repo.Accounts(ctx)
		if err != nil {
			return nil, err
		}
		wanted, _ := p["account"].(string)
		for _, a := range accounts {
			if wanted != "" && a.ID != wanted {
				continue
			}
			if a.Type == "gmail" {
				u := "https://mail.google.com/mail/u/0/?authuser=" + url.QueryEscape(a.Email) + "#search/" + url.PathEscape(query)
				_ = exec.Command("xdg-open", u).Start()
				return "ok", nil
			}
		}
		return nil, fmt.Errorf("no gmail account to search in the webmail")
	})

	srv.Register("ui.openLink", func(ctx context.Context, p map[string]any) (any, error) {
		id, err := intParam(p, "id")
		if err != nil {
			return nil, err
		}
		detail, err := d.repo.GetThread(ctx, id)
		if err != nil {
			return nil, err
		}
		d.openThreadInBrowser(detail.AccountID, detail.ProviderThreadID)
		return "ok", nil
	})

	// contacts.search feeds the compose "To" autocomplete: ranked merge
	// of mail correspondents and Google contacts.
	srv.Register("contacts.search", func(ctx context.Context, p map[string]any) (any, error) {
		query, _ := p["query"].(string)
		var accountID *uuid.UUID
		if s, ok := p["account"].(string); ok && s != "" {
			id, err := uuid.Parse(s)
			if err != nil {
				return nil, fmt.Errorf("bad account id")
			}
			accountID = &id
		}
		limit := 8
		if v, ok := p["limit"].(float64); ok && v > 0 {
			limit = min(100, int(v))
		}
		suggestions, err := contacts.Search(ctx, d.db, accountID, strings.TrimSpace(query), limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"contacts":    suggestions,
			"needsReauth": d.googleContactsNeedReauth(),
		}, nil
	})

	srv.Register("settings.get", func(ctx context.Context, _ map[string]any) (any, error) {
		return d.settings.Get(), nil
	})
	srv.Register("settings.set", func(ctx context.Context, p map[string]any) (any, error) {
		s := d.settings.Get()
		if raw, ok := p["notifyActions"].([]any); ok {
			s.NotifyActions = nil
			for _, v := range raw {
				if a, ok := v.(string); ok {
					s.NotifyActions = append(s.NotifyActions, a)
				}
			}
		}
		if mins, ok := p["snoozeMinutes"].(float64); ok {
			s.SnoozeMinutes = int(mins)
		}
		if secs, ok := p["pollSeconds"].(float64); ok {
			s.PollSeconds = int(secs)
		}
		if preset, ok := p["snoozePreset"].(string); ok && preset != "" {
			s.SnoozePreset = preset
		}
		for key, dst := range map[string]*bool{
			"markReadOnPreview": &s.MarkReadOnPreview,
			"markReadOnReply":   &s.MarkReadOnReply,
			"markReadOnTrash":   &s.MarkReadOnTrash,
			"unarchiveOnStar":   &s.UnarchiveOnStar,
		} {
			if v, ok := p[key].(bool); ok {
				*dst = v
			}
		}
		if err := d.settings.Update(s); err != nil {
			return nil, err
		}
		d.bus.Publish("settings.changed", nil)
		return d.settings.Get(), nil
	})

	srv.Register("system.status", func(ctx context.Context, _ map[string]any) (any, error) {
		return server.BuildStatus(ctx, deps)
	})
	srv.Register("system.defaultMail", func(ctx context.Context, _ map[string]any) (any, error) {
		qCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return queryDefaultMail(qCtx)
	})
	srv.Register("system.setDefaultMail", func(ctx context.Context, _ map[string]any) (any, error) {
		sCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return setDefaultMail(sCtx)
	})
	srv.Register("system.sync", func(ctx context.Context, p map[string]any) (any, error) {
		engine := d.currentEngine()
		if engine == nil {
			return nil, fmt.Errorf("engine not running")
		}
		// full=true drops the sync cursor first, forcing a complete
		// resync (cache repair; also populates newly monitored labels
		// like SPAM on accounts that predate them).
		full, _ := p["full"].(bool)
		syncOne := func(id uuid.UUID) error {
			if full {
				return engine.FullSyncAccount(ctx, id)
			}
			return engine.SyncAccount(ctx, id)
		}
		if s, ok := p["account"].(string); ok && s != "" {
			id, err := uuid.Parse(s)
			if err != nil {
				return nil, fmt.Errorf("bad account id")
			}
			return "ok", syncOne(id)
		}
		return "ok", engine.SyncAll(ctx, full)
	})
	srv.Register("system.reload", func(ctx context.Context, _ map[string]any) (any, error) {
		d.requestReload()
		return "ok", nil
	})
	srv.Register("system.exit", func(ctx context.Context, _ map[string]any) (any, error) {
		go d.exit()
		return "bye", nil
	})
}

// simpleOpHandler builds a handler for flag/archive/trash ops addressed
// by local thread IDs ({ids: [int]}).
func (d *daemon) simpleOpHandler(opType dsync.OpType) ipc.Handler {
	return func(ctx context.Context, p map[string]any) (any, error) {
		d.touchActivity()
		return "ok", d.enqueueThreadOp(ctx, p, opType, dsync.OpPayload{})
	}
}

// Resolve the complete selection before enqueueing, then route each group to
// its owner. Provider IDs can be identical in two different mailboxes.
func (d *daemon) enqueueThreadOp(ctx context.Context, p map[string]any, kind dsync.OpType, payload dsync.OpPayload) error {
	groups, err := d.resolveThreadGroups(ctx, p)
	if err != nil {
		return err
	}
	var failures []error
	for accountID, ids := range groups {
		if err := d.queue.Enqueue(ctx, dsync.Op{AccountID: accountID, Type: kind, ThreadIDs: ids, Payload: payload}); err != nil {
			failures = append(failures, fmt.Errorf("account %s: %w", accountID, err))
		}
	}
	return errors.Join(failures...)
}

func (d *daemon) resolveThreadGroups(ctx context.Context, p map[string]any) (map[uuid.UUID][]string, error) {
	ids := map[int]bool{}
	if id, err := intParam(p, "id"); err == nil {
		ids[id] = true
	}
	if raw, ok := p["ids"].([]any); ok {
		for _, v := range raw {
			f, ok := v.(float64)
			if !ok || f <= 0 || f != float64(int(f)) {
				return nil, fmt.Errorf("invalid thread id")
			}
			ids[int(f)] = true
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("missing thread id(s)")
	}
	list := make([]int, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	rows, err := d.db.Thread.Query().Where(thread.IDIn(list...)).WithAccount().All(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) != len(ids) {
		return nil, fmt.Errorf("one or more threads no longer exist; refresh the selection")
	}
	groups := map[uuid.UUID][]string{}
	for _, t := range rows {
		id := t.Edges.Account.ID
		groups[id] = append(groups[id], t.ProviderThreadID)
	}
	return groups, nil
}

// Single-thread flows such as preview still require exactly one owner.
func (d *daemon) resolveThreads(ctx context.Context, p map[string]any) (uuid.UUID, []string, error) {
	groups, err := d.resolveThreadGroups(ctx, p)
	if err != nil {
		return uuid.Nil, nil, err
	}
	if len(groups) != 1 {
		return uuid.Nil, nil, fmt.Errorf("this operation requires one account")
	}
	for id, threads := range groups {
		return id, threads, nil
	}
	return uuid.Nil, nil, fmt.Errorf("threads not found")
}

// enqueueByProviderIDs is the notification-action path: it already has
// provider-native IDs.
func (d *daemon) enqueueByProviderIDs(ctx context.Context, accountID string, opType dsync.OpType, ptids []string) error {
	id, err := uuid.Parse(accountID)
	if err != nil {
		return err
	}
	return d.queue.Enqueue(ctx, dsync.Op{AccountID: id, Type: opType, ThreadIDs: ptids})
}

func intParam(p map[string]any, key string) (int, error) {
	if f, ok := p[key].(float64); ok {
		return int(f), nil
	}
	return 0, fmt.Errorf("missing integer param %q", key)
}

func timeParam(p map[string]any, key string) (time.Time, error) {
	s, ok := p[key].(string)
	if !ok {
		return time.Time{}, fmt.Errorf("missing time param %q", key)
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("bad %q: %w (want RFC3339)", key, err)
	}
	return t, nil
}

const (
	idleThreshold        = 15 * time.Minute
	remoteSearchCacheTTL = 2 * time.Minute
)

type remoteSearchEntry struct {
	fetchedAt time.Time
	ingested  int
}

func (d *daemon) touchActivity() {
	d.lastActivity.Store(time.Now().UnixNano())
}

func (d *daemon) isIdle() bool {
	last := d.lastActivity.Load()
	if last == 0 {
		return false
	}
	return time.Since(time.Unix(0, last)) > idleThreshold
}

func knownThreadsCtx(lookup func(context.Context, []string) (map[string]bool, error), rp *repo.Repo, acct uuid.UUID) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		return provider.WithKnownThreads(ctx, func(ctx context.Context, ids []string) (map[string]bool, error) {
			known, err := lookup(ctx, ids)
			if err != nil {
				return nil, err
			}
			if len(known) > 0 {
				touched := make([]string, 0, len(known))
				for id := range known {
					touched = append(touched, id)
				}
				_ = rp.TouchHistoryLoadedAt(ctx, acct, touched, time.Now().UTC())
			}
			return known, nil
		})
	}
}

func (d *daemon) searchRemote(ctx context.Context, p map[string]any) (any, error) {
	d.touchActivity()
	query, _ := p["query"].(string)
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("empty query")
	}
	wanted, _ := p["account"].(string)
	limit := 100
	if val, ok := p["limit"].(float64); ok && val > 0 {
		limit = int(val)
	}

	accounts, err := d.repo.Accounts(ctx)
	if err != nil {
		return nil, err
	}

	type searchJob struct {
		acctID   uuid.UUID
		email    string
		cacheKey string
		searcher provider.RemoteSearcher
		cached   bool
		ingested int
		changes  provider.Changes
		err      error
	}

	var jobs []searchJob
	normQuery := strings.ToLower(strings.TrimSpace(query))
	now := time.Now()
	d.remoteSearchMu.Lock()
	if d.remoteSearchCache == nil {
		d.remoteSearchCache = map[string]remoteSearchEntry{}
	}
	for _, a := range accounts {
		if wanted != "" && a.ID != wanted {
			continue
		}
		id, err := parseUUID(a.ID)
		if err != nil {
			continue
		}
		prov, ok := d.registry.Provider(id)
		if !ok {
			continue
		}
		searcher, ok := prov.(provider.RemoteSearcher)
		if !ok {
			continue // provider can't search remotely; local cache only
		}
		key := fmt.Sprintf("%s\x00%d\x00%s", id.String(), limit, normQuery)
		job := searchJob{acctID: id, email: a.Email, cacheKey: key, searcher: searcher}
		if entry, ok := d.remoteSearchCache[key]; ok && now.Sub(entry.fetchedAt) < remoteSearchCacheTTL {
			job.cached = true
			job.ingested = entry.ingested
		}
		jobs = append(jobs, job)
	}
	d.remoteSearchMu.Unlock()

	if len(jobs) == 0 {
		return nil, fmt.Errorf("no account supports remote search")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	var wg sync.WaitGroup
	for i := range jobs {
		if jobs[i].cached {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			acctID := jobs[idx].acctID
			wrap := knownThreadsCtx(func(ctx context.Context, ids []string) (map[string]bool, error) {
				return d.repo.ExistingThreadIDs(ctx, acctID, ids)
			}, d.repo, acctID)
			jobs[idx].changes, jobs[idx].err = jobs[idx].searcher.SearchRemote(wrap(ctx), query, limit)
		}(i)
	}
	wg.Wait()

	rec := dsync.NewReconciler(d.db, d.bus)
	found := 0
	var failures []error
	finishedAt := time.Now()
	for _, j := range jobs {
		if j.cached {
			found += j.ingested
			continue
		}
		if j.err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", j.email, j.err))
			continue
		}
		if err := rec.Apply(ctx, j.acctID, j.changes); err != nil {
			return nil, err
		}
		ingested := len(j.changes.Upserted)
		found += ingested
		d.remoteSearchMu.Lock()
		d.remoteSearchCache[j.cacheKey] = remoteSearchEntry{fetchedAt: finishedAt, ingested: ingested}
		d.remoteSearchMu.Unlock()
	}
	return map[string]any{"ingested": found}, errors.Join(failures...)
}

func (d *daemon) draftsStore() *drafts.Store {
	if d.drafts == nil {
		d.drafts = drafts.NewStore("")
	}
	return d.drafts
}

func (d *daemon) syncRemoteDrafts(ctx context.Context, wantedAccount string) {
	if d.repo == nil || d.registry == nil {
		return
	}
	accounts, err := d.repo.Accounts(ctx)
	if err != nil {
		return
	}
	store := d.draftsStore()
	for _, a := range accounts {
		if wantedAccount != "" && a.ID != wantedAccount {
			continue
		}
		id, err := parseUUID(a.ID)
		if err != nil {
			continue
		}
		prov, ok := d.registry.Provider(id)
		if !ok {
			continue
		}
		dm, ok := prov.(provider.DraftManager)
		if !ok {
			continue
		}
		items, err := dm.ListDrafts(ctx)
		if err != nil {
			continue
		}
		store.MergeRemote(a.ID, items)
	}
}

func (d *daemon) removeDraftByID(ctx context.Context, id string) {
	store := d.draftsStore()
	removed, ok, _ := store.Delete(id)
	if !ok {
		return
	}
	if removed.ProviderDraftID != "" && removed.AccountID != "" && d.registry != nil {
		if acctUUID, err := parseUUID(removed.AccountID); err == nil {
			if prov, ok := d.registry.Provider(acctUUID); ok {
				if dm, ok := prov.(provider.DraftManager); ok {
					_ = dm.DeleteDraft(ctx, removed.ProviderDraftID)
				}
			}
		}
	}
	if d.bus != nil {
		d.bus.Publish("drafts.changed", map[string]any{"accountId": removed.AccountID, "id": id})
	}
}

func parseStringSlice(raw any) []string {
	var out []string
	if arr, ok := raw.([]any); ok {
		for _, item := range arr {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

func parseAttachments(raw any) ([]provider.AttachmentFile, []models.AttachmentView) {
	var viewAtts []models.AttachmentView
	switch arr := raw.(type) {
	case []any:
		for _, item := range arr {
			switch v := item.(type) {
			case string:
				if strings.TrimSpace(v) != "" {
					viewAtts = append(viewAtts, models.AttachmentView{Path: strings.TrimSpace(v)})
				}
			case map[string]any:
				path, _ := v["path"].(string)
				filename, _ := v["filename"].(string)
				mimeType, _ := v["mimeType"].(string)
				messageID, _ := v["messageId"].(string)
				attachmentID, _ := v["attachmentId"].(string)
				var size int64
				if f, ok := v["size"].(float64); ok {
					size = int64(f)
				}
				viewAtts = append(viewAtts, models.AttachmentView{
					MessageID:    strings.TrimSpace(messageID),
					AttachmentID: strings.TrimSpace(attachmentID),
					Filename:     filename,
					MimeType:     mimeType,
					Size:         size,
					Path:         path,
				})
			}
		}
	case []string:
		for _, item := range arr {
			if s := strings.TrimSpace(item); s != "" {
				viewAtts = append(viewAtts, models.AttachmentView{Path: s})
			}
		}
	}
	viewAtts = drafts.NormalizeAttachments(viewAtts)
	provAtts := make([]provider.AttachmentFile, 0, len(viewAtts))
	for _, a := range viewAtts {
		provAtts = append(provAtts, provider.AttachmentFile{
			MessageID:    a.MessageID,
			AttachmentID: a.AttachmentID,
			Filename:     a.Filename,
			MimeType:     a.MimeType,
			Size:         a.Size,
			Path:         a.Path,
		})
	}
	return provAtts, viewAtts
}

func listDirectory(rawPath string, showHidden bool) (map[string]any, error) {
	home, _ := os.UserHomeDir()
	if home == "" {
		home = "/"
	}
	target := strings.TrimSpace(rawPath)
	if target == "" {
		dl := filepath.Join(home, "Downloads")
		if st, err := os.Stat(dl); err == nil && st.IsDir() {
			target = dl
		} else {
			target = home
		}
	} else if target == "~" {
		target = home
	} else if strings.HasPrefix(target, "~/") {
		target = filepath.Join(home, target[2:])
	}
	target = filepath.Clean(target)
	entries, err := os.ReadDir(target)
	if err != nil {
		return nil, err
	}
	type fileEntry struct {
		Name    string `json:"name"`
		Path    string `json:"path"`
		IsDir   bool   `json:"isDir"`
		Size    int64  `json:"size"`
		ModTime string `json:"modTime"`
	}
	list := make([]fileEntry, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if !showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(target, name)
		info, err := os.Stat(full)
		if err != nil {
			info, err = e.Info()
			if err != nil {
				continue
			}
		}
		list = append(list, fileEntry{
			Name:    name,
			Path:    full,
			IsDir:   info.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime().Format(time.RFC3339),
		})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].IsDir != list[j].IsDir {
			return list[i].IsDir
		}
		return strings.ToLower(list[i].Name) < strings.ToLower(list[j].Name)
	})
	places := []map[string]string{
		{"key": "home", "icon": "home", "path": home},
	}
	for _, candidate := range []struct {
		key  string
		icon string
		rel  string
	}{
		{"downloads", "download", "Downloads"},
		{"documents", "description", "Documents"},
		{"desktop", "desktop_windows", "Desktop"},
		{"pictures", "image", "Pictures"},
		{"nextcloud", "cloud", "Nextcloud"},
	} {
		p := filepath.Join(home, candidate.rel)
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			places = append(places, map[string]string{
				"key":  candidate.key,
				"icon": candidate.icon,
				"path": p,
			})
		}
	}
	parent := filepath.Dir(target)
	return map[string]any{
		"path":    target,
		"parent":  parent,
		"places":  places,
		"entries": list,
	}, nil
}

func (d *daemon) fetchAttachmentDetails(ctx context.Context, p map[string]any) (map[string]any, error) {
	threadID, err := intParam(p, "threadId")
	if err != nil {
		threadID, err = intParam(p, "id")
		if err != nil {
			return nil, fmt.Errorf("missing threadId")
		}
	}
	cachedPath, cleanName, err := d.ensureAttachmentCached(ctx, p)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(cachedPath)
	if err != nil {
		return nil, err
	}
	messageID, _ := p["messageId"].(string)
	attachmentID, _ := p["attachmentId"].(string)
	filename, _ := p["filename"].(string)
	mimeType := ""
	if detail, derr := d.repo.GetThread(ctx, threadID); derr == nil {
		for _, m := range detail.Messages {
			if messageID != "" && m.ProviderMessageID != messageID {
				continue
			}
			for _, a := range m.Attachments {
				if (attachmentID != "" && a.AttachmentID == attachmentID) ||
					(filename != "" && a.Filename == filename) ||
					sanitizeAttachmentFilename(a.Filename) == cleanName {
					if messageID == "" {
						messageID = m.ProviderMessageID
					}
					if attachmentID == "" {
						attachmentID = a.AttachmentID
					}
					mimeType = a.MimeType
					break
				}
			}
			if mimeType != "" {
				break
			}
		}
	}
	if mimeType == "" {
		mimeType = mime.TypeByExtension(strings.ToLower(filepath.Ext(cleanName)))
	}
	if mimeType == "" {
		if f, ferr := os.Open(cachedPath); ferr == nil {
			buf := make([]byte, 512)
			n, _ := f.Read(buf)
			_ = f.Close()
			if n > 0 {
				mimeType = http.DetectContentType(buf[:n])
			}
		}
	}
	return map[string]any{
		"path":         cachedPath,
		"filename":     cleanName,
		"mimeType":     mimeType,
		"size":         st.Size(),
		"messageId":    messageID,
		"attachmentId": attachmentID,
	}, nil
}

func readableLocalFile(rawPath string) (string, int64, bool) {
	cleanPath := strings.TrimPrefix(strings.TrimSpace(rawPath), "file://")
	if cleanPath == "" {
		return "", 0, false
	}
	st, err := os.Stat(cleanPath)
	if err != nil || st.IsDir() {
		return "", 0, false
	}
	f, err := os.Open(cleanPath)
	if err != nil {
		return "", 0, false
	}
	_ = f.Close()
	return cleanPath, st.Size(), true
}

func (d *daemon) cacheProviderAttachment(ctx context.Context, acctUUID uuid.UUID, messageID, attachmentID, filename string) (string, string, error) {
	cleanName := sanitizeAttachmentFilename(filename)
	if d.registry == nil {
		return "", "", fmt.Errorf("provider registry unavailable")
	}
	prov, ok := d.registry.Provider(acctUUID)
	if !ok {
		return "", "", fmt.Errorf("account provider is not active")
	}
	fetcher, ok := prov.(provider.AttachmentFetcher)
	if !ok {
		return "", "", fmt.Errorf("provider does not support direct attachment download")
	}

	sum := sha256.Sum256([]byte(acctUUID.String() + "|" + messageID + "|" + attachmentID + "|" + cleanName))
	slotDir := filepath.Join(paths.AttachmentsCacheDir(), hex.EncodeToString(sum[:8]))
	cachedPath := filepath.Join(slotDir, cleanName)
	if st, err := os.Stat(cachedPath); err == nil && !st.IsDir() && st.Size() > 0 {
		return cachedPath, cleanName, nil
	}

	data, err := fetcher.FetchAttachment(ctx, messageID, attachmentID, cleanName)
	if err != nil {
		return "", "", err
	}
	if len(data) == 0 {
		return "", "", fmt.Errorf("attachment %q has no payload", cleanName)
	}
	if err := os.MkdirAll(slotDir, 0o700); err != nil {
		return "", "", err
	}
	tmp := cachedPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return "", "", err
	}
	if err := os.Rename(tmp, cachedPath); err != nil {
		return "", "", err
	}
	return cachedPath, cleanName, nil
}

func (d *daemon) hydrateOutgoingAttachments(ctx context.Context, accountID uuid.UUID, draftID string, provAtts []provider.AttachmentFile, viewAtts []models.AttachmentView) ([]provider.AttachmentFile, []models.AttachmentView, error) {
	if len(provAtts) == 0 {
		return provAtts, viewAtts, nil
	}
	outProv := append([]provider.AttachmentFile(nil), provAtts...)
	var outView []models.AttachmentView
	if len(viewAtts) == len(provAtts) {
		outView = append([]models.AttachmentView(nil), viewAtts...)
	} else {
		outView = make([]models.AttachmentView, len(provAtts))
		for i, a := range outProv {
			outView[i] = models.AttachmentView{
				MessageID:    a.MessageID,
				AttachmentID: a.AttachmentID,
				Filename:     a.Filename,
				MimeType:     a.MimeType,
				Size:         a.Size,
				Path:         a.Path,
			}
		}
	}

	var existing models.DraftView
	var hasExisting bool
	var used []bool
	if draftID != "" {
		existing, hasExisting = d.draftsStore().Get(draftID)
		used = make([]bool, len(existing.Attachments))
	}
	syncedRemote := false

	for i := range outProv {
		a := &outProv[i]
		v := &outView[i]
		if len(a.Data) > 0 {
			continue
		}
		origPath := a.Path
		if cleanPath, size, ok := readableLocalFile(origPath); ok {
			a.Path = cleanPath
			a.Size = size
			v.Path = cleanPath
			v.Size = size
			continue
		}

		msgID := strings.TrimSpace(a.MessageID)
		attID := strings.TrimSpace(a.AttachmentID)
		foundLocal := false

		matchDraftAttachment := func() int {
			if attID != "" {
				for j, ea := range existing.Attachments {
					if (j >= len(used) || !used[j]) && ea.AttachmentID == attID {
						return j
					}
				}
			}
			if a.Filename != "" {
				for j, ea := range existing.Attachments {
					if (j >= len(used) || !used[j]) && ea.Filename == a.Filename {
						return j
					}
				}
			}
			return -1
		}

		backfill := func() {
			if !hasExisting {
				return
			}
			if idx := matchDraftAttachment(); idx >= 0 {
				if idx < len(used) {
					used[idx] = true
				}
				ea := existing.Attachments[idx]
				if msgID == "" {
					msgID = strings.TrimSpace(ea.MessageID)
				}
				if attID == "" {
					attID = strings.TrimSpace(ea.AttachmentID)
				}
				if cleanPath, size, ok := readableLocalFile(ea.Path); ok {
					a.Path = cleanPath
					a.Size = size
					a.MessageID = msgID
					a.AttachmentID = attID
					v.Path = cleanPath
					v.Size = size
					v.MessageID = msgID
					v.AttachmentID = attID
					foundLocal = true
					return
				}
			}
			if msgID == "" && existing.ProviderMessageID != "" {
				msgID = strings.TrimSpace(existing.ProviderMessageID)
			}
		}

		backfill()
		if foundLocal {
			continue
		}
		if msgID == "" && hasExisting && existing.ProviderDraftID != "" && !syncedRemote {
			d.syncRemoteDrafts(ctx, accountID.String())
			syncedRemote = true
			if refreshed, ok := d.draftsStore().Get(draftID); ok {
				existing = refreshed
				hasExisting = true
				used = make([]bool, len(existing.Attachments))
			} else {
				hasExisting = false
				used = nil
			}
			backfill()
			if foundLocal {
				continue
			}
		}

		label := a.Filename
		if strings.TrimSpace(label) == "" {
			if origPath != "" {
				label = filepath.Base(origPath)
			} else {
				label = "attachment"
			}
		}

		if msgID != "" {
			cachedPath, _, err := d.cacheProviderAttachment(ctx, accountID, msgID, attID, label)
			if err != nil {
				return nil, nil, fmt.Errorf("attachment %q: %w", label, err)
			}
			st, err := os.Stat(cachedPath)
			if err != nil {
				return nil, nil, fmt.Errorf("attachment %q: %w", label, err)
			}
			a.Path = cachedPath
			a.Size = st.Size()
			a.MessageID = msgID
			a.AttachmentID = attID
			v.Path = cachedPath
			v.Size = st.Size()
			v.MessageID = msgID
			v.AttachmentID = attID
			continue
		}

		if strings.TrimSpace(origPath) != "" {
			return nil, nil, fmt.Errorf("attachment %q is missing on disk (%s)", label, origPath)
		}
		return nil, nil, fmt.Errorf("attachment %q has no local file or downloadable payload", label)
	}

	return outProv, outView, nil
}

func (d *daemon) ensureAttachmentCached(ctx context.Context, p map[string]any) (string, string, error) {
	rawPath, _ := p["path"].(string)
	filename, _ := p["filename"].(string)
	messageID, _ := p["messageId"].(string)
	attachmentID, _ := p["attachmentId"].(string)
	draftID, _ := p["draftId"].(string)

	if cleanPath, _, ok := readableLocalFile(rawPath); ok {
		name := filename
		if strings.TrimSpace(name) == "" {
			name = filepath.Base(cleanPath)
		}
		return cleanPath, sanitizeAttachmentFilename(name), nil
	}
	cleanName := sanitizeAttachmentFilename(filename)

	threadID, tidErr := intParam(p, "threadId")
	if tidErr != nil {
		threadID, tidErr = intParam(p, "id")
	}
	if tidErr == nil && threadID > 0 {
		detail, err := d.repo.GetThread(ctx, threadID)
		if err != nil {
			return "", "", err
		}
		if messageID == "" && len(detail.Messages) > 0 {
			for _, m := range detail.Messages {
				for _, a := range m.Attachments {
					if (attachmentID != "" && a.AttachmentID == attachmentID) || (filename != "" && a.Filename == filename) {
						messageID = m.ProviderMessageID
						if attachmentID == "" {
							attachmentID = a.AttachmentID
						}
						break
					}
				}
				if messageID != "" {
					break
				}
			}
		}
		if messageID == "" {
			return "", "", fmt.Errorf("missing messageId for attachment")
		}
		acctUUID, err := parseUUID(detail.AccountID)
		if err != nil {
			return "", "", fmt.Errorf("bad account id")
		}
		return d.cacheProviderAttachment(ctx, acctUUID, messageID, attachmentID, cleanName)
	}

	accountStr, _ := p["accountId"].(string)
	if strings.TrimSpace(accountStr) == "" {
		accountStr, _ = p["account"].(string)
	}
	if draftID != "" {
		applyDraft := func(draft models.DraftView) (string, string, bool) {
			if accountStr == "" {
				accountStr = draft.AccountID
			}
			for _, a := range draft.Attachments {
				matched := (attachmentID != "" && a.AttachmentID == attachmentID) ||
					(filename != "" && (a.Filename == filename || sanitizeAttachmentFilename(a.Filename) == cleanName)) ||
					(len(draft.Attachments) == 1 && filename == "" && attachmentID == "")
				if !matched {
					continue
				}
				if cleanPath, _, ok := readableLocalFile(a.Path); ok {
					name := filename
					if strings.TrimSpace(name) == "" {
						name = a.Filename
					}
					return cleanPath, sanitizeAttachmentFilename(name), true
				}
				if messageID == "" {
					messageID = a.MessageID
				}
				if attachmentID == "" {
					attachmentID = a.AttachmentID
				}
				if strings.TrimSpace(filename) == "" && a.Filename != "" {
					filename = a.Filename
					cleanName = sanitizeAttachmentFilename(filename)
				}
				break
			}
			if messageID == "" && draft.ProviderMessageID != "" {
				messageID = draft.ProviderMessageID
			}
			return "", "", false
		}
		if draft, ok := d.draftsStore().Get(draftID); ok {
			if cp, cn, okLocal := applyDraft(draft); okLocal {
				return cp, cn, nil
			}
			if messageID == "" && draft.ProviderDraftID != "" && accountStr != "" {
				d.syncRemoteDrafts(ctx, accountStr)
				if refreshed, ok := d.draftsStore().Get(draftID); ok {
					if cp, cn, okLocal := applyDraft(refreshed); okLocal {
						return cp, cn, nil
					}
				}
			}
		}
	}

	if strings.TrimSpace(accountStr) == "" || messageID == "" {
		if strings.TrimSpace(rawPath) != "" {
			return "", "", fmt.Errorf("attachment file not found on disk: %s", rawPath)
		}
		return "", "", fmt.Errorf("missing threadId or draft attachment reference")
	}
	acctUUID, err := parseUUID(accountStr)
	if err != nil {
		return "", "", fmt.Errorf("bad account id")
	}
	return d.cacheProviderAttachment(ctx, acctUUID, messageID, attachmentID, cleanName)
}

func sanitizeAttachmentFilename(name string) string {
	s := strings.TrimSpace(name)
	s = strings.ReplaceAll(s, "\\", "/")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = filepath.Base(s)
	s = strings.ReplaceAll(s, "/", "_")
	if s == "" || s == "." || s == ".." {
		return "attachment"
	}
	return s
}

func expandUserDir(raw string) string {
	home, _ := os.UserHomeDir()
	s := strings.TrimSpace(strings.TrimPrefix(raw, "file://"))
	if s == "" {
		if home != "" {
			dl := filepath.Join(home, "Downloads")
			if st, err := os.Stat(dl); err == nil && st.IsDir() {
				return dl
			}
			return home
		}
		return ""
	}
	if s == "~" && home != "" {
		return home
	}
	if strings.HasPrefix(s, "~/") && home != "" {
		return filepath.Join(home, s[2:])
	}
	return filepath.Clean(s)
}

func uniqueDestPath(dir, name string) string {
	cand := filepath.Join(dir, name)
	if _, err := os.Stat(cand); os.IsNotExist(err) {
		return cand
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; i < 1000; i++ {
		alt := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
		if _, err := os.Stat(alt); os.IsNotExist(err) {
			return alt
		}
	}
	return cand
}
