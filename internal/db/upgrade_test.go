package db

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/arran4/records/internal/db/sqlc"
)

func TestUpgradePopulatedV1ToV2PreservesData(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	dsn := fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)", dbPath)

	rawDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	rawDB.SetMaxOpenConns(1)

	// Migrate only up to version 1.
	if err := MigrateTo(ctx, rawDB, 1); err != nil {
		_ = rawDB.Close()
		t.Fatalf("MigrateTo(1): %v", err)
	}
	if err := ensureInstanceMeta(ctx, rawDB); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	inst1, err := InstanceID(ctx, rawDB)
	if err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}

	// Populate representative v1 rows via SQLC queries.
	q := sqlc.New(rawDB)
	if err := q.InsertAccount(ctx, sqlc.InsertAccountParams{
		ID:            "acc-1",
		Email:         "you@upgrade.test",
		DisplayName:   "You",
		PasswordHash:  "$2a$10$hash",
		IsAdmin:       1,
		SelfContactID: "ct-1",
		CreatedAt:     "2026-12-18T00:00:00Z",
	}); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := q.InsertGroup(ctx, sqlc.InsertGroupParams{
		ID:                 "grp-1",
		Name:               sql.NullString{String: "Household", Valid: true},
		IsPersonal:         0,
		CreatedByAccountID: "acc-1",
		ApprovalPolicy:     "single_member",
		DefaultCurrency:    "AUD",
		CreatedAt:          "2026-12-18T00:00:00Z",
		UpdatedAt:          "2026-12-18T00:00:00Z",
	}); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := q.InsertGroupMember(ctx, sqlc.InsertGroupMemberParams{
		ID:          "gm-1",
		GroupID:     "grp-1",
		PartyKind:   "member",
		PartyID:     "acc-1",
		AccountID:   sql.NullString{String: "acc-1", Valid: true},
		DisplayName: "You",
		Role:        "owner",
		CreatedAt:   "2026-12-18T00:00:00Z",
	}); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := q.InsertCase(ctx, sqlc.InsertCaseParams{
		ID:                "case-1",
		OwnerAccountID:    "acc-1",
		ScopeKind:         "group",
		GroupID:           sql.NullString{String: "grp-1", Valid: true},
		ProcessingMode:    "normal",
		ApprovalState:     "approved",
		CurrentRevisionID: "rev-1",
		CaptureNote:       "Pre-upgrade populated case",
		OriginInstanceID:  inst1,
		DocumentKind:      "receipt",
		VendorName:        "Woolworths",
		RecordDate:        "2026-12-14",
		Currency:          "AUD",
		TotalMinor:        sql.NullInt64{Int64: 8640, Valid: true},
		LabelsJson:        "[]",
		CreatedAt:         "2026-12-18T00:00:00Z",
		UpdatedAt:         "2026-12-18T00:00:00Z",
	}); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := q.InsertAsset(ctx, sqlc.InsertAssetParams{
		ID:               "asset-1",
		OwnerAccountID:   "acc-1",
		ScopeKind:        "group",
		GroupID:          sql.NullString{String: "grp-1", Valid: true},
		OwnerPartyKind:   "member",
		OwnerPartyID:     "acc-1",
		OwnerLabel:       "You",
		CaseID:           sql.NullString{String: "case-1", Valid: true},
		LineID:           "line-1",
		Name:             "Kettle",
		Quantity:         "1",
		OriginInstanceID: inst1,
		CreatedByActorID: "acc-1",
		CreatedAt:        "2026-12-18T00:00:00Z",
		UpdatedAt:        "2026-12-18T00:00:00Z",
	}); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	_ = rawDB.Close()

	// Reopen via full db.Open -> applies v2 index migration on populated DB!
	upgradedDB, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open (upgrade to latest): %v", err)
	}
	defer upgradedDB.Close()

	inst2, err := InstanceID(ctx, upgradedDB)
	if err != nil || inst2 != inst1 {
		t.Fatalf("instance_id changed after upgrade: %q vs %q (err=%v)", inst1, inst2, err)
	}
	uq := sqlc.New(upgradedDB)
	gotCase, err := uq.GetCaseByID(ctx, "case-1")
	if err != nil || gotCase.CaptureNote != "Pre-upgrade populated case" || gotCase.ApprovalState != "approved" {
		t.Fatalf("upgraded case data mismatch: %+v (err=%v)", gotCase, err)
	}
	assets, err := uq.ListAssetsByCase(ctx, sql.NullString{String: "case-1", Valid: true})
	if err != nil || len(assets) != 1 || assets[0].Name != "Kettle" {
		t.Fatalf("upgraded asset data mismatch: %+v (err=%v)", assets, err)
	}
}

func TestUpgradePopulatedV1ToLatestAllMigrations(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_latest.db")
	dsn := fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)", dbPath)

	rawDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	rawDB.SetMaxOpenConns(1)
	if err := MigrateTo(ctx, rawDB, 1); err != nil {
		_ = rawDB.Close()
		t.Fatalf("MigrateTo(1): %v", err)
	}
	if err := ensureInstanceMeta(ctx, rawDB); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	instID, err := InstanceID(ctx, rawDB)
	if err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	// Seed legacy v1 account, case, and attachment using raw v1 columns (pre-00007..00010).
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO accounts (id, email, display_name, password_hash, is_admin, self_contact_id, created_at) VALUES ('a1','u@test','U','hash',1,'c1','2026-12-01T00:00:00Z')`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO cases (id, owner_account_id, scope_kind, processing_mode, approval_state, current_revision_id, origin_instance_id, created_at, updated_at) VALUES ('k1','a1','uncategorized','normal','draft','r1',?,'2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`, instID); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO attachments (id, case_id, role, display_name, mime_type, size_bytes, sha256, source, uploaded_by_actor_id, created_at) VALUES ('att1','k1','original','old.jpg','image/jpeg',123,'deadbeef','web','a1','2026-12-01T00:00:00Z')`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO context_notes (id, scope_kind, owner_account_id, title, body, updated_by_actor_id, created_at, updated_at) VALUES ('note1','account','a1','Legacy Note','Keep receipts','a1','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	_ = rawDB.Close()

	// Full upgrade through latest (00011).
	upgraded, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(latest) failed: %v", err)
	}
	defer upgraded.Close()

	uq := sqlc.New(upgraded)
	atts, err := uq.ListAttachmentsByCase(ctx, "k1")
	if err != nil || len(atts) != 1 || atts[0].IsPreferred != 1 || atts[0].EvidenceGroupID != "" {
		t.Fatalf("legacy attachment upgrade mismatch: %+v err=%v", atts, err)
	}
	if _, err := uq.ListInformationRequestsByCase(ctx, "k1"); err != nil {
		t.Fatalf("case_information_requests query failed post-upgrade: %v", err)
	}
	if err := uq.InsertEvidenceDownload(ctx, sqlc.InsertEvidenceDownloadParams{
		ID:                 "dl1",
		OwnerAccountID:     "a1",
		CreatedByActorKind: "agent",
		CreatedByTokenID:   "tok1",
		CaseID:             "k1",
		AttachmentID:       "att1",
		TokenHash:          "h1",
		ExpiresAt:          "2099-01-01T00:00:00Z",
		CreatedAt:          "2026-12-23T00:00:00Z",
	}); err != nil {
		t.Fatalf("evidence_downloads insert post-upgrade failed: %v", err)
	}
	if err := uq.RevokeEvidenceDownloadsByTokenID(ctx, sqlc.RevokeEvidenceDownloadsByTokenIDParams{
		RevokedAt:        sql.NullString{String: "2026-12-23T01:00:00Z", Valid: true},
		CreatedByTokenID: "tok1",
	}); err != nil {
		t.Fatalf("evidence_downloads revocation post-upgrade failed: %v", err)
	}
	noteRow, err := uq.GetContextNoteByID(ctx, "note1")
	if err != nil || noteRow.ContextKind != "account" || noteRow.CurrentVersion != 1 {
		t.Fatalf("legacy context_note upgrade mismatch: %+v err=%v", noteRow, err)
	}
	vers, err := uq.ListContextNoteVersions(ctx, "note1")
	if err != nil || len(vers) != 1 || vers[0].Version != 1 || vers[0].Body != "Keep receipts" {
		t.Fatalf("legacy context_note_versions backfill mismatch: %+v err=%v", vers, err)
	}
}
