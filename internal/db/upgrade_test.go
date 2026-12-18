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
