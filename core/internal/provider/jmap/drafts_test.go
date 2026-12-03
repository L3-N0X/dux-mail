package jmap

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/arqueon/dux-mail/core/internal/provider"
)

func TestJMAPDraftsLifecycle(t *testing.T) {
	f := newFakeJMAPServer(t)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	// Enrich E-draft with full fields and add a trashed draft that must be excluded.
	f.mu.Lock()
	f.emails["E-draft"] = map[string]any{
		"id":         "E-draft",
		"blobId":     "B-draft",
		"threadId":   "T1",
		"mailboxIds": map[string]bool{"mb-drafts": true},
		"keywords":   map[string]bool{"$seen": true, "$draft": true},
		"receivedAt": now.Format(time.RFC3339),
		"inReplyTo":  []string{"msg-1@example.com"},
		"from":       []map[string]string{{"email": "alice@example.com"}},
		"to":         []map[string]string{{"name": "Bob", "email": "bob@example.org"}},
		"cc":         []map[string]string{{"email": "carol@example.org"}},
		"bcc":        []map[string]string{{"email": "hidden@example.org"}},
		"subject":    "Re: Welcome to Stalwart",
		"preview":    "Working on it...",
		"textBody":   []map[string]any{{"partId": "p1", "type": "text/plain"}},
		"htmlBody":   []map[string]any{{"partId": "p2", "type": "text/html"}},
		"bodyValues": map[string]any{
			"p1": map[string]any{"value": "Working on it..."},
			"p2": map[string]any{"value": "<p>Working on <b>it</b>...</p>"},
		},
		"attachments": []map[string]any{
			{"blobId": "att-blob-1", "name": "notes.txt", "type": "text/plain", "size": 5, "disposition": "attachment"},
		},
	}
	f.emails["E-trashed-draft"] = map[string]any{
		"id":         "E-trashed-draft",
		"blobId":     "B-tdraft",
		"threadId":   "T9",
		"mailboxIds": map[string]bool{"mb-trash": true},
		"keywords":   map[string]bool{"$seen": true, "$draft": true},
		"receivedAt": now.Add(-5 * time.Minute).Format(time.RFC3339),
		"subject":    "Discarded draft",
		"preview":    "ignore me",
	}
	f.mu.Unlock()

	p := newTestProvider(t, f)
	ctx := context.Background()

	// 1. ListDrafts returns E-draft and excludes trashed draft.
	drafts, err := p.ListDrafts(ctx)
	if err != nil {
		t.Fatalf("ListDrafts: %v", err)
	}
	if len(drafts) != 1 {
		t.Fatalf("expected 1 draft, got %d (%+v)", len(drafts), drafts)
	}
	d := drafts[0]
	if d.ProviderDraftID != "E-draft" || d.ProviderMessageID != "E-draft" || d.ProviderThreadID != "T1" {
		t.Fatalf("unexpected draft IDs: %+v", d)
	}
	if d.InReplyTo != "msg-1@example.com" {
		t.Fatalf("expected InReplyTo msg-1@example.com, got %q", d.InReplyTo)
	}
	if len(d.To) != 1 || d.To[0] != "Bob <bob@example.org>" || len(d.Bcc) != 1 || d.Bcc[0] != "hidden@example.org" {
		t.Fatalf("unexpected recipients: to=%v cc=%v bcc=%v", d.To, d.Cc, d.Bcc)
	}
	if d.Body != "Working on it..." || !strings.Contains(d.HTMLBody, "<b>it</b>") || d.Format != "html" {
		t.Fatalf("unexpected draft body: body=%q html=%q format=%q", d.Body, d.HTMLBody, d.Format)
	}
	if len(d.Attachments) != 1 || d.Attachments[0].AttachmentID != "att-blob-1" || d.Attachments[0].Filename != "notes.txt" {
		t.Fatalf("unexpected draft attachments: %+v", d.Attachments)
	}

	// 2. SaveDraft updates an existing draft (imports new, then destroys old)
	// and resolves provider email ID E1 into its RFC 822 Message-ID.
	saved, err := p.SaveDraft(ctx, provider.DraftSave{
		ProviderDraftID: "E-draft",
		InReplyTo:       "E1",
		To:              []string{"bob@example.org"},
		Subject:         "Updated subject",
		Body:            "Updated body",
	})
	if err != nil {
		t.Fatalf("SaveDraft update: %v", err)
	}
	if saved.ProviderDraftID != "E-imported" || saved.ProviderThreadID != "T-imported" {
		t.Fatalf("unexpected saved draft: %+v", saved)
	}
	if saved.InReplyTo != "msg-1@example.com" {
		t.Fatalf("expected resolved RFC 822 InReplyTo msg-1@example.com, got %q", saved.InReplyTo)
	}
	f.mu.Lock()
	if _, stillExists := f.emails["E-draft"]; stillExists {
		f.mu.Unlock()
		t.Fatal("expected old draft E-draft to be destroyed on update")
	}
	if len(f.submittedMIME) == 0 {
		f.mu.Unlock()
		t.Fatal("expected MIME blob to be uploaded for draft")
	}
	mimeStr := string(f.submittedMIME[len(f.submittedMIME)-1])
	f.mu.Unlock()
	if !strings.Contains(mimeStr, "In-Reply-To: <msg-1@example.com>") || !strings.Contains(mimeStr, "Subject: Updated subject") {
		t.Fatalf("unexpected draft MIME:\n%s", mimeStr)
	}

	// 3. DeleteDraft destroys existing draft and is idempotent on notFound.
	f.mu.Lock()
	f.emails["E-del"] = map[string]any{
		"id":         "E-del",
		"mailboxIds": map[string]bool{"mb-drafts": true},
		"keywords":   map[string]bool{"$draft": true},
	}
	f.mu.Unlock()
	if err := p.DeleteDraft(ctx, "E-del"); err != nil {
		t.Fatalf("DeleteDraft existing: %v", err)
	}
	if err := p.DeleteDraft(ctx, "E-del"); err != nil {
		t.Fatalf("DeleteDraft idempotent notFound: %v", err)
	}
}

func TestJMAPSaveDraftCreatesDraftsMailboxWhenMissing(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.mailboxes = []map[string]any{
		{"id": "mb-inbox", "name": "Inbox", "role": "inbox"},
		{"id": "mb-sent", "name": "Sent", "role": "sent"},
	}
	f.mu.Unlock()

	p := newTestProvider(t, f)
	saved, err := p.SaveDraft(context.Background(), provider.DraftSave{
		To:      []string{"bob@example.org"},
		Subject: "First draft",
		Body:    "Hello",
	})
	if err != nil {
		t.Fatalf("SaveDraft without Drafts mailbox: %v", err)
	}
	if saved.ProviderDraftID == "" {
		t.Fatal("expected non-empty ProviderDraftID")
	}
	roles, err := p.resolveMailboxes(context.Background(), false)
	if err != nil {
		t.Fatalf("resolveMailboxes: %v", err)
	}
	if roles.Drafts != "mb-created-drafts" {
		t.Fatalf("expected auto-created Drafts mailbox, got %q", roles.Drafts)
	}
}

// A rejected Email/import must leave the previous server copy of the draft in
// place: the destroy is only sent after the import has succeeded.
func TestJMAPSaveDraftFailedImportKeepsOldDraft(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.failImport = true
	f.mu.Unlock()

	p := newTestProvider(t, f)
	_, err := p.SaveDraft(context.Background(), provider.DraftSave{
		ProviderDraftID: "E-draft",
		To:              []string{"bob@example.org"},
		Subject:         "Too big",
		Body:            "Hello",
	})
	if err == nil {
		t.Fatal("expected SaveDraft to fail when Email/import is rejected")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.emails["E-draft"]; !ok {
		t.Fatal("previous draft E-draft was destroyed although the import failed")
	}
}

// A draft written from an alias keeps that alias in its From header, and a
// stale alias falls back to the primary address instead of failing the save.
func TestJMAPSaveDraftUsesSelectedIdentity(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.identities = []map[string]any{
		{"id": "ident-main", "name": "Alice Main", "email": "alice@example.com"},
		{"id": "ident-work", "name": "Alice Support", "email": "support@example.com"},
	}
	f.mu.Unlock()

	p := newTestProvider(t, f)
	ctx := context.Background()
	lastMIME := func() string {
		f.mu.Lock()
		defer f.mu.Unlock()
		return string(f.submittedMIME[len(f.submittedMIME)-1])
	}

	if _, err := p.SaveDraft(ctx, provider.DraftSave{
		IdentityID: "ident-work",
		From:       "support@example.com",
		To:         []string{"bob@example.org"},
		Subject:    "From the alias",
		Body:       "Hello",
	}); err != nil {
		t.Fatalf("SaveDraft with alias: %v", err)
	}
	if raw := lastMIME(); !strings.Contains(raw, "<support@example.com>") || strings.Contains(raw, "alice@example.com") {
		t.Fatalf("expected alias From header in draft MIME:\n%s", raw)
	}

	if _, err := p.SaveDraft(ctx, provider.DraftSave{
		From:    "gone@example.com",
		To:      []string{"bob@example.org"},
		Subject: "Stale alias",
		Body:    "Hello",
	}); err != nil {
		t.Fatalf("SaveDraft with stale alias: %v", err)
	}
	if raw := lastMIME(); !strings.Contains(raw, "From: <alice@example.com>") {
		t.Fatalf("expected primary address for stale alias in draft MIME:\n%s", raw)
	}
}
