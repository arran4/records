package records_test

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/web"
)

func TestNotificationsAndSSE_AuthIsolationAndPersistence(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "notif-owner@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	other, err := svc.CreateUser(ctx, ownerActor, records.BootstrapInput{
		Email:       "notif-other@example.test",
		DisplayName: "Other",
		Password:    "secret1234",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	otherActor := humanActor(other)

	ownerSess, _, _, err := svc.Login(ctx, "notif-owner@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}

	apiSrv := api.NewServer(svc, api.ServerConfig{})
	ts := httptest.NewServer(apiSrv)
	defer ts.Close()

	// 1. Unauthenticated SSE returns 401.
	unauthResp, err := http.Get(ts.URL + "/api/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated SSE, got %d", unauthResp.StatusCode)
	}

	// 2. Open authenticated SSE stream for owner.
	sseCtx, sseCancel := context.WithTimeout(ctx, 5*time.Second)
	defer sseCancel()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	req.AddCookie(&http.Cookie{Name: "records_session", Value: ownerSess})
	sseResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE response: %d %s", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(sseResp.Body)
	if line, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(line, ": connected") {
		t.Fatalf("expected SSE connected comment, got %q err=%v", line, err)
	}
	_, _ = reader.ReadString('\n')

	// 3. Unrelated user mutation must NOT notify owner.
	if _, err := svc.CaptureCases(ctx, otherActor, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: &domain.RecordFacts{DocumentKind: domain.KindReceipt, VendorName: "OtherShop"},
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Owner mutation persists notification and emits SSE hint.
	recs, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: &domain.RecordFacts{DocumentKind: domain.KindReceipt, VendorName: "OwnerShop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	evLine, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(evLine, "event: hint") {
		t.Fatalf("expected event: hint, got %q err=%v", evLine, err)
	}
	dataLine, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(dataLine, recs[0].ID) || !strings.Contains(dataLine, "captured") {
		t.Fatalf("expected SSE hint with record ID %s, got %q err=%v", recs[0].ID, dataLine, err)
	}

	// Verify owner has 1 persisted notification, other has 1 (only their own).
	ownerNotifs, unread, err := svc.ListNotifications(ctx, ownerActor, 20)
	if err != nil || len(ownerNotifs) != 1 || unread != 1 || ownerNotifs[0].CaseID != recs[0].ID {
		t.Fatalf("unexpected owner notifications: %+v unread=%d err=%v", ownerNotifs, unread, err)
	}

	// 5. SSR /notifications renders unread notification and badge.
	webHandler := web.NewAppHandler(svc, web.Config{})
	wReq := httptest.NewRequest(http.MethodGet, "/notifications", nil)
	wReq.AddCookie(&http.Cookie{Name: "records_session", Value: ownerSess})
	wRW := httptest.NewRecorder()
	webHandler.ServeHTTP(wRW, wReq)
	if wRW.Code != http.StatusOK || !strings.Contains(wRW.Body.String(), "New record captured") || !strings.Contains(wRW.Body.String(), "live-update-banner") {
		t.Fatalf("SSR /notifications missing expected content: %d", wRW.Code)
	}

	// Mark notification read via service and verify unread count drops to 0.
	if err := svc.MarkNotificationRead(ctx, ownerActor, ownerNotifs[0].ID); err != nil {
		t.Fatal(err)
	}
	if cnt, err := svc.UnreadNotificationCount(ctx, ownerActor); err != nil || cnt != 0 {
		t.Fatalf("expected 0 unread after mark read, got %d err=%v", cnt, err)
	}

	// 6. Revoked session cannot open SSE stream.
	if err := svc.Logout(ctx, ownerSess); err != nil {
		t.Fatal(err)
	}
	revReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	revReq.AddCookie(&http.Cookie{Name: "records_session", Value: ownerSess})
	revResp, err := http.DefaultClient.Do(revReq)
	if err != nil {
		t.Fatal(err)
	}
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout for SSE, got %d", revResp.StatusCode)
	}
}
