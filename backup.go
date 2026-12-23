package records

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/storage"
)

const BackupFormatVersion = 1

// BackupBlobEntry describes one immutable attachment blob inside a backup archive.
type BackupBlobEntry struct {
	Role      string `json:"role"`
	SHA256    string `json:"sha256"`
	RelPath   string `json:"rel_path"`
	SizeBytes int64  `json:"size_bytes"`
}

// BackupManifest records the contents and SHA-256 digests of a consistent Records backup archive.
type BackupManifest struct {
	Version     int               `json:"version"`
	CreatedAt   string            `json:"created_at"`
	InstanceID  string            `json:"instance_id"`
	DBFile      string            `json:"db_file"`
	DBSHA256    string            `json:"db_sha256"`
	DBSizeBytes int64             `json:"db_size_bytes"`
	Blobs       []BackupBlobEntry `json:"blobs"`
}

// BackupToArchive creates a consistent online SQLite snapshot (via VACUUM INTO)
// together with all referenced original and preview blobs and a SHA-256 manifest,
// written atomically as a .tar.gz archive with mode 0600.
func (s *Records) BackupToArchive(ctx context.Context, archivePath string) (*BackupManifest, error) {
	archivePath = strings.TrimSpace(archivePath)
	if archivePath == "" {
		return nil, errors.New("backup archive path is required")
	}
	if err := os.MkdirAll(filepath.Dir(archivePath), 0o750); err != nil {
		return nil, fmt.Errorf("create backup directory: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "records-backup-*")
	if err != nil {
		return nil, fmt.Errorf("create temp backup dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	snapPath := filepath.Join(tmpDir, "db.sqlite")
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, snapPath); err != nil {
		return nil, fmt.Errorf("sqlite online backup (VACUUM INTO): %w", err)
	}

	dbSHA, dbSize, err := fileSHA256(snapPath)
	if err != nil {
		return nil, fmt.Errorf("hash snapshot db: %w", err)
	}

	// Query referenced blobs from the consistent snapshot DB itself.
	snapDSN := fmt.Sprintf("file:%s?mode=ro", snapPath)
	snapDB, err := sql.Open("sqlite", snapDSN)
	if err != nil {
		return nil, fmt.Errorf("open snapshot db: %w", err)
	}
	defer snapDB.Close()

	rows, err := snapDB.QueryContext(ctx, `SELECT DISTINCT role, sha256 FROM attachments ORDER BY role, sha256`)
	if err != nil {
		return nil, fmt.Errorf("list referenced attachments: %w", err)
	}
	type blobRef struct {
		role string
		sha  string
	}
	var refs []blobRef
	for rows.Next() {
		var r blobRef
		if err := rows.Scan(&r.role, &r.sha); err != nil {
			rows.Close()
			return nil, err
		}
		refs = append(refs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Write archive atomically to a sibling temp file then rename.
	tmpArchive, err := os.CreateTemp(filepath.Dir(archivePath), ".records-backup-*.tar.gz")
	if err != nil {
		return nil, fmt.Errorf("create temp archive: %w", err)
	}
	tmpArchivePath := tmpArchive.Name()
	cleanupArchive := true
	defer func() {
		_ = tmpArchive.Close()
		if cleanupArchive {
			_ = os.Remove(tmpArchivePath)
		}
	}()
	if err := tmpArchive.Chmod(0o600); err != nil {
		return nil, err
	}

	gw := gzip.NewWriter(tmpArchive)
	tw := tar.NewWriter(gw)

	if err := addFileToTar(tw, snapPath, "db.sqlite", dbSize); err != nil {
		return nil, err
	}

	manifest := &BackupManifest{
		Version:     BackupFormatVersion,
		CreatedAt:   nowUTC(),
		InstanceID:  s.instanceID,
		DBFile:      "db.sqlite",
		DBSHA256:    dbSHA,
		DBSizeBytes: dbSize,
		Blobs:       make([]BackupBlobEntry, 0, len(refs)),
	}

	for _, ref := range refs {
		role := storage.Role(ref.role)
		if role != storage.RoleOriginal && role != storage.RolePreview {
			continue
		}
		sha := strings.ToLower(strings.TrimSpace(ref.sha))
		if len(sha) != 64 {
			return nil, fmt.Errorf("invalid attachment sha256 %q", ref.sha)
		}
		f, err := s.blobs.Open(role, sha)
		if err != nil {
			return nil, fmt.Errorf("open blob %s/%s: %w", role, sha, err)
		}
		dir := "originals"
		if role == storage.RolePreview {
			dir = "previews"
		}
		rel := path.Join("blobs", dir, sha[:2], sha)
		gotSHA, size, err := addReaderWithHashToTar(tw, f, rel)
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("archive blob %s: %w", rel, err)
		}
		if gotSHA != sha {
			return nil, fmt.Errorf("blob %s checksum mismatch: got %s want %s", rel, gotSHA, sha)
		}
		manifest.Blobs = append(manifest.Blobs, BackupBlobEntry{
			Role:      ref.role,
			SHA256:    sha,
			RelPath:   rel,
			SizeBytes: size,
		})
	}

	mb, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: "manifest.json",
		Mode: 0o600,
		Size: int64(len(mb)),
	}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(mb); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	if err := tmpArchive.Sync(); err != nil {
		return nil, err
	}
	if err := tmpArchive.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpArchivePath, archivePath); err != nil {
		return nil, fmt.Errorf("finalize backup archive: %w", err)
	}
	cleanupArchive = false
	return manifest, nil
}

// RestoreFromArchive verifies every checksum in archivePath and restores the SQLite
// database and blob tree into a fresh empty targetDataDir. Refuses non-empty targets.
func RestoreFromArchive(ctx context.Context, archivePath, targetDataDir string) (*BackupManifest, error) {
	archivePath = strings.TrimSpace(archivePath)
	targetDataDir = strings.TrimSpace(targetDataDir)
	if archivePath == "" || targetDataDir == "" {
		return nil, errors.New("archive path and target data directory are required")
	}

	// Refuse to clobber any existing data directory.
	if entries, err := os.ReadDir(targetDataDir); err == nil && len(entries) > 0 {
		return nil, fmt.Errorf("target data directory %q is not empty; restore requires a fresh isolated directory", targetDataDir)
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err := os.MkdirAll(targetDataDir, 0o750); err != nil {
		return nil, fmt.Errorf("create target data dir: %w", err)
	}

	stageDir, err := os.MkdirTemp("", "records-restore-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stageDir)

	af, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open backup archive: %w", err)
	}
	defer af.Close()
	gr, err := gzip.NewReader(af)
	if err != nil {
		return nil, fmt.Errorf("read gzip archive: %w", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)

	extractedDigests := map[string]string{}
	extractedSizes := map[string]int64{}
	var manifestBytes []byte

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar entry: %w", err)
		}
		clean := path.Clean(hdr.Name)
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("reject non-regular archive entry %q", hdr.Name)
		}
		if clean == "." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "..") || strings.Contains(clean, "/../") {
			return nil, fmt.Errorf("reject unsafe archive path %q", hdr.Name)
		}
		if clean == "manifest.json" {
			b, err := io.ReadAll(io.LimitReader(tr, 16<<20))
			if err != nil {
				return nil, err
			}
			manifestBytes = b
			continue
		}
		if clean != "db.sqlite" && !strings.HasPrefix(clean, "blobs/") {
			return nil, fmt.Errorf("unexpected archive entry %q", clean)
		}
		dest := filepath.Join(stageDir, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
			return nil, err
		}
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		n, cErr := io.Copy(io.MultiWriter(out, h), tr)
		closeErr := out.Close()
		if cErr != nil {
			return nil, cErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		extractedDigests[clean] = hex.EncodeToString(h.Sum(nil))
		extractedSizes[clean] = n
	}

	if len(manifestBytes) == 0 {
		return nil, errors.New("backup archive is missing manifest.json")
	}
	var manifest BackupManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	if manifest.Version != BackupFormatVersion {
		return nil, fmt.Errorf("unsupported backup format version %d", manifest.Version)
	}
	if extractedDigests[manifest.DBFile] != manifest.DBSHA256 {
		return nil, fmt.Errorf("database checksum mismatch: got %s want %s", extractedDigests[manifest.DBFile], manifest.DBSHA256)
	}
	if extractedSizes[manifest.DBFile] != manifest.DBSizeBytes {
		return nil, fmt.Errorf("database size mismatch")
	}
	for _, b := range manifest.Blobs {
		if extractedDigests[b.RelPath] != b.SHA256 {
			return nil, fmt.Errorf("blob checksum mismatch for %s", b.RelPath)
		}
		if extractedSizes[b.RelPath] != b.SizeBytes {
			return nil, fmt.Errorf("blob size mismatch for %s", b.RelPath)
		}
	}

	// Verify restored SQLite DB passes PRAGMA integrity_check before moving into target.
	stageDB := filepath.Join(stageDir, filepath.FromSlash(manifest.DBFile))
	checkDB, err := sql.Open("sqlite", fmt.Sprintf("file:%s?mode=ro", stageDB))
	if err != nil {
		return nil, err
	}
	var integrity string
	qErr := checkDB.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity)
	_ = checkDB.Close()
	if qErr != nil || integrity != "ok" {
		return nil, fmt.Errorf("restored database failed integrity_check: %q err=%v", integrity, qErr)
	}

	// Move verified DB and blobs into targetDataDir.
	finalDB := filepath.Join(targetDataDir, "records.db")
	if err := copyFileAtomic(stageDB, finalDB, 0o600); err != nil {
		return nil, err
	}
	finalBlobs := filepath.Join(targetDataDir, "blobs")
	for _, sub := range []string{"originals", "previews", "tmp"} {
		if err := os.MkdirAll(filepath.Join(finalBlobs, sub), 0o750); err != nil {
			return nil, err
		}
	}
	for _, b := range manifest.Blobs {
		src := filepath.Join(stageDir, filepath.FromSlash(b.RelPath))
		relFromBlobs := strings.TrimPrefix(b.RelPath, "blobs/")
		dst := filepath.Join(finalBlobs, filepath.FromSlash(relFromBlobs))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return nil, err
		}
		if err := copyFileAtomic(src, dst, 0o600); err != nil {
			return nil, err
		}
	}

	// Smoke-check opening through standard db.Open (ensures migrations/WAL readiness).
	verifiedDB, err := db.Open(ctx, finalDB)
	if err != nil {
		return nil, fmt.Errorf("open restored database: %w", err)
	}
	_ = verifiedDB.Close()
	return &manifest, nil
}

func fileSHA256(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func addFileToTar(tw *tar.Writer, srcPath, name string, size int64) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := tw.WriteHeader(&tar.Header{
		Name: name,
		Mode: 0o600,
		Size: size,
	}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

func addReaderWithHashToTar(tw *tar.Writer, f *os.File, name string) (string, int64, error) {
	st, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: name,
		Mode: 0o600,
		Size: st.Size(),
	}); err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tw, h), f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func copyFileAtomic(src, dst string, mode os.FileMode) error {
	sf, err := os.Open(src)
	if err != nil {
		return err
	}
	defer sf.Close()
	df, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(df, sf); err != nil {
		_ = df.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := df.Sync(); err != nil {
		_ = df.Close()
		_ = os.Remove(dst)
		return err
	}
	return df.Close()
}
