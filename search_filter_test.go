package records_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
	"github.com/arran4/records/internal/web"
)

func TestStructuredSearchFilter_RealSQLiteAndAuth(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "owner@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatalf("bootstrap owner: %v", err)
	}
	ownerActor := humanActor(owner)
	other, err := svc.CreateUser(ctx, ownerActor, records.BootstrapInput{
		Email:       "other@example.test",
		DisplayName: "Other",
		Password:    "secret1234",
	}, false)
	if err != nil {
		t.Fatalf("create other: %v", err)
	}
	otherActor := humanActor(other)

	totalA := int64(2500)
	c1s, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Files: []records.CaptureFileInput{
			{Filename: "r1.txt", DeclaredMime: "text/plain", Reader: bytes.NewBufferString("receipt 1"), Role: storage.RoleOriginal},
		},
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			VendorName:   "Aldi",
			RecordDate:   "2026-03-01",
			Currency:     "AUD",
			TotalMinor:   &totalA,
			Labels:       []string{"groceries", "weekly"},
		},
	})
	if err != nil {
		t.Fatalf("capture c1: %v", err)
	}
	c1 := c1s[0]
	if _, err := svc.ApproveRevision(ctx, ownerActor, c1.ID, records.ApproveInput{BaseRevisionID: c1.RevisionID, SkipAI: true}); err != nil {
		t.Fatalf("approve c1: %v", err)
	}

	totalB := int64(8000)
	c2s, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeHumanOnly,
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindInvoice,
			VendorName:   "Coles",
			RecordDate:   "2026-03-10",
			Currency:     "AUD",
			TotalMinor:   &totalB,
			Labels:       []string{"groceries", "party"},
		},
	})
	if err != nil {
		t.Fatalf("capture c2: %v", err)
	}
	c2 := c2s[0]
	if _, err := svc.CreateInformationRequest(ctx, ownerActor, c2.ID, records.CreateInformationRequestInput{
		Question: "Who ordered this?",
		Blocking: true,
	}); err != nil {
		t.Fatalf("info req: %v", err)
	}

	// Capture an unrelated user's private record; must never leak through filter.
	totalOther := int64(9900)
	if _, err := svc.CaptureCases(ctx, otherActor, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			VendorName:   "Aldi",
			RecordDate:   "2026-03-05",
			Currency:     "AUD",
			TotalMinor:   &totalOther,
			Labels:       []string{"groceries"},
		},
	}); err != nil {
		t.Fatalf("capture other: %v", err)
	}

	// 1. Tag + amount + has(evidence) + approved_from
	res, err := svc.ListCases(ctx, ownerActor, records.ListCasesFilter{
		View:       "all",
		FilterExpr: "#groceries AND amount_min(20) AND amount_max(50) has(evidence) approved_from(2020-01-01)",
	})
	if err != nil {
		t.Fatalf("list filtered c1: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].ID != c1.ID {
		t.Fatalf("expected only c1, got %d items", len(res.Items))
	}

	// 2. OR + NOT + has(questions)
	res2, err := svc.ListCases(ctx, ownerActor, records.ListCasesFilter{
		View:       "all",
		FilterExpr: "OR(vendor(Aldi), merchant:Coles) has(questions) NOT(has(evidence))",
	})
	if err != nil {
		t.Fatalf("list filtered c2: %v", err)
	}
	if len(res2.Items) != 1 || res2.Items[0].ID != c2.ID {
		t.Fatalf("expected only c2, got %d items", len(res2.Items))
	}

	// 3. Agent respects human_only even when filter explicitly asks for vendor(Coles)
	rawTok, _, err := svc.CreateAgentToken(ctx, ownerActor, records.CreateAgentTokenInput{
		Name:   "reader",
		Scopes: []string{domain.ScopeCasesRead},
	})
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	agentActor, err := svc.AuthenticateBearerToken(ctx, rawTok)
	if err != nil {
		t.Fatalf("auth token: %v", err)
	}
	agentRes, err := svc.ListCases(ctx, agentActor, records.ListCasesFilter{
		View:       "all",
		FilterExpr: "OR(vendor(Aldi), vendor(Coles))",
	})
	if err != nil {
		t.Fatalf("agent list: %v", err)
	}
	if len(agentRes.Items) != 1 || agentRes.Items[0].ID != c1.ID {
		t.Fatalf("expected agent to see only c1 (not human_only c2 or other user), got %d items", len(agentRes.Items))
	}

	// 4. Invalid filter expression returns ValidationError
	_, err = svc.ListCases(ctx, ownerActor, records.ListCasesFilter{View: "all", FilterExpr: "unknown(foo)"})
	var apiErr *domain.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "invalid_search_expression" {
		t.Fatalf("expected invalid_search_expression error, got %v", err)
	}

	// 5. REST returns 400 on invalid filter expression
	apiSrv := api.NewServer(svc, api.ServerConfig{})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/cases?filter="+url.QueryEscape("badpred(x)"), nil)
	req.Header.Set("Authorization", "Bearer "+rawTok)
	rw := httptest.NewRecorder()
	apiSrv.ServeHTTP(rw, req)
	if rw.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 from REST invalid filter, got %d: %s", rw.Code, rw.Body.String())
	}

	// 6. SSR /records?filter=... renders match and 400 inline banner on invalid filter
	webHandler := web.NewAppHandler(svc, web.Config{})
	rawSess, _, _, err := svc.Login(ctx, "owner@example.test", "secret1234")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	wReq := httptest.NewRequest(http.MethodGet, "/records?filter="+url.QueryEscape("#groceries AND vendor(Aldi)"), nil)
	wReq.AddCookie(&http.Cookie{Name: "records_session", Value: rawSess})
	wRW := httptest.NewRecorder()
	webHandler.ServeHTTP(wRW, wReq)
	if wRW.Code != http.StatusOK || !strings.Contains(wRW.Body.String(), "Aldi") {
		t.Fatalf("expected 200 with Aldi on /records?filter=..., got %d", wRW.Code)
	}

	badReq := httptest.NewRequest(http.MethodGet, "/records?filter="+url.QueryEscape("nope(123)"), nil)
	badReq.AddCookie(&http.Cookie{Name: "records_session", Value: rawSess})
	badRW := httptest.NewRecorder()
	webHandler.ServeHTTP(badRW, badReq)
	if badRW.Code != http.StatusBadRequest || !strings.Contains(badRW.Body.String(), "Invalid filter expression") {
		t.Fatalf("expected 400 with inline warning on /records invalid filter, got %d", badRW.Code)
	}
}
