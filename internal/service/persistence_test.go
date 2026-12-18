package service_test

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/service"
	"github.com/arran4/records/internal/storage"
)

func mustRegisterHuman(t *testing.T, svc *service.Service, email, name, password string) *domain.Actor {
	t.Helper()
	acc, err := svc.Bootstrap(context.Background(), service.BootstrapInput{
		Email:       email,
		DisplayName: name,
		Password:    password,
	})
	if err != nil {
		t.Fatalf("Bootstrap(%s): %v", email, err)
	}
	return humanActor(acc)
}

func TestPersistence_TransactionRollbackLeavesNoPartialRows(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 10<<20)
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}
	svc, err := service.New(ctx, sqlDB, blobs, service.Config{LeaseDuration: 2 * time.Minute})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	you := mustRegisterHuman(t, svc, "rollback@example.test", "Rollback User", "secret-pass-123")

	// Force a failure at the final event-insert step inside CaptureCases's transaction.
	if _, err := sqlDB.ExecContext(ctx, `
		CREATE TRIGGER abort_event_insert BEFORE INSERT ON case_events
		WHEN NEW.event_type = 'captured'
		BEGIN
			SELECT RAISE(ABORT, 'simulated mid-transaction failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	_, err = svc.CaptureCases(ctx, you, service.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Should roll back completely",
		Files: []service.CaptureFileInput{
			{Filename: "receipt.txt", DeclaredMime: "text/plain", Reader: bytes.NewReader([]byte("receipt data"))},
		},
	})
	if err == nil {
		t.Fatal("expected CaptureCases to fail due to abort_event_insert trigger")
	}

	for _, tbl := range []string{"cases", "attachments", "case_revisions", "ai_tasks"} {
		var count int
		if err := sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+tbl).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if count != 0 {
			t.Fatalf("expected 0 rows in %s after rollback, got %d", tbl, count)
		}
	}
}

func TestPersistence_ExactAttachmentBytesSurviveCaptureAndRestart(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "records.db")
	blobsDir := filepath.Join(tmp, "blobs")

	openStack := func() (*service.Service, func()) {
		sqlDB, err := db.Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		blobs, err := storage.New(blobsDir, 10<<20)
		if err != nil {
			_ = sqlDB.Close()
			t.Fatalf("open blobs: %v", err)
		}
		svc, err := service.New(ctx, sqlDB, blobs, service.Config{LeaseDuration: 2 * time.Minute})
		if err != nil {
			_ = sqlDB.Close()
			t.Fatalf("new service: %v", err)
		}
		return svc, func() { _ = sqlDB.Close() }
	}

	svc1, close1 := openStack()
	you := mustRegisterHuman(t, svc1, "bytes@example.test", "Byte Keeper", "secret-pass-123")

	rawPayload := []byte("  \t  leading whitespace\r\nmiddle\x00\xffbinary\r\ntrailing whitespace   \n\n")
	captured, err := svc1.CaptureCases(ctx, you, service.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Exact byte preservation check",
		Files: []service.CaptureFileInput{
			{
				Filename:     "raw_evidence.bin",
				DeclaredMime: "application/octet-stream",
				Reader:       bytes.NewReader(rawPayload),
			},
		},
	})
	if err != nil {
		t.Fatalf("CaptureCases: %v", err)
	}
	caseID := captured[0].ID
	attID := captured[0].Attachments[0].ID

	readBytes := func(svc *service.Service) []byte {
		t.Helper()
		_, f, err := svc.OpenAttachment(ctx, you, caseID, attID)
		if err != nil {
			t.Fatalf("OpenAttachment: %v", err)
		}
		defer func() { _ = f.Close() }()
		got, err := io.ReadAll(f)
		if err != nil {
			t.Fatalf("ReadAll attachment: %v", err)
		}
		return got
	}

	if got := readBytes(svc1); !bytes.Equal(got, rawPayload) {
		t.Fatalf("immediate attachment bytes mismatch:\n got: %q\nwant: %q", got, rawPayload)
	}
	close1()

	// Reopen DB + blob store from disk (simulating container/process restart).
	svc2, close2 := openStack()
	defer close2()

	reloadedCase, err := svc2.GetCase(ctx, you, caseID)
	if err != nil {
		t.Fatalf("GetCase after reopen: %v", err)
	}
	if reloadedCase.Attachments[0].SHA256 != captured[0].Attachments[0].SHA256 {
		t.Fatalf("attachment sha256 changed across restart: got %s, want %s", reloadedCase.Attachments[0].SHA256, captured[0].Attachments[0].SHA256)
	}
	if got := readBytes(svc2); !bytes.Equal(got, rawPayload) {
		t.Fatalf("reopened attachment bytes mismatch:\n got: %q\nwant: %q", got, rawPayload)
	}
}
