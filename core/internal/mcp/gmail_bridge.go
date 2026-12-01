package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arqueon/dux-mail/core/internal/gmailmcp"
	"github.com/arqueon/dux-mail/core/internal/mailmime"
	"github.com/arqueon/dux-mail/core/internal/mailtext"
	"github.com/arqueon/dux-mail/core/internal/oauth"
	"github.com/arqueon/dux-mail/core/models"
)

const (
	maxMCPAttachmentBytes = 25 * 1024 * 1024
	pendingApprovalTTL    = 5 * time.Minute
)

type blockedGmailAccount struct {
	AccountID string
	Email     string
	Reason    string
}

type accountPartition struct {
	all          []models.AccountView
	gmailMCP     []models.AccountView
	daemon       []models.AccountView
	blocked      []blockedGmailAccount
	autoFallback []string
}

func (p accountPartition) complianceWarnings() []string {
	var out []string
	for _, b := range p.blocked {
		out = append(out, fmt.Sprintf("skipped Gmail account %s in official MCP mode: %s", b.Email, b.Reason))
	}
	for _, w := range p.autoFallback {
		out = append(out, w)
	}
	return out
}

func (p accountPartition) blockedError() error {
	if len(p.blocked) == 0 {
		return nil
	}
	if len(p.blocked) == 1 {
		b := p.blocked[0]
		return fmt.Errorf("Gmail account %s cannot use legacy REST in official MCP mode: %s", b.Email, b.Reason)
	}
	var details []string
	for _, b := range p.blocked {
		details = append(details, fmt.Sprintf("%s (%s)", b.Email, b.Reason))
	}
	return fmt.Errorf("Gmail accounts require official Google Workspace MCP auth setup: %s", strings.Join(details, "; "))
}

func (s *Server) gmailStatusForAccount(acct models.AccountView) gmailmcp.AccountAuthStatus {
	if s.gmailGateway == nil {
		return gmailmcp.AccountAuthStatus{
			Status:  "missing_agent_client",
			Message: "Gmail MCP gateway is not initialized; run 'dmail mcp auth guide'",
		}
	}
	return s.gmailGateway.AccountStatus(acct.ID, acct.Email)
}

func (s *Server) effectiveGmailEndpoint(acct oauth.AgentAccount) string {
	if s.gmailEndpoint != "" && !strings.EqualFold(s.gmailEndpoint, "auto") {
		return s.gmailEndpoint
	}
	if strings.TrimSpace(acct.Endpoint) != "" && !strings.EqualFold(acct.Endpoint, "auto") {
		return acct.Endpoint
	}
	if s.gmailGateway != nil {
		if def := s.gmailGateway.DefaultEndpoint(); def != "" && !strings.EqualFold(def, "auto") {
			return def
		}
	}
	if !s.mode.allowsSendAndTrash() {
		return gmailmcp.EndpointV1Self
	}
	return gmailmcp.EndpointV1
}

func (s *Server) enrichAccountsForMCP(accounts []models.AccountView) []models.AccountView {
	if s.gmailBackend == GmailBackendLegacy {
		return accounts
	}
	out := make([]models.AccountView, 0, len(accounts))
	for _, a := range accounts {
		if a.Type == "gmail" {
			if !slices.Contains(a.Capabilities, "labels") {
				a.Capabilities = append(append([]string(nil), a.Capabilities...), "labels")
			}
			st := s.gmailStatusForAccount(a)
			if !st.Ready && s.gmailBackend == GmailBackendOfficial {
				a.Status = st.Status
				if a.AuthError == "" {
					a.AuthError = st.Message
				}
			}
		}
		out = append(out, a)
	}
	return out
}

func (s *Server) partitionAccounts(ctx context.Context, accountRef string) (accountPartition, error) {
	var part accountPartition
	all, err := s.fetchAccounts(ctx)
	if err != nil {
		return part, err
	}
	part.all = all

	var targets []models.AccountView
	if strings.TrimSpace(accountRef) != "" {
		id, rerr := s.resolveAccountID(ctx, accountRef)
		if rerr != nil {
			return part, rerr
		}
		for _, a := range all {
			if a.ID == id || strings.EqualFold(a.Email, strings.TrimSpace(accountRef)) {
				targets = append(targets, a)
			}
		}
		if len(targets) == 0 {
			return part, fmt.Errorf("no configured account matches %q (call list_accounts)", accountRef)
		}
	} else {
		targets = all
	}

	for _, a := range targets {
		if a.Type != "gmail" || s.gmailBackend == GmailBackendLegacy {
			part.daemon = append(part.daemon, a)
			continue
		}
		st := s.gmailStatusForAccount(a)
		if st.Ready {
			part.gmailMCP = append(part.gmailMCP, a)
			continue
		}
		if s.gmailBackend == GmailBackendAuto {
			part.daemon = append(part.daemon, a)
			part.autoFallback = append(part.autoFallback,
				fmt.Sprintf("complianceWarning: Gmail account %s fell back to legacy REST cache (%s)", a.Email, st.Message))
			continue
		}
		part.blocked = append(part.blocked, blockedGmailAccount{
			AccountID: a.ID,
			Email:     a.Email,
			Reason:    st.Message,
		})
	}

	if strings.TrimSpace(accountRef) != "" && len(part.gmailMCP) == 0 && len(part.daemon) == 0 && len(part.blocked) > 0 {
		return part, part.blockedError()
	}
	if len(part.gmailMCP) == 0 && len(part.daemon) == 0 && len(part.blocked) > 0 {
		return part, part.blockedError()
	}
	return part, nil
}

// --- Scoped thread & draft references ---------------------------------

type threadRef struct {
	raw          any
	isLocal      bool
	localID      int
	isGmailMCP   bool
	accountEmail string
	providerID   string
}

func parseThreadRef(raw any) (threadRef, error) {
	switch v := raw.(type) {
	case int:
		if v <= 0 {
			return threadRef{}, fmt.Errorf("invalid thread ID %d", v)
		}
		return threadRef{raw: raw, isLocal: true, localID: v}, nil
	case float64:
		if v <= 0 || v != float64(int(v)) {
			return threadRef{}, fmt.Errorf("invalid numeric thread ID %v", v)
		}
		return threadRef{raw: raw, isLocal: true, localID: int(v)}, nil
	case json.Number:
		n, err := v.Int64()
		if err != nil || n <= 0 {
			return threadRef{}, fmt.Errorf("invalid thread ID %q", v.String())
		}
		return threadRef{raw: raw, isLocal: true, localID: int(n)}, nil
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return threadRef{}, errors.New("threadId cannot be empty")
		}
		if email, pid, ok := gmailmcp.ParseScopedID(trimmed); ok {
			return threadRef{
				raw:          raw,
				isGmailMCP:   true,
				accountEmail: email,
				providerID:   pid,
			}, nil
		}
		if n, err := strconv.Atoi(trimmed); err == nil && n > 0 && isAllASCII(trimmed) {
			return threadRef{raw: raw, isLocal: true, localID: n}, nil
		}
		return threadRef{raw: raw, isGmailMCP: true, providerID: trimmed}, nil
	default:
		return threadRef{}, fmt.Errorf("threadId must be a scoped string ID ('gm:<email>:<id>') or positive integer")
	}
}

func isAllASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func parseThreadRefList(args map[string]any, key string) ([]threadRef, error) {
	raw, ok := args[key]
	if !ok {
		return nil, fmt.Errorf("missing required array %q", key)
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil, fmt.Errorf("%q must be a non-empty array of thread IDs", key)
	}
	out := make([]threadRef, 0, len(arr))
	for _, item := range arr {
		ref, err := parseThreadRef(item)
		if err != nil {
			return nil, fmt.Errorf("invalid thread ID in %q: %w", key, err)
		}
		out = append(out, ref)
	}
	return out, nil
}

func (s *Server) rememberThreadAccount(providerThreadID, accountEmail string) {
	if providerThreadID == "" || accountEmail == "" {
		return
	}
	s.seenThreadAcctMu.Lock()
	if s.seenThreadAccount == nil {
		s.seenThreadAccount = map[string]string{}
	}
	s.seenThreadAccount[providerThreadID] = strings.ToLower(strings.TrimSpace(accountEmail))
	s.seenThreadAcctMu.Unlock()
}

func (s *Server) resolveGmailAccountForRef(ctx context.Context, emailHint, accountArg, bareProviderID string) (string, error) {
	if strings.TrimSpace(emailHint) != "" {
		return strings.ToLower(strings.TrimSpace(emailHint)), nil
	}
	if strings.TrimSpace(accountArg) != "" {
		accounts, err := s.fetchAccounts(ctx)
		if err != nil {
			return "", err
		}
		id, err := s.resolveAccountID(ctx, accountArg)
		if err != nil {
			return "", err
		}
		for _, a := range accounts {
			if a.ID == id {
				if a.Type != "gmail" {
					return "", fmt.Errorf("account %s is not a Gmail account", a.Email)
				}
				return strings.ToLower(a.Email), nil
			}
		}
	}
	if bareProviderID != "" {
		s.seenThreadAcctMu.Lock()
		seenEmail := s.seenThreadAccount[bareProviderID]
		s.seenThreadAcctMu.Unlock()
		if seenEmail != "" {
			return seenEmail, nil
		}
	}
	if s.gmailGateway != nil {
		accts, _ := s.gmailGateway.Accounts()
		if len(accts) == 1 {
			return strings.ToLower(accts[0].Email), nil
		}
		if len(accts) > 1 {
			var emails []string
			for _, a := range accts {
				emails = append(emails, a.Email)
			}
			return "", fmt.Errorf("multiple Gmail accounts configured (%s); pass scoped 'gm:<email>:<id>' or specify 'account'", strings.Join(emails, ", "))
		}
	}
	return "", errors.New("no Gmail account authorized for Google Workspace MCP; run 'dmail mcp auth login'")
}

func (s *Server) gmailClient(ctx context.Context, accountEmail string) (*gmailmcp.Client, oauth.AgentAccount, string, error) {
	if s.gmailGateway == nil {
		return nil, oauth.AgentAccount{}, "", errors.New("Gmail MCP gateway is not configured")
	}
	accts, err := s.gmailGateway.Accounts()
	if err != nil {
		return nil, oauth.AgentAccount{}, "", err
	}
	var acct oauth.AgentAccount
	found := false
	for _, a := range accts {
		if strings.EqualFold(a.Email, accountEmail) || a.AccountID == accountEmail {
			acct = a
			found = true
			break
		}
	}
	if !found {
		return nil, oauth.AgentAccount{}, "", fmt.Errorf("Gmail account %q is not authorized for Google Workspace MCP; run 'dmail mcp auth login'", accountEmail)
	}
	ep := s.effectiveGmailEndpoint(acct)
	return s.gmailGateway.ClientFor(ctx, acct.Email, ep)
}

func (s *Server) ensureNumericLocalIDAllowed(ctx context.Context, localID int) error {
	if s.gmailBackend == GmailBackendLegacy {
		return nil
	}
	if s.invoker == nil {
		return fmt.Errorf("numeric threadId %d requires a daemon connection; for Gmail use the scoped ID ('gm:<email>:<id>') from list_threads or search_mail", localID)
	}
	if s.gmailBackend != GmailBackendOfficial {
		return nil
	}
	accounts, err := s.fetchAccounts(ctx)
	if err == nil {
		hasNonGmail := false
		for _, a := range accounts {
			if a.Type != "gmail" {
				hasNonGmail = true
				break
			}
		}
		if !hasNonGmail && len(accounts) > 0 {
			return fmt.Errorf("numeric local threadId %d cannot be used in official Gmail MCP mode; use the 'gm:<email>:<id>' threadId returned by list_threads or search_mail", localID)
		}
	}
	return nil
}

// inspectLocalThreadAccount checks that a numeric local thread ID in a mixed
// daemon setup does not belong to an official-mode Gmail account.
func (s *Server) checkLocalThreadOwnership(ctx context.Context, detail models.ThreadDetail) error {
	if s.gmailBackend != GmailBackendOfficial {
		return nil
	}
	accounts, _ := s.fetchAccounts(ctx)
	for _, a := range accounts {
		if a.ID == detail.AccountID && a.Type == "gmail" {
			return fmt.Errorf("threadId %d belongs to Gmail account %s; in official MCP mode pass %q instead of a numeric local SQLite ID",
				detail.ID, a.Email, gmailmcp.FormatScopedID(a.Email, detail.ProviderThreadID))
		}
	}
	return nil
}

// --- List & Search Federation -----------------------------------------

func (s *Server) listThreadsFederated(ctx context.Context, args map[string]any) (any, error) {
	acctArg := strArg(args, "account")
	part, err := s.partitionAccounts(ctx, acctArg)
	if err != nil {
		return nil, err
	}

	labelArg := strArg(args, "label")
	view := strings.ToLower(strArg(args, "view"))
	if view == "" {
		view = "inbox"
		if labelArg != "" {
			view = "all"
		}
	}
	switch view {
	case "inbox", "unread", "starred", "snoozed", "archived", "sent", "spam", "all":
	default:
		return nil, fmt.Errorf("invalid view %q", view)
	}

	limit := intArg(args, "limit", 25)
	if limit <= 0 {
		limit = 25
	} else if limit > 100 {
		limit = 100
	}
	offset := max(0, intArg(args, "offset", 0))
	query := strArg(args, "query")
	pageToken := strArg(args, "pageToken")

	if len(part.gmailMCP) == 0 {
		return s.listThreadsDaemon(ctx, args, part, view, labelArg, query, limit, offset)
	}

	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		firstErr error
		allRows  []struct {
			item map[string]any
			at   time.Time
		}
		pageTokens        = map[string]string{}
		omittedByAc       = map[string]gmailmcp.OmittedContentSummary{}
		approvalsRequired []map[string]any
	)

	// 1. Fetch from Gmail MCP accounts in parallel.
	for _, ga := range part.gmailMCP {
		wg.Add(1)
		go func(acct models.AccountView) {
			defer wg.Done()
			items, times, nextTok, omit, ferr := s.fetchGmailThreads(ctx, acct, view, labelArg, query, limit, pageToken)
			mu.Lock()
			defer mu.Unlock()
			for i := range items {
				allRows = append(allRows, struct {
					item map[string]any
					at   time.Time
				}{item: items[i], at: times[i]})
			}
			if nextTok != "" {
				pageTokens[acct.Email] = nextTok
			}
			if omit != nil && len(omit.OmittedReasonCounts) > 0 {
				omittedByAc[acct.Email] = *omit
			}
			if ferr != nil {
				var ireq *gmailmcp.InputRequiredError
				if errors.As(ferr, &ireq) {
					approvalsRequired = append(approvalsRequired, s.registerPendingGmailApproval(
						oauth.AgentAccount{AccountID: ireq.AccountID, Email: ireq.AccountEmail, Endpoint: ireq.Endpoint},
						ireq.Endpoint,
						ireq,
						gmailResumeFormatOpts{},
					))
				} else if firstErr == nil {
					firstErr = ferr
				}
			}
		}(ga)
	}

	// 2. Fetch non-Gmail accounts explicitly per-account so SQLite Gmail rows never leak.
	for _, da := range part.daemon {
		wg.Add(1)
		go func(acct models.AccountView) {
			defer wg.Done()
			items, times, derr := s.fetchSingleDaemonAccountThreads(ctx, args, acct, view, labelArg, query, limit+offset)
			mu.Lock()
			defer mu.Unlock()
			if derr != nil {
				if firstErr == nil {
					firstErr = derr
				}
				return
			}
			for i := range items {
				allRows = append(allRows, struct {
					item map[string]any
					at   time.Time
				}{item: items[i], at: times[i]})
			}
		}(da)
	}
	wg.Wait()

	if firstErr != nil && len(allRows) == 0 && len(approvalsRequired) == 0 {
		return nil, firstErr
	}

	sort.SliceStable(allRows, func(i, j int) bool {
		return allRows[i].at.After(allRows[j].at)
	})
	if offset > 0 && len(part.daemon) > 0 {
		if offset >= len(allRows) {
			allRows = nil
		} else {
			allRows = allRows[offset:]
		}
	}
	if len(allRows) > limit {
		allRows = allRows[:limit]
	}

	items := make([]map[string]any, 0, len(allRows))
	for _, r := range allRows {
		items = append(items, r.item)
	}

	out := map[string]any{
		"securityNotice": untrustedEmailNotice,
		"view":           view,
		"count":          len(items),
		"threads":        items,
	}
	if len(pageTokens) > 0 {
		out["nextPageTokens"] = pageTokens
	}
	if len(omittedByAc) > 0 {
		out["omittedContent"] = omittedByAc
	}
	if len(approvalsRequired) > 0 {
		out["approvalsRequired"] = approvalsRequired
		if len(items) == 0 {
			out["status"] = "approval_required"
		}
	}
	if warns := part.complianceWarnings(); len(warns) > 0 {
		out["complianceWarnings"] = warns
	}
	if firstErr != nil {
		out["partialError"] = firstErr.Error()
	}
	return out, nil
}

func (s *Server) searchMailFederated(ctx context.Context, args map[string]any) (any, error) {
	query := strArg(args, "query")
	if query == "" {
		return nil, fmt.Errorf("query is required")
	}
	acctArg := strArg(args, "account")
	part, err := s.partitionAccounts(ctx, acctArg)
	if err != nil {
		return nil, err
	}
	labelArg := strArg(args, "label")
	limit := intArg(args, "limit", 25)
	if limit <= 0 {
		limit = 25
	} else if limit > 100 {
		limit = 100
	}
	pageToken := strArg(args, "pageToken")

	if len(part.gmailMCP) == 0 {
		return s.searchMailDaemon(ctx, args, part, query, labelArg, limit)
	}

	var (
		mu         sync.Mutex
		wg         sync.WaitGroup
		firstErr   error
		daemonIng  int
		remoteWarn string
		allRows    []struct {
			item map[string]any
			at   time.Time
		}
		pageTokens        = map[string]string{}
		omittedByAc       = map[string]gmailmcp.OmittedContentSummary{}
		approvalsRequired []map[string]any
	)

	for _, ga := range part.gmailMCP {
		wg.Add(1)
		go func(acct models.AccountView) {
			defer wg.Done()
			items, times, nextTok, omit, ferr := s.fetchGmailThreads(ctx, acct, "all", labelArg, query, limit, pageToken)
			mu.Lock()
			defer mu.Unlock()
			for i := range items {
				allRows = append(allRows, struct {
					item map[string]any
					at   time.Time
				}{item: items[i], at: times[i]})
			}
			if nextTok != "" {
				pageTokens[acct.Email] = nextTok
			}
			if omit != nil && len(omit.OmittedReasonCounts) > 0 {
				omittedByAc[acct.Email] = *omit
			}
			if ferr != nil {
				var ireq *gmailmcp.InputRequiredError
				if errors.As(ferr, &ireq) {
					approvalsRequired = append(approvalsRequired, s.registerPendingGmailApproval(
						oauth.AgentAccount{AccountID: ireq.AccountID, Email: ireq.AccountEmail, Endpoint: ireq.Endpoint},
						ireq.Endpoint,
						ireq,
						gmailResumeFormatOpts{},
					))
				} else if firstErr == nil {
					firstErr = ferr
				}
			}
		}(ga)
	}

	for _, da := range part.daemon {
		wg.Add(1)
		go func(acct models.AccountView) {
			defer wg.Done()
			if boolArg(args, "remote", false) {
				var rres struct {
					Ingested int `json:"ingested"`
				}
				if rerr := s.callJSON(ctx, "threads.searchRemote", map[string]any{"account": acct.ID, "query": query, "limit": limit}, &rres); rerr != nil {
					mu.Lock()
					remoteWarn = rerr.Error()
					mu.Unlock()
				} else {
					mu.Lock()
					daemonIng += rres.Ingested
					mu.Unlock()
				}
			}
			items, times, derr := s.fetchSingleDaemonAccountThreads(ctx, args, acct, "all", labelArg, query, limit)
			mu.Lock()
			defer mu.Unlock()
			if derr != nil {
				if firstErr == nil {
					firstErr = derr
				}
				return
			}
			for i := range items {
				allRows = append(allRows, struct {
					item map[string]any
					at   time.Time
				}{item: items[i], at: times[i]})
			}
		}(da)
	}
	wg.Wait()

	if firstErr != nil && len(allRows) == 0 && len(approvalsRequired) == 0 {
		return nil, firstErr
	}

	sort.SliceStable(allRows, func(i, j int) bool {
		return allRows[i].at.After(allRows[j].at)
	})
	if len(allRows) > limit {
		allRows = allRows[:limit]
	}
	items := make([]map[string]any, 0, len(allRows))
	for _, r := range allRows {
		items = append(items, r.item)
	}

	out := map[string]any{
		"securityNotice": untrustedEmailNotice,
		"query":          query,
		"remoteIngested": daemonIng,
		"count":          len(items),
		"threads":        items,
	}
	if remoteWarn != "" {
		out["remoteWarning"] = remoteWarn
	}
	if len(pageTokens) > 0 {
		out["nextPageTokens"] = pageTokens
	}
	if len(omittedByAc) > 0 {
		out["omittedContent"] = omittedByAc
	}
	if len(approvalsRequired) > 0 {
		out["approvalsRequired"] = approvalsRequired
		if len(items) == 0 {
			out["status"] = "approval_required"
		}
	}
	if warns := part.complianceWarnings(); len(warns) > 0 {
		out["complianceWarnings"] = warns
	}
	if firstErr != nil {
		out["partialError"] = firstErr.Error()
	}
	return out, nil
}

func mergeOmittedContent(dst, src *gmailmcp.OmittedContentSummary) *gmailmcp.OmittedContentSummary {
	if src == nil || len(src.OmittedReasonCounts) == 0 {
		return dst
	}
	counts := map[string]int{}
	if dst != nil {
		for _, rc := range dst.OmittedReasonCounts {
			if rc.Reason != "" && rc.OmittedCount > 0 {
				counts[rc.Reason] += rc.OmittedCount
			}
		}
	}
	for _, rc := range src.OmittedReasonCounts {
		if rc.Reason != "" && rc.OmittedCount > 0 {
			counts[rc.Reason] += rc.OmittedCount
		}
	}
	if len(counts) == 0 {
		return dst
	}
	reasons := make([]string, 0, len(counts))
	for r := range counts {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	out := &gmailmcp.OmittedContentSummary{
		OmittedReasonCounts: make([]gmailmcp.OmittedReasonCount, 0, len(reasons)),
	}
	for _, r := range reasons {
		out.OmittedReasonCounts = append(out.OmittedReasonCounts, gmailmcp.OmittedReasonCount{
			Reason:       r,
			OmittedCount: counts[r],
		})
	}
	return out
}

func (s *Server) fetchGmailThreads(
	ctx context.Context,
	acct models.AccountView,
	view, labelArg, query string,
	limit int,
	pageToken string,
) ([]map[string]any, []time.Time, string, *gmailmcp.OmittedContentSummary, error) {
	cli, agentAcct, resolvedEP, err := s.gmailClient(ctx, acct.Email)
	if err != nil {
		return nil, nil, "", nil, err
	}

	labels, lblErr := s.gmailAccountLabels(ctx, acct, cli, false)
	nameByID := make(map[string]string, len(labels))
	for _, l := range labels {
		nameByID[l.ID] = l.Name
	}

	labelName := ""
	if strings.TrimSpace(labelArg) != "" {
		if lblErr != nil {
			return nil, nil, "", nil, lblErr
		}
		found := false
		for _, l := range labels {
			if l.ID == labelArg || strings.EqualFold(l.Name, labelArg) {
				labelName = l.Name
				found = true
				break
			}
		}
		if !found {
			// Account does not carry this user label: skip cleanly without erroring federation.
			return nil, nil, "", nil, nil
		}
	}

	gQuery := gmailmcp.BuildSearchQuery(view, labelName, query)
	includeTrash := strings.Contains(strings.ToLower(gQuery), "in:trash") || strings.Contains(strings.ToLower(gQuery), "in:anywhere")

	var (
		collected []gmailmcp.Thread
		nextTok   = pageToken
		aggOmit   *gmailmcp.OmittedContentSummary
		maxPages  = min(8, max(4, (limit+49)/50+3))
		retErr    error
	)
	for page := 0; page < maxPages && len(collected) < limit; page++ {
		pageSize := min(50, limit-len(collected))
		prevTok := nextTok
		resp, serr := cli.SearchThreads(ctx, gmailmcp.SearchThreadsParams{
			Query:        gQuery,
			PageSize:     pageSize,
			PageToken:    nextTok,
			View:         "THREAD_VIEW_MINIMAL",
			IncludeTrash: includeTrash,
		})
		if serr != nil {
			var ireq *gmailmcp.InputRequiredError
			if errors.As(serr, &ireq) {
				ireq.AccountID = agentAcct.AccountID
				ireq.AccountEmail = agentAcct.Email
				ireq.Endpoint = resolvedEP
				if s.clientElicitation.Load() {
					rawRes, denied, rerr := s.resumeInteractiveRaw(ctx, cli, agentAcct, resolvedEP, ireq)
					if rerr != nil {
						retErr = rerr
						break
					}
					if denied {
						break
					}
					var resumed gmailmcp.SearchThreadsResponse
					if derr := gmailmcp.DecodeResult(rawRes, &resumed); derr != nil {
						retErr = derr
						break
					}
					resp = resumed
					serr = nil
				} else {
					retErr = ireq
					break
				}
			} else {
				retErr = serr
				break
			}
		}
		collected = append(collected, resp.Threads...)
		aggOmit = mergeOmittedContent(aggOmit, resp.OmittedContent)
		nextTok = resp.NextPageToken
		hasOmitted := resp.OmittedContent != nil && len(resp.OmittedContent.OmittedReasonCounts) > 0
		if nextTok == "" || nextTok == prevTok {
			break
		}
		if len(resp.Threads) > 0 && len(resp.Threads) < pageSize && !hasOmitted {
			break
		}
	}

	items := make([]map[string]any, 0, len(collected))
	times := make([]time.Time, 0, len(collected))
	for _, th := range collected {
		s.rememberThreadAccount(th.ID, agentAcct.Email)
		item, tm := mapGmailThreadSummary(th, agentAcct.AccountID, agentAcct.Email, nameByID)
		items = append(items, item)
		times = append(times, tm)
	}
	return items, times, nextTok, aggOmit, retErr
}

func mapGmailThreadSummary(th gmailmcp.Thread, accountID, accountEmail string, labelNamesByID map[string]string) (map[string]any, time.Time) {
	var (
		subject        string
		snippet        string
		lastSender     string
		lastTime       time.Time
		participants   []string
		seenPart       = map[string]bool{}
		unread         bool
		starred        bool
		inInbox        bool
		hasAttachments bool
		labelSet       = map[string]bool{}
		labels         []string
		labelNames     = []string{}
		seenName       = map[string]bool{}
	)

	addPart := func(addr string) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return
		}
		key := strings.ToLower(extractAddress(addr))
		if key == "" || seenPart[key] {
			return
		}
		seenPart[key] = true
		participants = append(participants, addr)
	}

	for _, m := range th.Messages {
		if m.Subject != "" {
			subject = m.Subject
		}
		if m.Snippet != "" {
			snippet = m.Snippet
		}
		tm := gmailmcp.ParseMessageTime(m.Date, m.InternalDate)
		if tm.After(lastTime) || lastTime.IsZero() {
			lastTime = tm
			if m.Sender != "" {
				lastSender = gmailmcp.FormatDisplayAddress(m.Sender, m.AddressDisplayNames)
			}
		}
		if m.Sender != "" {
			addPart(gmailmcp.FormatDisplayAddress(m.Sender, m.AddressDisplayNames))
		}
		for _, r := range m.ToRecipients {
			addPart(gmailmcp.FormatDisplayAddress(r, m.AddressDisplayNames))
		}
		if len(m.Attachments) > 0 || len(m.AttachmentIDs) > 0 {
			hasAttachments = true
		}
		for _, lid := range m.LabelIDs {
			if lid == "UNREAD" {
				unread = true
			}
			if lid == "STARRED" {
				starred = true
			}
			if lid == "INBOX" {
				inInbox = true
			}
			if !labelSet[lid] {
				labelSet[lid] = true
				labels = append(labels, lid)
			}
			if name, ok := labelNamesByID[lid]; ok && name != "" && !seenName[name] {
				seenName[name] = true
				labelNames = append(labelNames, name)
			}
		}
	}

	msgCount := th.MessageCount
	if msgCount < len(th.Messages) {
		msgCount = len(th.Messages)
	}
	if lastTime.IsZero() {
		lastTime = time.Time{}
	}
	item := map[string]any{
		"threadId":         gmailmcp.FormatScopedID(accountEmail, th.ID),
		"providerThreadId": th.ID,
		"accountId":        accountID,
		"accountEmail":     accountEmail,
		"subject":          wrapUntrustedEmail(subject),
		"snippet":          wrapUntrustedEmail(snippet),
		"lastSender":       lastSender,
		"participants":     participants,
		"lastMessageAt":    lastTime,
		"messageCount":     msgCount,
		"hasAttachments":   hasAttachments,
		"unread":           unread,
		"starred":          starred,
		"inInbox":          inInbox,
		"labels":           labels,
		"labelNames":       labelNames,
	}
	if th.ViewURL != "" {
		item["viewUrl"] = th.ViewURL
	}
	return item, lastTime
}

func (s *Server) listThreadsDaemon(ctx context.Context, args map[string]any, part accountPartition, view, labelArg, query string, limit, offset int) (any, error) {
	if s.invoker == nil {
		return nil, errors.New("daemon unavailable (--no-daemon)")
	}
	params := map[string]any{
		"limit":  limit,
		"offset": offset,
	}
	acctID := strArg(args, "account")
	if acctID != "" {
		resolved, err := s.resolveAccountID(ctx, acctID)
		if err != nil {
			return nil, err
		}
		acctID = resolved
		params["account"] = resolved
	}
	if query != "" {
		params["query"] = query
	}
	applyViewFilterParams(params, view)
	if err := s.applyLabelFilter(ctx, labelArg, acctID, params); err != nil {
		return nil, err
	}

	if boolArg(args, "fetchRemotePage", false) {
		rp := map[string]any{}
		if acctID != "" {
			rp["account"] = acctID
		}
		if labelArg != "" {
			if name, ok := params["labelName"].(string); ok && name != "" {
				rp["labelName"] = name
			} else if id, ok := params["label"].(string); ok && id != "" {
				rp["label"] = id
				if lblAcct, ok := params["account"].(string); ok && lblAcct != "" {
					rp["account"] = lblAcct
				}
			}
			_, _ = s.invoker.Call(ctx, "threads.fetchLabel", rp)
		} else {
			switch view {
			case "archived":
				_, _ = s.invoker.Call(ctx, "threads.fetchArchived", rp)
			case "sent":
				_, _ = s.invoker.Call(ctx, "threads.fetchSent", rp)
			}
		}
	}

	var threads []models.ThreadSummary
	if err := s.callJSON(ctx, "threads.list", params, &threads); err != nil {
		return nil, err
	}
	emailByID := s.accountEmailMap(ctx)
	names := s.labelNamer(ctx)
	items := make([]map[string]any, 0, len(threads))
	for _, t := range threads {
		items = append(items, threadSummaryItem(t, emailByID, names, true))
	}
	out := map[string]any{
		"securityNotice": untrustedEmailNotice,
		"view":           view,
		"count":          len(items),
		"threads":        items,
	}
	if warns := part.complianceWarnings(); len(warns) > 0 {
		out["complianceWarnings"] = warns
	}
	return out, nil
}

func (s *Server) searchMailDaemon(ctx context.Context, args map[string]any, part accountPartition, query, labelArg string, limit int) (any, error) {
	if s.invoker == nil {
		return nil, errors.New("daemon unavailable (--no-daemon)")
	}
	acctID, err := s.resolveAccountID(ctx, strArg(args, "account"))
	if err != nil {
		return nil, err
	}
	remoteIngested := 0
	remoteWarning := ""
	if boolArg(args, "remote", false) {
		rp := map[string]any{"query": query, "limit": limit}
		if acctID != "" {
			rp["account"] = acctID
		}
		var rres struct {
			Ingested int `json:"ingested"`
		}
		if rerr := s.callJSON(ctx, "threads.searchRemote", rp, &rres); rerr != nil {
			remoteWarning = rerr.Error()
		} else {
			remoteIngested = rres.Ingested
		}
	}

	emailByID := s.accountEmailMap(ctx)
	lp := map[string]any{"query": query, "limit": limit}
	if acctID != "" {
		lp["account"] = acctID
	}
	if err := s.applyLabelFilter(ctx, labelArg, acctID, lp); err != nil {
		return nil, err
	}
	var threads []models.ThreadSummary
	if err := s.callJSON(ctx, "threads.list", lp, &threads); err != nil {
		return nil, err
	}
	if len(threads) == 0 && remoteIngested > 0 {
		if fallbackQ := stripProviderOperators(query); fallbackQ != "" && fallbackQ != query {
			lp["query"] = fallbackQ
			_ = s.callJSON(ctx, "threads.list", lp, &threads)
		}
	}

	names := s.labelNamer(ctx)
	items := make([]map[string]any, 0, len(threads))
	for _, t := range threads {
		items = append(items, threadSummaryItem(t, emailByID, names, false))
	}
	out := map[string]any{
		"securityNotice": untrustedEmailNotice,
		"query":          query,
		"remoteIngested": remoteIngested,
		"count":          len(items),
		"threads":        items,
	}
	if remoteWarning != "" {
		out["remoteWarning"] = remoteWarning
	}
	if warns := part.complianceWarnings(); len(warns) > 0 {
		out["complianceWarnings"] = warns
	}
	return out, nil
}

func (s *Server) fetchSingleDaemonAccountThreads(ctx context.Context, args map[string]any, acct models.AccountView, view, labelArg, query string, limit int) ([]map[string]any, []time.Time, error) {
	params := map[string]any{
		"account": acct.ID,
		"limit":   limit,
	}
	if query != "" {
		params["query"] = query
	}
	applyViewFilterParams(params, view)
	if labelArg != "" {
		if err := s.applyLabelFilter(ctx, labelArg, acct.ID, params); err != nil {
			if strings.Contains(err.Error(), "no label matches") {
				return nil, nil, nil
			}
			return nil, nil, err
		}
	}
	var threads []models.ThreadSummary
	if err := s.callJSON(ctx, "threads.list", params, &threads); err != nil {
		return nil, nil, err
	}
	emailByID := map[string]string{acct.ID: acct.Email}
	names := func(string, []string) []string { return []string{} }
	if slices.Contains(acct.Capabilities, "labels") {
		names = s.labelNamer(ctx)
	}
	items := make([]map[string]any, 0, len(threads))
	times := make([]time.Time, 0, len(threads))
	for _, t := range threads {
		items = append(items, threadSummaryItem(t, emailByID, names, view != "all"))
		times = append(times, t.LastMessageAt)
	}
	return items, times, nil
}

func applyViewFilterParams(params map[string]any, view string) {
	switch view {
	case "inbox":
		params["inbox"] = true
	case "unread":
		params["unread"] = true
		params["inbox"] = true
	case "starred":
		params["starred"] = true
	case "snoozed":
		params["snoozed"] = true
	case "archived":
		params["archived"] = true
	case "sent":
		params["sent"] = true
	case "spam":
		params["label"] = "SPAM"
	}
}

func stripProviderOperators(query string) string {
	var plainTerms []string
	for _, tok := range strings.Fields(query) {
		if idx := strings.IndexByte(tok, ':'); idx > 0 {
			val := strings.Trim(tok[idx+1:], `"`)
			if val != "" && !strings.EqualFold(tok[:idx], "is") && !strings.EqualFold(tok[:idx], "since") && !strings.EqualFold(tok[:idx], "before") {
				plainTerms = append(plainTerms, val)
			}
			continue
		}
		plainTerms = append(plainTerms, strings.Trim(tok, `"`))
	}
	return strings.Join(plainTerms, " ")
}

// --- Thread Detail ----------------------------------------------------

func (s *Server) formatThreadRefDetail(ctx context.Context, ref threadRef, acctHint string, maxChars int, onlyLatest bool, latestCount int, emailByID map[string]string) (map[string]any, error) {
	if ref.isLocal {
		if err := s.ensureNumericLocalIDAllowed(ctx, ref.localID); err != nil {
			return nil, err
		}
		var detail models.ThreadDetail
		if err := s.callJSON(ctx, "threads.get", map[string]any{"id": ref.localID}, &detail); err != nil {
			return nil, err
		}
		if err := s.checkLocalThreadOwnership(ctx, detail); err != nil {
			return nil, err
		}
		return formatDaemonThreadDetail(detail, maxChars, onlyLatest, latestCount, emailByID), nil
	}

	email, err := s.resolveGmailAccountForRef(ctx, ref.accountEmail, acctHint, ref.providerID)
	if err != nil {
		return nil, err
	}
	cli, agentAcct, resolvedEP, err := s.gmailClient(ctx, email)
	if err != nil {
		return nil, err
	}
	th, err := cli.GetThread(ctx, ref.providerID, "PLAIN_TEXT")
	if err != nil {
		var ireq *gmailmcp.InputRequiredError
		if errors.As(err, &ireq) {
			return s.handleGmailInputRequired(ctx, cli, agentAcct, resolvedEP, ireq, gmailResumeFormatOpts{
				MaxBodyChars: maxChars,
				OnlyLatest:   onlyLatest,
				LatestCount:  latestCount,
			})
		}
		return nil, err
	}
	return s.formatGmailThreadDetail(agentAcct, th, maxChars, onlyLatest, latestCount), nil
}

func (s *Server) formatGmailThreadDetail(agentAcct oauth.AgentAccount, th gmailmcp.Thread, maxChars int, onlyLatest bool, latestCount int) map[string]any {
	s.rememberThreadAccount(th.ID, agentAcct.Email)

	msgs := th.Messages
	omitted := 0
	if onlyLatest && len(msgs) > latestCount {
		omitted = len(msgs) - latestCount
		msgs = msgs[omitted:]
	}

	var (
		subject      string
		unread       bool
		starred      bool
		inInbox      bool
		labelSet     = map[string]bool{}
		labels       []string
		participants []string
		seenPart     = map[string]bool{}
	)
	for _, m := range th.Messages {
		if m.Subject != "" {
			subject = m.Subject
		}
		for _, lid := range m.LabelIDs {
			if lid == "UNREAD" {
				unread = true
			}
			if lid == "STARRED" {
				starred = true
			}
			if lid == "INBOX" {
				inInbox = true
			}
			if !labelSet[lid] {
				labelSet[lid] = true
				labels = append(labels, lid)
			}
		}
		for _, rawAddr := range append([]string{m.Sender}, append(append([]string(nil), m.ToRecipients...), m.CcRecipients...)...) {
			addr := gmailmcp.FormatDisplayAddress(rawAddr, m.AddressDisplayNames)
			key := strings.ToLower(extractAddress(addr))
			if key != "" && !seenPart[key] {
				seenPart[key] = true
				participants = append(participants, addr)
			}
		}
	}

	msgList := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		isSent := slices.Contains(m.LabelIDs, "SENT") || strings.EqualFold(strings.TrimSpace(m.Sender), agentAcct.Email)
		rawBody := m.PlaintextBody
		if strings.TrimSpace(rawBody) == "" && strings.TrimSpace(m.HTMLBody) != "" {
			rawBody = mailtext.HTMLToText(m.HTMLBody)
		}
		if strings.TrimSpace(rawBody) == "" {
			rawBody = m.Snippet
		}
		body, truncated := truncateRunes(rawBody, maxChars)
		if !isSent {
			body = wrapUntrustedEmail(body)
		}

		atts := make([]models.AttachmentView, 0, len(m.Attachments))
		for _, a := range m.Attachments {
			atts = append(atts, models.AttachmentView{
				MessageID:    m.ID,
				AttachmentID: a.ID,
				Filename:     a.Filename,
				MimeType:     a.MimeType,
			})
		}
		toList := make([]string, 0, len(m.ToRecipients))
		for _, r := range m.ToRecipients {
			toList = append(toList, gmailmcp.FormatDisplayAddress(r, m.AddressDisplayNames))
		}
		ccList := make([]string, 0, len(m.CcRecipients))
		for _, r := range m.CcRecipients {
			ccList = append(ccList, gmailmcp.FormatDisplayAddress(r, m.AddressDisplayNames))
		}

		mItem := map[string]any{
			"id":                m.ID,
			"providerMessageId": m.ID,
			"isSent":            isSent,
			"from":              gmailmcp.FormatDisplayAddress(m.Sender, m.AddressDisplayNames),
			"to":                toList,
			"cc":                ccList,
			"date":              gmailmcp.ParseMessageTime(m.Date, m.InternalDate),
			"bodyText":          body,
			"bodyTruncated":     truncated,
			"attachments":       atts,
		}
		if m.ViewURL != "" {
			mItem["viewUrl"] = m.ViewURL
		}
		msgList = append(msgList, mItem)
	}

	out := map[string]any{
		"threadId":         gmailmcp.FormatScopedID(agentAcct.Email, th.ID),
		"providerThreadId": th.ID,
		"accountId":        agentAcct.AccountID,
		"accountEmail":     agentAcct.Email,
		"subject":          wrapUntrustedEmail(subject),
		"participants":     participants,
		"unread":           unread,
		"starred":          starred,
		"inInbox":          inInbox,
		"labels":           labels,
		"totalMessages":    len(th.Messages),
		"omittedMessages":  omitted,
		"messages":         msgList,
	}
	if th.ViewURL != "" {
		out["viewUrl"] = th.ViewURL
	}
	return out
}

// --- Contacts ---------------------------------------------------------

func (s *Server) searchContactsFederated(ctx context.Context, args map[string]any) (any, error) {
	query := strArg(args, "query")
	acctArg := strArg(args, "account")
	limit := intArg(args, "limit", 20)
	if limit <= 0 {
		limit = 20
	} else if limit > 100 {
		limit = 100
	}

	part, err := s.partitionAccounts(ctx, acctArg)
	if err != nil {
		return nil, err
	}
	if len(part.gmailMCP) == 0 {
		if s.invoker == nil {
			return nil, errors.New("daemon unavailable (--no-daemon)")
		}
		params := map[string]any{"query": query, "limit": limit}
		if acctArg != "" {
			id, err := s.resolveAccountID(ctx, acctArg)
			if err != nil {
				return nil, err
			}
			params["account"] = id
		}
		var out map[string]any
		if err := s.callJSON(ctx, "contacts.search", params, &out); err != nil {
			return nil, err
		}
		return out, nil
	}

	seen := map[string]map[string]any{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	qLower := strings.ToLower(query)

	addAddr := func(rawEmail string, names []gmailmcp.AddressDisplayName, acctEmail string) {
		email := strings.ToLower(strings.TrimSpace(extractAddress(rawEmail)))
		if email == "" || strings.EqualFold(email, acctEmail) {
			return
		}
		display := ""
		for _, n := range names {
			if strings.EqualFold(strings.TrimSpace(n.EmailAddress), email) {
				display = strings.TrimSpace(n.DisplayName)
				break
			}
		}
		if qLower != "" && !strings.Contains(email, qLower) && !strings.Contains(strings.ToLower(display), qLower) {
			return
		}
		mu.Lock()
		if _, ok := seen[email]; !ok {
			seen[email] = map[string]any{
				"email":       email,
				"displayName": display,
				"source":      "gmailmcp",
			}
		}
		mu.Unlock()
	}

	var approvalsRequired []map[string]any
	for _, ga := range part.gmailMCP {
		wg.Add(1)
		go func(acct models.AccountView) {
			defer wg.Done()
			cli, agentAcct, resolvedEP, cerr := s.gmailClient(ctx, acct.Email)
			if cerr != nil {
				return
			}
			res, serr := cli.SearchThreads(ctx, gmailmcp.SearchThreadsParams{
				Query:    query,
				PageSize: 15,
				View:     "THREAD_VIEW_METADATA_ONLY",
			})
			if serr != nil {
				var ireq *gmailmcp.InputRequiredError
				if errors.As(serr, &ireq) {
					ireq.AccountID = agentAcct.AccountID
					ireq.AccountEmail = agentAcct.Email
					ireq.Endpoint = resolvedEP
					if s.clientElicitation.Load() {
						rawRes, denied, rerr := s.resumeInteractiveRaw(ctx, cli, agentAcct, resolvedEP, ireq)
						if rerr != nil || denied {
							return
						}
						if derr := gmailmcp.DecodeResult(rawRes, &res); derr != nil {
							return
						}
					} else {
						mu.Lock()
						approvalsRequired = append(approvalsRequired, s.registerPendingGmailApproval(agentAcct, resolvedEP, ireq, gmailResumeFormatOpts{}))
						mu.Unlock()
						return
					}
				} else {
					return
				}
			}
			for _, th := range res.Threads {
				for _, m := range th.Messages {
					addAddr(m.Sender, m.AddressDisplayNames, acct.Email)
					for _, r := range m.ToRecipients {
						addAddr(r, m.AddressDisplayNames, acct.Email)
					}
					for _, r := range m.CcRecipients {
						addAddr(r, m.AddressDisplayNames, acct.Email)
					}
				}
			}
		}(ga)
	}

	for _, da := range part.daemon {
		wg.Add(1)
		go func(acct models.AccountView) {
			defer wg.Done()
			var res struct {
				Contacts []map[string]any `json:"contacts"`
			}
			if derr := s.callJSON(ctx, "contacts.search", map[string]any{"account": acct.ID, "query": query, "limit": limit}, &res); derr == nil {
				mu.Lock()
				for _, c := range res.Contacts {
					em, _ := c["email"].(string)
					key := strings.ToLower(strings.TrimSpace(em))
					if key != "" && seen[key] == nil {
						seen[key] = c
					}
				}
				mu.Unlock()
			}
		}(da)
	}
	wg.Wait()

	contacts := make([]map[string]any, 0, len(seen))
	for _, c := range seen {
		contacts = append(contacts, c)
	}
	sort.Slice(contacts, func(i, j int) bool {
		ei, _ := contacts[i]["email"].(string)
		ej, _ := contacts[j]["email"].(string)
		return ei < ej
	})
	if len(contacts) > limit {
		contacts = contacts[:limit]
	}
	out := map[string]any{
		"count":    len(contacts),
		"contacts": contacts,
	}
	if len(approvalsRequired) > 0 {
		out["approvalsRequired"] = approvalsRequired
	}
	if warns := part.complianceWarnings(); len(warns) > 0 {
		out["complianceWarnings"] = warns
	}
	return out, nil
}

// --- Drafts -----------------------------------------------------------

func formatGmailDraftItem(agentAcct oauth.AgentAccount, d gmailmcp.Draft, includeEmptyHTML bool) map[string]any {
	item := map[string]any{
		"id":                gmailmcp.FormatScopedID(agentAcct.Email, d.ID),
		"accountId":         agentAcct.AccountID,
		"accountEmail":      agentAcct.Email,
		"providerDraftId":   d.ID,
		"providerMessageId": d.MessageID,
		"providerThreadId":  d.ThreadID,
		"to":                nonNilStrings(d.ToRecipients),
		"cc":                nonNilStrings(d.CcRecipients),
		"bcc":               nonNilStrings(d.BccRecipients),
		"subject":           d.Subject,
		"body":              d.PlaintextBody,
		"snippet":           d.Snippet,
		"updatedAt":         gmailmcp.ParseMessageTime(d.Date, ""),
	}
	if includeEmptyHTML || d.HTMLBody != "" {
		item["htmlBody"] = d.HTMLBody
	}
	if includeEmptyHTML || d.ViewURL != "" {
		item["viewUrl"] = d.ViewURL
	}
	return item
}

func (s *Server) listDraftsFederated(ctx context.Context, args map[string]any) (any, error) {
	acctArg := strArg(args, "account")
	query := strArg(args, "query")
	part, err := s.partitionAccounts(ctx, acctArg)
	if err != nil {
		return nil, err
	}

	if len(part.gmailMCP) == 0 {
		if s.invoker == nil {
			return nil, errors.New("daemon unavailable (--no-daemon)")
		}
		params := map[string]any{
			"query":  query,
			"remote": boolArg(args, "syncRemote", false),
		}
		if acctArg != "" {
			id, err := s.resolveAccountID(ctx, acctArg)
			if err != nil {
				return nil, err
			}
			params["account"] = id
		}
		var drafts []models.DraftView
		if err := s.callJSON(ctx, "drafts.list", params, &drafts); err != nil {
			return nil, err
		}
		return map[string]any{"count": len(drafts), "drafts": drafts}, nil
	}

	var (
		mu                sync.Mutex
		wg                sync.WaitGroup
		firstErr          error
		all               = []map[string]any{}
		approvalsRequired []map[string]any
	)

	for _, ga := range part.gmailMCP {
		wg.Add(1)
		go func(acct models.AccountView) {
			defer wg.Done()
			cli, agentAcct, resolvedEP, cerr := s.gmailClient(ctx, acct.Email)
			if cerr != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = cerr
				}
				mu.Unlock()
				return
			}
			resp, lerr := cli.ListDrafts(ctx, query, 50, "", "DRAFT_VIEW_FULL")
			if lerr != nil {
				var ireq *gmailmcp.InputRequiredError
				if errors.As(lerr, &ireq) {
					ireq.AccountID = agentAcct.AccountID
					ireq.AccountEmail = agentAcct.Email
					ireq.Endpoint = resolvedEP
					if s.clientElicitation.Load() {
						rawRes, denied, rerr := s.resumeInteractiveRaw(ctx, cli, agentAcct, resolvedEP, ireq)
						if rerr != nil {
							mu.Lock()
							if firstErr == nil {
								firstErr = rerr
							}
							mu.Unlock()
							return
						}
						if denied {
							return
						}
						if derr := gmailmcp.DecodeResult(rawRes, &resp); derr != nil {
							mu.Lock()
							if firstErr == nil {
								firstErr = derr
							}
							mu.Unlock()
							return
						}
					} else {
						mu.Lock()
						approvalsRequired = append(approvalsRequired, s.registerPendingGmailApproval(agentAcct, resolvedEP, ireq, gmailResumeFormatOpts{}))
						mu.Unlock()
						return
					}
				} else {
					mu.Lock()
					if firstErr == nil {
						firstErr = lerr
					}
					mu.Unlock()
					return
				}
			}
			mu.Lock()
			for _, d := range resp.Drafts {
				all = append(all, formatGmailDraftItem(agentAcct, d, false))
			}
			mu.Unlock()
		}(ga)
	}

	for _, da := range part.daemon {
		wg.Add(1)
		go func(acct models.AccountView) {
			defer wg.Done()
			var drafts []models.DraftView
			if derr := s.callJSON(ctx, "drafts.list", map[string]any{
				"account": acct.ID,
				"query":   query,
				"remote":  boolArg(args, "syncRemote", false),
			}, &drafts); derr == nil {
				mu.Lock()
				for _, d := range drafts {
					raw, _ := json.Marshal(d)
					var m map[string]any
					_ = json.Unmarshal(raw, &m)
					all = append(all, m)
				}
				mu.Unlock()
			}
		}(da)
	}
	wg.Wait()

	if firstErr != nil && len(all) == 0 && len(approvalsRequired) == 0 {
		return nil, firstErr
	}
	out := map[string]any{"count": len(all), "drafts": all}
	if len(approvalsRequired) > 0 {
		out["approvalsRequired"] = approvalsRequired
		if len(all) == 0 {
			out["status"] = "approval_required"
		}
	}
	if warns := part.complianceWarnings(); len(warns) > 0 {
		out["complianceWarnings"] = warns
	}
	if firstErr != nil {
		out["partialError"] = firstErr.Error()
	}
	return out, nil
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func buildMCPAttachments(pathsList []string) ([]gmailmcp.AttachmentInput, error) {
	if len(pathsList) == 0 {
		return nil, nil
	}
	out := make([]gmailmcp.AttachmentInput, 0, len(pathsList))
	var totalBytes int64
	for _, p := range pathsList {
		fname, mimeType, data, err := mailmime.ReadAttachmentFile(p)
		if err != nil {
			return nil, err
		}
		totalBytes += int64(len(data))
		if totalBytes > maxMCPAttachmentBytes {
			return nil, fmt.Errorf("combined attachment size exceeds 25 MB limit")
		}
		out = append(out, gmailmcp.AttachmentInput{
			Filename: fname,
			MimeType: mimeType,
			Content:  base64.StdEncoding.EncodeToString(data),
		})
	}
	return out, nil
}

func (s *Server) routeSingleTargetAccount(ctx context.Context, acctRef string, threadRaw any) (useGmailMCP bool, acct models.AccountView, ref *threadRef, err error) {
	if threadRaw != nil {
		parsed, perr := parseThreadRef(threadRaw)
		if perr != nil {
			return false, acct, nil, perr
		}
		ref = &parsed
		if parsed.isGmailMCP {
			email, rerr := s.resolveGmailAccountForRef(ctx, parsed.accountEmail, acctRef, parsed.providerID)
			if rerr != nil {
				return false, acct, nil, rerr
			}
			part, perr := s.partitionAccounts(ctx, email)
			if perr != nil {
				return false, acct, nil, perr
			}
			if len(part.gmailMCP) > 0 {
				return true, part.gmailMCP[0], ref, nil
			}
			if len(part.daemon) > 0 {
				return false, part.daemon[0], ref, nil
			}
			return false, acct, nil, part.blockedError()
		}
		if err := s.ensureNumericLocalIDAllowed(ctx, parsed.localID); err != nil {
			return false, acct, nil, err
		}
		if s.invoker == nil {
			return false, acct, nil, errors.New("daemon unavailable (--no-daemon)")
		}
		var detail models.ThreadDetail
		if gerr := s.callJSON(ctx, "threads.get", map[string]any{"id": parsed.localID}, &detail); gerr != nil {
			return false, acct, nil, gerr
		}
		if cerr := s.checkLocalThreadOwnership(ctx, detail); cerr != nil {
			return false, acct, nil, cerr
		}
		part, perr := s.partitionAccounts(ctx, detail.AccountID)
		if perr != nil {
			return false, acct, nil, perr
		}
		if len(part.daemon) > 0 {
			return false, part.daemon[0], ref, nil
		}
		if len(part.gmailMCP) > 0 {
			return false, acct, nil, fmt.Errorf("numeric threadId %d belongs to Gmail; use %q",
				parsed.localID, gmailmcp.FormatScopedID(part.gmailMCP[0].Email, detail.ProviderThreadID))
		}
		return false, acct, nil, part.blockedError()
	}

	acctID := ""
	if strings.TrimSpace(acctRef) != "" {
		part, perr := s.partitionAccounts(ctx, acctRef)
		if perr != nil {
			return false, acct, nil, perr
		}
		if len(part.gmailMCP) > 0 {
			return true, part.gmailMCP[0], nil, nil
		}
		if len(part.daemon) > 0 {
			return false, part.daemon[0], nil, nil
		}
		return false, acct, nil, fmt.Errorf("account %q not available", acctRef)
	}

	all, err := s.fetchAccounts(ctx)
	if err != nil {
		return false, acct, nil, err
	}
	if len(all) == 0 {
		return false, acct, nil, errors.New("no mail accounts configured")
	}
	if len(all) > 1 {
		var emails []string
		for _, a := range all {
			emails = append(emails, a.Email)
		}
		return false, acct, nil, fmt.Errorf("multiple accounts configured (%s); specify 'account' (email or UUID)", strings.Join(emails, ", "))
	}
	acctID = all[0].ID
	part, perr := s.partitionAccounts(ctx, acctID)
	if perr != nil {
		return false, acct, nil, perr
	}
	if len(part.gmailMCP) > 0 {
		return true, part.gmailMCP[0], nil, nil
	}
	return false, part.daemon[0], nil, nil
}

func (s *Server) saveDraftFederated(ctx context.Context, args map[string]any) (any, error) {
	draftID := strArg(args, "id")
	acctRef := strArg(args, "account")
	var threadRaw any
	if raw, ok := args["threadId"]; ok && raw != nil {
		if f, ok := raw.(float64); !ok || f != 0 {
			if st, ok := raw.(string); !ok || strings.TrimSpace(st) != "" {
				threadRaw = raw
			}
		}
	}

	// Updating an existing draft may identify a scoped `gm:<email>:<draftId>`.
	if draftID != "" {
		if email, providerDraftID, ok := gmailmcp.ParseScopedID(draftID); ok {
			part, err := s.partitionAccounts(ctx, email)
			if err != nil {
				return nil, err
			}
			if len(part.gmailMCP) > 0 {
				return s.gmailUpdateDraft(ctx, part.gmailMCP[0], providerDraftID, args)
			}
		}
	}

	if draftID != "" && threadRaw == nil && acctRef == "" {
		// If daemon has no local draft with this ID and exactly one Gmail MCP account exists, route to Gmail.
		part, err := s.partitionAccounts(ctx, "")
		if err != nil {
			return nil, err
		}
		if len(part.gmailMCP) == 1 && len(part.daemon) == 0 {
			return s.gmailUpdateDraft(ctx, part.gmailMCP[0], draftID, args)
		}
		if len(part.gmailMCP) > 0 && len(part.daemon) == 0 {
			return nil, errors.New("pass scoped draft ID 'gm:<email>:<draftId>' or specify 'account'")
		}
		return s.saveDraftDaemon(ctx, args)
	}

	useMCP, acct, ref, err := s.routeSingleTargetAccount(ctx, acctRef, threadRaw)
	if err != nil {
		return nil, err
	}
	if !useMCP {
		return s.saveDraftDaemon(ctx, args)
	}
	if draftID != "" {
		return s.gmailUpdateDraft(ctx, acct, draftID, args)
	}
	return s.gmailCreateDraft(ctx, acct, ref, args)
}

func (s *Server) gmailCreateDraft(ctx context.Context, acct models.AccountView, ref *threadRef, args map[string]any) (any, error) {
	cli, agentAcct, resolvedEP, err := s.gmailClient(ctx, acct.Email)
	if err != nil {
		return nil, err
	}

	to := stringSliceArg(args, "to")
	cc := stringSliceArg(args, "cc")
	bcc := stringSliceArg(args, "bcc")
	subject := strArg(args, "subject")
	replyToMsgID := ""

	if ref != nil && ref.providerID != "" {
		th, err := cli.GetThread(ctx, ref.providerID, "MINIMAL")
		if err != nil {
			if paused, handled, herr := s.handleGmailPreStepError(ctx, cli, agentAcct, resolvedEP, err, &th); handled {
				if herr != nil {
					return nil, herr
				}
				return paused, nil
			}
		}
		if len(th.Messages) > 0 {
			last := th.Messages[len(th.Messages)-1]
			replyToMsgID = last.ID
			if subject == "" && last.Subject != "" {
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(last.Subject)), "re:") {
					subject = last.Subject
				} else {
					subject = "Re: " + last.Subject
				}
			}
			if len(to) == 0 && last.Sender != "" {
				to = []string{extractAddress(last.Sender)}
			}
			if boolArg(args, "replyAll", false) {
				seen := map[string]bool{strings.ToLower(agentAcct.Email): true}
				for _, r := range to {
					seen[strings.ToLower(extractAddress(r))] = true
				}
				for _, r := range append(append([]string{}, last.ToRecipients...), last.CcRecipients...) {
					addr := strings.ToLower(extractAddress(r))
					if addr != "" && !seen[addr] {
						seen[addr] = true
						cc = append(cc, extractAddress(r))
					}
				}
			}
		}
	}

	plainBody, htmlDoc, _ := mailmime.ResolveOutgoingBodies(rawStrArg(args, "body"), rawStrArg(args, "htmlBody"), strArg(args, "format"))
	atts, err := buildMCPAttachments(stringSliceArg(args, "attachments"))
	if err != nil {
		return nil, err
	}

	d, err := cli.CreateDraft(ctx, gmailmcp.CreateDraftParams{
		To:               to,
		Cc:               cc,
		Bcc:              bcc,
		Subject:          subject,
		Body:             plainBody,
		HTMLBody:         htmlDoc,
		ReplyToMessageID: replyToMsgID,
		IncludeSignature: boolArg(args, "includeSignature", false),
		Attachments:      atts,
	})
	if err != nil {
		var ireq *gmailmcp.InputRequiredError
		if errors.As(err, &ireq) {
			return s.handleGmailInputRequired(ctx, cli, agentAcct, resolvedEP, ireq, gmailResumeFormatOpts{})
		}
		return nil, err
	}
	return formatGmailDraftItem(agentAcct, d, true), nil
}

func (s *Server) gmailUpdateDraft(ctx context.Context, acct models.AccountView, providerDraftID string, args map[string]any) (any, error) {
	cli, agentAcct, resolvedEP, err := s.gmailClient(ctx, acct.Email)
	if err != nil {
		return nil, err
	}
	if _, pid, ok := gmailmcp.ParseScopedID(providerDraftID); ok {
		providerDraftID = pid
	}
	plainBody, htmlDoc, _ := mailmime.ResolveOutgoingBodies(rawStrArg(args, "body"), rawStrArg(args, "htmlBody"), strArg(args, "format"))
	atts, err := buildMCPAttachments(stringSliceArg(args, "attachments"))
	if err != nil {
		return nil, err
	}
	d, err := cli.UpdateDraft(ctx, gmailmcp.UpdateDraftParams{
		DraftID:     providerDraftID,
		To:          stringSliceArg(args, "to"),
		Cc:          stringSliceArg(args, "cc"),
		Bcc:         stringSliceArg(args, "bcc"),
		Subject:     strArg(args, "subject"),
		Body:        plainBody,
		HTMLBody:    htmlDoc,
		Attachments: atts,
	})
	if err != nil {
		var ireq *gmailmcp.InputRequiredError
		if errors.As(err, &ireq) {
			return s.handleGmailInputRequired(ctx, cli, agentAcct, resolvedEP, ireq, gmailResumeFormatOpts{})
		}
		return nil, err
	}
	return formatGmailDraftItem(agentAcct, d, true), nil
}

func (s *Server) deleteDraftFederated(ctx context.Context, args map[string]any) (any, error) {
	id := strArg(args, "id")
	if id == "" {
		return nil, fmt.Errorf("id is required")
	}
	if email, _, ok := gmailmcp.ParseScopedID(id); ok {
		part, err := s.partitionAccounts(ctx, email)
		if err == nil && (len(part.gmailMCP) > 0 || len(part.blocked) > 0) {
			return nil, fmt.Errorf("delete_draft is not exposed by Google's official gmailmcp.googleapis.com server yet; clear its text with save_draft or delete it from the Dux Mail desktop app or Gmail web UI")
		}
	}
	if s.gmailBackend == GmailBackendOfficial {
		part, err := s.partitionAccounts(ctx, "")
		if err == nil && len(part.daemon) == 0 && (len(part.gmailMCP) > 0 || len(part.blocked) > 0) {
			return nil, fmt.Errorf("delete_draft is not exposed by Google's official gmailmcp.googleapis.com server yet; clear its text with save_draft or delete it from the Dux Mail desktop app or Gmail web UI")
		}
	}
	if s.invoker == nil {
		return nil, errors.New("daemon unavailable (--no-daemon)")
	}
	if _, err := s.invoker.Call(ctx, "drafts.delete", map[string]any{"id": id}); err != nil {
		return nil, err
	}
	return map[string]any{"status": "deleted", "id": id}, nil
}

// --- Triage -----------------------------------------------------------

type resolvedTriageTarget struct {
	acctEmail        string
	providerThreadID string
}

func (s *Server) triageThreadsFederated(ctx context.Context, action string, args map[string]any) (any, error) {
	refs, err := parseThreadRefList(args, "threadIds")
	if err != nil {
		return nil, err
	}

	var localIDs []int
	var gmailTargets []resolvedTriageTarget
	for _, r := range refs {
		if r.isLocal {
			if err := s.ensureNumericLocalIDAllowed(ctx, r.localID); err != nil {
				return nil, err
			}
			localIDs = append(localIDs, r.localID)
			continue
		}
		email, err := s.resolveGmailAccountForRef(ctx, r.accountEmail, strArg(args, "account"), r.providerID)
		if err != nil {
			return nil, err
		}
		gmailTargets = append(gmailTargets, resolvedTriageTarget{
			acctEmail:        email,
			providerThreadID: r.providerID,
		})
	}

	if len(gmailTargets) > 0 && (action == "snooze" || action == "unsnooze") {
		return nil, fmt.Errorf("%s_threads is not supported on official Google Workspace MCP (gmailmcp.googleapis.com does not expose snooze); use archive_threads, label_threads, or the Dux Mail desktop UI", action)
	}

	if len(localIDs) > 0 {
		if s.invoker == nil {
			return nil, errors.New("daemon unavailable (--no-daemon)")
		}
		if s.gmailBackend == GmailBackendOfficial {
			for _, id := range localIDs {
				var detail models.ThreadDetail
				if err := s.callJSON(ctx, "threads.get", map[string]any{"id": id}, &detail); err != nil {
					return nil, err
				}
				if err := s.checkLocalThreadOwnership(ctx, detail); err != nil {
					return nil, err
				}
			}
		}
		method, ok := daemonTriageMethod(action, args)
		if !ok {
			return nil, fmt.Errorf("unsupported triage action %q", action)
		}
		params := map[string]any{"ids": localIDs}
		if action == "snooze" && strArg(args, "until") != "" {
			params["until"] = strArg(args, "until")
		}
		if _, err := s.invoker.Call(ctx, method, params); err != nil {
			return nil, err
		}
	}

	var (
		gmailApprovals []map[string]any
		gmailDenied    int
		gmailApplied   int
		firstErr       error
	)
	if len(gmailTargets) > 0 {
		sem := make(chan struct{}, 3)
		var (
			wg sync.WaitGroup
			mu sync.Mutex
		)
		for _, tgt := range gmailTargets {
			wg.Add(1)
			go func(t resolvedTriageTarget) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				denied, err := s.executeGmailTriage(ctx, action, t)
				mu.Lock()
				defer mu.Unlock()
				if denied {
					gmailDenied++
					return
				}
				if err != nil {
					var ireq *gmailmcp.InputRequiredError
					if errors.As(err, &ireq) {
						gmailApprovals = append(gmailApprovals, s.registerPendingGmailApproval(
							oauth.AgentAccount{AccountID: ireq.AccountID, Email: ireq.AccountEmail, Endpoint: ireq.Endpoint},
							ireq.Endpoint,
							ireq,
							gmailResumeFormatOpts{},
						))
					} else if firstErr == nil {
						firstErr = err
					}
					return
				}
				gmailApplied++
			}(tgt)
		}
		wg.Wait()
		if firstErr != nil && gmailApplied == 0 && len(gmailApprovals) == 0 && gmailDenied == 0 {
			return nil, firstErr
		}
	}

	if len(gmailApprovals) > 0 {
		st := "partial_approval_required"
		if len(localIDs) == 0 && gmailApplied == 0 && gmailDenied == 0 {
			st = "approval_required"
		}
		out := map[string]any{
			"status":            st,
			"action":            action,
			"threadIds":         args["threadIds"],
			"approvalsRequired": gmailApprovals,
		}
		if firstErr != nil {
			out["partialError"] = firstErr.Error()
		}
		return out, nil
	}
	if len(gmailTargets) > 0 && len(localIDs) == 0 {
		if gmailApplied == 0 && gmailDenied > 0 {
			return map[string]any{"status": "denied", "action": action, "threadIds": args["threadIds"]}, nil
		}
		if action == "snooze" {
			return map[string]any{"status": "snoozed", "threadIds": args["threadIds"]}, nil
		}
		out := map[string]any{"status": "applied", "action": action, "threadIds": args["threadIds"]}
		if firstErr != nil {
			out["partialError"] = firstErr.Error()
		}
		return out, nil
	}
	if action == "snooze" {
		if until := strArg(args, "until"); until == "" {
			return map[string]any{"status": "snoozed_preset", "threadIds": args["threadIds"]}, nil
		} else {
			return map[string]any{"status": "snoozed", "threadIds": args["threadIds"], "until": until}, nil
		}
	}
	status := "queued"
	if len(gmailTargets) > 0 {
		status = "applied"
	}
	return map[string]any{"status": status, "threadIds": args["threadIds"]}, nil
}

func daemonTriageMethod(action string, args map[string]any) (string, bool) {
	switch action {
	case "archive":
		return "ops.archive", true
	case "move_to_inbox":
		return "ops.unarchive", true
	case "mark_read":
		return "ops.markRead", true
	case "mark_unread":
		return "ops.markUnread", true
	case "star":
		return "ops.star", true
	case "unstar":
		return "ops.unstar", true
	case "spam":
		return "ops.spam", true
	case "unspam":
		return "ops.unspam", true
	case "trash":
		return "ops.trash", true
	case "snooze":
		if strArg(args, "until") == "" {
			return "ops.snoozePreset", true
		}
		return "ops.snooze", true
	case "unsnooze":
		return "ops.unsnooze", true
	default:
		return "", false
	}
}

func (s *Server) executeGmailTriage(ctx context.Context, action string, t resolvedTriageTarget) (bool, error) {
	cli, agentAcct, resolvedEP, err := s.gmailClient(ctx, t.acctEmail)
	if err != nil {
		return false, err
	}
	runStep := func(op func() error) (bool, error) {
		err := op()
		if err == nil {
			return false, nil
		}
		var ireq *gmailmcp.InputRequiredError
		if !errors.As(err, &ireq) {
			return false, err
		}
		ireq.AccountID = agentAcct.AccountID
		ireq.AccountEmail = agentAcct.Email
		ireq.Endpoint = resolvedEP
		if !s.clientElicitation.Load() {
			return false, ireq
		}
		_, denied, rerr := s.resumeInteractiveRaw(ctx, cli, agentAcct, resolvedEP, ireq)
		return denied, rerr
	}
	switch action {
	case "archive":
		return runStep(func() error { return cli.UnlabelThread(ctx, t.providerThreadID, []string{"INBOX"}) })
	case "move_to_inbox":
		return runStep(func() error { return cli.LabelThread(ctx, t.providerThreadID, []string{"INBOX"}) })
	case "mark_read":
		return runStep(func() error { return cli.UnlabelThread(ctx, t.providerThreadID, []string{"UNREAD"}) })
	case "mark_unread":
		return runStep(func() error { return cli.LabelThread(ctx, t.providerThreadID, []string{"UNREAD"}) })
	case "star":
		return runStep(func() error { return cli.LabelThread(ctx, t.providerThreadID, []string{"STARRED"}) })
	case "unstar":
		return runStep(func() error { return cli.UnlabelThread(ctx, t.providerThreadID, []string{"STARRED"}) })
	case "spam":
		return runStep(func() error { return cli.MarkThreadSpam(ctx, t.providerThreadID) })
	case "unspam":
		if denied, err := runStep(func() error { return cli.UnmarkThreadSpam(ctx, t.providerThreadID) }); err != nil || denied {
			return denied, err
		}
		return runStep(func() error { return cli.LabelThread(ctx, t.providerThreadID, []string{"INBOX"}) })
	case "trash":
		return runStep(func() error { return cli.TrashThread(ctx, t.providerThreadID) })
	default:
		return false, fmt.Errorf("unsupported Gmail MCP triage action %q", action)
	}
}

// --- Outbound Send, Reply, Forward & HITL Elicitation -----------------

func checkSendEndpoint(acctEmail, resolvedEndpoint string) error {
	if strings.HasSuffix(strings.TrimRight(resolvedEndpoint, "/"), "/v1self") {
		return fmt.Errorf("endpoint /mcp/v1self for %s does not expose direct send, reply, or forward (Google restricts outbound mail on /mcp/v1self); use save_draft or switch to --gmail-endpoint v1", acctEmail)
	}
	return nil
}

func (s *Server) sendEmailFederated(ctx context.Context, args map[string]any) (any, error) {
	acctRef := strArg(args, "account")
	draftID := strArg(args, "draftId")
	if draftID != "" {
		if email, pid, ok := gmailmcp.ParseScopedID(draftID); ok {
			acctRef = email
			draftID = pid
		}
	}
	to := stringSliceArg(args, "to")
	cc := stringSliceArg(args, "cc")
	bcc := stringSliceArg(args, "bcc")
	if draftID == "" && len(to) == 0 && len(cc) == 0 && len(bcc) == 0 {
		return nil, fmt.Errorf("at least one recipient in 'to', 'cc', or 'bcc' is required")
	}
	body := rawStrArg(args, "body")
	htmlBody := rawStrArg(args, "htmlBody")
	attsList := stringSliceArg(args, "attachments")
	if draftID == "" && strings.TrimSpace(body) == "" && strings.TrimSpace(htmlBody) == "" && len(attsList) == 0 {
		return nil, fmt.Errorf("provide at least one of 'body', 'htmlBody', or 'attachments'")
	}

	useMCP, acct, _, err := s.routeSingleTargetAccount(ctx, acctRef, nil)
	if err != nil {
		return nil, err
	}
	if !useMCP {
		if s.invoker == nil {
			return nil, errors.New("daemon unavailable (--no-daemon)")
		}
		params := map[string]any{
			"account":     acct.ID,
			"to":          to,
			"cc":          cc,
			"bcc":         bcc,
			"subject":     strArg(args, "subject"),
			"body":        body,
			"htmlBody":    htmlBody,
			"format":      strArg(args, "format"),
			"attachments": attsList,
			"draftId":     strArg(args, "draftId"),
		}
		if _, err := s.invoker.Call(ctx, "ops.compose", params); err != nil {
			return nil, err
		}
		return map[string]any{"status": "queued_for_send", "accountId": acct.ID, "to": to, "subject": strArg(args, "subject")}, nil
	}

	cli, agentAcct, resolvedEP, err := s.gmailClient(ctx, acct.Email)
	if err != nil {
		return nil, err
	}
	if err := checkSendEndpoint(agentAcct.Email, resolvedEP); err != nil {
		return nil, err
	}

	plainBody, htmlDoc, _ := mailmime.ResolveOutgoingBodies(body, htmlBody, strArg(args, "format"))
	atts, err := buildMCPAttachments(attsList)
	if err != nil {
		return nil, err
	}

	// Google's send_message ignores content fields when draftId is set; update the draft first only if new body/attachment edits were supplied.
	if draftID != "" && (strings.TrimSpace(plainBody) != "" || strings.TrimSpace(htmlDoc) != "" || len(atts) > 0) {
		if _, uerr := cli.UpdateDraft(ctx, gmailmcp.UpdateDraftParams{
			DraftID:     draftID,
			To:          to,
			Cc:          cc,
			Bcc:         bcc,
			Subject:     strArg(args, "subject"),
			Body:        plainBody,
			HTMLBody:    htmlDoc,
			Attachments: atts,
		}); uerr != nil {
			if paused, handled, herr := s.handleGmailPreStepError(ctx, cli, agentAcct, resolvedEP, uerr, nil); handled {
				if herr != nil {
					return nil, herr
				}
				return paused, nil
			}
		}
	}

	var p gmailmcp.SendMessageParams
	if draftID != "" {
		p = gmailmcp.SendMessageParams{DraftID: draftID}
	} else {
		p = gmailmcp.SendMessageParams{
			To:               to,
			Cc:               cc,
			Bcc:              bcc,
			Subject:          strArg(args, "subject"),
			Body:             plainBody,
			HTMLBody:         htmlDoc,
			IncludeSignature: boolArg(args, "includeSignature", false),
			Attachments:      atts,
		}
	}
	msg, err := cli.SendMessage(ctx, p)
	return s.finishGmailOutbound(ctx, cli, agentAcct, resolvedEP, msg, err)
}

func (s *Server) replyThreadFederated(ctx context.Context, args map[string]any) (any, error) {
	ref, err := parseThreadRef(args["threadId"])
	if err != nil {
		return nil, err
	}
	body := rawStrArg(args, "body")
	htmlBody := rawStrArg(args, "htmlBody")
	attsList := stringSliceArg(args, "attachments")
	if strings.TrimSpace(body) == "" && strings.TrimSpace(htmlBody) == "" && len(attsList) == 0 {
		return nil, fmt.Errorf("reply requires 'body', 'htmlBody', or 'attachments'")
	}

	useMCP, acct, resolvedRef, err := s.routeSingleTargetAccount(ctx, strArg(args, "account"), ref.raw)
	if err != nil {
		return nil, err
	}
	if !useMCP {
		if s.invoker == nil {
			return nil, errors.New("daemon unavailable (--no-daemon)")
		}
		params := map[string]any{
			"id":          resolvedRef.localID,
			"body":        body,
			"htmlBody":    htmlBody,
			"format":      strArg(args, "format"),
			"replyAll":    boolArg(args, "replyAll", false),
			"attachments": attsList,
			"draftId":     strArg(args, "draftId"),
		}
		if _, err := s.invoker.Call(ctx, "ops.reply", params); err != nil {
			return nil, err
		}
		return map[string]any{"status": "queued_for_send", "threadId": resolvedRef.localID, "replyAll": boolArg(args, "replyAll", false)}, nil
	}

	cli, agentAcct, resolvedEP, err := s.gmailClient(ctx, acct.Email)
	if err != nil {
		return nil, err
	}
	if err := checkSendEndpoint(agentAcct.Email, resolvedEP); err != nil {
		return nil, err
	}
	th, err := cli.GetThread(ctx, resolvedRef.providerID, "MINIMAL")
	if err != nil {
		if paused, handled, herr := s.handleGmailPreStepError(ctx, cli, agentAcct, resolvedEP, err, &th); handled {
			if herr != nil {
				return nil, herr
			}
			return paused, nil
		}
	}
	if len(th.Messages) == 0 {
		return nil, fmt.Errorf("thread %s contains no messages to reply to", gmailmcp.FormatScopedID(agentAcct.Email, resolvedRef.providerID))
	}
	targetMsgID := th.Messages[len(th.Messages)-1].ID

	plainBody, htmlDoc, _ := mailmime.ResolveOutgoingBodies(body, htmlBody, strArg(args, "format"))
	atts, err := buildMCPAttachments(attsList)
	if err != nil {
		return nil, err
	}
	msg, err := cli.Reply(ctx, gmailmcp.ReplyParams{
		MessageID:        targetMsgID,
		Body:             plainBody,
		HTMLBody:         htmlDoc,
		ReplyAll:         boolArg(args, "replyAll", false),
		IncludeSignature: boolArg(args, "includeSignature", false),
		Attachments:      atts,
	})
	return s.finishGmailOutbound(ctx, cli, agentAcct, resolvedEP, msg, err)
}

func (s *Server) forwardThreadFederated(ctx context.Context, args map[string]any) (any, error) {
	ref, err := parseThreadRef(args["threadId"])
	if err != nil {
		return nil, err
	}
	to := stringSliceArg(args, "to")
	if len(to) == 0 {
		return nil, fmt.Errorf("at least one recipient in 'to' is required")
	}

	useMCP, acct, resolvedRef, err := s.routeSingleTargetAccount(ctx, strArg(args, "account"), ref.raw)
	if err != nil {
		return nil, err
	}
	if !useMCP {
		if s.invoker == nil {
			return nil, errors.New("daemon unavailable (--no-daemon)")
		}
		params := map[string]any{
			"id":       resolvedRef.localID,
			"to":       to,
			"body":     rawStrArg(args, "body"),
			"htmlBody": rawStrArg(args, "htmlBody"),
			"format":   strArg(args, "format"),
		}
		if _, err := s.invoker.Call(ctx, "ops.forward", params); err != nil {
			return nil, err
		}
		return map[string]any{"status": "queued_for_send", "threadId": resolvedRef.localID, "to": to}, nil
	}

	cli, agentAcct, resolvedEP, err := s.gmailClient(ctx, acct.Email)
	if err != nil {
		return nil, err
	}
	if err := checkSendEndpoint(agentAcct.Email, resolvedEP); err != nil {
		return nil, err
	}
	th, err := cli.GetThread(ctx, resolvedRef.providerID, "MINIMAL")
	if err != nil {
		if paused, handled, herr := s.handleGmailPreStepError(ctx, cli, agentAcct, resolvedEP, err, &th); handled {
			if herr != nil {
				return nil, herr
			}
			return paused, nil
		}
	}
	if len(th.Messages) == 0 {
		return nil, fmt.Errorf("thread %s contains no messages to forward", gmailmcp.FormatScopedID(agentAcct.Email, resolvedRef.providerID))
	}
	targetMsgID := th.Messages[len(th.Messages)-1].ID

	plainBody, htmlDoc, _ := mailmime.ResolveOutgoingBodies(rawStrArg(args, "body"), rawStrArg(args, "htmlBody"), strArg(args, "format"))
	msg, err := cli.Forward(ctx, gmailmcp.ForwardParams{
		MessageID:        targetMsgID,
		To:               to,
		ForwardText:      plainBody,
		HTMLBody:         htmlDoc,
		IncludeSignature: boolArg(args, "includeSignature", false),
	})
	return s.finishGmailOutbound(ctx, cli, agentAcct, resolvedEP, msg, err)
}

type gmailResumeFormatOpts struct {
	MaxBodyChars int
	OnlyLatest   bool
	LatestCount  int
}

func (s *Server) handleGmailPreStepError(
	ctx context.Context,
	cli *gmailmcp.Client,
	acct oauth.AgentAccount,
	resolvedEP string,
	err error,
	decodeInto any,
) (pausedResp map[string]any, handled bool, retErr error) {
	var ireq *gmailmcp.InputRequiredError
	if !errors.As(err, &ireq) {
		return nil, true, err
	}
	ireq.AccountID = acct.AccountID
	ireq.AccountEmail = acct.Email
	ireq.Endpoint = resolvedEP
	if !s.clientElicitation.Load() {
		return s.registerPendingGmailApproval(acct, resolvedEP, ireq, gmailResumeFormatOpts{}), true, nil
	}
	rawRes, denied, rerr := s.resumeInteractiveRaw(ctx, cli, acct, resolvedEP, ireq)
	if rerr != nil {
		return nil, true, rerr
	}
	if denied {
		return map[string]any{
			"status":       "denied",
			"accountEmail": acct.Email,
			"tool":         ireq.ToolName,
		}, true, nil
	}
	if decodeInto != nil {
		if derr := gmailmcp.DecodeResult(rawRes, decodeInto); derr != nil {
			return nil, true, derr
		}
	}
	return nil, false, nil
}

func (s *Server) finishGmailOutbound(
	ctx context.Context,
	cli *gmailmcp.Client,
	acct oauth.AgentAccount,
	resolvedEP string,
	msg gmailmcp.Message,
	err error,
) (any, error) {
	if err == nil {
		return formatSentGmailMessage(acct, msg), nil
	}
	var ireq *gmailmcp.InputRequiredError
	if !errors.As(err, &ireq) {
		return nil, err
	}
	return s.handleGmailInputRequired(ctx, cli, acct, resolvedEP, ireq, gmailResumeFormatOpts{})
}

func (s *Server) handleGmailInputRequired(
	ctx context.Context,
	cli *gmailmcp.Client,
	acct oauth.AgentAccount,
	resolvedEP string,
	ireq *gmailmcp.InputRequiredError,
	opts gmailResumeFormatOpts,
) (map[string]any, error) {
	ireq.AccountID = acct.AccountID
	ireq.AccountEmail = acct.Email
	ireq.Endpoint = resolvedEP

	if s.clientElicitation.Load() {
		return s.proxyInteractiveElicitation(ctx, cli, acct, resolvedEP, ireq, opts)
	}
	return s.registerPendingGmailApproval(acct, resolvedEP, ireq, opts), nil
}

func (s *Server) registerPendingGmailApproval(
	acct oauth.AgentAccount,
	resolvedEP string,
	ireq *gmailmcp.InputRequiredError,
	opts gmailResumeFormatOpts,
) map[string]any {
	reqKey := ireq.RequestKey
	if reqKey == "" {
		reqKey = "approval_choice"
	}
	fieldKey := ireq.FieldKey
	if fieldKey == "" {
		fieldKey = "approval_choice"
	}
	if resolvedEP == "" {
		resolvedEP = ireq.Endpoint
	}

	token := newRandomToken(16)
	s.pendingApprovalsMu.Lock()
	if s.pendingApprovals == nil {
		s.pendingApprovals = map[string]pendingGmailApproval{}
	}
	// Garbage-collect expired entries.
	now := s.now()
	for k, v := range s.pendingApprovals {
		if now.After(v.ExpiresAt) {
			delete(s.pendingApprovals, k)
		}
	}
	s.pendingApprovals[token] = pendingGmailApproval{
		AccountID:     acct.AccountID,
		AccountEmail:  acct.Email,
		Endpoint:      resolvedEP,
		ToolName:      ireq.ToolName,
		Arguments:     ireq.Arguments,
		RequestState:  ireq.RequestState,
		RequestKey:    reqKey,
		FieldKey:      fieldKey,
		PromptMessage: ireq.PromptMessage,
		QuestionTitle: ireq.QuestionTitle,
		Choices:       append([]string(nil), ireq.Choices...),
		ChoiceLabels:  append([]string(nil), ireq.ChoiceLabels...),
		MaxBodyChars:  opts.MaxBodyChars,
		OnlyLatest:    opts.OnlyLatest,
		LatestCount:   opts.LatestCount,
		ExpiresAt:     now.Add(pendingApprovalTTL),
	}
	s.pendingApprovalsMu.Unlock()

	out := map[string]any{
		"status":        "approval_required",
		"approvalToken": token,
		"accountId":     acct.AccountID,
		"accountEmail":  acct.Email,
		"tool":          ireq.ToolName,
		"message":       ireq.PromptMessage,
		"choices":       ireq.Choices,
		"instructions":  "Google Workspace MCP requires human confirmation before completing this action. Present the prompt and choices to the user and call confirm_gmail_action with approvalToken and the chosen decision (e.g. 'approve', 'deny', 'allow_resource_always', or 'allow_tool_always').",
	}
	if ireq.QuestionTitle != "" {
		out["title"] = ireq.QuestionTitle
	}
	if len(ireq.ChoiceLabels) > 0 {
		out["choiceLabels"] = ireq.ChoiceLabels
	}
	return out
}

func formatSentGmailMessage(acct oauth.AgentAccount, msg gmailmcp.Message) map[string]any {
	out := map[string]any{
		"status":            "sent",
		"id":                msg.ID,
		"providerMessageId": msg.ID,
		"accountId":         acct.AccountID,
		"accountEmail":      acct.Email,
		"to":                msg.ToRecipients,
		"subject":           msg.Subject,
	}
	if msg.ThreadID != "" {
		out["threadId"] = gmailmcp.FormatScopedID(acct.Email, msg.ThreadID)
		out["providerThreadId"] = msg.ThreadID
	}
	if msg.ViewURL != "" {
		out["viewUrl"] = msg.ViewURL
	}
	return out
}

func (s *Server) proxyInteractiveElicitation(
	ctx context.Context,
	cli *gmailmcp.Client,
	acct oauth.AgentAccount,
	resolvedEP string,
	ireq *gmailmcp.InputRequiredError,
	opts gmailResumeFormatOpts,
) (map[string]any, error) {
	res, denied, err := s.resumeInteractiveRaw(ctx, cli, acct, resolvedEP, ireq)
	if err != nil {
		return nil, err
	}
	if denied {
		return map[string]any{
			"status":       "denied",
			"accountEmail": acct.Email,
			"tool":         ireq.ToolName,
		}, nil
	}
	return s.formatResumedGmailResult(ctx, acct, ireq.ToolName, ireq.Arguments, res, opts)
}

func (s *Server) resumeInteractiveRaw(
	ctx context.Context,
	cli *gmailmcp.Client,
	acct oauth.AgentAccount,
	resolvedEP string,
	ireq *gmailmcp.InputRequiredError,
) (*gmailmcp.CallToolResult, bool, error) {
	cur := ireq
	for round := 0; round < 5; round++ {
		if cur.AccountEmail == "" {
			cur.AccountEmail = acct.Email
		}
		if cur.AccountID == "" {
			cur.AccountID = acct.AccountID
		}
		if cur.Endpoint == "" {
			cur.Endpoint = resolvedEP
		}
		elicitParams := buildClientElicitationParams(cur)
		resp, err := s.sendClientRequest(ctx, "elicitation/create", elicitParams)
		if err != nil {
			return nil, false, fmt.Errorf("MCP elicitation/create failed: %w", err)
		}
		if resp.Error != nil {
			return nil, false, fmt.Errorf("MCP elicitation rejected (%d): %s", resp.Error.Code, resp.Error.Message)
		}

		var parsed struct {
			Action  string         `json:"action"`
			Content map[string]any `json:"content"`
		}
		if err := json.Unmarshal(resp.Result, &parsed); err != nil {
			return nil, false, fmt.Errorf("invalid elicitation response: %w", err)
		}
		action := strings.ToLower(strings.TrimSpace(parsed.Action))
		if action == "" {
			action = "decline"
		}
		reqKey := cur.RequestKey
		if reqKey == "" {
			reqKey = "approval_choice"
		}
		fieldKey := cur.FieldKey
		if fieldKey == "" {
			fieldKey = "approval_choice"
		}

		choice := ""
		isDeny := action != "accept"
		if !isDeny {
			if c, ok := parsed.Content[fieldKey].(string); ok && c != "" {
				choice = c
			} else if c, ok := parsed.Content["approval_choice"].(string); ok && c != "" {
				choice = c
			} else if slices.Contains(cur.Choices, "ALLOW_ONCE") {
				choice = "ALLOW_ONCE"
			} else if len(cur.Choices) > 0 {
				choice = cur.Choices[0]
			} else {
				choice = "ALLOW_ONCE"
			}
			if strings.Contains(strings.ToUpper(choice), "DENY") {
				isDeny = true
			}
		} else if len(cur.Choices) == 0 || slices.Contains(cur.Choices, "DENY_ONCE") {
			action = "accept"
			choice = "DENY_ONCE"
		}

		inputResponses := buildInputResponses(reqKey, fieldKey, action, choice)
		res, rerr := cli.ResumeTool(ctx, cur.ToolName, cur.Arguments, cur.RequestState, inputResponses)
		if isDeny {
			if rerr == nil && cur.ToolName == "search_threads" && res != nil {
				return res, false, nil
			}
			if rerr != nil && !isUserDeniedMCPError(rerr) {
				var nextReq *gmailmcp.InputRequiredError
				if !errors.As(rerr, &nextReq) {
					return nil, true, rerr
				}
			}
			return nil, true, nil
		}
		if rerr != nil {
			var nextReq *gmailmcp.InputRequiredError
			if errors.As(rerr, &nextReq) {
				cur = nextReq
				continue
			}
			return nil, false, rerr
		}
		return res, false, nil
	}
	return nil, false, fmt.Errorf("exceeded maximum interactive confirmation rounds for %s", ireq.ToolName)
}

func buildClientElicitationParams(ireq *gmailmcp.InputRequiredError) map[string]any {
	reqKey := ireq.RequestKey
	if reqKey == "" {
		reqKey = "approval_choice"
	}
	if ac, ok := ireq.InputRequests[reqKey].(map[string]any); ok {
		if params, ok := ac["params"].(map[string]any); ok {
			return params
		}
	}
	fieldKey := ireq.FieldKey
	if fieldKey == "" {
		fieldKey = "approval_choice"
	}
	choices := ireq.Choices
	if len(choices) == 0 {
		choices = []string{"ALLOW_ONCE", "DENY_ONCE"}
	}
	msg := ireq.PromptMessage
	if msg == "" {
		msg = fmt.Sprintf("Approve %s on %s?", ireq.ToolName, ireq.AccountEmail)
	}
	prop := map[string]any{
		"type": "string",
		"enum": choices,
	}
	if ireq.QuestionTitle != "" {
		prop["title"] = ireq.QuestionTitle
	}
	if len(ireq.ChoiceLabels) == len(choices) && len(choices) > 0 {
		prop["enumNames"] = ireq.ChoiceLabels
	}
	return map[string]any{
		"mode":    "form",
		"message": msg,
		"requestedSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				fieldKey: prop,
			},
			"required": []string{fieldKey},
		},
	}
}

func buildInputResponses(reqKey, fieldKey, action, choice string) map[string]any {
	if reqKey == "" {
		reqKey = "approval_choice"
	}
	if fieldKey == "" {
		fieldKey = "approval_choice"
	}
	entry := map[string]any{
		"action": action,
	}
	if action == "accept" && choice != "" {
		entry["content"] = map[string]any{
			fieldKey: choice,
		}
	}
	return map[string]any{
		reqKey: entry,
	}
}

func resolveApprovalDecision(rawDecision string, choices []string) (action, choice string, isDeny bool, err error) {
	raw := strings.TrimSpace(rawDecision)
	lower := strings.ToLower(raw)
	upper := strings.ToUpper(raw)

	denyOutcome := func() (string, string, bool, error) {
		if len(choices) == 0 || slices.Contains(choices, "DENY_ONCE") {
			return "accept", "DENY_ONCE", true, nil
		}
		return "decline", "", true, nil
	}

	requireChoice := func(target string) (string, string, bool, error) {
		if len(choices) > 0 && !slices.Contains(choices, target) {
			return "", "", false, fmt.Errorf("decision %q (%s) is not offered for this prompt (available choices: %s)", rawDecision, target, strings.Join(choices, ", "))
		}
		return "accept", target, false, nil
	}

	switch lower {
	case "deny", "deny_once":
		return denyOutcome()
	case "approve", "allow_once":
		if len(choices) == 0 || slices.Contains(choices, "ALLOW_ONCE") {
			return "accept", "ALLOW_ONCE", false, nil
		}
		return "", "", false, fmt.Errorf("decision %q (ALLOW_ONCE) is not offered for this prompt (available choices: %s)", rawDecision, strings.Join(choices, ", "))
	case "allow_resource_always":
		return requireChoice("ALLOW_RESOURCE_ALWAYS")
	case "allow_tool_always":
		return requireChoice("ALLOW_TOOL_ALWAYS")
	case "allow_audience_always":
		return requireChoice("ALLOW_AUDIENCE_ALWAYS")
	case "allow_always":
		if len(choices) == 0 {
			return "accept", "ALLOW_ALWAYS", false, nil
		}
		for _, cand := range []string{"ALLOW_ALWAYS", "ALLOW_RESOURCE_ALWAYS", "ALLOW_AUDIENCE_ALWAYS", "ALLOW_TOOL_ALWAYS", "ALLOW_ONCE"} {
			if slices.Contains(choices, cand) {
				return "accept", cand, false, nil
			}
		}
		return "", "", false, fmt.Errorf("decision %q could not match any offered choice (%s)", rawDecision, strings.Join(choices, ", "))
	default:
		for _, c := range choices {
			if c == raw || strings.EqualFold(c, raw) {
				if strings.Contains(strings.ToUpper(c), "DENY") {
					return "accept", c, true, nil
				}
				return "accept", c, false, nil
			}
		}
		if len(choices) == 0 {
			switch upper {
			case "ALLOW_ONCE", "ALLOW_ALWAYS", "ALLOW_RESOURCE_ALWAYS", "ALLOW_TOOL_ALWAYS", "ALLOW_AUDIENCE_ALWAYS":
				return "accept", upper, false, nil
			}
		}
		return "", "", false, fmt.Errorf("invalid decision %q (want 'approve', 'deny', 'allow_always', 'allow_resource_always', 'allow_tool_always', 'allow_audience_always', or one of [%s])", rawDecision, strings.Join(choices, ", "))
	}
}

func isUserDeniedMCPError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "userdenied") ||
		strings.Contains(lower, "user_denied") ||
		strings.Contains(lower, "denied by user") ||
		strings.Contains(lower, "user declined")
}

func (s *Server) formatResumedGmailResult(
	ctx context.Context,
	acct oauth.AgentAccount,
	toolName string,
	args map[string]any,
	res *gmailmcp.CallToolResult,
	opts gmailResumeFormatOpts,
) (map[string]any, error) {
	switch toolName {
	case "send_message", "reply", "forward":
		var msg gmailmcp.Message
		if err := gmailmcp.DecodeResult(res, &msg); err != nil {
			return nil, err
		}
		return formatSentGmailMessage(acct, msg), nil

	case "get_thread":
		var th gmailmcp.Thread
		if err := gmailmcp.DecodeResult(res, &th); err != nil {
			return nil, err
		}
		latestCount := opts.LatestCount
		if latestCount <= 0 {
			latestCount = 5
		}
		out := s.formatGmailThreadDetail(acct, th, opts.MaxBodyChars, opts.OnlyLatest, latestCount)
		out["securityNotice"] = untrustedEmailNotice
		return out, nil

	case "search_threads":
		var sr gmailmcp.SearchThreadsResponse
		if err := gmailmcp.DecodeResult(res, &sr); err != nil {
			return nil, err
		}
		labels, _ := s.gmailAccountLabels(ctx, models.AccountView{
			ID:    acct.AccountID,
			Email: acct.Email,
			Type:  "gmail",
		}, nil, false)
		nameByID := make(map[string]string, len(labels))
		for _, l := range labels {
			nameByID[l.ID] = l.Name
		}
		items := make([]map[string]any, 0, len(sr.Threads))
		for _, th := range sr.Threads {
			s.rememberThreadAccount(th.ID, acct.Email)
			item, _ := mapGmailThreadSummary(th, acct.AccountID, acct.Email, nameByID)
			items = append(items, item)
		}
		out := map[string]any{
			"securityNotice": untrustedEmailNotice,
			"accountEmail":   acct.Email,
			"count":          len(items),
			"threads":        items,
		}
		if sr.NextPageToken != "" {
			out["nextPageTokens"] = map[string]string{acct.Email: sr.NextPageToken}
		}
		if sr.OmittedContent != nil && len(sr.OmittedContent.OmittedReasonCounts) > 0 {
			out["omittedContent"] = map[string]gmailmcp.OmittedContentSummary{acct.Email: *sr.OmittedContent}
		}
		return out, nil

	case "list_drafts":
		var ld gmailmcp.ListDraftsResponse
		if err := gmailmcp.DecodeResult(res, &ld); err != nil {
			return nil, err
		}
		drafts := make([]map[string]any, 0, len(ld.Drafts))
		for _, d := range ld.Drafts {
			drafts = append(drafts, formatGmailDraftItem(acct, d, false))
		}
		return map[string]any{
			"accountEmail": acct.Email,
			"count":        len(drafts),
			"drafts":       drafts,
		}, nil

	case "create_draft", "update_draft":
		var d gmailmcp.Draft
		if err := gmailmcp.DecodeResult(res, &d); err != nil {
			return nil, err
		}
		return formatGmailDraftItem(acct, d, true), nil

	case "trash_thread", "untrash_thread", "mark_thread_spam", "unmark_thread_spam", "label_thread", "unlabel_thread":
		return map[string]any{
			"status":       "applied",
			"tool":         toolName,
			"accountEmail": acct.Email,
			"arguments":    args,
		}, nil

	case "create_label", "update_label":
		var lbl gmailmcp.Label
		if err := gmailmcp.DecodeResult(res, &lbl); err != nil {
			return nil, err
		}
		s.invalidateLabelsCache()
		return map[string]any{
			"status": "applied",
			"label":  mcpLabelToView(acct.AccountID, lbl),
		}, nil

	default:
		var decoded any
		if err := gmailmcp.DecodeResult(res, &decoded); err != nil {
			return nil, err
		}
		return map[string]any{
			"status":       "completed",
			"tool":         toolName,
			"accountEmail": acct.Email,
			"result":       decoded,
		}, nil
	}
}

func (s *Server) confirmGmailActionHandler(ctx context.Context, args map[string]any) (any, error) {
	if s.gmailGateway == nil {
		return nil, errors.New("Gmail MCP gateway is not configured")
	}
	token := strArg(args, "approvalToken")
	if token == "" {
		return nil, errors.New("approvalToken is required")
	}
	rawDecision := strArg(args, "decision")

	s.pendingApprovalsMu.Lock()
	entry, ok := s.pendingApprovals[token]
	if ok {
		delete(s.pendingApprovals, token)
	}
	s.pendingApprovalsMu.Unlock()

	if !ok {
		return nil, errors.New("unknown or already-used approvalToken")
	}
	if s.now().After(entry.ExpiresAt) {
		return nil, errors.New("approvalToken expired; repeat the request to start a fresh confirmation")
	}

	action, choice, isDeny, derr := resolveApprovalDecision(rawDecision, entry.Choices)
	if derr != nil {
		// Restore unused token on validation error so the caller can retry with a valid decision.
		s.pendingApprovalsMu.Lock()
		s.pendingApprovals[token] = entry
		s.pendingApprovalsMu.Unlock()
		return nil, derr
	}

	cli, agentAcct, resolvedEP, err := s.gmailGateway.ClientFor(ctx, entry.AccountEmail, entry.Endpoint)
	if err != nil {
		return nil, err
	}
	if agentAcct.AccountID == "" {
		agentAcct.AccountID = entry.AccountID
	}

	inputResponses := buildInputResponses(entry.RequestKey, entry.FieldKey, action, choice)
	res, rerr := cli.ResumeTool(ctx, entry.ToolName, entry.Arguments, entry.RequestState, inputResponses)
	if rerr != nil {
		var ireq *gmailmcp.InputRequiredError
		if errors.As(rerr, &ireq) {
			ireq.AccountID = agentAcct.AccountID
			ireq.AccountEmail = agentAcct.Email
			ireq.Endpoint = resolvedEP
			return s.registerPendingGmailApproval(agentAcct, resolvedEP, ireq, gmailResumeFormatOpts{
				MaxBodyChars: entry.MaxBodyChars,
				OnlyLatest:   entry.OnlyLatest,
				LatestCount:  entry.LatestCount,
			}), nil
		}
		if isDeny {
			out := map[string]any{
				"status":       "denied",
				"accountEmail": agentAcct.Email,
				"tool":         entry.ToolName,
			}
			if !isUserDeniedMCPError(rerr) {
				out["upstreamError"] = rerr.Error()
			}
			return out, nil
		}
		return nil, rerr
	}
	if isDeny {
		if entry.ToolName == "search_threads" && res != nil {
			out, ferr := s.formatResumedGmailResult(ctx, agentAcct, entry.ToolName, entry.Arguments, res, gmailResumeFormatOpts{
				MaxBodyChars: entry.MaxBodyChars,
				OnlyLatest:   entry.OnlyLatest,
				LatestCount:  entry.LatestCount,
			})
			if ferr == nil {
				out["status"] = "denied"
				return out, nil
			}
		}
		return map[string]any{
			"status":       "denied",
			"accountEmail": agentAcct.Email,
			"tool":         entry.ToolName,
		}, nil
	}
	return s.formatResumedGmailResult(ctx, agentAcct, entry.ToolName, entry.Arguments, res, gmailResumeFormatOpts{
		MaxBodyChars: entry.MaxBodyChars,
		OnlyLatest:   entry.OnlyLatest,
		LatestCount:  entry.LatestCount,
	})
}

// --- Labels -----------------------------------------------------------

func (s *Server) gmailAccountLabels(ctx context.Context, acct models.AccountView, cli *gmailmcp.Client, refresh bool) ([]models.LabelView, error) {
	cacheKey := "gm:" + acct.ID
	if !refresh && s.cacheTTL > 0 {
		s.cacheMu.Lock()
		entry, ok := s.labelsCache[cacheKey]
		if ok && s.now().Sub(entry.cachedAt) < s.cacheTTL {
			out := append([]models.LabelView(nil), entry.labels...)
			s.cacheMu.Unlock()
			return out, nil
		}
		s.cacheMu.Unlock()
	}

	if cli == nil {
		var err error
		cli, _, _, err = s.gmailClient(ctx, acct.Email)
		if err != nil {
			return nil, err
		}
	}
	rawLabels, err := cli.ListLabels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]models.LabelView, 0, len(rawLabels))
	for _, rl := range rawLabels {
		if rl.LabelID == "" || strings.EqualFold(rl.LabelType, "SYSTEM") || gmailmcp.IsSystemLabelID(rl.LabelID) {
			continue
		}
		out = append(out, mcpLabelToView(acct.ID, rl))
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})

	if s.cacheTTL > 0 {
		s.cacheMu.Lock()
		if s.labelsCache == nil {
			s.labelsCache = map[string]labelsCacheEntry{}
		}
		s.labelsCache[cacheKey] = labelsCacheEntry{
			labels:   append([]models.LabelView(nil), out...),
			cachedAt: s.now(),
		}
		s.cacheMu.Unlock()
	}
	return out, nil
}

func mcpLabelToView(accountID string, rl gmailmcp.Label) models.LabelView {
	var bg, text string
	if rl.Color != nil {
		bg = strings.ToLower(rl.Color.BackgroundColor)
		text = strings.ToLower(rl.Color.TextColor)
	}
	if bg == "" && rl.ColorPreset != "" {
		bg, text = gmailmcp.PresetToHex(rl.ColorPreset)
	}
	return models.LabelView{
		ID:        rl.LabelID,
		AccountID: accountID,
		Name:      rl.Name,
		ColorBg:   bg,
		ColorText: text,
	}
}

func (s *Server) listLabelsFederated(ctx context.Context, acctID string, refresh bool) ([]models.LabelView, error) {
	part, err := s.partitionAccounts(ctx, acctID)
	if err != nil {
		return nil, err
	}
	if len(part.gmailMCP) == 0 {
		return s.listLabelsDaemon(ctx, acctID, refresh)
	}

	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		firstErr error
		all      []models.LabelView
	)
	for _, ga := range part.gmailMCP {
		wg.Add(1)
		go func(acct models.AccountView) {
			defer wg.Done()
			lbls, lerr := s.gmailAccountLabels(ctx, acct, nil, refresh)
			mu.Lock()
			if lerr != nil {
				if firstErr == nil {
					firstErr = lerr
				}
			} else {
				all = append(all, lbls...)
			}
			mu.Unlock()
		}(ga)
	}
	for _, da := range part.daemon {
		if !slices.Contains(da.Capabilities, "labels") {
			continue
		}
		wg.Add(1)
		go func(acct models.AccountView) {
			defer wg.Done()
			lbls, lerr := s.listLabelsDaemon(ctx, acct.ID, refresh)
			mu.Lock()
			if lerr == nil {
				all = append(all, lbls...)
			}
			mu.Unlock()
		}(da)
	}
	wg.Wait()
	if firstErr != nil && len(all) == 0 {
		return nil, firstErr
	}
	if all == nil {
		all = []models.LabelView{}
	}
	return all, nil
}

func (s *Server) labelThreadsFederated(ctx context.Context, args map[string]any) (any, error) {
	refs, err := parseThreadRefList(args, "threadIds")
	if err != nil {
		return nil, err
	}
	add, remove := stringSliceArg(args, "add"), stringSliceArg(args, "remove")
	if len(add) == 0 && len(remove) == 0 {
		return nil, fmt.Errorf("provide at least one label in 'add' or 'remove'")
	}

	var localIDs []int
	var gmailTargets []resolvedTriageTarget
	for _, r := range refs {
		if r.isLocal {
			if err := s.ensureNumericLocalIDAllowed(ctx, r.localID); err != nil {
				return nil, err
			}
			localIDs = append(localIDs, r.localID)
			continue
		}
		email, rerr := s.resolveGmailAccountForRef(ctx, r.accountEmail, strArg(args, "account"), r.providerID)
		if rerr != nil {
			return nil, rerr
		}
		gmailTargets = append(gmailTargets, resolvedTriageTarget{
			acctEmail:        email,
			providerThreadID: r.providerID,
		})
	}

	if len(localIDs) > 0 {
		if s.invoker == nil {
			return nil, errors.New("daemon unavailable (--no-daemon)")
		}
		if s.gmailBackend == GmailBackendOfficial {
			for _, id := range localIDs {
				var detail models.ThreadDetail
				if err := s.callJSON(ctx, "threads.get", map[string]any{"id": id}, &detail); err != nil {
					return nil, err
				}
				if err := s.checkLocalThreadOwnership(ctx, detail); err != nil {
					return nil, err
				}
			}
		}
		if _, err := s.invoker.Call(ctx, "ops.label", map[string]any{"ids": localIDs, "add": add, "remove": remove}); err != nil {
			return nil, err
		}
	}

	var (
		gmailApprovals []map[string]any
		gmailApplied   int
		gmailDenied    int
	)
	for _, tgt := range gmailTargets {
		part, perr := s.partitionAccounts(ctx, tgt.acctEmail)
		if perr != nil || len(part.gmailMCP) == 0 {
			return nil, fmt.Errorf("Gmail account %s unavailable for label_threads", tgt.acctEmail)
		}
		acct := part.gmailMCP[0]
		cli, agentAcct, resolvedEP, cerr := s.gmailClient(ctx, acct.Email)
		if cerr != nil {
			return nil, cerr
		}
		catalog, lerr := s.gmailAccountLabels(ctx, acct, cli, false)
		if lerr != nil {
			var ireq *gmailmcp.InputRequiredError
			if errors.As(lerr, &ireq) {
				if paused, handled, herr := s.handleGmailPreStepError(ctx, cli, agentAcct, resolvedEP, lerr, nil); handled {
					if herr != nil {
						return nil, herr
					}
					if st, _ := paused["status"].(string); st == "denied" {
						gmailDenied++
						continue
					}
					gmailApprovals = append(gmailApprovals, paused)
					continue
				}
				catalog, lerr = s.gmailAccountLabels(ctx, acct, cli, false)
				if lerr != nil {
					return nil, lerr
				}
			} else {
				return nil, lerr
			}
		}
		resolveIDs := func(specs []string) ([]string, error) {
			var ids []string
			for _, sp := range specs {
				if gmailmcp.IsSystemLabelID(sp) {
					return nil, fmt.Errorf("%q is a system label and cannot be changed with label_threads", sp)
				}
				matched := ""
				for _, l := range catalog {
					if l.ID == sp || strings.EqualFold(l.Name, sp) {
						matched = l.ID
						break
					}
				}
				if matched == "" {
					continue // parity: accounts without that label name skip gracefully
				}
				ids = append(ids, matched)
			}
			return ids, nil
		}
		addIDs, aerr := resolveIDs(add)
		if aerr != nil {
			return nil, aerr
		}
		remIDs, rerr := resolveIDs(remove)
		if rerr != nil {
			return nil, rerr
		}
		targetCompleted := true
		if len(addIDs) > 0 {
			if err := cli.LabelThread(ctx, tgt.providerThreadID, addIDs); err != nil {
				if paused, handled, herr := s.handleGmailPreStepError(ctx, cli, agentAcct, resolvedEP, err, nil); handled {
					if herr != nil {
						return nil, herr
					}
					if st, _ := paused["status"].(string); st == "denied" {
						gmailDenied++
						targetCompleted = false
					} else {
						gmailApprovals = append(gmailApprovals, paused)
						targetCompleted = false
					}
				}
			}
		}
		if targetCompleted && len(remIDs) > 0 {
			if err := cli.UnlabelThread(ctx, tgt.providerThreadID, remIDs); err != nil {
				if paused, handled, herr := s.handleGmailPreStepError(ctx, cli, agentAcct, resolvedEP, err, nil); handled {
					if herr != nil {
						return nil, herr
					}
					if st, _ := paused["status"].(string); st == "denied" {
						gmailDenied++
						targetCompleted = false
					} else {
						gmailApprovals = append(gmailApprovals, paused)
						targetCompleted = false
					}
				}
			}
		}
		if targetCompleted {
			gmailApplied++
		}
	}

	if len(gmailApprovals) > 0 {
		st := "partial_approval_required"
		if len(localIDs) == 0 && gmailApplied == 0 && gmailDenied == 0 {
			st = "approval_required"
		}
		return map[string]any{
			"status":            st,
			"threadIds":         args["threadIds"],
			"add":               add,
			"remove":            remove,
			"approvalsRequired": gmailApprovals,
		}, nil
	}
	if len(gmailTargets) > 0 && len(localIDs) == 0 && gmailApplied == 0 && gmailDenied > 0 {
		return map[string]any{"status": "denied", "threadIds": args["threadIds"], "add": add, "remove": remove}, nil
	}

	status := "queued"
	if len(gmailTargets) > 0 && len(localIDs) == 0 {
		status = "applied"
	}
	return map[string]any{"status": status, "threadIds": args["threadIds"], "add": add, "remove": remove}, nil
}

func (s *Server) createLabelFederated(ctx context.Context, args map[string]any) (any, error) {
	name := strArg(args, "name")
	if name == "" {
		return nil, fmt.Errorf("'name' is required")
	}
	acctID, err := s.labelAccountID(ctx, strArg(args, "account"))
	if err != nil {
		return nil, err
	}
	part, err := s.partitionAccounts(ctx, acctID)
	if err != nil {
		return nil, err
	}
	bg, text := strArg(args, "colorBg"), strArg(args, "colorText")
	if len(part.gmailMCP) == 0 {
		if s.invoker == nil {
			return nil, errors.New("daemon unavailable (--no-daemon)")
		}
		params := map[string]any{"account": acctID, "name": name}
		if bg != "" || text != "" {
			params["colorBg"], params["colorText"] = bg, text
		}
		var created models.LabelView
		if err := s.callJSON(ctx, "labels.create", params, &created); err != nil {
			return nil, err
		}
		s.invalidateLabelsCache()
		return map[string]any{"status": "created", "label": created}, nil
	}

	acct := part.gmailMCP[0]
	cli, agentAcct, resolvedEP, err := s.gmailClient(ctx, acct.Email)
	if err != nil {
		return nil, err
	}
	params := gmailmcp.CreateLabelParams{
		DisplayName:            name,
		AutoCreateParentLabels: true,
		LabelListVisibility:    "LABEL_SHOW",
		MessageListVisibility:  "SHOW",
	}
	if bg != "" || text != "" {
		if bg == "" || text == "" {
			return nil, fmt.Errorf("'colorBg' and 'colorText' must be given together")
		}
		if preset := gmailmcp.LabelColorPreset(bg, text); preset != "" {
			params.ColorPreset = preset
		} else {
			params.Color = &gmailmcp.LabelColor{
				BackgroundColor: strings.ToLower(bg),
				TextColor:       strings.ToLower(text),
			}
		}
	}
	created, err := cli.CreateLabel(ctx, params)
	if err != nil {
		var ireq *gmailmcp.InputRequiredError
		if errors.As(err, &ireq) {
			return s.handleGmailInputRequired(ctx, cli, agentAcct, resolvedEP, ireq, gmailResumeFormatOpts{})
		}
		return nil, err
	}
	s.invalidateLabelsCache()
	return map[string]any{"status": "created", "label": mcpLabelToView(acct.ID, created)}, nil
}

func (s *Server) updateLabelFederated(ctx context.Context, args map[string]any) (any, error) {
	acctRef := strArg(args, "account")
	acctID, err := s.resolveAccountID(ctx, acctRef)
	if err != nil {
		return nil, err
	}
	l, err := s.findLabel(ctx, strArg(args, "label"), acctID)
	if err != nil {
		return nil, err
	}
	part, err := s.partitionAccounts(ctx, l.AccountID)
	if err != nil {
		return nil, err
	}
	newName := strArg(args, "name")
	bg, text := strArg(args, "colorBg"), strArg(args, "colorText")
	removeColor := boolArg(args, "removeColor", false)

	if newName == "" && !removeColor && bg == "" && text == "" {
		return nil, fmt.Errorf("nothing to change: pass 'name', 'colorBg' + 'colorText', or 'removeColor'")
	}
	if !removeColor && (bg != "" || text != "") && (bg == "" || text == "") {
		return nil, fmt.Errorf("'colorBg' and 'colorText' must be given together")
	}

	if len(part.gmailMCP) == 0 {
		if s.invoker == nil {
			return nil, errors.New("daemon unavailable (--no-daemon)")
		}
		params := map[string]any{"account": l.AccountID, "id": l.ID}
		if newName != "" {
			params["name"] = newName
		}
		if removeColor {
			params["colorBg"] = "none"
		} else if bg != "" {
			params["colorBg"], params["colorText"] = bg, text
		}
		var updated models.LabelView
		if err := s.callJSON(ctx, "labels.update", params, &updated); err != nil {
			return nil, err
		}
		s.invalidateLabelsCache()
		return map[string]any{"status": "updated", "label": updated}, nil
	}

	if removeColor {
		return nil, errors.New("removing a label color is not supported by gmailmcp.googleapis.com update_label; pass 'colorBg' + 'colorText' to change the color")
	}
	acct := part.gmailMCP[0]
	cli, agentAcct, resolvedEP, err := s.gmailClient(ctx, acct.Email)
	if err != nil {
		return nil, err
	}
	params := gmailmcp.UpdateLabelParams{
		LabelID:     l.ID,
		DisplayName: newName,
	}
	if bg != "" {
		if preset := gmailmcp.LabelColorPreset(bg, text); preset != "" {
			params.ColorPreset = preset
		} else {
			params.Color = &gmailmcp.LabelColor{
				BackgroundColor: strings.ToLower(bg),
				TextColor:       strings.ToLower(text),
			}
		}
	}
	updated, err := cli.UpdateLabel(ctx, params)
	if err != nil {
		var ireq *gmailmcp.InputRequiredError
		if errors.As(err, &ireq) {
			return s.handleGmailInputRequired(ctx, cli, agentAcct, resolvedEP, ireq, gmailResumeFormatOpts{})
		}
		return nil, err
	}
	s.invalidateLabelsCache()
	return map[string]any{"status": "updated", "label": mcpLabelToView(acct.ID, updated)}, nil
}

func (s *Server) deleteLabelFederated(ctx context.Context, args map[string]any) (any, error) {
	acctID, err := s.resolveAccountID(ctx, strArg(args, "account"))
	if err != nil {
		return nil, err
	}
	l, err := s.findLabel(ctx, strArg(args, "label"), acctID)
	if err != nil {
		return nil, err
	}
	part, err := s.partitionAccounts(ctx, l.AccountID)
	if err != nil {
		return nil, err
	}
	if len(part.gmailMCP) > 0 {
		return nil, errors.New("delete_label is not exposed by Google's official gmailmcp.googleapis.com server yet; delete the label in the Dux Mail desktop app or Gmail web UI")
	}
	if s.invoker == nil {
		return nil, errors.New("daemon unavailable (--no-daemon)")
	}
	if _, err := s.invoker.Call(ctx, "labels.delete", map[string]any{"account": l.AccountID, "id": l.ID}); err != nil {
		return nil, err
	}
	s.invalidateLabelsCache()
	return map[string]any{"status": "deleted", "label": l.Name, "labelId": l.ID, "accountId": l.AccountID}, nil
}

// --- Attachments (desktop-only on Gmail) ------------------------------

func (s *Server) rejectGmailAttachmentInOfficialMode(ctx context.Context, threadRaw any, toolName string) (int, error) {
	ref, err := parseThreadRef(threadRaw)
	if err != nil {
		return 0, err
	}
	if ref.isGmailMCP {
		return 0, fmt.Errorf("%s is not exposed on Google's official gmailmcp.googleapis.com server yet (desktop attachment opening via xdg-open remains unaffected inside Dux Mail)", toolName)
	}
	if err := s.ensureNumericLocalIDAllowed(ctx, ref.localID); err != nil {
		return 0, err
	}
	if s.invoker == nil {
		return 0, errors.New("daemon unavailable (--no-daemon)")
	}
	if s.gmailBackend == GmailBackendOfficial {
		var detail models.ThreadDetail
		if err := s.callJSON(ctx, "threads.get", map[string]any{"id": ref.localID}, &detail); err != nil {
			return 0, err
		}
		if err := s.checkLocalThreadOwnership(ctx, detail); err != nil {
			return 0, err
		}
	}
	return ref.localID, nil
}
