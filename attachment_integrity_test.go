package records_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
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
	// CaptureCases with invalid facts (blocking validation error: split_enabled on uncategorized) fails in preflight writing ZERO new blobs.
	uniqueBytes := []byte("unique-must-not-be-written")
	_, err = svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Files: []records.CaptureFileInput{
			{Filename: "shared.txt", Reader: bytes.NewReader(sharedBytes)},
			{Filename: "orphan.txt", Reader: bytes.NewReader(uniqueBytes)},
		},
		Facts: &domain.RecordFacts{Currency: "AUD", SplitEnabled: true},
	})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation on invalid facts preflight, got %v", err)
	}
	// Shared blob must STILL exist; unique bytes must never have been written.
	files := listBlobFiles(t, blobDir)
	wantRel := filepath.Join("originals", sharedSHA[:2], sharedSHA)
	if len(files) != 1 || files[0] != wantRel {
		t.Fatalf("expected only shared blob %q after failed capture preflight, got %v", wantRel, files)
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

type syncReader struct {
	onFirstRead func()
	data        []byte
	sent        bool
}

func (r *syncReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		if r.onFirstRead != nil {
			r.onFirstRead()
		}
	}
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestConcurrentAttachmentUploadDoesNotDeleteReferencedBlob(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	blobDir := filepath.Join(tmp, "blobs")
	const maxBytes = 1024

	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(blobDir, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "owner-race@example.test",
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

	sharedBytes := []byte("concurrent-shared-evidence-bytes-must-survive")
	aFile1Saved := make(chan struct{})
	bFile1Saved := make(chan struct{})
	aDone := make(chan struct{})

	errChA := make(chan error, 1)
	go func() {
		defer close(aDone)
		_, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
			Scope:       domain.Scope{Kind: domain.ScopeUncategorized},
			CaptureNote: "writer-A-will-fail",
			Files: []records.CaptureFileInput{
				{Filename: "shared.txt", DeclaredMime: "text/plain", Reader: bytes.NewReader(sharedBytes)},
				{
					Filename:     "too-big.bin",
					DeclaredMime: "application/octet-stream",
					Reader: &syncReader{
						onFirstRead: func() {
							close(aFile1Saved)
							<-bFile1Saved
						},
						data: bytes.Repeat([]byte("z"), maxBytes+16),
					},
				},
			},
		})
		errChA <- err
	}()

	<-aFile1Saved
	casesB, errB := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:       domain.Scope{Kind: domain.ScopeUncategorized},
		CaptureNote: "writer-B-will-commit",
		Files: []records.CaptureFileInput{
			{Filename: "shared.txt", DeclaredMime: "text/plain", Reader: bytes.NewReader(sharedBytes)},
			{
				Filename:     "second.txt",
				DeclaredMime: "text/plain",
				Reader: &syncReader{
					onFirstRead: func() {
						close(bFile1Saved)
						<-aDone
					},
					data: []byte("second-file"),
				},
			},
		},
	})
	if errA := <-errChA; !errors.Is(errA, domain.ErrValidation) {
		t.Fatalf("expected goroutine A to fail with ErrValidation (too large), got %v", errA)
	}
	if errB != nil {
		t.Fatalf("expected goroutine B to commit, got %v", errB)
	}
	if len(casesB) != 1 || len(casesB[0].Attachments) != 2 {
		t.Fatalf("unexpected committed case B: %+v", casesB)
	}
	var sharedAttID string
	for _, a := range casesB[0].Attachments {
		if a.Name == "shared.txt" {
			sharedAttID = a.ID
			break
		}
	}
	if sharedAttID == "" {
		t.Fatalf("missing shared.txt attachment on case B: %+v", casesB[0].Attachments)
	}

	_, f, err := svc.OpenAttachment(ctx, owner, casesB[0].ID, sharedAttID)
	if err != nil {
		t.Fatalf("committed attachment blob missing after concurrent failure: %v", err)
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read attachment: %v", err)
	}
	if !bytes.Equal(got, sharedBytes) {
		t.Fatalf("attachment content mismatch: got %q want %q", got, sharedBytes)
	}
}

func TestConcurrentAttachFileRevisionConflictDoesNotDeleteDeduplicatedBlob(t *testing.T) {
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
		Email:       "owner-attach-race@example.test",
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

	created, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:       domain.Scope{Kind: domain.ScopeUncategorized},
		CaptureNote: "target-for-attach",
	})
	if err != nil {
		t.Fatal(err)
	}
	caseID := created[0].ID
	initialRev := created[0].RevisionID

	sharedBytes := []byte("attach-vs-capture-shared-evidence")
	attachStarted := make(chan struct{})
	releaseAttach := make(chan struct{})
	attachDone := make(chan struct{})
	errCh := make(chan error, 1)

	go func() {
		defer close(attachDone)
		_, err := svc.AttachFile(ctx, owner, records.AttachFileInput{
			CaseID:         caseID,
			BaseRevisionID: initialRev,
			Filename:       "shared.txt",
			DeclaredMime:   "text/plain",
			Reader: &syncReader{
				onFirstRead: func() {
					close(attachStarted)
					<-releaseAttach
				},
				data: sharedBytes,
			},
		})
		errCh <- err
	}()

	<-attachStarted
	// Advance case revision while AttachFile is mid-upload so AttachFile fails with ErrConflict inside withTx.
	if _, err := svc.SaveDraft(ctx, owner, caseID, records.RevisionActionInput{
		BaseRevisionID: initialRev,
		Facts:          &domain.RecordFacts{Currency: "AUD", DocumentKind: domain.KindDocument},
	}); err != nil {
		t.Fatalf("advance revision: %v", err)
	}
	// Let AttachFile finish saving the blob and fail its transaction with revision_conflict.
	close(releaseAttach)
	<-attachDone
	if err := <-errCh; !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected AttachFile to fail with ErrConflict, got %v", err)
	}

	// Now CaptureCases deduplicates the exact same blob and commits.
	casesB, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:       domain.Scope{Kind: domain.ScopeUncategorized},
		CaptureNote: "capture-dedup-after-conflict",
		Files: []records.CaptureFileInput{
			{Filename: "shared.txt", DeclaredMime: "text/plain", Reader: bytes.NewReader(sharedBytes)},
		},
	})
	if err != nil {
		t.Fatalf("CaptureCases failed: %v", err)
	}
	_, f, err := svc.OpenAttachment(ctx, owner, casesB[0].ID, casesB[0].Attachments[0].ID)
	if err != nil {
		t.Fatalf("open deduplicated attachment failed: %v", err)
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, sharedBytes) {
		t.Fatalf("attachment content mismatch: got %q want %q", got, sharedBytes)
	}
}
