package storage

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStoreImmutableAndSafeHeaders(t *testing.T) {
	st, err := New(t.TempDir(), 1024)
	if err != nil {
		t.Fatal(err)
	}

	pdfBytes := []byte("%PDF-1.4\n%test receipt\n")
	b1, err := st.Save(RoleOriginal, "../../etc/passwd/receipt.pdf", "application/pdf", bytes.NewReader(pdfBytes))
	if err != nil {
		t.Fatal(err)
	}
	if b1.DisplayName != "receipt.pdf" {
		t.Fatalf("DisplayName = %q, want receipt.pdf", b1.DisplayName)
	}
	if b1.MimeType != "application/pdf" {
		t.Fatalf("MimeType = %q, want application/pdf", b1.MimeType)
	}

	// Oversize rejected.
	if _, err := st.Save(RoleOriginal, "big.bin", "", bytes.NewReader(make([]byte, 2048))); err == nil {
		t.Fatal("expected size limit error")
	}

	// Untrusted HTML/SVG must never be served inline or with active content-type.
	rec := httptest.NewRecorder()
	SetContentHeaders(rec, "text/html", `evil"<script>.html`, false)
	if disp := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(disp, "attachment;") {
		t.Fatalf("expected attachment disposition for HTML, got %q", disp)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("expected application/octet-stream for HTML, got %q", ct)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing nosniff header")
	}

	// Safe PDF can be served inline with sandbox CSP.
	rec2 := httptest.NewRecorder()
	SetContentHeaders(rec2, "application/pdf", "receipt.pdf", false)
	if disp := rec2.Header().Get("Content-Disposition"); !strings.HasPrefix(disp, "inline;") {
		t.Fatalf("expected inline disposition for PDF, got %q", disp)
	}
}
