package repo

import (
	"context"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"

	"github.com/arqueon/dux-mail/core/ent"
	"github.com/arqueon/dux-mail/core/ent/account"
	"github.com/arqueon/dux-mail/core/ent/message"
	"github.com/arqueon/dux-mail/core/ent/pendingop"
	"github.com/arqueon/dux-mail/core/ent/predicate"
	"github.com/arqueon/dux-mail/core/ent/thread"
	"github.com/arqueon/dux-mail/core/models"
)

// ThreadFilter narrows ListThreads.
type ThreadFilter struct {
	AccountID  *uuid.UUID
	UnreadOnly bool
	Starred    bool
	InboxOnly  bool
	// WithFolderUnread widens InboxOnly with unread threads that a
	// server-side filter delivered straight into a folder.
	WithFolderUnread bool
	// ArchivedOnly selects cached mail outside the inbox, excluding spam,
	// trash, drafts and snoozed threads.
	ArchivedOnly bool
	// SnoozedOnly selects threads currently snoozed, ordered by wake time.
	SnoozedOnly bool
	SentOnly    bool
	// Label keeps only threads carrying this provider label (e.g.
	// "SPAM" for the spam-review view).
	Label string
	// LabelName keeps threads carrying, in each account, the label of this
	// name (case-insensitive). Combined with AccountID it narrows to one
	// account. A name no account has matches nothing.
	LabelName string
	// ExcludeInbox drops threads still sitting in the inbox — the spam
	// view uses it so mixed threads (one spam message, thread alive in
	// the inbox) don't show up as spam.
	ExcludeInbox bool
	// Query matches literal substrings in subject, snippet, sender, or
	// message body using the local trigram index. Snoozed threads are included.
	Query  string
	Limit  int
	Offset int
}

// ListThreads returns the unified triage list, newest first. Snoozed
// threads are hidden (they come back when they wake) except when
// searching.
func (r *Repo) ListThreads(ctx context.Context, f ThreadFilter) ([]models.ThreadSummary, error) {
	q := r.client.Thread.Query().WithAccount()
	if f.SentOnly {
		q = q.WithMessages(func(m *ent.MessageQuery) {
			m.Where(message.IsSentEQ(true)).Select(message.FieldID, message.FieldDate, message.FieldSnippet, message.FieldTo).Order(ent.Desc(message.FieldDate), ent.Desc(message.FieldID))
		})
		q = q.Where(thread.LastSentAtNotNil()).Order(ent.Desc(thread.FieldLastSentAt), ent.Desc(thread.FieldID))
	} else {
		if f.SnoozedOnly {
			q = q.Order(ent.Asc(thread.FieldSnoozedUntil), ent.Desc(thread.FieldLastMessageAt), ent.Desc(thread.FieldID))
		} else {
			q = q.Order(ent.Desc(thread.FieldLastMessageAt), ent.Desc(thread.FieldID))
		}
	}
	switch {
	case f.SnoozedOnly:
		q = q.Where(thread.SnoozedUntilNotNil())
		if f.Query != "" {
			q = q.Where(searchPredicate(f.Query))
		}
	case f.Query == "":
		q = q.Where(thread.SnoozedUntilIsNil())
	default:
		q = q.Where(searchPredicate(f.Query))
	}
	if f.ArchivedOnly {
		q = q.Where(thread.InInboxEQ(false), thread.SnoozedUntilIsNil(), func(s *sql.Selector) {
			s.Where(sql.Not(sql.Or(
				sqljson.ValueContains(thread.FieldLabels, "SPAM"),
				sqljson.ValueContains(thread.FieldLabels, "TRASH"),
				sqljson.ValueContains(thread.FieldLabels, "DRAFT"),
			)))
		})
	}
	if f.AccountID != nil {
		q = q.Where(thread.HasAccountWith(account.IDEQ(*f.AccountID)))
	}
	if f.UnreadOnly {
		q = q.Where(thread.UnreadEQ(true))
	}
	if f.Starred {
		q = q.Where(thread.StarredEQ(true))
	}
	if f.InboxOnly {
		if f.WithFolderUnread {
			q = q.Where(thread.Or(thread.InInboxEQ(true), folderUnread()))
		} else {
			q = q.Where(thread.InInboxEQ(true))
		}
	}
	if f.Label != "" {
		q = q.Where(func(s *sql.Selector) {
			s.Where(sqljson.ValueContains(thread.FieldLabels, f.Label))
		})
	}
	if f.LabelName != "" {
		byAccount, err := r.LabelIDsByName(ctx, f.LabelName)
		if err != nil {
			return nil, err
		}
		var any []predicate.Thread
		for acct, id := range byAccount {
			if f.AccountID != nil && *f.AccountID != acct {
				continue
			}
			any = append(any, thread.And(
				thread.HasAccountWith(account.IDEQ(acct)),
				func(s *sql.Selector) { s.Where(sqljson.ValueContains(thread.FieldLabels, id)) },
			))
		}
		if len(any) == 0 {
			return []models.ThreadSummary{}, nil
		}
		q = q.Where(thread.Or(any...))
	}
	if f.ExcludeInbox {
		q = q.Where(thread.InInboxEQ(false))
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if f.Offset > 0 {
		q = q.Offset(f.Offset)
	}
	rows, err := q.Limit(limit).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]models.ThreadSummary, 0, len(rows))
	for _, t := range rows {
		summary := threadSummary(t)
		if f.SentOnly {
			summary.LastSender = ""
			if len(t.Edges.Messages) > 0 {
				sent := t.Edges.Messages[0]
				summary.LastMessageAt = sent.Date
				summary.Snippet = sent.Snippet
				if len(sent.To) > 0 {
					summary.Participants = sent.To
				}
			}
		}
		out = append(out, summary)
	}
	return out, nil
}

// GetThread returns one thread with its messages, oldest first.
func (r *Repo) GetThread(ctx context.Context, id int) (*models.ThreadDetail, error) {
	t, err := r.client.Thread.Query().
		Where(thread.IDEQ(id)).
		WithAccount().
		WithMessages(func(q *ent.MessageQuery) { q.Order(ent.Asc(message.FieldDate), ent.Asc(message.FieldID)) }).
		Only(ctx)
	if err != nil {
		return nil, err
	}
	d := &models.ThreadDetail{ThreadSummary: threadSummary(t)}
	for _, m := range t.Edges.Messages {
		mv := models.MessageView{
			ID:                m.ID,
			ProviderMessageID: m.ProviderMessageID,
			IsSent:            m.IsSent,
			From:              m.From,
			To:                m.To,
			Cc:                m.Cc,
			Date:              m.Date,
			Snippet:           m.Snippet,
			BodyText:          m.BodyText,
		}
		for _, a := range m.Attachments {
			mv.Attachments = append(mv.Attachments, models.AttachmentView{
				MessageID:    m.ProviderMessageID,
				AttachmentID: a.AttachmentID,
				Filename:     a.Filename,
				MimeType:     a.MimeType,
				Size:         a.Size,
			})
		}
		d.Messages = append(d.Messages, mv)
	}
	for i := len(t.Edges.Messages) - 1; i >= 0; i-- {
		if t.Edges.Messages[i].From != "" {
			d.LastSender = t.Edges.Messages[i].From
			break
		}
	}
	return d, nil
}

// UnreadCount aggregates unread inbox threads, optionally per account.
func (r *Repo) UnreadCount(ctx context.Context, accountID *uuid.UUID) (int, error) {
	q := r.client.Thread.Query().
		Where(thread.UnreadEQ(true), thread.InInboxEQ(true), thread.SnoozedUntilIsNil())
	if accountID != nil {
		q = q.Where(thread.HasAccountWith(account.IDEQ(*accountID)))
	}
	return q.Count(ctx)
}

// folderUnread matches unread threads that arrived directly in a user
// folder and still live in one (not since archived, trashed or marked spam).
func folderUnread() predicate.Thread {
	return thread.And(
		thread.UnreadEQ(true),
		thread.InInboxEQ(false),
		thread.FolderArrivalEQ(true),
		func(s *sql.Selector) {
			// Labels cover the whole thread, so one trashed message must
			// not hide a new one: look for any label besides spam/trash.
			s.Where(sql.ExprP("EXISTS (SELECT 1 FROM json_each(" + s.C(thread.FieldLabels) + ") WHERE value NOT IN ('SPAM', 'TRASH'))"))
		},
	)
}

// FolderUnreadCount counts the account's unread mail that was delivered
// straight into folders; UnreadCount does not include it.
func (r *Repo) FolderUnreadCount(ctx context.Context, accountID uuid.UUID) (int, error) {
	return r.client.Thread.Query().
		Where(folderUnread(), thread.SnoozedUntilIsNil(), thread.HasAccountWith(account.IDEQ(accountID))).
		Count(ctx)
}

// Accounts returns all accounts with their unread counters.
func (r *Repo) Accounts(ctx context.Context) ([]models.AccountView, error) {
	rows, err := r.client.Account.Query().Order(ent.Asc(account.FieldCreatedAt)).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]models.AccountView, 0, len(rows))
	for _, a := range rows {
		unread, err := r.UnreadCount(ctx, &a.ID)
		if err != nil {
			return nil, err
		}
		inFolders, err := r.FolderUnreadCount(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		authMethod, _ := a.Config["authMethod"].(string)
		var jmapView *models.JMAPSettingsView
		if a.Type == account.TypeJmap {
			jmapView = jmapSettingsView(a.Config)
		}
		out = append(out, models.AccountView{
			ID:           a.ID.String(),
			Type:         string(a.Type),
			AuthMethod:   authMethod,
			Email:        a.Email,
			DisplayName:  a.DisplayName,
			Status:       string(a.Status),
			NeedsReauth:  a.NeedsReauth,
			AuthError:    a.AuthError,
			SyncNotice:   a.SyncNotice,
			LastError:    a.LastError,
			LastSyncAt:   a.LastSyncAt,
			Unread:       unread,
			FolderUnread: inFolders,
			Capabilities: []string{},
			JMAP:         jmapView,
		})
	}
	return out, nil
}

// QueueStats counts pending ops by state.
func (r *Repo) QueueStats(ctx context.Context) (models.QueueStats, error) {
	var s models.QueueStats
	var err error
	if s.Pending, err = r.client.PendingOp.Query().Where(pendingop.StateEQ(pendingop.StatePending)).Count(ctx); err != nil {
		return s, err
	}
	if s.Inflight, err = r.client.PendingOp.Query().Where(pendingop.StateEQ(pendingop.StateInflight)).Count(ctx); err != nil {
		return s, err
	}
	if s.Failed, err = r.client.PendingOp.Query().Where(pendingop.StateEQ(pendingop.StateFailed)).Count(ctx); err != nil {
		return s, err
	}
	return s, nil
}

func threadSummary(t *ent.Thread) models.ThreadSummary {
	s := models.ThreadSummary{
		ID:               t.ID,
		ProviderThreadID: t.ProviderThreadID,
		Subject:          t.Subject,
		Snippet:          t.Snippet,
		LastMessageAt:    t.LastMessageAt,
		LastSender:       t.LastSender,
		Participants:     t.Participants,
		Unread:           t.Unread,
		Starred:          t.Starred,
		InInbox:          t.InInbox,
		SnoozedUntil:     t.SnoozedUntil,
		MessageCount:     t.MessageCount,
		HasAttachments:   t.HasAttachments,
		Labels:           t.Labels,
	}
	if t.Edges.Account != nil {
		s.AccountID = t.Edges.Account.ID.String()
	}
	return s
}

const threadQueryChunkSize = 200

// ExistingThreadIDs returns the subset of providerIDs already cached for accountID.
func (r *Repo) ExistingThreadIDs(ctx context.Context, accountID uuid.UUID, providerIDs []string) (map[string]bool, error) {
	return r.existingThreadIDsWhere(ctx, accountID, providerIDs)
}

// ExistingSentThreadIDs returns the subset of providerIDs that already have at least one cached sent message.
func (r *Repo) ExistingSentThreadIDs(ctx context.Context, accountID uuid.UUID, providerIDs []string) (map[string]bool, error) {
	return r.existingThreadIDsWhere(ctx, accountID, providerIDs, thread.LastSentAtNotNil())
}

// ExistingLabelThreadIDs returns the subset of providerIDs already cached with providerLabelID.
func (r *Repo) ExistingLabelThreadIDs(ctx context.Context, accountID uuid.UUID, providerLabelID string, providerIDs []string) (map[string]bool, error) {
	return r.existingThreadIDsWhere(ctx, accountID, providerIDs, func(s *sql.Selector) {
		s.Where(sqljson.ValueContains(thread.FieldLabels, providerLabelID))
	})
}

func (r *Repo) existingThreadIDsWhere(ctx context.Context, accountID uuid.UUID, providerIDs []string, extra ...predicate.Thread) (map[string]bool, error) {
	known := make(map[string]bool, len(providerIDs))
	if len(providerIDs) == 0 {
		return known, nil
	}
	for start := 0; start < len(providerIDs); start += threadQueryChunkSize {
		end := min(start+threadQueryChunkSize, len(providerIDs))
		q := r.client.Thread.Query().
			Where(thread.HasAccountWith(account.IDEQ(accountID)), thread.ProviderThreadIDIn(providerIDs[start:end]...))
		if len(extra) > 0 {
			q = q.Where(extra...)
		}
		rows, err := q.Select(thread.FieldProviderThreadID).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			known[row.ProviderThreadID] = true
		}
	}
	return known, nil
}

// TouchHistoryLoadedAt refreshes the retention timestamp on cached threads skipped during history backfill.
func (r *Repo) TouchHistoryLoadedAt(ctx context.Context, accountID uuid.UUID, providerIDs []string, at time.Time) error {
	if len(providerIDs) == 0 {
		return nil
	}
	for start := 0; start < len(providerIDs); start += threadQueryChunkSize {
		end := min(start+threadQueryChunkSize, len(providerIDs))
		if _, err := r.client.Thread.Update().
			Where(thread.HasAccountWith(account.IDEQ(accountID)), thread.ProviderThreadIDIn(providerIDs[start:end]...)).
			SetHistoryLoadedAt(at).
			Save(ctx); err != nil {
			return err
		}
	}
	return nil
}

// ThreadMessageIDs returns the cached provider message IDs belonging to providerThreadIDs.
func (r *Repo) ThreadMessageIDs(ctx context.Context, accountID uuid.UUID, providerThreadIDs []string) ([]string, error) {
	if len(providerThreadIDs) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(providerThreadIDs))
	for start := 0; start < len(providerThreadIDs); start += threadQueryChunkSize {
		end := min(start+threadQueryChunkSize, len(providerThreadIDs))
		rows, err := r.client.Message.Query().
			Where(message.HasThreadWith(
				thread.HasAccountWith(account.IDEQ(accountID)),
				thread.ProviderThreadIDIn(providerThreadIDs[start:end]...),
			)).
			Select(message.FieldProviderMessageID).
			All(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.ProviderMessageID != "" {
				out = append(out, row.ProviderMessageID)
			}
		}
	}
	return out, nil
}

// jmapSettingsView reads the editable JMAP settings straight from the stored
// account config (the keys written by accounts.JMAPConfig).
func jmapSettingsView(cfg map[string]any) *models.JMAPSettingsView {
	v := &models.JMAPSettingsView{RoleOverrides: map[string]string{}}
	v.PushTransport, _ = cfg["pushTransport"].(string)
	v.CACertPath, _ = cfg["caCertPath"].(string)
	v.WebmailURL, _ = cfg["webmailUrl"].(string)
	switch n := cfg["initialMailboxLimit"].(type) {
	case float64:
		v.InitialMailboxLimit = int(n)
	case int:
		v.InitialMailboxLimit = n
	}
	switch ro := cfg["roleOverrides"].(type) {
	case map[string]any:
		for k, val := range ro {
			if s, ok := val.(string); ok && s != "" {
				v.RoleOverrides[k] = s
			}
		}
	case map[string]string:
		for k, s := range ro {
			if s != "" {
				v.RoleOverrides[k] = s
			}
		}
	}
	return v
}
