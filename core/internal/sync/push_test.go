package sync

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arqueon/dux-mail/core/internal/bus"
	"github.com/arqueon/dux-mail/core/internal/provider"
)

type fakePushProvider struct {
	*fakeProvider
	syncCount atomic.Int32
	syncCh    chan struct{}
	triggerCh chan struct{}
	liveCh    chan bool
}

func newFakePushProvider(id string) *fakePushProvider {
	return &fakePushProvider{
		fakeProvider: newFakeProvider(id),
		syncCh:       make(chan struct{}, 16),
		triggerCh:    make(chan struct{}, 16),
		liveCh:       make(chan bool, 16),
	}
}

func (p *fakePushProvider) Capabilities() provider.Capability {
	return p.fakeProvider.Capabilities() | provider.CapPush
}

func (p *fakePushProvider) Sync(ctx context.Context, cursor string) (provider.Changes, string, error) {
	n := p.syncCount.Add(1)
	select {
	case p.syncCh <- struct{}{}:
	default:
	}
	return provider.Changes{}, "c" + string(rune('0'+n)), nil
}

func (p *fakePushProvider) Watch(ctx context.Context, onChange func(), onConnected func(live bool)) error {
	onConnected(true)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-p.triggerCh:
			onChange()
		case live := <-p.liveCh:
			onConnected(live)
		}
	}
}

func TestEnginePushDelayMinimalPolling(t *testing.T) {
	db := testDB(t)
	acct := mkAccount(t, db)
	e := NewEngine(db, bus.New(), nil, regMap{}, nil, nil)

	if got := e.nextSyncDelayWithPush(acct, nil, false, true); got != DefaultPollInterval {
		t.Fatalf("push disconnected delay = %v, want %v", got, DefaultPollInterval)
	}
	if got := e.nextSyncDelayWithPush(acct, nil, true, false); got != DefaultPushFallbackInterval {
		t.Fatalf("mixed push-live delay = %v, want %v", got, DefaultPushFallbackInterval)
	}
	if got := e.nextSyncDelayWithPush(acct, nil, true, true); got != DefaultPushOnlyFallbackInterval {
		t.Fatalf("push-only live delay = %v, want %v", got, DefaultPushOnlyFallbackInterval)
	}
}

func TestEnginePushWakesImmediatelyAndCoalescesBursts(t *testing.T) {
	db := testDB(t)
	acct := mkAccount(t, db)
	p := newFakePushProvider(acct.ID.String())

	b := bus.New()
	q := NewQueue(db, b, nil)
	sched := NewScheduler(db, b, q, false)
	e := NewEngine(db, b, q, regMap{acct.ID: p}, sched, nil)
	e.pushOnlyFallbackInterval = 10 * time.Second
	e.pushCoalesce = 30 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- e.Run(ctx) }()

	// Initial startup sync.
	select {
	case <-p.syncCh:
	case <-time.After(2 * time.Second):
		t.Fatal("initial sync did not run")
	}

	// Burst of 3 push events should coalesce into 1 incremental sync.
	p.triggerCh <- struct{}{}
	p.triggerCh <- struct{}{}
	p.triggerCh <- struct{}{}

	select {
	case <-p.syncCh:
	case <-time.After(2 * time.Second):
		t.Fatal("push-triggered sync did not run")
	}

	// Ensure no extra unprompted polls fire while push is live.
	select {
	case <-p.syncCh:
		t.Fatal("unexpected extra sync while push is live")
	case <-time.After(150 * time.Millisecond):
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Engine.Run error: %v", err)
	}
}
