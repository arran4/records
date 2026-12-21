package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	stdhtml "html"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/arran4/records/internal/storage"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var wwwAuthResourceMetadataRe = regexp.MustCompile(`resource_metadata="([^"]+)"`)

type jsonRPCResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func parseWWWAuthenticateResourceMetadata(t *testing.T, hdr string) string {
	t.Helper()
	m := wwwAuthResourceMetadataRe.FindStringSubmatch(hdr)
	if len(m) != 2 || m[1] == "" {
		t.Fatalf("missing resource_metadata in WWW-Authenticate header: %q", hdr)
	}
	return m[1]
}

func postMCPJSONRPCWithHeaders(t *testing.T, mcpURL, bearer, sessionID, protoVersion, contentType, accept, payload string) (int, string, jsonRPCResp) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, mcpURL, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	if protoVersion != "" {
		req.Header.Set("MCP-Protocol-Version", protoVersion)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("MCP POST failed: %v", err)
	}
	defer resp.Body.Close()

	var msg jsonRPCResp
	ct := resp.Header.Get("Content-Type")
	if resp.StatusCode == http.StatusOK {
		if strings.HasPrefix(ct, "text/event-stream") {
			sc := bufio.NewScanner(io.LimitReader(resp.Body, 4<<20))
			sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
			for sc.Scan() {
				line, ok := strings.CutPrefix(sc.Text(), "data:")
				if !ok || strings.TrimSpace(line) == "" {
					continue
				}
				if err := json.Unmarshal([]byte(line), &msg); err != nil {
					t.Fatalf("decode SSE JSON-RPC: %v", err)
				}
				break
			}
			if err := sc.Err(); err != nil {
				t.Fatalf("scan SSE: %v", err)
			}
		} else if strings.HasPrefix(ct, "application/json") {
			if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
				t.Fatalf("decode JSON-RPC: %v", err)
			}
		}
	}
	return resp.StatusCode, resp.Header.Get("Mcp-Session-Id"), msg
}

func postMCPJSONRPC(t *testing.T, mcpURL, bearer, sessionID, protoVersion, payload string) (int, string, jsonRPCResp) {
	t.Helper()
	return postMCPJSONRPCWithHeaders(t, mcpURL, bearer, sessionID, protoVersion, "application/json; charset=utf-8", "application/json; charset=utf-8, text/event-stream; q=0.9", payload)
}

func mcpInitialize(t *testing.T, mcpURL, bearer string) string {
	t.Helper()
	status, sid, msg := postMCPJSONRPC(t, mcpURL, bearer, "", "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"hosted-sim-client","version":"1.0.0"}}}`)
	if status != http.StatusOK || msg.Error != nil {
		t.Fatalf("initialize failed: status=%d err=%+v", status, msg.Error)
	}
	var initRes struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name  string `json:"name"`
			Title string `json:"title"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(msg.Result, &initRes); err != nil {
		t.Fatalf("decode initialize result: %v", err)
	}
	if initRes.ProtocolVersion != "2025-11-25" {
		t.Fatalf("protocolVersion=%q, want 2025-11-25", initRes.ProtocolVersion)
	}
	if initRes.ServerInfo.Name != "records" || initRes.ServerInfo.Title != "Records" {
		t.Fatalf("unexpected serverInfo: %+v", initRes.ServerInfo)
	}

	// Send notifications/initialized -> expects 202 Accepted.
	nStatus, _, _ := postMCPJSONRPC(t, mcpURL, bearer, sid, "2025-11-25", `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if nStatus != http.StatusAccepted {
		t.Fatalf("notifications/initialized status=%d, want 202", nStatus)
	}
	return sid
}

func mcpCallTool(t *testing.T, mcpURL, bearer, sid, name string, args map[string]any) (string, bool) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, msg := postMCPJSONRPC(t, mcpURL, bearer, sid, "2025-11-25", string(body))
	if status != http.StatusOK || msg.Error != nil {
		t.Fatalf("tools/call %s HTTP/RPC failed: status=%d err=%+v", name, status, msg.Error)
	}
	var toolRes struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(msg.Result, &toolRes); err != nil {
		t.Fatalf("decode tools/call %s result: %v", name, err)
	}
	if len(toolRes.Content) == 0 {
		return "", toolRes.IsError
	}
	return toolRes.Content[0].Text, toolRes.IsError
}

type simConsentOptions struct {
	Stories           []string
	Scopes            []string
	GroupAccessMode   string
	GroupIDs          []string
	AllowUncat        bool
	OfflineAccess     bool
	Approve           bool
	OmitScopeParam    bool
	OmitResourceParam bool
}

func simDriveBrowserConsent(t *testing.T, authEndpoint, serverURL, clientID, redirectURI, verifier, state, resource string, opts simConsentOptions) (code, gotState, gotErr string) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	hc := noRedirectClient(jar)

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", makePKCE(verifier))
	q.Set("code_challenge_method", "S256")
	if !opts.OmitScopeParam && len(opts.Scopes) > 0 {
		q.Set("scope", strings.Join(opts.Scopes, " "))
	}
	if !opts.OmitResourceParam && resource != "" {
		q.Set("resource", resource)
	}

	resp, err := hc.Get(authEndpoint + "?" + q.Encode())
	if err != nil {
		t.Fatalf("GET authorize: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 to login, got %d", resp.StatusCode)
	}
	loginLoc := resp.Header.Get("Location")
	if strings.HasPrefix(loginLoc, "/") {
		loginLoc = serverURL + loginLoc
	}

	resp, err = hc.Get(loginLoc)
	if err != nil {
		t.Fatalf("GET login: %v", err)
	}
	loginBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET login status=%d", resp.StatusCode)
	}

	resp, err = hc.PostForm(serverURL+"/oauth/login", url.Values{
		"csrf_token": {stdhtml.UnescapeString(extractHiddenInput(t, string(loginBody), "csrf_token"))},
		"next":       {stdhtml.UnescapeString(extractHiddenInput(t, string(loginBody), "next"))},
		"email":      {"owner@example.test"},
		"password":   {"correct-horse-battery"},
	})
	if err != nil {
		t.Fatalf("POST login: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST login status=%d, want 303", resp.StatusCode)
	}

	consentLoc := resp.Header.Get("Location")
	if strings.HasPrefix(consentLoc, "/") {
		consentLoc = serverURL + consentLoc
	}
	resp, err = hc.Get(consentLoc)
	if err != nil {
		t.Fatalf("GET consent: %v", err)
	}
	consentBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET consent status=%d body=%s", resp.StatusCode, string(consentBody))
	}
	page := string(consentBody)
	if strings.Contains(page, `value="human:approve"`) {
		t.Fatal("consent page must never expose human:approve")
	}

	form := url.Values{}
	for _, f := range []string{"csrf_token", "client_id", "redirect_uri", "response_type", "state", "code_challenge", "code_challenge_method", "resource", "requested_scope", "consent_proof"} {
		form.Set(f, stdhtml.UnescapeString(extractHiddenInput(t, page, f)))
	}
	if opts.Approve {
		form.Set("action", "approve")
	} else {
		form.Set("action", "deny")
	}
	for _, st := range opts.Stories {
		form.Add("story", st)
	}
	if len(opts.Stories) == 0 {
		for _, sc := range opts.Scopes {
			if sc != domain.ScopeOfflineAccess {
				form.Add("scope", sc)
			}
		}
	}
	if opts.OfflineAccess {
		form.Set("offline_access", "true")
	}
	if opts.AllowUncat {
		form.Set("allow_uncategorized", "true")
	}
	if opts.GroupAccessMode != "" {
		form.Set("group_access_mode", opts.GroupAccessMode)
	}
	for _, gid := range opts.GroupIDs {
		form.Add("group_id", gid)
	}

	resp, err = hc.PostForm(serverURL+"/oauth/authorize", form)
	if err != nil {
		t.Fatalf("POST consent: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("POST consent status=%d, want 302", resp.StatusCode)
	}
	cbURL, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse callback location: %v", err)
	}
	if cbURL.Scheme+"://"+cbURL.Host+cbURL.Path != redirectURI {
		t.Fatalf("callback mismatch: got %q want %q", cbURL.Scheme+"://"+cbURL.Host+cbURL.Path, redirectURI)
	}
	return cbURL.Query().Get("code"), cbURL.Query().Get("state"), cbURL.Query().Get("error")
}

func simExchangeTokenQueryResource(t *testing.T, tokenEndpoint, mcpURL, clientID, clientSecret, authMethod, redirectURI, code, verifier string) map[string]any {
	t.Helper()
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	}
	if authMethod == "none" {
		form.Set("client_id", clientID)
	} else if authMethod == "client_secret_post" {
		form.Set("client_id", clientID)
		form.Set("client_secret", clientSecret)
	}
	req, err := http.NewRequest(http.MethodPost, tokenEndpoint+"?resource="+url.QueryEscape(mcpURL), strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if authMethod == "client_secret_basic" {
		req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(clientSecret))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("token exchange: %v", err)
	}
	defer resp.Body.Close()
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("token exchange failed: status=%d body=%v", resp.StatusCode, body)
	}
	return body
}

// TestHostedClientSimulationURLOnlyFullSequence simulates a hosted MCP client
// (such as Gemini Connected Apps) starting from ONLY the MCP URL with no client
// credentials, no bearer token, and no browser session.
func TestHostedClientSimulationURLOnlyFullSequence(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", true)
	ctx := context.Background()
	mcpURL := env.srv.URL + "/mcp"

	// Seed synthetic records across visibility boundaries.
	cGroupA, err := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: env.groupA.ID},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Synthetic receipt in Household",
		Files: []records.CaptureFileInput{
			{Filename: "receipt.txt", DeclaredMime: "text/plain", Reader: strings.NewReader("Synthetic Hardware $42.00"), Source: "upload"},
		},
	})
	if err != nil {
		t.Fatalf("capture cGroupA: %v", err)
	}
	cGroupB, _ := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: env.groupB.ID},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Restricted Work receipt",
	})
	cHumanOnly, _ := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: env.groupA.ID},
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Private human_only record",
	})
	cHumanFirst, _ := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: env.groupA.ID},
		ProcessingMode: domain.ModeHumanFirst,
		CaptureNote:    "Unreleased human_first record",
	})

	// 1. Unauthenticated HEAD /mcp and POST /mcp probes -> 401 with RFC 9728 challenge.
	headResp, err := http.Head(mcpURL)
	if err != nil {
		t.Fatalf("HEAD /mcp: %v", err)
	}
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("HEAD /mcp status=%d, want 401", headResp.StatusCode)
	}
	prmURL := parseWWWAuthenticateResourceMetadata(t, headResp.Header.Get("WWW-Authenticate"))

	postStatus, _, _ := postMCPJSONRPC(t, mcpURL, "", "", "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"probe","version":"1"}}}`)
	if postStatus != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /mcp status=%d, want 401", postStatus)
	}

	// 2. Follow exact resource_metadata URL -> PRM -> AS metadata.
	prmResp, err := http.Get(prmURL)
	if err != nil {
		t.Fatalf("GET PRM: %v", err)
	}
	var prm struct {
		Resource             string   `json:"resource"`
		ResourceName         string   `json:"resource_name"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	_ = json.NewDecoder(prmResp.Body).Decode(&prm)
	_ = prmResp.Body.Close()
	if prmResp.StatusCode != http.StatusOK || prm.Resource != mcpURL || prm.ResourceName != "Records" || len(prm.AuthorizationServers) == 0 {
		t.Fatalf("unexpected PRM: status=%d %+v", prmResp.StatusCode, prm)
	}

	asResp, err := http.Get(strings.TrimRight(prm.AuthorizationServers[0], "/") + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatalf("GET AS metadata: %v", err)
	}
	var asMeta struct {
		Issuer                string `json:"issuer"`
		AuthorizationEndpoint string `json:"authorization_endpoint"`
		TokenEndpoint         string `json:"token_endpoint"`
		RevocationEndpoint    string `json:"revocation_endpoint"`
		RegistrationEndpoint  string `json:"registration_endpoint"`
	}
	_ = json.NewDecoder(asResp.Body).Decode(&asMeta)
	_ = asResp.Body.Close()
	if asResp.StatusCode != http.StatusOK || asMeta.RegistrationEndpoint == "" {
		t.Fatalf("unexpected AS metadata: status=%d %+v", asResp.StatusCode, asMeta)
	}

	// 3. Dynamic registration with 6 distinct fictional HTTPS callbacks (public "none").
	callbacks := []string{
		"https://oauth-redirect.example.test/r/app-01",
		"https://oauth-redirect.example.test/r/app-02",
		"https://oauth-redirect.example.test/r/app-03",
		"https://oauth-redirect.example.test/r/app-04",
		"https://oauth-redirect.example.test/r/app-05",
		"https://oauth-redirect.example.test/r/app-06",
	}
	regBody, _ := json.Marshal(map[string]any{
		"client_name":                "Google",
		"redirect_uris":              callbacks,
		"token_endpoint_auth_method": "none",
	})
	regResp, err := http.Post(asMeta.RegistrationEndpoint, "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatalf("POST DCR: %v", err)
	}
	var reg struct {
		ClientID                string   `json:"client_id"`
		ClientSecret            string   `json:"client_secret"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	_ = json.NewDecoder(regResp.Body).Decode(&reg)
	_ = regResp.Body.Close()
	if regResp.StatusCode != http.StatusCreated || len(reg.RedirectURIs) != 6 || reg.ClientSecret != "" {
		t.Fatalf("DCR failed: status=%d %+v", regResp.StatusCode, reg)
	}

	// Registration alone grants zero data access.
	if st, _, _ := postMCPJSONRPC(t, mcpURL, reg.ClientID, "", "", `{}`); st != http.StatusUnauthorized {
		t.Fatalf("client_id alone must not access /mcp, got %d", st)
	}

	// Repeated dynamic client registration with identical client_name and redirect_uris
	// receives a distinct client_id with independent credentials.
	reg2Resp, err := http.Post(asMeta.RegistrationEndpoint, "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatalf("POST duplicate DCR: %v", err)
	}
	var reg2 struct {
		ClientID string `json:"client_id"`
	}
	_ = json.NewDecoder(reg2Resp.Body).Decode(&reg2)
	_ = reg2Resp.Body.Close()
	if reg2Resp.StatusCode != http.StatusCreated || reg2.ClientID == "" || reg2.ClientID == reg.ClientID {
		t.Fatalf("expected distinct client_id for repeated DCR: status=%d id1=%q id2=%q", reg2Resp.StatusCode, reg.ClientID, reg2.ClientID)
	}

	// 4. Subtests for explicit client_secret_basic, client_secret_post, and omitted optional fields.
	for _, tc := range []struct {
		name           string
		payload        map[string]any
		wantAuthMethod string
		wantSecret     bool
	}{
		{"explicit_basic", map[string]any{"client_name": "BasicSim", "redirect_uris": callbacks, "token_endpoint_auth_method": "client_secret_basic"}, "client_secret_basic", true},
		{"explicit_post", map[string]any{"client_name": "PostSim", "redirect_uris": callbacks, "token_endpoint_auth_method": "client_secret_post"}, "client_secret_post", true},
		{"omitted_optional_fields", map[string]any{"redirect_uris": callbacks}, "client_secret_basic", true},
	} {
		t.Run("dcr_"+tc.name, func(t *testing.T) {
			b, _ := json.Marshal(tc.payload)
			r, err := http.Post(asMeta.RegistrationEndpoint, "application/json", bytes.NewReader(b))
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			_ = json.NewDecoder(r.Body).Decode(&got)
			_ = r.Body.Close()
			if r.StatusCode != http.StatusCreated {
				t.Fatalf("status=%d body=%v", r.StatusCode, got)
			}
			if got["token_endpoint_auth_method"] != tc.wantAuthMethod {
				t.Fatalf("auth_method=%v want=%s", got["token_endpoint_auth_method"], tc.wantAuthMethod)
			}
			hasSecret := got["client_secret"] != nil && got["client_secret"].(string) != ""
			if hasSecret != tc.wantSecret {
				t.Fatalf("hasSecret=%v want=%v", hasSecret, tc.wantSecret)
			}
		})
	}

	// 5-7. Browser login + consent with long URL-encoded state, omitted scope, exact callback #4.
	longState := "state=" + strings.Repeat("a+b/c&d?e%20f_", 20) + "end"
	chosenCB := callbacks[3]
	verifier := "hosted-sim-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	code, gotState, gotErr := simDriveBrowserConsent(t, asMeta.AuthorizationEndpoint, env.srv.URL, reg.ClientID, chosenCB, verifier, longState, mcpURL, simConsentOptions{
		Stories:         []string{"upload_receipts", "process_inbox"},
		GroupAccessMode: "selected",
		GroupIDs:        []string{env.groupA.ID},
		AllowUncat:      true,
		OfflineAccess:   true,
		Approve:         true,
		OmitScopeParam:  true,
	})
	if gotErr != "" || code == "" {
		t.Fatalf("consent failed: code=%q err=%q", code, gotErr)
	}
	if gotState != longState {
		t.Fatalf("state did not round-trip verbatim: got len=%d want len=%d", len(gotState), len(longState))
	}

	// 8. PKCE token exchange with query-only ?resource=<mcpURL>.
	tok := simExchangeTokenQueryResource(t, asMeta.TokenEndpoint, mcpURL, reg.ClientID, "", "none", chosenCB, code, verifier)
	accessTok := tok["access_token"].(string)
	refreshTok := tok["refresh_token"].(string)
	if strings.Contains(tok["scope"].(string), domain.ScopeHumanApprove) {
		t.Fatal("OAuth grant must never include human:approve")
	}

	// 9-10. Authenticated MCP 2025-11-25 initialize + notifications/initialized.
	sid := mcpInitialize(t, mcpURL, accessTok)

	// 11. tools/list.
	lStatus, _, lMsg := postMCPJSONRPC(t, mcpURL, accessTok, sid, "2025-11-25", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	if lStatus != http.StatusOK || lMsg.Error != nil {
		t.Fatalf("tools/list failed: status=%d err=%+v", lStatus, lMsg.Error)
	}
	var toolList struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(lMsg.Result, &toolList)
	if len(toolList.Tools) == 0 {
		t.Fatal("expected non-empty tools/list")
	}

	// 12. Real tool calls against seeded records + privacy isolation.
	ctxText, isErr := mcpCallTool(t, mcpURL, accessTok, sid, "records_get_context", map[string]any{})
	if isErr || !strings.Contains(ctxText, "Household") || strings.Contains(ctxText, "Work") {
		t.Fatalf("unexpected records_get_context visibility: isErr=%v text=%s", isErr, ctxText)
	}

	tasksText, isErr := mcpCallTool(t, mcpURL, accessTok, sid, "records_list_ai_tasks", map[string]any{})
	if isErr {
		t.Fatalf("records_list_ai_tasks error: %s", tasksText)
	}
	var tasksPayload struct {
		Items []struct {
			Task struct {
				ID             string `json:"id"`
				CaseID         string `json:"case_id"`
				BaseRevisionID string `json:"base_revision_id"`
			} `json:"task"`
		} `json:"items"`
	}
	_ = json.Unmarshal([]byte(tasksText), &tasksPayload)
	if len(tasksPayload.Items) != 1 || tasksPayload.Items[0].Task.CaseID != cGroupA[0].ID {
		t.Fatalf("expected only cGroupA task, got %s", tasksText)
	}

	for _, hiddenID := range []string{cGroupB[0].ID, cHumanOnly[0].ID, cHumanFirst[0].ID} {
		if _, gErr := mcpCallTool(t, mcpURL, accessTok, sid, "records_get_case", map[string]any{"case_id": hiddenID}); !gErr {
			t.Fatalf("expected records_get_case error for hidden case %s", hiddenID)
		}
	}

	task := tasksPayload.Items[0].Task
	claimText, isErr := mcpCallTool(t, mcpURL, accessTok, sid, "records_claim_ai_task", map[string]any{
		"task_id":          task.ID,
		"base_revision_id": task.BaseRevisionID,
	})
	if isErr {
		t.Fatalf("claim failed: %s", claimText)
	}
	var claimPayload struct {
		Task struct {
			LeaseID string `json:"lease_id"`
		} `json:"task"`
		Case struct {
			RevisionID string `json:"revision_id"`
		} `json:"case"`
	}
	_ = json.Unmarshal([]byte(claimText), &claimPayload)

	propText, isErr := mcpCallTool(t, mcpURL, accessTok, sid, "records_submit_proposal", map[string]any{
		"case_id":          cGroupA[0].ID,
		"base_revision_id": claimPayload.Case.RevisionID,
		"lease_id":         claimPayload.Task.LeaseID,
		"model":            "hosted-sim",
		"facts": map[string]any{
			"document_kind":  "receipt",
			"vendor_name":    "Synthetic Hardware",
			"record_date":    "2026-12-21",
			"payment_status": "paid",
			"currency":       "AUD",
			"total_minor":    4200,
		},
	})
	if isErr {
		t.Fatalf("submit proposal failed: %s", propText)
	}
	// Verify persisted proposal in SQLite and NOT auto-approved.
	persisted, err := env.svc.GetCase(ctx, env.human, cGroupA[0].ID)
	if err != nil {
		t.Fatalf("reload case: %v", err)
	}
	if !persisted.HasPendingProposal || !persisted.HasAIProposal || persisted.ApprovedRevisionID != "" {
		t.Fatalf("unexpected persisted state after proposal: pending=%v hasAI=%v approved=%q", persisted.HasPendingProposal, persisted.HasAIProposal, persisted.ApprovedRevisionID)
	}

	// 13. Repeated initialize + two parallel concurrent MCP sessions + unauthenticated DELETE /mcp (401).
	var wg sync.WaitGroup
	errs := make(chan string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			pSid := mcpInitialize(t, mcpURL, accessTok)
			txt, failed := mcpCallTool(t, mcpURL, accessTok, pSid, "records_get_context", map[string]any{})
			if failed || !strings.Contains(txt, "Household") {
				errs <- txt
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("parallel session failed: %s", e)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, mcpURL, nil)
	delReq.Header.Set("Mcp-Session-Id", sid)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated DELETE /mcp status=%d, want 401", delResp.StatusCode)
	}
	// Subsequent fresh turn still succeeds.
	afterDelSid := mcpInitialize(t, mcpURL, accessTok)
	if _, failed := mcpCallTool(t, mcpURL, accessTok, afterDelSid, "records_get_context", map[string]any{}); failed {
		t.Fatal("fresh turn after unauthenticated DELETE failed")
	}

	// 14. Refresh with query-only ?resource=, verify new token, revoke, verify 401, reconnect.
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshTok},
		"client_id":     {reg.ClientID},
	}
	refReq, _ := http.NewRequest(http.MethodPost, asMeta.TokenEndpoint+"?resource="+url.QueryEscape(mcpURL), strings.NewReader(refForm.Encode()))
	refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refResp, err := http.DefaultClient.Do(refReq)
	if err != nil {
		t.Fatal(err)
	}
	var refTok map[string]any
	_ = json.NewDecoder(refResp.Body).Decode(&refTok)
	_ = refResp.Body.Close()
	if refResp.StatusCode != http.StatusOK {
		t.Fatalf("refresh failed: %d %v", refResp.StatusCode, refTok)
	}
	refAT := refTok["access_token"].(string)
	refSid := mcpInitialize(t, mcpURL, refAT)
	if _, failed := mcpCallTool(t, mcpURL, refAT, refSid, "records_get_context", map[string]any{}); failed {
		t.Fatal("MCP call with refreshed token failed")
	}

	revForm := url.Values{"token": {refTok["refresh_token"].(string)}, "client_id": {reg.ClientID}}
	revReq, _ := http.NewRequest(http.MethodPost, asMeta.RevocationEndpoint, strings.NewReader(revForm.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revResp, err := http.DefaultClient.Do(revReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = revResp.Body.Close()
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("revoke failed: %d", revResp.StatusCode)
	}
	if st, _, _ := postMCPJSONRPC(t, mcpURL, refAT, "", "", `{}`); st != http.StatusUnauthorized {
		t.Fatalf("revoked token must return 401, got %d", st)
	}

	// Reconnect cleanly via fresh consent.
	reCode, _, reErr := simDriveBrowserConsent(t, asMeta.AuthorizationEndpoint, env.srv.URL, reg.ClientID, callbacks[0], verifier, "reconnect-state", mcpURL, simConsentOptions{
		Stories:         []string{"find_records"},
		GroupAccessMode: "selected",
		GroupIDs:        []string{env.groupA.ID},
		Approve:         true,
	})
	if reErr != "" || reCode == "" {
		t.Fatalf("reconnect consent failed: code=%q err=%q", reCode, reErr)
	}
	reTok := simExchangeTokenQueryResource(t, asMeta.TokenEndpoint, mcpURL, reg.ClientID, "", "none", callbacks[0], reCode, verifier)
	reSid := mcpInitialize(t, mcpURL, reTok["access_token"].(string))
	if _, failed := mcpCallTool(t, mcpURL, reTok["access_token"].(string), reSid, "records_get_context", map[string]any{}); failed {
		t.Fatal("MCP call after reconnect failed")
	}
}

func TestHostedClientSimulationManualPreRegistered(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", false)
	ctx := context.Background()
	mcpURL := env.srv.URL + "/mcp"
	attBytes := []byte("Synthetic receipt exact bytes\r\nline 2\n")
	cA, err := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: env.groupA.ID},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Manual OAuth attachment test",
		Files: []records.CaptureFileInput{
			{Filename: "note.txt", DeclaredMime: "text/plain", Reader: bytes.NewReader(attBytes), Source: "upload"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	cb := "https://oauth-redirect.example.test/r/manual-client"
	for _, method := range []string{"client_secret_basic", "client_secret_post", "none"} {
		t.Run(method, func(t *testing.T) {
			client, secret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
				Name:                    "Manual " + method,
				RedirectURIs:            []string{cb},
				TokenEndpointAuthMethod: method,
				AllowedGroupIDs:         []string{env.groupA.ID},
				AllowUncategorized:      boolPtr(false),
			})
			if err != nil {
				t.Fatal(err)
			}
			verifier := "manual-sim-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
			code, _, gotErr := simDriveBrowserConsent(t, env.srv.URL+"/oauth/authorize", env.srv.URL, client.ID, cb, verifier, "manual-"+method, mcpURL, simConsentOptions{
				Stories:         []string{"find_records"},
				GroupAccessMode: "selected",
				GroupIDs:        []string{env.groupA.ID},
				Approve:         true,
			})
			if gotErr != "" || code == "" {
				t.Fatalf("consent failed: %q", gotErr)
			}
			tok := simExchangeTokenQueryResource(t, env.srv.URL+"/oauth/token", mcpURL, client.ID, secret, method, cb, code, verifier)
			at := tok["access_token"].(string)

			sid := mcpInitialize(t, mcpURL, at)
			if txt, failed := mcpCallTool(t, mcpURL, at, sid, "records_get_case", map[string]any{"case_id": cA[0].ID}); failed || !strings.Contains(txt, "Manual OAuth attachment test") {
				t.Fatalf("records_get_case failed: failed=%v txt=%s", failed, txt)
			}

			// REST attachment download matches exact original bytes.
			attReq, _ := http.NewRequest(http.MethodGet, env.srv.URL+"/api/v1/cases/"+cA[0].ID+"/attachments/"+cA[0].Attachments[0].ID+"/content", nil)
			attReq.Header.Set("Authorization", "Bearer "+at)
			attResp, err := http.DefaultClient.Do(attReq)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(attResp.Body)
			_ = attResp.Body.Close()
			if attResp.StatusCode != http.StatusOK || !bytes.Equal(got, attBytes) {
				t.Fatalf("attachment mismatch: status=%d got=%q", attResp.StatusCode, string(got))
			}

			// Manual API key continues working alongside OAuth.
			keySid := mcpInitialize(t, mcpURL, env.manualTok)
			if _, failed := mcpCallTool(t, mcpURL, env.manualTok, keySid, "records_get_context", map[string]any{}); failed {
				t.Fatal("manual API key stopped working alongside OAuth")
			}
		})
	}
}

func TestHostedClientSimulationSecurityBoundaries(t *testing.T) {
	// 1. DCR disabled: metadata omits registration_endpoint and POST /oauth/register returns 404.
	disabledEnv := newOAuthTestEnv(t, "SELF", false)
	asResp, err := http.Get(disabledEnv.srv.URL + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatal(err)
	}
	var asMeta map[string]any
	_ = json.NewDecoder(asResp.Body).Decode(&asMeta)
	_ = asResp.Body.Close()
	if _, exists := asMeta["registration_endpoint"]; exists {
		t.Fatalf("registration_endpoint must be omitted when DCR is disabled: %v", asMeta)
	}
	dcrResp, err := http.Post(disabledEnv.srv.URL+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["https://oauth-redirect.example.test/r/x"]}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = dcrResp.Body.Close()
	if dcrResp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled DCR status=%d, want 404", dcrResp.StatusCode)
	}

	// 2. Active env security checks.
	env := newOAuthTestEnv(t, "SELF", true)
	ctx := context.Background()
	mcpURL := env.srv.URL + "/mcp"
	cb := "https://oauth-redirect.example.test/r/sec"
	client, secret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:                    "Sec Client",
		RedirectURIs:            []string{cb},
		TokenEndpointAuthMethod: "client_secret_basic",
		GroupAccessMode:         "selected",
		AllowedGroupIDs:         []string{env.groupA.ID},
		AllowUncategorized:      boolPtr(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	cUncat, _ := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:       domain.Scope{Kind: domain.ScopeUncategorized},
		CaptureNote: "Private uncat",
		Files:       []records.CaptureFileInput{{Filename: "secret.txt", Reader: strings.NewReader("private"), Source: "upload"}},
	})
	cB, _ := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:       domain.Scope{Kind: domain.ScopeGroup, GroupID: env.groupB.ID},
		CaptureNote: "Group B",
		Files:       []records.CaptureFileInput{{Filename: "b.txt", Reader: strings.NewReader("group-b"), Source: "upload"}},
	})

	// Expired authorization code is rejected.
	verifier := "sec-sim-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	expCode, _, _ := simDriveBrowserConsent(t, env.srv.URL+"/oauth/authorize", env.srv.URL, client.ID, cb, verifier, "exp", mcpURL, simConsentOptions{
		Stories:         []string{"find_records"},
		GroupAccessMode: "selected",
		GroupIDs:        []string{env.groupA.ID},
		Approve:         true,
	})
	env.advance(10 * time.Minute)
	st, b, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {expCode},
		"redirect_uri":  {cb},
		"code_verifier": {verifier},
	}, client.ID, secret)
	if st != http.StatusBadRequest || b["error"] != "invalid_grant" {
		t.Fatalf("expected expired code invalid_grant, got %d %v", st, b)
	}

	// Dual client auth (Basic + POST secret) rejected.
	st, b, _ = postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"rec_oac_dummy"},
		"redirect_uri":  {cb},
		"code_verifier": {verifier},
		"client_secret": {secret},
	}, client.ID, secret)
	if st != http.StatusUnauthorized || b["error"] != "invalid_client" {
		t.Fatalf("expected dual-auth 401 invalid_client, got %d %v", st, b)
	}

	// Valid grant scoped strictly to groupA, no uncat -> REST attachment access to uncat & groupB denied.
	validCode, _, _ := simDriveBrowserConsent(t, env.srv.URL+"/oauth/authorize", env.srv.URL, client.ID, cb, verifier, "valid", mcpURL, simConsentOptions{
		Stories:         []string{"find_records"},
		GroupAccessMode: "selected",
		GroupIDs:        []string{env.groupA.ID},
		Approve:         true,
	})
	tok := simExchangeTokenQueryResource(t, env.srv.URL+"/oauth/token", mcpURL, client.ID, secret, "client_secret_basic", cb, validCode, verifier)
	at := tok["access_token"].(string)

	for _, tc := range []struct{ caseID, attID string }{
		{cUncat[0].ID, cUncat[0].Attachments[0].ID},
		{cB[0].ID, cB[0].Attachments[0].ID},
	} {
		req, _ := http.NewRequest(http.MethodGet, env.srv.URL+"/api/v1/cases/"+tc.caseID+"/attachments/"+tc.attID+"/content", nil)
		req.Header.Set("Authorization", "Bearer "+at)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403/404 for restricted attachment %s, got %d", tc.caseID, resp.StatusCode)
		}
	}

	// Private-only grant (group_access_mode=none, allow_uncategorized=true) cannot read groupA.
	privClient, privSecret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:               "Priv Client",
		RedirectURIs:       []string{cb},
		GroupAccessMode:    "none",
		AllowUncategorized: boolPtr(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	privCode, _, _ := simDriveBrowserConsent(t, env.srv.URL+"/oauth/authorize", env.srv.URL, privClient.ID, cb, verifier, "priv", mcpURL, simConsentOptions{
		Stories:         []string{"find_records"},
		GroupAccessMode: "none",
		AllowUncat:      true,
		Approve:         true,
	})
	privTok := simExchangeTokenQueryResource(t, env.srv.URL+"/oauth/token", mcpURL, privClient.ID, privSecret, "client_secret_basic", cb, privCode, verifier)
	privAT := privTok["access_token"].(string)
	privSid := mcpInitialize(t, mcpURL, privAT)
	if txt, failed := mcpCallTool(t, mcpURL, privAT, privSid, "records_get_case", map[string]any{"case_id": cUncat[0].ID}); failed || !strings.Contains(txt, "Private uncat") {
		t.Fatalf("private-only grant should read uncat: failed=%v txt=%s", failed, txt)
	}
	if _, failed := mcpCallTool(t, mcpURL, privAT, privSid, "records_get_case", map[string]any{"case_id": cB[0].ID}); !failed {
		t.Fatal("private-only grant must not read group case")
	}
}

func TestMCPTransportContentTypeAcceptOriginAndSessionMatrix(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", true)
	ctx := context.Background()
	mcpURL := env.srv.URL + "/mcp"

	const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"transport-matrix","version":"1.0.0"}}}`

	// Seed one visible task for scoped tools/call verification.
	cSeed, err := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: env.groupA.ID},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Transport matrix synthetic case",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Obtain an OAuth token with refresh capability.
	cb := "https://oauth-redirect.example.test/r/transport"
	regBody, _ := json.Marshal(map[string]any{
		"client_name":                "TransportMatrix",
		"redirect_uris":              []string{cb},
		"token_endpoint_auth_method": "client_secret_post",
	})
	regResp, err := http.Post(env.srv.URL+"/oauth/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	_ = json.NewDecoder(regResp.Body).Decode(&reg)
	_ = regResp.Body.Close()
	if regResp.StatusCode != http.StatusCreated {
		t.Fatalf("DCR failed: %d", regResp.StatusCode)
	}
	verifier := "transport-matrix-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	code, _, gErr := simDriveBrowserConsent(t, env.srv.URL+"/oauth/authorize", env.srv.URL, reg.ClientID, cb, verifier, "tm1", mcpURL, simConsentOptions{
		Stories:         []string{"find_records", "process_inbox"},
		GroupAccessMode: "selected",
		GroupIDs:        []string{env.groupA.ID},
		OfflineAccess:   true,
		Approve:         true,
	})
	if gErr != "" || code == "" {
		t.Fatalf("consent failed: err=%q", gErr)
	}
	tok := simExchangeTokenQueryResource(t, env.srv.URL+"/oauth/token", mcpURL, reg.ClientID, reg.ClientSecret, "client_secret_post", cb, code, verifier)
	at, _ := tok["access_token"].(string)
	rt, _ := tok["refresh_token"].(string)
	if at == "" || rt == "" {
		t.Fatalf("expected access and refresh tokens, got %v", tok)
	}

	// 1. Valid Content-Type and Accept combinations (stateless default issues no Mcp-Session-Id).
	for _, tc := range []struct {
		name        string
		contentType string
		accept      string
	}{
		{"exact_json", "application/json", "application/json, text/event-stream"},
		{"json_charset_utf8", "application/json; charset=utf-8", "application/json, text/event-stream"},
		{"parameterized_accept", "application/json; charset=utf-8", "application/json; charset=utf-8, text/event-stream; q=0.9"},
	} {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			st, sid, msg := postMCPJSONRPCWithHeaders(t, mcpURL, at, "", "", tc.contentType, tc.accept, initBody)
			if st != http.StatusOK || msg.Error != nil || sid != "" {
				t.Fatalf("POST /mcp (%s) failed: status=%d sid=%q err=%+v", tc.name, st, sid, msg.Error)
			}
			// Complete handshake, tools/list, and scoped tool call using same parameterized headers.
			nSt, _, _ := postMCPJSONRPCWithHeaders(t, mcpURL, at, sid, "2025-11-25", tc.contentType, tc.accept, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
			if nSt != http.StatusAccepted {
				t.Fatalf("notifications/initialized status=%d, want 202", nSt)
			}
			lSt, _, lMsg := postMCPJSONRPCWithHeaders(t, mcpURL, at, sid, "2025-11-25", tc.contentType, tc.accept, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
			if lSt != http.StatusOK || lMsg.Error != nil || !strings.Contains(string(lMsg.Result), "records_list_ai_tasks") {
				t.Fatalf("tools/list failed: status=%d err=%+v", lSt, lMsg.Error)
			}
			cSt, _, cMsg := postMCPJSONRPCWithHeaders(t, mcpURL, at, sid, "2025-11-25", tc.contentType, tc.accept, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"records_list_ai_tasks","arguments":{}}}`)
			if cSt != http.StatusOK || cMsg.Error != nil || !strings.Contains(string(cMsg.Result), cSeed[0].ID) {
				t.Fatalf("tools/call failed: status=%d err=%+v result=%s", cSt, cMsg.Error, string(cMsg.Result))
			}
		})
	}

	// 2. Invalid and missing Content-Type -> 415.
	for _, tc := range []struct {
		name        string
		contentType string
	}{
		{"missing", ""},
		{"text_plain", "text/plain"},
		{"application_xml", "application/xml"},
		{"malformed_params", "application/json; ==="},
	} {
		t.Run("bad_ct_"+tc.name, func(t *testing.T) {
			st, _, _ := postMCPJSONRPCWithHeaders(t, mcpURL, at, "", "", tc.contentType, "application/json, text/event-stream", initBody)
			if st != http.StatusUnsupportedMediaType {
				t.Fatalf("expected 415 for %s (%q), got %d", tc.name, tc.contentType, st)
			}
		})
	}

	// 3. Missing/invalid Accept on POST -> 400.
	for _, tc := range []struct {
		name   string
		accept string
	}{
		{"missing", ""},
		{"json_only", "application/json"},
		{"sse_only", "text/event-stream"},
	} {
		t.Run("bad_accept_"+tc.name, func(t *testing.T) {
			st, _, _ := postMCPJSONRPCWithHeaders(t, mcpURL, at, "", "", "application/json; charset=utf-8", tc.accept, initBody)
			if st != http.StatusBadRequest {
				t.Fatalf("expected 400 for Accept %q, got %d", tc.accept, st)
			}
		})
	}

	// 4. Unauthenticated POST, GET & DELETE -> 401 with WWW-Authenticate resource_metadata.
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		req, _ := http.NewRequest(method, mcpURL, strings.NewReader(initBody))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s /mcp status=%d, want 401", method, resp.StatusCode)
		}
		_ = parseWWWAuthenticateResourceMetadata(t, resp.Header.Get("WWW-Authenticate"))
	}

	// 5. Cross-origin protection -> 403.
	for _, tc := range []struct {
		name string
		hdr  string
		val  string
	}{
		{"origin_evil", "Origin", "https://evil.example"},
		{"sec_fetch_cross_site", "Sec-Fetch-Site", "cross-site"},
	} {
		t.Run("csrf_"+tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, mcpURL, strings.NewReader(initBody))
			req.Header.Set("Authorization", "Bearer "+at)
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set(tc.hdr, tc.val)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("expected 403 for %s=%s, got %d", tc.hdr, tc.val, resp.StatusCode)
			}
		})
	}

	// 6. Stateless HTTP MCP rejects GET and DELETE with 405 Method Not Allowed (Allow: POST).
	for _, tc := range []struct {
		method string
		accept string
	}{
		{http.MethodGet, "text/event-stream"},
		{http.MethodDelete, ""},
	} {
		req, _ := http.NewRequest(tc.method, mcpURL, nil)
		req.Header.Set("Authorization", "Bearer "+at)
		if tc.accept != "" {
			req.Header.Set("Accept", tc.accept)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("stateless authenticated %s /mcp status=%d, want 405", tc.method, resp.StatusCode)
		}
		if allow := resp.Header.Get("Allow"); allow != http.MethodPost {
			t.Fatalf("stateless %s /mcp Allow=%q, want POST", tc.method, allow)
		}
	}

	// 7. Refresh token exchange and revocation.
	rSt, rBody, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rt},
		"client_id":     {reg.ClientID},
		"client_secret": {reg.ClientSecret},
		"resource":      {mcpURL},
	}, "", "")
	if rSt != http.StatusOK || rBody["access_token"] == nil {
		t.Fatalf("refresh failed: status=%d body=%v", rSt, rBody)
	}
	at2 := rBody["access_token"].(string)
	revReq, _ := http.NewRequest(http.MethodPost, env.srv.URL+"/oauth/revoke", strings.NewReader(url.Values{
		"token":         {at2},
		"client_id":     {reg.ClientID},
		"client_secret": {reg.ClientSecret},
	}.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revResp, err := http.DefaultClient.Do(revReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = revResp.Body.Close()
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("revoke status=%d, want 200", revResp.StatusCode)
	}
	revokedSt, _, _ := postMCPJSONRPCWithHeaders(t, mcpURL, at2, "", "", "application/json; charset=utf-8", "application/json, text/event-stream", initBody)
	if revokedSt != http.StatusUnauthorized {
		t.Fatalf("revoked access token status=%d, want 401", revokedSt)
	}
}

// TestMCPTransportSessionRecoveryStatefulVsStateless compares stateful and stateless
// Streamable HTTP MCP transport behaviour across the live hosted client failure sequence:
//  1. Disconnect and reconnect with fresh OAuth credentials.
//  2. Reuse of a stale MCP transport session ID.
//  3. Authenticated requests after a server restart.
//  4. Subsequent recovery requests without Authorization.
func TestMCPTransportSessionRecoveryStatefulVsStateless(t *testing.T) {
	newStatefulHandler := func(svc *records.Records) http.Handler {
		srv := mcpserver.NewServer(svc)
		h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			return srv
		}, nil)
		return http.NewCrossOriginProtection().Handler(h)
	}

	const toolsListBody = `{"jsonrpc":"2.0","id":10,"method":"tools/list"}`
	const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"recovery-test","version":"1.0.0"}}}`

	for _, tc := range []struct {
		name      string
		stateless bool
		handler   func(*records.Records) http.Handler
	}{
		{"stateful", false, newStatefulHandler},
		{"stateless", true, mcpserver.NewHTTPHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
			if err != nil {
				t.Fatalf("open db: %v", err)
			}
			t.Cleanup(func() { _ = sqlDB.Close() })
			blobs, err := storage.New(filepath.Join(tmp, "blobs"), 64<<20)
			if err != nil {
				t.Fatalf("open blobs: %v", err)
			}
			svc, err := records.New(ctx, sqlDB, blobs, records.Config{
				OAuthAccessTTL:   time.Hour,
				OAuthRefreshTTL:  24 * time.Hour,
				OAuthAuthCodeTTL: 5 * time.Minute,
			})
			if err != nil {
				t.Fatalf("new service: %v", err)
			}
			acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
				Email:       "owner@example.test",
				DisplayName: "Owner",
				Password:    "correct-horse-battery",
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
			gName := "Household"
			gA, err := svc.CreateGroup(ctx, human, records.CreateGroupInput{Name: &gName, DefaultCurrency: "AUD"})
			if err != nil {
				t.Fatalf("create group: %v", err)
			}
			if _, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
				Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: gA.ID},
				ProcessingMode: domain.ModeNormal,
				CaptureNote:    "Recovery test case",
			}); err != nil {
				t.Fatalf("capture case: %v", err)
			}

			var handlerMu sync.RWMutex
			var activeHandler http.Handler
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handlerMu.RLock()
				h := activeHandler
				handlerMu.RUnlock()
				h.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)

			buildServer := func() http.Handler {
				return api.NewServer(svc, api.ServerConfig{
					MaxUploadBytes: 64 << 20,
					CookieSecure:   false,
					PublicURL:      srv.URL,
					OAuthAllowDCR:  true,
					MCPHandler:     tc.handler(svc),
				})
			}
			activeHandler = buildServer()
			mcpURL := srv.URL + "/mcp"

			cb := "https://oauth-redirect.example.test/r/recovery"
			regBody, _ := json.Marshal(map[string]any{
				"client_name":                "RecoveryClient",
				"redirect_uris":              []string{cb},
				"token_endpoint_auth_method": "none",
			})
			regResp, err := http.Post(srv.URL+"/oauth/register", "application/json", bytes.NewReader(regBody))
			if err != nil {
				t.Fatal(err)
			}
			var reg struct {
				ClientID string `json:"client_id"`
			}
			_ = json.NewDecoder(regResp.Body).Decode(&reg)
			_ = regResp.Body.Close()
			if regResp.StatusCode != http.StatusCreated {
				t.Fatalf("DCR failed: %d", regResp.StatusCode)
			}

			issueTokens := func(state string) (accessTok, refreshTok string) {
				t.Helper()
				verifier := "recovery-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz-" + state
				code, _, gErr := simDriveBrowserConsent(t, srv.URL+"/oauth/authorize", srv.URL, reg.ClientID, cb, verifier, state, mcpURL, simConsentOptions{
					Stories:         []string{"find_records", "process_inbox"},
					GroupAccessMode: "selected",
					GroupIDs:        []string{gA.ID},
					OfflineAccess:   true,
					Approve:         true,
				})
				if gErr != "" || code == "" {
					t.Fatalf("consent (%s) failed: %q", state, gErr)
				}
				tok := simExchangeTokenQueryResource(t, srv.URL+"/oauth/token", mcpURL, reg.ClientID, "", "none", cb, code, verifier)
				at, _ := tok["access_token"].(string)
				rt, _ := tok["refresh_token"].(string)
				if at == "" || rt == "" {
					t.Fatalf("expected fresh access and refresh tokens (%s), got %v", state, tok)
				}
				return at, rt
			}

			// 1. Initial connection + disconnect (revoke) + reconnect with fresh OAuth credentials.
			at1, rt1 := issueTokens("conn1")
			sid1 := mcpInitialize(t, mcpURL, at1)
			if tc.stateless && sid1 != "" {
				t.Fatalf("stateless mode unexpectedly issued Mcp-Session-Id %q", sid1)
			}
			if !tc.stateless && sid1 == "" {
				t.Fatal("stateful mode did not issue Mcp-Session-Id")
			}
			if txt, failed := mcpCallTool(t, mcpURL, at1, sid1, "records_list_ai_tasks", map[string]any{}); failed || !strings.Contains(txt, "Recovery test case") {
				t.Fatalf("initial tools/call failed: failed=%v txt=%s", failed, txt)
			}

			// Stateful lifecycle check: GET /mcp SSE stream succeeds before disconnect.
			if !tc.stateless {
				sseCtx, sseCancel := context.WithCancel(ctx)
				getSSE, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, mcpURL, nil)
				getSSE.Header.Set("Authorization", "Bearer "+at1)
				getSSE.Header.Set("Mcp-Session-Id", sid1)
				getSSE.Header.Set("MCP-Protocol-Version", "2025-11-25")
				getSSE.Header.Set("Accept", "text/event-stream")
				rSSE, err := http.DefaultClient.Do(getSSE)
				if err != nil {
					sseCancel()
					t.Fatal(err)
				}
				if rSSE.StatusCode != http.StatusOK || !strings.HasPrefix(rSSE.Header.Get("Content-Type"), "text/event-stream") {
					sseCancel()
					_ = rSSE.Body.Close()
					t.Fatalf("stateful GET /mcp SSE failed: status=%d ct=%q", rSSE.StatusCode, rSSE.Header.Get("Content-Type"))
				}
				sseCancel()
				_ = rSSE.Body.Close()
			}

			// Revoke old grant/token (disconnect).
			revReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/oauth/revoke", strings.NewReader(url.Values{
				"token":     {rt1},
				"client_id": {reg.ClientID},
			}.Encode()))
			revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			revResp, err := http.DefaultClient.Do(revReq)
			if err != nil {
				t.Fatal(err)
			}
			_ = revResp.Body.Close()
			if revResp.StatusCode != http.StatusOK {
				t.Fatalf("revoke status=%d, want 200", revResp.StatusCode)
			}
			if oldSt, _, _ := postMCPJSONRPC(t, mcpURL, at1, sid1, "2025-11-25", toolsListBody); oldSt != http.StatusUnauthorized {
				t.Fatalf("revoked token status=%d, want 401", oldSt)
			}

			// Reconnect with fresh OAuth credentials.
			at2, _ := issueTokens("conn2")

			// 2. Reuse of a stale MCP transport session ID with fresh OAuth credentials.
			staleSID := sid1
			if staleSID == "" {
				staleSID = "stale-session-id-from-previous-connection"
			}
			staleSt, _, staleMsg := postMCPJSONRPC(t, mcpURL, at2, staleSID, "2025-11-25", toolsListBody)
			if tc.stateless {
				if staleSt != http.StatusOK || staleMsg.Error != nil || !strings.Contains(string(staleMsg.Result), "records_list_ai_tasks") {
					t.Fatalf("stateless POST with stale session ID failed: status=%d err=%+v", staleSt, staleMsg.Error)
				}
			} else {
				// In stateful mode, sessions are stored only in memory: an unknown stale session ID
				// returns 404, and after DELETE the prior session ID also returns 404.
				unknownSt, _, _ := postMCPJSONRPC(t, mcpURL, at2, "stale-session-id-from-previous-connection", "2025-11-25", toolsListBody)
				if unknownSt != http.StatusNotFound {
					t.Fatalf("stateful POST with unknown stale session ID status=%d, want 404", unknownSt)
				}
				delReq, _ := http.NewRequest(http.MethodDelete, mcpURL, nil)
				delReq.Header.Set("Authorization", "Bearer "+at2)
				delReq.Header.Set("Mcp-Session-Id", staleSID)
				delReq.Header.Set("MCP-Protocol-Version", "2025-11-25")
				rDel, err := http.DefaultClient.Do(delReq)
				if err != nil {
					t.Fatal(err)
				}
				_ = rDel.Body.Close()
				if rDel.StatusCode != http.StatusNoContent && rDel.StatusCode != http.StatusOK {
					t.Fatalf("stateful DELETE /mcp status=%d, want 204 or 200", rDel.StatusCode)
				}
				afterDelSt, _, _ := postMCPJSONRPC(t, mcpURL, at2, staleSID, "2025-11-25", toolsListBody)
				if afterDelSt != http.StatusNotFound {
					t.Fatalf("stateful POST after DELETE status=%d, want 404", afterDelSt)
				}
			}

			// Establish a pre-restart session on conn2.
			preRestartSID := mcpInitialize(t, mcpURL, at2)

			// 3. Authenticated requests after a server restart (new api.Server + new MCPHandler, same DB & blobs).
			handlerMu.Lock()
			activeHandler = buildServer()
			handlerMu.Unlock()

			if tc.stateless {
				// Succeeds immediately both without and with a stale session ID.
				for _, sid := range []string{"", "pre-restart-session-id"} {
					st, _, msg := postMCPJSONRPC(t, mcpURL, at2, sid, "2025-11-25", toolsListBody)
					if st != http.StatusOK || msg.Error != nil || !strings.Contains(string(msg.Result), "records_list_ai_tasks") {
						t.Fatalf("stateless POST after restart (sid=%q) failed: status=%d err=%+v", sid, st, msg.Error)
					}
				}
			} else {
				// Stateful drops in-memory sessions on restart -> 404 until fresh initialize.
				st, _, _ := postMCPJSONRPC(t, mcpURL, at2, preRestartSID, "2025-11-25", toolsListBody)
				if st != http.StatusNotFound {
					t.Fatalf("stateful POST with pre-restart session ID status=%d, want 404", st)
				}
				recoveredSID := mcpInitialize(t, mcpURL, at2)
				if txt, failed := mcpCallTool(t, mcpURL, at2, recoveredSID, "records_list_ai_tasks", map[string]any{}); failed || !strings.Contains(txt, "Recovery test case") {
					t.Fatalf("stateful recovery after restart failed: failed=%v txt=%s", failed, txt)
				}
			}

			// 4. Subsequent recovery requests without Authorization -> 401 with resource_metadata in BOTH modes.
			for _, reqSpec := range []struct {
				method string
				sid    string
				body   string
			}{
				{http.MethodPost, "", initBody},
				{http.MethodPost, "stale-session-id", toolsListBody},
				{http.MethodDelete, "", ""},
				{http.MethodDelete, "stale-session-id", ""},
			} {
				var bodyReader io.Reader
				if reqSpec.body != "" {
					bodyReader = strings.NewReader(reqSpec.body)
				}
				req, _ := http.NewRequest(reqSpec.method, mcpURL, bodyReader)
				if reqSpec.method == http.MethodPost {
					req.Header.Set("Content-Type", "application/json; charset=utf-8")
					req.Header.Set("Accept", "application/json, text/event-stream")
				}
				if reqSpec.sid != "" {
					req.Header.Set("Mcp-Session-Id", reqSpec.sid)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusUnauthorized {
					t.Fatalf("%s unauthenticated %s (sid=%q) status=%d, want 401", tc.name, reqSpec.method, reqSpec.sid, resp.StatusCode)
				}
				_ = parseWWWAuthenticateResourceMetadata(t, resp.Header.Get("WWW-Authenticate"))
			}
		})
	}
}

func TestOAuthConsentDiagnosticsEffectiveScopeCount(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{
		OAuthAccessTTL:   time.Hour,
		OAuthRefreshTTL:  24 * time.Hour,
		OAuthAuthCodeTTL: 5 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "owner@example.test",
		DisplayName: "Owner",
		Password:    "correct-horse-battery",
	})
	if err != nil {
		t.Fatal(err)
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
	gName := "Household"
	gA, err := svc.CreateGroup(ctx, human, records.CreateGroupInput{Name: &gName, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	var handler http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	handler = api.NewServer(svc, api.ServerConfig{
		MaxUploadBytes:   16 << 20,
		PublicURL:        srv.URL,
		OAuthAllowDCR:    true,
		OAuthDiagnostics: true,
		Logger:           logger,
		MCPHandler:       mcpserver.NewHTTPHandler(svc),
	})

	cb := "https://oauth-redirect.example.test/r/diag"
	regBody, _ := json.Marshal(map[string]any{
		"client_name":                "DiagClient",
		"redirect_uris":              []string{cb},
		"token_endpoint_auth_method": "none",
	})
	regResp, err := http.Post(srv.URL+"/oauth/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	_ = json.NewDecoder(regResp.Body).Decode(&reg)
	_ = regResp.Body.Close()

	verifier := "diag-scope-count-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	stories := []string{"find_records", "process_inbox"}
	code, _, gErr := simDriveBrowserConsent(t, srv.URL+"/oauth/authorize", srv.URL, reg.ClientID, cb, verifier, "diag1", srv.URL+"/mcp", simConsentOptions{
		Stories:         stories,
		GroupAccessMode: "selected",
		GroupIDs:        []string{gA.ID},
		OfflineAccess:   true,
		Approve:         true,
	})
	if gErr != "" || code == "" {
		t.Fatalf("consent failed: err=%q", gErr)
	}

	wantEffective, err := domain.ExpandPermissionStories(stories, []string{domain.ScopeOfflineAccess})
	if err != nil {
		t.Fatal(err)
	}
	if len(wantEffective) != 7 {
		t.Fatalf("unexpected effective scope count fixture: %v", wantEffective)
	}

	var sawRendered, sawApproved bool
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry["stage"] == "oauth.authorize" && entry["result"] == "consent_rendered" {
			sawRendered = true
			if _, ok := entry["requested_scope_count"]; !ok {
				t.Errorf("consent_rendered missing requested_scope_count: %v", entry)
			}
			if _, ok := entry["scope_count"]; ok {
				t.Errorf("consent_rendered should use requested_scope_count, not scope_count: %v", entry)
			}
		}
		if entry["stage"] == "oauth.consent" && entry["result"] == "approved" {
			sawApproved = true
			if got := int(entry["scope_count"].(float64)); got != len(wantEffective) {
				t.Errorf("oauth.consent approved scope_count=%d, want %d (expanded effective scopes)", got, len(wantEffective))
			}
			if got := int(entry["story_count"].(float64)); got != len(stories) {
				t.Errorf("oauth.consent approved story_count=%d, want %d", got, len(stories))
			}
		}
	}
	if !sawRendered || !sawApproved {
		t.Fatalf("expected both consent_rendered (%v) and approved (%v) log entries; logs:\n%s", sawRendered, sawApproved, logs.String())
	}
}
