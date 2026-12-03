package jmap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/arqueon/dux-mail/core/internal/accounts"
)

func TestJMAPFetchContactsRFC9610(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/jmap":
			http.Redirect(w, r, "/jmap/session", http.StatusTemporaryRedirect)
		case "/jmap/session":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"capabilities": map[string]any{
					"urn:ietf:params:jmap:core":     map[string]any{},
					"urn:ietf:params:jmap:mail":     map[string]any{},
					"urn:ietf:params:jmap:contacts": map[string]any{},
				},
				"accounts": map[string]any{
					"acct1": map[string]any{
						"name": "alice@example.com",
						"accountCapabilities": map[string]any{
							"urn:ietf:params:jmap:mail":     map[string]any{},
							"urn:ietf:params:jmap:contacts": map[string]any{},
						},
					},
				},
				"primaryAccounts": map[string]string{
					"urn:ietf:params:jmap:mail":     "acct1",
					"urn:ietf:params:jmap:contacts": "acct1",
				},
				"username": "alice@example.com",
				"apiUrl":   "http://" + r.Host + "/jmap/",
				"state":    "s1",
			})
		case "/jmap/":
			var req struct {
				MethodCalls [][]json.RawMessage `json:"methodCalls"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			var callID string
			_ = json.Unmarshal(req.MethodCalls[0][2], &callID)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"methodResponses": [][]any{
					{
						"ContactCard/get",
						map[string]any{
							"accountId": "acct1",
							"state":     "c1",
							"list": []map[string]any{
								{
									"id":       "cc1",
									"fullName": map[string]any{"value": "Ada Lovelace"},
									"emails": map[string]any{
										"work": map[string]any{"address": "Ada@Analytical.Example"},
										"home": map[string]any{"address": "ada.home@example.org"},
									},
								},
								{
									"id": "cc2",
									"name": map[string]any{
										"components": []map[string]any{
											{"kind": "given", "value": "Grace"},
											{"kind": "surname", "value": "Hopper"},
										},
									},
									"emails": map[string]any{
										"e1": map[string]any{"address": "grace@navy.example"},
									},
								},
								{
									"id": "cc3",
									"nickNames": map[string]any{
										"n1": map[string]any{"name": "Alan"},
									},
									"emails": map[string]any{
										"e1": map[string]any{"address": "alan@bletchley.example"},
									},
								},
							},
						},
						callID,
					},
				},
				"sessionState": "s1",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg, err := accounts.JMAPConfigFromMap(map[string]any{
		"sessionUrl": srv.URL,
		"authMethod": accounts.JMAPAuthBasic,
	}, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New("acct-c1", "alice@example.com", Options{
		Config: cfg,
		Secret: "pw",
	})
	if err != nil {
		t.Fatal(err)
	}

	entries, err := p.FetchContacts(context.Background())
	if err != nil {
		t.Fatalf("FetchContacts: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 contact entries, got %d (%+v)", len(entries), entries)
	}
	byEmail := map[string]string{}
	for _, e := range entries {
		byEmail[e.Email] = e.Name
	}
	if byEmail["ada@analytical.example"] != "Ada Lovelace" || byEmail["ada.home@example.org"] != "Ada Lovelace" {
		t.Errorf("unexpected Ada entries: %+v", byEmail)
	}
	if byEmail["grace@navy.example"] != "Grace Hopper" {
		t.Errorf("unexpected Grace entry: %+v", byEmail)
	}
	if byEmail["alan@bletchley.example"] != "Alan" {
		t.Errorf("unexpected Alan entry: %+v", byEmail)
	}
}

func TestJMAPFetchContactsNoOpWhenUnsupported(t *testing.T) {
	f := newFakeJMAPServer(t)
	p := newTestProvider(t, f)
	entries, err := p.FetchContacts(context.Background())
	if err != nil {
		t.Fatalf("FetchContacts when unsupported: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty contacts when server lacks urn:ietf:params:jmap:contacts, got %+v", entries)
	}
}
