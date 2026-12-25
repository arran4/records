package records_test

import (
	"context"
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

func TestPromptActions_StateSpecificAndHumanOnly(t *testing.T) {
	// human_only returns nil.
	if acts := records.BuildContextualPromptActions(&domain.Case{
		ID:             "r-ho",
		ProcessingMode: domain.ModeHumanOnly,
	}, "", nil); len(acts) != 0 {
		t.Fatalf("expected no prompt actions for human_only, got %+v", acts)
	}

	// Open questions -> answer_questions primary.
	qActs := records.BuildContextualPromptActions(&domain.Case{
		ID:                   "r-q",
		ProcessingMode:       domain.ModeNormal,
		OpenInfoRequestCount: 1,
		Questions:            []string{"Was tax included?"},
	}, "", nil)
	if len(qActs) == 0 || !qActs[0].Primary || qActs[0].ID != "answer_questions" || !strings.Contains(qActs[0].Text, "Was tax included?") {
		t.Fatalf("expected answer_questions primary with question text, got %+v", qActs)
	}

	// Discrepancies -> verify_discrepancies primary.
	dActs := records.BuildContextualPromptActions(&domain.Case{
		ID:             "r-d",
		ProcessingMode: domain.ModeNormal,
		Validation: domain.ValidationReport{
			Discrepancies: []domain.Discrepancy{{Code: "total_mismatch", Message: "Lines differ by 1.00"}},
		},
	}, "", nil)
	if len(dActs) == 0 || !dActs[0].Primary || dActs[0].ID != "verify_discrepancies" || !strings.Contains(dActs[0].Text, "Lines differ by 1.00") {
		t.Fatalf("expected verify_discrepancies primary, got %+v", dActs)
	}

	// Awaiting population -> evaluate primary.
	eActs := records.BuildContextualPromptActions(&domain.Case{
		ID:             "r-e",
		ProcessingMode: domain.ModeNormal,
		LifecycleStage: domain.LifecycleAwaitingPopulation,
	}, "", nil)
	if len(eActs) == 0 || !eActs[0].Primary || eActs[0].ID != "evaluate" {
		t.Fatalf("expected evaluate primary, got %+v", eActs)
	}

	// Custom template renders canonical /records/{id} URL and handles errors gracefully.
	cActs := records.BuildContextualPromptActions(&domain.Case{
		ID:             "r-c",
		ProcessingMode: domain.ModeNormal,
		Facts:          domain.RecordFacts{VendorName: "Bunnings", Currency: "AUD", TotalMinor: int64Ptr(2500)},
	}, "Check warranty", []records.PromptTemplate{
		{ID: "t1", Name: "Warranty", BodyTemplate: `Inspect {{.RecordURL}} for {{upper .VendorName}} ({{.TotalDisplay}}): {{.ApplicableGuide}}`},
		{ID: "t2", Name: "Broken", BodyTemplate: `{{.NoSuchField}}`},
	})
	var foundOK, foundErr bool
	for _, a := range cActs {
		if a.ID == "custom:t1" && strings.Contains(a.Text, "/records/r-c") && strings.Contains(a.Text, "BUNNINGS") && strings.Contains(a.Text, "Check warranty") {
			foundOK = true
		}
		if a.ID == "custom:t2" && a.RenderError != "" {
			foundErr = true
		}
	}
	if !foundOK || !foundErr {
		t.Fatalf("expected rendered custom template and graceful render error: ok=%v err=%v", foundOK, foundErr)
	}
}

func TestPromptTemplates_CRUDIsolationAndSSR(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	alice, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "pt-alice@example.test",
		DisplayName: "Alice",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	aliceActor := humanActor(alice)
	bob, err := svc.CreateUser(ctx, aliceActor, records.BootstrapInput{
		Email:       "pt-bob@example.test",
		DisplayName: "Bob",
		Password:    "secret1234",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	bobActor := humanActor(bob)

	// Invalid syntax rejected on save.
	if _, err := svc.UpsertPromptTemplate(ctx, aliceActor, records.UpsertPromptTemplateInput{
		Name:         "Bad",
		BodyTemplate: "{{.Unclosed",
	}); err == nil {
		t.Fatal("expected invalid template syntax rejected")
	}

	tpl, err := svc.UpsertPromptTemplate(ctx, aliceActor, records.UpsertPromptTemplateInput{
		Name:         "Audit Tax",
		Description:  "Double-check GST",
		BodyTemplate: "Check GST on {{.RecordURL}} for {{.VendorName}}",
	})
	if err != nil {
		t.Fatalf("UpsertPromptTemplate: %v", err)
	}

	// Bob cannot see or delete Alice's template.
	bobList, err := svc.ListPromptTemplates(ctx, bobActor)
	if err != nil || len(bobList) != 0 {
		t.Fatalf("expected Bob sees 0 templates, got %+v err=%v", bobList, err)
	}
	if err := svc.DeletePromptTemplate(ctx, bobActor, tpl.ID); err == nil {
		t.Fatal("Bob must not delete Alice's prompt template")
	}

	// SSR /records/{id} shows contextual prompt actions near timeline (and conceals on human_only).
	normalRec, _ := svc.CaptureCases(ctx, aliceActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts:          &domain.RecordFacts{DocumentKind: domain.KindReceipt, Title: "Tools", VendorName: "Bunnings", Currency: "AUD", TotalMinor: int64Ptr(4500)},
	})
	hoRec, _ := svc.CaptureCases(ctx, aliceActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeHumanOnly,
		Facts:          &domain.RecordFacts{DocumentKind: domain.KindReceipt, Title: "Private", Currency: "AUD", TotalMinor: int64Ptr(1000)},
	})
	webH := web.NewAppHandler(svc, web.Config{})
	sessTok, _, _, err := svc.Login(ctx, "pt-alice@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: "records_session", Value: sessTok})
		rw := httptest.NewRecorder()
		webH.ServeHTTP(rw, req)
		if rw.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rw.Code)
		}
		return rw.Body.String()
	}

	normalHTML := get("/records/" + normalRec[0].ID)
	if !strings.Contains(normalHTML, "data-prompt-actions") || !strings.Contains(normalHTML, "Audit Tax") {
		t.Fatalf("expected contextual prompt actions and custom template on normal record")
	}
	hoHTML := get("/records/" + hoRec[0].ID)
	if strings.Contains(hoHTML, "data-prompt-actions") {
		t.Fatalf("expected prompt actions concealed on human_only record")
	}

	rulesHTML := get("/rules")
	if !strings.Contains(rulesHTML, "Reusable AI prompt templates") || !strings.Contains(rulesHTML, "Audit Tax") {
		t.Fatalf("expected custom prompt template management on /rules")
	}
	csrfRe := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)
	m := csrfRe.FindStringSubmatch(rulesHTML)
	if len(m) >= 2 {
		delReq := httptest.NewRequest(http.MethodPost, "/rules/prompt-templates/"+tpl.ID+"/delete", strings.NewReader(url.Values{"csrf_token": {m[1]}}.Encode()))
		delReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		delReq.AddCookie(&http.Cookie{Name: "records_session", Value: sessTok})
		delRW := httptest.NewRecorder()
		webH.ServeHTTP(delRW, delReq)
		if delRW.Code != http.StatusSeeOther {
			t.Fatalf("POST delete prompt template = %d", delRW.Code)
		}
	}
}
