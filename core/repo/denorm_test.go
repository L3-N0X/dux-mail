package repo

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/arqueon/dux-mail/core/ent"
	"github.com/arqueon/dux-mail/core/ent/thread"
)

func TestDenormMigrationBackfillTriggersAndHelpers(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mail.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	legacy := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	if err := legacy.Schema.Create(ctx); err != nil {
		t.Fatal(err)
	}
	acct := legacy.Account.Create().SetType("gmail").SetEmail("test@example.org").SaveX(ctx)
	t1 := legacy.Thread.Create().SetAccount(acct).SetProviderThreadID("t1").
		SetSubject("Thread 1").SetLabels([]string{"SENT", "Work"}).SetLastMessageAt(time.Unix(1000, 0)).SaveX(ctx)
	t2 := legacy.Thread.Create().SetAccount(acct).SetProviderThreadID("t2").
		SetSubject("Thread 2").SetLabels([]string{"INBOX"}).SetLastMessageAt(time.Unix(900, 0)).SaveX(ctx)

	m1 := legacy.Message.Create().SetThread(t1).SetProviderMessageID("m1").
		SetFrom("Older <old@example.org>").SetDate(time.Unix(100, 0)).SaveX(ctx)
	m2 := legacy.Message.Create().SetThread(t1).SetProviderMessageID("m2").
		SetFrom("Me <me@example.org>").SetTo([]string{"Rec <rec@example.org>"}).
		SetIsSent(true).SetSnippet("sent snip").SetDate(time.Unix(200, 0)).SaveX(ctx)
	_ = legacy.Message.Create().SetThread(t2).SetProviderMessageID("m3").
		SetFrom("Two <two@example.org>").SetDate(time.Unix(300, 0)).SaveX(ctx)
	legacy.Close()

	// Reopen via OpenFile -> creates indexes, triggers, and runs idempotent backfill.
	client, err := OpenFile(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	r := New(client)

	rows, err := r.ListThreads(ctx, ThreadFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ID != t1.ID || rows[0].LastSender != "Me <me@example.org>" {
		t.Fatalf("backfilled list rows = %+v, want t1 LastSender Me <me@example.org>", rows)
	}
	sentRows, err := r.ListThreads(ctx, ThreadFilter{SentOnly: true, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(sentRows) != 1 || sentRows[0].ID != t1.ID || sentRows[0].LastSender != "" {
		t.Fatalf("backfilled sent rows = %+v, want [t1] with empty LastSender", sentRows)
	}

	// Verify UPDATE trigger tracks sender edits and DELETE trigger rolls back to older message.
	if err := client.Message.UpdateOneID(m2.ID).SetFrom("Updated Me <me@example.org>").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	gotT1 := client.Thread.GetX(ctx, t1.ID)
	if gotT1.LastSender != "Updated Me <me@example.org>" {
		t.Fatalf("after update trigger: LastSender = %q", gotT1.LastSender)
	}

	if err := client.Message.DeleteOneID(m2.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	gotT1 = client.Thread.GetX(ctx, t1.ID)
	if gotT1.LastSender != m1.From || gotT1.LastSentAt != nil {
		t.Fatalf("after delete trigger: LastSender=%q LastSentAt=%v", gotT1.LastSender, gotT1.LastSentAt)
	}

	// Verify helper lookups.
	existing, err := r.ExistingThreadIDs(ctx, acct.ID, []string{"t1", "t2", "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if !existing["t1"] || !existing["t2"] || existing["missing"] {
		t.Fatalf("ExistingThreadIDs = %v", existing)
	}
	sentExisting, err := r.ExistingSentThreadIDs(ctx, acct.ID, []string{"t1", "t2"})
	if err != nil {
		t.Fatal(err)
	}
	if len(sentExisting) != 0 {
		t.Fatalf("ExistingSentThreadIDs after deleting m2 = %v, want empty", sentExisting)
	}
	labelExisting, err := r.ExistingLabelThreadIDs(ctx, acct.ID, "Work", []string{"t1", "t2"})
	if err != nil {
		t.Fatal(err)
	}
	if !labelExisting["t1"] || labelExisting["t2"] {
		t.Fatalf("ExistingLabelThreadIDs = %v", labelExisting)
	}

	now := time.Unix(5000, 0).UTC()
	if err := r.TouchHistoryLoadedAt(ctx, acct.ID, []string{"t1"}, now); err != nil {
		t.Fatal(err)
	}
	gotT1 = client.Thread.Query().Where(thread.IDEQ(t1.ID)).OnlyX(ctx)
	if gotT1.HistoryLoadedAt == nil || !gotT1.HistoryLoadedAt.Equal(now) {
		t.Fatalf("HistoryLoadedAt = %v, want %v", gotT1.HistoryLoadedAt, now)
	}

	msgIDs, err := r.ThreadMessageIDs(ctx, acct.ID, []string{"t1", "t2"})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(msgIDs)
	if !reflect.DeepEqual(msgIDs, []string{"m1", "m3"}) {
		t.Fatalf("ThreadMessageIDs = %v, want [m1 m3]", msgIDs)
	}
}
