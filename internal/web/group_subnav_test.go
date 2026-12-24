package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
)

func TestFormatHumanBytes(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{-5, "0 B"},
		{0, "0 B"},
		{512, "512 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{1536, "1.5 KiB"},
		{3250585, "3.1 MiB"},
		{2 * 1024 * 1024 * 1024, "2.0 GiB"},
	}
	for _, tc := range cases {
		if got := formatHumanBytes(tc.in); got != tc.want {
			t.Fatalf("formatHumanBytes(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestGroupCanonicalSubnavAndLegacyRedirect(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 10<<20)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{})
	if err != nil {
		t.Fatal(err)
	}
	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "subnav@example.test",
		DisplayName: "Owner",
		Password:    "StrongPass-1234!",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	grpName := "Household"
	grp, err := svc.CreateGroup(ctx, owner, records.CreateGroupInput{
		Name:    &grpName,
		Members: []records.GroupMemberInput{{PartyKind: domain.PartyMember, PartyID: acc.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	otherAcc, err := svc.CreateUser(ctx, owner, records.BootstrapInput{
		Email:       "outsider@example.test",
		DisplayName: "Outsider",
		Password:    "StrongPass-1234!",
	}, false)
	if err != nil {
		t.Fatal(err)
	}

	wh := NewAppHandler(svc, Config{MaxUploadBytes: 10 << 20})
	login := func(email, password string) string {
		lg := httptest.NewRecorder()
		wh.ServeHTTP(lg, httptest.NewRequest(http.MethodGet, "/login", nil))
		var csrfCookie, csrf string
		for _, ck := range lg.Result().Cookies() {
			if ck.Name == "records_web_csrf" {
				csrfCookie = ck.Name + "=" + ck.Value
				csrf = ck.Value
			}
		}
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(url.Values{
			"email":      {email},
			"password":   {password},
			"csrf_token": {csrf},
		}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Cookie", csrfCookie)
		rec := httptest.NewRecorder()
		wh.ServeHTTP(rec, req)
		for _, ck := range rec.Result().Cookies() {
			if ck.Name == "records_session" {
				return ck.Name + "=" + ck.Value
			}
		}
		t.Fatalf("login failed for %s: %d", email, rec.Code)
		return ""
	}
	ownerCookie := login("subnav@example.test", "StrongPass-1234!")
	outsiderCookie := login(otherAcc.Email, "StrongPass-1234!")

	// 1. Legacy ?tab=rules redirects to canonical /groups/{id}/rules preserving query params.
	legReq := httptest.NewRequest(http.MethodGet, "/groups/"+grp.ID+"?tab=rules&notice=ok", nil)
	legReq.Header.Set("Cookie", ownerCookie)
	legRec := httptest.NewRecorder()
	wh.ServeHTTP(legRec, legReq)
	if legRec.Code != http.StatusSeeOther || legRec.Header().Get("Location") != "/groups/"+grp.ID+"/rules?notice=ok" {
		t.Fatalf("legacy redirect = %d location=%q", legRec.Code, legRec.Header().Get("Location"))
	}

	// 2. Both /groups/{id}/rules and /groups/{id}/ledger render the exact same canonical tab bar with proper active tab.
	for _, tc := range []struct {
		path       string
		activeHref string
	}{
		{"/groups/" + grp.ID + "/rules", `href="/groups/` + grp.ID + `/rules" data-fragment class="tab-link active"`},
		{"/groups/" + grp.ID + "/ledger", `href="/groups/` + grp.ID + `/ledger" data-fragment class="tab-link active"`},
		{"/groups/" + grp.ID + "/records", `href="/groups/` + grp.ID + `/records" data-fragment class="tab-link active"`},
		{"/groups/" + grp.ID + "/inventory", `href="/groups/` + grp.ID + `/inventory" data-fragment class="tab-link active"`},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("Cookie", ownerCookie)
		rec := httptest.NewRecorder()
		wh.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", tc.path, rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, tc.activeHref) {
			t.Fatalf("GET %s missing active tab %s", tc.path, tc.activeHref)
		}
		for _, want := range []string{"/groups/" + grp.ID + "/rules", "/groups/" + grp.ID + "/ledger"} {
			if !strings.Contains(body, want) {
				t.Fatalf("GET %s missing canonical tab %s", tc.path, want)
			}
		}
	}

	// 3. Outsider cannot access /groups/{id}/rules or /groups/{id}/ledger.
	for _, path := range []string{"/groups/" + grp.ID + "/rules", "/groups/" + grp.ID + "/ledger"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Cookie", outsiderCookie)
		rec := httptest.NewRecorder()
		wh.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
			t.Fatalf("outsider GET %s = %d, want 403/404", path, rec.Code)
		}
	}
}
