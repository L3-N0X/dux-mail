package jmap

import (
	"context"
	"strings"
	"testing"

	"github.com/arqueon/dux-mail/core/internal/provider"
)

func TestJMAPMultiIdentitiesAliasesAndSignatures(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.identities = []map[string]any{
		{
			"id":            "ident-main",
			"name":          "Alice Main",
			"email":         "alice@example.com",
			"textSignature": "-- \nAlice",
			"htmlSignature": "<p>-- <br><b>Alice</b></p>",
		},
		{
			"id":            "ident-work",
			"name":          "Alice Support",
			"email":         "support@example.com",
			"textSignature": "-- \nSupport Team",
		},
		{
			"id":    "ident-wild",
			"name":  "Alice Catchall",
			"email": "*@alias.example.com",
		},
	}
	f.mu.Unlock()

	p := newTestProvider(t, f)
	ctx := context.Background()

	// 1. ListIdentities exposes all aliases and server signatures with default marked.
	list, err := p.ListIdentities(ctx)
	if err != nil {
		t.Fatalf("ListIdentities: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 identities, got %d (%+v)", len(list), list)
	}
	if !list[0].IsDefault || list[0].TextSignature != "-- \nAlice" || !strings.Contains(list[0].HTMLSignature, "<b>Alice</b>") {
		t.Fatalf("unexpected primary identity: %+v", list[0])
	}
	if list[1].IsDefault || list[1].Email != "support@example.com" || list[1].TextSignature != "-- \nSupport Team" {
		t.Fatalf("unexpected alias identity: %+v", list[1])
	}

	// 2. Compose with explicit IdentityID uses that identity's From header and JMAP identityId.
	if err := p.Compose(ctx, provider.ComposeDraft{
		IdentityID: "ident-work",
		To:         []string{"bob@example.org"},
		Subject:    "Ticket update",
		Body:       "Hello from support",
	}); err != nil {
		t.Fatalf("Compose with IdentityID: %v", err)
	}
	f.mu.Lock()
	gotID := f.lastSubmittedIdentID
	raw := string(f.submittedMIME[len(f.submittedMIME)-1])
	f.mu.Unlock()
	if gotID != "ident-work" {
		t.Fatalf("EmailSubmission identityId = %q, want ident-work", gotID)
	}
	if !strings.Contains(raw, "From: \"Alice Support\" <support@example.com>") && !strings.Contains(raw, "From: Alice Support <support@example.com>") {
		t.Fatalf("expected support From header in MIME:\n%s", raw)
	}

	// 3. SendReply with wildcard From alias matches *@alias.example.com identity.
	if err := p.SendReply(ctx, "T1", provider.ReplyDraft{
		InReplyToMessageID: "E1",
		From:               "billing@alias.example.com",
		Body:               "Replying from alias",
	}); err != nil {
		t.Fatalf("SendReply with wildcard alias: %v", err)
	}
	f.mu.Lock()
	gotID = f.lastSubmittedIdentID
	raw = string(f.submittedMIME[len(f.submittedMIME)-1])
	f.mu.Unlock()
	if gotID != "ident-wild" {
		t.Fatalf("EmailSubmission identityId = %q, want ident-wild", gotID)
	}
	if !strings.Contains(raw, "billing@alias.example.com") {
		t.Fatalf("expected billing@alias.example.com in MIME From header:\n%s", raw)
	}
}

// A From address or identity ID that no server identity covers must be
// refused, never silently sent under the default identity.
func TestJMAPResolveSendingIdentityRejectsUnknownSender(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.identities = []map[string]any{
		{"id": "ident-main", "name": "Alice", "email": "alice@example.com"},
		{"id": "ident-wild", "name": "Catchall", "email": "*@alias.example.com"},
	}
	f.mu.Unlock()
	p := newTestProvider(t, f)
	ctx := context.Background()

	cases := []struct {
		name, id, from string
		wantErr        bool
		wantID         string
	}{
		{name: "default", wantID: "ident-main"},
		{name: "exact from", from: "Alice@Example.com", wantID: "ident-main"},
		{name: "wildcard from", from: "Billing <billing@alias.example.com>", wantID: "ident-wild"},
		{name: "unknown from", from: "mallory@evil.example", wantErr: true},
		{name: "unknown id", id: "ident-nope", wantErr: true},
		{name: "id with foreign from", id: "ident-main", from: "billing@alias.example.com", wantErr: true},
		{name: "id with matching from", id: "ident-wild", from: "x@alias.example.com", wantID: "ident-wild"},
		{name: "wildcard identity as chosen in the UI", id: "ident-wild", from: "*@alias.example.com", wantID: "ident-wild"},
	}
	for _, tc := range cases {
		gotID, from, err := p.resolveSendingIdentity(ctx, tc.id, tc.from)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: expected error, got identity %q from %q", tc.name, gotID, from)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
			continue
		}
		if string(gotID) != tc.wantID {
			t.Errorf("%s: identity = %q, want %q", tc.name, gotID, tc.wantID)
		}
		if strings.Contains(from, "*@") {
			t.Errorf("%s: From header %q contains a wildcard address", tc.name, from)
		}
	}

	if err := p.Compose(ctx, provider.ComposeDraft{
		From:    "mallory@evil.example",
		To:      []string{"bob@example.org"},
		Subject: "Spoof",
		Body:    "x",
	}); err == nil {
		t.Fatal("Compose with unmatched From should fail")
	}
}
