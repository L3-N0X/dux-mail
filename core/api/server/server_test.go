package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/arqueon/dux-mail/core/repo"
)

func TestBuildStatusIncludesBuildMetadata(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	db, err := repo.OpenFile(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	st, err := BuildStatus(ctx, Deps{
		Repo:      repo.New(db),
		Version:   "v0.7.0",
		Commit:    "abc1234",
		BuildTime: "2026-12-01T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("BuildStatus failed: %v", err)
	}
	if st.Version != "v0.7.0" {
		t.Fatalf("expected Version=v0.7.0, got %q", st.Version)
	}
	if st.Commit != "abc1234" {
		t.Fatalf("expected Commit=abc1234, got %q", st.Commit)
	}
	if st.BuildTime != "2026-12-01T00:00:00Z" {
		t.Fatalf("expected BuildTime=2026-12-01T00:00:00Z, got %q", st.BuildTime)
	}
}
