package scenario_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/scenario"
	"github.com/arran4/records/internal/service"
	"golang.org/x/tools/txtar"
)

func TestDogfoodScenarioApplyAndVerify(t *testing.T) {
	ctx := context.Background()
	ar, err := scenario.LoadDefaultDogfood()
	if err != nil {
		t.Fatalf("LoadDefaultDogfood: %v", err)
	}
	loaded, err := scenario.Apply(ctx, ar)
	if err != nil {
		t.Fatalf("Apply dogfood: %v", err)
	}
	tmpDir := loaded.TempDir
	defer loaded.Cleanup()

	if err := loaded.Verify(ctx); err != nil {
		t.Fatalf("Verify dogfood: %v", err)
	}
	if _, err := os.Stat(tmpDir); err != nil {
		t.Fatalf("expected temp dir %s to exist before Cleanup: %v", tmpDir, err)
	}
	loaded.Cleanup()
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Fatalf("expected temp dir %s removed after Cleanup", tmpDir)
	}
}

func TestValidateLoopbackAddr(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:8080", "127.0.0.1:0", "localhost:9000", "[::1]:8080"} {
		if err := scenario.ValidateLoopbackAddr(ok); err != nil {
			t.Fatalf("expected %q allowed, got %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:8080", ":8080", "192.168.1.10:8080"} {
		if err := scenario.ValidateLoopbackAddr(bad); err == nil {
			t.Fatalf("expected %q rejected as non-loopback", bad)
		}
	}
}

func TestScenarioPreservesExactAttachmentBytes(t *testing.T) {
	ctx := context.Background()
	wantRaw := "  leading spaces\r\nsecond line\t\r\n\ntrailing whitespace   \n"
	archive := &txtar.Archive{
		Files: []txtar.File{
			{
				Name: "evidence.txt",
				Data: []byte(wantRaw),
			},
			{
				Name: "scenario.json",
				Data: []byte(`{
  "name": "exact-bytes",
  "users": [
    {"ref": "you", "email": "you@example.test", "display_name": "You", "password": "password123"}
  ],
  "cases": [
    {
      "ref": "c1",
      "actor_ref": "you",
      "scope_kind": "uncategorized",
      "processing_mode": "human_only",
      "capture_note": "Byte check",
      "files": [{"archive_name": "evidence.txt", "filename": "evidence.txt", "mime_type": "text/plain"}]
    }
  ]
}`),
			},
		},
	}

	loaded, err := scenario.Apply(ctx, archive)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	defer loaded.Cleanup()

	c := loaded.Cases["c1"]
	if c == nil || len(c.Attachments) != 1 {
		t.Fatalf("expected 1 attachment on c1, got %+v", c)
	}
	acc := loaded.Users["you"].Account
	youActor := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            acc.IsAdmin,
	}
	_, f, err := loaded.Service.OpenAttachment(ctx, youActor, c.ID, c.Attachments[0].ID)
	if err != nil {
		t.Fatalf("OpenAttachment: %v", err)
	}
	defer func() { _ = f.Close() }()
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, []byte(wantRaw)) {
		t.Fatalf("scenario attachment bytes trimmed or altered:\n got: %q\nwant: %q", string(got), wantRaw)
	}
}

func TestScenario05_RestrictedPaginationAndLedger(t *testing.T) {
	ctx := context.Background()
	ar, err := scenario.LoadArchive(filepath.Join("..", "..", "testdata", "scenarios", "05_restricted_pagination_and_ledger.txtar"))
	if err != nil {
		t.Fatalf("LoadArchive: %v", err)
	}
	loaded, err := scenario.Apply(ctx, ar)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	defer loaded.Cleanup()

	if err := loaded.Verify(ctx); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	restricted := loaded.TokenActors["restricted_agent"]
	if restricted == nil {
		t.Fatal("missing restricted_agent actor")
	}
	youAcc := loaded.Users["you"].Account
	you := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          youAcc.ID,
		DisplayName:        youAcc.DisplayName,
		Email:              youAcc.Email,
		SelfContactID:      youAcc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	groupAID := loaded.Groups["group_a"].ID

	wantIDs := map[string]bool{
		loaded.Cases["a_old_1"].ID:       true,
		loaded.Cases["a_old_2"].ID:       true,
		loaded.Cases["a_old_3"].ID:       true,
		loaded.Cases["a_hf_released"].ID: true,
	}

	paginateAll := func(view, gid string, limit int) {
		t.Helper()
		seen := map[string]bool{}
		var ordered []string
		cursor := ""
		pages := 0
		for {
			res, err := loaded.Service.ListCases(ctx, restricted, service.ListCasesFilter{
				View:    view,
				GroupID: gid,
				Limit:   limit,
				Cursor:  cursor,
			})
			if err != nil {
				t.Fatalf("ListCases(view=%s, page=%d): %v", view, pages, err)
			}
			pages++
			if res.Counts.AllActive != len(wantIDs) {
				t.Fatalf("view=%s page=%d Counts.AllActive = %d, want %d", view, pages, res.Counts.AllActive, len(wantIDs))
			}
			for _, it := range res.Items {
				if seen[it.ID] {
					t.Fatalf("duplicate case %s across pages", it.ID)
				}
				seen[it.ID] = true
				ordered = append(ordered, it.ID)
			}
			if res.NextCursor == nil {
				break
			}
			if pages > 10 {
				t.Fatalf("pagination did not terminate")
			}
			cursor = *res.NextCursor
		}
		if len(ordered) != len(wantIDs) {
			t.Fatalf("view=%s limit=%d paginated %d items, want %d (got=%v)", view, limit, len(ordered), len(wantIDs), ordered)
		}
		for _, id := range ordered {
			if !wantIDs[id] {
				t.Fatalf("view=%s leaked unexpected case %s", view, id)
			}
		}
	}

	// Exact page-boundary check: 4 items with limit=2 MUST take 2 pages and emit NextCursor == nil on page 2.
	p1, err := loaded.Service.ListCases(ctx, restricted, service.ListCasesFilter{View: "all", Limit: 2})
	if err != nil || len(p1.Items) != 2 || p1.NextCursor == nil {
		t.Fatalf("page 1 expected 2 items + cursor, got items=%d cursor=%v err=%v", len(p1.Items), p1.NextCursor, err)
	}
	p2, err := loaded.Service.ListCases(ctx, restricted, service.ListCasesFilter{View: "all", Limit: 2, Cursor: *p1.NextCursor})
	if err != nil || len(p2.Items) != 2 || p2.NextCursor != nil {
		t.Fatalf("page 2 expected 2 items + nil cursor, got items=%d cursor=%v err=%v", len(p2.Items), p2.NextCursor, err)
	}

	paginateAll("all", "", 2)
	paginateAll("all", "", 3)
	paginateAll("group", groupAID, 2)

	// Token with allow_uncategorized=false and empty AllowedGroupIDs must return empty cleanly.
	emptyAgent := &domain.Actor{
		Kind:               domain.ActorAgent,
		AccountID:          youAcc.ID,
		Scopes:             restricted.Scopes,
		HasGroupFilter:     true,
		AllowedGroupIDs:    map[string]bool{},
		AllowUncategorized: false,
	}
	emptyRes, err := loaded.Service.ListCases(ctx, emptyAgent, service.ListCasesFilter{View: "all", Limit: 5})
	if err != nil || len(emptyRes.Items) != 0 || emptyRes.NextCursor != nil || emptyRes.Counts.AllActive != 0 {
		t.Fatalf("expected completely empty result for zero-group agent, got %+v (err=%v)", emptyRes, err)
	}

	// Verify restricted agent ledger hides human_only & unreleased human_first linked repayments while human sees both.
	hLed, err := loaded.Service.GetGroupLedger(ctx, you, groupAID)
	if err != nil || len(hLed.Repayments) != 2 || hLed.PartialView {
		t.Fatalf("expected full human ledger with 2 repayments, got %+v (err=%v)", hLed, err)
	}
	aLed, err := loaded.Service.GetGroupLedger(ctx, restricted, groupAID)
	if err != nil || !aLed.PartialView || len(aLed.Repayments) != 0 || len(aLed.Balances) != 0 {
		t.Fatalf("expected hidden repayments/balances excluded from restricted agent ledger, got %+v (err=%v)", aLed, err)
	}
}
