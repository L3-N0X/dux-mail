package jmap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/arqueon/dux-mail/core/internal/accounts"
	"github.com/arqueon/dux-mail/core/internal/provider"
)

func TestJMAPDynamicCapabilities(t *testing.T) {
	tests := []struct {
		name           string
		readOnly       bool
		serverSub      bool
		accountSub     bool
		eventSourceURL string
		wantCompose    bool
		wantModify     bool
		wantLabels     bool
		wantPush       bool
	}{
		{
			name:           "full-featured server with eventSource and submission",
			readOnly:       false,
			serverSub:      true,
			accountSub:     true,
			eventSourceURL: "http://example/events",
			wantCompose:    true,
			wantModify:     true,
			wantLabels:     true,
			wantPush:       true,
		},
		{
			name:           "no submission capability hides compose and reply",
			readOnly:       false,
			serverSub:      false,
			accountSub:     false,
			eventSourceURL: "http://example/events",
			wantCompose:    false,
			wantModify:     true,
			wantLabels:     true,
			wantPush:       true,
		},
		{
			name:           "server has submission but account lacks it",
			readOnly:       false,
			serverSub:      true,
			accountSub:     false,
			eventSourceURL: "",
			wantCompose:    false,
			wantModify:     true,
			wantLabels:     true,
			wantPush:       false,
		},
		{
			name:           "read-only account strips all write and compose capabilities",
			readOnly:       true,
			serverSub:      true,
			accountSub:     true,
			eventSourceURL: "http://example/events",
			wantCompose:    false,
			wantModify:     false,
			wantLabels:     false,
			wantPush:       true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/.well-known/jmap" {
					http.Redirect(w, r, "/jmap/session", http.StatusTemporaryRedirect)
					return
				}
				caps := map[string]any{
					"urn:ietf:params:jmap:core": map[string]any{},
					"urn:ietf:params:jmap:mail": map[string]any{},
				}
				acctCaps := map[string]any{
					"urn:ietf:params:jmap:mail": map[string]any{},
				}
				if tc.serverSub {
					caps["urn:ietf:params:jmap:submission"] = map[string]any{}
				}
				if tc.accountSub {
					acctCaps["urn:ietf:params:jmap:submission"] = map[string]any{}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"capabilities": caps,
					"accounts": map[string]any{
						"acct1": map[string]any{
							"name":                "alice@example.com",
							"isPersonal":          true,
							"isReadOnly":          tc.readOnly,
							"accountCapabilities": acctCaps,
						},
					},
					"primaryAccounts": map[string]string{
						"urn:ietf:params:jmap:mail": "acct1",
					},
					"username":       "alice@example.com",
					"apiUrl":         "http://" + r.Host + "/jmap/",
					"eventSourceUrl": tc.eventSourceURL,
					"state":          "s1",
				})
			}))
			defer srv.Close()

			cfg, err := accounts.JMAPConfigFromMap(map[string]any{
				"sessionUrl": srv.URL,
				"authMethod": accounts.JMAPAuthBasic,
			}, "alice@example.com")
			if err != nil {
				t.Fatal(err)
			}

			// Verify TestJMAP also reports IsReadOnly and HasSubmission accurately.
			info, err := accounts.TestJMAP(context.Background(), cfg, "alice@example.com", "pw")
			if err != nil {
				t.Fatalf("TestJMAP: %v", err)
			}
			if info.IsReadOnly != tc.readOnly {
				t.Errorf("TestJMAP IsReadOnly = %v, want %v", info.IsReadOnly, tc.readOnly)
			}
			wantSub := tc.serverSub && tc.accountSub
			if info.HasSubmission != wantSub {
				t.Errorf("TestJMAP HasSubmission = %v, want %v", info.HasSubmission, wantSub)
			}

			p, err := New("acct-1", "alice@example.com", Options{
				Config: cfg,
				Secret: "pw",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := p.ProbeCapabilities(context.Background()); err != nil {
				t.Fatalf("ProbeCapabilities: %v", err)
			}
			got := p.Capabilities()
			if got.Has(provider.CapCompose) != tc.wantCompose || got.Has(provider.CapSendReply) != tc.wantCompose {
				t.Errorf("compose/reply = %v/%v, want %v", got.Has(provider.CapCompose), got.Has(provider.CapSendReply), tc.wantCompose)
			}
			if got.Has(provider.CapModifyFlags) != tc.wantModify || got.Has(provider.CapArchive) != tc.wantModify || got.Has(provider.CapTrash) != tc.wantModify {
				t.Errorf("write caps = %v, want %v", got.Has(provider.CapModifyFlags), tc.wantModify)
			}
			if got.Has(provider.CapLabels) != tc.wantLabels {
				t.Errorf("CapLabels = %v, want %v", got.Has(provider.CapLabels), tc.wantLabels)
			}
			if got.Has(provider.CapPush) != tc.wantPush {
				t.Errorf("CapPush = %v, want %v", got.Has(provider.CapPush), tc.wantPush)
			}
		})
	}
}
