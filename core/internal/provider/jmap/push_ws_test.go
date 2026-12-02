package jmap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/arqueon/dux-mail/core/internal/accounts"
)

func TestJMAPWebSocketPushTransportAndSSEFallback(t *testing.T) {
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice@example.com:pw123"))

	var enabledTypes []string
	var wsConnected atomic.Bool
	var sseHit atomic.Bool

	wsHandler := websocket.Server{
		Handshake: func(cfg *websocket.Config, req *http.Request) error {
			if req.Header.Get("Authorization") != wantAuth {
				return websocket.ErrBadStatus
			}
			cfg.Protocol = []string{"jmap"}
			return nil
		},
		Handler: func(ws *websocket.Conn) {
			wsConnected.Store(true)
			var msg wsPushEnable
			if err := websocket.JSON.Receive(ws, &msg); err != nil {
				return
			}
			enabledTypes = append([]string(nil), msg.DataTypes...)

			// Send a StateChange matching the already-synced state (must be deduplicated).
			_ = websocket.JSON.Send(ws, map[string]any{
				"@type": "StateChange",
				"changed": map[string]any{
					"acct1": map[string]string{"Email": "e1", "Thread": "t1"},
				},
			})
			// Send a new Email StateChange (must wake onChange).
			_ = websocket.JSON.Send(ws, map[string]any{
				"@type": "StateChange",
				"changed": map[string]any{
					"acct1": map[string]string{"Email": "e2", "Thread": "t2"},
				},
			})
			// Wait until client closes.
			var dummy string
			_ = websocket.Message.Receive(ws, &dummy)
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/jmap":
			http.Redirect(w, r, "/jmap/session", http.StatusTemporaryRedirect)
		case "/jmap/session":
			wsURL := "ws://" + r.Host + "/jmap/ws"
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"capabilities": map[string]any{
					"urn:ietf:params:jmap:core": map[string]any{},
					"urn:ietf:params:jmap:mail": map[string]any{},
					"urn:ietf:params:jmap:websocket": map[string]any{
						"url":          wsURL,
						"supportsPush": true,
					},
				},
				"accounts": map[string]any{
					"acct1": map[string]any{
						"name":       "alice@example.com",
						"isPersonal": true,
					},
				},
				"primaryAccounts": map[string]string{
					"urn:ietf:params:jmap:mail": "acct1",
				},
				"username":       "alice@example.com",
				"apiUrl":         "http://" + r.Host + "/jmap/",
				"eventSourceUrl": "http://" + r.Host + "/jmap/events",
				"state":          "s1",
			})
		case "/jmap/events":
			// Simulate reverse proxy / server rejecting EventSource with 404.
			sseHit.Store(true)
			http.NotFound(w, r)
		case "/jmap/ws":
			wsHandler.ServeHTTP(w, r)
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
	p, err := New("acct-ws-1", "alice@example.com", Options{
		Config: cfg,
		Secret: "pw123",
	})
	if err != nil {
		t.Fatal(err)
	}
	p.recordSyncedState("e1", "t1")
	p.pushBackoffBase = int64(20 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var changes atomic.Int32
	liveCh := make(chan bool, 8)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- p.Watch(ctx, func() {
			if changes.Add(1) == 1 {
				cancel()
			}
		}, func(live bool) {
			liveCh <- live
		})
	}()

	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("Watch returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for WebSocket push event")
	}

	if !sseHit.Load() {
		t.Error("expected auto mode to probe EventSource before falling back to WebSocket")
	}
	if !wsConnected.Load() {
		t.Fatal("expected WebSocket fallback connection to succeed")
	}
	if changes.Load() != 1 {
		t.Fatalf("expected exactly 1 deduplicated onChange call, got %d", changes.Load())
	}
	if len(enabledTypes) != 3 {
		t.Fatalf("expected WebSocketPushEnable with 3 dataTypes, got %v", enabledTypes)
	}
}

func TestJMAPWebSocketPreferredDirectly(t *testing.T) {
	wantAuth := "Bearer tok-ws"
	var sseHit atomic.Bool

	wsHandler := websocket.Server{
		Handshake: func(cfg *websocket.Config, req *http.Request) error {
			if req.Header.Get("Authorization") != wantAuth {
				return websocket.ErrBadStatus
			}
			cfg.Protocol = []string{"jmap"}
			return nil
		},
		Handler: func(ws *websocket.Conn) {
			var msg wsPushEnable
			if err := websocket.JSON.Receive(ws, &msg); err != nil {
				return
			}
			_ = websocket.JSON.Send(ws, map[string]any{
				"@type": "StateChange",
				"changed": map[string]any{
					"acct1": map[string]string{"Email": "e9"},
				},
			})
			var dummy string
			_ = websocket.Message.Receive(ws, &dummy)
		},
	}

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
					"urn:ietf:params:jmap:websocket": map[string]any{
						"url":          "ws://" + r.Host + "/jmap/ws",
						"supportsPush": true,
					},
				},
				"accounts":        map[string]any{"acct1": map[string]any{"name": "alice@example.com"}},
				"primaryAccounts": map[string]string{"urn:ietf:params:jmap:mail": "acct1"},
				"username":        "alice@example.com",
				"apiUrl":          "http://" + r.Host + "/jmap/",
				"eventSourceUrl":  "http://" + r.Host + "/jmap/events",
			})
		case "/jmap/events":
			sseHit.Store(true)
			http.NotFound(w, r)
		case "/jmap/ws":
			wsHandler.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()

	cfg, err := accounts.JMAPConfigFromMap(map[string]any{
		"sessionUrl":    srv.URL,
		"authMethod":    accounts.JMAPAuthBearer,
		"pushTransport": "websocket",
	}, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New("acct-ws-2", "alice@example.com", Options{
		Config: cfg,
		Secret: "tok-ws",
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	gotChange := make(chan struct{}, 1)
	go func() {
		_ = p.Watch(ctx, func() {
			select {
			case gotChange <- struct{}{}:
			default:
			}
			cancel()
		}, nil)
	}()

	select {
	case <-gotChange:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for direct WebSocket push")
	}
	if sseHit.Load() {
		t.Fatal("expected websocket preference to connect directly without hitting EventSource")
	}
}
