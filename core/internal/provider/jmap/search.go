package jmap

import (
	"context"
	"fmt"
	"html"
	"regexp"
	"strings"

	gojmap "git.sr.ht/~rockorager/go-jmap"
	jmapmail "git.sr.ht/~rockorager/go-jmap/mail"
	"git.sr.ht/~rockorager/go-jmap/mail/email"
	"git.sr.ht/~rockorager/go-jmap/mail/searchsnippet"

	"github.com/arqueon/dux-mail/core/internal/provider"
)

// searchSnippetGet implements RFC 8621 Section 5.1 SearchSnippet/get.
// We define a local request method type because go-jmap's searchsnippet.Get
// currently returns "Mailbox/get" from Name(), while importing searchsnippet
// still registers the SearchSnippet/get response decoder.
type searchSnippetGet struct {
	Account      gojmap.ID               `json:"accountId,omitempty"`
	Filter       email.Filter            `json:"filter,omitempty"`
	EmailIDs     []gojmap.ID             `json:"emailIds,omitempty"`
	ReferenceIDs *gojmap.ResultReference `json:"#emailIds,omitempty"`
}

func (m *searchSnippetGet) Name() string           { return "SearchSnippet/get" }
func (m *searchSnippetGet) Requires() []gojmap.URI { return []gojmap.URI{jmapmail.URI} }

var reHTMLTag = regexp.MustCompile(`<[^>]+>`)

// cleanSearchSnippet turns an RFC 8621 SearchSnippet HTML-escaped string
// (with <mark>...</mark> highlight tags) into a clean plain-text excerpt.
func cleanSearchSnippet(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	stripped := reHTMLTag.ReplaceAllString(raw, "")
	unescaped := html.UnescapeString(stripped)
	return strings.Join(strings.Fields(unescaped), " ")
}

// SearchRemote implements provider.RemoteSearcher via JMAP Email/query chained
// with Email/get and SearchSnippet/get in a single round-trip. When the server
// returns highlighted search excerpts, they replace the generic thread/message
// preview; if the server lacks SearchSnippet/get, search falls back silently.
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
	acctID, err := p.client.AccountID(ctx)
	if err != nil {
		return provider.Changes{}, classify(err)
	}

	filter := &email.FilterCondition{Text: query}
	req := &gojmap.Request{}
	qCall := req.Invoke(&email.Query{
		Account: acctID,
		Filter:  filter,
		Sort: []*email.SortComparator{
			{Property: "receivedAt", IsAscending: false},
		},
		Limit:           uint64(limit),
		CollapseThreads: true,
	})
	gCall := req.Invoke(&email.Get{
		Account:    acctID,
		Properties: []string{"id", "threadId"},
		ReferenceIDs: &gojmap.ResultReference{
			ResultOf: qCall,
			Name:     "Email/query",
			Path:     "/ids",
		},
	})
	sCall := req.Invoke(&searchSnippetGet{
		Account: acctID,
		Filter:  filter,
		ReferenceIDs: &gojmap.ResultReference{
			ResultOf: qCall,
			Name:     "Email/query",
			Path:     "/ids",
		},
	})

	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return provider.Changes{}, classify(err)
	}
	qInv, err := findInvocation(resp, qCall, "Email/query")
	if err != nil {
		return provider.Changes{}, classify(err)
	}
	qResp, ok := qInv.Args.(*email.QueryResponse)
	if !ok {
		return provider.Changes{}, classify(fmt.Errorf("jmap: unexpected Email/query response type %T", qInv.Args))
	}
	if len(qResp.IDs) == 0 {
		return provider.Changes{Backfill: true}, nil
	}

	gInv, err := findInvocation(resp, gCall, "Email/get")
	if err != nil {
		return provider.Changes{}, classify(err)
	}
	gResp, ok := gInv.Args.(*email.GetResponse)
	if !ok {
		return provider.Changes{}, classify(fmt.Errorf("jmap: unexpected Email/get response type %T", gInv.Args))
	}

	byEmailThread := make(map[gojmap.ID]string, len(gResp.List))
	for _, m := range gResp.List {
		byEmailThread[m.ID] = string(m.ThreadID)
	}
	seen := map[string]bool{}
	threadIDs := make([]string, 0, len(qResp.IDs))
	for _, eid := range qResp.IDs {
		tid := byEmailThread[eid]
		if tid != "" && !seen[tid] {
			seen[tid] = true
			threadIDs = append(threadIDs, tid)
		}
	}

	// Best-effort SearchSnippet/get extraction (optional per server).
	emailSnippets := map[string]string{}
	threadSnippets := map[string]string{}
	if sInv, serr := findInvocation(resp, sCall, "SearchSnippet/get"); serr == nil {
		if sResp, ok := sInv.Args.(*searchsnippet.GetResponse); ok {
			for _, sn := range sResp.List {
				if sn == nil {
					continue
				}
				excerpt := cleanSearchSnippet(sn.Preview)
				if excerpt == "" {
					excerpt = cleanSearchSnippet(sn.Subject)
				}
				if excerpt == "" {
					continue
				}
				emailSnippets[string(sn.Email)] = excerpt
				if tid := byEmailThread[sn.Email]; tid != "" && threadSnippets[tid] == "" {
					threadSnippets[tid] = excerpt
				}
			}
		}
	}

	unknown := provider.FilterUnknownThreads(ctx, threadIDs)
	deltas, _, _, err := p.fetchThreads(ctx, unknown, roles)
	if err != nil {
		return provider.Changes{}, classify(err)
	}
	for i := range deltas {
		if ex := threadSnippets[deltas[i].ThreadID]; ex != "" {
			deltas[i].Snippet = ex
		}
		for j := range deltas[i].Messages {
			if ex := emailSnippets[deltas[i].Messages[j].MessageID]; ex != "" {
				deltas[i].Messages[j].Snippet = ex
			}
		}
	}
	return provider.Changes{Backfill: true, Upserted: deltas}, nil
}
