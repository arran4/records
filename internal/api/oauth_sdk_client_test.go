//go:build mcp_go_client_oauth

package api_test

import (
	"context"
	"encoding/json"
	stdhtml "html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

func driveBrowserConsent(t *testing.T, serverURL, authURL, callbackURL string) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	hc := noRedirectClient(jar)

	resp, err := hc.Get(authURL)
	if err != nil {
		t.Fatalf("GET SDK authURL: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 to login, got %d", resp.StatusCode)
	}
	resp, err = hc.Get(serverURL + resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("GET login: %v", err)
	}
	loginBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	loginCSRF := stdhtml.UnescapeString(extractHiddenInput(t, string(loginBody), "csrf_token"))
	nextVal := stdhtml.UnescapeString(extractHiddenInput(t, string(loginBody), "next"))

	resp, err = hc.PostForm(serverURL+"/oauth/login", url.Values{
		"csrf_token": {loginCSRF},
		"next":       {nextVal},
		"email":      {"owner@example.test"},
		"password":   {"correct-horse-battery"},
	})
	if err != nil {
		t.Fatalf("POST login: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected 303 from login, got %d", resp.StatusCode)
	}

	resp, err = hc.Get(serverURL + resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("GET consent: %v", err)
	}
	consentBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 consent page, got %d: %s", resp.StatusCode, string(consentBody))
	}
	html := string(consentBody)
	csrf := stdhtml.UnescapeString(extractHiddenInput(t, html, "csrf_token"))
	clientID := stdhtml.UnescapeString(extractHiddenInput(t, html, "client_id"))
	redirectURI := stdhtml.UnescapeString(extractHiddenInput(t, html, "redirect_uri"))
	state := stdhtml.UnescapeString(extractHiddenInput(t, html, "state"))
	challenge := stdhtml.UnescapeString(extractHiddenInput(t, html, "code_challenge"))
	challengeMethod := stdhtml.UnescapeString(extractHiddenInput(t, html, "code_challenge_method"))
	resource := stdhtml.UnescapeString(extractHiddenInput(t, html, "resource"))

	form := url.Values{
		"csrf_token":            {csrf},
		"requested_scope":       {stdhtml.UnescapeString(extractHiddenInput(t, html, "requested_scope"))},
		"consent_proof":         {extractHiddenInput(t, html, "consent_proof")},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {challengeMethod},
		"resource":              {resource},
		"action":                {"approve"},
		"allow_uncategorized":   {"true"},
	}
	for _, sc := range strings.Fields(form.Get("requested_scope")) {
		if sc == domain.ScopeOfflineAccess {
			form.Set("offline_access", "true")
		} else {
			form.Add("scope", sc)
		}
	}
	resp, err = hc.PostForm(serverURL+"/oauth/authorize", form)
	if err != nil {
		t.Fatalf("POST consent: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 callback redirect, got %d", resp.StatusCode)
	}
	cbURL, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse callback URL: %v", err)
	}
	if errParam := cbURL.Query().Get("error"); errParam != "" {
		t.Fatalf("unexpected OAuth callback error: %s (%s)", errParam, cbURL.Query().Get("error_description"))
	}
	if cbURL.Scheme+"://"+cbURL.Host+cbURL.Path != callbackURL {
		t.Fatal("authorization did not redirect to the exact registered callback")
	}
	response, err := hc.Get(cbURL.String())
	if err != nil {
		t.Fatal("registered callback request failed")
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("callback status = %d", response.StatusCode)
	}
}

func TestOfficialMCPSDKOAuthClientMinimalDCREndToEnd(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", true)
	ctx := context.Background()

	// Seed one visible case so the independent client executes a real tool against real SQLite data.
	captured, err := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "SDK OAuth E2E synthetic receipt",
	})
	if err != nil {
		t.Fatalf("capture case: %v", err)
	}

	callbacks := make(chan *auth.AuthorizationResult, 1)
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		if req.Method != http.MethodGet || req.URL.Path != "/oauth/callback" || q.Get("code") == "" || q.Get("state") == "" {
			http.Error(w, "invalid authorization callback", http.StatusBadRequest)
			return
		}
		select {
		case callbacks <- &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state")}:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected authorization callback", http.StatusConflict)
		}
	}))
	defer callback.Close()
	callbackURL := callback.URL + "/oauth/callback"

	// Independent official MCP Go SDK OAuthHandler using minimal RFC 7591 DCR metadata
	// (client_name and token_endpoint_auth_method both intentionally omitted).
	oauthHandler, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{
			Metadata: &oauthex.ClientRegistrationMetadata{
				RedirectURIs: []string{callbackURL},
			},
		},
		AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			driveBrowserConsent(t, env.srv.URL, args.URL, callbackURL)
			select {
			case result := <-callbacks:
				return result, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewAuthorizationCodeHandler: %v", err)
	}

	mc := mcp.NewClient(&mcp.Implementation{Name: "official-sdk-oauth-client", Version: "1.0.0"}, nil)
	sess, err := mc.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:     env.srv.URL + "/mcp",
		OAuthHandler: oauthHandler,
	}, nil)
	if err != nil {
		t.Fatalf("SDK MCP connect via automatic OAuth DCR failed: %v", err)
	}
	defer sess.Close()
	t.Logf("Go SDK default negotiated MCP protocol %s", sess.InitializeResult().ProtocolVersion)

	tools, err := sess.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) == 0 {
		t.Fatalf("SDK ListTools failed: err=%v count=%d", err, len(tools.Tools))
	}

	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "records_list_ai_tasks", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("SDK records_list_ai_tasks failed: err=%v res=%+v", err, res)
	}
	var payload struct {
		Items []struct {
			Task struct {
				CaseID string `json:"case_id"`
			} `json:"task"`
		} `json:"items"`
	}
	_ = json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &payload)
	if len(payload.Items) != 1 || payload.Items[0].Task.CaseID != captured[0].ID {
		t.Fatalf("expected SDK tool call to return case %s, got %+v", captured[0].ID, payload.Items)
	}
}
