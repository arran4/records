package records

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"path/filepath"
	"strings"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
)

const (
	maxImageSourceBytes     = 25 << 20
	maxImageDecodeDimension = 12000
	maxImageDecodePixels    = 48_000_000
)

type CropBox struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

type DerivedImageTransformInput struct {
	RotateDeg int      `json:"rotate_deg,omitempty"` // 0, 90, 180, or 270
	Crop      *CropBox `json:"crop,omitempty"`       // optional normalized [0,1] rectangle
}

func attachmentFromRow(id, caseID, role, derivedFrom, evGroup, supersedes string, isPref int64, transformJSON, name, mime string, size int64, sha, source, uploadedBy, createdAt string) domain.Attachment {
	att := domain.Attachment{
		ID:                     id,
		CaseID:                 caseID,
		Role:                   role,
		DerivedFromID:          derivedFrom,
		EvidenceGroupID:        evGroup,
		SupersedesAttachmentID: supersedes,
		IsPreferred:            isPref != 0,
		Name:                   name,
		MimeType:               mime,
		SizeBytes:              size,
		SHA256:                 sha,
		Source:                 source,
		UploadedByActorID:      uploadedBy,
		CreatedAt:              createdAt,
	}
	if att.EvidenceGroupID == "" {
		att.EvidenceGroupID = att.ID
	}
	if transformJSON != "" && transformJSON != "{}" {
		var tf map[string]any
		if json.Unmarshal([]byte(transformJSON), &tf) == nil && len(tf) > 0 {
			att.Transform = tf
		}
	}
	return att
}

// SelectPreferredAttachment marks an existing original attachment as the preferred
// version within its logical evidence slot without deleting or altering any originals.
func (s *Records) SelectPreferredAttachment(ctx context.Context, actor *domain.Actor, caseID, attachmentID string) (*domain.Attachment, error) {
	if err := requireScope(actor, domain.ScopeCasesCapture); err != nil {
		return nil, err
	}
	var out *domain.Attachment
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		if _, _, err := requireCaseVisible(ctx, q, actor, caseID); err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, q, caseID)
		if err != nil {
			return err
		}
		if state.ApprovalState == domain.StateArchived {
			return domain.ConflictError("case_archived", "record is archived", nil)
		}
		row, err := q.GetAttachmentByIDAndCase(ctx, sqlc.GetAttachmentByIDAndCaseParams{
			ID:     attachmentID,
			CaseID: caseID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFoundError("attachment not found")
		}
		if err != nil {
			return err
		}
		if row.Role != string(storage.RoleOriginal) {
			return domain.ValidationError("not_original", "only original attachments can be marked preferred for an evidence slot", nil)
		}
		slotID := row.EvidenceGroupID
		if slotID == "" {
			slotID = row.ID
			if err := q.SetAttachmentEvidenceGroup(ctx, sqlc.SetAttachmentEvidenceGroupParams{
				EvidenceGroupID: slotID,
				CaseID:          caseID,
				ID:              row.ID,
			}); err != nil {
				return err
			}
		}
		if err := q.ClearPreferredInEvidenceGroup(ctx, sqlc.ClearPreferredInEvidenceGroupParams{
			CaseID:          caseID,
			EvidenceGroupID: slotID,
		}); err != nil {
			return err
		}
		if err := q.SetAttachmentPreferred(ctx, sqlc.SetAttachmentPreferredParams{
			CaseID: caseID,
			ID:     row.ID,
		}); err != nil {
			return err
		}
		now := nowUTC()
		curRev, _ := q.GetCaseCurrentRevisionID(ctx, caseID)
		if err := s.appendEventTx(ctx, q, caseID, curRev, "", actor, "preferred_evidence_selected", "", map[string]any{
			"attachment_id":     row.ID,
			"evidence_group_id": slotID,
		}, now); err != nil {
			return err
		}
		att := attachmentFromRow(
			row.ID, row.CaseID, row.Role, row.DerivedFromID.String,
			slotID, row.SupersedesAttachmentID.String, 1, row.TransformJson,
			row.DisplayName, row.MimeType, row.SizeBytes, row.Sha256,
			row.Source, row.UploadedByActorID, row.CreatedAt,
		)
		out = &att
		return nil
	})
	return out, err
}

// CreateDerivedImagePreview produces a non-destructive rotated and/or cropped derived
// preview attachment pointing to the immutable source original via derived_from_id.
func (s *Records) CreateDerivedImagePreview(ctx context.Context, actor *domain.Actor, caseID, sourceAttachmentID string, tf DerivedImageTransformInput) (*domain.Attachment, error) {
	if err := requireScope(actor, domain.ScopeCasesCapture); err != nil {
		return nil, err
	}
	rot := ((tf.RotateDeg % 360) + 360) % 360
	switch rot {
	case 0, 90, 180, 270:
	default:
		return nil, domain.ValidationError("invalid_rotation", "rotate_deg must be 0, 90, 180, or 270", nil)
	}
	if rot == 0 && tf.Crop == nil {
		return nil, domain.ValidationError("empty_transform", "specify rotate_deg or crop", nil)
	}
	if tf.Crop != nil {
		if tf.Crop.X < 0 || tf.Crop.Y < 0 || tf.Crop.W <= 0 || tf.Crop.H <= 0 || tf.Crop.X+tf.Crop.W > 1.0001 || tf.Crop.Y+tf.Crop.H > 1.0001 {
			return nil, domain.ValidationError("invalid_crop", "crop box values must be normalized within [0,1] with positive width and height", nil)
		}
	}

	state, err := s.loadCaseRevisionStateTx(ctx, s.q, caseID)
	if err != nil {
		return nil, err
	}
	if state.ApprovalState == domain.StateArchived {
		return nil, domain.ConflictError("case_archived", "record is archived", nil)
	}
	att, f, err := s.OpenAttachment(ctx, actor, caseID, sourceAttachmentID)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxImageSourceBytes+1))
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("read source attachment: %w", err)
	}
	if len(raw) > maxImageSourceBytes {
		return nil, domain.ValidationError("image_too_large", fmt.Sprintf("source image exceeds %d byte decode limit", maxImageSourceBytes), nil)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, domain.ValidationError("unsupported_image", "source attachment is not a decodable JPEG or PNG image: "+err.Error(), nil)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxImageDecodeDimension || cfg.Height > maxImageDecodeDimension || int64(cfg.Width)*int64(cfg.Height) > maxImageDecodePixels {
		return nil, domain.ValidationError("image_too_large", fmt.Sprintf("source image dimensions %dx%d exceed safe decode limits", cfg.Width, cfg.Height), nil)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, domain.ValidationError("unsupported_image", "source attachment is not a decodable JPEG or PNG image: "+err.Error(), nil)
	}

	if tf.Crop != nil {
		img = cropImageNormalized(img, *tf.Crop)
	}
	if rot != 0 {
		img = rotateImageRightAngles(img, rot)
	}

	var buf bytes.Buffer
	outMime := "image/jpeg"
	outExt := ".jpg"
	if att.MimeType == "image/png" {
		if err := png.Encode(&buf, img); err != nil {
			return nil, fmt.Errorf("encode derived png: %w", err)
		}
		outMime = "image/png"
		outExt = ".png"
	} else {
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
			return nil, fmt.Errorf("encode derived jpeg: %w", err)
		}
	}

	base := strings.TrimSuffix(att.Name, filepath.Ext(att.Name))
	outName := fmt.Sprintf("%s-derived%s", base, outExt)
	meta := map[string]any{}
	if rot != 0 {
		meta["rotate_deg"] = rot
	}
	if tf.Crop != nil {
		meta["crop"] = tf.Crop
	}
	return s.AttachFile(ctx, actor, AttachFileInput{
		CaseID:        caseID,
		Role:          storage.RolePreview,
		DerivedFromID: sourceAttachmentID,
		Transform:     meta,
		Filename:      outName,
		DeclaredMime:  outMime,
		Source:        "derived_transform",
		Reader:        bytes.NewReader(buf.Bytes()),
	})
}

func rotateImageRightAngles(src image.Image, deg int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	switch deg {
	case 90:
		dst := image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.Set(h-1-y, x, src.At(b.Min.X+x, b.Min.Y+y))
			}
		}
		return dst
	case 180:
		dst := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.Set(w-1-x, h-1-y, src.At(b.Min.X+x, b.Min.Y+y))
			}
		}
		return dst
	case 270:
		dst := image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.Set(y, w-1-x, src.At(b.Min.X+x, b.Min.Y+y))
			}
		}
		return dst
	default:
		return src
	}
}

func cropImageNormalized(src image.Image, c CropBox) image.Image {
	b := src.Bounds()
	w, h := float64(b.Dx()), float64(b.Dy())
	x0 := b.Min.X + int(c.X*w)
	y0 := b.Min.Y + int(c.Y*h)
	cw := int(c.W * w)
	ch := int(c.H * h)
	if cw < 1 {
		cw = 1
	}
	if ch < 1 {
		ch = 1
	}
	if x0+cw > b.Max.X {
		cw = b.Max.X - x0
	}
	if y0+ch > b.Max.Y {
		ch = b.Max.Y - y0
	}
	dst := image.NewRGBA(image.Rect(0, 0, cw, ch))
	for y := 0; y < ch; y++ {
		for x := 0; x < cw; x++ {
			dst.Set(x, y, color.RGBAModel.Convert(src.At(x0+x, y0+y)))
		}
	}
	return dst
}
