package jmap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/arqueon/dux-mail/core/errdefs"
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

// A WebSocket-only server that rejects the handshake because the credential
// was revoked must surface an auth error instead of being retried forever,
// even though x/net/websocket hides the HTTP status of the rejection.
func TestJMAPWebSocketRevokedCredentialReportsAuthError(t *testing.T) {
	var revoked atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if revoked.Load() {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/.well-known/jmap":
			http.Redirect(w, r, "/jmap/session", http.StatusTemporaryRedirect)
		case "/jmap/session":
			// Serve the session once, then revoke the token for every
			// later request, including the WebSocket upgrade.
			revoked.Store(true)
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
			})
		default:
			http.NotFound(w, r)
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
	p, err := New("acct-ws-3", "alice@example.com", Options{Config: cfg, Secret: "tok-ws"})
	if err != nil {
		t.Fatal(err)
	}
	p.pushBackoffBase = int64(20 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Watch(ctx, func() {}, nil) }()

	select {
	case err := <-done:
		if errdefs.KindOf(err) != errdefs.KindAuth {
			t.Fatalf("Watch error = %v (kind %v), want auth error", err, errdefs.KindOf(err))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("push kept retrying a revoked WebSocket credential instead of reporting auth error")
	}
}

// Cancelling the context must abort a WebSocket dial that never completes
// its handshake (a server that accepts TCP and then stalls).
func TestJMAPWebSocketDialHonoursCancellation(t *testing.T) {
	// A listener that accepts connections and never answers the upgrade.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		var held []net.Conn
		defer func() {
			for _, c := range held {
				_ = c.Close()
			}
		}()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			held = append(held, c)
		}
	}()

	cfg, err := accounts.JMAPConfigFromMap(map[string]any{
		"sessionUrl": "http://" + ln.Addr().String() + "/jmap/session",
		"authMethod": accounts.JMAPAuthBearer,
	}, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New("acct-ws-4", "alice@example.com", Options{Config: cfg, Secret: "tok-ws"})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- p.wsStreamOnce(ctx, "ws://"+ln.Addr().String()+"/jmap/ws", "acct1", 0, func() {}, func() {})
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("wsStreamOnce ignored context cancellation during the handshake")
	}
}
