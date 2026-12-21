package records_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
)

func listBlobFiles(t *testing.T, blobDir string) []string {
	t.Helper()
	var files []string
	for _, sub := range []string{"originals", "previews"} {
		root := filepath.Join(blobDir, sub)
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				rel, _ := filepath.Rel(blobDir, p)
				files = append(files, rel)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	return files
}

func TestAttachmentPreflightCleanupAndErrorClassification(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	blobDir := filepath.Join(tmp, "blobs")
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(blobDir, 1024)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "owner@example.test",
		DisplayName: "Owner",
		Password:    "owner-pass-123",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          ownerAcc.ID,
		DisplayName:        ownerAcc.DisplayName,
		Email:              ownerAcc.Email,
		SelfContactID:      ownerAcc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	otherAcc, err := svc.CreateUser(ctx, owner, records.BootstrapInput{
		Email:       "other@example.test",
		DisplayName: "Other",
		Password:    "other-pass-123",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	other := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          otherAcc.ID,
		DisplayName:        otherAcc.DisplayName,
		Email:              otherAcc.Email,
		SelfContactID:      otherAcc.SelfContactID,
		AllowUncategorized: true,
	}

	// Create one uncategorized case owned by owner with zero attachments.
	created, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:       domain.Scope{Kind: domain.ScopeUncategorized},
		CaptureNote: "Preflight test",
	})
	if err != nil {
		t.Fatal(err)
	}
	caseID := created[0].ID
	revID := created[0].RevisionID

	// 1. Denied access writes ZERO blobs.
	if _, err := svc.AttachFile(ctx, other, records.AttachFileInput{
		CaseID:   caseID,
		Filename: "unauthorized.bin",
		Reader:   bytes.NewReader([]byte("must-not-write-1")),
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unauthorized attach, got %v", err)
	}
	if files := listBlobFiles(t, blobDir); len(files) != 0 {
		t.Fatalf("unauthorized attach wrote blobs: %v", files)
	}

	// 2. Stale BaseRevisionID writes ZERO blobs.
	if _, err := svc.AttachFile(ctx, owner, records.AttachFileInput{
		CaseID:         caseID,
		BaseRevisionID: "stale-rev-id",
		Filename:       "stale.bin",
		Reader:         bytes.NewReader([]byte("must-not-write-2")),
	}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict for stale revision attach, got %v", err)
	}
	if files := listBlobFiles(t, blobDir); len(files) != 0 {
		t.Fatalf("stale attach wrote blobs: %v", files)
	}

	// 3. Invalid DerivedFromID writes ZERO blobs.
	if _, err := svc.AttachFile(ctx, owner, records.AttachFileInput{
		CaseID:        caseID,
		DerivedFromID: "nonexistent-att",
		Filename:      "bad-derived.bin",
		Reader:        bytes.NewReader([]byte("must-not-write-3")),
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation for invalid derived_from_id, got %v", err)
	}
	if files := listBlobFiles(t, blobDir); len(files) != 0 {
		t.Fatalf("invalid derived_from_id attach wrote blobs: %v", files)
	}

	// 4. Shared deduplicated blob survives a failed CaptureCases transaction (e.g. invalid facts).
	sharedBytes := []byte("shared-receipt-evidence-bytes")
	sum := sha256.Sum256(sharedBytes)
	sharedSHA := hex.EncodeToString(sum[:])
	if _, err := svc.AttachFile(ctx, owner, records.AttachFileInput{
		CaseID:         caseID,
		BaseRevisionID: revID,
		Filename:       "shared.txt",
		DeclaredMime:   "text/plain",
		Reader:         bytes.NewReader(sharedBytes),
	}); err != nil {
		t.Fatalf("valid attach failed: %v", err)
	}
	// CaptureCases with invalid facts (blocking validation error: split_enabled on uncategorized) fails AFTER saving blobs.
	uniqueBytes := []byte("unique-orphan-must-be-cleaned")
	_, err = svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Files: []records.CaptureFileInput{
			{Filename: "shared.txt", Reader: bytes.NewReader(sharedBytes)},
			{Filename: "orphan.txt", Reader: bytes.NewReader(uniqueBytes)},
		},
		Facts: &domain.RecordFacts{Currency: "AUD", SplitEnabled: true},
	})
	if err == nil {
		t.Fatal("expected CaptureCases to fail on invalid facts")
	}
	// Shared blob must STILL exist; unique orphan blob must have been cleaned up!
	files := listBlobFiles(t, blobDir)
	wantRel := filepath.Join("originals", sharedSHA[:2], sharedSHA)
	if len(files) != 1 || files[0] != wantRel {
		t.Fatalf("expected only shared blob %q after failed capture, got %v", wantRel, files)
	}

	// 5. Oversized upload returns HTTP 400 validation error; operational I/O failure returns HTTP 500 without leaking paths.
	tokRaw, _, err := svc.CreateAgentToken(ctx, owner, records.CreateAgentTokenInput{
		Name:              "uploader",
		PermissionStories: []string{"upload_receipts"},
	})
	if err != nil {
		t.Fatal(err)
	}
	apiSrv := api.NewServer(svc, api.ServerConfig{MaxUploadBytes: 1024})
	ts := httptest.NewServer(apiSrv)
	defer ts.Close()

	upload := func(data []byte) (int, map[string]any) {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("files", "test.bin")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write(data)
		_ = mw.Close()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/cases", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+tokRaw)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	if _, err := svc.AttachFile(ctx, owner, records.AttachFileInput{
		CaseID:   caseID,
		Filename: "oversized.bin",
		Reader:   bytes.NewReader(bytes.Repeat([]byte("x"), 2048)),
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation for oversized AttachFile, got %v", err)
	}

	st, body := upload(bytes.Repeat([]byte("x"), 2048))
	if st != http.StatusBadRequest || (body["code"] != "file_too_large" && body["code"] != "invalid_attachment") {
		t.Fatalf("expected 400 file_too_large/invalid_attachment for oversized file, got %d %v", st, body)
	}

	// Obstruct blobs/tmp with a regular file so storage.Save hits an operational I/O failure even as root.
	tmpDir := filepath.Join(blobDir, "tmp")
	if err := os.RemoveAll(tmpDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmpDir, []byte("blocker"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, body = upload([]byte("valid-size-io-fail"))
	if st != http.StatusInternalServerError || body["code"] != "internal_error" {
		t.Fatalf("expected 500 internal_error on storage I/O failure, got %d %v", st, body)
	}
	msg, _ := body["message"].(string)
	if strings.Contains(msg, blobDir) || strings.Contains(msg, tmp) {
		t.Fatalf("operational storage error leaked filesystem path: %q", msg)
	}
}
