package records_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
)

func makeSynthJPEG(t *testing.T, w, h int, c color.RGBA) ([]byte, string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:])
}

func TestEvidenceRetakesVersionsAndDerivedTransform(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "retake@example.test",
		DisplayName: "Owner",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := humanActor(ownerAcc)

	imgA, shaA := makeSynthJPEG(t, 120, 80, color.RGBA{200, 200, 200, 255})  // blurry original A
	imgB, shaB := makeSynthJPEG(t, 160, 100, color.RGBA{240, 240, 240, 255}) // clearer retake B
	imgC, shaC := makeSynthJPEG(t, 120, 120, color.RGBA{220, 230, 240, 255}) // separate page C

	// 1. Capture approved receipt with original A.
	tot := int64(2500)
	capRes, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		Files: []records.CaptureFileInput{{
			Filename:     "page1-blurry.jpg",
			DeclaredMime: "image/jpeg",
			Role:         storage.RoleOriginal,
			Reader:       bytes.NewReader(imgA),
		}},
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Photo Shop",
			RecordDate:    "2026-12-20",
			Currency:      "AUD",
			TotalMinor:    &tot,
			Itemisation:   "summary_only",
			PaymentStatus: domain.PaymentPaid,
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: ownerAcc.ID}, AmountMinor: &tot, Provenance: "explicit"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := svc.ApproveRevision(ctx, owner, capRes[0].ID, records.ApproveInput{BaseRevisionID: capRes[0].RevisionID, SkipAI: true})
	if err != nil {
		t.Fatal(err)
	}
	attA := rec.Attachments[0]
	if attA.SHA256 != shaA || !attA.IsPreferred {
		t.Fatalf("unexpected initial attachment A: %+v", attA)
	}

	// 2. Upload retake B superseding A, and separate page C (independent evidence slot).
	attB, err := svc.AttachFile(ctx, owner, records.AttachFileInput{
		CaseID:                 rec.ID,
		Role:                   storage.RoleOriginal,
		SupersedesAttachmentID: attA.ID,
		Filename:               "page1-clear.jpg",
		DeclaredMime:           "image/jpeg",
		Reader:                 bytes.NewReader(imgB),
	})
	if err != nil {
		t.Fatal(err)
	}
	attC, err := svc.AttachFile(ctx, owner, records.AttachFileInput{
		CaseID:       rec.ID,
		Role:         storage.RoleOriginal,
		Filename:     "page2.jpg",
		DeclaredMime: "image/jpeg",
		Reader:       bytes.NewReader(imgC),
	})
	if err != nil {
		t.Fatal(err)
	}

	after, err := svc.GetCase(ctx, owner, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Approved state & total MUST remain unchanged (no duplicate record, no silent ledger mutation!).
	if after.ApprovalState != domain.StateApproved || after.Facts.TotalMinor == nil || *after.Facts.TotalMinor != tot {
		t.Fatalf("retake silently altered approved facts: state=%s total=%v", after.ApprovalState, after.Facts.TotalMinor)
	}
	byID := map[string]domain.Attachment{}
	for _, a := range after.Attachments {
		byID[a.ID] = a
	}
	if byID[attA.ID].IsPreferred || byID[attA.ID].SHA256 != shaA {
		t.Fatalf("older original A should be non-preferred with exact SHA: %+v", byID[attA.ID])
	}
	if !byID[attB.ID].IsPreferred || byID[attB.ID].SupersedesAttachmentID != attA.ID || byID[attB.ID].EvidenceGroupID != byID[attA.ID].EvidenceGroupID || byID[attB.ID].SHA256 != shaB {
		t.Fatalf("retake B should be preferred in A's slot: B=%+v A=%+v", byID[attB.ID], byID[attA.ID])
	}
	if !byID[attC.ID].IsPreferred || byID[attC.ID].EvidenceGroupID == byID[attA.ID].EvidenceGroupID || byID[attC.ID].SHA256 != shaC {
		t.Fatalf("separate page C should be preferred in its own slot: C=%+v", byID[attC.ID])
	}

	// 3. Human can select older original A as preferred again without deleting B!
	if _, err := svc.SelectPreferredAttachment(ctx, owner, rec.ID, attA.ID); err != nil {
		t.Fatal(err)
	}
	afterSel, _ := svc.GetCase(ctx, owner, rec.ID)
	selByID := map[string]domain.Attachment{}
	for _, a := range afterSel.Attachments {
		selByID[a.ID] = a
	}
	if !selByID[attA.ID].IsPreferred || selByID[attB.ID].IsPreferred || !selByID[attC.ID].IsPreferred {
		t.Fatalf("unexpected preferred flags after selecting A: A=%v B=%v C=%v", selByID[attA.ID].IsPreferred, selByID[attB.ID].IsPreferred, selByID[attC.ID].IsPreferred)
	}

	// 4. Non-destructive derived rotate 90° preview from B leaves B untouched on disk.
	derived, err := svc.CreateDerivedImagePreview(ctx, owner, rec.ID, attB.ID, records.DerivedImageTransformInput{
		RotateDeg: 90,
	})
	if err != nil {
		t.Fatalf("CreateDerivedImagePreview failed: %v", err)
	}
	if derived.Role != string(storage.RolePreview) || derived.DerivedFromID != attB.ID || derived.Transform["rotate_deg"] != float64(90) {
		t.Fatalf("unexpected derived preview metadata: %+v", derived)
	}
	// Verify derived dimensions swapped (160x100 -> 100x160).
	_, df, err := svc.OpenAttachment(ctx, owner, rec.ID, derived.ID)
	if err != nil {
		t.Fatal(err)
	}
	dCfg, _, err := image.DecodeConfig(df)
	_ = df.Close()
	if err != nil || dCfg.Width != 100 || dCfg.Height != 160 {
		t.Fatalf("expected rotated 100x160 preview, got %dx%d err=%v", dCfg.Width, dCfg.Height, err)
	}
	// Original B bytes unchanged.
	_, bf, err := svc.OpenAttachment(ctx, owner, rec.ID, attB.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotB, _ := io.ReadAll(bf)
	_ = bf.Close()
	if !bytes.Equal(gotB, imgB) {
		t.Fatalf("original B was mutated by derived transform")
	}

	// 5. Explicit AI redo/enhance can be queued after retake without duplicating record.
	if _, err := svc.QueueAI(ctx, owner, rec.ID, records.RevisionActionInput{BaseRevisionID: afterSel.RevisionID, Comment: "Re-extract using preferred version"}); err != nil {
		t.Fatalf("QueueAI after retake failed: %v", err)
	}
}
