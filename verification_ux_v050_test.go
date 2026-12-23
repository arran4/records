package records_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
	"github.com/arran4/records/internal/web"
)

func TestVerificationUX_PDFCardMetadataCompactItemsAndSearch(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "ux@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	total := int64(14500)
	caps, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Files: []records.CaptureFileInput{
			{
				Filename:     "power-bill.pdf",
				DeclaredMime: "application/pdf",
				Reader:       bytes.NewReader([]byte("%PDF-1.4\n%synthetic\n")),
				Role:         storage.RoleOriginal,
			},
		},
		Facts: &domain.RecordFacts{
			Title:         "Electricity bill",
			DocumentKind:  domain.KindInvoice,
			VendorName:    "PowerCo",
			RecordDate:    "2026-04-25",
			Currency:      "AUD",
			TotalMinor:    &total,
			PaymentStatus: domain.PaymentPaid,
			Attributes: map[string]domain.AttributeValue{
				"utility.nmi":     {Value: "NMI998877", Provenance: "explicit"},
				"service.address": {Value: "42 Home Lane", Provenance: "explicit"},
			},
			Lines: []domain.LineItem{
				{
					ID:                  "ln-kwh",
					Description:         "ELEC PEAK USAGE 123KWH",
					NormalizedName:      "Peak electricity usage",
					ObservedDescription: "ELEC PEAK USAGE 123KWH",
					Quantity:            "123",
					LineTotalMinor:      &total,
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := caps[0]

	rawSess, sess, _, err := svc.Login(ctx, "ux@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}
	webHandler := web.NewAppHandler(svc, web.Config{})

	// 1. PDF renders compact click-to-view card with NO automatic <iframe>.
	getReq := httptest.NewRequest(http.MethodGet, "/records/"+url.PathEscape(rec.ID), nil)
	getReq.AddCookie(&http.Cookie{Name: "records_session", Value: rawSess})
	getRW := httptest.NewRecorder()
	webHandler.ServeHTTP(getRW, getReq)
	body := getRW.Body.String()
	if getRW.Code != http.StatusOK {
		t.Fatalf("GET record detail failed: %d", getRW.Code)
	}
	if strings.Contains(body, "<iframe") {
		t.Fatalf("PDF detail MUST NOT render automatic <iframe>")
	}
	for _, want := range []string{"Open PDF", "Download original", "Replace", "Add evidence", "Peak electricity usage", "Receipt text: ELEC PEAK USAGE 123KWH", "NMI998877"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q in SSR detail page", want)
		}
	}

	// 2. Metadata edit round-trip through SSR draft save and searchable via ListCases(Query).
	form := url.Values{
		"csrf_token":       {sess.CSRFToken},
		"base_revision_id": {rec.RevisionID},
		"submit_action":    {"save"},
		"title":            {"Electricity bill"},
		"document_kind":    {"invoice"},
		"vendor_name":      {"PowerCo"},
		"record_date":      {"2026-04-25"},
		"currency":         {"AUD"},
		"total":            {"145.00"},
		"payment_status":   {"paid"},
		"attr_key":         {"utility.nmi", "service.address"},
		"attr_value":       {"NMI998877", "42 Home Lane"},
		"attr_prov":        {"explicit", "explicit"},
		"line_id":          {"ln-kwh"},
		"line_desc":        {"Peak electricity usage"},
		"line_normalized":  {"Peak electricity usage"},
		"line_observed":    {"ELEC PEAK USAGE 123KWH"},
		"line_qty":         {"123"},
		"line_total":       {"145.00"},
	}
	postReq := httptest.NewRequest(http.MethodPost, "/records/"+url.PathEscape(rec.ID)+"/draft", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.AddCookie(&http.Cookie{Name: "records_session", Value: rawSess})
	postRW := httptest.NewRecorder()
	webHandler.ServeHTTP(postRW, postReq)
	if postRW.Code != http.StatusSeeOther && postRW.Code != http.StatusOK {
		t.Fatalf("SSR save failed: %d", postRW.Code)
	}

	searchRes, err := svc.ListCases(ctx, ownerActor, records.ListCasesFilter{
		View:  "all",
		Query: "NMI998877",
	})
	if err != nil || len(searchRes.Items) != 1 || searchRes.Items[0].ID != rec.ID {
		t.Fatalf("expected metadata search for NMI998877 to find %s, got %+v err=%v", rec.ID, searchRes, err)
	}
}
