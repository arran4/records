package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode"
)

// Validation errors returned by Store operations (distinct from operational I/O failures).
var (
	ErrTooLarge    = errors.New("file exceeds maximum allowed size")
	ErrInvalidRole = errors.New("invalid blob role")
)

// Role identifies whether a stored blob is an immutable original or a derived preview.
type Role string

const (
	RoleOriginal Role = "original"
	RolePreview  Role = "preview"
)

// StoredBlob describes the result of storing a blob atomically.
type StoredBlob struct {
	SHA256      string
	SizeBytes   int64
	MimeType    string
	DisplayName string
	Existed     bool
}

// Store persists immutable content-addressed blobs under <root>/originals and <root>/previews.
type Store struct {
	root     string
	maxBytes int64
}

// New creates a Store rooted at dir with the given per-file size limit (default 50 MiB if <= 0).
func New(dir string, maxBytes int64) (*Store, error) {
	if maxBytes <= 0 {
		maxBytes = 50 << 20
	}
	for _, sub := range []string{"originals", "previews", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o750); err != nil {
			return nil, fmt.Errorf("create blob directory %s: %w", sub, err)
		}
	}
	return &Store{root: dir, maxBytes: maxBytes}, nil
}

// MaxBytes returns the configured maximum upload size in bytes.
func (s *Store) MaxBytes() int64 {
	return s.maxBytes
}

// Save reads from r up to s.maxBytes, computes SHA-256 and safe MIME type,
// and atomically persists the blob into the role-specific content-addressed tree.
// Content-addressed writes never overwrite existing content and never trust user filenames on disk.
func (s *Store) Save(role Role, filename, declaredMime string, r io.Reader) (*StoredBlob, error) {
	if role != RoleOriginal && role != RolePreview {
		return nil, fmt.Errorf("%w %q", ErrInvalidRole, role)
	}
	tmpFile, err := os.CreateTemp(filepath.Join(s.root, "tmp"), "upload-*")
	if err != nil {
		return nil, fmt.Errorf("create temp blob: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()

	limited := io.LimitReader(r, s.maxBytes+1)
	hasher := sha256.New()
	sniffBuf := make([]byte, 0, 512)
	buf := make([]byte, 32*1024)
	var total int64

	for {
		n, readErr := limited.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > s.maxBytes {
				return nil, fmt.Errorf("%w of %d bytes", ErrTooLarge, s.maxBytes)
			}
			if len(sniffBuf) < 512 {
				need := 512 - len(sniffBuf)
				if n < need {
					need = n
				}
				sniffBuf = append(sniffBuf, buf[:need]...)
			}
			if _, wErr := tmpFile.Write(buf[:n]); wErr != nil {
				return nil, fmt.Errorf("write temp blob: %w", wErr)
			}
			_, _ = hasher.Write(buf[:n])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, fmt.Errorf("read upload stream: %w", readErr)
		}
	}

	if err := tmpFile.Sync(); err != nil {
		return nil, fmt.Errorf("sync temp blob: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return nil, fmt.Errorf("close temp blob: %w", err)
	}

	sum := hex.EncodeToString(hasher.Sum(nil))
	destPath := s.blobPath(role, sum)
	if err := os.MkdirAll(filepath.Dir(destPath), 0o750); err != nil {
		return nil, fmt.Errorf("mkdir blob prefix: %w", err)
	}

	existed := false
	if _, err := os.Stat(destPath); os.IsNotExist(err) {
		if err := os.Rename(tmpPath, destPath); err != nil {
			// Handle race if another writer placed the same hash concurrently.
			if _, statErr := os.Stat(destPath); statErr != nil {
				return nil, fmt.Errorf("persist immutable blob: %w", err)
			}
			existed = true
		}
		_ = os.Chmod(destPath, 0o440)
	} else if err == nil {
		existed = true
	} else {
		return nil, fmt.Errorf("stat immutable blob: %w", err)
	}

	safeName := SanitizeFilename(filename)
	mimeType := NormalizeMime(safeName, declaredMime, sniffBuf)

	return &StoredBlob{
		SHA256:      sum,
		SizeBytes:   total,
		MimeType:    mimeType,
		DisplayName: safeName,
		Existed:     existed,
	}, nil
}

// Delete removes the blob for (role, sha256) if it exists. Callers must verify
// no database attachment rows still reference (role, sha256) before deleting.
func (s *Store) Delete(role Role, sha string) error {
	if role != RoleOriginal && role != RolePreview {
		return fmt.Errorf("%w %q", ErrInvalidRole, role)
	}
	if !isValidSHA256(sha) {
		return fmt.Errorf("invalid sha256 %q", sha)
	}
	err := os.Remove(s.blobPath(role, sha))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Open returns a read-only handle to the immutable blob for (role, sha256).
func (s *Store) Open(role Role, sha string) (*os.File, error) {
	if role != RoleOriginal && role != RolePreview {
		return nil, fmt.Errorf("invalid blob role %q", role)
	}
	if !isValidSHA256(sha) {
		return nil, fmt.Errorf("invalid sha256 %q", sha)
	}
	return os.Open(s.blobPath(role, sha))
}

func (s *Store) blobPath(role Role, sha string) string {
	dir := "originals"
	if role == RolePreview {
		dir = "previews"
	}
	return filepath.Join(s.root, dir, sha[:2], sha)
}

func isValidSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// SanitizeFilename strips directory prefixes, path traversal sequences, and control characters.
func SanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	name = strings.TrimSpace(name)
	var b strings.Builder
	for _, r := range name {
		if r < 32 || r == 127 || r == '/' || r == '\\' || r == 0 {
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.TrimSpace(b.String())
	if clean == "" || clean == "." || clean == ".." {
		return "document"
	}
	if len(clean) > 200 {
		clean = clean[:200]
	}
	return clean
}

// NormalizeMime derives a safe MIME type from sniffed bytes and sanitized extension/declaration.
func NormalizeMime(filename, declared string, head []byte) string {
	sniffed := http.DetectContentType(head)
	if idx := strings.Index(sniffed, ";"); idx > 0 {
		sniffed = strings.TrimSpace(sniffed[:idx])
	}
	ext := strings.ToLower(filepath.Ext(filename))
	decl := strings.ToLower(strings.TrimSpace(strings.Split(declared, ";")[0]))

	switch ext {
	case ".pdf":
		if sniffed == "application/pdf" {
			return "application/pdf"
		}
	case ".png":
		if sniffed == "image/png" {
			return "image/png"
		}
	case ".jpg", ".jpeg":
		if sniffed == "image/jpeg" {
			return "image/jpeg"
		}
	case ".webp":
		if sniffed == "image/webp" {
			return "image/webp"
		}
	case ".gif":
		if sniffed == "image/gif" {
			return "image/gif"
		}
	case ".eml":
		return "message/rfc822"
	case ".txt", ".csv", ".log":
		if strings.HasPrefix(sniffed, "text/plain") {
			if ext == ".csv" {
				return "text/csv"
			}
			return "text/plain"
		}
	case ".json":
		if strings.HasPrefix(sniffed, "text/plain") {
			return "application/json"
		}
	case ".html", ".htm":
		return "text/html"
	case ".svg":
		return "image/svg+xml"
	}

	if sniffed == "application/octet-stream" && decl != "" && decl != "text/html" && decl != "image/svg+xml" {
		return decl
	}
	return sniffed
}

// SafeInline reports whether a MIME type is safe to render inline in a sandboxed browser context.
// Active content such as HTML, SVG, and JavaScript is never marked inline-safe.
func SafeInline(mimeType string) bool {
	switch strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0])) {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf", "text/plain":
		return true
	default:
		return false
	}
}

// SetContentHeaders writes secure headers when serving an attachment over HTTP.
func SetContentHeaders(w http.ResponseWriter, mimeType, displayName string, forceDownload bool) {
	safeName := strings.ReplaceAll(SanitizeFilename(displayName), `"`, "")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=3600")

	disp := "attachment"
	if !forceDownload && SafeInline(mimeType) {
		disp = "inline"
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`%s; filename="%s"`, disp, safeName))
	if mimeType == "" || strings.Contains(mimeType, "html") || strings.Contains(mimeType, "svg") || strings.Contains(mimeType, "javascript") {
		// Force untrusted active payloads to serve as attachment octet-stream when downloaded.
		w.Header().Set("Content-Type", "application/octet-stream")
		return
	}
	w.Header().Set("Content-Type", mimeType)
}
