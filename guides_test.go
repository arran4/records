package records_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/web"
)

func TestProcessingGuides_LifecycleTemplatesProposalsAndRestore(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "guide-owner@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)

	other, err := svc.CreateUser(ctx, ownerActor, records.BootstrapInput{
		Email:       "guide-other@example.test",
		DisplayName: "Other",
		Password:    "secret1234",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	otherActor := humanActor(other)

	// 1. First read of inbox (queue) guide seeds the editable default guide ONCE.
	doc, err := svc.GetScopeGuide(ctx, ownerActor, "queue", "")
	if err != nil {
		t.Fatalf("GetScopeGuide(queue): %v", err)
	}
	if doc.NoteID == "" || doc.CurrentVersion != 1 || !strings.Contains(doc.Body, "Inbox Processing Guide") {
		t.Fatalf("expected seeded default inbox guide v1, got %+v", doc)
	}

	// Clearing the inbox guide saves v2 empty and does NOT re-seed.
	exp := doc.CurrentVersion
	cleared, err := svc.SaveScopeGuide(ctx, ownerActor, records.SaveGuideInput{
		ContextKind:     "queue",
		Body:            "",
		ExpectedVersion: &exp,
	})
	if err != nil {
		t.Fatalf("clear inbox guide: %v", err)
	}
	if cleared.CurrentVersion != 2 || cleared.Body != "" {
		t.Fatalf("expected cleared v2 empty guide, got v%d body=%q", cleared.CurrentVersion, cleared.Body)
	}
	reloaded, err := svc.GetScopeGuide(ctx, ownerActor, "queue", "")
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Body != "" || reloaded.CurrentVersion != 2 {
		t.Fatalf("cleared inbox guide must not re-seed, got v%d body=%q", reloaded.CurrentVersion, reloaded.Body)
	}

	// 2. Starter templates explicitly append without overwriting existing text.
	exp = reloaded.CurrentVersion
	saved, err := svc.SaveScopeGuide(ctx, ownerActor, records.SaveGuideInput{
		ContextKind:     "queue",
		Body:            "# My Rules\nKeep groceries labelled.",
		ExpectedVersion: &exp,
	})
	if err != nil {
		t.Fatal(err)
	}
	withTpl, err := svc.AppendGuideTemplate(ctx, ownerActor, "queue", "", "vehicle_fuel")
	if err != nil {
		t.Fatalf("AppendGuideTemplate: %v", err)
	}
	if !strings.Contains(withTpl.Body, "Keep groceries labelled.") || !strings.Contains(withTpl.Body, "vehicle.odometer") {
		t.Fatalf("template append must preserve existing text and add template, got %q", withTpl.Body)
	}
	if withTpl.CurrentVersion != saved.CurrentVersion+1 {
		t.Fatalf("expected version %d, got %d", saved.CurrentVersion+1, withTpl.CurrentVersion)
	}

	// 3. Agent proposal lifecycle: append, diff, stale base conflict, reject, accept.
	agentActor := &domain.Actor{
		AccountID:   owner.ID,
		DisplayName: "Helper Bot",
		Kind:        domain.ActorAgent,
		Scopes: map[string]bool{
			domain.ScopeContextRead:    true,
			domain.ScopeProposalsWrite: true,
		},
		AllowUncategorized: true,
	}

	// Stale base_version is rejected.
	if _, err := svc.ProposeGuideEdit(ctx, agentActor, withTpl.NoteID, records.ProposeGuideEditInput{
		BaseVersion:  1,
		ProposalKind: "append",
		ProposedBody: "- Stale addition",
	}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected conflict on stale base_version, got %v", err)
	}

	propReject, err := svc.ProposeGuideEdit(ctx, agentActor, withTpl.NoteID, records.ProposeGuideEditInput{
		BaseVersion:  withTpl.CurrentVersion,
		ProposalKind: "append",
		ProposedBody: "- Never do this",
		Rationale:    "Test rejection",
	})
	if err != nil {
		t.Fatalf("ProposeGuideEdit (reject): %v", err)
	}
	if !strings.Contains(propReject.Diff, "+ - Never do this") {
		t.Fatalf("expected diff line for proposed append, got %q", propReject.Diff)
	}
	if err := svc.RejectGuideProposal(ctx, ownerActor, propReject.ID); err != nil {
		t.Fatalf("RejectGuideProposal: %v", err)
	}

	// Human cannot lose standing text via agent proposal without acceptance.
	propAccept, err := svc.ProposeGuideEdit(ctx, agentActor, withTpl.NoteID, records.ProposeGuideEditInput{
		BaseVersion:  withTpl.CurrentVersion,
		ProposalKind: "append",
		ProposedBody: "- Label Costco bulk buys as warehouse.",
		Rationale:    "Recurring Costco pattern",
	})
	if err != nil {
		t.Fatalf("ProposeGuideEdit (accept): %v", err)
	}
	// Agent cannot accept its own proposal.
	if _, err := svc.AcceptGuideProposal(ctx, agentActor, propAccept.ID); err == nil {
		t.Fatal("agent must not be able to accept guide proposals")
	}
	// Unrelated user cannot view or accept another user's private guide proposal.
	if _, err := svc.AcceptGuideProposal(ctx, otherActor, propAccept.ID); err == nil {
		t.Fatal("unrelated user must not accept another user's private guide proposal")
	}
	acceptedDoc, err := svc.AcceptGuideProposal(ctx, ownerActor, propAccept.ID)
	if err != nil {
		t.Fatalf("AcceptGuideProposal: %v", err)
	}
	if !strings.Contains(acceptedDoc.Body, "Label Costco bulk buys as warehouse.") {
		t.Fatalf("accepted proposal body missing: %q", acceptedDoc.Body)
	}

	// 4. Historical restore creates a NEW immutable revision (never rewinds version counter).
	beforeRestore := acceptedDoc.CurrentVersion
	restored, err := svc.RestoreGuideVersion(ctx, ownerActor, acceptedDoc.NoteID, 1, &beforeRestore)
	if err != nil {
		t.Fatalf("RestoreGuideVersion: %v", err)
	}
	if restored.CurrentVersion != beforeRestore+1 {
		t.Fatalf("expected restore to create v%d, got v%d", beforeRestore+1, restored.CurrentVersion)
	}
	if !strings.Contains(restored.Body, "Inbox Processing Guide") {
		t.Fatalf("expected restored body to contain v1 content, got %q", restored.Body)
	}

	// 5. Agent can propose on an empty uninitialized group scope via v0 anchor.
	gName := "Shared Trip"
	grp, err := svc.CreateGroup(ctx, ownerActor, records.CreateGroupInput{Name: &gName, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatal(err)
	}
	grpAgent := &domain.Actor{
		AccountID:   owner.ID,
		DisplayName: "Trip Bot",
		Kind:        domain.ActorAgent,
		Scopes: map[string]bool{
			domain.ScopeContextRead:    true,
			domain.ScopeProposalsWrite: true,
		},
		AllowedGroupIDs: map[string]bool{grp.ID: true},
		HasGroupFilter:  true,
	}
	emptyProp, err := svc.ProposeGuideEdit(ctx, grpAgent, "", records.ProposeGuideEditInput{
		ContextKind:  "group",
		TargetID:     grp.ID,
		ProposalKind: "replace",
		ProposedBody: "- Split shared lodging evenly.",
		Rationale:    "Initialize trip guide",
	})
	if err != nil {
		t.Fatalf("ProposeGuideEdit on uninitialized group scope: %v", err)
	}
	if emptyProp.BaseVersion != 0 {
		t.Fatalf("expected v0 anchor base_version, got %d", emptyProp.BaseVersion)
	}
	grpDoc, err := svc.AcceptGuideProposal(ctx, ownerActor, emptyProp.ID)
	if err != nil {
		t.Fatalf("AcceptGuideProposal on v0 anchor: %v", err)
	}
	if grpDoc.CurrentVersion != 1 || !strings.Contains(grpDoc.Body, "Split shared lodging evenly.") {
		t.Fatalf("expected v1 group guide after accepting v0 proposal, got v%d %q", grpDoc.CurrentVersion, grpDoc.Body)
	}
}

func TestProcessingGuides_LegacyConsolidationAndPreservation(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "legacy-guide@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	gName := "Home"
	grp, err := svc.CreateGroup(ctx, ownerActor, records.CreateGroupInput{Name: &gName, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate existing v0.5.1 titled notes in the group scope.
	n1, err := svc.UpsertNote(ctx, ownerActor, records.UpsertNoteInput{
		GroupID:     &grp.ID,
		ContextKind: "group",
		TargetID:    grp.ID,
		Title:       "Power Bill",
		Body:        "Extract NMI into utility.nmi.",
	})
	if err != nil {
		t.Fatal(err)
	}
	n2, err := svc.UpsertNote(ctx, ownerActor, records.UpsertNoteInput{
		GroupID:     &grp.ID,
		ContextKind: "group",
		TargetID:    grp.ID,
		Title:       "Groceries",
		Body:        "Normalise Aldi abbreviations.",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Consolidated non-destructive view contains both legacy titled notes.
	doc, err := svc.GetScopeGuide(ctx, ownerActor, "group", grp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(doc.Body, "Extract NMI") || !strings.Contains(doc.Body, "Normalise Aldi") {
		t.Fatalf("expected consolidated legacy view, got %q", doc.Body)
	}
	if doc.LegacyCount != 1 {
		t.Fatalf("expected LegacyCount=1, got %d", doc.LegacyCount)
	}

	// Saving the unified guide creates a new untitled guide while preserving BOTH legacy notes untouched.
	saved, err := svc.SaveScopeGuide(ctx, ownerActor, records.SaveGuideInput{
		ContextKind: "group",
		TargetID:    grp.ID,
		Body:        doc.Body + "\n\n## Unified\nAlways keep originals.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(saved.Body, "Always keep originals.") || saved.LegacyCount != 2 {
		t.Fatalf("expected saved untitled guide with 2 preserved legacy notes, got legacy=%d body=%q", saved.LegacyCount, saved.Body)
	}
	got1, err := svc.GetNote(ctx, ownerActor, n1.ID)
	if err != nil || got1.Title != "Power Bill" || got1.Body != "Extract NMI into utility.nmi." {
		t.Fatalf("legacy note 1 was modified: %+v err=%v", got1, err)
	}
	got2, err := svc.GetNote(ctx, ownerActor, n2.ID)
	if err != nil || got2.Title != "Groceries" || got2.Body != "Normalise Aldi abbreviations." {
		t.Fatalf("legacy note 2 was modified: %+v err=%v", got2, err)
	}
}

func TestProcessingGuides_SSRRoutesAndTemplates(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "ssr-guide@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	gName := "Flatmates"
	grp, err := svc.CreateGroup(ctx, ownerActor, records.CreateGroupInput{Name: &gName, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		ProcessingMode: domain.ModeNormal,
		Facts:          &domain.RecordFacts{DocumentKind: domain.KindReceipt, Title: "Coffee beans", Currency: "AUD", TotalMinor: int64Ptr(1800)},
	})
	if err != nil {
		t.Fatal(err)
	}
	recID := caps[0].ID

	handler := web.NewAppHandler(svc, web.Config{})
	sessToken, _, _, err := svc.Login(ctx, "ssr-guide@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}
	sessionCookie := &http.Cookie{Name: "records_session", Value: sessToken}

	get := func(path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(sessionCookie)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	csrfRe := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)
	csrfCookie := &http.Cookie{}
	grabCSRF := func(path string) (string, string) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(sessionCookie)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		for _, ck := range rec.Result().Cookies() {
			if ck.Name == "records_web_csrf" {
				csrfCookie = ck
			}
		}
		m := csrfRe.FindStringSubmatch(rec.Body.String())
		if len(m) < 2 {
			t.Fatalf("missing csrf_token on %s", path)
		}
		return m[1], rec.Body.String()
	}

	// All four scopes render the unified guide_editor component.
	csrf, inboxHTML := grabCSRF("/inbox")
	if !strings.Contains(inboxHTML, `data-guide-scope="queue"`) || !strings.Contains(inboxHTML, "Inbox Processing Guide") {
		t.Fatalf("expected seeded queue guide_editor on /inbox")
	}
	if !strings.Contains(get("/records/"+recID), `data-guide-scope="record"`) {
		t.Fatalf("expected record guide_editor on /records/%s", recID)
	}
	if !strings.Contains(get("/groups/"+grp.ID+"?tab=rules"), `data-guide-scope="group"`) {
		t.Fatalf("expected group guide_editor on /groups/%s?tab=rules", grp.ID)
	}
	if !strings.Contains(get("/rules"), `data-guide-scope="queue"`) {
		t.Fatalf("expected queue guide_editor on /rules")
	}

	// POST /guides/template appends without overwriting.
	form := url.Values{
		"csrf_token":   {csrf},
		"context_kind": {"queue"},
		"template_id":  {"shared_meals"},
		"return_to":    {"/inbox"},
	}
	req := httptest.NewRequest(http.MethodPost, "/guides/template", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	req.AddCookie(csrfCookie)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /guides/template = %d", rec.Code)
	}
	after := get("/inbox")
	if !strings.Contains(after, "Inbox Processing Guide") || !strings.Contains(after, "Shared meals &amp; delivery") {
		t.Fatalf("expected template appended while keeping original guide text")
	}
}
