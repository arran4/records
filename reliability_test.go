package records_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
)

func TestAtomicIdempotency_ConcurrentClaimsAndAbort(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	const (
		actorID = "actor-1"
		op      = "captureCase"
		key     = "idem-race-1"
	)
	hash := records.HashIdempotencyPayload(map[string]any{"vendor": "Aldi", "total": 1234})
	otherHash := records.HashIdempotencyPayload(map[string]any{"vendor": "Coles", "total": 5678})

	// 1. Synchronized goroutines race to claim the same key; exactly 1 wins.
	const n = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	var winners, inProgress atomic.Int32
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			replay, _, _, err := svc.ClaimIdempotency(ctx, actorID, op, key, hash)
			if err == nil && !replay {
				winners.Add(1)
				return
			}
			var apiErr *domain.APIError
			if errors.As(err, &apiErr) && apiErr.Code == "idempotency_in_progress" {
				inProgress.Add(1)
			} else {
				t.Errorf("unexpected error in race: replay=%v err=%v", replay, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if winners.Load() != 1 || inProgress.Load() != n-1 {
		t.Fatalf("expected 1 winner and %d in_progress, got winners=%d in_progress=%d", n-1, winners.Load(), inProgress.Load())
	}

	// 2. Abort releases in_progress claim so retry can win again.
	svc.AbortIdempotency(ctx, actorID, op, key)
	replay, _, _, err := svc.ClaimIdempotency(ctx, actorID, op, key, hash)
	if err != nil || replay {
		t.Fatalf("expected clean claim after abort, got replay=%v err=%v", replay, err)
	}

	// 3. Complete persists response and subsequent retries replay identically.
	if err := svc.CompleteIdempotency(ctx, actorID, op, key, hash, 201, map[string]any{"id": "rec-1"}); err != nil {
		t.Fatalf("CompleteIdempotency: %v", err)
	}
	replay, code, body, err := svc.ClaimIdempotency(ctx, actorID, op, key, hash)
	if err != nil || !replay || code != 201 || body != `{"id":"rec-1"}` {
		t.Fatalf("unexpected replay: replay=%v code=%d body=%s err=%v", replay, code, body, err)
	}

	// 4. Reusing key with different payload returns idempotency_conflict.
	if _, _, _, err := svc.ClaimIdempotency(ctx, actorID, op, key, otherHash); !errors.Is(err, domain.ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}
}

func TestSemanticDuplicateDetection_ScopeAndCaptureOnlySafety(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "dedup-owner@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	other, err := svc.CreateUser(ctx, ownerActor, records.BootstrapInput{
		Email:       "dedup-other@example.test",
		DisplayName: "Other",
		Password:    "secret1234",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	otherActor := humanActor(other)

	receiptBytes := []byte("UNIQUE RECEIPT CONTENT FOR DEDUP TEST")
	sum := sha256.Sum256(receiptBytes)
	receiptSHA := hex.EncodeToString(sum[:])

	total := int64(4250)
	c1s, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Files: []records.CaptureFileInput{
			{Filename: "r1.txt", DeclaredMime: "text/plain", Reader: bytes.NewReader(receiptBytes), Role: storage.RoleOriginal},
		},
		Facts: &domain.RecordFacts{
			Title:        "Original Grocery Run",
			DocumentKind: domain.KindReceipt,
			VendorName:   "Fresh Mart",
			RecordDate:   "2026-04-10",
			Currency:     "AUD",
			TotalMinor:   &total,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c1 := c1s[0]

	// Seed a human_only record and an unrelated user record with matching facts.
	if _, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeHumanOnly,
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			VendorName:   "Private Shop",
			RecordDate:   "2026-04-11",
			Currency:     "AUD",
			TotalMinor:   &total,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CaptureCases(ctx, otherActor, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			VendorName:   "Fresh Mart",
			RecordDate:   "2026-04-10",
			Currency:     "AUD",
			TotalMinor:   &total,
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Exact SHA-256 duplicate match inside owner's scope (never includes other user's record).
	exact, err := svc.FindPotentialDuplicates(ctx, ownerActor, "", nil, []string{receiptSHA})
	if err != nil || len(exact) != 1 || exact[0].RecordID != c1.ID || exact[0].MatchKind != "exact_evidence_sha256" {
		t.Fatalf("unexpected exact duplicate matches: %+v err=%v", exact, err)
	}

	// Candidate fact match (case-insensitive trimmed vendor + date + currency + total).
	cand, err := svc.FindPotentialDuplicates(ctx, ownerActor, "", &domain.RecordFacts{
		VendorName: "  fresh mart ",
		RecordDate: "2026-04-10",
		Currency:   "aud",
		TotalMinor: &total,
	}, nil)
	if err != nil || len(cand) != 1 || cand[0].RecordID != c1.ID || cand[0].MatchKind != "candidate_facts" {
		t.Fatalf("unexpected candidate duplicate matches: %+v err=%v", cand, err)
	}

	// Capture-only token MUST receive zero duplicates (no read leakage).
	capTok, _, err := svc.CreateAgentToken(ctx, ownerActor, records.CreateAgentTokenInput{
		Name:   "capture-only",
		Scopes: []string{domain.ScopeCasesCapture},
	})
	if err != nil {
		t.Fatal(err)
	}
	capActor, err := svc.AuthenticateBearerToken(ctx, capTok)
	if err != nil {
		t.Fatal(err)
	}
	leaked, err := svc.FindPotentialDuplicates(ctx, capActor, "", &domain.RecordFacts{
		VendorName: "Fresh Mart",
		RecordDate: "2026-04-10",
		Currency:   "AUD",
		TotalMinor: &total,
	}, []string{receiptSHA})
	if err != nil || len(leaked) != 0 {
		t.Fatalf("capture-only token leaked duplicates: %+v err=%v", leaked, err)
	}

	// Read-authorized agent MUST NOT see human_only duplicate.
	roTok, _, err := svc.CreateAgentToken(ctx, ownerActor, records.CreateAgentTokenInput{
		Name:   "reader",
		Scopes: []string{domain.ScopeCasesRead},
	})
	if err != nil {
		t.Fatal(err)
	}
	roActor, err := svc.AuthenticateBearerToken(ctx, roTok)
	if err != nil {
		t.Fatal(err)
	}
	hoLeak, err := svc.FindPotentialDuplicates(ctx, roActor, "", &domain.RecordFacts{
		VendorName: "Private Shop",
		RecordDate: "2026-04-11",
		Currency:   "AUD",
		TotalMinor: &total,
	}, nil)
	if err != nil || len(hoLeak) != 0 {
		t.Fatalf("agent leaked human_only duplicate: %+v err=%v", hoLeak, err)
	}
}

func TestOnlineBackupAndIsolatedRestore(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	svc, err := records.Open(ctx, records.OpenOptions{
		DatabasePath:   filepath.Join(srcDir, "records.db"),
		BlobsPath:      filepath.Join(srcDir, "blobs"),
		MaxUploadBytes: 10 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "backup@example.test",
		DisplayName: "Backup Owner",
		Password:    "strongpass123",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)

	origBytes := []byte("ORIGINAL RECEIPT EVIDENCE BYTES 12345")
	origSum := sha256.Sum256(origBytes)
	origSHA := hex.EncodeToString(origSum[:])

	caps, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Files: []records.CaptureFileInput{
			{Filename: "evidence.txt", DeclaredMime: "text/plain", Reader: bytes.NewReader(origBytes), Role: storage.RoleOriginal},
		},
		Facts: &domain.RecordFacts{DocumentKind: domain.KindReceipt, VendorName: "Backup Store"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := caps[0]

	// Concurrent write during online backup.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 5; i++ {
			_, _ = svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
				Scope: domain.Scope{Kind: domain.ScopeUncategorized},
				Facts: &domain.RecordFacts{DocumentKind: domain.KindDocument, VendorName: "Concurrent"},
			})
		}
	}()

	archivePath := filepath.Join(t.TempDir(), "records-backup.tar.gz")
	manifest, err := svc.BackupToArchive(ctx, archivePath)
	<-done
	if err != nil {
		t.Fatalf("BackupToArchive: %v", err)
	}
	if manifest.DBSHA256 == "" || len(manifest.Blobs) != 1 || manifest.Blobs[0].SHA256 != origSHA {
		t.Fatalf("unexpected backup manifest: %+v", manifest)
	}

	// Refuse restore into non-empty directory.
	nonEmpty := t.TempDir()
	_ = os.WriteFile(filepath.Join(nonEmpty, "keep.txt"), []byte("x"), 0o600)
	if _, err := records.RestoreFromArchive(ctx, archivePath, nonEmpty); err == nil {
		t.Fatal("expected RestoreFromArchive to refuse non-empty directory")
	}

	// Restore into a fresh isolated directory and verify login + exact attachment bytes.
	restoreDir := filepath.Join(t.TempDir(), "restored")
	restoredManifest, err := records.RestoreFromArchive(ctx, archivePath, restoreDir)
	if err != nil {
		t.Fatalf("RestoreFromArchive: %v", err)
	}
	if restoredManifest.DBSHA256 != manifest.DBSHA256 {
		t.Fatalf("restored manifest mismatch")
	}

	rSvc, err := records.Open(ctx, records.OpenOptions{
		DatabasePath:   filepath.Join(restoreDir, "records.db"),
		BlobsPath:      filepath.Join(restoreDir, "blobs"),
		MaxUploadBytes: 10 << 20,
	})
	if err != nil {
		t.Fatalf("open restored service: %v", err)
	}
	defer rSvc.Close()

	_, _, acc, err := rSvc.Login(ctx, "backup@example.test", "strongpass123")
	if err != nil {
		t.Fatalf("login on restored instance failed: %v", err)
	}
	rOwner := humanActor(acc)
	_, f, err := rSvc.OpenAttachment(ctx, rOwner, rec.ID, rec.Attachments[0].ID)
	if err != nil {
		t.Fatalf("OpenAttachment on restored instance failed: %v", err)
	}
	gotBytes, _ := io.ReadAll(f)
	_ = f.Close()
	if !bytes.Equal(gotBytes, origBytes) {
		t.Fatalf("restored attachment bytes mismatch: got %q want %q", gotBytes, origBytes)
	}

	// Tampered archive checksum must be rejected.
	badArchive := filepath.Join(t.TempDir(), "tampered.tar.gz")
	if err := tamperBackupArchive(archivePath, badArchive); err != nil {
		t.Fatalf("tamper archive: %v", err)
	}
	if _, err := records.RestoreFromArchive(ctx, badArchive, filepath.Join(t.TempDir(), "bad-restore")); err == nil {
		t.Fatal("expected tampered archive restore to fail checksum verification")
	}
}

func tamperBackupArchive(src, dst string) error {
	sf, err := os.Open(src)
	if err != nil {
		return err
	}
	defer sf.Close()
	gr, err := gzip.NewReader(sf)
	if err != nil {
		return err
	}
	defer gr.Close()
	tr := tar.NewReader(gr)

	df, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer df.Close()
	gw := gzip.NewWriter(df)
	tw := tar.NewWriter(gw)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		if hdr.Name == "db.sqlite" && len(b) > 0 {
			b[len(b)-1] ^= 0xff
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := tw.Write(b); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gw.Close()
}
