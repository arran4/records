package mcpserver_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/arran4/records/internal/storage"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// makeLargeSyntheticJPEG creates a genuine decodable JPEG around ~2.1–2.3 MiB
// (simulating the 2.17 MB phone receipt photo that previously produced a 5.77 MB MCP response).
func makeLargeSyntheticJPEG(t *testing.T) ([]byte, string) {
	t.Helper()
	const w, h = 1800, 2200
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewSource(42))
	for y := 0; y < h; y++ {
		band := (y/40)%2 == 0
		for x := 0; x < w; x++ {
			base := uint8(230)
			if band && x > 100 && x < w-100 && (y%40) < 18 {
				base = 70
			}
			// Add deterministic high-frequency texture so JPEG encodes realistically around ~2 MiB.
			n := rng.Intn(75)
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((int(base) + n) % 256),
				G: uint8((int(base) + rng.Intn(75)) % 256),
				B: uint8((int(base) + rng.Intn(75)) % 256),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	if len(raw) < 1_500_000 {
		t.Fatalf("expected large synthetic JPEG (>1.5 MB), got %d bytes", len(raw))
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestLargeJPEG_BoundedImagePreviewAndSignedDownload_NoDuplication(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 50<<20)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{
		UploadTTL: 5 * time.Minute,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv := api.NewServer(svc, api.ServerConfig{
		MaxUploadBytes: 50 << 20,
		Logger:         logger,
		MCPHandler:     mcpserver.NewHTTPHandler(svc),
	})
	baseURL := "http://in-process.test"
	inProcClient := &http.Client{Transport: &inProcRoundTripper{handler: srv}}
	connectInProc := func(token string) *mcp.ClientSession {
		t.Helper()
		client := mcp.NewClient(&mcp.Implementation{Name: "img-dl-test", Version: "1"}, nil)
		session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
			Endpoint:             baseURL + "/mcp",
			HTTPClient:           &http.Client{Transport: &inProcRoundTripper{handler: srv, token: token}},
			DisableStandaloneSSE: true,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session
	}

	youAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "img@example.test",
		DisplayName: "Owner",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	human := &domain.Actor{Kind: domain.ActorHuman, AccountID: youAcc.ID, DisplayName: youAcc.DisplayName, Email: youAcc.Email, IsAdmin: true}
	rawTok, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name:   "agent-full",
		Scopes: records.AllAgentScopes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prevOnlyTok, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name:   "agent-preview",
		Scopes: []string{domain.ScopeCasesRead, domain.ScopeAttachmentsPreviews},
	})
	if err != nil {
		t.Fatal(err)
	}

	largeJPEG, wantSHA := makeLargeSyntheticJPEG(t)
	captured, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Large receipt photo",
		Files: []records.CaptureFileInput{{
			Filename:     "phone-receipt.jpg",
			DeclaredMime: "image/jpeg",
			Role:         storage.RoleOriginal,
			Source:       "web",
			Reader:       bytes.NewReader(largeJPEG),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := captured[0]
	origAtt := rec.Attachments[0]
	if origAtt.SHA256 != wantSHA || origAtt.SizeBytes != int64(len(largeJPEG)) {
		t.Fatalf("unexpected stored original metadata: %+v", origAtt)
	}

	// 1. Default records_read_attachment returns bounded native ImageContent + download_url and NO StructuredContent.
	s := connectInProc(rawTok)
	res, err := s.CallTool(ctx, &mcp.CallToolParams{
		Name:      "records_read_attachment",
		Arguments: map[string]any{"record_id": rec.ID, "attachment_id": origAtt.ID},
	})
	if err != nil || res.IsError {
		t.Fatalf("records_read_attachment failed: err=%v res=%+v", err, res)
	}
	if res.StructuredContent != nil {
		t.Fatalf("expected nil StructuredContent (no 2x base64 duplication), got %T", res.StructuredContent)
	}
	if len(res.Content) != 2 {
		t.Fatalf("expected 2 content blocks (metadata text + ImageContent), got %d", len(res.Content))
	}
	metaText := res.Content[0].(*mcp.TextContent).Text
	if strings.Contains(metaText, "content_base64") {
		t.Fatalf("metadata text must not duplicate image bytes as base64: %s", metaText)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(metaText), &meta); err != nil {
		t.Fatalf("invalid metadata JSON: %v", err)
	}
	if meta["is_preview"] != true || meta["encoding"] != "image_content" || meta["preview_mime_type"] != "image/jpeg" {
		t.Fatalf("unexpected preview metadata: %+v", meta)
	}
	imgBlock, ok := res.Content[1].(*mcp.ImageContent)
	if !ok {
		t.Fatalf("expected *mcp.ImageContent, got %T", res.Content[1])
	}
	if imgBlock.MIMEType != "image/jpeg" || len(imgBlock.Data) == 0 || len(imgBlock.Data) > mcpserver.MaxMCPImagePreviewBytes {
		t.Fatalf("preview image out of bounds: mime=%s bytes=%d max=%d", imgBlock.MIMEType, len(imgBlock.Data), mcpserver.MaxMCPImagePreviewBytes)
	}
	// Verify total serialized MCP result stays compact (< 1 MiB, well below old 5.77 MB bloat).
	serialized, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if len(serialized) >= 1<<20 {
		t.Fatalf("expected compact serialized MCP result (<1 MiB), got %d bytes", len(serialized))
	}

	// 2. Signed download_url returns exact verbatim original bytes with NO Bearer header!
	dlRel, _ := meta["download_url"].(string)
	if !strings.HasPrefix(dlRel, "/api/v1/downloads/") || !strings.Contains(dlRel, "?sig=") {
		t.Fatalf("unexpected download_url: %q", dlRel)
	}
	sigVal := dlRel[strings.Index(dlRel, "sig=")+4:]
	dlResp, err := inProcClient.Get(baseURL + dlRel)
	if err != nil {
		t.Fatal(err)
	}
	gotOrig, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("signed GET %s = %d", dlRel, dlResp.StatusCode)
	}
	if dlResp.Header.Get("Cache-Control") != "private, no-store" || dlResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing security headers on signed download: %v", dlResp.Header)
	}
	gotSum := sha256.Sum256(gotOrig)
	if hex.EncodeToString(gotSum[:]) != wantSHA || !bytes.Equal(gotOrig, largeJPEG) {
		t.Fatalf("signed download bytes mismatch: got sha=%s want=%s", hex.EncodeToString(gotSum[:]), wantSHA)
	}

	// 3. Invalid / missing signatures rejected.
	badResp, _ := inProcClient.Get(baseURL + dlRel[:strings.Index(dlRel, "sig=")] + "sig=wrong")
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid sig = %d, want 401", badResp.StatusCode)
	}
	noSigResp, _ := inProcClient.Get(baseURL + dlRel[:strings.Index(dlRel, "?")])
	_ = noSigResp.Body.Close()
	if noSigResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing sig = %d, want 401", noSigResp.StatusCode)
	}

	// 4. mode=download_url returns link-only (no ImageContent, no base64).
	linkRes, err := s.CallTool(ctx, &mcp.CallToolParams{
		Name:      "records_read_attachment",
		Arguments: map[string]any{"record_id": rec.ID, "attachment_id": origAtt.ID, "mode": "download_url"},
	})
	if err != nil || linkRes.IsError || len(linkRes.Content) != 1 || linkRes.StructuredContent != nil {
		t.Fatalf("mode=download_url failed: err=%v res=%+v", err, linkRes)
	}
	if !strings.Contains(linkRes.Content[0].(*mcp.TextContent).Text, "/api/v1/downloads/") {
		t.Fatalf("mode=download_url missing download_url")
	}

	// 5. mode=base64 returns single copy (no StructuredContent duplication).
	b64Res, err := s.CallTool(ctx, &mcp.CallToolParams{
		Name:      "records_read_attachment",
		Arguments: map[string]any{"record_id": rec.ID, "attachment_id": origAtt.ID, "mode": "base64"},
	})
	if err != nil || b64Res.IsError || b64Res.StructuredContent != nil {
		t.Fatalf("mode=base64 failed: err=%v res=%+v", err, b64Res)
	}
	var b64Meta map[string]any
	_ = json.Unmarshal([]byte(b64Res.Content[0].(*mcp.TextContent).Text), &b64Meta)
	decoded, err := base64.StdEncoding.DecodeString(b64Meta["content_base64"].(string))
	if err != nil || !bytes.Equal(decoded, largeJPEG) {
		t.Fatalf("mode=base64 did not return exact original bytes")
	}

	// 6. Preview-only token cannot issue a download link for RoleOriginal!
	sPrev := connectInProc(prevOnlyTok)
	prevErrRes, err := sPrev.CallTool(ctx, &mcp.CallToolParams{
		Name:      "records_prepare_evidence_download",
		Arguments: map[string]any{"record_id": rec.ID, "attachment_id": origAtt.ID},
	})
	if err == nil && !prevErrRes.IsError {
		t.Fatal("preview-only token must not issue download URL for original attachment")
	}

	// 7. Marking record human_only immediately blocks previously issued agent download URL!
	if _, err := svc.SetProcessingMode(ctx, human, rec.ID, domain.ModeHumanOnly); err != nil {
		t.Fatal(err)
	}
	hoResp, _ := inProcClient.Get(baseURL + dlRel)
	_ = hoResp.Body.Close()
	if hoResp.StatusCode != http.StatusForbidden {
		t.Fatalf("human_only download = %d, want 403", hoResp.StatusCode)
	}

	// 8. Re-enable normal mode, advance clock past UploadTTL, verify link expired!
	if _, err := svc.SetProcessingMode(ctx, human, rec.ID, domain.ModeNormal); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Minute)
	expResp, _ := inProcClient.Get(baseURL + dlRel)
	_ = expResp.Body.Close()
	if expResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired download = %d, want 401", expResp.StatusCode)
	}

	// 9. Signed token MUST NEVER appear in server logs!
	if strings.Contains(logBuf.String(), sigVal) {
		t.Fatalf("signed download token leaked into logs!")
	}

	// 10. Revoking the issuing agent token immediately invalidates the download link (even before expiry).
	now = now.Add(-10 * time.Minute)
	var tokList []domain.AgentToken
	tokList, err = svc.ListAgentTokens(ctx, human)
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range tokList {
		if tk.Name == "agent-full" {
			if err := svc.RevokeAgentToken(ctx, human, tk.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	revResp, _ := inProcClient.Get(baseURL + dlRel)
	_ = revResp.Body.Close()
	if revResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token download = %d, want 401", revResp.StatusCode)
	}
}

type inProcRoundTripper struct {
	handler http.Handler
	token   string
}

func (rt *inProcRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if rt.token != "" {
		clone.Header.Set("Authorization", "Bearer "+rt.token)
	}
	rec := httptest.NewRecorder()
	rt.handler.ServeHTTP(rec, clone)
	return rec.Result(), nil
}

func TestMCPImagePreview_RejectsDecompressionBomb(t *testing.T) {
	ctx := t.Context()
	svc, human, token, ts := setupMCPFixture(t)
	s := connectMCP(t, ts.URL, token)

	var buf bytes.Buffer
	buf.Write([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	var ihdr bytes.Buffer
	_ = binary.Write(&ihdr, binary.BigEndian, uint32(20000))
	_ = binary.Write(&ihdr, binary.BigEndian, uint32(20000))
	ihdr.Write([]byte{8, 2, 0, 0, 0})
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(ihdr.Len()))
	buf.Write(lenBuf[:])
	buf.WriteString("IHDR")
	buf.Write(ihdr.Bytes())
	crc := crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr.Bytes()...))
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc)
	buf.Write(crcBuf[:])

	capRes, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		Files: []records.CaptureFileInput{{
			Filename:     "bomb.png",
			DeclaredMime: "image/png",
			Reader:       bytes.NewReader(buf.Bytes()),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.CallTool(ctx, &mcp.CallToolParams{
		Name:      "records_read_attachment",
		Arguments: map[string]any{"record_id": capRes[0].ID, "attachment_id": capRes[0].Attachments[0].ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "exceed safe decode limit") {
		t.Fatalf("expected decode-limit error for PNG bomb, got isErr=%v content=%+v", res.IsError, res.Content)
	}
}
