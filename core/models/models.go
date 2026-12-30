// Package models holds the wire-level DTOs shared by the HTTP API and
// the IPC surface, kept separate from ent entities so storage can evolve
// without breaking the UI contract.
package models

import "time"

type AccountView struct {
	ID          string     `json:"id"`
	Type        string     `json:"type"`
	AuthMethod  string     `json:"authMethod,omitempty"`
	Email       string     `json:"email"`
	DisplayName string     `json:"displayName"`
	Status      string     `json:"status"`
	NeedsReauth bool       `json:"needsReauth"`
	AuthError   string     `json:"authError,omitempty"`
	SyncNotice  string     `json:"syncNotice,omitempty"`
	LastError   string     `json:"lastError,omitempty"`
	LastSyncAt  *time.Time `json:"lastSyncAt,omitempty"`
	Unread      int        `json:"unread"`
	// FolderUnread counts unread threads delivered straight into a folder
	// by a server-side filter. They are not part of Unread (inbox only).
	FolderUnread int `json:"folderUnread"`
	// Capabilities lists the optional features of the account's provider
	// ("labels"). Empty (never null) when the provider declares none, or
	// when the account is currently unavailable.
	Capabilities []string `json:"capabilities"`
	// JMAP carries the editable connection settings of a JMAP account
	// (nil for other providers).
	JMAP *JMAPSettingsView `json:"jmap,omitempty"`
}

// JMAPSettingsView mirrors the non-secret JMAP settings that
// accounts.jmap.updateConfig can change.
type JMAPSettingsView struct {
	PushTransport       string            `json:"pushTransport"`
	InitialMailboxLimit int               `json:"initialMailboxLimit"`
	CACertPath          string            `json:"caCertPath"`
	WebmailURL          string            `json:"webmailUrl"`
	RoleOverrides       map[string]string `json:"roleOverrides"`
}

type ThreadSummary struct {
	ID               int        `json:"id"`
	AccountID        string     `json:"accountId"`
	ProviderThreadID string     `json:"providerThreadId"`
	Subject          string     `json:"subject"`
	Snippet          string     `json:"snippet"`
	LastMessageAt    time.Time  `json:"lastMessageAt"`
	Participants     []string   `json:"participants"`
	LastSender       string     `json:"lastSender,omitempty"`
	Unread           bool       `json:"unread"`
	Starred          bool       `json:"starred"`
	InInbox          bool       `json:"inInbox"`
	SnoozedUntil     *time.Time `json:"snoozedUntil,omitempty"`
	MessageCount     int        `json:"messageCount"`
	HasAttachments   bool       `json:"hasAttachments"`
	WebLink          string     `json:"webLink,omitempty"`
	Labels           []string   `json:"labels"`
}

type AttachmentView struct {
	MessageID    string `json:"messageId,omitempty"`
	AttachmentID string `json:"attachmentId,omitempty"`
	Filename     string `json:"filename"`
	MimeType     string `json:"mimeType"`
	Size         int64  `json:"size"`
	Path         string `json:"path,omitempty"`
}

type DraftView struct {
	ID                string           `json:"id"`
	AccountID         string           `json:"accountId"`
	ProviderDraftID   string           `json:"providerDraftId,omitempty"`
	ProviderMessageID string           `json:"providerMessageId,omitempty"`
	ProviderThreadID  string           `json:"providerThreadId,omitempty"`
	ThreadID          int              `json:"threadId,omitempty"`
	InReplyTo         string           `json:"inReplyTo,omitempty"`
	From              string           `json:"from,omitempty"`
	IdentityID        string           `json:"identityId,omitempty"`
	To                []string         `json:"to"`
	Cc                []string         `json:"cc,omitempty"`
	Bcc               []string         `json:"bcc,omitempty"`
	Subject           string           `json:"subject"`
	Body              string           `json:"body"`
	HTMLBody          string           `json:"htmlBody,omitempty"`
	Format            string           `json:"format,omitempty"`
	Snippet           string           `json:"snippet"`
	UpdatedAt         time.Time        `json:"updatedAt"`
	Attachments       []AttachmentView `json:"attachments,omitempty"`
}

type MessageView struct {
	IsSent            bool      `json:"isSent"`
	ID                int       `json:"id"`
	ProviderMessageID string    `json:"providerMessageId"`
	From              string    `json:"from"`
	To                []string  `json:"to"`
	Cc                []string  `json:"cc,omitempty"`
	Date              time.Time `json:"date"`
	Snippet           string    `json:"snippet"`
	BodyText          string    `json:"bodyText"`
	// Attachments is metadata only; opening them happens in the webmail.
	Attachments []AttachmentView `json:"attachments,omitempty"`
}

type ThreadDetail struct {
	ThreadSummary
	Messages []MessageView `json:"messages"`
}

type QueueStats struct {
	Pending  int `json:"pending"`
	Inflight int `json:"inflight"`
	Failed   int `json:"failed"`
}

// AccountAPIUsage counts provider requests per billing/quota bucket for the UTC day.
type AccountAPIUsage struct {
	Light   int `json:"light"`
	Medium  int `json:"medium"`
	Premium int `json:"premium"`
	Total   int `json:"total"`
}

// APIUsageStats summarizes daily provider API usage by account and overall.
type APIUsageStats struct {
	Date     string                     `json:"date"`
	Accounts map[string]AccountAPIUsage `json:"accounts"`
	Total    AccountAPIUsage            `json:"total"`
}

type DaemonStatus struct {
	Version   string        `json:"version"`
	Commit    string        `json:"commit,omitempty"`
	BuildTime string        `json:"buildTime,omitempty"`
	Accounts  []AccountView `json:"accounts"`
	Unread    int           `json:"unread"`
	// FolderUnread sums AccountView.FolderUnread; not included in Unread.
	FolderUnread int            `json:"folderUnread"`
	Queue        QueueStats     `json:"queue"`
	DND          bool           `json:"dnd"`
	APIUsage     *APIUsageStats `json:"apiUsage,omitempty"`
}

// LabelView is one user label of one account (the cached catalog).
type LabelView struct {
	ID        string `json:"id"` // provider label ID
	AccountID string `json:"accountId"`
	Name      string `json:"name"`
	ColorBg   string `json:"colorBg"`   // "" when the label has no color
	ColorText string `json:"colorText"` // "" when the label has no color
	Monitored bool   `json:"monitored"` // listed in the account's always-synced labels
}
