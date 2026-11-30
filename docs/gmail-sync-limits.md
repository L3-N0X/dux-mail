# Gmail synchronization and quota limits

Dux Mail paces Gmail requests with a per-account token bucket: a 600-unit burst capacity and 4,800 units/minute sustained rate (80 units/second), leaving headroom inside Google's 6,000-unit per-user/per-project minute limit for interactive actions and another client.

Quota costs reflect documented Gmail API weights:

- `users.threads.get` (`format=full`): 120 units (premium)
- `users.messages.send`: 100 units (medium)
- `users.messages.get` (`format=full`): 60 units (medium)
- `users.drafts.get` (`format=full`): 60 units (light)
- `users.messages.batchModify`: 50 units per <=1,000 message batch (premium)
- `users.messages.get` (`format=metadata`) / `attachments.get`: 20 units (medium)
- `users.drafts.update`: 15 units; `create` / `delete`: 10 units (medium)
- `users.threads.list` / `modify`: 10 units (list: light; modify: premium)
- `users.drafts.list` / `users.labels.create|patch|delete`: 5 units
- `users.history.list`: 2 units; `users.getProfile` / `users.labels.list`: 1 unit (light)

On-demand paging (Archived, Sent, Label) and remote search skip threads already cached locally via `WithKnownThreads`, fetch remaining threads in bounded 3-worker waves per account while keeping accounts parallel, and batch label/flag edits above 5 threads into `messages.batchModify` when local message IDs are cached. During inactivity (>15 minutes), background sync intervals adapt up to 3-5 minutes, label metadata refreshes every 60 minutes, and daily light/medium/premium request counters are exposed via `system.status` (`apiUsage`).

The budget and server cooldowns are kept per account for the lifetime of the
process, including provider rebuilds on `system.reload`. A daemon restart
starts a new in-memory budget; different accounts have independent budgets.

Reads retry rate-limit responses (429 and quota-specific 403) and selected
server errors at the failing request, up to five retries. Exponential backoff
starts at one second and adds jitter. `Retry-After`, including HTTP dates, is a
minimum delay. No individual admission waits more than three seconds inline;
retry cooldowns have a cumulative five-second budget per synchronization or
user action, shared across all its pages and threads. Normal quota pacing is
separate from that retry budget.

Long waits return a retry hint immediately. The account's poll loop and
pending-operation queue schedule the next attempt no earlier than that hint.
Manual all-account sync and remote search continue to other accounts and
report failures afterwards. Short waits remain cancellable. Permission and
authentication errors are not treated as quota errors. Sends are paced but
never automatically replayed by this retry layer; failed writes also retain
the shared account cooldown.

Already fetched pages and threads remain in memory during retries. A successful
cycle reconciles them and advances the durable cursor. This is not a disk
checkpoint: stopping the daemon, deferring a long wait, or exhausting the
retry budget restarts from the last completed cursor. Full snapshots are never partially applied or used to
prune the local cache. Large imports can therefore take several minutes.

Polling and manual synchronization are serialized per account, including a
manual full-sync cursor reset. This avoids duplicate imports and cursor races.
OAuth tokens and user-supplied client credentials remain in the existing local
secret store; an upgrade does not require a new OAuth client or consent.

Source: [Gmail API usage limits](https://developers.google.com/workspace/gmail/api/reference/quota).
