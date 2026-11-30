package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/arqueon/dux-mail/core/internal/bus"
	"github.com/arqueon/dux-mail/core/internal/provider"
	"github.com/arqueon/dux-mail/core/repo"
)

type archiveProvider struct {
	provider.Provider
	tokens  []string
	err     error
	next    string
	partial bool
}

func (p *archiveProvider) ArchivedPage(_ context.Context, token string) (provider.Changes, string, error) {
	p.tokens = append(p.tokens, token)
	if p.err != nil && !p.partial {
		return provider.Changes{}, p.next, p.err
	}
	return provider.Changes{Upserted: []provider.ThreadDelta{{ThreadID: "old", LastMessage: time.Now().AddDate(0, 0, -50).Unix(), InInbox: false, Starred: false, MessageCount: 1}}}, p.next, p.err
}
func TestArchivedPagesAdvanceAccountsIndependently(t *testing.T) {
	ctx := context.Background()
	db, err := repo.OpenFile(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	d := &daemon{db: db, repo: repo.New(db), bus: bus.New(), registry: newRegistry(nil, db)}
	a := db.Account.Create().SetType("gmail").SetEmail("one@example.org").SaveX(ctx)
	b := db.Account.Create().SetType("gmail").SetEmail("two@example.org").SaveX(ctx)
	one, two := &archiveProvider{next: "page2"}, &archiveProvider{err: errors.New("quota")}
	d.registry.providers[a.ID] = one
	d.registry.providers[b.ID] = two
	raw, err := d.fetchArchived(ctx, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	r := raw.(map[string]any)
	tokens := r["next"].(map[string]string)
	if tokens[a.ID.String()] != "page2" || tokens[b.ID.String()] != "" || len(tokens) != 2 || r["ingested"] != 1 || r["warning"] == "" {
		t.Fatalf("result=%v", r)
	}
	rows, err := d.repo.ListThreads(ctx, repo.ThreadFilter{ArchivedOnly: true})
	if err != nil || len(rows) != 1 || rows[0].Starred {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	one.next = ""
	two.err = nil
	raw, err = d.fetchArchived(ctx, map[string]any{"next": map[string]any{a.ID.String(): "page2", b.ID.String(): ""}})
	if err != nil {
		t.Fatal(err)
	}
	if len(raw.(map[string]any)["next"].(map[string]string)) != 0 || one.tokens[1] != "page2" || two.tokens[1] != "" {
		t.Fatal(raw)
	}
	_, err = d.fetchArchived(ctx, map[string]any{"next": map[string]any{}})
	if err != nil || len(one.tokens) != 2 || len(two.tokens) != 2 {
		t.Fatal("completed accounts fetched again")
	}
	db.Thread.Delete().ExecX(ctx)
	one.partial = true
	one.err = errors.New("partial quota")
	one.next = "resume"
	raw, err = d.fetchArchived(ctx, map[string]any{"account": a.ID.String()})
	if err != nil {
		t.Fatal(err)
	}
	partial := raw.(map[string]any)
	if partial["ingested"] != 1 || partial["next"].(map[string]string)[a.ID.String()] != "resume" || db.Thread.Query().CountX(ctx) != 1 {
		t.Fatalf("partial progress discarded: %v", partial)
	}
	if _, err = d.fetchArchived(ctx, map[string]any{"account": "invalid"}); err == nil {
		t.Fatal("invalid account accepted")
	}
}

type parallelArchiveProvider struct {
	provider.Provider
	started chan struct{}
	release chan struct{}
	unknown []string
}

func (p *parallelArchiveProvider) ArchivedPage(ctx context.Context, _ string) (provider.Changes, string, error) {
	p.started <- struct{}{}
	select {
	case <-p.release:
	case <-ctx.Done():
		return provider.Changes{}, "", ctx.Err()
	}
	p.unknown = provider.FilterUnknownThreads(ctx, []string{"cached-1", "fresh-1"})
	return provider.Changes{Backfill: true}, "", nil
}

func TestFetchHistoryParallelAndSkipsKnownThreads(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	db, err := repo.OpenFile(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := db.Account.Create().SetType("gmail").SetEmail("a@example.org").SaveX(ctx)
	b := db.Account.Create().SetType("gmail").SetEmail("b@example.org").SaveX(ctx)
	cached := db.Thread.Create().SetAccount(a).SetProviderThreadID("cached-1").
		SetSubject("old").SetLastMessageAt(time.Unix(1000, 0).UTC()).SaveX(ctx)

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	pa := &parallelArchiveProvider{started: started, release: release}
	pb := &parallelArchiveProvider{started: started, release: release}
	d := &daemon{db: db, repo: repo.New(db), bus: bus.New(), registry: newRegistry(nil, db)}
	d.registry.providers[a.ID] = pa
	d.registry.providers[b.ID] = pb

	done := make(chan error, 1)
	go func() {
		_, err := d.fetchArchived(ctx, map[string]any{})
		done <- err
	}()
	// Both accounts enter ArchivedPage before either is released -> true parallelism.
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("accounts did not start in parallel")
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(pa.unknown) != 1 || pa.unknown[0] != "fresh-1" {
		t.Fatalf("pa unknown = %v, want [fresh-1]", pa.unknown)
	}
	updated := db.Thread.GetX(ctx, cached.ID)
	if updated.HistoryLoadedAt == nil {
		t.Fatal("expected HistoryLoadedAt touched on skipped cached thread")
	}
}
