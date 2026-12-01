package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/arqueon/dux-mail/core/internal/bus"
	"github.com/arqueon/dux-mail/core/internal/ipc"
)

func TestParseMailtoURI(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    mailtoIntent
		wantErr bool
	}{
		{
			name: "single recipient",
			raw:  "mailto:ada@example.org",
			want: mailtoIntent{To: []string{"ada@example.org"}},
		},
		{
			name: "comma separated and plus subaddress preserved",
			raw:  "mailto:alice+work@gmail.com,Bob%20Smith%20%3Cbob+mail@example.org%3E?Subject=Hello+World%21&Body=Line+one%0ALine%20two&cc=carol+1@example.org,alice+work@gmail.com&to=ALICE+WORK@gmail.com,dave@example.org&bcc=secret+tag@example.org",
			want: mailtoIntent{
				To:      []string{"alice+work@gmail.com", "Bob Smith <bob+mail@example.org>", "dave@example.org"},
				Cc:      []string{"carol+1@example.org", "alice+work@gmail.com"},
				Bcc:     []string{"secret+tag@example.org"},
				Subject: "Hello World!",
				Body:    "Line one\nLine two",
			},
		},
		{
			name: "empty opaque with subject and repeated to",
			raw:  "mailto:?to=one@example.org&to=two@example.org&subject=Status%0D%0AUpdate&body=Hi%0D%0AThere",
			want: mailtoIntent{
				To:      []string{"one@example.org", "two@example.org"},
				Subject: "StatusUpdate",
				Body:    "Hi\nThere",
			},
		},
		{
			name:    "non mailto scheme rejected",
			raw:     "https://example.org",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseMailtoURI(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %+v", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseMailtoURI(%q): %v", tc.raw, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parseMailtoURI(%q) =\n  %+v\nwant\n  %+v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestUIComposeAndOpenURLMailtoPublishEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	sock := filepath.Join(t.TempDir(), "dmail.sock")
	d := &daemon{bus: bus.New()}
	srv := ipc.NewServer(sock, d.bus)
	d.registerIPC(srv)

	subID, ch := d.bus.Subscribe(8)
	defer d.bus.Unsubscribe(subID)

	go func() { _ = srv.Serve(ctx) }()

	var cli *ipc.Client
	var err error
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cli, err = ipc.Dial(sock)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("ipc.Dial: %v", err)
	}
	defer cli.Close()

	if _, err := cli.Call("ui.compose", map[string]any{
		"mailto": "mailto:ruben+test@example.org?subject=Test+Mail&body=Hello",
	}); err != nil {
		t.Fatalf("ui.compose(mailto): %v", err)
	}
	select {
	case ev := <-ch:
		if ev.Topic != "ui.compose" {
			t.Fatalf("topic = %q, want ui.compose", ev.Topic)
		}
		if to, _ := ev.Payload["to"].([]string); !reflect.DeepEqual(to, []string{"ruben+test@example.org"}) {
			t.Fatalf("payload.to = %#v, want ruben+test@example.org", ev.Payload["to"])
		}
		if ev.Payload["subject"] != "Test Mail" || ev.Payload["body"] != "Hello" {
			t.Fatalf("unexpected payload: %#v", ev.Payload)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ui.compose event")
	}

	if _, err := cli.Call("ui.openUrl", map[string]any{
		"url": "mailto:friend@example.org?cc=copy@example.org",
	}); err != nil {
		t.Fatalf("ui.openUrl(mailto): %v", err)
	}
	select {
	case ev := <-ch:
		if ev.Topic != "ui.compose" {
			t.Fatalf("topic = %q, want ui.compose", ev.Topic)
		}
		if to, _ := ev.Payload["to"].([]string); !reflect.DeepEqual(to, []string{"friend@example.org"}) {
			t.Fatalf("openUrl payload.to = %#v", ev.Payload["to"])
		}
		if cc, _ := ev.Payload["cc"].([]string); !reflect.DeepEqual(cc, []string{"copy@example.org"}) {
			t.Fatalf("openUrl payload.cc = %#v", ev.Payload["cc"])
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ui.openUrl mailto event")
	}
}

func TestSystemDefaultMailIPC(t *testing.T) {
	origExec := execXdgMime
	t.Cleanup(func() { execXdgMime = origExec })

	current := "dms-open.desktop"
	var calls [][]string
	execXdgMime = func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) >= 2 && args[0] == "query" && args[1] == "default" {
			return []byte(current + "\n"), nil
		}
		if len(args) >= 3 && args[0] == "default" && args[2] == "x-scheme-handler/mailto" {
			current = args[1]
			return nil, nil
		}
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	sock := filepath.Join(t.TempDir(), "dmail.sock")
	d := &daemon{bus: bus.New()}
	srv := ipc.NewServer(sock, d.bus)
	d.registerIPC(srv)
	go func() { _ = srv.Serve(ctx) }()

	var cli *ipc.Client
	var err error
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cli, err = ipc.Dial(sock)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("ipc.Dial: %v", err)
	}
	defer cli.Close()

	raw, err := cli.Call("system.defaultMail", nil)
	if err != nil {
		t.Fatalf("system.defaultMail: %v", err)
	}
	var st defaultMailStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("unmarshal defaultMail: %v", err)
	}
	if st.DesktopID != "dms-open.desktop" || st.IsDefault {
		t.Fatalf("unexpected initial defaultMailStatus: %+v", st)
	}

	rawSet, err := cli.Call("system.setDefaultMail", nil)
	if err != nil {
		t.Fatalf("system.setDefaultMail: %v", err)
	}
	var after defaultMailStatus
	if err := json.Unmarshal(rawSet, &after); err != nil {
		t.Fatalf("unmarshal setDefaultMail: %v", err)
	}
	if after.DesktopID != desktopEntryID || !after.IsDefault {
		t.Fatalf("expected IsDefault=true with %s, got %+v", desktopEntryID, after)
	}
	foundSet := false
	for _, c := range calls {
		if strings.Join(c, " ") == "default org.arqueon.duxmail.desktop x-scheme-handler/mailto" {
			foundSet = true
		}
	}
	if !foundSet {
		t.Fatalf("expected xdg-mime default call, got %v", calls)
	}
}
