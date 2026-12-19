package service_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/service"
	"github.com/arran4/records/internal/storage"
)

func TestBrowserSessionVersionBindingAndDurableCredentials(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "records.db")
	blobsDir := filepath.Join(tmp, "blobs")

	openAt := func(ver string) (*service.Service, func()) {
		t.Helper()
		sqlDB, err := db.Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		blobs, err := storage.New(blobsDir, 16<<20)
		if err != nil {
			_ = sqlDB.Close()
			t.Fatalf("open blobs: %v", err)
		}
		svc, err := service.New(ctx, sqlDB, blobs, service.Config{AppVersion: ver})
		if err != nil {
			_ = sqlDB.Close()
			t.Fatalf("new service: %v", err)
		}
		return svc, func() { _ = sqlDB.Close() }
	}

	// Start v0.0.3, bootstrap, sign in, create durable agent token & OAuth client.
	svc1, close1 := openAt("v0.0.3")
	acc, err := svc1.Bootstrap(ctx, service.BootstrapInput{
		Email:       "owner@example.test",
		DisplayName: "Owner",
		Password:    "pass-owner-123",
	})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	human := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	sessTok, _, _, err := svc1.Login(ctx, "owner@example.test", "pass-owner-123")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	manualRaw, _, err := svc1.CreateAgentToken(ctx, human, service.CreateAgentTokenInput{Name: "durable-cli"})
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	client, _, err := svc1.CreateOAuthClient(ctx, human, service.CreateOAuthClientInput{
		Name:         "durable-oauth",
		RedirectURIs: []string{"https://oauth-redirect.googleusercontent.com/r/durable"},
	})
	if err != nil {
		t.Fatalf("create oauth client: %v", err)
	}
	close1()

	// Same-version restart keeps browser session valid.
	svcSame, closeSame := openAt("v0.0.3")
	if _, _, err := svcSame.AuthenticateSession(ctx, sessTok); err != nil {
		t.Fatalf("expected session to survive same-version restart, got %v", err)
	}
	closeSame()

	// Upgrade to v0.0.4 invalidates old browser session, preserves durable token & OAuth client.
	svcUp, closeUp := openAt("v0.0.4")
	if _, _, err := svcUp.AuthenticateSession(ctx, sessTok); err == nil {
		t.Fatalf("expected v0.0.3 session to be invalidated on v0.0.4 upgrade")
	}
	if _, err := svcUp.AuthenticateBearerToken(ctx, manualRaw); err != nil {
		t.Fatalf("durable manual token must survive upgrade: %v", err)
	}
	if _, err := svcUp.GetOAuthClient(ctx, client.ID); err != nil {
		t.Fatalf("durable OAuth client must survive upgrade: %v", err)
	}
	// Rollback check: create v0.0.4 session, verify invalidated on v0.0.3 rollback, and old v0.0.3 session does not revive.
	sessTokUp, _, _, err := svcUp.Login(ctx, "owner@example.test", "pass-owner-123")
	if err != nil {
		t.Fatalf("login v0.0.4: %v", err)
	}
	closeUp()

	svcBack, closeBack := openAt("v0.0.3")
	defer closeBack()
	if _, _, err := svcBack.AuthenticateSession(ctx, sessTokUp); err == nil {
		t.Fatalf("expected v0.0.4 session to be invalidated on rollback to v0.0.3")
	}
	if _, _, err := svcBack.AuthenticateSession(ctx, sessTok); err == nil {
		t.Fatalf("old invalidated v0.0.3 session must not revive on rollback")
	}
}
