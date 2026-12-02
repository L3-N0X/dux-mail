package jmap

import (
	"context"
	"slices"
	"testing"

	"github.com/arqueon/dux-mail/core/errdefs"
	"github.com/arqueon/dux-mail/core/internal/accounts"
	"github.com/arqueon/dux-mail/core/internal/provider"
)

func TestJMAPLabelsCRUDHierarchyAndSync(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.mailboxes = append(f.mailboxes,
		map[string]any{"id": "mb-work", "name": "Work"},
		map[string]any{"id": "mb-inv", "name": "Invoices", "parentId": "mb-work"},
	)
	f.emails["E1"]["mailboxIds"] = map[string]bool{"mb-inbox": true, "mb-inv": true}
	f.mu.Unlock()

	p := newTestProvider(t, f)
	ctx := context.Background()

	if !p.Capabilities().Has(provider.CapLabels) {
		t.Fatal("expected CapLabels to be advertised")
	}
	if pal := p.LabelPalette(); len(pal) != 0 {
		t.Fatalf("expected empty JMAP label palette, got %d colors", len(pal))
	}

	// 1. ListLabels returns only custom mailboxes with nested "/" paths.
	labels, err := p.ListLabels(ctx)
	if err != nil {
		t.Fatalf("ListLabels: %v", err)
	}
	if len(labels) != 2 || labels[0].Name != "Work" || labels[1].Name != "Work/Invoices" {
		t.Fatalf("unexpected labels: %+v", labels)
	}

	// 2. Sync includes custom mailbox IDs in ThreadDelta.Labels.
	changes, _, err := p.Sync(ctx, "")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	var t1 *provider.ThreadDelta
	for i := range changes.Upserted {
		if changes.Upserted[i].ThreadID == "T1" {
			t1 = &changes.Upserted[i]
		}
	}
	if t1 == nil || !slices.Contains(t1.Labels, "mb-inv") {
		t.Fatalf("expected T1 to carry custom mailbox ID mb-inv, got %+v", t1)
	}

	// 3. CreateLabel creates nested parent + child mailboxes cleanly.
	created, err := p.CreateLabel(ctx, provider.Label{Name: "Personal/Receipts"})
	if err != nil {
		t.Fatalf("CreateLabel nested: %v", err)
	}
	if created.Name != "Personal/Receipts" || created.ID == "" {
		t.Fatalf("unexpected created label: %+v", created)
	}

	// 4. UpdateLabel renames a custom mailbox and rejects system mailboxes.
	if _, err := p.UpdateLabel(ctx, provider.Label{ID: "mb-inbox", Name: "Renamed"}); errdefs.KindOf(err) != errdefs.KindPermanent {
		t.Fatalf("expected permanent error updating system mailbox, got %v", err)
	}
	updated, err := p.UpdateLabel(ctx, provider.Label{ID: "mb-inv", Name: "Work/Bills"})
	if err != nil {
		t.Fatalf("UpdateLabel: %v", err)
	}
	if updated.Name != "Work/Bills" {
		t.Fatalf("expected Work/Bills, got %+v", updated)
	}

	// 5. LabelPage returns threads in custom mailbox and rejects system mailbox.
	if _, _, err := p.LabelPage(ctx, "mb-inbox", ""); errdefs.KindOf(err) != errdefs.KindPermanent {
		t.Fatalf("expected permanent error paging system mailbox, got %v", err)
	}
	page, next, err := p.LabelPage(ctx, "mb-inv", "")
	if err != nil {
		t.Fatalf("LabelPage: %v", err)
	}
	if !page.Backfill || len(page.Upserted) != 1 || page.Upserted[0].ThreadID != "T1" || next != "" {
		t.Fatalf("unexpected LabelPage result: %+v next=%q", page, next)
	}

	// 6. ModifyLabels adds/removes custom mailboxes and guards last mailbox with Archive.
	if err := p.ModifyLabels(ctx, []string{"T1"}, []string{"mb-inbox"}, nil); errdefs.KindOf(err) != errdefs.KindPermanent {
		t.Fatalf("expected permanent error modifying system mailbox, got %v", err)
	}
	if err := p.ModifyLabels(ctx, []string{"T1"}, []string{"mb-work"}, []string{"mb-inv"}); err != nil {
		t.Fatalf("ModifyLabels add+remove: %v", err)
	}
	f.mu.Lock()
	e1mbs := f.emails["E1"]["mailboxIds"].(map[string]bool)
	f.mu.Unlock()
	if !e1mbs["mb-work"] || e1mbs["mb-inv"] || !e1mbs["mb-inbox"] {
		t.Fatalf("unexpected E1 mailboxes after ModifyLabels: %+v", e1mbs)
	}

	// 7. DeleteLabel detaches sole-mailbox email into Archive so mail is never destroyed.
	f.mu.Lock()
	f.emails["E-only-custom"] = map[string]any{
		"id":         "E-only-custom",
		"threadId":   "T-only",
		"mailboxIds": map[string]bool{"mb-work": true},
		"keywords":   map[string]bool{"$seen": true},
	}
	f.mu.Unlock()
	if err := p.DeleteLabel(ctx, "mb-work"); err != nil {
		t.Fatalf("DeleteLabel: %v", err)
	}
	f.mu.Lock()
	soleMbs := f.emails["E-only-custom"]["mailboxIds"].(map[string]bool)
	f.mu.Unlock()
	if soleMbs["mb-work"] || !soleMbs["mb-archive"] {
		t.Fatalf("expected sole-mailbox email to be preserved in Archive, got %+v", soleMbs)
	}
	// Deleting again is idempotent (notFound ignored).
	if err := p.DeleteLabel(ctx, "mb-work"); err != nil {
		t.Fatalf("DeleteLabel idempotent: %v", err)
	}
}

func TestJMAPModifyLabelsRespectsMaxMailboxesPerEmail(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.maxMailboxesPerEmail = 1
	f.mailboxes = append(f.mailboxes,
		map[string]any{"id": "mb-a", "name": "Alpha"},
		map[string]any{"id": "mb-b", "name": "Beta"},
	)
	f.mu.Unlock()

	p := newTestProvider(t, f)
	ctx := context.Background()

	// Adding two mailboxes simultaneously fails cleanly when maxMailboxesPerEmail == 1.
	if err := p.ModifyLabels(ctx, []string{"T1"}, []string{"mb-a", "mb-b"}, nil); errdefs.KindOf(err) != errdefs.KindPermanent {
		t.Fatalf("expected permanent error for multi-add with maxMailboxesPerEmail=1, got %v", err)
	}

	// Adding a single mailbox moves messages cleanly to that single mailbox.
	if err := p.ModifyLabels(ctx, []string{"T1"}, []string{"mb-a"}, nil); err != nil {
		t.Fatalf("ModifyLabels single move: %v", err)
	}
	f.mu.Lock()
	e1mbs := f.emails["E1"]["mailboxIds"].(map[string]bool)
	f.mu.Unlock()
	if len(e1mbs) != 1 || !e1mbs["mb-a"] {
		t.Fatalf("expected E1 moved exclusively to mb-a, got %+v", e1mbs)
	}
}

func TestJMAPFullSyncIncludesMonitoredLabels(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.mailboxes = append(f.mailboxes, map[string]any{"id": "mb-vip", "name": "VIP"})
	f.threads["T-vip"] = []string{"E-vip"}
	f.emails["E-vip"] = map[string]any{
		"id":         "E-vip",
		"blobId":     "B-vip",
		"threadId":   "T-vip",
		"mailboxIds": map[string]bool{"mb-vip": true},
		"keywords":   map[string]bool{"$seen": true},
		"subject":    "VIP alert",
		"preview":    "Important",
	}
	f.mu.Unlock()

	cfg, err := accounts.JMAPConfigFromMap(map[string]any{
		"sessionUrl": f.srv.URL,
		"authMethod": accounts.JMAPAuthBasic,
	}, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New("acct-uuid-1", "alice@example.com", Options{
		Config:          cfg,
		Secret:          "pw123",
		MonitoredLabels: []string{"mb-vip"},
	})
	if err != nil {
		t.Fatal(err)
	}

	changes, _, err := p.Sync(context.Background(), "")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	found := false
	for _, td := range changes.Upserted {
		if td.ThreadID == "T-vip" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected monitored custom mailbox thread T-vip in full sync, got %+v", changes.Upserted)
	}
}
