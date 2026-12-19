package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/service"
)

func TestCredentialRotationStableIdentityAndRevocationSemantics(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", false)
	ctx := context.Background()

	// Create second user to verify cross-account isolation.
	otherAcc, err := env.svc.CreateUser(ctx, env.human, service.BootstrapInput{
		Email:       "other@example.test",
		DisplayName: "Other",
		Password:    "other-pass-123",
	}, false)
	if err != nil {
		t.Fatalf("create other user: %v", err)
	}
	otherHuman := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          otherAcc.ID,
		DisplayName:        otherAcc.DisplayName,
		Email:              otherAcc.Email,
		SelfContactID:      otherAcc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            false,
	}

	// 1. Agent token rotation preserves ID/name/scopes/groups/uncat and immediately invalidates old token.
	origRaw, origTok, err := env.svc.CreateAgentToken(ctx, env.human, service.CreateAgentTokenInput{
		Name:               "rotatable-cli",
		Scopes:             []string{domain.ScopeContextRead, domain.ScopeCasesRead},
		AllowedGroupIDs:    []string{env.groupA.ID},
		AllowUncategorized: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("create agent token: %v", err)
	}
	// Cross-account and agent rotation rejected.
	if _, _, err := env.svc.RotateAgentToken(ctx, otherHuman, origTok.ID); err == nil {
		t.Fatalf("other user must not rotate owner's agent token")
	}
	agentActor, err := env.svc.AuthenticateBearerToken(ctx, origRaw)
	if err != nil {
		t.Fatalf("auth orig token: %v", err)
	}
	if _, _, err := env.svc.RotateAgentToken(ctx, agentActor, origTok.ID); err == nil {
		t.Fatalf("agent actor must not rotate tokens")
	}
	// Valid rotation.
	newRaw, rotTok, err := env.svc.RotateAgentToken(ctx, env.human, origTok.ID)
	if err != nil {
		t.Fatalf("rotate agent token: %v", err)
	}
	if rotTok.ID != origTok.ID || rotTok.Name != origTok.Name || rotTok.AllowUncategorized != false || len(rotTok.AllowedGroupIDs) != 1 || rotTok.AllowedGroupIDs[0] != env.groupA.ID {
		t.Fatalf("rotation changed metadata unexpectedly: %+v", rotTok)
	}
	if newRaw == origRaw {
		t.Fatalf("expected new secret after rotation")
	}
	if _, err := env.svc.AuthenticateBearerToken(ctx, origRaw); err == nil {
		t.Fatalf("old agent token must stop working immediately after rotation")
	}
	if _, err := env.svc.AuthenticateBearerToken(ctx, newRaw); err != nil {
		t.Fatalf("new agent token should work: %v", err)
	}
	// Revoking then trying to rotate fails.
	if err := env.svc.RevokeAgentToken(ctx, env.human, origTok.ID); err != nil {
		t.Fatalf("revoke agent token: %v", err)
	}
	if _, _, err := env.svc.RotateAgentToken(ctx, env.human, origTok.ID); err == nil {
		t.Fatalf("expected error rotating revoked agent token")
	}

	// 2. OAuth confidential client secret rotation (default revoke_grants=true).
	cb := "https://oauth-redirect.googleusercontent.com/r/rotate-synth"
	client, secret1, err := env.svc.CreateOAuthClient(ctx, env.human, service.CreateOAuthClientInput{
		Name:                    "Gemini App",
		RedirectURIs:            []string{cb},
		TokenEndpointAuthMethod: "client_secret_basic",
		AllowedGroupIDs:         []string{env.groupA.ID},
		AllowUncategorized:      boolPtr(false),
	})
	if err != nil {
		t.Fatalf("create oauth client: %v", err)
	}
	verifier := "rotate-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	scope := strings.Join([]string{domain.ScopeContextRead, domain.ScopeOfflineAccess}, " ")
	code, _, _, _ := env.runLoginAndAuthorize(t, client.ID, cb, verifier, "r1", scope, env.publicURL+"/mcp", true, []string{env.groupA.ID}, false)
	st, tokResp, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {cb},
		"code_verifier": {verifier},
		"resource":      {env.publicURL + "/mcp"},
	}, client.ID, secret1)
	if st != http.StatusOK {
		t.Fatalf("exchange failed: %d %v", st, tokResp)
	}
	at1 := tokResp["access_token"].(string)

	// Cross-account rotation rejected.
	if _, _, err := env.svc.RotateOAuthClientSecret(ctx, otherHuman, client.ID, true); err == nil {
		t.Fatalf("other user must not rotate owner's OAuth client secret")
	}

	// Rotate with revokeGrants=true keeps client_id & ceilings, invalidates old secret AND old grant/access token.
	rotClient, secret2, err := env.svc.RotateOAuthClientSecret(ctx, env.human, client.ID, true)
	if err != nil {
		t.Fatalf("rotate oauth client secret: %v", err)
	}
	if rotClient.ID != client.ID || secret2 == secret1 || rotClient.AllowUncategorized != false {
		t.Fatalf("unexpected rotated client: %+v", rotClient)
	}
	if _, err := env.svc.AuthenticateOAuthAccessToken(ctx, at1, env.publicURL); err == nil {
		t.Fatalf("existing access token must be revoked when revoke_grants=true")
	}
	// New grant using old secret fails 401; new secret works!
	code2, _, _, _ := env.runLoginAndAuthorize(t, client.ID, cb, verifier, "r2", scope, env.publicURL+"/mcp", true, []string{env.groupA.ID}, false)
	st, _, _ = postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code2},
		"redirect_uri":  {cb},
		"code_verifier": {verifier},
	}, client.ID, secret1)
	if st != http.StatusUnauthorized {
		t.Fatalf("expected 401 with old client secret, got %d", st)
	}
	st, tok2, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code2},
		"redirect_uri":  {cb},
		"code_verifier": {verifier},
	}, client.ID, secret2)
	if st != http.StatusOK {
		t.Fatalf("expected 200 with rotated client secret, got %d %v", st, tok2)
	}
	at2 := tok2["access_token"].(string)

	// Rotate with revokeGrants=false keeps existing access token active while swapping client secret.
	if _, secret3, err := env.svc.RotateOAuthClientSecret(ctx, env.human, client.ID, false); err != nil || secret3 == secret2 {
		t.Fatalf("rotate with revokeGrants=false failed: %v", err)
	}
	if _, err := env.svc.AuthenticateOAuthAccessToken(ctx, at2, env.publicURL); err != nil {
		t.Fatalf("expected existing access token to remain valid when revoke_grants=false: %v", err)
	}

	// Public client rotation must be rejected clearly.
	pub, _, err := env.svc.CreateOAuthClient(ctx, env.human, service.CreateOAuthClientInput{
		Name:                    "Public PKCE",
		RedirectURIs:            []string{"http://127.0.0.1:43219/cb"},
		TokenEndpointAuthMethod: "none",
	})
	if err != nil {
		t.Fatalf("create public client: %v", err)
	}
	if _, _, err := env.svc.RotateOAuthClientSecret(ctx, env.human, pub.ID, true); err == nil {
		t.Fatalf("expected error rotating secret for public client")
	}

	// Revoked client rotation must fail.
	if err := env.svc.RevokeOAuthClient(ctx, env.human, client.ID); err != nil {
		t.Fatalf("revoke oauth client: %v", err)
	}
	if _, _, err := env.svc.RotateOAuthClientSecret(ctx, env.human, client.ID, true); err == nil {
		t.Fatalf("expected error rotating revoked client")
	}

	_ = json.Marshal
}
