package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/service"
	"github.com/arran4/records/internal/storage"
	"golang.org/x/tools/txtar"
)

func loadTxtar(t *testing.T, name string) map[string][]byte {
	t.Helper()
	ar, err := txtar.ParseFile(filepath.Join("..", "..", "testdata", "scenarios", name))
	if err != nil {
		t.Fatalf("parse txtar %s: %v", name, err)
	}
	out := make(map[string][]byte, len(ar.Files))
	for _, f := range ar.Files {
		// Preserve exact raw bytes from the archive; JSON unmarshaling ignores trailing whitespace.
		out[f.Name] = append([]byte(nil), f.Data...)
	}
	return out
}

func newTestService(t *testing.T) *service.Service {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 10<<20)
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}
	svc, err := service.New(ctx, sqlDB, blobs, service.Config{LeaseDuration: 2 * time.Minute})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc
}

func humanActor(acc *domain.Account) *domain.Actor {
	return &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            acc.IsAdmin,
	}
}

func ptrInt64(v int64) *int64 { return &v }
func ptrBool(v bool) *bool    { return &v }

func TestScenario01_CaptureIsolationAndGroupNaming(t *testing.T) {
	ctx := context.Background()
	files := loadTxtar(t, "01_capture_and_isolation.txtar")
	svc := newTestService(t)

	var spec struct {
		AliceEmail         string `json:"alice_email"`
		AliceName          string `json:"alice_name"`
		AlexEmail          string `json:"alex_email"`
		AlexName           string `json:"alex_name"`
		AlanaEmail         string `json:"alana_email"`
		AlanaName          string `json:"alana_name"`
		OutsiderEmail      string `json:"outsider_email"`
		OutsiderName       string `json:"outsider_name"`
		PrivateVendorName  string `json:"private_vendor_name"`
		PrivateVendorAlias string `json:"private_vendor_alias"`
	}
	if err := json.Unmarshal(files["specs.json"], &spec); err != nil {
		t.Fatal(err)
	}

	aliceAcc, err := svc.Bootstrap(ctx, service.BootstrapInput{Email: spec.AliceEmail, DisplayName: spec.AliceName, Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	alexAcc, err := svc.CreateUser(ctx, nil, service.BootstrapInput{Email: spec.AlexEmail, DisplayName: spec.AlexName, Password: "password123"}, false)
	if err != nil {
		t.Fatal(err)
	}
	alanaAcc, err := svc.CreateUser(ctx, nil, service.BootstrapInput{Email: spec.AlanaEmail, DisplayName: spec.AlanaName, Password: "password123"}, false)
	if err != nil {
		t.Fatal(err)
	}
	eveAcc, err := svc.CreateUser(ctx, nil, service.BootstrapInput{Email: spec.OutsiderEmail, DisplayName: spec.OutsiderName, Password: "password123"}, false)
	if err != nil {
		t.Fatal(err)
	}

	alice := humanActor(aliceAcc)
	alex := humanActor(alexAcc)
	eve := humanActor(eveAcc)

	// Private vendor alias & note for Alice.
	if _, err := svc.CreateVendor(ctx, alice, service.CreateVendorInput{
		CanonicalName: spec.PrivateVendorName,
		Aliases:       []string{spec.PrivateVendorAlias},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpsertNote(ctx, alice, service.UpsertNoteInput{
		Title: "Private note",
		Body:  string(files["note_private.txt"]),
	}); err != nil {
		t.Fatal(err)
	}

	// Capture private multi-file Uncategorized case for Alice.
	privCases, err := svc.CaptureCases(ctx, alice, service.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Private pharmacy receipt",
		Files: []service.CaptureFileInput{
			{Filename: "receipt_private.txt", Reader: bytes.NewReader(files["receipt_private.txt"])},
			{Filename: "note_private.txt", Reader: bytes.NewReader(files["note_private.txt"])},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	privCase := privCases[0]
	if privCase.Scope.Kind != domain.ScopeUncategorized || len(privCase.Attachments) != 2 {
		t.Fatalf("unexpected private case: %+v", privCase)
	}

	// Create unnamed direct group with Alex -> displays "With Alex" for Alice, "With Alice" for Alex!
	withAlex, err := svc.CreateGroup(ctx, alice, service.CreateGroupInput{
		Members: []service.GroupMemberInput{{PartyKind: domain.PartyMember, PartyID: alexAcc.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if withAlex.DisplayName != "With Alex" {
		t.Fatalf("Alice sees DisplayName=%q, want 'With Alex'", withAlex.DisplayName)
	}
	alexViewOfGroup, err := svc.GetGroup(ctx, alex, withAlex.ID)
	if err != nil {
		t.Fatal(err)
	}
	if alexViewOfGroup.DisplayName != "With Alice" {
		t.Fatalf("Alex sees DisplayName=%q, want 'With Alice'", alexViewOfGroup.DisplayName)
	}

	// Unnamed group with Alex and Alana -> "With Alex and Alana".
	withAlexAlana, err := svc.CreateGroup(ctx, alice, service.CreateGroupInput{
		Members: []service.GroupMemberInput{
			{PartyKind: domain.PartyMember, PartyID: alexAcc.ID},
			{PartyKind: domain.PartyMember, PartyID: alanaAcc.ID},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if withAlexAlana.DisplayName != "With Alex and Alana" {
		t.Fatalf("Alice sees DisplayName=%q, want 'With Alex and Alana'", withAlexAlana.DisplayName)
	}

	// Nested groups: Household (Alice + Alex) -> Dinner (Alice only): Alex must NOT inherit access to Dinner!
	hhName := "Household"
	household, err := svc.CreateGroup(ctx, alice, service.CreateGroupInput{
		Name:    &hhName,
		Members: []service.GroupMemberInput{{PartyKind: domain.PartyMember, PartyID: alexAcc.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	dinnerName := "Dinner"
	dinner, err := svc.CreateGroup(ctx, alice, service.CreateGroupInput{
		Name:     &dinnerName,
		ParentID: &household.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Cycle prevention check.
	if _, err := svc.UpdateGroup(ctx, alice, household.ID, service.UpdateGroupInput{ParentID: &dinner.ID}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected cycle prevention error, got %v", err)
	}

	// Capture into Dinner (Alice only) and into Household (Alice + Alex).
	dinnerCases, err := svc.CaptureCases(ctx, alice, service.CaptureCaseInput{
		Scope:       domain.Scope{Kind: domain.ScopeGroup, GroupID: dinner.ID},
		CaptureNote: "Alice private dinner child group",
		Files:       []service.CaptureFileInput{{Filename: "receipt_shared.txt", Reader: bytes.NewReader(files["receipt_shared.txt"])}},
	})
	if err != nil {
		t.Fatal(err)
	}
	dinnerCase := dinnerCases[0]

	// Alex cannot see Alice's Uncategorized case, cannot open its blob, cannot see Dinner child group, cannot see Eve's stuff.
	if _, err := svc.GetCase(ctx, alex, privCase.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for Alex reading Alice private case, got %v", err)
	}
	if _, _, err := svc.OpenAttachment(ctx, alex, privCase.ID, privCase.Attachments[0].ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for Alex opening Alice private blob, got %v", err)
	}
	if _, err := svc.GetCase(ctx, alex, dinnerCase.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for Alex reading child Dinner case without membership, got %v", err)
	}
	if _, err := svc.GetGroup(ctx, alex, dinner.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for Alex reading child Dinner group, got %v", err)
	}

	// Eve (outsider) sees zero cases, zero AI tasks, zero Alice private vendor aliases, zero notes.
	eveCases, err := svc.ListCases(ctx, eve, service.ListCasesFilter{View: "all"})
	if err != nil || len(eveCases.Items) != 0 {
		t.Fatalf("expected 0 cases for Eve, got %d (err=%v)", len(eveCases.Items), err)
	}
	eveCtx, err := svc.GetContext(ctx, eve, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(eveCtx.Vendors) != 0 || len(eveCtx.Notes) != 0 {
		t.Fatalf("expected no leaked private vendors/notes to Eve: %+v", eveCtx)
	}
	eveTasks, err := svc.ListAITasks(ctx, eve, service.ListAITasksFilter{View: "all"})
	if err != nil || len(eveTasks) != 0 {
		t.Fatalf("expected 0 AI tasks for Eve, got %d (err=%v)", len(eveTasks), err)
	}

	// Eve cannot capture into Household.
	if _, err := svc.CaptureCases(ctx, eve, service.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeGroup, GroupID: household.ID},
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound when Eve captures into Household, got %v", err)
	}
}

func TestScenario02_AIQueueRedoAndStaleConflict(t *testing.T) {
	ctx := context.Background()
	files := loadTxtar(t, "02_ai_queue_and_redo.txtar")
	svc := newTestService(t)

	acc, err := svc.Bootstrap(ctx, service.BootstrapInput{Email: "user@example.test", DisplayName: "Owner", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	human := humanActor(acc)
	rawTok, _, err := svc.CreateAgentToken(ctx, human, service.CreateAgentTokenInput{Name: "test-agent"})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := svc.AuthenticateBearerToken(ctx, rawTok)
	if err != nil {
		t.Fatal(err)
	}

	// 1. human_only case must NEVER appear in AI tasks or accept proposals.
	hoList, err := svc.CaptureCases(ctx, human, service.CaptureCaseInput{
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Sensitive tax document",
		Files:          []service.CaptureFileInput{{Filename: "invoice.pdf", Reader: bytes.NewReader(files["invoice.pdf"])}},
	})
	if err != nil {
		t.Fatal(err)
	}
	hoCase := hoList[0]

	// 2. human_first case is hidden from AI until human explicitly releases it via QueueAI.
	hfList, err := svc.CaptureCases(ctx, human, service.CaptureCaseInput{
		ProcessingMode: domain.ModeHumanFirst,
		CaptureNote:    "Hold until triaged",
		Files:          []service.CaptureFileInput{{Filename: "invoice.pdf", Reader: bytes.NewReader(files["invoice.pdf"])}},
	})
	if err != nil {
		t.Fatal(err)
	}
	hfCase := hfList[0]

	tasks, err := svc.ListAITasks(ctx, agent, service.ListAITasksFilter{View: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 {
		t.Fatalf("expected 0 eligible AI tasks for human_only/unreleased human_first, got %d", len(tasks))
	}

	// Direct proposal against human_only or unreleased human_first must conceal existence (ErrNotFound).
	var prop1 service.SubmitProposalInput
	if err := json.Unmarshal(files["proposal_v1.json"], &prop1); err != nil {
		t.Fatal(err)
	}
	prop1.BaseRevisionID = hoCase.RevisionID
	if _, err := svc.SubmitProposal(ctx, agent, hoCase.ID, prop1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on human_only SubmitProposal, got %v", err)
	}
	prop1.BaseRevisionID = hfCase.RevisionID
	if _, err := svc.SubmitProposal(ctx, agent, hfCase.ID, prop1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on unreleased human_first SubmitProposal, got %v", err)
	}

	// Release human_first to AI -> now appears in AI queue!
	hfReleased, err := svc.QueueAI(ctx, human, hfCase.ID, service.RevisionActionInput{
		BaseRevisionID: hfCase.RevisionID,
		Comment:        "Please extract invoice lines",
	})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err = svc.ListAITasks(ctx, agent, service.ListAITasksFilter{View: "all"})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 AI task after release, got %d (err=%v)", len(tasks), err)
	}

	claimed, err := svc.ClaimAITask(ctx, agent, tasks[0].Task.ID, service.ClaimAITaskInput{BaseRevisionID: hfReleased.RevisionID})
	if err != nil {
		t.Fatal(err)
	}

	// Submit proposal v1.
	prop1.BaseRevisionID = claimed.Case.RevisionID
	prop1.LeaseID = claimed.Task.LeaseID
	afterProp1, err := svc.SubmitProposal(ctx, agent, hfCase.ID, prop1)
	if err != nil {
		t.Fatal(err)
	}
	if afterProp1.ApprovalState != domain.StatePendingReview || !afterProp1.HasPendingProposal {
		t.Fatalf("unexpected state after proposal: %+v", afterProp1)
	}

	// Human edits branch note & requests AI redo with comment.
	editedFacts := afterProp1.Facts
	editedFacts.VendorLocationName = "Chadstone Homemaker"
	afterRedoReq, err := svc.QueueAI(ctx, human, hfCase.ID, service.RevisionActionInput{
		BaseRevisionID: afterProp1.RevisionID,
		Comment:        "Fix reference to INV-1001-CORRECTED and add Office label, keep my branch edit",
		Facts:          &editedFacts,
	})
	if err != nil {
		t.Fatal(err)
	}
	if afterRedoReq.RevisionID == afterProp1.RevisionID {
		t.Fatal("expected new revision on QueueAI with edited facts")
	}

	// Agent attempting to submit using stale revision ID must receive 409 ErrConflict!
	var prop2 service.SubmitProposalInput
	if err := json.Unmarshal(files["proposal_v2.json"], &prop2); err != nil {
		t.Fatal(err)
	}
	prop2.BaseRevisionID = afterProp1.RevisionID // stale!
	if _, err := svc.SubmitProposal(ctx, agent, hfCase.ID, prop2); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict on stale base_revision_id, got %v", err)
	}

	// Agent claims redo task, sees human's comment and latest edits, and resubmits preserving branch edit!
	redoTasks, err := svc.ListAITasks(ctx, agent, service.ListAITasksFilter{View: "all"})
	if err != nil || len(redoTasks) != 1 {
		t.Fatalf("expected 1 redo task, got %d", len(redoTasks))
	}
	redoClaimed, err := svc.ClaimAITask(ctx, agent, redoTasks[0].Task.ID, service.ClaimAITaskInput{})
	if err != nil {
		t.Fatal(err)
	}
	if redoClaimed.Case.Facts.VendorLocationName != "Chadstone Homemaker" {
		t.Fatalf("expected agent to see human edit 'Chadstone Homemaker', got %q", redoClaimed.Case.Facts.VendorLocationName)
	}
	foundComment := false
	for _, ev := range redoClaimed.History {
		if ev.Type == "queued_for_ai" && ev.Comment == "Fix reference to INV-1001-CORRECTED and add Office label, keep my branch edit" {
			foundComment = true
		}
	}
	if !foundComment {
		t.Fatal("expected agent to see human redo comment in history")
	}

	prop2.BaseRevisionID = redoClaimed.Case.RevisionID
	prop2.LeaseID = redoClaimed.Task.LeaseID
	prop2.Facts.VendorLocationName = redoClaimed.Case.Facts.VendorLocationName
	afterProp2, err := svc.SubmitProposal(ctx, agent, hfCase.ID, prop2)
	if err != nil {
		t.Fatal(err)
	}

	// Human approves.
	approved, err := svc.ApproveRevision(ctx, human, afterProp2.ID, service.ApproveInput{BaseRevisionID: afterProp2.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if approved.ApprovalState != domain.StateApproved || approved.ApprovedRevisionID == "" {
		t.Fatalf("expected approved case, got %+v", approved)
	}

	// Filed case enhancement proposal must NOT overwrite approved_revision_id, and reject_proposal cleanly reverts.
	prop2.BaseRevisionID = approved.RevisionID
	prop2.LeaseID = ""
	prop2.Comment = "Enhancement suggestion"
	prop2.Facts.Reference = "INV-1001-ALT"
	enhanced, err := svc.SubmitProposal(ctx, agent, approved.ID, prop2)
	if err != nil {
		t.Fatal(err)
	}
	if enhanced.ApprovedRevisionID != approved.ApprovedRevisionID || !enhanced.HasPendingProposal {
		t.Fatalf("expected approved_revision_id unchanged while pending enhancement exists")
	}

	reverted, err := svc.ArchiveOrReject(ctx, human, enhanced.ID, service.ArchiveOrRejectInput{
		BaseRevisionID: enhanced.RevisionID,
		Action:         "reject_proposal",
		Comment:        "Keep original approved reference",
	})
	if err != nil {
		t.Fatal(err)
	}
	if reverted.HasPendingProposal || reverted.Facts.Reference != "INV-1001-CORRECTED" {
		t.Fatalf("expected reverted approved facts, got %+v", reverted)
	}
}

func TestScenario03_UnsplitAssetPromotionExactOnce(t *testing.T) {
	ctx := context.Background()
	files := loadTxtar(t, "03_unsplit_asset_promotion.txtar")
	svc := newTestService(t)

	acc, err := svc.Bootstrap(ctx, service.BootstrapInput{Email: "owner@example.test", DisplayName: "Sam", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	human := humanActor(acc)

	// Contact "Jamie" is the legal owner of the drill even though filed in Sam's Personal group!
	jamie, err := svc.CreateContact(ctx, human, service.CreateContactInput{DisplayName: "Jamie"})
	if err != nil {
		t.Fatal(err)
	}
	groups, err := svc.ListGroups(ctx, human)
	if err != nil {
		t.Fatal(err)
	}
	personal := groups[0]

	var facts domain.RecordFacts
	if err := json.Unmarshal(files["facts.json"], &facts); err != nil {
		t.Fatal(err)
	}
	facts.AssetProposals = []domain.AssetProposal{
		{
			LineID:        "drill-line-1",
			Promote:       true,
			Quantity:      "1",
			Name:          "Cordless drill kit",
			Owner:         domain.PartyRef{Kind: domain.PartyContact, ID: jamie.ID},
			WarrantyUntil: "2031-12-13",
			WarrantyNotes: "5 year manufacturer warranty",
			Serial:        "DRILL-9921-XYZ",
			Model:         "Brushless 18V Kit",
		},
	}

	captured, err := svc.CaptureCases(ctx, human, service.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: personal.ID},
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Bunnings drill receipt + warranty email",
		Files: []service.CaptureFileInput{
			{Filename: "bunnings_receipt.pdf", Reader: bytes.NewReader(files["bunnings_receipt.pdf"])},
			{Filename: "warranty_email.eml", Reader: bytes.NewReader(files["warranty_email.eml"])},
		},
		Facts: &facts,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := captured[0]

	approved, err := svc.ApproveRevision(ctx, human, c.ID, service.ApproveInput{BaseRevisionID: c.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if len(approved.LinkedAssets) != 1 {
		t.Fatalf("expected 1 promoted asset, got %d", len(approved.LinkedAssets))
	}
	asset := approved.LinkedAssets[0]
	if asset.Owner.Kind != domain.PartyContact || asset.Owner.ID != jamie.ID || asset.Owner.Label != "Jamie" {
		t.Fatalf("expected separate owner Jamie, got %+v", asset.Owner)
	}
	if asset.Scope.GroupID != personal.ID || asset.WarrantyUntil != "2031-12-13" || asset.VendorLocationName != "Ringwood" {
		t.Fatalf("unexpected asset metadata: %+v", asset)
	}

	// Post-approval correction revision must NOT create a duplicate asset for drill-line-1!
	corrFacts := approved.Facts
	corrFacts.Reference = "INV-8827-R1"
	draft, err := svc.SaveDraft(ctx, human, approved.ID, service.RevisionActionInput{
		BaseRevisionID: approved.RevisionID,
		Comment:        "Fix reference suffix",
		Facts:          &corrFacts,
	})
	if err != nil {
		t.Fatal(err)
	}
	reapproved, err := svc.ApproveRevision(ctx, human, draft.ID, service.ApproveInput{BaseRevisionID: draft.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if len(reapproved.LinkedAssets) != 1 || reapproved.LinkedAssets[0].ID != asset.ID {
		t.Fatalf("expected exact-once asset ID %s, got %+v", asset.ID, reapproved.LinkedAssets)
	}

	// Search inventory by branch/vendor/owner.
	found, err := svc.ListAssets(ctx, human, service.ListAssetsFilter{View: "group", GroupID: personal.ID, Query: "Ringwood"})
	if err != nil || len(found) != 1 {
		t.Fatalf("expected 1 asset in Ringwood search, got %d (err=%v)", len(found), err)
	}
}

func TestScenario04_SplitLedgerRepaymentAndOverride(t *testing.T) {
	ctx := context.Background()
	files := loadTxtar(t, "04_split_ledger_repayment_override.txtar")
	svc := newTestService(t)

	youAcc, err := svc.Bootstrap(ctx, service.BootstrapInput{Email: "you@example.test", DisplayName: "You", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	alexAcc, err := svc.CreateUser(ctx, nil, service.BootstrapInput{Email: "alex@example.test", DisplayName: "Alex", Password: "password123"}, false)
	if err != nil {
		t.Fatal(err)
	}
	you := humanActor(youAcc)

	// Canonical vendor alias Woolies -> Woolworths.
	_, err = svc.CreateVendor(ctx, you, service.CreateVendorInput{
		CanonicalName: "Woolworths",
		Aliases:       []string{"Woolies"},
	})
	if err != nil {
		t.Fatal(err)
	}

	hhName := "Household"
	group, err := svc.CreateGroup(ctx, you, service.CreateGroupInput{
		Name:    &hhName,
		Members: []service.GroupMemberInput{{PartyKind: domain.PartyMember, PartyID: alexAcc.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var facts domain.RecordFacts
	if err := json.Unmarshal(files["woolworths_8640.json"], &facts); err != nil {
		t.Fatal(err)
	}
	youRef := domain.PartyRef{Kind: domain.PartyMember, ID: youAcc.ID}
	alexRef := domain.PartyRef{Kind: domain.PartyMember, ID: alexAcc.ID}

	facts.Funding = []domain.Contribution{
		{Payer: youRef, AmountMinor: ptrInt64(6000), Provenance: "explicit"},
		{Payer: alexRef, AmountMinor: ptrInt64(2640), Provenance: "explicit"},
	}
	// Line 1 (2450): 1:1 shares -> 1225 / 1225
	facts.Lines[0].Allocations = []domain.Allocation{
		{Participant: youRef, Method: "shares", Value: "1"},
		{Participant: alexRef, Method: "shares", Value: "1"},
	}
	// Line 2 (1820): 1:1 shares -> 910 / 910
	facts.Lines[1].Allocations = []domain.Allocation{
		{Participant: youRef, Method: "shares", Value: "1"},
		{Participant: alexRef, Method: "shares", Value: "1"},
	}
	// Line 3 (2350): 50% / 50% -> 1175 / 1175
	facts.Lines[2].Allocations = []domain.Allocation{
		{Participant: youRef, Method: "percent", Value: "50"},
		{Participant: alexRef, Method: "percent", Value: "50"},
	}
	// Line 4 (2020): You 2020 / Alex 0
	facts.Lines[3].Allocations = []domain.Allocation{
		{Participant: youRef, Method: "amount", Value: "2020"},
		{Participant: alexRef, Method: "amount", Value: "0"},
	}

	captured, err := svc.CaptureCases(ctx, you, service.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: group.ID},
		ProcessingMode: domain.ModeHumanOnly,
		Files: []service.CaptureFileInput{
			{Filename: "receipt.jpg", Reader: bytes.NewReader(files["receipt.jpg"])},
			{Filename: "order_confirmation.pdf", Reader: bytes.NewReader(files["order_confirmation.pdf"])},
		},
		Facts: &facts,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := captured[0]
	if c.Facts.VendorName != "Woolworths" {
		t.Fatalf("expected vendor canonicalized from Woolies -> Woolworths, got %q", c.Facts.VendorName)
	}

	approved, err := svc.ApproveRevision(ctx, you, c.ID, service.ApproveInput{BaseRevisionID: c.RevisionID})
	if err != nil {
		t.Fatal(err)
	}

	// Verify ledger: Alex owes You AUD 6.70 (670 minor units).
	ledger1, err := svc.GetGroupLedger(ctx, you, group.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ledger1.PairwiseSummaries) != 1 || ledger1.PairwiseSummaries[0].AmountMinor != 670 || ledger1.PairwiseSummaries[0].Debtor.ID != alexAcc.ID {
		t.Fatalf("expected Alex owes You 670, got %+v", ledger1.PairwiseSummaries)
	}

	// Separate repayment of 6.70 -> net 0 while original contributions remain unchanged.
	if _, err := svc.RecordRepayment(ctx, you, group.ID, service.RecordRepaymentInput{
		From:         alexRef,
		To:           youRef,
		Currency:     "AUD",
		AmountMinor:  670,
		LinkedCaseID: approved.ID,
		Reference:    "PAY-670",
		Note:         "Settled Woolworths",
	}); err != nil {
		t.Fatal(err)
	}
	ledger2, err := svc.GetGroupLedger(ctx, you, group.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range ledger2.Balances {
		if b.NetMinor != 0 {
			t.Fatalf("expected net 0 after repayment, got %+v", b)
		}
	}
	// Reload original case -> funding still 6000 / 2640.
	reloaded, err := svc.GetCase(ctx, you, approved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if *reloaded.Facts.Funding[0].AmountMinor != 6000 || *reloaded.Facts.Funding[1].AmountMinor != 2640 {
		t.Fatalf("original funding mutated after repayment: %+v", reloaded.Facts.Funding)
	}

	// Discrepancy override scenario: split receipt with mismatched funding (paid 5000 vs total 10000).
	badFacts := domain.RecordFacts{
		DocumentKind:  domain.KindReceipt,
		VendorName:    "Coles",
		RecordDate:    "2026-12-15",
		Currency:      "AUD",
		TotalMinor:    ptrInt64(10000),
		PaymentStatus: domain.PaymentPaid,
		SplitEnabled:  true,
		Lines: []domain.LineItem{
			{
				ID:             "bad-l1",
				Description:    "Dinner items",
				LineTotalMinor: ptrInt64(10000),
				Allocations: []domain.Allocation{
					{Participant: youRef, Method: "percent", Value: "50"},
					{Participant: alexRef, Method: "percent", Value: "50"},
				},
			},
		},
		Funding: []domain.Contribution{
			{Payer: youRef, AmountMinor: ptrInt64(5000), Provenance: "explicit"},
		},
	}
	badCaptured, err := svc.CaptureCases(ctx, you, service.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: group.ID},
		ProcessingMode: domain.ModeHumanOnly,
		Facts:          &badFacts,
	})
	if err != nil {
		t.Fatal(err)
	}
	badCase := badCaptured[0]

	// Normal approval MUST fail.
	if _, err := svc.ApproveRevision(ctx, you, badCase.ID, service.ApproveInput{BaseRevisionID: badCase.RevisionID}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation on discrepant normal approval, got %v", err)
	}
	// Explicit human override with reason succeeds, records audit event, and excludes unresolved split from balance!
	overridden, err := svc.ApproveRevision(ctx, you, badCase.ID, service.ApproveInput{
		BaseRevisionID:        badCase.RevisionID,
		OverrideDiscrepancies: true,
		Reason:                "Waiting on Alex receipt confirmation for remaining 50.00",
	})
	if err != nil {
		t.Fatal(err)
	}
	if overridden.ApprovalState != domain.StateApprovedWithDiscrepancy || !overridden.FinancialUnresolved {
		t.Fatalf("expected approved_with_discrepancy & financial_unresolved, got %+v", overridden)
	}

	ledger3, err := svc.GetGroupLedger(ctx, you, group.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ledger3.UnresolvedCaseIDs) != 1 || ledger3.UnresolvedCaseIDs[0] != overridden.ID {
		t.Fatalf("expected unresolved case %s in ledger, got %+v", overridden.ID, ledger3.UnresolvedCaseIDs)
	}
	for _, b := range ledger3.Balances {
		if b.NetMinor != 0 {
			t.Fatalf("expected unresolved split excluded from authoritative balance, got %+v", b)
		}
	}

	// Post-approval correction fixes funding to 5000 + 5000 -> resolves discrepancy and updates balance cleanly!
	fixedFacts := overridden.Facts
	fixedFacts.Funding = append(fixedFacts.Funding, domain.Contribution{Payer: alexRef, AmountMinor: ptrInt64(5000), Provenance: "explicit"})
	fixedDraft, err := svc.SaveDraft(ctx, you, overridden.ID, service.RevisionActionInput{
		BaseRevisionID: overridden.RevisionID,
		Comment:        "Confirmed Alex paid remaining 50.00",
		Facts:          &fixedFacts,
	})
	if err != nil {
		t.Fatal(err)
	}
	resolvedCase, err := svc.ApproveRevision(ctx, you, fixedDraft.ID, service.ApproveInput{BaseRevisionID: fixedDraft.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if resolvedCase.ApprovalState != domain.StateApproved || resolvedCase.FinancialUnresolved {
		t.Fatalf("expected resolved approved state, got %+v", resolvedCase)
	}
	ledger4, err := svc.GetGroupLedger(ctx, you, group.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ledger4.UnresolvedCaseIDs) != 0 {
		t.Fatalf("expected 0 unresolved cases after correction, got %+v", ledger4.UnresolvedCaseIDs)
	}
	// Avoid unused io import warning if any.
	_ = io.EOF
	_ = ptrBool
}

// Exercise the queue action used by Save draft & next against real storage.
// An unchanged draft must not disturb a worker; editing a draft must not
// leave the task's base revision stale.
func TestSaveDraftAndNextPreservesInitialAIWork(t *testing.T) {
	ctx := context.Background()
	files := loadTxtar(t, "02_ai_queue_and_redo.txtar")
	svc := newTestService(t)

	acc, err := svc.Bootstrap(ctx, service.BootstrapInput{
		Email: "review@example.test", DisplayName: "Owner", Password: "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	human := humanActor(acc)
	raw, _, err := svc.CreateAgentToken(ctx, human, service.CreateAgentTokenInput{Name: "test-agent"})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := svc.AuthenticateBearerToken(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	cases, err := svc.CaptureCases(ctx, human, service.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		Files: []service.CaptureFileInput{
			{Filename: "invoice.pdf", Reader: bytes.NewReader(files["invoice.pdf"])},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := cases[0]
	if c.PendingAITask == nil {
		t.Fatal("normal capture should already have an initial AI task")
	}
	taskID := c.PendingAITask.ID

	unchanged, err := svc.QueueAI(ctx, human, c.ID, service.RevisionActionInput{BaseRevisionID: c.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.RevisionID != c.RevisionID || unchanged.PendingAITask == nil || unchanged.PendingAITask.ID != taskID {
		t.Fatal("unchanged draft unexpectedly replaced the initial revision or task")
	}

	claimed, err := svc.ClaimAITask(ctx, agent, taskID, service.ClaimAITaskInput{BaseRevisionID: c.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	stillLeased, err := svc.QueueAI(ctx, human, c.ID, service.RevisionActionInput{BaseRevisionID: c.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if stillLeased.PendingAITask == nil || stillLeased.PendingAITask.ID != taskID ||
		stillLeased.PendingAITask.LeaseID != claimed.Task.LeaseID {
		t.Fatal("unchanged draft unexpectedly replaced the active worker's lease")
	}

	facts := stillLeased.Facts
	facts.Reference = "Human-supplied invoice reference"
	edited, err := svc.QueueAI(ctx, human, c.ID, service.RevisionActionInput{
		BaseRevisionID: stillLeased.RevisionID,
		Facts:          &facts,
		Comment:        "Please confirm the reference",
	})
	if err != nil {
		t.Fatal(err)
	}
	if edited.RevisionID == c.RevisionID || edited.Facts.Reference != facts.Reference {
		t.Fatal("edited draft was not saved")
	}
	if edited.PendingAITask == nil || edited.PendingAITask.ID == taskID ||
		edited.PendingAITask.BaseRevisionID != edited.RevisionID ||
		edited.PendingAITask.Kind != "triage" || edited.PendingAITask.State != "queued" {
		t.Fatalf("expected a fresh initial task against edited revision, got %+v", edited.PendingAITask)
	}
	tasks, err := svc.ListAITasks(ctx, agent, service.ListAITasksFilter{View: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].Task.ID != edited.PendingAITask.ID {
		t.Fatalf("expected exactly one eligible task for edited draft, got %+v", tasks)
	}
	if _, err := svc.ClaimAITask(ctx, agent, edited.PendingAITask.ID, service.ClaimAITaskInput{BaseRevisionID: edited.RevisionID}); err != nil {
		t.Fatalf("task for the edited draft is not claimable: %v", err)
	}
}
