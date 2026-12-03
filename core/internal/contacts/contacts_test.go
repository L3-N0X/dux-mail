package contacts

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"github.com/arqueon/dux-mail/core/ent"
	entaccount "github.com/arqueon/dux-mail/core/ent/account"
	"github.com/arqueon/dux-mail/core/ent/contact"
	"github.com/arqueon/dux-mail/core/internal/provider"
)

type fakeContactsFetcher struct {
	entries []provider.ContactEntry
}

func (f fakeContactsFetcher) FetchContacts(context.Context) ([]provider.ContactEntry, error) {
	return f.entries, nil
}

func TestFetchFromProviderAndSearchMergesJMAPContacts(t *testing.T) {
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared&_pragma=foreign_keys(ON)", uuid.NewString())
	sqldb, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	sqldb.SetMaxIdleConns(1)
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, sqldb)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.Schema.Create(ctx); err != nil {
		t.Fatal(err)
	}

	acct, err := db.Account.Create().
		SetType(entaccount.TypeJmap).
		SetEmail("alice@example.com").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Seed an inferred mail contact with a sparse name, then fetch authoritative JMAP contacts.
	if err := upsertContact(ctx, db, acct.ID, "ada@example.org", "ada", contact.SourceMail, 2, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	err = FetchFromProvider(ctx, db, acct.ID, fakeContactsFetcher{
		entries: []provider.ContactEntry{
			{Name: "Ada Lovelace", Email: "ada@example.org"},
			{Name: "Bob Builder", Email: "bob@example.org"},
		},
	}, contact.SourceJmap)
	if err != nil {
		t.Fatalf("FetchFromProvider: %v", err)
	}

	results, err := Search(ctx, db, &acct.ID, "ada", 5)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 1 || results[0].Name != "Ada Lovelace" || results[0].Source != "jmap" {
		t.Fatalf("expected merged JMAP contact Ada Lovelace, got %+v", results)
	}
}
