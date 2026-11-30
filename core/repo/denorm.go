package repo

import (
	"context"
	"database/sql"
	"fmt"
)

const (
	threadLastSenderExpr = `COALESCE((SELECT "from" FROM messages WHERE thread_messages = %s AND "from" != '' ORDER BY date DESC, id DESC LIMIT 1), '')`
	threadLastSentAtExpr = `(SELECT date FROM messages WHERE thread_messages = %s AND is_sent = 1 ORDER BY date DESC LIMIT 1)`
)

// migrateThreadDenorm installs composite message/thread indexes and triggers
// maintaining threads.last_sender and threads.last_sent_at, then backfills
// existing rows once.
func migrateThreadDenorm(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_messages_thread_sent_date ON messages(thread_messages, is_sent, date DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_thread_date ON messages(thread_messages, date DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_threads_snoozed_last_message ON threads(snoozed_until, last_message_at DESC)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("create index: %w", err)
		}
	}

	var exists int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name = 'thread_denorm_ai'").Scan(&exists); err != nil {
		return err
	}

	updateFor := func(ref string) string {
		return fmt.Sprintf(
			`UPDATE threads SET last_sender = %s, last_sent_at = %s WHERE id = %s;`,
			fmt.Sprintf(threadLastSenderExpr, ref),
			fmt.Sprintf(threadLastSentAtExpr, ref),
			ref,
		)
	}

	triggers := []string{
		`CREATE TRIGGER IF NOT EXISTS thread_denorm_ai AFTER INSERT ON messages BEGIN ` + updateFor("NEW.thread_messages") + ` END`,
		`CREATE TRIGGER IF NOT EXISTS thread_denorm_ad AFTER DELETE ON messages BEGIN ` + updateFor("OLD.thread_messages") + ` END`,
		`CREATE TRIGGER IF NOT EXISTS thread_denorm_au AFTER UPDATE OF "from", date, is_sent, thread_messages ON messages BEGIN ` + updateFor("NEW.thread_messages") + ` END`,
		`CREATE TRIGGER IF NOT EXISTS thread_denorm_au_old AFTER UPDATE OF thread_messages ON messages WHEN OLD.thread_messages != NEW.thread_messages BEGIN ` + updateFor("OLD.thread_messages") + ` END`,
	}
	for _, stmt := range triggers {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("create trigger: %w", err)
		}
	}

	if exists == 0 {
		backfill := fmt.Sprintf(
			`UPDATE threads SET last_sender = %s, last_sent_at = %s`,
			fmt.Sprintf(threadLastSenderExpr, "threads.id"),
			fmt.Sprintf(threadLastSentAtExpr, "threads.id"),
		)
		if _, err := tx.ExecContext(ctx, backfill); err != nil {
			return fmt.Errorf("backfill thread denorm: %w", err)
		}
	}
	return tx.Commit()
}
