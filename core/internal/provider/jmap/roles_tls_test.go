package jmap

import (
	"context"
	"testing"

	"github.com/arqueon/dux-mail/core/internal/accounts"
)

func TestJMAPMailboxRoleOverrides(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.mailboxes = append(f.mailboxes,
		map[string]any{"id": "mb-custom-arch", "name": "My Archive Vault"},
		map[string]any{"id": "mb-custom-trash", "name": "My Recycle Bin"},
		map[string]any{"id": "mb-custom-junk", "name": "My Junk"},
		map[string]any{"id": "mb-real-label", "name": "Projects"},
	)
	f.mu.Unlock()

	cfg, err := accounts.JMAPConfigFromMap(map[string]any{
		"sessionUrl": f.srv.URL,
		"authMethod": accounts.JMAPAuthBasic,
		"roleOverrides": map[string]any{
			"archive": "mb-custom-arch",
			"trash":   "mb-custom-trash",
			"junk":    "mb-custom-junk",
		},
	}, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New("acct-override", "alice@example.com", Options{
		Config: cfg,
		Secret: "pw123",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Archive moves Inbox messages into the overridden Archive mailbox ID.
	if err := p.Archive(ctx, []string{"T1"}); err != nil {
		t.Fatalf("Archive with override: %v", err)
	}
	f.mu.Lock()
	e1mbs := f.emails["E1"]["mailboxIds"].(map[string]bool)
	f.mu.Unlock()
	if !e1mbs["mb-custom-arch"] || e1mbs["mb-archive"] || e1mbs["mb-inbox"] {
		t.Fatalf("expected E1 moved to mb-custom-arch, got %+v", e1mbs)
	}

	// 2. Trash moves messages into the overridden Trash mailbox ID.
	if err := p.Trash(ctx, []string{"T1"}); err != nil {
		t.Fatalf("Trash with override: %v", err)
	}
	f.mu.Lock()
	e1mbs = f.emails["E1"]["mailboxIds"].(map[string]bool)
	f.mu.Unlock()
	if !e1mbs["mb-custom-trash"] || len(e1mbs) != 1 {
		t.Fatalf("expected E1 moved exclusively to mb-custom-trash, got %+v", e1mbs)
	}

	// 3. ListLabels excludes overridden system role mailboxes and keeps real custom labels.
	labels, err := p.ListLabels(ctx)
	if err != nil {
		t.Fatalf("ListLabels: %v", err)
	}
	if len(labels) != 1 || labels[0].ID != "mb-real-label" {
		t.Fatalf("expected only mb-real-label as custom label, got %+v", labels)
	}
}
