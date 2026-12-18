package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestOpenAndMigrate(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "records.db")
	sqlDB, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer sqlDB.Close()

	inst1, err := InstanceID(ctx, sqlDB)
	if err != nil || inst1 == "" {
		t.Fatalf("InstanceID failed: id=%q err=%v", inst1, err)
	}

	// Reopen should be idempotent and preserve instance_id.
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	sqlDB2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Reopen failed: %v", err)
	}
	defer sqlDB2.Close()

	inst2, err := InstanceID(ctx, sqlDB2)
	if err != nil {
		t.Fatal(err)
	}
	if inst1 != inst2 {
		t.Fatalf("instance_id changed on reopen: %q vs %q", inst1, inst2)
	}
}
