package mcpserver_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/arran4/records/internal/storage"
)

func rewriteToTestServer(t *testing.T, uploadURL, serverURL string) string {
	t.Helper()
	u, err := url.Parse(uploadURL)
	if err != nil {
		t.Fatalf("parse uploadURL %q: %v", uploadURL, err)
	}
	su, err := url.Parse(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Scheme = su.Scheme
	u.Host = su.Host
	return u.String()
}

func doMultipartUpload(t *testing.T, targetURL, fieldFilename string, data []byte, bearer string) (*http.Response, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", fieldFilename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
	_ = mw.Close()
	req, err := http.NewRequest(http.MethodPost, targetURL, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func TestPresignedEvidenceUploadsPreAndPostCreation(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 128<<10)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	now := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	const publicURL = "https://records.example.test"
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{
		PublicURL: publicURL,
		UploadTTL: 5 * time.Minute,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email: "owner@example.test", DisplayName: "Owner", Password: "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	human := &domain.Actor{
		Kind: domain.ActorHuman, AccountID: acc.ID, DisplayName: acc.DisplayName,
		Email: acc.Email, SelfContactID: acc.SelfContactID, AllowUncategorized: true, IsAdmin: true,
	}
	otherAcc, err := svc.CreateUser(ctx, human, records.BootstrapInput{
		Email: "other@example.test", DisplayName: "Other", Password: "password123",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	otherHuman := &domain.Actor{
		Kind: domain.ActorHuman, AccountID: otherAcc.ID, DisplayName: otherAcc.DisplayName,
		Email: otherAcc.Email, SelfContactID: otherAcc.SelfContactID, AllowUncategorized: true,
	}
	otherTok, _, err := svc.CreateAgentToken(ctx, otherHuman, records.CreateAgentTokenInput{Name: "other"})
	if err != nil {
		t.Fatal(err)
	}

	token, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{Name: "upload-agent"})
	if err != nil {
		t.Fatal(err)
	}
	groups, err := svc.ListGroups(ctx, human)
	if err != nil || len(groups) == 0 {
		t.Fatal(err)
	}
	groupA := groups[0].ID

	srv := api.NewServer(svc, api.ServerConfig{
		PublicURL:      publicURL,
		MaxUploadBytes: 128 << 10,
		MCPHandler:     mcpserver.NewHTTPHandler(svc),
	})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	s := connectMCP(t, ts.URL, token)

	jpgRaw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "receipts", "grocer.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	jpgSum := sha256Hex(jpgRaw)
	pdfRaw := []byte("%PDF-1.4\n1 0 obj<<>>endobj\ntrailer<<>>\n%%EOF\n")
	pdfSum := sha256Hex(pdfRaw)
	tinyPNG, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	tinySum := sha256Hex(tinyPNG)

	// --- Workflow 1: Upload BEFORE record creation (multiple staged artifacts: JPEG via PUT + PDF via multipart POST) ---
	prepJPG := callToolJSON(t, s, "records_prepare_evidence_upload", map[string]any{
		"filename": "grocer.jpg", "mime_type": "image/jpeg", "expected_sha256": jpgSum,
	})
	artJPG := prepJPG["artifact_id"].(string)
	putURL := rewriteToTestServer(t, prepJPG["upload_url"].(string), ts.URL)
	if !strings.HasPrefix(prepJPG["upload_url"].(string), publicURL+"/api/v1/uploads/") {
		t.Fatalf("unexpected upload_url: %v", prepJPG["upload_url"])
	}

	// Cannot capture with a pending (un-uploaded) artifact.
	if msg := callExpectError(t, s, "records_capture_case", map[string]any{
		"artifact_ids": []any{artJPG}, "facts": grocerFacts(),
	}); !strings.Contains(msg, "not received") {
		t.Fatalf("pending artifact accepted: %s", msg)
	}

	// Checksum mismatch rejected.
	badReq, _ := http.NewRequest(http.MethodPut, putURL, bytes.NewReader(tinyPNG))
	badReq.Header.Set("Content-Type", "image/jpeg")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("checksum mismatch status=%d, want 400", badResp.StatusCode)
	}

	// Direct binary PUT with exact JPEG bytes.
	putReq, _ := http.NewRequest(http.MethodPut, putURL, bytes.NewReader(jpgRaw))
	putReq.Header.Set("Content-Type", "image/jpeg")
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	var putBody map[string]any
	_ = json.NewDecoder(putResp.Body).Decode(&putBody)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK || putBody["status"] != "uploaded" || putBody["sha256"] != jpgSum {
		t.Fatalf("PUT JPEG failed: %d %v", putResp.StatusCode, putBody)
	}

	// Idempotent same-bytes retry succeeds; different-bytes retry returns 409.
	retryReq, _ := http.NewRequest(http.MethodPut, putURL, bytes.NewReader(jpgRaw))
	retryResp, err := http.DefaultClient.Do(retryReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = retryResp.Body.Close()
	if retryResp.StatusCode != http.StatusOK {
		t.Fatalf("same-bytes PUT retry status=%d, want 200", retryResp.StatusCode)
	}
	// Prepare a second artifact (PDF) uploaded via multipart POST.
	prepPDF := callToolJSON(t, s, "records_prepare_evidence_upload", map[string]any{
		"filename": "grocer.pdf", "mime_type": "application/pdf",
	})
	artPDF := prepPDF["artifact_id"].(string)
	pdfURL := rewriteToTestServer(t, prepPDF["upload_url"].(string), ts.URL)
	mpResp, mpBody := doMultipartUpload(t, pdfURL, "grocer.pdf", pdfRaw, "")
	if mpResp.StatusCode != http.StatusOK || mpBody["status"] != "uploaded" || mpBody["sha256"] != pdfSum {
		t.Fatalf("multipart POST PDF failed: %d %v", mpResp.StatusCode, mpBody)
	}
	// Different bytes on already-completed PDF artifact -> 409 Conflict.
	confResp, _ := doMultipartUpload(t, pdfURL, "other.pdf", tinyPNG, "")
	if confResp.StatusCode != http.StatusConflict {
		t.Fatalf("different-bytes retry status=%d, want 409", confResp.StatusCode)
	}

	// Capture record referencing both staged artifacts in one call.
	capOut := callToolJSON(t, s, "records_capture_case", map[string]any{
		"scope_kind": "group", "group_id": groupA,
		"expect_evidence": true,
		"artifact_ids":    []any{artJPG, artPDF},
		"facts":           grocerFacts(),
	})
	if capOut["evidence_status"] != "retained" {
		t.Fatalf("evidence_status=%v, want retained", capOut["evidence_status"])
	}
	caseID := capOut["cases"].([]any)[0].(map[string]any)["id"].(string)
	if capOut["record_url"] != publicURL+"/records/"+caseID {
		t.Fatalf("unexpected record_url: %v", capOut["record_url"])
	}
	persisted, err := svc.GetCase(ctx, human, caseID)
	if err != nil || len(persisted.Attachments) != 2 {
		t.Fatalf("expected 2 attachments from staged artifacts: %v %+v", err, persisted)
	}
	gotSums := map[string]int64{}
	for _, a := range persisted.Attachments {
		gotSums[a.SHA256] = a.SizeBytes
	}
	if gotSums[jpgSum] != int64(len(jpgRaw)) || gotSums[pdfSum] != int64(len(pdfRaw)) {
		t.Fatalf("staged attachment hashes mismatch: %+v", gotSums)
	}
	// Reusing an already-attached artifact must fail.
	if msg := callExpectError(t, s, "records_capture_case", map[string]any{
		"artifact_ids": []any{artJPG},
	}); !strings.Contains(msg, "already bound") && !strings.Contains(msg, "already attached") {
		t.Fatalf("already-attached artifact reused: %s", msg)
	}

	// --- Workflow 2: Upload AFTER record creation (auto-attaches with ZERO extra MCP call) ---
	missingOut := callToolJSON(t, s, "records_capture_case", map[string]any{
		"expect_evidence": true,
		"capture_note":    "Facts captured before presigned upload",
		"facts":           grocerFacts(),
	})
	if missingOut["evidence_status"] != "missing" {
		t.Fatalf("expected missing evidence, got %v", missingOut["evidence_status"])
	}
	opts, _ := missingOut["upload_options"].([]any)
	if len(opts) == 0 {
		t.Fatalf("expected upload_options on missing evidence: %v", missingOut)
	}
	targetID := missingOut["cases"].([]any)[0].(map[string]any)["id"].(string)
	before, _ := svc.GetCase(ctx, human, targetID)
	origLineID := before.Facts.Lines[0].ID

	prepAttach := callToolJSON(t, s, "records_prepare_evidence_upload", map[string]any{
		"record_id": targetID, "filename": "receipt.png", "mime_type": "image/png",
	})
	attachPutURL := rewriteToTestServer(t, prepAttach["upload_url"].(string), ts.URL)
	pReq, _ := http.NewRequest(http.MethodPut, attachPutURL, bytes.NewReader(tinyPNG))
	pReq.Header.Set("Content-Type", "image/png")
	pResp, err := http.DefaultClient.Do(pReq)
	if err != nil {
		t.Fatal(err)
	}
	var pBody map[string]any
	_ = json.NewDecoder(pResp.Body).Decode(&pBody)
	_ = pResp.Body.Close()
	if pResp.StatusCode != http.StatusOK || pBody["status"] != "attached" || pBody["attachment_id"] == "" {
		t.Fatalf("auto-attach PUT failed: %d %v", pResp.StatusCode, pBody)
	}

	// Immediately attached on existing record with facts preserved and no duplicate record.
	after, err := svc.GetCase(ctx, human, targetID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Attachments) != 1 || after.Attachments[0].SHA256 != tinySum || after.Attachments[0].Role != "original" {
		t.Fatalf("auto-attach missing or wrong hash: %+v", after.Attachments)
	}
	if after.ApprovalState != domain.StatePendingReview || after.Facts.Lines[0].ID != origLineID {
		t.Fatalf("auto-attach altered facts/review state: %+v", after)
	}

	// Verify exact stored bytes on disk.
	_, f, err := svc.OpenAttachment(ctx, human, targetID, after.Attachments[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	diskBytes, _ := io.ReadAll(f)
	_ = f.Close()
	if !bytes.Equal(diskBytes, tinyPNG) {
		t.Fatal("stored attachment bytes differ from uploaded PNG")
	}

	// --- Preview upload stays distinct from original ---
	prepPrev := callToolJSON(t, s, "records_prepare_evidence_upload", map[string]any{
		"role": "preview", "filename": "thumb.png", "mime_type": "image/png",
	})
	prevURL := rewriteToTestServer(t, prepPrev["upload_url"].(string), ts.URL)
	pvResp, _ := doMultipartUpload(t, prevURL, "thumb.png", tinyPNG, "")
	if pvResp.StatusCode != http.StatusOK {
		t.Fatalf("preview upload failed: %d", pvResp.StatusCode)
	}
	prevCap := callToolJSON(t, s, "records_capture_case", map[string]any{
		"expect_evidence": true, "artifact_ids": []any{prepPrev["artifact_id"]},
	})
	if prevCap["evidence_status"] != "missing" {
		t.Fatalf("preview-only staged capture falsely reported %v instead of missing", prevCap["evidence_status"])
	}

	// --- Security boundaries: bad sig, unauth, cross-account, empty, oversized, expired ---
	prepSec := callToolJSON(t, s, "records_prepare_evidence_upload", map[string]any{
		"filename": "sec.png", "mime_type": "image/png",
	})
	secID := prepSec["artifact_id"].(string)
	secURL := rewriteToTestServer(t, prepSec["upload_url"].(string), ts.URL)
	bareURL := ts.URL + "/api/v1/uploads/" + secID

	for _, tc := range []struct {
		name, url, bearer string
		body              []byte
		want              int
	}{
		{"no_auth", bareURL, "", tinyPNG, http.StatusUnauthorized},
		{"bad_sig", bareURL + "?sig=wrong", "", tinyPNG, http.StatusUnauthorized},
		{"other_account", bareURL, otherTok, tinyPNG, http.StatusForbidden},
		{"empty_body", secURL, "", nil, http.StatusBadRequest},
		{"oversized_body", secURL, "", bytes.Repeat([]byte("X"), 130<<10), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPut, tc.url, bytes.NewReader(tc.body))
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("%s status=%d, want %d", tc.name, resp.StatusCode, tc.want)
			}
		})
	}

	// Expired upload URL rejected.
	advance(10 * time.Minute)
	expReq, _ := http.NewRequest(http.MethodPut, secURL, bytes.NewReader(tinyPNG))
	expResp, err := http.DefaultClient.Do(expReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = expResp.Body.Close()
	if expResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expired upload status=%d, want 400", expResp.StatusCode)
	}

	// GET upload status never leaks upload_url token.
	statusReq, _ := http.NewRequest(http.MethodGet, bareURL, nil)
	statusReq.Header.Set("Authorization", "Bearer "+token)
	statusResp, err := http.DefaultClient.Do(statusReq)
	if err != nil {
		t.Fatal(err)
	}
	var statusBody map[string]any
	_ = json.NewDecoder(statusResp.Body).Decode(&statusBody)
	_ = statusResp.Body.Close()
	if statusResp.StatusCode != http.StatusOK || statusBody["status"] != "expired" || statusBody["upload_url"] != nil {
		t.Fatalf("unexpected GET upload status: %d %v", statusResp.StatusCode, statusBody)
	}
}
