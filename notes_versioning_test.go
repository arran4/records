package records_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/web"
)

func TestContextualNotes_VersioningPrecedenceAuthAndAudit(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "notes@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	other, err := svc.CreateUser(ctx, ownerActor, records.BootstrapInput{
		Email:       "other-notes@example.test",
		DisplayName: "Other",
		Password:    "secret1234",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	otherActor := humanActor(other)

	gName := "Household"
	grp, err := svc.CreateGroup(ctx, ownerActor, records.CreateGroupInput{Name: &gName, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatal(err)
	}
	vendor, err := svc.CreateVendor(ctx, ownerActor, records.CreateVendorInput{
		CanonicalName: "Corner Mart",
		GroupID:       &grp.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	recList, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			VendorID:     vendor.ID,
			VendorName:   vendor.CanonicalName,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := recList[0]

	hoList, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeHumanOnly,
		Facts:          &domain.RecordFacts{DocumentKind: domain.KindDocument, VendorName: "PrivateDoc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	hoRec := hoList[0]

	// Create notes at every context level: account, queue, group, vendor, record.
	nAccount, err := svc.UpsertNote(ctx, ownerActor, records.UpsertNoteInput{ContextKind: "account", Title: "Account", Body: "acct v1"})
	if err != nil {
		t.Fatal(err)
	}
	nQueue, err := svc.UpsertNote(ctx, ownerActor, records.UpsertNoteInput{ContextKind: "queue", Title: "Queue", Body: "queue v1"})
	if err != nil {
		t.Fatal(err)
	}
	gid := grp.ID
	nGroup, err := svc.UpsertNote(ctx, ownerActor, records.UpsertNoteInput{ContextKind: "group", GroupID: &gid, Title: "Group", Body: "group v1"})
	if err != nil {
		t.Fatal(err)
	}
	nVendor, err := svc.UpsertNote(ctx, ownerActor, records.UpsertNoteInput{ContextKind: "vendor", TargetID: vendor.ID, Title: "Vendor", Body: "vendor v1"})
	if err != nil {
		t.Fatal(err)
	}
	nRecord, err := svc.UpsertNote(ctx, ownerActor, records.UpsertNoteInput{ContextKind: "record", TargetID: rec.ID, Title: "Record", Body: "record v1"})
	if err != nil {
		t.Fatal(err)
	}
	nHidden, err := svc.UpsertNote(ctx, ownerActor, records.UpsertNoteInput{ContextKind: "record", TargetID: hoRec.ID, Title: "Secret", Body: "human only"})
	if err != nil {
		t.Fatal(err)
	}

	// Update record note with ExpectedVersion=1 -> v2; stale ExpectedVersion=1 -> conflict!
	v1 := int64(1)
	nRecordV2, err := svc.UpsertNote(ctx, ownerActor, records.UpsertNoteInput{
		ID:              nRecord.ID,
		Title:           "Record Updated",
		Body:            "record v2",
		ExpectedVersion: &v1,
	})
	if err != nil {
		t.Fatalf("update note v2: %v", err)
	}
	if nRecordV2.CurrentVersion != 2 || nRecordV2.ContextKind != "record" || nRecordV2.TargetID != rec.ID {
		t.Fatalf("unexpected v2 note: %+v", nRecordV2)
	}
	if _, err := svc.UpsertNote(ctx, ownerActor, records.UpsertNoteInput{
		ID:              nRecord.ID,
		Title:           "Stale",
		Body:            "should fail",
		ExpectedVersion: &v1,
	}); err == nil {
		t.Fatal("expected note_version_conflict for stale expected_version")
	} else {
		var apiErr *domain.APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "note_version_conflict" {
			t.Fatalf("expected note_version_conflict, got %v", err)
		}
	}

	// GetNote returns immutable version history (v2 then v1).
	full, err := svc.GetNote(ctx, ownerActor, nRecord.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Versions) != 2 || full.Versions[0].Version != 2 || full.Versions[1].Version != 1 || full.Versions[1].Body != "record v1" {
		t.Fatalf("unexpected version history: %+v", full.Versions)
	}

	// Deterministic precedence: record > vendor > group > queue > account.
	resolved, err := svc.ResolveContextualNotes(ctx, ownerActor, string(domain.ScopeGroup), grp.ID, vendor.ID, rec.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{nRecord.ID, nVendor.ID, nGroup.ID, nQueue.ID, nAccount.ID}
	if len(resolved) != len(wantOrder) {
		t.Fatalf("expected %d resolved notes, got %d: %+v", len(wantOrder), len(resolved), resolved)
	}
	for i, wantID := range wantOrder {
		if resolved[i].ID != wantID {
			t.Fatalf("resolved[%d] = %s (%s), want %s", i, resolved[i].ID, resolved[i].ContextKind, wantID)
		}
	}

	// Authorization boundaries: other user cannot read owner's notes.
	if _, err := svc.GetNote(ctx, otherActor, nRecord.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other user expected ErrNotFound, got %v", err)
	}

	// Agent cannot see note attached to human_only record, and PrepareRecordForAIProcessing returns ApplicableNotes.
	rawTok, _, err := svc.CreateAgentToken(ctx, ownerActor, records.CreateAgentTokenInput{
		Name:   "ai",
		Scopes: []string{domain.ScopeCasesRead, domain.ScopeContextRead, domain.ScopeProposalsWrite},
	})
	if err != nil {
		t.Fatal(err)
	}
	agentActor, err := svc.AuthenticateBearerToken(ctx, rawTok)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetNote(ctx, agentActor, nHidden.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("agent must not read human_only record note, got %v", err)
	}
	prep, err := svc.PrepareRecordForAIProcessing(ctx, agentActor, rec.ID, records.ClaimAITaskInput{})
	if err != nil {
		t.Fatalf("PrepareRecordForAIProcessing: %v", err)
	}
	if len(prep.ApplicableNotes) != 5 || prep.ApplicableNotes[0].ID != nRecord.ID || prep.ApplicableNotes[0].CurrentVersion != 2 {
		t.Fatalf("unexpected ApplicableNotes: %+v", prep.ApplicableNotes)
	}

	// SubmitProposal audits source_note_versions in proposal_submitted event.
	noteRef := nRecord.ID + "@v2"
	if _, err := svc.SubmitProposal(ctx, agentActor, rec.ID, records.SubmitProposalInput{
		BaseRevisionID:     rec.RevisionID,
		Facts:              rec.Facts,
		SourceNoteVersions: []string{noteRef},
		Comment:            "Applied record note",
	}); err != nil {
		t.Fatalf("SubmitProposal: %v", err)
	}
	hist, err := svc.GetCaseHistory(ctx, ownerActor, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundAudit := false
	for _, ev := range hist {
		if ev.Type == "proposal_submitted" {
			raw, _ := json.Marshal(ev.Payload)
			if strings.Contains(string(raw), noteRef) {
				foundAudit = true
			}
		}
	}
	if !foundAudit {
		t.Fatalf("expected %q in proposal_submitted event payload", noteRef)
	}

	// REST GET /api/v1/notes?context_kind=record&target_id=... and GET /api/v1/notes/{id}.
	apiSrv := api.NewServer(svc, api.ServerConfig{})
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/notes?context_kind=record&target_id="+url.QueryEscape(rec.ID), nil)
	listReq.Header.Set("Authorization", "Bearer "+rawTok)
	listRW := httptest.NewRecorder()
	apiSrv.ServeHTTP(listRW, listReq)
	if listRW.Code != http.StatusOK || !strings.Contains(listRW.Body.String(), "Record Updated") {
		t.Fatalf("REST list notes failed: %d %s", listRW.Code, listRW.Body.String())
	}
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/notes/"+url.PathEscape(nRecord.ID), nil)
	getReq.Header.Set("Authorization", "Bearer "+rawTok)
	getRW := httptest.NewRecorder()
	apiSrv.ServeHTTP(getRW, getReq)
	if getRW.Code != http.StatusOK || !strings.Contains(getRW.Body.String(), `"version":2`) {
		t.Fatalf("REST get note failed: %d %s", getRW.Code, getRW.Body.String())
	}

	// SSR /records/{id} and /inbox display expandable contextual notes panel.
	webHandler := web.NewAppHandler(svc, web.Config{})
	rawSess, _, _, err := svc.Login(ctx, "notes@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}
	recReq := httptest.NewRequest(http.MethodGet, "/records/"+url.PathEscape(rec.ID), nil)
	recReq.AddCookie(&http.Cookie{Name: "records_session", Value: rawSess})
	recRW := httptest.NewRecorder()
	webHandler.ServeHTTP(recRW, recReq)
	if recRW.Code != http.StatusOK || !strings.Contains(recRW.Body.String(), "Contextual instructions &amp; notes") || !strings.Contains(recRW.Body.String(), "Record Updated") {
		t.Fatalf("SSR record detail missing contextual notes panel: %d", recRW.Code)
	}
	inboxReq := httptest.NewRequest(http.MethodGet, "/inbox", nil)
	inboxReq.AddCookie(&http.Cookie{Name: "records_session", Value: rawSess})
	inboxRW := httptest.NewRecorder()
	webHandler.ServeHTTP(inboxRW, inboxReq)
	if inboxRW.Code != http.StatusOK || !strings.Contains(inboxRW.Body.String(), "Queue instructions &amp; notes") || !strings.Contains(inboxRW.Body.String(), "queue v1") {
		t.Fatalf("SSR inbox missing queue notes panel: %d", inboxRW.Code)
	}
}
