package jmap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	gojmap "git.sr.ht/~rockorager/go-jmap"
	"golang.org/x/net/websocket"
)

type wsPushEnable struct {
	Type      string   `json:"@type"`
	DataTypes []string `json:"dataTypes"`
}

// wsStreamOnce connects to a JMAP WebSocket endpoint (RFC 8887), sends
// WebSocketPushEnable for Email/Thread/Mailbox, and dispatches incoming
// StateChange frames to onChange until disconnect or context cancellation.
func (p *Provider) wsStreamOnce(
	ctx context.Context,
	wsURL string,
	acctID gojmap.ID,
	idleTimeout time.Duration,
	onOpen func(),
	onChange func(),
) error {
	u, err := url.Parse(strings.TrimSpace(wsURL))
	if err != nil || u.Host == "" {
		return fmt.Errorf("jmap ws push: invalid url %q", wsURL)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return fmt.Errorf("jmap ws push: unsupported scheme %q", u.Scheme)
	}

	originScheme := "https"
	if u.Scheme == "ws" {
		originScheme = "http"
	}
	wsCfg, err := websocket.NewConfig(u.String(), originScheme+"://"+u.Host)
	if err != nil {
		return err
	}
	wsCfg.Protocol = []string{"jmap"}
	wsCfg.Header = http.Header{}
	if authHdr, aerr := p.client.AuthHeader(ctx); aerr != nil {
		return aerr
	} else if authHdr != "" {
		wsCfg.Header.Set("Authorization", authHdr)
	}
	if u.Scheme == "wss" {
		wsCfg.TlsConfig = p.client.TLSConfigForHost(u.Hostname())
	}

	conn, err := websocket.DialConfig(wsCfg)
	if err != nil {
		var dialErr *websocket.DialError
		if errors.As(err, &dialErr) {
			// Map HTTP 401/403 handshake rejections cleanly onto httpError.
			msg := strings.ToLower(dialErr.Error())
			if strings.Contains(msg, "401") || strings.Contains(msg, "unauthorized") {
				return &httpError{Status: http.StatusUnauthorized, Detail: dialErr.Error()}
			}
			if strings.Contains(msg, "403") || strings.Contains(msg, "forbidden") {
				return &httpError{Status: http.StatusForbidden, Detail: dialErr.Error()}
			}
		}
		return err
	}

	// Close the WebSocket immediately if ctx is cancelled.
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-streamCtx.Done()
		_ = conn.Close()
	}()
	defer conn.Close()

	// Enable push notifications over this WebSocket (RFC 8887 Section 4.3.2).
	enableMsg := wsPushEnable{
		Type:      "WebSocketPushEnable",
		DataTypes: strings.Split(pushEventTypes, ","),
	}
	if err := websocket.JSON.Send(conn, enableMsg); err != nil {
		return fmt.Errorf("jmap ws push: send WebSocketPushEnable: %w", err)
	}

	onOpen()

	// Periodic lightweight Core/echo keepalive if idleTimeout is configured so
	// restrictive NATs/proxies keep the WebSocket open and dead links time out.
	var keepaliveStop chan struct{}
	if idleTimeout > 0 {
		keepaliveEvery := max(idleTimeout/3, 5*time.Second)
		keepaliveStop = make(chan struct{})
		defer close(keepaliveStop)
		go func() {
			t := time.NewTicker(keepaliveEvery)
			defer t.Stop()
			for {
				select {
				case <-keepaliveStop:
					return
				case <-streamCtx.Done():
					return
				case <-t.C:
					_ = websocket.JSON.Send(conn, map[string]any{
						"@type":       "Request",
						"id":          "ping",
						"using":       []string{string(gojmap.CoreURI)},
						"methodCalls": [][]any{{"Core/echo", map[string]any{"ping": true}, "p0"}},
					})
				}
			}
		}()
	}

	for {
		if idleTimeout > 0 {
			_ = conn.SetReadDeadline(time.Now().Add(idleTimeout))
		}
		var raw string
		if err := websocket.Message.Receive(conn, &raw); err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("jmap ws push: connection closed by server")
			}
			return err
		}
		p.handlePushPayload(raw, acctID, onChange)
	}
}
