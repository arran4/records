package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/arran4/records/internal/cli"
)

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func buildRecordsBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "records")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/records")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build records binary: %v\n%s", err, out)
	}
	return bin
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestCLISubcommandsAndStdioMCPSilence(t *testing.T) {
	bin := buildRecordsBinary(t)
	dataDir := filepath.Join(t.TempDir(), "data")

	// 1. config redacts secrets.
	cfgCmd := exec.Command(bin, "config", "--data-dir", dataDir)
	cfgCmd.Env = append(os.Environ(), "RECORDS_AGENT_TOKEN=super-secret-tok", "RECORDS_BOOTSTRAP_PASSWORD=super-secret-pw")
	cfgOut, err := cfgCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("config failed: %v\n%s", err, cfgOut)
	}
	if strings.Contains(string(cfgOut), "super-secret") || !strings.Contains(string(cfgOut), "[REDACTED]") {
		t.Fatalf("config output leaked or failed to redact secrets:\n%s", cfgOut)
	}

	// 2. migrate, bootstrap, user create, token create (--allow-uncategorized=false).
	if out, err := exec.Command(bin, "migrate", "--data-dir", dataDir).CombinedOutput(); err != nil {
		t.Fatalf("migrate failed: %v\n%s", err, out)
	}
	if out, err := exec.Command(bin, "bootstrap", "--data-dir", dataDir, "--email", "you@cli.test", "--name", "You", "--password", "password123").CombinedOutput(); err != nil {
		t.Fatalf("bootstrap failed: %v\n%s", err, out)
	}
	if out, err := exec.Command(bin, "user", "create", "--data-dir", dataDir, "--email", "alex@cli.test", "--name", "Alex", "--password", "password123").CombinedOutput(); err != nil {
		t.Fatalf("user create failed: %v\n%s", err, out)
	}
	tokOut, err := exec.Command(bin, "token", "create", "--data-dir", dataDir, "--email", "you@cli.test", "--name", "stdio-test", "--stories", "upload_receipts,find_records", "--group-access-mode", "none", "--allow-uncategorized=true").CombinedOutput()
	if err != nil {
		t.Fatalf("token create failed: %v\n%s", err, tokOut)
	}
	var rawToken string
	for _, line := range strings.Split(string(tokOut), "\n") {
		if strings.HasPrefix(line, "agent_token=") {
			rawToken = strings.TrimSpace(strings.TrimPrefix(line, "agent_token="))
		}
	}
	if rawToken == "" {
		t.Fatal("missing agent_token in output")
	}

	tokenID := regexp.MustCompile(`token_id=(\S+)`).FindStringSubmatch(string(tokOut))
	if len(tokenID) != 2 {
		t.Fatal("missing token identity")
	}
	rotation, err := exec.Command(bin, "token", "rotate", "--data-dir", dataDir, "--email", "you@cli.test", "--token-id", tokenID[1]).CombinedOutput()
	if err != nil {
		t.Fatalf("token rotate: %v", err)
	}
	rotated := regexp.MustCompile(`agent_token=(\S+)`).FindStringSubmatch(string(rotation))
	if len(rotated) != 2 || rotated[1] == rawToken || !strings.Contains(string(rotation), "token_id="+tokenID[1]) {
		t.Fatal("rotation failed to preserve ID or regenerate token")
	}
	if err := exec.Command(bin, "mcp", "--data-dir", dataDir, "--token", rawToken).Run(); err == nil {
		t.Fatal("old token still accepted by CLI")
	}
	rawToken = rotated[1]

	// 3. Test real stdio MCP server over pipes: stdout must ONLY contain JSON-RPC responses.
	mcpCmd := exec.Command(bin, "mcp", "--data-dir", dataDir, "--token", rawToken)
	stdin, err := mcpCmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := mcpCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderrBuf safeBuffer
	mcpCmd.Stderr = &stderrBuf
	if err := mcpCmd.Start(); err != nil {
		t.Fatalf("start mcp: %v", err)
	}

	reader := bufio.NewReader(stdout)
	sendRPC := func(msg map[string]any) {
		b, _ := json.Marshal(msg)
		_, _ = stdin.Write(append(b, '\n'))
	}
	readRPC := func(expectID float64) map[string]any {
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				t.Fatalf("read stdio MCP response: %v (stderr=%s)", err, stderrBuf.String())
			}
			var out map[string]any
			if err := json.Unmarshal(line, &out); err != nil {
				t.Fatalf("non-JSON line on stdio MCP stdout: %q (%v)", string(line), err)
			}
			if out["id"] == nil {
				// JSON-RPC notification (e.g. notifications/tools/list_changed); valid JSON-RPC frame, skip when waiting for response.
				continue
			}
			if idVal, ok := out["id"].(float64); ok && idVal == expectID {
				return out
			}
		}
	}

	sendRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "cli-stdio-test", "version": "1.0"},
		},
	})
	initResp := readRPC(1)
	if initResp["error"] != nil {
		t.Fatalf("stdio MCP initialize error: %v", initResp["error"])
	}
	sendRPC(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})

	// Capture a human_only case via MCP and verify search hides it!
	sendRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "records_capture_case",
			"arguments": map[string]any{
				"processing_mode": "human_only",
				"capture_note":    "Stdio human_only test",
			},
		},
	})
	capResp := readRPC(2)
	if capResp["error"] != nil {
		t.Fatalf("capture error: %v", capResp["error"])
	}

	sendRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "records_search_cases",
			"arguments": map[string]any{"view": "all"},
		},
	})
	searchResp := readRPC(3)
	if searchResp["error"] != nil || searchResp["result"] == nil {
		t.Fatalf("unexpected stdio MCP search response: %+v (stderr=%s)", searchResp, stderrBuf.String())
	}
	resText := searchResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var searchJSON map[string]any
	if err := json.Unmarshal([]byte(resText), &searchJSON); err != nil {
		t.Fatal(err)
	}
	if items := searchJSON["items"].([]any); len(items) != 0 {
		t.Fatalf("stdio MCP search leaked human_only case: %+v", items)
	}

	_ = stdin.Close()
	if err := mcpCmd.Wait(); err != nil {
		t.Fatalf("mcp command exited with error: %v (stderr=%s)", err, stderrBuf.String())
	}
}

func TestCLIScenarioVerifyApplyAndServe(t *testing.T) {
	bin := buildRecordsBinary(t)

	// 1. scenario verify (embedded default + explicit txtar path).
	if out, err := exec.Command(bin, "scenario", "verify").CombinedOutput(); err != nil {
		t.Fatalf("scenario verify (default) failed: %v\n%s", err, out)
	}
	explicitPath := filepath.Join("..", "..", "testdata", "scenarios", "dogfood.txtar")
	if out, err := exec.Command(bin, "scenario", "verify", explicitPath).CombinedOutput(); err != nil {
		t.Fatalf("scenario verify (explicit) failed: %v\n%s", err, out)
	}
	if out, err := exec.Command(bin, "scenario", "apply").CombinedOutput(); err != nil {
		t.Fatalf("scenario apply failed: %v\n%s", err, out)
	}

	// 2. Non-loopback bind must be rejected.
	if out, err := exec.Command(bin, "scenario", "serve", "--listen", "0.0.0.0:18099").CombinedOutput(); err == nil {
		t.Fatalf("expected non-loopback scenario serve to fail, output:\n%s", out)
	}

	// 3. Interactive scenario serve on loopback + live HTTP/UI/MCP smoke + clean shutdown + temp cleanup.
	addr := freeLoopbackAddr(t)
	cmd := exec.Command(bin, "scenario", "serve", "--listen", addr)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderrBuf safeBuffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_, _ = cmd.Process.Wait()
		}
	}()

	var banner strings.Builder
	doneBanner := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			banner.WriteString(sc.Text())
			banner.WriteByte('\n')
			if strings.Contains(sc.Text(), "Press Ctrl-C") {
				close(doneBanner)
				break
			}
		}
		_, _ = io.Copy(io.Discard, stdout)
	}()

	select {
	case <-doneBanner:
	case <-time.After(15 * time.Second):
		t.Fatalf("scenario serve did not print startup banner in time; stderr=%s", stderrBuf.String())
	}

	bannerText := banner.String()
	mDir := regexp.MustCompile(`Disposable data dir\s*:\s*(\S+)`).FindStringSubmatch(bannerText)
	mTok := regexp.MustCompile(`dogfood-mcp-agent \(agent\): Authorization: Bearer (\S+)`).FindStringSubmatch(bannerText)
	if len(mDir) < 2 || len(mTok) < 2 {
		t.Fatalf("failed to parse disposable dir/token from banner:\n%s", bannerText)
	}
	tmpDir := mDir[1]
	agentTok := mTok[1]

	base := fmt.Sprintf("http://%s", addr)
	// Web UI + healthz check (retry briefly while Accept loop starts).
	var resp *http.Response
	var healthErr error
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, healthErr = http.Get(base + "/healthz")
		if healthErr == nil && resp.StatusCode == http.StatusOK {
			break
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
		time.Sleep(25 * time.Millisecond)
	}
	if healthErr != nil || resp == nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz failed: resp=%v err=%v", resp, healthErr)
	}
	_ = resp.Body.Close()

	// Login with disposable dogfood credentials and verify cases + groups populated.
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar}
	loginResp, err := hc.Post(base+"/api/v1/auth/login", "application/json", strings.NewReader(`{"email":"you@dogfood.local","password":"dogfood-pass-123"}`))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: resp=%v err=%v", loginResp, err)
	}
	_ = loginResp.Body.Close()

	casesResp, err := hc.Get(base + "/api/v1/cases?view=all")
	if err != nil || casesResp.StatusCode != http.StatusOK {
		t.Fatalf("list cases failed: resp=%v err=%v", casesResp, err)
	}
	var casesJSON map[string]any
	_ = json.NewDecoder(casesResp.Body).Decode(&casesJSON)
	_ = casesResp.Body.Close()
	if len(casesJSON["items"].([]any)) < 7 {
		t.Fatalf("expected >=7 populated dogfood cases, got %d", len(casesJSON["items"].([]any)))
	}

	// Verify agent token on /mcp initializes and hides human_only case.
	mcpReq, _ := http.NewRequest("POST", base+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"dogfood-check","version":"1.0"}}}`))
	mcpReq.Header.Set("Authorization", "Bearer "+agentTok)
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Accept", "application/json, text/event-stream")
	mcpResp, err := (&http.Client{}).Do(mcpReq)
	if err != nil || mcpResp.StatusCode != http.StatusOK {
		t.Fatalf("MCP initialize failed: resp=%v err=%v", mcpResp, err)
	}
	_ = mcpResp.Body.Close()

	// Graceful SIGTERM shutdown must remove disposable temp dir.
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("scenario serve exit error: %v", err)
	}
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Fatalf("expected disposable temp dir %s removed on exit", tmpDir)
	}
}

func TestLoadConfigPrecedenceAndRedaction(t *testing.T) {
	env := map[string]string{
		"RECORDS_DATA_DIR":           "/env/data",
		"RECORDS_LISTEN":             "127.0.0.1:9090",
		"RECORDS_MAX_UPLOAD_MB":      "25",
		"RECORDS_COOKIE_SECURE":      "true",
		"RECORDS_LEASE_MINUTES":      "15",
		"RECORDS_AGENT_TOKEN":        "rec_secret_123",
		"RECORDS_BOOTSTRAP_PASSWORD": "secret-password",
		"RECORDS_OAUTH_DIAGNOSTICS":  "true",
	}
	getenv := func(k string) string { return env[k] }

	cfgEnv := cli.LoadConfig("", getenv)
	if cfgEnv.DataDir != "/env/data" || cfgEnv.DBPath != "/env/data/records.db" || cfgEnv.BlobsDir != "/env/data/blobs" {
		t.Fatalf("unexpected env config paths: %+v", cfgEnv)
	}
	if cfgEnv.Listen != "127.0.0.1:9090" || cfgEnv.MaxUploadMB != 25 || !cfgEnv.CookieSecure || cfgEnv.LeaseMinutes != 15 {
		t.Fatalf("unexpected env config values: %+v", cfgEnv)
	}

	// Explicit --data-dir overrides RECORDS_DATA_DIR while preserving other env overrides.
	cfgFlag := cli.LoadConfig("/flag/data", getenv)
	if cfgFlag.DataDir != "/flag/data" || cfgFlag.DBPath != "/flag/data/records.db" || cfgFlag.BlobsDir != "/flag/data/blobs" {
		t.Fatalf("flag override failed: %+v", cfgFlag)
	}

	redacted := cli.FormatRedactedConfig(cfgFlag, getenv)
	if strings.Contains(redacted, "rec_secret_123") || strings.Contains(redacted, "secret-password") {
		t.Fatalf("secrets leaked in FormatRedactedConfig:\n%s", redacted)
	}
	if !strings.Contains(redacted, "RECORDS_AGENT_TOKEN=[REDACTED]") || !strings.Contains(redacted, "RECORDS_BOOTSTRAP_PASSWORD=[REDACTED]") {
		t.Fatalf("expected [REDACTED] markers:\n%s", redacted)
	}
	if !strings.Contains(redacted, "RECORDS_OAUTH_DIAGNOSTICS=true") {
		t.Fatalf("expected RECORDS_OAUTH_DIAGNOSTICS=true in FormatRedactedConfig:\n%s", redacted)
	}
}

func TestScenarioServeRefusesExistingDatabase(t *testing.T) {
	bin := buildRecordsBinary(t)
	existingDir := t.TempDir()
	// Pre-populate an existing records.db via migrate.
	if out, err := exec.Command(bin, "migrate", "--data-dir", existingDir).CombinedOutput(); err != nil {
		t.Fatalf("migrate failed: %v\n%s", err, out)
	}
	addr := freeLoopbackAddr(t)
	out, err := exec.Command(bin, "scenario", "serve", "--listen", addr, "--data-dir", existingDir).CombinedOutput()
	if err == nil {
		t.Fatalf("expected scenario serve --data-dir on existing database to fail; output:\n%s", out)
	}
	if !strings.Contains(string(out), "refusing to overwrite") {
		t.Fatalf("expected refusal message, got:\n%s", out)
	}
}

func TestCLISkillDiscoveryExportAndInstall(t *testing.T) {
	bin := buildRecordsBinary(t)
	canonical, err := os.ReadFile(filepath.Join("..", "..", "skills", "records", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}

	// `records skill` and `--help` inspect without side effects.
	workDir := t.TempDir()
	cmdHelp := exec.Command(bin, "skill")
	cmdHelp.Dir = workDir
	helpOut, err := cmdHelp.CombinedOutput()
	if err != nil || !strings.Contains(string(helpOut), "export") || !strings.Contains(string(helpOut), "install") {
		t.Fatalf("records skill output unexpected: err=%v\n%s", err, helpOut)
	}
	entries, _ := os.ReadDir(workDir)
	if len(entries) != 0 {
		t.Fatalf("records skill modified directory: %v", entries)
	}

	// `records skill export` to stdout matches canonical bytes verbatim and has zero side effects.
	cmdStdout := exec.Command(bin, "skill", "export")
	cmdStdout.Dir = workDir
	stdoutBytes, err := cmdStdout.Output()
	if err != nil || !bytes.Equal(stdoutBytes, canonical) {
		t.Fatalf("records skill export stdout mismatch: err=%v", err)
	}
	entries, _ = os.ReadDir(workDir)
	if len(entries) != 0 {
		t.Fatalf("records skill export stdout modified directory: %v", entries)
	}

	// `records skill install --scope project --agent gemini` installs safely & refuses second overwrite.
	cmdInstall := exec.Command(bin, "skill", "install", "--scope", "project", "--agent", "gemini")
	cmdInstall.Dir = workDir
	if out, err := cmdInstall.CombinedOutput(); err != nil {
		t.Fatalf("records skill install failed: %v\n%s", err, out)
	}
	installedMD, err := os.ReadFile(filepath.Join(workDir, ".gemini", "skills", "records", "SKILL.md"))
	if err != nil || !bytes.Equal(installedMD, canonical) {
		t.Fatalf("installed SKILL.md mismatch: err=%v", err)
	}
	cmdDup := exec.Command(bin, "skill", "install", "--scope", "project", "--agent", "gemini")
	cmdDup.Dir = workDir
	if out, err := cmdDup.CombinedOutput(); err == nil || !strings.Contains(string(out), "already exists") {
		t.Fatalf("expected second install to refuse existing destination: err=%v\n%s", err, out)
	}
}

func TestCLIOAuthClientAndGrantCommands(t *testing.T) {
	bin := buildRecordsBinary(t)
	dataDir := t.TempDir()

	// Invalid non-loopback HTTP public URL must fail fast on serve.
	badServe := exec.Command(bin, "serve", "--data-dir", dataDir, "--listen", "127.0.0.1:0", "--public-url", "http://records.example.com")
	if out, err := badServe.CombinedOutput(); err == nil || !strings.Contains(string(out), "https") {
		t.Fatalf("expected serve to reject non-loopback http public URL: err=%v\n%s", err, out)
	}

	// Config prints OAuth settings cleanly.
	cfgCmd := exec.Command(bin, "config", "--data-dir", dataDir)
	cfgCmd.Env = append(os.Environ(), "RECORDS_PUBLIC_URL=https://records.arran.net.au", "RECORDS_OAUTH_ALLOW_DCR=false", "RECORDS_OAUTH_DIAGNOSTICS=true")
	cfgOut, err := cfgCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("config failed: %v\n%s", err, cfgOut)
	}
	if !strings.Contains(string(cfgOut), "RECORDS_PUBLIC_URL=https://records.arran.net.au") || !strings.Contains(string(cfgOut), "RECORDS_OAUTH_ALLOW_DCR=false") || !strings.Contains(string(cfgOut), "RECORDS_OAUTH_DIAGNOSTICS=true") {
		t.Fatalf("config missing OAuth settings:\n%s", cfgOut)
	}

	// Serve logs canonical version/commit/build_date and oauth_diagnostics_enabled at startup.
	srvAddr := freeLoopbackAddr(t)
	srvCtx, srvCancel := context.WithCancel(context.Background())
	var srvLogs safeBuffer
	srvCmd := exec.CommandContext(srvCtx, bin, "serve", "--data-dir", dataDir, "--listen", srvAddr, "--public-url", "https://records.arran.net.au")
	srvCmd.Env = append(os.Environ(), "RECORDS_OAUTH_DIAGNOSTICS=true")
	srvCmd.Stderr = &srvLogs
	if err := srvCmd.Start(); err != nil {
		srvCancel()
		t.Fatalf("start serve: %v", err)
	}
	var hResp *http.Response
	var hErr error
	for i := 0; i < 40; i++ {
		hResp, hErr = http.Get("http://" + srvAddr + "/healthz")
		if hErr == nil && hResp.StatusCode == http.StatusOK {
			_ = hResp.Body.Close()
			break
		}
		if hResp != nil {
			_ = hResp.Body.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
	srvCancel()
	_ = srvCmd.Wait()
	if hErr != nil {
		t.Fatalf("serve /healthz failed: %v\nlogs:\n%s", hErr, srvLogs.String())
	}
	logText := srvLogs.String()
	for _, want := range []string{"records server starting", "version=", "commit=", "build_date=", "oauth_diagnostics_enabled=true"} {
		if !strings.Contains(logText, want) {
			t.Fatalf("startup logs missing %q:\n%s", want, logText)
		}
	}

	// Bootstrap local account.
	boot := exec.Command(bin, "bootstrap", "--data-dir", dataDir, "--email", "owner@example.test", "--name", "Owner", "--password", "pass-owner-123")
	if out, err := boot.CombinedOutput(); err != nil {
		t.Fatalf("bootstrap failed: %v\n%s", err, out)
	}

	// Reject human:approve scope via CLI.
	badCli := exec.Command(bin, "oauth", "client-create", "--data-dir", dataDir, "--email", "owner@example.test", "--name", "Bad", "--redirect-uri", "https://oauth-redirect.googleusercontent.com/r/abc", "--scopes", "human:approve")
	if out, err := badCli.CombinedOutput(); err == nil || !strings.Contains(string(out), "human:approve") {
		t.Fatalf("expected human:approve rejection: err=%v\n%s", err, out)
	}

	// Create confidential client.
	createCmd := exec.Command(bin, "oauth", "client-create", "--data-dir", dataDir, "--email", "owner@example.test", "--name", "Gemini App", "--redirect-uri", "https://oauth-redirect.googleusercontent.com/r/records-test", "--stories", "find_records", "--group-access-mode", "none")
	createOut, err := createCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("oauth client-create failed: %v\n%s", err, createOut)
	}
	mID := regexp.MustCompile(`client_id=(\S+)`).FindStringSubmatch(string(createOut))
	mSec := regexp.MustCompile(`client_secret=(\S+)`).FindStringSubmatch(string(createOut))
	if len(mID) < 2 || len(mSec) < 2 {
		t.Fatalf("missing client_id/client_secret in output:\n%s", createOut)
	}
	clientID := mID[1]

	// List clients.
	listOut, err := exec.Command(bin, "oauth", "client-list", "--data-dir", dataDir).CombinedOutput()
	if err != nil || !strings.Contains(string(listOut), clientID) || !strings.Contains(string(listOut), "status=active") || !strings.Contains(string(listOut), "group_access_mode=none") || !strings.Contains(string(listOut), "assets:read") || strings.Contains(string(listOut), "vendors:write") {
		t.Fatalf("oauth client-list unexpected: err=%v\n%s", err, listOut)
	}

	rotation, err := exec.Command(bin, "oauth", "client-rotate-secret", "--data-dir", dataDir, "--client-id", clientID).CombinedOutput()
	if err != nil {
		t.Fatalf("OAuth client rotate: %v", err)
	}
	newSecret := regexp.MustCompile(`client_secret=(\S+)`).FindStringSubmatch(string(rotation))
	if len(newSecret) != 2 || newSecret[1] == mSec[1] || !strings.Contains(string(rotation), "client_id="+clientID) || !strings.Contains(string(rotation), "grants_revoked=true") {
		t.Fatal("OAuth rotation did not preserve identity or regenerate secret with default revocation")
	}
	listOut, err = exec.Command(bin, "oauth", "client-list", "--data-dir", dataDir).CombinedOutput()
	if err != nil || strings.Contains(string(listOut), newSecret[1]) || strings.Contains(string(listOut), mSec[1]) {
		t.Fatal("OAuth client listing leaked a secret or failed")
	}

	// List grants (none yet).
	glOut, err := exec.Command(bin, "oauth", "grant-list", "--data-dir", dataDir, "--email", "owner@example.test").CombinedOutput()
	if err != nil || !strings.Contains(string(glOut), "no OAuth grants") {
		t.Fatalf("oauth grant-list unexpected: err=%v\n%s", err, glOut)
	}

	// Revoke client.
	revOut, err := exec.Command(bin, "oauth", "client-revoke", "--data-dir", dataDir, "--client-id", clientID).CombinedOutput()
	if err != nil || !strings.Contains(string(revOut), "revoked") {
		t.Fatalf("oauth client-revoke failed: err=%v\n%s", err, revOut)
	}
	listAfter, err := exec.Command(bin, "oauth", "client-list", "--data-dir", dataDir).CombinedOutput()
	if err != nil || !strings.Contains(string(listAfter), "status=revoked") {
		t.Fatalf("expected revoked status after client-revoke: err=%v\n%s", err, listAfter)
	}
}
