package jmap

import (
	"context"
	"testing"
)

// Only brand-new unread mail filed into a user folder is a folder delivery;
// old folder mail that merely changed (and is hydrated for the first time)
// must stay silent.
func TestJMAPFolderDelivery(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mailboxes = append(f.mailboxes,
		map[string]any{"id": "mb-lists", "name": "Lists"},
		map[string]any{"id": "mb-all", "name": "Everything", "role": "all"},
	)
	p := newTestProvider(t, f)
	ctx := context.Background()
	_, cursor, err := p.Sync(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	add := func(id string, created bool, keywords map[string]bool, mailboxes ...string) {
		mbs := map[string]bool{}
		for _, m := range mailboxes {
			mbs[m] = true
		}
		f.emails[id] = map[string]any{
			"id": id, "threadId": "T-" + id, "mailboxIds": mbs, "keywords": keywords,
			"receivedAt": "2026-12-01T12:00:00Z", "subject": id,
			"from": []map[string]string{{"email": "list@example.org"}},
		}
		f.threads["T-"+id] = []string{id}
		if created {
			f.createdEmails = append(f.createdEmails, id)
		} else {
			f.updatedEmails = append(f.updatedEmails, id)
		}
	}
	f.mu.Lock()
	unread, seen := map[string]bool{}, map[string]bool{"$seen": true}
	add("filed", true, unread, "mb-lists")
	add("filed-all", true, unread, "mb-lists", "mb-all")
	add("filed-seen", true, seen, "mb-lists")
	add("moved-old", false, unread, "mb-lists")
	add("inbox", true, unread, "mb-inbox", "mb-lists")
	add("junk", true, unread, "mb-junk")
	add("archived", true, unread, "mb-archive")
	// A reply to a thread whose older message was never cached.
	add("old", false, unread, "mb-lists")
	add("reply", true, unread, "mb-lists")
	f.emails["reply"]["threadId"] = "T-old"
	delete(f.threads, "T-reply")
	f.threads["T-old"] = []string{"old", "reply"}
	f.emailState, f.threadState = "e2", "t2"
	f.mu.Unlock()

	ch, _, err := p.Sync(ctx, cursor)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"filed": true, "filed-all": true, "filed-seen": false, "moved-old": false,
		"inbox": false, "junk": false, "archived": false, "old": false, "reply": true,
	}
	got := map[string]bool{}
	for _, d := range ch.Upserted {
		for _, m := range d.Messages {
			got[m.MessageID] = m.FolderDelivery
		}
	}
	for id, w := range want {
		if g, ok := got[id]; !ok || g != w {
			t.Errorf("%s: FolderDelivery=%v (synced=%v), want %v", id, g, ok, w)
		}
	}
}
