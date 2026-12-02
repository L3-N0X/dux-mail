package jmap

import (
	"context"
	"testing"
)

func TestJMAPSearchRemoteWithSearchSnippets(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.searchSnippets = map[string]map[string]string{
		"E4": {
			"subject": "<mark>Archived</mark> note",
			"preview": "Found &lt;important&gt; <mark>Archived</mark> excerpt &amp; details",
		},
	}
	f.mu.Unlock()

	p := newTestProvider(t, f)
	ch, err := p.SearchRemote(context.Background(), "Archived", 10)
	if err != nil {
		t.Fatalf("SearchRemote: %v", err)
	}
	if !ch.Backfill || len(ch.Upserted) != 1 {
		t.Fatalf("expected 1 backfill thread, got %+v", ch)
	}
	want := "Found <important> Archived excerpt & details"
	if ch.Upserted[0].Snippet != want {
		t.Fatalf("ThreadDelta.Snippet = %q, want %q", ch.Upserted[0].Snippet, want)
	}
	if len(ch.Upserted[0].Messages) != 1 || ch.Upserted[0].Messages[0].Snippet != want {
		t.Fatalf("MessageDelta.Snippet = %q, want %q", ch.Upserted[0].Messages[0].Snippet, want)
	}
}

func TestJMAPSearchRemoteDegradesWhenSearchSnippetUnsupported(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.disableSearchSnippet = true
	f.mu.Unlock()

	p := newTestProvider(t, f)
	ch, err := p.SearchRemote(context.Background(), "Archived", 10)
	if err != nil {
		t.Fatalf("SearchRemote without SearchSnippet: %v", err)
	}
	if !ch.Backfill || len(ch.Upserted) != 1 {
		t.Fatalf("expected 1 backfill thread, got %+v", ch)
	}
	if ch.Upserted[0].Snippet != "Old message" {
		t.Fatalf("expected fallback preview %q, got %q", "Old message", ch.Upserted[0].Snippet)
	}
}
