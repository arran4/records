//go:build unix

package mcpserver_test

import (
	"context"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/domain"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestLocalPathRejectsFIFOWithoutBlocking(t *testing.T) {
	svc, human, token, _ := setupMCPFixture(t)
	ctx := t.Context()
	created, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
		Scope:       domain.Scope{Kind: domain.ScopeUncategorized},
		CaptureNote: "FIFO target case",
	})
	if err != nil || len(created) != 1 {
		t.Fatalf("create target case: %v", err)
	}
	fifo := filepath.Join(t.TempDir(), "pipe.png")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	actor, err := svc.AuthenticateBearerToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	cT, sT := mcp.NewInMemoryTransports()
	sctx, cancel := context.WithCancel(api.WithActor(ctx, actor))
	defer cancel()
	go func() { _ = mcpserver.NewLocalServer(svc).Run(sctx, sT) }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "fifo-test", Version: "1"}, nil).Connect(ctx, cT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"records_capture_case", map[string]any{"files": []any{map[string]any{"path": fifo}}}},
		{"records_upload_attachment", map[string]any{"case_id": created[0].ID, "path": fifo}},
	} {
		done := make(chan string, 1)
		go func() {
			done <- callExpectError(t, session, call.name, call.args)
		}()
		select {
		case msg := <-done:
			if !strings.Contains(msg, "regular file") {
				t.Fatalf("%s on FIFO returned unexpected error: %s", call.name, msg)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s blocked on FIFO", call.name)
		}
	}
}
