package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strings"
	"sync"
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
	if rotTok.ID != origTok.ID || rotTok.Name != origTok.Name || !slices.Equal(rotTok.Scopes, origTok.Scopes) || rotTok.AllowUncategorized != false || len(rotTok.AllowedGroupIDs) != 1 || rotTok.AllowedGroupIDs[0] != env.groupA.ID {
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
		t.Fatalf("exchange failed: %d", st)
	}
	at1 := tokResp["access_token"].(string)
	rt1 := tokResp["refresh_token"].(string)
	pendingCode, _, _, _ := env.runLoginAndAuthorize(t, client.ID, cb, verifier, "pending", scope, env.publicURL+"/mcp", true, []string{env.groupA.ID}, false)

	// Cross-account rotation rejected.
	if _, _, err := env.svc.RotateOAuthClientSecret(ctx, otherHuman, client.ID, true); err == nil {
		t.Fatalf("other user must not rotate owner's OAuth client secret")
	}

	// Rotate with revokeGrants=true keeps client_id & ceilings, invalidates old secret AND old grant/access token.
	rotClient, secret2, err := env.svc.RotateOAuthClientSecret(ctx, env.human, client.ID, true)
	if err != nil {
		t.Fatalf("rotate oauth client secret: %v", err)
	}
	if rotClient.ID != client.ID || secret2 == secret1 || rotClient.AllowUncategorized != false || rotClient.Name != client.Name || !slices.Equal(rotClient.Scopes, client.Scopes) || !slices.Equal(rotClient.AllowedGroupIDs, client.AllowedGroupIDs) || !slices.Equal(rotClient.RedirectURIs, client.RedirectURIs) {
		t.Fatalf("unexpected rotated client: %+v", rotClient)
	}
	if _, err := env.svc.AuthenticateOAuthAccessToken(ctx, at1, env.publicURL); err == nil {
		t.Fatalf("existing access token must be revoked when revoke_grants=true")
	}
	// Neither an unexchanged pre-rotation code nor an old refresh grant may survive a default rotation.
	st, _, _ = postTokenForm(t, env.srv.URL, url.Values{
		"grant_type": {"authorization_code"}, "code": {pendingCode}, "redirect_uri": {cb}, "code_verifier": {verifier},
	}, client.ID, secret2)
	if st != http.StatusBadRequest {
		t.Fatalf("pending code survived default rotation: %d", st)
	}
	st, _, _ = postTokenForm(t, env.srv.URL, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt1}}, client.ID, secret2)
	if st != http.StatusBadRequest {
		t.Fatalf("refresh grant survived default rotation: %d", st)
	}
	// New grant using old secret fails 401; new secret works.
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
		t.Fatalf("expected 200 with rotated client secret, got %d", st)
	}
	at2 := tok2["access_token"].(string)

	// Rotate with revokeGrants=false keeps existing access token active while swapping client secret.
	secret3Client, secret3, err := env.svc.RotateOAuthClientSecret(ctx, env.human, client.ID, false)
	if err != nil || secret3 == secret2 || secret3Client.ID != client.ID {
		t.Fatalf("rotate with revokeGrants=false failed: %v", err)
	}
	if _, err := env.svc.AuthenticateOAuthAccessToken(ctx, at2, env.publicURL); err != nil {
		t.Fatalf("expected existing access token to remain valid when revoke_grants=false: %v", err)
	}

	rt2 := tok2["refresh_token"].(string)
	refreshForm := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt2}}
	if st, _, _ := postTokenForm(t, env.srv.URL, refreshForm, client.ID, secret2); st != http.StatusUnauthorized {
		t.Fatalf("old secret must not authenticate refresh: %d", st)
	}
	if st, _, _ := postTokenForm(t, env.srv.URL, refreshForm, client.ID, secret3); st != http.StatusOK {
		t.Fatalf("new secret must authenticate preserved refresh grant: %d", st)
	}
	var count int
	if err := env.db.QueryRowContext(ctx, `SELECT count(*) FROM credential_rotations WHERE credential_id = ? AND actor_account_id = ?`, client.ID, env.human.AccountID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("expected two safe rotation events, got %d: %v", count, err)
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

}

func TestRotateCredentialsHTTPAndConcurrentRevocation(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", true)
	ctx := t.Context()
	base := env.srv.URL + "/api/v1"
	jar, _ := cookiejar.New(nil)
	human := &http.Client{Jar: jar}
	resp, login := doJSON(t, human, http.MethodPost, base+"/auth/login", "", "", "", map[string]string{"email": "owner@example.test", "password": "correct-horse-battery"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	csrf := login["csrf_token"].(string)
	raw, tok, err := env.svc.CreateAgentToken(ctx, env.human, service.CreateAgentTokenInput{Name: "HTTP rotation"})
	if err != nil {
		t.Fatal(err)
	}
	// A failure to persist rotation history must roll back the replacement secret.
	if _, err := env.db.ExecContext(ctx, `CREATE TRIGGER reject_rotation BEFORE INSERT ON credential_rotations BEGIN SELECT RAISE(ABORT, 'test audit failure'); END`); err != nil {
		t.Fatal(err)
	}
	if issued, _, err := env.svc.RotateAgentToken(ctx, env.human, tok.ID); err == nil || issued != "" {
		t.Fatal("failed rotation returned a replacement secret")
	}
	if _, err := env.svc.AuthenticateBearerToken(ctx, raw); err != nil {
		t.Fatal("failed rotation invalidated old token")
	}
	if _, err := env.db.ExecContext(ctx, `DROP TRIGGER reject_rotation`); err != nil {
		t.Fatal(err)
	}
	path := base + "/tokens/" + tok.ID + "/rotate"
	if resp, _ := doJSON(t, human, http.MethodPost, path, "", "", "", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("rotation without CSRF: %d", resp.StatusCode)
	}
	if resp, _ := doJSON(t, &http.Client{}, http.MethodPost, path, "", raw, "", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("agent rotation: %d", resp.StatusCode)
	}
	resp, rotated := doJSON(t, human, http.MethodPost, path, csrf, "", "", nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("rotation response: %d", resp.StatusCode)
	}
	secret := rotated["token"].(string)
	if secret == raw || rotated["agent_token"].(map[string]any)["id"] != tok.ID {
		t.Fatal("rotation changed credential identity or reused secret")
	}
	_, listed := doJSON(t, human, http.MethodGet, base+"/tokens", "", "", "", nil)
	encoded, _ := json.Marshal(listed)
	if strings.Contains(string(encoded), secret) || strings.Contains(string(encoded), raw) {
		t.Fatal("credential list leaked a token")
	}
	client, priorSecret, err := env.svc.CreateOAuthClient(ctx, env.human, service.CreateOAuthClientInput{Name: "HTTP OAuth", RedirectURIs: []string{"https://client.example.test/cb"}})
	if err != nil {
		t.Fatal(err)
	}
	resp, oauthRotated := doJSON(t, human, http.MethodPost, base+"/oauth/clients/"+client.ID+"/rotate-secret", csrf, "", "", map[string]any{})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" || oauthRotated["grants_revoked"] != true {
		t.Fatalf("OAuth rotation response: %d", resp.StatusCode)
	}
	newSecret := oauthRotated["client_secret"].(string)
	if newSecret == priorSecret || oauthRotated["client"].(map[string]any)["id"] != client.ID {
		t.Fatal("OAuth rotation changed identity or reused secret")
	}
	_, listed = doJSON(t, human, http.MethodGet, base+"/oauth/clients", "", "", "", nil)
	encoded, _ = json.Marshal(listed)
	if strings.Contains(string(encoded), newSecret) || strings.Contains(string(encoded), priorSecret) {
		t.Fatal("OAuth client list leaked a secret")
	}

	// Concurrent rotation and revocation cannot reactivate a revoked credential.
	var wg sync.WaitGroup
	var concurrentSecret string
	var revokeErr error
	wg.Add(2)
	go func() { defer wg.Done(); concurrentSecret, _, _ = env.svc.RotateAgentToken(ctx, env.human, tok.ID) }()
	go func() { defer wg.Done(); revokeErr = env.svc.RevokeAgentToken(ctx, env.human, tok.ID) }()
	wg.Wait()
	if revokeErr != nil {
		t.Fatal(revokeErr)
	}
	for _, candidate := range []string{raw, secret, concurrentSecret} {
		if _, err := env.svc.AuthenticateBearerToken(ctx, candidate); err == nil {
			t.Fatal("revoked token authenticated")
		}
	}
	wg.Add(2)
	var concurrentClientSecret string
	go func() {
		defer wg.Done()
		_, concurrentClientSecret, _ = env.svc.RotateOAuthClientSecret(ctx, env.human, client.ID, true)
	}()
	go func() { defer wg.Done(); revokeErr = env.svc.RevokeOAuthClient(ctx, env.human, client.ID) }()
	wg.Wait()
	if revokeErr != nil {
		t.Fatal(revokeErr)
	}
	for _, candidate := range []string{priorSecret, newSecret, concurrentClientSecret} {
		_, err := env.svc.ExchangeOAuthAuthorizationCode(ctx, service.ExchangeOAuthCodeInput{Code: "synthetic-invalid-code", ClientID: client.ID, ClientSecret: candidate, UsedBasic: true, CodeVerifier: strings.Repeat("X", 43)})
		if !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("revoked client did not reject authentication: %v", err)
		}
	}
}
