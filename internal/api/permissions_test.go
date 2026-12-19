package api_test

import (
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/service"
)

func TestOAuthStoryConsentNarrowing(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", false)
	ctx := t.Context()
	client, secret, err := env.svc.CreateOAuthClient(ctx, env.human, service.CreateOAuthClientInput{
		Name: "Finder", RedirectURIs: []string{"https://client.example.test/callback"},
		PermissionStories: []string{"find_records"}, Scopes: []string{domain.ScopeOfflineAccess},
		GroupAccessMode: "selected", AllowedGroupIDs: []string{env.groupA.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	hc := noRedirectClient(jar)
	resp, _ := doJSON(t, hc, http.MethodPost, env.srv.URL+"/api/v1/auth/login", "", "", "", map[string]string{"email": "owner@example.test", "password": "correct-horse-battery"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	verifier := strings.Repeat("Z", 43)
	consent := func(requested string) (url.Values, string) {
		t.Helper()
		q := url.Values{"client_id": {client.ID}, "redirect_uri": {client.RedirectURIs[0]}, "response_type": {"code"}, "state": {"story-consent"}, "code_challenge": {makePKCE(verifier)}, "code_challenge_method": {"S256"}, "resource": {env.publicURL + "/mcp"}, "scope": {requested}}
		resp, err := hc.Get(env.srv.URL + "/oauth/authorize?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("consent: %d", resp.StatusCode)
		}
		form := url.Values{"action": {"approve"}}
		for _, field := range []string{"csrf_token", "client_id", "redirect_uri", "response_type", "state", "code_challenge", "code_challenge_method", "resource", "requested_scope", "consent_proof"} {
			form.Set(field, html.UnescapeString(extractHiddenInput(t, string(body), field)))
		}
		return form, string(body)
	}
	post := func(form url.Values, want int) string {
		t.Helper()
		resp, err := hc.PostForm(env.srv.URL+"/oauth/authorize", form)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("consent submit: got %d want %d", resp.StatusCode, want)
		}
		if want != http.StatusFound {
			return ""
		}
		redirect, err := url.Parse(resp.Header.Get("Location"))
		if err != nil || redirect.Query().Get("code") == "" {
			t.Fatal("missing authorization code")
		}
		return redirect.Query().Get("code")
	}
	exchange := func(code string) map[string]any {
		t.Helper()
		status, body, _ := postTokenForm(t, env.srv.URL, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {client.RedirectURIs[0]}, "code_verifier": {verifier}}, client.ID, secret)
		if status != http.StatusOK {
			t.Fatalf("token exchange: %d", status)
		}
		return body
	}
	form, body := consent(domain.ScopeContextRead + " " + domain.ScopeCasesRead)
	if strings.Contains(body, `name="story" value="find_records"`) || strings.Contains(body, `name="offline_access"`) || strings.Contains(body, `value="all"`) {
		t.Fatal("consent rendered scopes or all-groups control beyond requested/client ceiling")
	}
	original := form.Get("requested_scope")
	form.Set("requested_scope", strings.Join(client.Scopes, " "))
	post(form, http.StatusForbidden)
	form.Set("requested_scope", original)
	form.Set("story", "find_records")
	form.Set("group_access_mode", "none")
	post(form, http.StatusBadRequest)
	form.Del("story")
	form.Set("scope", domain.ScopeCasesRead)
	form.Set("group_access_mode", "selected")
	post(form, http.StatusBadRequest)
	form.Set("group_id", env.groupB.ID)
	post(form, http.StatusBadRequest)
	form.Del("group_id")
	form.Set("group_access_mode", "none")
	form.Set("allow_uncategorized", "true")
	tokens := exchange(post(form, http.StatusFound))
	if tokens["refresh_token"] != nil || tokens["scope"] != domain.ScopeCasesRead {
		t.Fatal("narrowed consent unexpectedly granted persistence or additional scopes")
	}
	privateActor, err := env.svc.AuthenticateOAuthAccessToken(ctx, tokens["access_token"].(string), env.publicURL)
	if err != nil || privateActor.CanAccessGroup(env.groupA.ID) || !privateActor.CanAccessUncategorized() {
		t.Fatalf("private-only OAuth grant widened: %v", err)
	}
	grants, err := env.svc.ListOAuthGrants(ctx, env.human)
	if err != nil || len(grants) != 1 || grants[0].GroupAccessMode != "none" {
		t.Fatalf("persisted private grant: %v", err)
	}
	firstGrant := grants[0]

	form, body = consent(strings.Join(client.Scopes, " "))
	if !strings.Contains(body, `name="story" value="find_records"`) || !strings.Contains(body, `name="offline_access"`) {
		t.Fatal("consent did not expose permitted story and independent persistence")
	}
	form.Set("story", "find_records")
	form.Set("offline_access", "true")
	form.Set("group_access_mode", "selected")
	form.Set("group_id", env.groupA.ID)
	tokens = exchange(post(form, http.StatusFound))
	if tokens["refresh_token"] == nil {
		t.Fatal("explicit offline access did not issue refresh token")
	}
	actor, err := env.svc.AuthenticateOAuthAccessToken(ctx, tokens["access_token"].(string), env.publicURL)
	if err != nil || !actor.CanAccessGroup(env.groupA.ID) || actor.CanAccessGroup(env.groupB.ID) || actor.CanAccessUncategorized() || actor.HasScope(domain.ScopeHumanApprove) || actor.HasScope(domain.ScopeVendorsWrite) {
		t.Fatalf("story grant exceeded ceiling: %v", err)
	}
	grants, err = env.svc.ListOAuthGrants(ctx, env.human)
	if err != nil || !slices.ContainsFunc(grants, func(g domain.OAuthGrant) bool {
		return g.ID == firstGrant.ID && g.GroupAccessMode == "none" && slices.Equal(g.Scopes, firstGrant.Scopes)
	}) {
		t.Fatal("creating another story grant changed an existing grant")
	}
}
