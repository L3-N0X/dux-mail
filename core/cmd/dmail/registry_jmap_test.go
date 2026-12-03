package main

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/arqueon/dux-mail/core/config"
	"github.com/arqueon/dux-mail/core/ent/account"
	"github.com/arqueon/dux-mail/core/internal/keyring"
	"github.com/arqueon/dux-mail/core/repo"
	zkeyring "github.com/zalando/go-keyring"
)

// Rebuilding the registry must not wait on the JMAP capability probe: a
// server that accepts connections and never answers would otherwise add the
// probe timeout to daemon startup and every account change, per account.
func TestRegistryRebuildDoesNotBlockOnUnreachableJMAP(t *testing.T) {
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db, err := repo.OpenFile(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	zkeyring.MockInit()

	for _, email := range []string{"a@lan.example", "b@lan.example", "c@lan.example"} {
		a := db.Account.Create().SetType(account.TypeJmap).SetEmail(email).SetConfig(map[string]any{
			"sessionUrl": "http://" + ln.Addr().String() + "/jmap/session",
			"authMethod": "bearer",
		}).SaveX(ctx)
		if err := keyring.Set(a.ID.String(), keyring.KeyJMAPSecret, "tok"); err != nil {
			t.Fatal(err)
		}
	}

	r := newRegistry(&config.Config{}, db)
	start := time.Now()
	if err := r.rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("registry rebuild took %v with unreachable JMAP servers; the probe must run in the background", took)
	}
	if len(r.providers) != 3 {
		t.Fatalf("expected 3 JMAP providers, got %d", len(r.providers))
	}
}
