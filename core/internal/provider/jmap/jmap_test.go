package jmap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"github.com/arqueon/dux-mail/core/errdefs"
	"github.com/arqueon/dux-mail/core/internal/accounts"
	"github.com/arqueon/dux-mail/core/internal/provider"
)

// fakeJMAPServer is an in-memory RFC 8620/8621 test server modeling Stalwart's
// session discovery (/.well-known/jmap -> 307 /jmap/session), mailboxes,
// threads, emails, changes, mutations, blob upload/download, and submissions.
type fakeJMAPServer struct {
	mu                   gosync.Mutex
	srv                  *httptest.Server
	wantAuth             string
	emailState           string
	threadState          string
	expiredStates        map[string]bool
	mailboxes            []map[string]any
	threads              map[string][]string
	emails               map[string]map[string]any
	blobs                map[string][]byte
	createdEmails        []string
	updatedEmails        []string
	destroyedEmails      []string
	createdThreads       []string
	updatedThreads       []string
	destroyedThrds       []string
	lastPatches          map[string]map[string]any
	submittedMIME        [][]byte
	failNextStatus       int
	maxMailboxesPerEmail int
	searchSnippets       map[string]map[string]string // emailID -> {subject, preview}
	disableSearchSnippet bool
	identities           []map[string]any
	lastSubmittedIdentID string
	failImport           bool
	strictMailboxFilter  bool // reject Email/query on unknown inMailbox like strict servers
}

func newFakeJMAPServer(t *testing.T) *fakeJMAPServer {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f := &fakeJMAPServer{
		wantAuth:      "Basic " + base64.StdEncoding.EncodeToString([]byte("alice@example.com:pw123")),
		emailState:    "e1",
		threadState:   "t1",
		expiredStates: map[string]bool{},
		mailboxes: []map[string]any{
			{"id": "mb-inbox", "name": "Inbox", "role": "inbox"},
			{"id": "mb-archive", "name": "Archive", "role": "archive"},
			{"id": "mb-trash", "name": "Trash", "role": "trash"},
			{"id": "mb-junk", "name": "Junk", "role": "junk"},
			{"id": "mb-sent", "name": "Sent", "role": "sent"},
			{"id": "mb-drafts", "name": "Drafts", "role": "drafts"},
		},
		threads: map[string][]string{
			"T1": {"E1", "E2", "E-draft"},
			"T2": {"E3"},
			"T3": {"E4"},
			"T4": {"E5"},
		},
		emails: map[string]map[string]any{
			"E1": {
				"id":         "E1",
				"blobId":     "B1",
				"threadId":   "T1",
				"mailboxIds": map[string]bool{"mb-inbox": true},
				"keywords":   map[string]bool{"$flagged": true},
				"receivedAt": now.Add(-10 * time.Minute).Format(time.RFC3339),
				"messageId":  []string{"msg-1@example.com"},
				"from":       []map[string]string{{"name": "Bob", "email": "bob@example.org"}},
				"to":         []map[string]string{{"name": "Alice", "email": "alice@example.com"}},
				"subject":    "Welcome to Stalwart",
				"preview":    "Hello from JMAP!",
				"htmlBody":   []map[string]any{{"partId": "p1", "type": "text/html"}},
				"textBody":   []map[string]any{{"partId": "p2", "type": "text/plain"}},
				"bodyValues": map[string]any{
					"p1": map[string]any{"value": "<p>Hello <b>Stalwart</b>!</p>"},
					"p2": map[string]any{"value": "Hello Stalwart plain"},
				},
				"attachments": []map[string]any{
					{"blobId": "att-blob-1", "name": "invoice.pdf", "type": "application/pdf", "size": 12, "disposition": "attachment"},
				},
				"hasAttachment": true,
			},
			"E2": {
				"id":         "E2",
				"blobId":     "B2",
				"threadId":   "T1",
				"mailboxIds": map[string]bool{"mb-sent": true},
				"keywords":   map[string]bool{"$seen": true},
				"receivedAt": now.Add(-5 * time.Minute).Format(time.RFC3339),
				"messageId":  []string{"msg-2@example.com"},
				"references": []string{"msg-1@example.com"},
				"from":       []map[string]string{{"name": "Alice", "email": "alice@example.com"}},
				"to":         []map[string]string{{"name": "Bob", "email": "bob@example.org"}},
				"subject":    "Re: Welcome to Stalwart",
				"preview":    "Thanks Bob!",
				"textBody":   []map[string]any{{"partId": "p1", "type": "text/plain"}},
				"bodyValues": map[string]any{
					"p1": map[string]any{"value": "Thanks Bob!"},
				},
			},
			"E-draft": {
				"id":         "E-draft",
				"blobId":     "B-draft",
				"threadId":   "T1",
				"mailboxIds": map[string]bool{"mb-drafts": true},
				"keywords":   map[string]bool{"$seen": true, "$draft": true},
				"receivedAt": now.Add(-1 * time.Minute).Format(time.RFC3339),
				"from":       []map[string]string{{"email": "alice@example.com"}},
				"subject":    "Unsent draft",
				"preview":    "should be ignored",
			},
			"E3": {
				"id":         "E3",
				"blobId":     "B3",
				"threadId":   "T2",
				"mailboxIds": map[string]bool{"mb-junk": true},
				"keywords":   map[string]bool{"$seen": true},
				"receivedAt": now.Add(-20 * time.Minute).Format(time.RFC3339),
				"from":       []map[string]string{{"email": "spammer@bad.example"}},
				"subject":    "Cheap watches",
				"preview":    "Buy now",
				"textBody":   []map[string]any{{"partId": "p1", "type": "text/plain"}},
				"bodyValues": map[string]any{"p1": map[string]any{"value": "Buy now"}},
			},
			"E4": {
				"id":         "E4",
				"blobId":     "B4",
				"threadId":   "T3",
				"mailboxIds": map[string]bool{"mb-archive": true},
				"keywords":   map[string]bool{"$seen": true},
				"receivedAt": now.Add(-30 * time.Minute).Format(time.RFC3339),
				"from":       []map[string]string{{"email": "old@example.org"}},
				"subject":    "Archived note",
				"preview":    "Old message",
				"textBody":   []map[string]any{{"partId": "p1", "type": "text/plain"}},
				"bodyValues": map[string]any{"p1": map[string]any{"value": "Old message"}},
			},
			"E5": {
				"id":         "E5",
				"blobId":     "B5",
				"threadId":   "T4",
				"mailboxIds": map[string]bool{"mb-sent": true},
				"keywords":   map[string]bool{"$seen": true},
				"receivedAt": now.Add(-15 * time.Minute).Format(time.RFC3339),
				"from":       []map[string]string{{"email": "alice@example.com"}},
				"to":         []map[string]string{{"email": "carol@example.org"}},
				"subject":    "Sent update",
				"preview":    "FYI",
				"textBody":   []map[string]any{{"partId": "p1", "type": "text/plain"}},
				"bodyValues": map[string]any{"p1": map[string]any{"value": "FYI"}},
			},
		},
		blobs: map[string][]byte{
			"att-blob-1": []byte("%PDF-1.7-ok!"),
		},
		lastPatches: map[string]map[string]any{},
	}

	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeJMAPServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/.well-known/jmap" {
		http.Redirect(w, r, "/jmap/session", http.StatusTemporaryRedirect)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failNextStatus != 0 {
		code := f.failNextStatus
		f.failNextStatus = 0
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type":   "urn:ietf:params:jmap:error:limit",
			"detail": "injected error",
		})
		return
	}

	if r.Header.Get("Authorization") != f.wantAuth {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	switch {
	case r.URL.Path == "/jmap/session":
		mailCap := map[string]any{}
		if f.maxMailboxesPerEmail > 0 {
			mailCap["maxMailboxesPerEmail"] = f.maxMailboxesPerEmail
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"capabilities": map[string]any{
				"urn:ietf:params:jmap:core":       map[string]any{},
				"urn:ietf:params:jmap:mail":       map[string]any{},
				"urn:ietf:params:jmap:submission": map[string]any{},
			},
			"accounts": map[string]any{
				"acct1": map[string]any{
					"name":       "alice@example.com",
					"isPersonal": true,
					"accountCapabilities": map[string]any{
						"urn:ietf:params:jmap:mail":       mailCap,
						"urn:ietf:params:jmap:submission": map[string]any{},
					},
				},
			},
			"primaryAccounts": map[string]string{
				"urn:ietf:params:jmap:mail": "acct1",
			},
			"username":    "alice@example.com",
			"apiUrl":      "http://" + r.Host + "/jmap/",
			"downloadUrl": "http://" + r.Host + "/jmap/download/{accountId}/{blobId}/{name}?type={type}",
			"uploadUrl":   "http://" + r.Host + "/jmap/upload/{accountId}/",
			"state":       "sess-1",
		})
	case strings.HasPrefix(r.URL.Path, "/jmap/upload/"):
		raw, _ := io.ReadAll(r.Body)
		f.blobs["uploaded-1"] = raw
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accountId": "acct1",
			"blobId":    "uploaded-1",
			"type":      r.Header.Get("Content-Type"),
			"size":      len(raw),
		})
	case strings.HasPrefix(r.URL.Path, "/jmap/download/"):
		// /jmap/download/{accountId}/{blobId}/{name}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/jmap/download/"), "/")
		if len(parts) < 2 {
			http.NotFound(w, r)
			return
		}
		data, ok := f.blobs[parts[1]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	case r.URL.Path == "/jmap/":
		f.handleAPI(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeJMAPServer) handleAPI(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Using       []string            `json:"using"`
		MethodCalls [][]json.RawMessage `json:"methodCalls"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	responses := make([][]any, 0, len(req.MethodCalls))
	resultsByCall := map[string]map[string]any{}

	resolveIDs := func(args map[string]any) []string {
		if rawIDs, ok := args["ids"].([]any); ok {
			out := make([]string, 0, len(rawIDs))
			for _, v := range rawIDs {
				if s, ok := v.(string); ok {
					out = append(out, s)
				}
			}
			return out
		}
		if ref, ok := args["#ids"].(map[string]any); ok {
			resOf, _ := ref["resultOf"].(string)
			path, _ := ref["path"].(string)
			prev := resultsByCall[resOf]
			if path == "/ids" {
				if ids, ok := prev["ids"].([]string); ok {
					return ids
				}
			}
			if path == "/list/*/emailIds" {
				var out []string
				if list, ok := prev["list"].([]map[string]any); ok {
					for _, th := range list {
						if eids, ok := th["emailIds"].([]string); ok {
							out = append(out, eids...)
						}
					}
				}
				return out
			}
		}
		if ref, ok := args["#emailIds"].(map[string]any); ok {
			resOf, _ := ref["resultOf"].(string)
			path, _ := ref["path"].(string)
			prev := resultsByCall[resOf]
			if path == "/ids" {
				if ids, ok := prev["ids"].([]string); ok {
					return ids
				}
			}
		}
		return nil
	}

	for _, call := range req.MethodCalls {
		var method, callID string
		var args map[string]any
		_ = json.Unmarshal(call[0], &method)
		_ = json.Unmarshal(call[1], &args)
		_ = json.Unmarshal(call[2], &callID)

		var respName string
		var respArgs map[string]any

		switch method {
		case "Mailbox/get":
			respName = "Mailbox/get"
			respArgs = map[string]any{
				"accountId": "acct1",
				"state":     "mb1",
				"list":      f.mailboxes,
			}
		case "Email/query":
			filter, _ := args["filter"].(map[string]any)
			collapse, _ := args["collapseThreads"].(bool)
			if mb, _ := filter["inMailbox"].(string); f.strictMailboxFilter && mb != "" {
				known := false
				for _, m := range f.mailboxes {
					if m["id"] == mb {
						known = true
						break
					}
				}
				if !known {
					respName = "error"
					respArgs = map[string]any{"type": "invalidArguments", "description": "unknown mailbox " + mb}
					break
				}
			}
			seenThreads := map[string]bool{}
			var ids []string
			for id, em := range f.emails {
				if !matchFakeEmailFilter(em, filter) {
					continue
				}
				if collapse {
					tid, _ := em["threadId"].(string)
					if seenThreads[tid] {
						continue
					}
					seenThreads[tid] = true
				}
				ids = append(ids, id)
			}
			pos := 0
			if pVal, ok := args["position"].(float64); ok && int(pVal) > 0 {
				pos = int(pVal)
			}
			if pos > len(ids) {
				ids = nil
			} else {
				ids = ids[pos:]
			}
			if limVal, ok := args["limit"].(float64); ok && int(limVal) > 0 && len(ids) > int(limVal) {
				ids = ids[:int(limVal)]
			}
			respName = "Email/query"
			respArgs = map[string]any{
				"accountId":  "acct1",
				"queryState": "q1",
				"position":   pos,
				"ids":        ids,
			}
		case "Thread/get":
			ids := resolveIDs(args)
			list := make([]map[string]any, 0, len(ids))
			var notFound []string
			for _, id := range ids {
				if eids, ok := f.threads[id]; ok {
					list = append(list, map[string]any{"id": id, "emailIds": eids})
				} else {
					notFound = append(notFound, id)
				}
			}
			respName = "Thread/get"
			respArgs = map[string]any{
				"accountId": "acct1",
				"state":     f.threadState,
				"list":      list,
				"notFound":  notFound,
			}
		case "Email/get":
			ids := resolveIDs(args)
			list := make([]map[string]any, 0, len(ids))
			for _, id := range ids {
				if em, ok := f.emails[id]; ok {
					list = append(list, em)
				}
			}
			respName = "Email/get"
			respArgs = map[string]any{
				"accountId": "acct1",
				"state":     f.emailState,
				"list":      list,
			}
		case "Email/changes":
			since, _ := args["sinceState"].(string)
			if f.expiredStates[since] {
				respName = "error"
				respArgs = map[string]any{"type": "cannotCalculateChanges"}
			} else {
				respName = "Email/changes"
				respArgs = map[string]any{
					"accountId":      "acct1",
					"oldState":       since,
					"newState":       f.emailState,
					"hasMoreChanges": false,
					"created":        f.createdEmails,
					"updated":        f.updatedEmails,
					"destroyed":      f.destroyedEmails,
				}
			}
		case "Thread/changes":
			since, _ := args["sinceState"].(string)
			if f.expiredStates[since] {
				respName = "error"
				respArgs = map[string]any{"type": "cannotCalculateChanges"}
			} else {
				respName = "Thread/changes"
				respArgs = map[string]any{
					"accountId":      "acct1",
					"oldState":       since,
					"newState":       f.threadState,
					"hasMoreChanges": false,
					"created":        f.createdThreads,
					"updated":        f.updatedThreads,
					"destroyed":      f.destroyedThrds,
				}
			}
		case "Email/set":
			upd, _ := args["update"].(map[string]any)
			updated := map[string]any{}
			for id, rawPatch := range upd {
				patch, _ := rawPatch.(map[string]any)
				f.lastPatches[id] = patch
				updated[id] = nil
				// Apply keyword & mailbox patches to in-memory email state.
				if em, ok := f.emails[id]; ok {
					kw, _ := em["keywords"].(map[string]bool)
					mbs, _ := em["mailboxIds"].(map[string]bool)
					for k, v := range patch {
						if strings.HasPrefix(k, "keywords/") {
							name := strings.TrimPrefix(k, "keywords/")
							if v == nil {
								delete(kw, name)
							} else {
								kw[name] = true
							}
						} else if strings.HasPrefix(k, "mailboxIds/") {
							mb := strings.TrimPrefix(k, "mailboxIds/")
							if v == nil {
								delete(mbs, mb)
							} else {
								mbs[mb] = true
							}
						} else if k == "mailboxIds" {
							if nm, ok := v.(map[string]any); ok {
								next := map[string]bool{}
								for mb := range nm {
									next[mb] = true
								}
								em["mailboxIds"] = next
							}
						}
					}
				}
			}
			var destroyed []string
			notDestroyed := map[string]any{}
			if destRaw, ok := args["destroy"].([]any); ok {
				for _, v := range destRaw {
					id, _ := v.(string)
					if _, exists := f.emails[id]; exists {
						delete(f.emails, id)
						destroyed = append(destroyed, id)
						f.destroyedEmails = append(f.destroyedEmails, id)
					} else {
						notDestroyed[id] = map[string]any{"type": "notFound"}
					}
				}
			}
			respName = "Email/set"
			respArgs = map[string]any{
				"accountId":    "acct1",
				"oldState":     f.emailState,
				"newState":     f.emailState,
				"updated":      updated,
				"destroyed":    destroyed,
				"notDestroyed": notDestroyed,
			}
		case "Mailbox/set":
			created := map[string]any{}
			updated := map[string]any{}
			var destroyed []string
			notDestroyed := map[string]any{}
			if createArg, ok := args["create"].(map[string]any); ok {
				for k, v := range createArg {
					mb, _ := v.(map[string]any)
					newID := "mb-created-" + k
					entry := map[string]any{
						"id":   newID,
						"name": mb["name"],
					}
					if role, ok := mb["role"]; ok {
						entry["role"] = role
					}
					if pid, ok := mb["parentId"]; ok {
						entry["parentId"] = pid
					}
					f.mailboxes = append(f.mailboxes, entry)
					created[k] = map[string]any{"id": newID}
				}
			}
			if updArg, ok := args["update"].(map[string]any); ok {
				for id, rawPatch := range updArg {
					patch, _ := rawPatch.(map[string]any)
					for _, mb := range f.mailboxes {
						if mb["id"] == id {
							for pk, pv := range patch {
								mb[pk] = pv
							}
							updated[id] = nil
						}
					}
				}
			}
			if destArg, ok := args["destroy"].([]any); ok {
				for _, v := range destArg {
					id, _ := v.(string)
					found := false
					next := f.mailboxes[:0]
					for _, mb := range f.mailboxes {
						if mb["id"] == id {
							found = true
							continue
						}
						next = append(next, mb)
					}
					f.mailboxes = next
					if found {
						destroyed = append(destroyed, id)
					} else {
						notDestroyed[id] = map[string]any{"type": "notFound"}
					}
				}
			}
			respName = "Mailbox/set"
			respArgs = map[string]any{
				"accountId":    "acct1",
				"oldState":     "mb1",
				"newState":     "mb2",
				"created":      created,
				"updated":      updated,
				"destroyed":    destroyed,
				"notDestroyed": notDestroyed,
			}
		case "Identity/get":
			idList := f.identities
			if len(idList) == 0 {
				idList = []map[string]any{
					{"id": "ident-1", "name": "Alice", "email": "alice@example.com"},
				}
			}
			respName = "Identity/get"
			respArgs = map[string]any{
				"accountId": "acct1",
				"state":     "id1",
				"list":      idList,
			}
		case "Email/import":
			emailsArg, _ := args["emails"].(map[string]any)
			created := map[string]any{}
			if f.failImport {
				notCreated := map[string]any{}
				for k := range emailsArg {
					notCreated[k] = map[string]any{"type": "overQuota", "description": "quota exceeded"}
				}
				respName = "Email/import"
				respArgs = map[string]any{"accountId": "acct1", "notCreated": notCreated}
				break
			}
			for k, v := range emailsArg {
				item, _ := v.(map[string]any)
				blobID, _ := item["blobId"].(string)
				if raw, ok := f.blobs[blobID]; ok {
					f.submittedMIME = append(f.submittedMIME, raw)
				}
				created[k] = map[string]any{"id": "E-imported", "threadId": "T-imported"}
			}
			respName = "Email/import"
			respArgs = map[string]any{
				"accountId": "acct1",
				"created":   created,
			}
		case "SearchSnippet/get":
			if f.disableSearchSnippet {
				respName = "error"
				respArgs = map[string]any{"type": "unknownMethod"}
			} else {
				ids := resolveIDs(args)
				list := make([]map[string]any, 0, len(ids))
				for _, id := range ids {
					if sn, ok := f.searchSnippets[id]; ok {
						list = append(list, map[string]any{
							"emailId": id,
							"subject": sn["subject"],
							"preview": sn["preview"],
						})
					}
				}
				respName = "SearchSnippet/get"
				respArgs = map[string]any{
					"accountId": "acct1",
					"list":      list,
				}
			}
		case "EmailSubmission/set":
			if createArg, ok := args["create"].(map[string]any); ok {
				if sub, ok := createArg["sub"].(map[string]any); ok {
					f.lastSubmittedIdentID, _ = sub["identityId"].(string)
				}
			}
			respName = "EmailSubmission/set"
			respArgs = map[string]any{
				"accountId": "acct1",
				"created": map[string]any{
					"sub": map[string]any{"id": "sub-1"},
				},
			}
		default:
			respName = "error"
			respArgs = map[string]any{"type": "unknownMethod"}
		}

		resultsByCall[callID] = respArgs
		responses = append(responses, []any{respName, respArgs, callID})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"methodResponses": responses,
		"sessionState":    "sess-1",
	})
}

func matchFakeEmailFilter(em map[string]any, filter map[string]any) bool {
	if len(filter) == 0 {
		return true
	}
	if op, ok := filter["operator"].(string); ok {
		conds, _ := filter["conditions"].([]any)
		switch op {
		case "AND":
			for _, c := range conds {
				cm, _ := c.(map[string]any)
				if !matchFakeEmailFilter(em, cm) {
					return false
				}
			}
			return true
		case "OR":
			for _, c := range conds {
				cm, _ := c.(map[string]any)
				if matchFakeEmailFilter(em, cm) {
					return true
				}
			}
			return false
		case "NOT":
			for _, c := range conds {
				cm, _ := c.(map[string]any)
				if matchFakeEmailFilter(em, cm) {
					return false
				}
			}
			return true
		}
	}
	mbs, _ := em["mailboxIds"].(map[string]bool)
	kw, _ := em["keywords"].(map[string]bool)
	if inMB, ok := filter["inMailbox"].(string); ok && inMB != "" && !mbs[inMB] {
		return false
	}
	if otherRaw, ok := filter["inMailboxOtherThan"].([]any); ok {
		for _, v := range otherRaw {
			if s, ok := v.(string); ok && mbs[s] {
				return false
			}
		}
	}
	if hk, ok := filter["hasKeyword"].(string); ok && hk != "" && !kw[hk] {
		return false
	}
	if textQ, ok := filter["text"].(string); ok && textQ != "" {
		subj, _ := em["subject"].(string)
		prev, _ := em["preview"].(string)
		if !strings.Contains(strings.ToLower(subj+" "+prev), strings.ToLower(textQ)) {
			return false
		}
	}
	return true
}

func newTestProvider(t *testing.T, f *fakeJMAPServer) *Provider {
	t.Helper()
	cfg, err := accounts.JMAPConfigFromMap(map[string]any{
		"sessionUrl": f.srv.URL,
		"authMethod": accounts.JMAPAuthBasic,
		"webmailUrl": "https://webmail.example.com",
	}, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New("acct-uuid-1", "alice@example.com", Options{
		Config: cfg,
		Secret: "pw123",
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestJMAPFullAndIncrementalSync(t *testing.T) {
	f := newFakeJMAPServer(t)
	p := newTestProvider(t, f)
	ctx := context.Background()

	// 1. Initial full sync discovers /.well-known/jmap, resolves mailboxes,
	//    fetches Inbox + Junk threads, distills HTML bodies, and drops drafts.
	ch, cursor, err := p.Sync(ctx, "")
	if err != nil {
		t.Fatalf("initial Sync failed: %v", err)
	}
	if !ch.FullResync || cursor == "" {
		t.Fatalf("expected FullResync=true and non-empty cursor, got FullResync=%v cursor=%q", ch.FullResync, cursor)
	}
	if len(ch.Upserted) != 2 {
		t.Fatalf("expected 2 threads (T1 inbox + T2 junk), got %d", len(ch.Upserted))
	}

	byID := map[string]provider.ThreadDelta{}
	for _, d := range ch.Upserted {
		byID[d.ThreadID] = d
	}
	t1 := byID["T1"]
	if !t1.InInbox || !t1.Unread || !t1.Starred {
		t.Fatalf("unexpected T1 state: %+v", t1)
	}
	if t1.MessageCount != 2 {
		t.Fatalf("expected 2 non-draft messages in T1 (draft dropped), got %d", t1.MessageCount)
	}
	if !strings.Contains(t1.Messages[0].BodyText, "Stalwart") {
		t.Fatalf("expected distilled HTML body in E1, got %q", t1.Messages[0].BodyText)
	}
	if len(t1.Messages[0].Attachments) != 1 || t1.Messages[0].Attachments[0].AttachmentID != "att-blob-1" {
		t.Fatalf("unexpected E1 attachments: %+v", t1.Messages[0].Attachments)
	}
	if !t1.Messages[1].IsSent {
		t.Fatalf("expected E2 IsSent=true")
	}

	t2 := byID["T2"]
	if t2.InInbox || len(t2.Labels) != 1 || t2.Labels[0] != "SPAM" {
		t.Fatalf("unexpected T2 junk state: %+v", t2)
	}

	// 2. Incremental sync: mark E1 seen and destroy T2.
	f.mu.Lock()
	f.emails["E1"]["keywords"].(map[string]bool)["$seen"] = true
	delete(f.threads, "T2")
	f.emailState = "e2"
	f.threadState = "t2"
	f.updatedEmails = []string{"E1"}
	f.destroyedThrds = []string{"T2"}
	f.mu.Unlock()

	ch2, cursor2, err := p.Sync(ctx, cursor)
	if err != nil {
		t.Fatalf("incremental Sync failed: %v", err)
	}
	if ch2.FullResync || cursor2 == cursor {
		t.Fatalf("expected incremental Sync with advanced cursor")
	}
	if len(ch2.Upserted) != 1 || ch2.Upserted[0].ThreadID != "T1" || ch2.Upserted[0].Unread {
		t.Fatalf("expected T1 updated to read, got %+v", ch2.Upserted)
	}
	if len(ch2.RemovedThreadIDs) != 1 || ch2.RemovedThreadIDs[0] != "T2" {
		t.Fatalf("expected T2 in RemovedThreadIDs, got %+v", ch2.RemovedThreadIDs)
	}

	// 3. Expired cursor (cannotCalculateChanges) falls back cleanly to full resync.
	f.mu.Lock()
	f.expiredStates["e2"] = true
	f.mu.Unlock()

	ch3, _, err := p.Sync(ctx, cursor2)
	if err != nil {
		t.Fatalf("cannotCalculateChanges fallback failed: %v", err)
	}
	if !ch3.FullResync {
		t.Fatalf("expected FullResync=true after cannotCalculateChanges")
	}
}

func TestJMAPMutationsAndAttachments(t *testing.T) {
	f := newFakeJMAPServer(t)
	p := newTestProvider(t, f)
	ctx := context.Background()

	// ModifyFlags: mark read + unstar T1.
	if err := p.ModifyFlags(ctx, []string{"T1"}, nil, []provider.Flag{provider.FlagUnread, provider.FlagStarred}); err != nil {
		t.Fatalf("ModifyFlags failed: %v", err)
	}
	if !f.emails["E1"]["keywords"].(map[string]bool)["$seen"] {
		t.Fatalf("expected E1 $seen=true")
	}
	if f.emails["E1"]["keywords"].(map[string]bool)["$flagged"] {
		t.Fatalf("expected E1 $flagged removed")
	}

	// Archive moves inbox email E1 to Archive and leaves sent copy E2 untouched.
	if err := p.Archive(ctx, []string{"T1"}); err != nil {
		t.Fatalf("Archive failed: %v", err)
	}
	e1Mbs := f.emails["E1"]["mailboxIds"].(map[string]bool)
	if e1Mbs["mb-inbox"] || !e1Mbs["mb-archive"] {
		t.Fatalf("expected E1 moved from inbox to archive, got %v", e1Mbs)
	}
	e2Mbs := f.emails["E2"]["mailboxIds"].(map[string]bool)
	if !e2Mbs["mb-sent"] || e2Mbs["mb-archive"] {
		t.Fatalf("expected sent message E2 untouched by Archive, got %v", e2Mbs)
	}

	// Unarchive moves E1 back to Inbox.
	if err := p.Unarchive(ctx, []string{"T1"}); err != nil {
		t.Fatalf("Unarchive failed: %v", err)
	}
	if !f.emails["E1"]["mailboxIds"].(map[string]bool)["mb-inbox"] {
		t.Fatalf("expected E1 back in inbox")
	}

	// Unspam rescues T2 from Junk to Inbox.
	if err := p.Unspam(ctx, []string{"T2"}); err != nil {
		t.Fatalf("Unspam failed: %v", err)
	}
	if !f.emails["E3"]["mailboxIds"].(map[string]bool)["mb-inbox"] || f.emails["E3"]["mailboxIds"].(map[string]bool)["mb-junk"] {
		t.Fatalf("expected E3 rescued to inbox, got %v", f.emails["E3"]["mailboxIds"])
	}

	// Spam moves T2 back to Junk.
	if err := p.Spam(ctx, []string{"T2"}); err != nil {
		t.Fatalf("Spam failed: %v", err)
	}
	if !f.emails["E3"]["mailboxIds"].(map[string]bool)["mb-junk"] {
		t.Fatalf("expected E3 in junk")
	}

	// Trash moves T2 to Trash.
	if err := p.Trash(ctx, []string{"T2"}); err != nil {
		t.Fatalf("Trash failed: %v", err)
	}
	if !f.emails["E3"]["mailboxIds"].(map[string]bool)["mb-trash"] {
		t.Fatalf("expected E3 in trash")
	}

	// FetchAttachment downloads blob by attachmentID.
	raw, err := p.FetchAttachment(ctx, "E1", "att-blob-1", "invoice.pdf")
	if err != nil {
		t.Fatalf("FetchAttachment failed: %v", err)
	}
	if string(raw) != "%PDF-1.7-ok!" {
		t.Fatalf("unexpected attachment bytes: %q", string(raw))
	}
}

func TestJMAPComposeReplySearchAndPagers(t *testing.T) {
	f := newFakeJMAPServer(t)
	p := newTestProvider(t, f)
	ctx := context.Background()

	// Compose.
	if err := p.Compose(ctx, provider.ComposeDraft{
		To:      []string{"bob@example.org"},
		Subject: "Hello via JMAP",
		Body:    "Sent from Dux Mail!",
	}); err != nil {
		t.Fatalf("Compose failed: %v", err)
	}
	if len(f.submittedMIME) != 1 || !strings.Contains(string(f.submittedMIME[0]), "Subject: Hello via JMAP") {
		t.Fatalf("unexpected submitted compose MIME: %q", f.submittedMIME)
	}

	// SendReply threads against E1.
	if err := p.SendReply(ctx, "T1", provider.ReplyDraft{
		InReplyToMessageID: "E1",
		Body:               "Got it, thanks!",
	}); err != nil {
		t.Fatalf("SendReply failed: %v", err)
	}
	if len(f.submittedMIME) != 2 || !strings.Contains(string(f.submittedMIME[1]), "In-Reply-To: <msg-1@example.com>") {
		t.Fatalf("expected threaded In-Reply-To header, got %q", string(f.submittedMIME[1]))
	}

	// SearchRemote.
	res, err := p.SearchRemote(ctx, "Stalwart", 10)
	if err != nil {
		t.Fatalf("SearchRemote failed: %v", err)
	}
	if !res.Backfill || len(res.Upserted) != 1 || res.Upserted[0].ThreadID != "T1" {
		t.Fatalf("unexpected SearchRemote result: %+v", res)
	}

	// ArchivedPage.
	arch, _, err := p.ArchivedPage(ctx, "")
	if err != nil {
		t.Fatalf("ArchivedPage failed: %v", err)
	}
	if !arch.Backfill || len(arch.Upserted) != 1 || arch.Upserted[0].ThreadID != "T3" {
		t.Fatalf("unexpected ArchivedPage result: %+v", arch)
	}

	// SentPage.
	sent, _, err := p.SentPage(ctx, "")
	if err != nil {
		t.Fatalf("SentPage failed: %v", err)
	}
	if !sent.Backfill || len(sent.Upserted) < 1 {
		t.Fatalf("unexpected SentPage result: %+v", sent)
	}

	// WebLink returns configured webmail URL.
	if u, ok := p.WebLink("T1", "E1"); !ok || u != "https://webmail.example.com" {
		t.Fatalf("WebLink = (%q, %v)", u, ok)
	}

	// Rate limit HTTP 429 maps to errdefs.KindRateLimit.
	f.mu.Lock()
	f.failNextStatus = http.StatusTooManyRequests
	f.mu.Unlock()
	if _, _, err := p.Sync(ctx, ""); errdefs.KindOf(err) != errdefs.KindRateLimit {
		t.Fatalf("expected KindRateLimit, got %v (%v)", errdefs.KindOf(err), err)
	}
}
