package jmap

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	gojmap "git.sr.ht/~rockorager/go-jmap"

	"github.com/arqueon/dux-mail/core/errdefs"
)

const (
	defaultPushPingSeconds = 60
	defaultPushBackoffBase = 2 * time.Second
	maxPushBackoff         = 60 * time.Second
	pushEventTypes         = "Email,Thread,Mailbox"
)

var reRFC6570Query = regexp.MustCompile(`\{\?([^}]+)\}`)

func (p *Provider) recordSyncedState(emailState, threadState string) {
	p.stateMu.Lock()
	if emailState != "" {
		p.lastEmailState = emailState
	}
	if threadState != "" {
		p.lastThreadState = threadState
	}
	p.stateMu.Unlock()
}

func (p *Provider) invalidateMailboxes() {
	p.mbMu.Lock()
	p.roles = nil
	p.mbMu.Unlock()
}

// stateAlreadySynced reports whether every Email/Thread state reported by a
// push event matches what we already synced locally (avoiding redundant syncs
// caused by our own mutations echoing back over EventSource).
func (p *Provider) stateAlreadySynced(ts gojmap.TypeState) bool {
	if ts["Mailbox"] != "" {
		return false
	}
	emailSt := ts["Email"]
	threadSt := ts["Thread"]
	if emailSt == "" && threadSt == "" {
		return true
	}
	p.stateMu.Lock()
	lastE, lastT := p.lastEmailState, p.lastThreadState
	p.stateMu.Unlock()
	if emailSt != "" && emailSt != lastE {
		return false
	}
	if threadSt != "" && threadSt != lastT {
		return false
	}
	return true
}

// expandEventSourceURL expands an RFC 8620 Section 7.3 eventSourceUrl URI
// template ({types}, {closeafter}, {ping}, or RFC 6570 {?types,closeafter,ping},
// or plain URLs without template braces).
func expandEventSourceURL(tmpl, types, closeAfter string, pingSecs int) (string, error) {
	tmpl = strings.TrimSpace(tmpl)
	if tmpl == "" {
		return "", errors.New("jmap: empty eventSourceUrl")
	}
	pingStr := strconv.Itoa(max(0, pingSecs))

	if strings.Contains(tmpl, "{?") {
		expanded := reRFC6570Query.ReplaceAllStringFunc(tmpl, func(match string) string {
			inner := strings.TrimSuffix(strings.TrimPrefix(match, "{?"), "}")
			vals := url.Values{}
			for _, key := range strings.Split(inner, ",") {
				switch strings.TrimSpace(key) {
				case "types":
					vals.Set("types", types)
				case "closeafter":
					vals.Set("closeafter", closeAfter)
				case "ping":
					vals.Set("ping", pingStr)
				}
			}
			if len(vals) == 0 {
				return ""
			}
			sep := "?"
			if strings.Contains(tmpl[:strings.Index(tmpl, match)], "?") {
				sep = "&"
			}
			return sep + vals.Encode()
		})
		return expanded, nil
	}

	if strings.Contains(tmpl, "{") {
		repl := strings.NewReplacer(
			"{types}", url.QueryEscape(types),
			"{closeafter}", url.QueryEscape(closeAfter),
			"{ping}", url.QueryEscape(pingStr),
		)
		return repl.Replace(tmpl), nil
	}

	u, err := url.Parse(tmpl)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("types", types)
	q.Set("closeafter", closeAfter)
	q.Set("ping", pingStr)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Watch implements provider.Pusher over JMAP EventSource (RFC 8620 Section 7.3)
// and/or JMAP WebSocket (RFC 8887). It keeps a lightweight push stream open to
// the server, waking onChange whenever Email, Thread, or Mailbox state changes
// for this account, and reconnecting with exponential backoff on transient failures.
func (p *Provider) Watch(ctx context.Context, onChange func(), onConnected func(live bool)) error {
	setLive := func(live bool) {
		if onConnected != nil {
			onConnected(live)
		}
	}
	defer setLive(false)

	pingSecs := p.pushPingSeconds
	if pingSecs <= 0 {
		pingSecs = defaultPushPingSeconds
	}
	idleTimeout := time.Duration(p.pushIdleTimeout)
	if idleTimeout <= 0 {
		idleTimeout = time.Duration(pingSecs*3) * time.Second
	}
	backoffBase := time.Duration(p.pushBackoffBase)
	if backoffBase <= 0 {
		backoffBase = defaultPushBackoffBase
	}

	backoff := backoffBase
	everConnected := false
	refreshSession := false
	preferWS := strings.EqualFold(p.cfg.PushTransport, "websocket")
	sseRejected := false

	for {
		if ctx.Err() != nil {
			return nil
		}

		tmpl, wsURL, acctID, err := p.client.PushEndpoints(ctx, refreshSession)
		refreshSession = false
		if err != nil {
			setLive(false)
			classified := classify(err)
			if isAuthErr(classified) {
				return classified
			}
			if !sleepCtx(ctx, backoff) {
				return nil
			}
			backoff = min(backoff*2, maxPushBackoff)
			continue
		}

		useWS := false
		switch {
		case preferWS && wsURL != "":
			useWS = true
		case (tmpl == "" || sseRejected) && wsURL != "" && !strings.EqualFold(p.cfg.PushTransport, "eventsource"):
			useWS = true
		case tmpl == "" && wsURL == "":
			// Server advertises neither EventSource nor WebSocket push; stay on polling.
			setLive(false)
			return nil
		case tmpl == "" && wsURL != "":
			useWS = true
		}

		onOpen := func() {
			wasConnected := everConnected
			everConnected = true
			backoff = backoffBase
			setLive(true)
			if wasConnected && onChange != nil {
				// Catch up anything missed while disconnected.
				onChange()
			}
		}

		if useWS {
			err = p.wsStreamOnce(ctx, wsURL, acctID, idleTimeout, onOpen, onChange)
		} else {
			streamURL, expandErr := expandEventSourceURL(tmpl, pushEventTypes, "no", pingSecs)
			if expandErr != nil {
				setLive(false)
				return expandErr
			}
			err = p.streamOnce(ctx, streamURL, acctID, idleTimeout, onOpen, onChange)
		}

		setLive(false)
		if ctx.Err() != nil {
			return nil
		}

		var he *httpError
		if errors.As(err, &he) {
			switch he.Status {
			case http.StatusUnauthorized, http.StatusForbidden:
				return classify(err)
			case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
				if !useWS && wsURL != "" && !strings.EqualFold(p.cfg.PushTransport, "eventsource") {
					// EventSource endpoint unavailable; fall back immediately to RFC 8887 WebSocket.
					sseRejected = true
					continue
				}
				// Server rejects push despite advertising it; degrade quietly to polling.
				return nil
			}
			if wait := he.RetryAfter(); wait > backoff {
				backoff = min(wait, maxPushBackoff)
			}
		}

		slog.Debug("jmap push stream disconnected; reconnecting", "email", p.email, "websocket", useWS, "backoff", backoff, "err", err)
		refreshSession = true
		if !sleepCtx(ctx, backoff) {
			return nil
		}
		backoff = min(backoff*2, maxPushBackoff)
	}
}

func (p *Provider) handlePushPayload(payload string, acctID gojmap.ID, onChange func()) {
	var sc gojmap.StateChange
	if err := json.Unmarshal([]byte(payload), &sc); err != nil {
		return
	}
	if sc.Type != "" && sc.Type != "StateChange" {
		return
	}
	ts, ok := sc.Changed[acctID]
	if !ok || len(ts) == 0 {
		return
	}
	if ts["Mailbox"] != "" {
		p.invalidateMailboxes()
	}
	if p.stateAlreadySynced(ts) {
		return
	}
	if onChange != nil {
		onChange()
	}
}

func (p *Provider) streamOnce(
	ctx context.Context,
	streamURL string,
	acctID gojmap.ID,
	idleTimeout time.Duration,
	onOpen func(),
	onChange func(),
) error {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, streamURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := p.client.StreamClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return decodeHTTPError(resp)
	}
	onOpen()

	// Cancel the stream if the server stops sending events/pings beyond idleTimeout.
	var watchdog *time.Timer
	if idleTimeout > 0 {
		watchdog = time.AfterFunc(idleTimeout, cancel)
		defer watchdog.Stop()
	}

	reader := bufio.NewReaderSize(resp.Body, 16*1024)
	var eventName string
	var dataLines []string

	dispatch := func() {
		if len(dataLines) == 0 {
			eventName = ""
			return
		}
		payload := strings.Join(dataLines, "\n")
		ev := eventName
		eventName = ""
		dataLines = dataLines[:0]

		if ev != "" && ev != "state" {
			return
		}
		p.handlePushPayload(payload, acctID, onChange)
	}

	for {
		line, err := reader.ReadString('\n')
		if watchdog != nil && len(line) > 0 {
			watchdog.Reset(idleTimeout)
		}
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				dispatch()
			case strings.HasPrefix(line, ":"):
				// SSE comment / keepalive ping.
			default:
				field, val, hasColon := strings.Cut(line, ":")
				if !hasColon {
					field = line
					val = ""
				} else if strings.HasPrefix(val, " ") {
					val = val[1:]
				}
				switch field {
				case "event":
					eventName = val
				case "data":
					dataLines = append(dataLines, val)
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				dispatch()
				return fmt.Errorf("jmap push: stream closed by server")
			}
			return err
		}
	}
}

func isAuthErr(err error) bool {
	return errdefs.KindOf(err) == errdefs.KindAuth
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
