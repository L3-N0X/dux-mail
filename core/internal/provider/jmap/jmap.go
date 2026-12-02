// Package jmap implements provider.Provider over RFC 8620 (JMAP Core) and
// RFC 8621 (JMAP for Mail), targeting Stalwart Mail Server, Fastmail, and
// any standards-compliant JMAP server.
package jmap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	gosync "sync"

	gojmap "git.sr.ht/~rockorager/go-jmap"
	jmapmail "git.sr.ht/~rockorager/go-jmap/mail"
	"git.sr.ht/~rockorager/go-jmap/mail/email"
	"git.sr.ht/~rockorager/go-jmap/mail/emailsubmission"
	"git.sr.ht/~rockorager/go-jmap/mail/identity"
	"git.sr.ht/~rockorager/go-jmap/mail/mailbox"
	"git.sr.ht/~rockorager/go-jmap/mail/thread"

	"github.com/arqueon/dux-mail/core/errdefs"
	"github.com/arqueon/dux-mail/core/internal/accounts"
	"github.com/arqueon/dux-mail/core/internal/mailmime"
	"github.com/arqueon/dux-mail/core/internal/provider"
)

const (
	defaultBodyCap = 32 * 1024
	pageSize       = 25
)

// Compile-time interface assertions.
var (
	_ provider.Provider          = (*Provider)(nil)
	_ provider.DraftManager      = (*Provider)(nil)
	_ provider.LabelManager      = (*Provider)(nil)
	_ provider.LabelPager        = (*Provider)(nil)
	_ provider.AttachmentFetcher = (*Provider)(nil)
	_ provider.RemoteSearcher    = (*Provider)(nil)
	_ provider.ArchivedPager     = (*Provider)(nil)
	_ provider.SentPager         = (*Provider)(nil)
	_ provider.Pusher            = (*Provider)(nil)
)

// Options configures a JMAP Provider instance.
type Options struct {
	Config accounts.JMAPConfig
	Secret string
	// BodyCapBytes truncates distilled plain-text bodies; <=0 uses 32 KiB.
	BodyCapBytes int
	// MonitoredLabels holds additional custom mailbox IDs synced alongside Inbox/Junk.
	MonitoredLabels []string
	// InitialMailboxLimit bounds how many threads per monitored mailbox are
	// fetched during an initial full sync (<=0 uses Config.InitialMailboxLimit or 200).
	InitialMailboxLimit int
	// HTTPClient optionally overrides the HTTP transport (primarily for tests).
	HTTPClient *http.Client
}

type mailboxRoles struct {
	Inbox     gojmap.ID
	Archive   gojmap.ID
	Trash     gojmap.ID
	Junk      gojmap.ID
	Sent      gojmap.ID
	Drafts    gojmap.ID
	SystemIDs map[gojmap.ID]bool
	CustomIDs map[gojmap.ID]bool
}

// Provider implements provider.Provider for one JMAP account.
// Safe for concurrent use by the sync loop and pending-op executor.
type Provider struct {
	accountID           string
	email               string
	cfg                 accounts.JMAPConfig
	client              *Client
	bodyCap             int
	monitoredLabels     []string
	initialMailboxLimit int
	syncBatchRequests   int // <=0 uses defaultSyncBatchRequests (for tests)

	mbMu    gosync.Mutex
	roles   *mailboxRoles
	identID gojmap.ID

	stateMu         gosync.Mutex
	lastEmailState  string
	lastThreadState string

	capsMu gosync.RWMutex
	caps   provider.Capability

	// Optional push tuning overrides (zero uses sensible RFC 8620 defaults).
	pushPingSeconds int
	pushIdleTimeout int64 // nanoseconds; <=0 uses 3*pingSeconds
	pushBackoffBase int64 // nanoseconds; <=0 uses 2s
}

// New constructs a JMAP Provider for the given account.
func New(accountID, emailAddr string, opts Options) (*Provider, error) {
	bodyCap := opts.BodyCapBytes
	if bodyCap <= 0 {
		bodyCap = defaultBodyCap
	}
	cli, err := NewClient(opts.Config, opts.Secret, opts.HTTPClient)
	if err != nil {
		return nil, err
	}
	mailboxLimit := opts.InitialMailboxLimit
	if mailboxLimit <= 0 {
		mailboxLimit = opts.Config.InitialMailboxLimit
	}
	if mailboxLimit <= 0 {
		mailboxLimit = defaultInitialMailboxLimit
	}
	p := &Provider{
		accountID:           accountID,
		email:               emailAddr,
		cfg:                 opts.Config,
		client:              cli,
		bodyCap:             bodyCap,
		monitoredLabels:     append([]string(nil), opts.MonitoredLabels...),
		initialMailboxLimit: mailboxLimit,
		caps:                computeCapabilities(opts.Config.ReadOnly, !opts.Config.NoSubmission, true),
	}
	cli.onSession = p.updateCapabilitiesFromSession
	return p, nil
}

func computeCapabilities(readOnly, hasSubmission, hasPush bool) provider.Capability {
	caps := provider.CapHistorySync
	if hasPush {
		caps |= provider.CapPush
	}
	if readOnly {
		return caps
	}
	caps |= provider.CapModifyFlags |
		provider.CapArchive |
		provider.CapTrash |
		provider.CapSpam |
		provider.CapUnspam |
		provider.CapLabels
	if hasSubmission {
		caps |= provider.CapSendReply | provider.CapCompose
	}
	return caps
}

func (p *Provider) updateCapabilitiesFromSession(sess *gojmap.Session, acctID gojmap.ID) {
	if sess == nil {
		return
	}
	readOnly := sessionIsReadOnly(sess, acctID)
	hasSub := sessionHasSubmission(sess, acctID)
	_, hasWS := sess.RawCapabilities["urn:ietf:params:jmap:websocket"]
	hasPush := strings.TrimSpace(sess.EventSourceURL) != "" || hasWS
	caps := computeCapabilities(readOnly, hasSub, hasPush)
	p.capsMu.Lock()
	p.caps = caps
	p.capsMu.Unlock()
}

// ProbeCapabilities fetches the JMAP session once to populate dynamic
// capabilities (isReadOnly, urn:ietf:params:jmap:submission, push support).
func (p *Provider) ProbeCapabilities(ctx context.Context) error {
	_, _, err := p.client.ensureSession(ctx)
	return classify(err)
}

func (p *Provider) ID() string { return p.accountID }

func (p *Provider) Capabilities() provider.Capability {
	p.capsMu.RLock()
	defer p.capsMu.RUnlock()
	return p.caps
}

// WebLink returns the optional user-configured webmail URL (mailbox-level;
// CapDeepLink is not declared because JMAP has no standard webmail URL scheme).
func (p *Provider) WebLink(_, _ string) (string, bool) {
	if p.cfg.WebmailURL != "" {
		return p.cfg.WebmailURL, true
	}
	return "", false
}

// fetchMailboxes executes Mailbox/get returning every mailbox in the account.
func (p *Provider) fetchMailboxes(ctx context.Context) ([]*mailbox.Mailbox, error) {
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return nil, err
	}
	req := &gojmap.Request{}
	callID := req.Invoke(&mailbox.Get{
		Account:    acctID,
		Properties: []string{"id", "name", "parentId", "role"},
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return nil, err
	}
	inv, err := findInvocation(resp, callID, "Mailbox/get")
	if err != nil {
		return nil, err
	}
	getResp, ok := inv.Args.(*mailbox.GetResponse)
	if !ok {
		return nil, fmt.Errorf("jmap: unexpected Mailbox/get response type %T", inv.Args)
	}
	return getResp.List, nil
}

// resolveMailboxes fetches and caches special-use mailbox IDs via Mailbox/get.
func (p *Provider) resolveMailboxes(ctx context.Context, forceRefresh bool) (mailboxRoles, error) {
	p.mbMu.Lock()
	if !forceRefresh && p.roles != nil {
		r := *p.roles
		p.mbMu.Unlock()
		return r, nil
	}
	p.mbMu.Unlock()

	list, err := p.fetchMailboxes(ctx)
	if err != nil {
		return mailboxRoles{}, err
	}

	r := classifyMailboxes(list)
	p.mbMu.Lock()
	p.roles = &r
	p.mbMu.Unlock()
	return r, nil
}

func classifyMailboxes(list []*mailbox.Mailbox) mailboxRoles {
	r := mailboxRoles{
		SystemIDs: map[gojmap.ID]bool{},
		CustomIDs: map[gojmap.ID]bool{},
	}
	// First pass: authoritative RFC 8621 roles.
	for _, mb := range list {
		if mb == nil {
			continue
		}
		switch mb.Role {
		case mailbox.RoleInbox:
			r.Inbox = mb.ID
		case mailbox.RoleArchive:
			r.Archive = mb.ID
		case mailbox.RoleTrash:
			r.Trash = mb.ID
		case mailbox.RoleJunk:
			r.Junk = mb.ID
		case mailbox.RoleSent:
			r.Sent = mb.ID
		case mailbox.RoleDrafts:
			r.Drafts = mb.ID
		}
		if isSystemMailboxRole(mb.Role) {
			r.SystemIDs[mb.ID] = true
		}
	}
	// Second pass: case-insensitive name fallbacks when a server omits roles.
	for _, mb := range list {
		if mb == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(mb.Name))
		switch name {
		case "inbox":
			if r.Inbox == "" {
				r.Inbox = mb.ID
			}
		case "archive", "all mail":
			if r.Archive == "" {
				r.Archive = mb.ID
			}
		case "trash", "deleted", "deleted items", "deleted messages", "bin":
			if r.Trash == "" {
				r.Trash = mb.ID
			}
		case "junk", "spam", "junk e-mail", "junk email":
			if r.Junk == "" {
				r.Junk = mb.ID
			}
		case "sent", "sent items", "sent messages", "sent mail":
			if r.Sent == "" {
				r.Sent = mb.ID
			}
		case "drafts", "draft":
			if r.Drafts == "" {
				r.Drafts = mb.ID
			}
		}
	}
	for _, id := range []gojmap.ID{r.Inbox, r.Archive, r.Trash, r.Junk, r.Sent, r.Drafts} {
		if id != "" {
			r.SystemIDs[id] = true
		}
	}
	for _, mb := range list {
		if mb != nil && mb.ID != "" && !r.SystemIDs[mb.ID] {
			r.CustomIDs[mb.ID] = true
		}
	}
	return r
}

// ensureArchiveMailbox returns the archive mailbox ID, creating an "Archive"
// mailbox on the server if none exists (RFC 8621 requires every email to
// remain in at least one mailbox).
func (p *Provider) ensureArchiveMailbox(ctx context.Context) (gojmap.ID, error) {
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return "", err
	}
	if roles.Archive != "" {
		return roles.Archive, nil
	}
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return "", err
	}
	req := &gojmap.Request{}
	callID := req.Invoke(&mailbox.Set{
		Account: acctID,
		Create: map[gojmap.ID]*mailbox.Mailbox{
			"archive": {Name: "Archive"},
		},
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return "", err
	}
	inv, err := findInvocation(resp, callID, "Mailbox/set")
	if err != nil {
		return "", err
	}
	setResp, ok := inv.Args.(*mailbox.SetResponse)
	if !ok {
		return "", fmt.Errorf("jmap: unexpected Mailbox/set response type %T", inv.Args)
	}
	if created, ok := setResp.Created["archive"]; ok && created != nil && created.ID != "" {
		p.mbMu.Lock()
		if p.roles != nil {
			p.roles.Archive = created.ID
		}
		p.mbMu.Unlock()
		return created.ID, nil
	}
	if se, ok := setResp.NotCreated["archive"]; ok && se != nil {
		return "", &setErr{Method: "Mailbox/set", ID: "archive", Err: se}
	}
	return "", errors.New("jmap: failed to create Archive mailbox")
}

// threadEmailStates resolves all email IDs belonging to threadIDs along with
// their current mailboxIds so mutations are idempotent and preserve Sent copies.
func (p *Provider) threadEmailStates(ctx context.Context, threadIDs []string) ([]*email.Email, error) {
	if len(threadIDs) == 0 {
		return nil, nil
	}
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return nil, err
	}

	var emailIDs []gojmap.ID
	if cached := provider.ThreadMessageIDsFromContext(ctx); len(cached) > 0 {
		emailIDs = make([]gojmap.ID, 0, len(cached))
		for _, id := range cached {
			if id != "" {
				emailIDs = append(emailIDs, gojmap.ID(id))
			}
		}
	}

	if len(emailIDs) == 0 {
		tids := make([]gojmap.ID, 0, len(threadIDs))
		for _, id := range threadIDs {
			tids = append(tids, gojmap.ID(id))
		}
		req := &gojmap.Request{}
		tCall := req.Invoke(&thread.Get{
			Account: acctID,
			IDs:     tids,
		})
		eCall := req.Invoke(&email.Get{
			Account:    acctID,
			Properties: []string{"id", "mailboxIds", "keywords"},
			ReferenceIDs: &gojmap.ResultReference{
				ResultOf: tCall,
				Name:     "Thread/get",
				Path:     "/list/*/emailIds",
			},
		})
		resp, err := p.client.Do(ctx, req)
		if err != nil {
			return nil, err
		}
		if _, err := findInvocation(resp, tCall, "Thread/get"); err != nil {
			return nil, err
		}
		eInv, err := findInvocation(resp, eCall, "Email/get")
		if err != nil {
			return nil, err
		}
		getResp, ok := eInv.Args.(*email.GetResponse)
		if !ok {
			return nil, fmt.Errorf("jmap: unexpected Email/get response type %T", eInv.Args)
		}
		return getResp.List, nil
	}

	req := &gojmap.Request{}
	eCall := req.Invoke(&email.Get{
		Account:    acctID,
		IDs:        emailIDs,
		Properties: []string{"id", "mailboxIds", "keywords"},
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return nil, err
	}
	eInv, err := findInvocation(resp, eCall, "Email/get")
	if err != nil {
		return nil, err
	}
	getResp, ok := eInv.Args.(*email.GetResponse)
	if !ok {
		return nil, fmt.Errorf("jmap: unexpected Email/get response type %T", eInv.Args)
	}
	return getResp.List, nil
}

// applyEmailPatches executes Email/set updates in chunks.
func (p *Provider) applyEmailPatches(ctx context.Context, updates map[gojmap.ID]gojmap.Patch) error {
	if len(updates) == 0 {
		return nil
	}
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return err
	}
	const chunkSize = 50
	ids := make([]gojmap.ID, 0, len(updates))
	for id := range updates {
		ids = append(ids, id)
	}
	for start := 0; start < len(ids); start += chunkSize {
		end := min(start+chunkSize, len(ids))
		batch := make(map[gojmap.ID]gojmap.Patch, end-start)
		for _, id := range ids[start:end] {
			batch[id] = updates[id]
		}
		req := &gojmap.Request{}
		callID := req.Invoke(&email.Set{
			Account: acctID,
			Update:  batch,
		})
		resp, err := p.client.Do(ctx, req)
		if err != nil {
			return err
		}
		inv, err := findInvocation(resp, callID, "Email/set")
		if err != nil {
			return err
		}
		setResp, ok := inv.Args.(*email.SetResponse)
		if !ok {
			return fmt.Errorf("jmap: unexpected Email/set response type %T", inv.Args)
		}
		for id, se := range setResp.NotUpdated {
			if se != nil && se.Type == "notFound" {
				// Message vanished remotely — treat as idempotent.
				continue
			}
			if se != nil {
				return &setErr{Method: "Email/set", ID: string(id), Err: se}
			}
		}
	}
	return nil
}

// ModifyFlags toggles $seen (inverted from FlagUnread) and $flagged on every
// non-draft message of the target threads.
func (p *Provider) ModifyFlags(ctx context.Context, threadIDs []string, add, remove []provider.Flag) error {
	patch := gojmap.Patch{}
	for _, f := range add {
		switch f {
		case provider.FlagUnread:
			patch["keywords/$seen"] = nil
		case provider.FlagStarred:
			patch["keywords/$flagged"] = true
		default:
			return errdefs.Wrap(errdefs.KindPermanent, fmt.Errorf("jmap: unsupported flag %q", f))
		}
	}
	for _, f := range remove {
		switch f {
		case provider.FlagUnread:
			patch["keywords/$seen"] = true
		case provider.FlagStarred:
			patch["keywords/$flagged"] = nil
		default:
			return errdefs.Wrap(errdefs.KindPermanent, fmt.Errorf("jmap: unsupported flag %q", f))
		}
	}
	if len(patch) == 0 || len(threadIDs) == 0 {
		return nil
	}

	msgs, err := p.threadEmailStates(ctx, threadIDs)
	if err != nil {
		return classify(err)
	}
	updates := make(map[gojmap.ID]gojmap.Patch, len(msgs))
	for _, m := range msgs {
		if m.Keywords["$draft"] {
			continue
		}
		cp := make(gojmap.Patch, len(patch))
		for k, v := range patch {
			cp[k] = v
		}
		updates[m.ID] = cp
	}
	return classify(p.applyEmailPatches(ctx, updates))
}

// Archive moves inbox messages in the target threads out of Inbox and into Archive.
func (p *Provider) Archive(ctx context.Context, threadIDs []string) error {
	if len(threadIDs) == 0 {
		return nil
	}
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return classify(err)
	}
	if roles.Inbox == "" {
		return errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: account has no Inbox mailbox"))
	}
	archiveID := roles.Archive
	if archiveID == "" {
		archiveID, err = p.ensureArchiveMailbox(ctx)
		if err != nil {
			return classify(err)
		}
	}
	msgs, err := p.threadEmailStates(ctx, threadIDs)
	if err != nil {
		return classify(err)
	}
	updates := map[gojmap.ID]gojmap.Patch{}
	for _, m := range msgs {
		if m.Keywords["$draft"] || !m.MailboxIDs[roles.Inbox] {
			continue
		}
		patch := gojmap.Patch{
			"mailboxIds/" + escapePointerSegment(string(roles.Inbox)): nil,
			"mailboxIds/" + escapePointerSegment(string(archiveID)):   true,
		}
		updates[m.ID] = patch
	}
	return classify(p.applyEmailPatches(ctx, updates))
}

// Unarchive moves archived messages of the target threads back into Inbox.
func (p *Provider) Unarchive(ctx context.Context, threadIDs []string) error {
	if len(threadIDs) == 0 {
		return nil
	}
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return classify(err)
	}
	if roles.Inbox == "" {
		return errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: account has no Inbox mailbox"))
	}
	msgs, err := p.threadEmailStates(ctx, threadIDs)
	if err != nil {
		return classify(err)
	}
	updates := map[gojmap.ID]gojmap.Patch{}
	for _, m := range msgs {
		if m.Keywords["$draft"] || m.MailboxIDs[roles.Inbox] {
			continue
		}
		if roles.Archive != "" && m.MailboxIDs[roles.Archive] {
			updates[m.ID] = gojmap.Patch{
				"mailboxIds/" + escapePointerSegment(string(roles.Archive)): nil,
				"mailboxIds/" + escapePointerSegment(string(roles.Inbox)):   true,
			}
		} else if roles.Sent == "" || !m.MailboxIDs[roles.Sent] {
			updates[m.ID] = gojmap.Patch{
				"mailboxIds/" + escapePointerSegment(string(roles.Inbox)): true,
			}
		}
	}
	return classify(p.applyEmailPatches(ctx, updates))
}

// Trash moves every non-draft message of the target threads into Trash.
// Permanent deletion (Email/set destroy) is intentionally never used.
func (p *Provider) Trash(ctx context.Context, threadIDs []string) error {
	if len(threadIDs) == 0 {
		return nil
	}
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return classify(err)
	}
	if roles.Trash == "" {
		return errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: account has no Trash mailbox"))
	}
	msgs, err := p.threadEmailStates(ctx, threadIDs)
	if err != nil {
		return classify(err)
	}
	updates := map[gojmap.ID]gojmap.Patch{}
	for _, m := range msgs {
		if m.Keywords["$draft"] {
			continue
		}
		if len(m.MailboxIDs) == 1 && m.MailboxIDs[roles.Trash] {
			continue
		}
		updates[m.ID] = gojmap.Patch{
			"mailboxIds": map[gojmap.ID]bool{roles.Trash: true},
		}
	}
	return classify(p.applyEmailPatches(ctx, updates))
}

// Spam moves the target threads into the Junk/Spam mailbox.
func (p *Provider) Spam(ctx context.Context, threadIDs []string) error {
	if len(threadIDs) == 0 {
		return nil
	}
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return classify(err)
	}
	if roles.Junk == "" {
		return errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: account has no Junk/Spam mailbox"))
	}
	msgs, err := p.threadEmailStates(ctx, threadIDs)
	if err != nil {
		return classify(err)
	}
	updates := map[gojmap.ID]gojmap.Patch{}
	for _, m := range msgs {
		if m.Keywords["$draft"] {
			continue
		}
		if len(m.MailboxIDs) == 1 && m.MailboxIDs[roles.Junk] {
			continue
		}
		updates[m.ID] = gojmap.Patch{
			"mailboxIds": map[gojmap.ID]bool{roles.Junk: true},
		}
	}
	return classify(p.applyEmailPatches(ctx, updates))
}

// Unspam rescues the target threads from Junk/Spam back to Inbox.
func (p *Provider) Unspam(ctx context.Context, threadIDs []string) error {
	if len(threadIDs) == 0 {
		return nil
	}
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return classify(err)
	}
	if roles.Inbox == "" || roles.Junk == "" {
		return errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: account lacks Inbox or Junk mailbox"))
	}
	msgs, err := p.threadEmailStates(ctx, threadIDs)
	if err != nil {
		return classify(err)
	}
	updates := map[gojmap.ID]gojmap.Patch{}
	for _, m := range msgs {
		if m.Keywords["$draft"] || !m.MailboxIDs[roles.Junk] {
			continue
		}
		updates[m.ID] = gojmap.Patch{
			"mailboxIds/" + escapePointerSegment(string(roles.Junk)):  nil,
			"mailboxIds/" + escapePointerSegment(string(roles.Inbox)): true,
		}
	}
	return classify(p.applyEmailPatches(ctx, updates))
}

// resolveIdentityID finds the JMAP Identity ID matching this account's email.
func (p *Provider) resolveIdentityID(ctx context.Context) (gojmap.ID, error) {
	p.mbMu.Lock()
	if p.identID != "" {
		id := p.identID
		p.mbMu.Unlock()
		return id, nil
	}
	p.mbMu.Unlock()

	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return "", err
	}
	req := &gojmap.Request{}
	callID := req.Invoke(&identity.Get{Account: acctID})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return "", err
	}
	inv, err := findInvocation(resp, callID, "Identity/get")
	if err != nil {
		return "", err
	}
	getResp, ok := inv.Args.(*identity.GetResponse)
	if !ok {
		return "", fmt.Errorf("jmap: unexpected Identity/get response type %T", inv.Args)
	}
	if len(getResp.List) == 0 {
		return "", errors.New("jmap: no sending identity configured on server")
	}

	var matched gojmap.ID
	emailLower := strings.ToLower(strings.TrimSpace(p.email))
	domain := ""
	if at := strings.LastIndex(emailLower, "@"); at >= 0 {
		domain = emailLower[at:]
	}
	for _, id := range getResp.List {
		if strings.EqualFold(id.Email, emailLower) {
			matched = id.ID
			break
		}
		if matched == "" && domain != "" && strings.EqualFold(id.Email, "*"+domain) {
			matched = id.ID
		}
	}
	if matched == "" {
		matched = getResp.List[0].ID
	}

	p.mbMu.Lock()
	p.identID = matched
	p.mbMu.Unlock()
	return matched, nil
}

// submitRawMIME uploads raw RFC 5322 bytes as a blob, imports the email, and
// submits it via EmailSubmission/set (atomically moving from Drafts to Sent
// on success per RFC 8621 Section 7.5).
func (p *Provider) submitRawMIME(ctx context.Context, raw []byte) error {
	canSubmit, err := p.client.HasSubmission(ctx)
	if err != nil {
		return classify(err)
	}
	if !canSubmit {
		return errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: server does not advertise urn:ietf:params:jmap:submission"))
	}
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return classify(err)
	}
	identID, err := p.resolveIdentityID(ctx)
	if err != nil {
		return classify(err)
	}
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return classify(err)
	}

	uploaded, err := p.client.UploadBlob(ctx, "message/rfc822", raw)
	if err != nil {
		return classify(err)
	}

	importMailbox := roles.Drafts
	keywords := map[string]bool{"$seen": true, "$draft": true}
	var onSuccess map[gojmap.ID]gojmap.Patch

	if roles.Drafts != "" && roles.Sent != "" && roles.Drafts != roles.Sent {
		onSuccess = map[gojmap.ID]gojmap.Patch{
			"#sub": {
				"mailboxIds/" + escapePointerSegment(string(roles.Drafts)): nil,
				"mailboxIds/" + escapePointerSegment(string(roles.Sent)):   true,
				"keywords/$draft": nil,
			},
		}
	} else {
		// Fallback when Drafts or Sent isn't distinct: import straight into Sent (or Inbox).
		if roles.Sent != "" {
			importMailbox = roles.Sent
		} else if roles.Inbox != "" {
			importMailbox = roles.Inbox
		}
		keywords = map[string]bool{"$seen": true}
	}
	if importMailbox == "" {
		return errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: no target mailbox available for outgoing email"))
	}

	req := &gojmap.Request{}
	impCall := req.Invoke(&email.Import{
		Account: acctID,
		Emails: map[string]*email.EmailImport{
			"msg": {
				BlobID:     uploaded.ID,
				MailboxIDs: map[gojmap.ID]bool{importMailbox: true},
				Keywords:   keywords,
			},
		},
	})
	subCall := req.Invoke(&emailsubmission.Set{
		Account: acctID,
		Create: map[gojmap.ID]*emailsubmission.EmailSubmission{
			"sub": {
				IdentityID: identID,
				EmailID:    "#msg",
			},
		},
		OnSuccessUpdateEmail: onSuccess,
	})

	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return classify(err)
	}
	impInv, err := findInvocation(resp, impCall, "Email/import")
	if err != nil {
		return classify(err)
	}
	if impResp, ok := impInv.Args.(*email.ImportResponse); ok {
		if se, failed := impResp.NotCreated["msg"]; failed && se != nil {
			return classify(&setErr{Method: "Email/import", ID: "msg", Err: se})
		}
	}
	subInv, err := findInvocation(resp, subCall, "EmailSubmission/set")
	if err != nil {
		return classify(err)
	}
	if subResp, ok := subInv.Args.(*emailsubmission.SetResponse); ok {
		if se, failed := subResp.NotCreated["sub"]; failed && se != nil {
			return classify(&setErr{Method: "EmailSubmission/set", ID: "sub", Err: se})
		}
	}
	return nil
}

// SendReply builds a threaded MIME reply via mailmime and submits it over JMAP.
func (p *Provider) SendReply(ctx context.Context, threadID string, r provider.ReplyDraft) error {
	if r.InReplyToMessageID == "" {
		return errdefs.Wrap(errdefs.KindPermanent, errors.New("jmap: InReplyToMessageID is required for reply"))
	}
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return classify(err)
	}
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return classify(err)
	}

	req := &gojmap.Request{}
	callID := req.Invoke(&email.Get{
		Account:    acctID,
		IDs:        []gojmap.ID{gojmap.ID(r.InReplyToMessageID)},
		Properties: []string{"id", "messageId", "references", "from", "to", "cc", "replyTo", "subject", "receivedAt", "sentAt", "mailboxIds"},
	})
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return classify(err)
	}
	inv, err := findInvocation(resp, callID, "Email/get")
	if err != nil {
		return classify(err)
	}
	getResp, ok := inv.Args.(*email.GetResponse)
	if !ok || len(getResp.List) == 0 {
		return errdefs.Wrap(errdefs.KindPermanent, fmt.Errorf("jmap: original message %s not found", r.InReplyToMessageID))
	}
	orig := p.messageDelta(getResp.List[0], roles)
	raw, err := mailmime.BuildReply(orig, p.email, r)
	if err != nil {
		return errdefs.Wrap(errdefs.KindPermanent, err)
	}
	return p.submitRawMIME(ctx, raw)
}

// Compose builds a new RFC 5322 message via mailmime and submits it over JMAP.
func (p *Provider) Compose(ctx context.Context, m provider.ComposeDraft) error {
	raw, err := mailmime.BuildCompose(p.email, m)
	if err != nil {
		return errdefs.Wrap(errdefs.KindPermanent, err)
	}
	return p.submitRawMIME(ctx, raw)
}

// FetchAttachment downloads an attachment blob by blobId (stored as
// AttachmentMeta.AttachmentID), falling back to filename lookup on the message
// when attachmentID is empty.
func (p *Provider) FetchAttachment(ctx context.Context, messageID, attachmentID, filename string) ([]byte, error) {
	blobID := gojmap.ID(strings.TrimSpace(attachmentID))
	mimeType := "application/octet-stream"
	if blobID == "" && messageID != "" {
		acctID, err := p.client.AccountID(ctx)
		if err != nil {
			return nil, classify(err)
		}
		req := &gojmap.Request{}
		callID := req.Invoke(&email.Get{
			Account:        acctID,
			IDs:            []gojmap.ID{gojmap.ID(messageID)},
			Properties:     []string{"id", "attachments"},
			BodyProperties: []string{"blobId", "name", "type"},
		})
		resp, err := p.client.Do(ctx, req)
		if err != nil {
			return nil, classify(err)
		}
		inv, err := findInvocation(resp, callID, "Email/get")
		if err != nil {
			return nil, classify(err)
		}
		if getResp, ok := inv.Args.(*email.GetResponse); ok && len(getResp.List) > 0 {
			for _, att := range getResp.List[0].Attachments {
				if strings.EqualFold(att.Name, filename) || filename == "" {
					blobID = att.BlobID
					if att.Type != "" {
						mimeType = att.Type
					}
					if filename == "" {
						filename = att.Name
					}
					break
				}
			}
		}
	}
	if blobID == "" {
		return nil, errdefs.Wrap(errdefs.KindPermanent, fmt.Errorf("jmap: attachment %q not found", filename))
	}
	raw, err := p.client.DownloadBlob(ctx, blobID, filename, mimeType)
	return raw, classify(err)
}

// SearchRemote implements provider.RemoteSearcher via JMAP Email/query text filter.
func (p *Provider) SearchRemote(ctx context.Context, query string, limit int) (provider.Changes, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return provider.Changes{Backfill: true}, nil
	}
	if limit <= 0 {
		limit = 50
	}
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return provider.Changes{}, classify(err)
	}
	threadIDs, _, err := p.queryThreads(ctx, &email.FilterCondition{Text: query}, 0, uint64(limit))
	if err != nil {
		return provider.Changes{}, classify(err)
	}
	unknown := provider.FilterUnknownThreads(ctx, threadIDs)
	deltas, _, _, err := p.fetchThreads(ctx, unknown, roles)
	if err != nil {
		return provider.Changes{}, classify(err)
	}
	return provider.Changes{Backfill: true, Upserted: deltas}, nil
}

type pageCursor struct {
	Account  string `json:"account"`
	Position int64  `json:"position"`
}

func encodePageCursor(account string, pos int64) string {
	raw, _ := json.Marshal(pageCursor{Account: account, Position: pos})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodePageCursor(account, token string) (int64, error) {
	if token == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return 0, errors.New("invalid page cursor")
	}
	var c pageCursor
	if err := json.Unmarshal(raw, &c); err != nil || c.Account != account || c.Position < 0 {
		return 0, errors.New("invalid page cursor")
	}
	return c.Position, nil
}

// ArchivedPage implements provider.ArchivedPager, returning one page of
// archived threads newest-first.
func (p *Provider) ArchivedPage(ctx context.Context, pageToken string) (provider.Changes, string, error) {
	pos, err := decodePageCursor(p.accountID, pageToken)
	if err != nil {
		return provider.Changes{}, pageToken, errdefs.Wrap(errdefs.KindPermanent, err)
	}
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return provider.Changes{}, pageToken, classify(err)
	}
	var filter email.Filter
	if roles.Archive != "" {
		filter = &email.FilterCondition{InMailbox: roles.Archive}
	} else {
		var exclude []gojmap.ID
		for _, id := range []gojmap.ID{roles.Inbox, roles.Trash, roles.Junk, roles.Drafts, roles.Sent} {
			if id != "" {
				exclude = append(exclude, id)
			}
		}
		filter = &email.FilterCondition{InMailboxOtherThan: exclude}
	}
	return p.fetchMailboxPage(ctx, filter, pos, roles)
}

// SentPage implements provider.SentPager, returning one page of sent threads
// newest-first.
func (p *Provider) SentPage(ctx context.Context, pageToken string) (provider.Changes, string, error) {
	pos, err := decodePageCursor(p.accountID, pageToken)
	if err != nil {
		return provider.Changes{}, pageToken, errdefs.Wrap(errdefs.KindPermanent, err)
	}
	roles, err := p.resolveMailboxes(ctx, false)
	if err != nil {
		return provider.Changes{}, pageToken, classify(err)
	}
	if roles.Sent == "" {
		return provider.Changes{Backfill: true}, "", nil
	}
	return p.fetchMailboxPage(ctx, &email.FilterCondition{InMailbox: roles.Sent}, pos, roles)
}

func (p *Provider) fetchMailboxPage(ctx context.Context, filter email.Filter, pos int64, roles mailboxRoles) (provider.Changes, string, error) {
	threadIDs, rawCount, err := p.queryThreads(ctx, filter, pos, pageSize)
	if err != nil {
		return provider.Changes{}, encodePageCursor(p.accountID, pos), classify(err)
	}
	unknown := provider.FilterUnknownThreads(ctx, threadIDs)
	deltas, _, _, err := p.fetchThreads(ctx, unknown, roles)
	if err != nil {
		return provider.Changes{}, encodePageCursor(p.accountID, pos), classify(err)
	}
	nextToken := ""
	if rawCount >= pageSize {
		nextToken = encodePageCursor(p.accountID, pos+int64(rawCount))
	}
	return provider.Changes{Backfill: true, Upserted: deltas}, nextToken, nil
}

// escapePointerSegment escapes a single JSON Pointer token per RFC 6901
// (~ -> ~0, / -> ~1) for JMAP PatchObject paths like "mailboxIds/<id>".
func escapePointerSegment(s string) string {
	return strings.NewReplacer("~", "~0", "/", "~1").Replace(s)
}

// formatAddress formats a go-jmap mail.Address into Dux Mail's display string.
func formatAddress(a *jmapmail.Address) string {
	if a == nil {
		return ""
	}
	name := strings.TrimSpace(a.Name)
	addr := strings.TrimSpace(a.Email)
	if name == "" {
		return addr
	}
	if addr == "" {
		return name
	}
	return fmt.Sprintf("%s <%s>", name, addr)
}

func formatAddresses(list []*jmapmail.Address) []string {
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, a := range list {
		if s := formatAddress(a); s != "" {
			out = append(out, s)
		}
	}
	return out
}
