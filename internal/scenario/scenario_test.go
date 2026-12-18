package scenario_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"testing"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/scenario"
	"golang.org/x/tools/txtar"
)

func TestDogfoodScenarioApplyAndVerify(t *testing.T) {
	ctx := context.Background()
	ar, err := scenario.LoadDefaultDogfood()
	if err != nil {
		t.Fatalf("LoadDefaultDogfood: %v", err)
	}
	loaded, err := scenario.Apply(ctx, ar)
	if err != nil {
		t.Fatalf("Apply dogfood: %v", err)
	}
	tmpDir := loaded.TempDir
	defer loaded.Cleanup()

	if err := loaded.Verify(ctx); err != nil {
		t.Fatalf("Verify dogfood: %v", err)
	}
	if _, err := os.Stat(tmpDir); err != nil {
		t.Fatalf("expected temp dir %s to exist before Cleanup: %v", tmpDir, err)
	}
	loaded.Cleanup()
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Fatalf("expected temp dir %s removed after Cleanup", tmpDir)
	}
}

func TestValidateLoopbackAddr(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:8080", "127.0.0.1:0", "localhost:9000", "[::1]:8080"} {
		if err := scenario.ValidateLoopbackAddr(ok); err != nil {
			t.Fatalf("expected %q allowed, got %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:8080", ":8080", "192.168.1.10:8080"} {
		if err := scenario.ValidateLoopbackAddr(bad); err == nil {
			t.Fatalf("expected %q rejected as non-loopback", bad)
		}
	}
}

func TestScenarioPreservesExactAttachmentBytes(t *testing.T) {
	ctx := context.Background()
	wantRaw := "  leading spaces\r\nsecond line\t\r\n\ntrailing whitespace   \n"
	archive := &txtar.Archive{
		Files: []txtar.File{
			{
				Name: "evidence.txt",
				Data: []byte(wantRaw),
			},
			{
				Name: "scenario.json",
				Data: []byte(`{
  "name": "exact-bytes",
  "users": [
    {"ref": "you", "email": "you@example.test", "display_name": "You", "password": "password123"}
  ],
  "cases": [
    {
      "ref": "c1",
      "actor_ref": "you",
      "scope_kind": "uncategorized",
      "processing_mode": "human_only",
      "capture_note": "Byte check",
      "files": [{"archive_name": "evidence.txt", "filename": "evidence.txt", "mime_type": "text/plain"}]
    }
  ]
}`),
			},
		},
	}

	loaded, err := scenario.Apply(ctx, archive)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	defer loaded.Cleanup()

	c := loaded.Cases["c1"]
	if c == nil || len(c.Attachments) != 1 {
		t.Fatalf("expected 1 attachment on c1, got %+v", c)
	}
	acc := loaded.Users["you"].Account
	youActor := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            acc.IsAdmin,
	}
	_, f, err := loaded.Service.OpenAttachment(ctx, youActor, c.ID, c.Attachments[0].ID)
	if err != nil {
		t.Fatalf("OpenAttachment: %v", err)
	}
	defer func() { _ = f.Close() }()
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, []byte(wantRaw)) {
		t.Fatalf("scenario attachment bytes trimmed or altered:\n got: %q\nwant: %q", string(got), wantRaw)
	}
}
