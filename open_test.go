package records_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/arran4/records"
)

func TestOpenReopensMigratedInstallation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	opts := records.OpenOptions{
		DatabasePath: filepath.Join(dir, "db", "records.db"),
		BlobsPath:    filepath.Join(dir, "evidence"),
	}
	app, err := records.Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	instanceID := app.InstanceID()
	if instanceID == "" {
		t.Fatal("migration did not create an installation ID")
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := records.Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = again.Close() })
	if again.InstanceID() != instanceID {
		t.Fatal("reopening changed the stored installation ID")
	}
	if st, err := os.Stat(filepath.Join(opts.BlobsPath, "originals")); err != nil || !st.IsDir() {
		t.Fatalf("original evidence directory not ready: %v", err)
	}
}
