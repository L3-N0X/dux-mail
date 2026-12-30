package repo

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// Databases from before folder_arrival existed must upgrade in place.
func TestFolderArrivalMigratesExistingDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mail.db")
	c, err := OpenFile(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	a := c.Account.Create().SetType("jmap").SetEmail("alice@example.org").SaveX(ctx)
	c.Thread.Create().SetAccount(a).SetProviderThreadID("T1").SetLastMessageAt(time.Now()).
		SetInInbox(false).SetUnread(true).SetLabels([]string{"mb-lists"}).SaveX(ctx)
	c.Close()

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("ALTER TABLE threads DROP COLUMN folder_arrival"); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	c, err = OpenFile(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	th := c.Thread.Query().OnlyX(ctx)
	if th.FolderArrival || th.ProviderThreadID != "T1" {
		t.Fatalf("unexpected migrated thread: %v", th)
	}
	var triggers int
	raw, _ = sql.Open("sqlite", path)
	defer raw.Close()
	if err := raw.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name LIKE 'thread_denorm%'").Scan(&triggers); err != nil || triggers != 4 {
		t.Fatalf("triggers=%d err=%v, want 4", triggers, err)
	}
	if n, err := New(c).FolderUnreadCount(ctx, a.ID); err != nil || n != 0 {
		t.Fatalf("pre-existing folder mail counted: n=%d err=%v", n, err)
	}
}
