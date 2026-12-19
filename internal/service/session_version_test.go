package service_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/service"
	"github.com/arran4/records/internal/storage"
)

func TestBrowserSessionVersionBindingAndDurableCredentials(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "records.db")
	blobsDir := filepath.Join(tmp, "blobs")

	openAt := func(ver string) (*service.Service, *sql.DB, func()) {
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
		return svc, sqlDB, func() { _ = sqlDB.Close() }
	}

	// Start v0.0.3, bootstrap, sign in, create durable agent token & OAuth client.
	svc1, _, close1 := openAt("v0.0.3")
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
	presentedTok, _, _, err := svc1.Login(ctx, "owner@example.test", "pass-owner-123")
	if err != nil {
		t.Fatalf("login second session: %v", err)
	}
	manualRaw, _, err := svc1.CreateAgentToken(ctx, human, service.CreateAgentTokenInput{Name: "durable-cli"})
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	client, secret, err := svc1.CreateOAuthClient(ctx, human, service.CreateOAuthClientInput{
		Name:         "durable-oauth",
		Scopes:       []string{domain.ScopeCasesRead, domain.ScopeOfflineAccess},
		RedirectURIs: []string{"https://oauth-redirect.googleusercontent.com/r/durable"},
	})
	if err != nil {
		t.Fatalf("create oauth client: %v", err)
	}
	const publicURL = "https://records.example.test"
	verifier := strings.Repeat("A", 43)
	challenge := sha256.Sum256([]byte(verifier))
	code, err := svc1.IssueOAuthAuthorizationCode(ctx, human, service.IssueOAuthAuthCodeInput{
		ClientID: client.ID, RedirectURI: client.RedirectURIs[0],
		CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:]), CodeChallengeMethod: "S256",
		Resource: publicURL + "/mcp", PublicURL: publicURL, Scopes: client.Scopes,
	})
	if err != nil {
		t.Fatalf("issue authorization code: %v", err)
	}
	tokens, err := svc1.ExchangeOAuthAuthorizationCode(ctx, service.ExchangeOAuthCodeInput{
		Code: code, ClientID: client.ID, ClientSecret: secret, UsedBasic: true,
		RedirectURI: client.RedirectURIs[0], CodeVerifier: verifier, PublicURL: publicURL, Resource: publicURL + "/mcp",
	})
	if err != nil || tokens.RefreshToken == "" {
		t.Fatalf("exchange code with refresh grant: %v", err)
	}
	cases, err := svc1.CaptureCases(ctx, human, service.CaptureCaseInput{
		CaptureNote: "Preserved receipt",
		Files:       []service.CaptureFileInput{{Filename: "receipt.txt", Reader: strings.NewReader("Receipt evidence")}},
	})
	if err != nil {
		t.Fatalf("capture receipt: %v", err)
	}
	close1()

	// Same-version restart keeps browser session valid.
	svcSame, _, closeSame := openAt("v0.0.3")
	if _, _, err := svcSame.AuthenticateSession(ctx, sessTok); err != nil {
		t.Fatalf("expected session to survive same-version restart, got %v", err)
	}
	closeSame()

	// Upgrade to v0.0.4 invalidates old browser session, preserves durable token & OAuth client.
	svcUp, upgradeDB, closeUp := openAt("v0.0.4")
	if _, _, err := svcUp.AuthenticateSession(ctx, presentedTok); err == nil {
		t.Fatalf("expected v0.0.3 session to be invalidated on v0.0.4 upgrade")
	}
	if _, err := svcUp.AuthenticateBearerToken(ctx, manualRaw); err != nil {
		t.Fatalf("durable manual token must survive upgrade: %v", err)
	}
	if _, err := svcUp.GetOAuthClient(ctx, client.ID); err != nil {
		t.Fatalf("durable OAuth client must survive upgrade: %v", err)
	}
	if _, err := svcUp.AuthenticateOAuthAccessToken(ctx, tokens.AccessToken, publicURL); err != nil {
		t.Fatalf("OAuth access grant must survive upgrade: %v", err)
	}
	// Leave sessTok untouched throughout v0.0.4. It must not revive after rollback.
	sessTokUp, _, _, err := svcUp.Login(ctx, "owner@example.test", "pass-owner-123")
	if err != nil {
		t.Fatalf("login v0.0.4: %v", err)
	}
	if _, _, err := svcUp.AuthenticateSession(ctx, sessTokUp); err != nil {
		t.Fatalf("new session must work after upgrade: %v", err)
	}
	// v0.0.3 and older binaries compute SHA-256 directly from the raw cookie.
	// They must not find a new session even if they ignore app_version.
	legacyHash := sha256.Sum256([]byte(sessTokUp))
	if _, err := sqlc.New(upgradeDB).GetSessionWithAccount(ctx, hex.EncodeToString(legacyHash[:])); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("new session could be recognized by a legacy server: %v", err)
	}
	closeUp()

	svcBack, _, closeBack := openAt("v0.0.3")
	defer closeBack()
	if _, _, err := svcBack.AuthenticateSession(ctx, sessTokUp); err == nil {
		t.Fatalf("expected v0.0.4 session to be invalidated on rollback to v0.0.3")
	}
	if _, _, err := svcBack.AuthenticateSession(ctx, sessTok); err == nil {
		t.Fatalf("old v0.0.3 session never presented to v0.0.4 must not revive on rollback")
	}
	if _, err := svcBack.RefreshOAuthToken(ctx, service.RefreshOAuthTokenInput{
		RefreshToken: tokens.RefreshToken, ClientID: client.ID, ClientSecret: secret, UsedBasic: true,
		PublicURL: publicURL, Resource: publicURL + "/mcp",
	}); err != nil {
		t.Fatalf("OAuth refresh grant must survive rollback: %v", err)
	}
	if got, err := svcBack.GetCase(ctx, human, cases[0].ID); err != nil || len(got.Attachments) != 1 {
		t.Fatalf("receipt evidence must survive both version transitions: %v", err)
	}
}
