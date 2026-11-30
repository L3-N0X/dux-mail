package main

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/arqueon/dux-mail/core/internal/provider"
	dsync "github.com/arqueon/dux-mail/core/internal/sync"
)

// Each account advances independently: failed pages retain their token for a
// retry, while successful accounts are not fetched again on the next page.
func (d *daemon) fetchArchived(ctx context.Context, p map[string]any) (any, error) {
	return d.fetchMailboxHistory(ctx, p, false)
}

func (d *daemon) fetchSent(ctx context.Context, p map[string]any) (any, error) {
	return d.fetchMailboxHistory(ctx, p, true)
}

func (d *daemon) fetchMailboxHistory(ctx context.Context, p map[string]any, sent bool) (any, error) {
	return d.fetchHistory(ctx, p, func(acct uuid.UUID, prov provider.Provider) func(context.Context, string) (provider.Changes, string, error) {
		var rawPage func(context.Context, string) (provider.Changes, string, error)
		lookup := func(ctx context.Context, ids []string) (map[string]bool, error) {
			return d.repo.ExistingThreadIDs(ctx, acct, ids)
		}
		if sent {
			if pager, ok := prov.(provider.SentPager); ok {
				rawPage = pager.SentPage
				lookup = func(ctx context.Context, ids []string) (map[string]bool, error) {
					return d.repo.ExistingSentThreadIDs(ctx, acct, ids)
				}
			}
		} else if pager, ok := prov.(provider.ArchivedPager); ok {
			rawPage = pager.ArchivedPage
		}
		if rawPage == nil {
			return nil
		}
		wrap := knownThreadsCtx(lookup, d.repo, acct)
		return func(ctx context.Context, token string) (provider.Changes, string, error) {
			return rawPage(wrap(ctx), token)
		}
	})
}

// fetchHistory pages one provider listing per account in parallel and applies
// reconciled results sequentially. pick returns the page function for an
// account's provider, or nil when the account has no such listing (it is then
// skipped and not counted as supported).
func (d *daemon) fetchHistory(ctx context.Context, p map[string]any, pick func(uuid.UUID, provider.Provider) func(context.Context, string) (provider.Changes, string, error)) (any, error) {
	d.touchActivity()
	wanted, _ := p["account"].(string)
	if wanted != "" {
		if _, err := parseUUID(wanted); err != nil {
			return nil, fmt.Errorf("bad account id")
		}
	}
	tokens, continuing := p["next"].(map[string]any)
	accounts, err := d.repo.Accounts(ctx)
	if err != nil {
		return nil, err
	}
	type slot struct {
		acctKey     string
		acctID      uuid.UUID
		token       string
		unavailable bool
		page        func(context.Context, string) (provider.Changes, string, error)
		changes     provider.Changes
		cursor      string
		err         error
	}
	var slots []slot
	for _, a := range accounts {
		if wanted != "" && a.ID != wanted {
			continue
		}
		token := ""
		if continuing {
			raw, ok := tokens[a.ID]
			if !ok {
				continue
			}
			token, ok = raw.(string)
			if !ok {
				return nil, fmt.Errorf("bad archive page token")
			}
		}
		id, _ := parseUUID(a.ID)
		prov, ok := d.registry.Provider(id)
		if !ok {
			slots = append(slots, slot{acctKey: a.ID, token: token, unavailable: true})
			continue
		}
		page := pick(id, prov)
		if page == nil {
			continue
		}
		slots = append(slots, slot{acctKey: a.ID, acctID: id, token: token, page: page})
	}

	var wg sync.WaitGroup
	supported := 0
	for i := range slots {
		if slots[i].unavailable || slots[i].page == nil {
			continue
		}
		supported++
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			slots[idx].changes, slots[idx].cursor, slots[idx].err = slots[idx].page(ctx, slots[idx].token)
		}(i)
	}
	wg.Wait()

	next := map[string]string{}
	warnings := []string{}
	ingested := 0
	rec := dsync.NewReconciler(d.db, d.bus)
	for _, s := range slots {
		if s.unavailable {
			next[s.acctKey] = s.token
			warnings = append(warnings, "Account provider unavailable")
			continue
		}
		if len(s.changes.Upserted) > 0 {
			s.changes.Backfill = true
			s.changes.FullResync = false
			if applyErr := rec.Apply(ctx, s.acctID, s.changes); applyErr != nil {
				next[s.acctKey] = s.token
				warnings = append(warnings, applyErr.Error())
				continue
			}
			ingested += len(s.changes.Upserted)
		}
		if s.err != nil {
			cursor := s.cursor
			if cursor == "" {
				cursor = s.token
			}
			next[s.acctKey] = cursor
			warnings = append(warnings, s.err.Error())
			continue
		}
		if s.cursor != "" {
			next[s.acctKey] = s.cursor
		}
	}
	return map[string]any{"next": next, "ingested": ingested, "supported": supported, "warning": strings.Join(warnings, "; ")}, nil
}
