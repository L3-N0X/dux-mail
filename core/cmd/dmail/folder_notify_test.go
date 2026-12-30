package main

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/arqueon/dux-mail/core/api/server"
	"github.com/arqueon/dux-mail/core/internal/bus"
	"github.com/arqueon/dux-mail/core/internal/notify"
	"github.com/arqueon/dux-mail/core/internal/provider"
	"github.com/arqueon/dux-mail/core/internal/rules"
	"github.com/arqueon/dux-mail/core/internal/settings"
	dsync "github.com/arqueon/dux-mail/core/internal/sync"
	"github.com/arqueon/dux-mail/core/repo"
)

type recordingNotifier struct{ sent []notify.Notification }

func (r *recordingNotifier) Send(n notify.Notification) (uint32, error) {
	r.sent = append(r.sent, n)
	return 1, nil
}
func (r *recordingNotifier) Close(uint32) error { return nil }

// Mail a server filter files into a folder must reach the desktop, the badge
// count and the plugin's inbox list, until it is read or trashed.
func TestFolderDeliveryNotifiesAndCounts(t *testing.T) {
	ctx := context.Background()
	db, err := repo.OpenFile(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n := &recordingNotifier{}
	d := &daemon{db: db, repo: repo.New(db), bus: bus.New(), notifier: n,
		settings: settings.NewStore(filepath.Join(t.TempDir(), "settings.json"))}
	a := db.Account.Create().SetType("jmap").SetEmail("alice@example.org").SaveX(ctx)
	rec := dsync.NewReconciler(db, d.bus)

	apply := func(ch provider.Changes) {
		t.Helper()
		id, events := d.bus.Subscribe(32)
		if err := rec.Apply(ctx, a.ID, ch); err != nil {
			t.Fatal(err)
		}
		d.bus.Unsubscribe(id) // closes the channel; Publish was synchronous
		for ev := range events {
			d.handleEvent(ctx, ev)
		}
	}
	thread := func(id string, unread, delivered bool, labels ...string) provider.ThreadDelta {
		return provider.ThreadDelta{ThreadID: id, Subject: id, Unread: unread, Labels: labels, MessageCount: 1,
			Messages: []provider.MessageDelta{{MessageID: "m-" + id, From: "list@example.org", FolderDelivery: delivered}}}
	}
	expect := func(step string, notified, count int) {
		t.Helper()
		if len(n.sent) != notified {
			t.Errorf("%s: %d notifications, want %d", step, len(n.sent), notified)
		}
		st, err := server.BuildStatus(ctx, server.Deps{Repo: d.repo})
		if err != nil {
			t.Fatal(err)
		}
		if st.FolderUnread != count || st.Accounts[0].FolderUnread != count || st.Unread != 0 {
			t.Errorf("%s: folderUnread=%d (account %d) unread=%d, want %d and 0", step, st.FolderUnread, st.Accounts[0].FolderUnread, st.Unread, count)
		}
		rows, err := d.repo.ListThreads(ctx, repo.ThreadFilter{InboxOnly: true, WithFolderUnread: true})
		if err != nil || len(rows) != count {
			t.Errorf("%s: %d listed (err %v), want %d", step, len(rows), err, count)
		}
		if rows, _ := d.repo.ListThreads(ctx, repo.ThreadFilter{InboxOnly: true}); len(rows) != 0 {
			t.Errorf("%s: plain inbox lists folder mail", step)
		}
	}

	// Old unread folder mail: browsed, or resurfaced by a move/flag change.
	apply(provider.Changes{Backfill: true, Upserted: []provider.ThreadDelta{thread("browsed", true, true, "mb-lists")}})
	apply(provider.Changes{Upserted: []provider.ThreadDelta{thread("moved", true, false, "mb-lists")}})
	expect("old mail", 0, 0)

	apply(provider.Changes{Upserted: []provider.ThreadDelta{thread("new", true, true, "mb-lists")}})
	expect("delivery", 1, 1)
	if slices.ContainsFunc(n.sent[0].Actions, func(a notify.Action) bool { return a.Key == "archive" }) {
		t.Error("filed mail must not offer the archive button")
	}

	// An older trashed message in the same thread must not hide new mail.
	apply(provider.Changes{Upserted: []provider.ThreadDelta{thread("new", true, false, "TRASH", "mb-lists")}})
	expect("mixed thread", 1, 1)
	apply(provider.Changes{Upserted: []provider.ThreadDelta{thread("new", false, false, "mb-lists")}})
	expect("read", 1, 0)
	apply(provider.Changes{Upserted: []provider.ThreadDelta{thread("new", true, false, "mb-lists")}})
	expect("unread again", 1, 1)

	q := dsync.NewQueue(db, d.bus, func() rules.Policies { return rules.Policies{} })
	if err := q.Enqueue(ctx, dsync.Op{AccountID: a.ID, Type: dsync.OpTrash, ThreadIDs: []string{"new"}}); err != nil {
		t.Fatal(err)
	}
	expect("trashed", 1, 0)

	d.dnd.Store(true)
	apply(provider.Changes{Upserted: []provider.ThreadDelta{thread("dnd", true, true, "mb-lists")}})
	expect("dnd", 1, 1)
}
