package records_test

import (
	"bytes"
	"context"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
	"github.com/arran4/records/internal/web"
)

var inputTagRe = regexp.MustCompile(`<input[^>]*>`)
var attrRe = regexp.MustCompile(`([a-zA-Z-]+)="([^"]*)"`)

// extractDraftFormValues parses the real SSR <form action=".../draft"> inputs
// from the rendered HTML so regression tests exercise exact browser submission semantics.
func extractDraftFormValues(body string) url.Values {
	start := strings.Index(body, `/draft"`)
	if start < 0 {
		return url.Values{}
	}
	sub := body[start:]
	end := strings.Index(sub, "</form>")
	if end > 0 {
		sub = sub[:end]
	}
	vals := url.Values{}
	for _, tag := range inputTagRe.FindAllString(sub, -1) {
		attrs := map[string]string{}
		for _, m := range attrRe.FindAllStringSubmatch(tag, -1) {
			attrs[strings.ToLower(m[1])] = html.UnescapeString(m[2])
		}
		typ := strings.ToLower(attrs["type"])
		name := attrs["name"]
		if name == "" || typ == "submit" || typ == "button" || typ == "checkbox" || typ == "file" {
			continue
		}
		if name == "new_attr_key" || name == "new_attr_value" || name == "inline_contact_name" || name == "inline_contact_email" || name == "override_reason" {
			continue
		}
		vals.Add(name, attrs["value"])
	}
	return vals
}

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
				"utility.nmi":     {Value: "NMI998877", Provenance: "explicit", Confidence: "0.95"},
				"service.address": {Value: "42 Home Lane", Provenance: "explicit"},
				"usage.kwh":       {Value: float64(42.5), Provenance: "inferred", Confidence: "0.88"},
				"solar.enabled":   {Value: true, Provenance: "explicit"},
				"tariff.detail":   {Value: map[string]any{"unit": "kWh", "rate": 0.32}, Provenance: "inferred", Confidence: "0.91"},
			},
			Lines: []domain.LineItem{
				{
					ID:                  "ln-kwh",
					Description:         "RAW DESC",
					NormalizedName:      "Clean Name",
					ObservedDescription: "RAW VERBATIM",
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

	// Seed a versioned contextual allocation note (#92) referencing service.address / utility.nmi.
	if _, err := svc.UpsertNote(ctx, ownerActor, records.UpsertNoteInput{
		ContextKind: "account",
		Title:       "Utility allocation rule",
		Body:        "Records with service.address=42 Home Lane and utility.nmi=NMI998877 split 50/50.",
	}); err != nil {
		t.Fatal(err)
	}

	rawSess, _, _, err := svc.Login(ctx, "ux@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}
	webHandler := web.NewAppHandler(svc, web.Config{})

	fetchForm := func() (string, url.Values) {
		getReq := httptest.NewRequest(http.MethodGet, "/records/"+url.PathEscape(rec.ID), nil)
		getReq.AddCookie(&http.Cookie{Name: "records_session", Value: rawSess})
		getRW := httptest.NewRecorder()
		webHandler.ServeHTTP(getRW, getReq)
		if getRW.Code != http.StatusOK {
			t.Fatalf("GET record detail failed: %d", getRW.Code)
		}
		b := getRW.Body.String()
		return b, extractDraftFormValues(b)
	}
	postForm := func(fv url.Values) {
		fv.Set("submit_action", "save")
		postReq := httptest.NewRequest(http.MethodPost, "/records/"+url.PathEscape(rec.ID)+"/draft", strings.NewReader(fv.Encode()))
		postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		postReq.AddCookie(&http.Cookie{Name: "records_session", Value: rawSess})
		postRW := httptest.NewRecorder()
		webHandler.ServeHTTP(postRW, postReq)
		if postRW.Code != http.StatusSeeOther && postRW.Code != http.StatusOK {
			t.Fatalf("SSR draft save failed: %d", postRW.Code)
		}
	}

	// 1. PDF renders compact click-to-view card with NO automatic <iframe>.
	body, fv := fetchForm()
	if strings.Contains(body, "<iframe") {
		t.Fatalf("PDF detail MUST NOT render automatic <iframe>")
	}
	for _, want := range []string{"Open PDF", "Download original", "Replace", "Add attachment", "Attachments (", "Clean Name", "Receipt text: RAW VERBATIM", "NMI998877"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q in SSR detail page", want)
		}
	}

	// 2. Real SSR NO-OP save preserves typed attributes (float64/bool/map/confidence) AND distinct item names verbatim!
	fv.Set("document_kind", "invoice")
	fv.Set("payment_status", "paid")
	postForm(fv)

	afterNoop, err := svc.GetCase(ctx, ownerActor, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterNoop.Facts.Attributes["usage.kwh"].Value != float64(42.5) || afterNoop.Facts.Attributes["usage.kwh"].Confidence != "0.88" {
		t.Fatalf("typed float64/confidence lost on no-op save: %#v", afterNoop.Facts.Attributes["usage.kwh"])
	}
	if afterNoop.Facts.Attributes["solar.enabled"].Value != true {
		t.Fatalf("typed bool lost on no-op save: %#v", afterNoop.Facts.Attributes["solar.enabled"])
	}
	if td, ok := afterNoop.Facts.Attributes["tariff.detail"].Value.(map[string]any); !ok || td["unit"] != "kWh" || td["rate"] != 0.32 || afterNoop.Facts.Attributes["tariff.detail"].Confidence != "0.91" {
		t.Fatalf("typed object/confidence lost on no-op save: %#v", afterNoop.Facts.Attributes["tariff.detail"])
	}
	ln0 := afterNoop.Facts.Lines[0]
	if ln0.Description != "RAW DESC" || ln0.NormalizedName != "Clean Name" || ln0.ObservedDescription != "RAW VERBATIM" {
		t.Fatalf("no-op save corrupted item names: desc=%q norm=%q obs=%q", ln0.Description, ln0.NormalizedName, ln0.ObservedDescription)
	}

	// 3. Editing visible primary input updates NormalizedName WITHOUT overwriting Description or ObservedDescription!
	_, fv2 := fetchForm()
	fv2.Set("document_kind", "invoice")
	fv2.Set("payment_status", "paid")
	fv2.Set("line_primary", "Updated Clean")
	postForm(fv2)

	afterEdit, err := svc.GetCase(ctx, ownerActor, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	ln1 := afterEdit.Facts.Lines[0]
	if ln1.NormalizedName != "Updated Clean" || ln1.Description != "RAW DESC" || ln1.ObservedDescription != "RAW VERBATIM" {
		t.Fatalf("visible primary edit misrouted: desc=%q norm=%q obs=%q", ln1.Description, ln1.NormalizedName, ln1.ObservedDescription)
	}

	// 4. Clearing visible primary input explicitly clears NormalizedName without touching Description or ObservedDescription!
	_, fv3 := fetchForm()
	fv3.Set("document_kind", "invoice")
	fv3.Set("payment_status", "paid")
	fv3.Set("line_primary", "")
	postForm(fv3)

	afterClear, err := svc.GetCase(ctx, ownerActor, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	ln2 := afterClear.Facts.Lines[0]
	if ln2.NormalizedName != "" || ln2.Description != "RAW DESC" || ln2.ObservedDescription != "RAW VERBATIM" {
		t.Fatalf("explicit normalized clear misrouted: desc=%q norm=%q obs=%q", ln2.Description, ln2.NormalizedName, ln2.ObservedDescription)
	}

	// 5. #91 structured metadata search finds electricity bill by meta(key=value) AND attr(key), rejecting mismatch.
	hit, err := svc.ListCases(ctx, ownerActor, records.ListCasesFilter{
		View:       "all",
		FilterExpr: "meta(utility.nmi=NMI998877) AND attr(service.address)",
	})
	if err != nil || len(hit.Items) != 1 || hit.Items[0].ID != rec.ID {
		t.Fatalf("expected structured metadata search hit for %s, got %+v err=%v", rec.ID, hit, err)
	}
	miss, err := svc.ListCases(ctx, ownerActor, records.ListCasesFilter{
		View:       "all",
		FilterExpr: "meta(utility.nmi=WRONG)",
	})
	if err != nil || len(miss.Items) != 0 {
		t.Fatalf("expected 0 hits for wrong NMI, got %+v err=%v", miss, err)
	}

	// 6. #92 contextual allocation note resolves alongside record attributes during AI preparation.
	rawTok, _, err := svc.CreateAgentToken(ctx, ownerActor, records.CreateAgentTokenInput{
		Name:   "ai-meta",
		Scopes: []string{domain.ScopeCasesRead, domain.ScopeContextRead},
	})
	if err != nil {
		t.Fatal(err)
	}
	agentActor, err := svc.AuthenticateBearerToken(ctx, rawTok)
	if err != nil {
		t.Fatal(err)
	}
	prep, err := svc.PrepareRecordForAIProcessing(ctx, agentActor, rec.ID, records.ClaimAITaskInput{})
	if err != nil {
		t.Fatalf("PrepareRecordForAIProcessing: %v", err)
	}
	foundNote := false
	for _, n := range prep.ApplicableNotes {
		if strings.Contains(n.Body, "NMI998877") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("expected contextual allocation note referencing NMI998877 in ApplicableNotes: %+v", prep.ApplicableNotes)
	}
}
