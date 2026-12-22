package records_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"net/url"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
)

// makePNGHeaderBomb builds a tiny valid PNG header claiming oversized width x height
// so image.DecodeConfig catches it without ever allocating gigabytes of memory.
func makePNGHeaderBomb(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	var ihdr bytes.Buffer
	_ = binary.Write(&ihdr, binary.BigEndian, w)
	_ = binary.Write(&ihdr, binary.BigEndian, h)
	ihdr.Write([]byte{8, 2, 0, 0, 0}) // 8-bit RGB
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(ihdr.Len()))
	buf.Write(lenBuf[:])
	buf.WriteString("IHDR")
	buf.Write(ihdr.Bytes())
	crc := crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr.Bytes()...))
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc)
	buf.Write(crcBuf[:])
	return buf.Bytes()
}

func TestV040Hardening_AuthRevocationBoundsAndBatchTx(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "hard@example.test",
		DisplayName: "Owner",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := humanActor(ownerAcc)

	readOnlyTok, _, err := svc.CreateAgentToken(ctx, owner, records.CreateAgentTokenInput{
		Name:   "ro-agent",
		Scopes: []string{domain.ScopeCasesRead, domain.ScopeAttachmentsRead},
	})
	if err != nil {
		t.Fatal(err)
	}
	roAgent, _ := svc.AuthenticateBearerToken(ctx, readOnlyTok)

	fullTok, fullMeta, err := svc.CreateAgentToken(ctx, owner, records.CreateAgentTokenInput{
		Name:   "full-agent",
		Scopes: records.AllAgentScopes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	fullAgent, _ := svc.AuthenticateBearerToken(ctx, fullTok)

	// Capture normal record with a real image attachment.
	rawText := []byte("evidence bytes for revocation check")
	capRes, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Revocation test receipt",
		Files: []records.CaptureFileInput{{
			Filename:     "r.txt",
			DeclaredMime: "text/plain",
			Reader:       bytes.NewReader(rawText),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := capRes[0]
	attID := rec.Attachments[0].ID

	// 1. Read-only agent token MUST NOT mutate information requests or batch queue.
	if _, err := svc.CreateInformationRequest(ctx, roAgent, rec.ID, records.CreateInformationRequestInput{Question: "nope"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for read-only agent CreateInformationRequest, got %v", err)
	}
	reqOK, err := svc.CreateInformationRequest(ctx, fullAgent, rec.ID, records.CreateInformationRequestInput{Question: "valid?"})
	if err != nil {
		t.Fatalf("full agent CreateInformationRequest failed: %v", err)
	}
	if _, err := svc.ResolveInformationRequest(ctx, roAgent, rec.ID, reqOK.ID, records.ResolveInformationRequestInput{Resolve: true}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for read-only agent ResolveInformationRequest, got %v", err)
	}
	if _, err := svc.BatchReprocessRecords(ctx, roAgent, records.BatchReprocessInput{}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for read-only agent BatchReprocessRecords, got %v", err)
	}

	// 2. Signed download URL issued by an agent MUST be invalidated immediately when the token is revoked.
	dl, err := svc.PrepareEvidenceDownload(ctx, fullAgent, rec.ID, attID)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(dl.DownloadURL)
	if err != nil {
		t.Fatal(err)
	}
	sig := parsed.Query().Get("sig")
	if _, f, err := svc.OpenEvidenceDownload(ctx, dl.DownloadID, sig); err != nil {
		t.Fatalf("expected active signed download to open: %v", err)
	} else {
		_ = f.Close()
	}
	if err := svc.RevokeAgentToken(ctx, owner, fullMeta.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.OpenEvidenceDownload(ctx, dl.DownloadID, sig); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized after issuing agent token revocation, got %v", err)
	}

	// 3. Decompression-bomb PNG header rejected cleanly before image.Decode allocation.
	bomb := makePNGHeaderBomb(20000, 20000)
	bombAtt, err := svc.AttachFile(ctx, owner, records.AttachFileInput{
		CaseID:       rec.ID,
		Role:         storage.RoleOriginal,
		Filename:     "bomb.png",
		DeclaredMime: "image/png",
		Reader:       bytes.NewReader(bomb),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateDerivedImagePreview(ctx, owner, rec.ID, bombAtt.ID, records.DerivedImageTransformInput{RotateDeg: 90}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation rejecting oversized image bomb, got %v", err)
	}

	// 4. Archived records reject info requests, retakes, preferred selection, and derived previews.
	archived, err := svc.ArchiveOrReject(ctx, owner, rec.ID, records.ArchiveOrRejectInput{
		BaseRevisionID: rec.RevisionID,
		Action:         "archive",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateInformationRequest(ctx, owner, archived.ID, records.CreateInformationRequestInput{Question: "after archive"}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict on archived CreateInformationRequest, got %v", err)
	}
	if _, err := svc.SelectPreferredAttachment(ctx, owner, archived.ID, attID); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict on archived SelectPreferredAttachment, got %v", err)
	}
	if _, err := svc.CreateDerivedImagePreview(ctx, owner, archived.ID, attID, records.DerivedImageTransformInput{RotateDeg: 90}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict on archived CreateDerivedImagePreview, got %v", err)
	}
	if _, err := svc.AttachFile(ctx, owner, records.AttachFileInput{
		CaseID:                 archived.ID,
		Role:                   storage.RoleOriginal,
		SupersedesAttachmentID: attID,
		Filename:               "retake-after-archive.txt",
		Reader:                 bytes.NewReader([]byte("nope")),
	}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict on archived retake, got %v", err)
	}
}

func TestEndToEnd_ManualUploadToAIProcessingToHumanApproval(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "e2e@example.test",
		DisplayName: "Owner",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := humanActor(ownerAcc)
	agentTok, _, err := svc.CreateAgentToken(ctx, owner, records.CreateAgentTokenInput{
		Name:   "e2e-agent",
		Scopes: records.AllAgentScopes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	agent, _ := svc.AuthenticateBearerToken(ctx, agentTok)

	// 1. Manual web upload (evidence-only, normal mode -> ai_queued).
	origBytes := []byte("CORNER GROCER\n2026-12-22\nMilk 2L 4.50\nTOTAL AUD 4.50")
	sum := sha256.Sum256(origBytes)
	wantSHA := hex.EncodeToString(sum[:])
	webCtx := records.WithProvenance(ctx, domain.Provenance{Channel: "web"})
	capRes, err := svc.CaptureCases(webCtx, owner, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Uploaded from phone browser",
		Files: []records.CaptureFileInput{{
			Filename:     "grocer.txt",
			DeclaredMime: "text/plain",
			Source:       "web",
			Reader:       bytes.NewReader(origBytes),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := &capRes[0]
	if rec.LifecycleStage != domain.LifecycleAIQueued || !rec.AIEligible {
		t.Fatalf("expected ai_queued & ai_eligible, got %s / %v", rec.LifecycleStage, rec.AIEligible)
	}

	// 2. Targeted processing directly by record_id claims the task.
	prep, err := svc.PrepareRecordForAIProcessing(ctx, agent, rec.ID, records.ClaimAITaskInput{})
	if err != nil || !prep.Claimed || prep.LeaseID == "" {
		t.Fatalf("PrepareRecordForAIProcessing failed: err=%v prep=%+v", err, prep)
	}
	if prep.Record.LifecycleStage != domain.LifecycleProcessing {
		t.Fatalf("expected processing stage while leased, got %s", prep.Record.LifecycleStage)
	}

	// 3. Agent reads evidence via signed download link and verifies exact SHA-256.
	dl, err := svc.PrepareEvidenceDownload(ctx, agent, rec.ID, prep.Evidence[0].AttachmentID)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(dl.DownloadURL)
	_, f, err := svc.OpenEvidenceDownload(ctx, dl.DownloadID, u.Query().Get("sig"))
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, _ := io.ReadAll(f)
	_ = f.Close()
	gotSum := sha256.Sum256(gotBytes)
	if hex.EncodeToString(gotSum[:]) != wantSHA || !strings.EqualFold(dl.SHA256, wantSHA) {
		t.Fatalf("SHA mismatch: got %s want %s", hex.EncodeToString(gotSum[:]), wantSHA)
	}

	// 4. Agent submits proposal with title, observed/normalized item names, and mcp_http provenance.
	tot := int64(450)
	mcpCtx := records.WithProvenance(ctx, domain.Provenance{Channel: "mcp_http", ClientName: "agy-e2e"})
	prop, err := svc.SubmitProposal(mcpCtx, agent, rec.ID, records.SubmitProposalInput{
		BaseRevisionID:      prep.RevisionID,
		LeaseID:             prep.LeaseID,
		Model:               "e2e-vision-model",
		SourceAttachmentIDs: []string{prep.Evidence[0].AttachmentID},
		Facts: domain.RecordFacts{
			Title:         "Corner Grocer milk",
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Corner Grocer",
			RecordDate:    "2026-12-22",
			Currency:      "AUD",
			TotalMinor:    &tot,
			Itemisation:   "complete",
			PaymentStatus: domain.PaymentPaid,
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: ownerAcc.ID}, AmountMinor: &tot, Provenance: "explicit"}},
			Lines: []domain.LineItem{{
				ObservedDescription: "MLK 2L",
				NormalizedName:      "Milk 2L",
				Quantity:            "1",
				LineTotalMinor:      &tot,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if prop.LifecycleStage != domain.LifecycleReadyForReview {
		t.Fatalf("expected ready_for_review, got %s", prop.LifecycleStage)
	}
	if prop.CaptureProvenance == nil || prop.CaptureProvenance.Channel != "web" || prop.LastProcessingProvenance == nil || prop.LastProcessingProvenance.Channel != "mcp_http" {
		t.Fatalf("unexpected provenance: cap=%+v proc=%+v", prop.CaptureProvenance, prop.LastProcessingProvenance)
	}

	// 5. Human approves.
	approved, err := svc.ApproveRevision(webCtx, owner, rec.ID, records.ApproveInput{BaseRevisionID: prop.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if approved.LifecycleStage != domain.LifecycleApproved || approved.ApprovedAt == "" {
		t.Fatalf("expected approved lifecycle with ApprovedAt populated, got stage=%s approved_at=%q", approved.LifecycleStage, approved.ApprovedAt)
	}
}
