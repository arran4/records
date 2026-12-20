package api_test

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// The Go SDK currently proposes 2025-06-18 by default. Check the explicit
// 2025-11-25 initialization independently; this is not a hosted-client test.
func TestMCPStreamableHTTPProtocol20251125(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", false)
	req, err := http.NewRequest(http.MethodPost, env.srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"protocol-fixture","version":"1"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+env.manualTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d", resp.StatusCode)
	}

	var msg struct {
		Result struct {
			ProtocolVersion string
			ServerInfo      struct{ Name, Title string }
		}
		Error *struct{ Code int }
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		// Streamable HTTP permits a JSON body or an SSE message for this response.
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			t.Fatal("initialize returned neither JSON nor SSE")
		}
		sc := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
		for sc.Scan() {
			line, ok := strings.CutPrefix(sc.Text(), "data:")
			if !ok || strings.TrimSpace(line) == "" {
				continue
			}
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				t.Fatal(err)
			}
			break
		}
		if err := sc.Err(); err != nil {
			t.Fatal(err)
		}
	} else if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
		t.Fatal(err)
	}
	if msg.Error != nil || msg.Result.ProtocolVersion != "2025-11-25" || msg.Result.ServerInfo.Name != "records" || msg.Result.ServerInfo.Title != "Records" {
		t.Fatalf("unexpected initialize response: %+v", msg)
	}
}
