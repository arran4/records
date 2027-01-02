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

func TestDisplayTimestamp_FidelityDSTAndOffsets(t *testing.T) {
	// Unset timezone formats explicit UTC instant as UTC.
	if got := records.FormatDisplayTimestamp("2026-12-24T01:30:00Z", ""); got != "2026-12-24 01:30 UTC" {
		t.Fatalf("unset tz got %q", got)
	}
	// Australia/Melbourne DST transitions: December (AEDT +11) vs July (AEST +10).
	if got := records.FormatDisplayTimestamp("2026-12-24T01:30:00Z", "Australia/Melbourne"); got != "2026-12-24 12:30 AEDT" {
		t.Fatalf("Melbourne summer DST got %q", got)
	}
	if got := records.FormatDisplayTimestamp("2026-07-15T01:30:00Z", "Australia/Melbourne"); got != "2026-07-15 11:30 AEST" {
		t.Fatalf("Melbourne winter AEST got %q", got)
	}
	// Explicit numeric offset converts cleanly.
	if got := records.FormatDisplayTimestamp("2026-12-24T00:30:00+02:00", "UTC"); got != "2026-12-23 22:30 UTC" {
		t.Fatalf("offset RFC3339 got %q", got)
	}
	// Date-only values MUST never shift regardless of display timezone.
	if got := records.FormatDisplayTimestamp("2026-12-24", "Australia/Melbourne"); got != "2026-12-24" {
		t.Fatalf("date-only shifted: %q", got)
	}
	// Naive offset-free timestamps MUST be preserved verbatim without inventing an offset.
	if got := records.FormatDisplayTimestamp("2026-12-24T09:15:00", "Australia/Melbourne"); got != "2026-12-24T09:15:00" {
		t.Fatalf("naive timestamp mutated: %q", got)
	}
}

func TestAccountTimezone_ValidationIsolationAndSSR(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	alice, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "tz-alice@example.test",
		DisplayName: "Alice",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	aliceActor := humanActor(alice)
	bob, err := svc.CreateUser(ctx, aliceActor, records.BootstrapInput{
		Email:       "tz-bob@example.test",
		DisplayName: "Bob",
		Password:    "secret1234",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	bobActor := humanActor(bob)

	// Rejects invalid timezone and "Local".
	if _, err := svc.SetAccountTimezone(ctx, aliceActor, "Mars/Olympus"); err == nil {
		t.Fatal("expected error for invalid IANA timezone")
	}
	if _, err := svc.SetAccountTimezone(ctx, aliceActor, "Local"); err == nil {
		t.Fatal("expected error for Local timezone")
	}

	// Setting Alice's timezone must never affect Bob.
	if got, err := svc.SetAccountTimezone(ctx, aliceActor, "Australia/Melbourne"); err != nil || got != "Australia/Melbourne" {
		t.Fatalf("SetAccountTimezone(Alice): %q err=%v", got, err)
	}
	bobTZ, err := svc.GetAccountTimezone(ctx, bobActor)
	if err != nil || bobTZ != "" {
		t.Fatalf("expected Bob timezone unset, got %q err=%v", bobTZ, err)
	}

	// Capture a record with date-only record_date and verify SSR /settings + /records/{id}.
	caps, err := svc.CaptureCases(ctx, aliceActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			Title:        "Bakery",
			RecordDate:   "2026-12-20",
			Currency:     "AUD",
			TotalMinor:   int64Ptr(950),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	webH := web.NewAppHandler(svc, web.Config{})
	sessTok, _, _, err := svc.Login(ctx, "tz-alice@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}
	sReq := httptest.NewRequest(http.MethodGet, "/settings", nil)
	sReq.AddCookie(&http.Cookie{Name: "records_session", Value: sessTok})
	sRW := httptest.NewRecorder()
	webH.ServeHTTP(sRW, sReq)
	if sRW.Code != http.StatusOK || !strings.Contains(sRW.Body.String(), `value="Australia/Melbourne"`) {
		t.Fatalf("expected saved timezone in /settings: %d", sRW.Code)
	}
	csrfRe := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)
	m := csrfRe.FindStringSubmatch(sRW.Body.String())
	if len(m) < 2 {
		t.Fatal("missing csrf_token on /settings")
	}
	var csrfCookie *http.Cookie
	for _, ck := range sRW.Result().Cookies() {
		if ck.Name == "records_web_csrf" {
			csrfCookie = ck
		}
	}
	// Update via POST /settings/preferences round-trip.
	form := url.Values{"csrf_token": {m[1]}, "timezone": {"Pacific/Auckland"}}
	pReq := httptest.NewRequest(http.MethodPost, "/settings/preferences", strings.NewReader(form.Encode()))
	pReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	pReq.AddCookie(&http.Cookie{Name: "records_session", Value: sessTok})
	if csrfCookie != nil {
		pReq.AddCookie(csrfCookie)
	}
	pRW := httptest.NewRecorder()
	webH.ServeHTTP(pRW, pReq)
	if pRW.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings/preferences = %d", pRW.Code)
	}

	// Record detail shows Pacific/Auckland (NZDT/NZST) on timeline events while record_date stays 2026-12-20.
	rReq := httptest.NewRequest(http.MethodGet, "/records/"+caps[0].ID, nil)
	rReq.AddCookie(&http.Cookie{Name: "records_session", Value: sessTok})
	rRW := httptest.NewRecorder()
	webH.ServeHTTP(rRW, rReq)
	body := rRW.Body.String()
	if rRW.Code != http.StatusOK || (!strings.Contains(body, "NZDT") && !strings.Contains(body, "NZST")) || !strings.Contains(body, `value="2026-12-20"`) {
		t.Fatalf("expected NZDT/NZST timeline label and unchanged record_date=2026-12-20: status=%d", rRW.Code)
	}
}
