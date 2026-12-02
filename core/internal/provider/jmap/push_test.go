package jmap

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arqueon/dux-mail/core/internal/accounts"
)

func TestExpandEventSourceURL(t *testing.T) {
	cases := []struct {
		name string
		tmpl string
		want []string
	}{
		{
			name: "stalwart_and_fastmail_style",
			tmpl: "https://mail.example.com/jmap/eventsource?types={types}&closeafter={closeafter}&ping={ping}",
			want: []string{"/jmap/eventsource?", "types=Email%2CThread%2CMailbox", "closeafter=no", "ping=60"},
		},
		{
			name: "rfc6570_query_expansion",
			tmpl: "https://mail.example.com/jmap/eventsource{?types,closeafter,ping}",
			want: []string{"/jmap/eventsource?", "types=Email%2CThread%2CMailbox", "closeafter=no", "ping=60"},
		},
		{
			name: "plain_url_without_template",
			tmpl: "https://mail.example.com/jmap/eventsource",
			want: []string{"/jmap/eventsource?", "types=Email%2CThread%2CMailbox", "closeafter=no", "ping=60"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := expandEventSourceURL(tc.tmpl, pushEventTypes, "no", 60)
			if err != nil {
				t.Fatalf("expandEventSourceURL(%q) error: %v", tc.tmpl, err)
			}
			for _, sub := range tc.want {
				if !strings.Contains(got, sub) {
					t.Errorf("got %q, missing substring %q", got, sub)
				}
			}
		})
	}
}

func TestJMAPEventSourcePushDedupeAndReconnect(t *testing.T) {
	var connCount atomic.Int32
	var sseEvents chan string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/jmap":
			http.Redirect(w, r, "/jmap/session", http.StatusTemporaryRedirect)
		case "/jmap/session":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"capabilities": map[string]any{
					"urn:ietf:params:jmap:core": map[string]any{},
					"urn:ietf:params:jmap:mail": map[string]any{},
				},
				"accounts": map[string]any{
					"acct1": map[string]any{
						"name": "alice@example.com",
						"accountCapabilities": map[string]any{
							"urn:ietf:params:jmap:mail": map[string]any{},
						},
					},
				},
				"primaryAccounts": map[string]string{
					"urn:ietf:params:jmap:mail": "acct1",
				},
				"username":       "alice@example.com",
				"apiUrl":         "http://" + r.Host + "/jmap/",
				"eventSourceUrl": "http://" + r.Host + "/jmap/eventsource?types={types}&closeafter={closeafter}&ping={ping}",
				"state":          "s1",
			})
		case "/jmap/eventsource":
			if r.URL.Query().Get("types") != pushEventTypes || r.URL.Query().Get("closeafter") != "no" {
				http.Error(w, "bad query: "+r.URL.RawQuery, http.StatusBadRequest)
				return
			}
			n := connCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			flusher.Flush()

			if n == 1 {
				for {
					select {
					case <-r.Context().Done():
						return
					case msg, ok := <-sseEvents:
						if !ok {
							// Simulate server dropping connection to test reconnect.
							return
						}
						_, _ = fmt.Fprint(w, msg)
						flusher.Flush()
					}
				}
			}
			// Second connection stays open until test cancels ctx.
			<-r.Context().Done()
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
	p, err := New("acct-uuid-push", "alice@example.com", Options{Config: cfg, Secret: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	p.pushPingSeconds = 1
	p.pushIdleTimeout = int64(5 * time.Second)
	p.pushBackoffBase = int64(20 * time.Millisecond)
	p.recordSyncedState("e1", "t1")

	sseEvents = make(chan string, 10)
	liveCh := make(chan bool, 10)
	changeCh := make(chan struct{}, 10)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- p.Watch(ctx,
			func() { changeCh <- struct{}{} },
			func(live bool) { liveCh <- live },
		)
	}()

	// Wait for first live connection.
	select {
	case live := <-liveCh:
		if !live {
			t.Fatal("expected initial live=true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE connect")
	}

	// 1. Ping comment + unrelated account + already-synced state must NOT fire onChange.
	sseEvents <- ":ping\n\n"
	sseEvents <- "event: state\ndata: {\"@type\":\"StateChange\",\"changed\":{\"other-acct\":{\"Email\":\"e9\"}}}\n\n"
	sseEvents <- "event: state\ndata: {\"@type\":\"StateChange\",\"changed\":{\"acct1\":{\"Calendar\":\"c2\"}}}\n\n"
	sseEvents <- "event: state\ndata: {\"@type\":\"StateChange\",\"changed\":{\"acct1\":{\"Email\":\"e1\",\"Thread\":\"t1\"}}}\n\n"

	select {
	case <-changeCh:
		t.Fatal("unexpected onChange for ping / unrelated / already-synced state")
	case <-time.After(100 * time.Millisecond):
	}

	// 2. Real Email state advance MUST trigger onChange.
	sseEvents <- "event: state\ndata: {\"@type\":\"StateChange\",\"changed\":{\"acct1\":{\"Email\":\"e2\"}}}\n\n"
	select {
	case <-changeCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected onChange for Email state e2")
	}

	// 3. Server drops first SSE stream -> live goes false -> reconnects -> live goes true + catch-up onChange.
	close(sseEvents)

	sawDrop := false
	sawReconnect := false
	deadline := time.After(2 * time.Second)
	for !sawReconnect {
		select {
		case live := <-liveCh:
			if !live {
				sawDrop = true
			} else if sawDrop {
				sawReconnect = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for drop+reconnect (sawDrop=%v)", sawDrop)
		}
	}
	select {
	case <-changeCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected catch-up onChange after reconnect")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Watch returned error on cancel: %v", err)
	}
}

func TestJMAPWatchDegradesCleanlyWithoutEventSource(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"capabilities": map[string]any{
				"urn:ietf:params:jmap:core": map[string]any{},
				"urn:ietf:params:jmap:mail": map[string]any{},
			},
			"accounts": map[string]any{
				"acct1": map[string]any{"name": "alice@example.com"},
			},
			"primaryAccounts": map[string]string{
				"urn:ietf:params:jmap:mail": "acct1",
			},
			"apiUrl": "http://" + r.Host + "/jmap/",
			// eventSourceUrl omitted intentionally
		})
	}))
	defer srv.Close()

	cfg, _ := accounts.JMAPConfigFromMap(map[string]any{
		"sessionUrl": srv.URL + "/jmap/session",
		"authMethod": accounts.JMAPAuthBasic,
	}, "alice@example.com")
	p, err := New("acct-no-push", "alice@example.com", Options{Config: cfg, Secret: "pw"})
	if err != nil {
		t.Fatal(err)
	}

	live := true
	err = p.Watch(context.Background(), func() {}, func(v bool) { live = v })
	if err != nil {
		t.Fatalf("expected nil error when eventSourceUrl absent, got %v", err)
	}
	if live {
		t.Fatal("expected live=false when eventSourceUrl absent")
	}
}

func TestJMAPLenientMalformedDateDecoding(t *testing.T) {
	// Verifies kagisearch/go-jmap's lenient Email date unmarshaling:
	// an email with an unparseable receivedAt/sentAt does not fail the batch.
	f := newFakeJMAPServer(t)
	f.mu.Lock()
	f.emails["E1"]["sentAt"] = "20260-99-99T00:00:00Z"
	f.mu.Unlock()

	p := newTestProvider(t, f)
	ch, _, err := p.Sync(context.Background(), "")
	if err != nil {
		t.Fatalf("Sync failed on malformed sentAt date: %v", err)
	}
	if len(ch.Upserted) != 2 {
		t.Fatalf("expected 2 threads despite malformed sentAt, got %d", len(ch.Upserted))
	}
}
