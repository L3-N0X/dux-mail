package jmap

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/arqueon/dux-mail/core/errdefs"
	"github.com/arqueon/dux-mail/core/internal/accounts"
)

func TestJMAPFullSyncResumableCheckpointsAndErrorRecovery(t *testing.T) {
	f := newFakeJMAPServer(t)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	// Populate 35 inbox threads so multiple thread batches are required.
	f.mu.Lock()
	f.threads = map[string][]string{}
	f.emails = map[string]map[string]any{}
	for i := 1; i <= 35; i++ {
		tid := fmt.Sprintf("T-%02d", i)
		eid := fmt.Sprintf("E-%02d", i)
		f.threads[tid] = []string{eid}
		f.emails[eid] = map[string]any{
			"id":         eid,
			"blobId":     "B-" + eid,
			"threadId":   tid,
			"mailboxIds": map[string]bool{"mb-inbox": true},
			"keywords":   map[string]bool{"$seen": true},
			"receivedAt": now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339),
			"from":       []map[string]string{{"email": "sender@example.org"}},
			"subject":    "Subject " + tid,
			"preview":    "Preview " + tid,
			"textBody":   []map[string]any{{"partId": "p1", "type": "text/plain"}},
			"bodyValues": map[string]any{"p1": map[string]any{"value": "Body " + tid}},
		}
	}
	f.mu.Unlock()

	p := newTestProvider(t, f)
	// Force tight batch budget so Sync emits Incomplete checkpoints.
	p.syncBatchRequests = 3

	ctx := context.Background()
	var cursor string
	collected := map[string]bool{}
	incompleteBatches := 0

	// 1. First call should return an Incomplete checkpoint with the first 25 threads.
	ch, next, err := p.Sync(ctx, "")
	if err != nil {
		t.Fatalf("first Sync batch: %v", err)
	}
	if !ch.Incomplete || !ch.FullResync {
		t.Fatalf("expected Incomplete FullResync checkpoint, got incomplete=%v full=%v", ch.Incomplete, ch.FullResync)
	}
	if !strings.HasPrefix(next, syncCheckpointPrefix) {
		t.Fatalf("expected checkpoint cursor prefix, got %q", next)
	}
	if len(ch.Upserted) != 25 {
		t.Fatalf("expected 25 threads in first checkpoint batch, got %d", len(ch.Upserted))
	}
	for _, d := range ch.Upserted {
		collected[d.ThreadID] = true
	}
	incompleteBatches++
	cursor = next

	// 2. Inject a transient 429 rate-limit failure mid-resume; Sync must preserve the checkpoint cursor.
	f.mu.Lock()
	f.failNextStatus = http.StatusTooManyRequests
	f.mu.Unlock()
	chErr, cursorAfterErr, err := p.Sync(ctx, cursor)
	if errdefs.KindOf(err) != errdefs.KindRateLimit {
		t.Fatalf("expected KindRateLimit error, got %v", err)
	}
	if !chErr.Incomplete || !strings.HasPrefix(cursorAfterErr, syncCheckpointPrefix) {
		t.Fatalf("expected durable Incomplete checkpoint on transient error, got incomplete=%v cursor=%q", chErr.Incomplete, cursorAfterErr)
	}
	cursor = cursorAfterErr

	// 3. Resume until completion.
	for step := 0; step < 10; step++ {
		ch, next, err = p.Sync(ctx, cursor)
		if err != nil {
			t.Fatalf("resume step %d: %v", step, err)
		}
		for _, d := range ch.Upserted {
			if collected[d.ThreadID] {
				t.Fatalf("duplicate thread %s across resumed batches", d.ThreadID)
			}
			collected[d.ThreadID] = true
		}
		cursor = next
		if !ch.Incomplete {
			break
		}
		incompleteBatches++
	}

	if ch.Incomplete {
		t.Fatal("full sync did not finish within 10 steps")
	}
	if len(collected) != 35 {
		t.Fatalf("expected all 35 threads collected, got %d", len(collected))
	}
	if len(ch.SnapshotThreadIDs) != 35 {
		t.Fatalf("expected SnapshotThreadIDs to carry all 35 threads for safe pruning, got %d", len(ch.SnapshotThreadIDs))
	}
	var finalCur syncCursor
	if err := json.Unmarshal([]byte(cursor), &finalCur); err != nil || finalCur.EmailState != "e1" || finalCur.ThreadState != "t1" {
		t.Fatalf("expected final incremental syncCursor, got %q (err=%v)", cursor, err)
	}
}

func TestJMAPConfigurableInitialMailboxLimit(t *testing.T) {
	f := newFakeJMAPServer(t)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	f.mu.Lock()
	f.threads = map[string][]string{}
	f.emails = map[string]map[string]any{}
	for i := 1; i <= 15; i++ {
		tid := fmt.Sprintf("TL-%02d", i)
		eid := fmt.Sprintf("EL-%02d", i)
		f.threads[tid] = []string{eid}
		f.emails[eid] = map[string]any{
			"id":         eid,
			"blobId":     "B-" + eid,
			"threadId":   tid,
			"mailboxIds": map[string]bool{"mb-inbox": true},
			"keywords":   map[string]bool{"$seen": true},
			"receivedAt": now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339),
			"from":       []map[string]string{{"email": "sender@example.org"}},
			"subject":    "Subject " + tid,
			"preview":    "Preview " + tid,
		}
	}
	f.mu.Unlock()

	cfg, err := accounts.JMAPConfigFromMap(map[string]any{
		"sessionUrl":          f.srv.URL,
		"authMethod":          accounts.JMAPAuthBasic,
		"initialMailboxLimit": 5,
	}, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.InitialMailboxLimit != 5 {
		t.Fatalf("expected InitialMailboxLimit=5, got %d", cfg.InitialMailboxLimit)
	}
	p, err := New("acct-uuid-1", "alice@example.com", Options{
		Config: cfg,
		Secret: "pw123",
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, _, err := p.Sync(context.Background(), "")
	if err != nil {
		t.Fatalf("Sync with limit=5: %v", err)
	}
	if len(ch.Upserted) != 5 {
		t.Fatalf("expected 5 threads due to initialMailboxLimit=5, got %d", len(ch.Upserted))
	}
}

// A monitored label deleted on the server while a resumable first sync is in
// progress must be skipped, not retried forever, when the server rejects
// Email/query on the unknown mailbox.
func TestJMAPFullSyncSkipsDeletedMonitoredLabel(t *testing.T) {
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.strictMailboxFilter = true // mb-gone is not among f.mailboxes
	f.mu.Unlock()

	cfg, err := accounts.JMAPConfigFromMap(map[string]any{
		"sessionUrl": f.srv.URL,
		"authMethod": accounts.JMAPAuthBasic,
	}, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New("acct-uuid-gone", "alice@example.com", Options{
		Config:          cfg,
		Secret:          "pw123",
		MonitoredLabels: []string{"mb-gone"},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	cursor := ""
	for i := 0; i < 20; i++ {
		ch, next, err := p.Sync(ctx, cursor)
		if err != nil {
			t.Fatalf("Sync round %d: %v", i, err)
		}
		cursor = next
		if !ch.Incomplete {
			if strings.HasPrefix(cursor, syncCheckpointPrefix) {
				t.Fatalf("complete sync returned a checkpoint cursor: %q", cursor)
			}
			return
		}
	}
	t.Fatal("full sync never completed with a deleted monitored label")
}
