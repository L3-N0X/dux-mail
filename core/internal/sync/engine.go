// Package sync owns the two loops at the heart of the daemon:
//
//   - the sync engine: per-account polling (or push wake-up) that pulls
//     remote Changes through the Provider interface and reconciles them
//     into the local cache;
//   - the pending-op queue executor: drains user actions (PendingOp rows)
//     against the provider with retries and exponential backoff.
//
// Reconciliation rule (the one invariant everything depends on): the
// remote is the authority and sync overwrites local thread state —
// EXCEPT for threads that have a PendingOp in state pending/inflight,
// whose local state is frozen until the op finishes (done or failed).
// On permanent failure the op's payload carries the pre-op state and the
// executor reverts the optimistic local change, then notifies the user.
package sync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	gosync "sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/arqueon/dux-mail/core/ent"
	"github.com/arqueon/dux-mail/core/ent/account"
	"github.com/arqueon/dux-mail/core/errdefs"
	"github.com/arqueon/dux-mail/core/internal/bus"
	"github.com/arqueon/dux-mail/core/internal/provider"
	"github.com/arqueon/dux-mail/core/internal/settings"
)

// DefaultPollInterval between provider syncs, overridable per account via
// Account.config["pollSeconds"].
const DefaultPollInterval = 60 * time.Second

// DefaultPushFallbackInterval is the safety-net poll interval used while an
// account's real-time push stream (CapPush + provider.Pusher) is live.
const DefaultPushFallbackInterval = 15 * time.Minute

// DefaultPushOnlyFallbackInterval is the minimal safety-net poll interval used
// when every configured account is push-capable (e.g. JMAP-only setups).
const DefaultPushOnlyFallbackInterval = 30 * time.Minute

const defaultPushCoalesce = 250 * time.Millisecond

// Engine wires, per active account, a poll loop (provider.Sync →
// Reconciler.Apply → cursor persistence) and an op-queue Executor.
type Engine struct {
	db           *ent.Client
	bus          *bus.Bus
	queue        *Queue
	registry     Registry
	reconciler   *Reconciler
	scheduler    *Scheduler
	settings     *settings.Store
	accountLocks gosync.Map // uuid.UUID → cancellable per-account semaphore

	// OnSynced, when set before Run, is called after every successful
	// complete sync pass of an account (never for checkpoints). It must not
	// block: the daemon uses it to refresh the label catalog in the background.
	OnSynced func(accountID uuid.UUID)

	// IsIdle, when set before Run, reports whether the user has been inactive
	// so background polling can slow down cleanly between interactive checks.
	IsIdle func() bool

	// Optional overrides for tests (zero uses DefaultPushFallbackInterval /
	// DefaultPushOnlyFallbackInterval / defaultPushCoalesce).
	pushFallbackInterval     time.Duration
	pushOnlyFallbackInterval time.Duration
	pushCoalesce             time.Duration
}

func NewEngine(db *ent.Client, b *bus.Bus, q *Queue, reg Registry, sched *Scheduler, set *settings.Store) *Engine {
	return &Engine{
		db: db, bus: b, queue: q, registry: reg,
		reconciler: NewReconciler(db, b), scheduler: sched, settings: set,
	}
}

// Run starts loops for every account present at call time and blocks
// until ctx cancels. Account add/remove restarts the engine (the daemon
// cancels and re-runs; loops are stateless between runs).
func (e *Engine) Run(ctx context.Context) error {
	accts, err := e.db.Account.Query().All(ctx)
	if err != nil {
		return err
	}

	allPush := len(accts) > 0
	for _, a := range accts {
		if _, ok := e.pusherFor(a.ID); !ok {
			allPush = false
			break
		}
	}

	var wg gosync.WaitGroup
	for _, a := range accts {
		wg.Add(1)
		go func(a *ent.Account) {
			defer wg.Done()
			e.runAccount(ctx, a, allPush)
		}(a)

		wg.Add(1)
		go func(id uuid.UUID) {
			defer wg.Done()
			_ = NewExecutor(e.db, e.bus, e.queue, e.registry, id).Run(ctx)
		}(a.ID)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = e.scheduler.Run(ctx)
	}()

	wg.Wait()
	return nil
}

func (e *Engine) pusherFor(accountID uuid.UUID) (provider.Pusher, bool) {
	if e.registry == nil {
		return nil, false
	}
	prov, ok := e.registry.Provider(accountID)
	if !ok || !prov.Capabilities().Has(provider.CapPush) {
		return nil, false
	}
	pusher, ok := prov.(provider.Pusher)
	return pusher, ok
}

func (e *Engine) pushFallbackDelay(allPush bool) time.Duration {
	if allPush {
		if e.pushOnlyFallbackInterval > 0 {
			return e.pushOnlyFallbackInterval
		}
		return DefaultPushOnlyFallbackInterval
	}
	if e.pushFallbackInterval > 0 {
		return e.pushFallbackInterval
	}
	return DefaultPushFallbackInterval
}

func (e *Engine) pushCoalesceWindow() time.Duration {
	if e.pushCoalesce > 0 {
		return e.pushCoalesce
	}
	return defaultPushCoalesce
}

// runAccount is the sync loop for one account. When the provider implements
// provider.Pusher (and declares CapPush), it runs a real-time push watcher
// and stretches fallback polling while connected; otherwise it polls on the
// regular cadence.
func (e *Engine) runAccount(ctx context.Context, a *ent.Account, allPush bool) {
	// First sync immediately, then on push wakeups or the fallback interval.
	lastErr := e.SyncAccount(ctx, a.ID)

	pusher, hasPush := e.pusherFor(a.ID)
	if !hasPush {
		timer := time.NewTimer(e.nextSyncDelay(a, lastErr))
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				lastErr = e.SyncAccount(ctx, a.ID)
				timer.Reset(e.nextSyncDelay(a, lastErr))
			}
		}
	}

	var pushLive atomic.Bool
	wake := make(chan struct{}, 1)
	liveChanged := make(chan bool, 1)

	onChange := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	onConnected := func(live bool) {
		if pushLive.Swap(live) == live {
			return
		}
		select {
		case <-liveChanged:
		default:
		}
		select {
		case liveChanged <- live:
		default:
		}
	}

	var watchWG gosync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		defer onConnected(false)
		if err := pusher.Watch(ctx, onChange, onConnected); err != nil && ctx.Err() == nil {
			slog.Warn("push watcher stopped; falling back to polling", "account", a.Email, "err", err)
		}
	}()
	defer watchWG.Wait()

	delayFor := func(err error) time.Duration {
		return e.nextSyncDelayWithPush(a, err, pushLive.Load(), allPush)
	}

	timer := time.NewTimer(delayFor(lastErr))
	defer timer.Stop()

	resetTimer := func(d time.Duration) {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case live := <-liveChanged:
			slog.Debug("push connection state changed", "account", a.Email, "live", live, "allPush", allPush)
			resetTimer(delayFor(lastErr))
		case <-wake:
			// Coalesce bursty push notifications into one incremental sync.
			coalesce := time.NewTimer(e.pushCoalesceWindow())
			select {
			case <-ctx.Done():
				coalesce.Stop()
				return
			case <-coalesce.C:
			}
			select {
			case <-wake:
			default:
			}
			lastErr = e.SyncAccount(ctx, a.ID)
			resetTimer(delayFor(lastErr))
		case <-timer.C:
			lastErr = e.SyncAccount(ctx, a.ID)
			resetTimer(delayFor(lastErr))
		}
	}
}

func (e *Engine) nextSyncDelay(a *ent.Account, err error) time.Duration {
	return max(e.accountInterval(a), errdefs.RetryAfter(err))
}

func (e *Engine) nextSyncDelayWithPush(a *ent.Account, err error, pushLive, allPush bool) time.Duration {
	base := e.nextSyncDelay(a, err)
	if !pushLive {
		return base
	}
	return max(base, e.pushFallbackDelay(allPush))
}

// SyncAll visits every account even if one is deferred or fails. Successful
// accounts persist their changes; failures are reported together afterwards.
func (e *Engine) SyncAll(ctx context.Context, full bool) error {
	accounts, err := e.db.Account.Query().All(ctx)
	if err != nil {
		return err
	}
	var failures []error
	var mu gosync.Mutex
	var wg gosync.WaitGroup
	for _, a := range accounts {
		wg.Add(1)
		go func(a *ent.Account) {
			defer wg.Done()
			if err := e.syncAccount(ctx, a.ID, full); err != nil {
				mu.Lock()
				failures = append(failures, fmt.Errorf("%s: %w", a.Email, err))
				mu.Unlock()
			}
		}(a)
	}
	wg.Wait()
	return errors.Join(failures...)
}

// accountInterval resolves the effective poll cadence: a per-account
// Config["pollSeconds"] override wins, else the global PollSeconds from
// settings, else the built-in default. When IsIdle reports true, the cadence
// stretches up to 3-5 minutes without ever shortening a longer user setting.
func (e *Engine) accountInterval(a *ent.Account) time.Duration {
	base := DefaultPollInterval
	if secs, ok := a.Config["pollSeconds"].(float64); ok && secs >= float64(settings.MinPollSeconds) {
		base = time.Duration(secs) * time.Second
	} else if e.settings != nil {
		if secs := e.settings.Get().PollSeconds; secs >= settings.MinPollSeconds {
			base = time.Duration(secs) * time.Second
		}
	}
	if e.IsIdle != nil && e.IsIdle() {
		idle := min(max(base*3, 3*time.Minute), 5*time.Minute)
		return max(base, idle)
	}
	return base
}

// SyncAccount performs one provider sync + reconcile pass. Also invoked
// by the IPC "system.sync" method (dmail sync).
func (e *Engine) SyncAccount(ctx context.Context, accountID uuid.UUID) error {
	return e.syncAccount(ctx, accountID, false)
}

// FullSyncAccount resets the cursor under the same lock as polling, so a
// finishing incremental sync cannot overwrite a manual full-sync request.
func (e *Engine) FullSyncAccount(ctx context.Context, accountID uuid.UUID) error {
	return e.syncAccount(ctx, accountID, true)
}

func (e *Engine) syncAccount(ctx context.Context, accountID uuid.UUID, full bool) error {
	value, _ := e.accountLocks.LoadOrStore(accountID, make(chan struct{}, 1))
	lock := value.(chan struct{})
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if full {
		if _, err := e.db.Account.UpdateOneID(accountID).SetSyncCursor("").Save(ctx); err != nil {
			return err
		}
	}
	acct, err := e.db.Account.Get(ctx, accountID)
	if err != nil {
		return err
	}
	if acct.Status != account.StatusActive {
		return nil
	}
	prov, ok := e.registry.Provider(accountID)
	if !ok {
		return errNoProvider
	}

	for {
		changes, cursor, syncErr := prov.Sync(ctx, acct.SyncCursor)
		if changes.Incomplete && cursor == "" {
			return errors.New("provider returned a checkpoint without a cursor")
		}
		if syncErr == nil || changes.Incomplete {
			if err := e.reconciler.ApplySync(ctx, accountID, changes, cursor); err != nil {
				return err
			}
		}
		if syncErr != nil {
			upd := e.db.Account.UpdateOneID(accountID).SetLastError(syncErr.Error())
			if errdefs.KindOf(syncErr) == errdefs.KindAuth {
				upd.SetStatus(account.StatusAuthError).SetNeedsReauth(true).SetAuthError(syncErr.Error())
				e.bus.Publish("account.auth", map[string]any{"accountId": accountID.String()})
			}
			if err := upd.Exec(ctx); err != nil {
				return errors.Join(syncErr, err)
			}
			return syncErr
		}
		if !changes.Incomplete {
			if e.OnSynced != nil {
				e.OnSynced(accountID)
			}
			return nil
		}
		if cursor == acct.SyncCursor {
			return errors.New("provider checkpoint did not advance")
		}
		acct.SyncCursor = cursor
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}
