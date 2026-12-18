package scenario

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/service"
	"github.com/arran4/records/internal/storage"
	"github.com/arran4/records/testdata"
	"golang.org/x/tools/txtar"
)

// IssuedToken holds a disposable agent credential created by a scenario.
type IssuedToken struct {
	Ref      string
	Name     string
	UserRef  string
	RawToken string
	Token    *domain.AgentToken
}

// UserCredential records a scenario user's account and disposable login password.
type UserCredential struct {
	Ref      string
	Account  *domain.Account
	Password string
}

// LoadedScenario represents an isolated, runnable SQLite + blob environment seeded from a txtar fixture.
type LoadedScenario struct {
	Spec               Spec
	TempDir            string
	DB                 *sql.DB
	Blobs              *storage.Store
	Service            *service.Service
	Users              map[string]UserCredential
	Tokens             map[string]IssuedToken
	Contacts           map[string]*domain.Contact
	Groups             map[string]*domain.Group
	Personal           map[string]string // userRef -> personal group ID
	Vendors            map[string]*domain.Vendor
	Locations          map[string]string
	Cases              map[string]*domain.Case
	TokenActors        map[string]*domain.Actor
	files              map[string][]byte
	removeDirOnCleanup bool
}

// Cleanup closes the SQLite DB and removes the disposable temp directory if Apply created one.
func (l *LoadedScenario) Cleanup() {
	if l == nil {
		return
	}
	if l.DB != nil {
		_ = l.DB.Close()
	}
	if l.removeDirOnCleanup && l.TempDir != "" {
		_ = os.RemoveAll(l.TempDir)
	}
}

// LoadDefaultDogfood parses the embedded dogfood.txtar scenario archive.
func LoadDefaultDogfood() (*txtar.Archive, error) {
	return txtar.Parse(testdata.DogfoodScenario), nil
}

// LoadArchive parses a txtar archive from disk (or falls back to embedded dogfood when path == "").
func LoadArchive(path string) (*txtar.Archive, error) {
	if strings.TrimSpace(path) == "" {
		return LoadDefaultDogfood()
	}
	return txtar.ParseFile(path)
}

// Apply creates a fresh disposable temp directory, runs Goose migrations, and executes the scenario archive.
func Apply(ctx context.Context, ar *txtar.Archive) (*LoadedScenario, error) {
	return ApplyInto(ctx, ar, "")
}

// ApplyInto runs Goose migrations and executes the scenario archive in targetDir.
// When targetDir is empty, it creates a disposable temporary directory cleaned up by LoadedScenario.Cleanup.
// When targetDir is non-empty, it refuses to initialize if records.db already exists in targetDir.
func ApplyInto(ctx context.Context, ar *txtar.Archive, targetDir string) (*LoadedScenario, error) {
	if ar == nil {
		return nil, fmt.Errorf("nil txtar archive")
	}
	files := make(map[string][]byte, len(ar.Files))
	for _, f := range ar.Files {
		files[f.Name] = f.Data
	}
	rawSpec, ok := files["scenario.json"]
	if !ok {
		return nil, fmt.Errorf("txtar archive is missing scenario.json")
	}
	var spec Spec
	if err := json.Unmarshal(rawSpec, &spec); err != nil {
		return nil, fmt.Errorf("parse scenario.json: %w", err)
	}

	tmpDir := strings.TrimSpace(targetDir)
	removeDir := false
	if tmpDir == "" {
		var err error
		tmpDir, err = os.MkdirTemp("", "records-scenario-*")
		if err != nil {
			return nil, fmt.Errorf("create disposable temp dir: %w", err)
		}
		removeDir = true
	} else {
		dbPath := filepath.Join(tmpDir, "records.db")
		if _, err := os.Stat(dbPath); err == nil {
			return nil, fmt.Errorf("refusing to overwrite existing database at %s (remove it or use an empty --data-dir)", dbPath)
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("check existing database %s: %w", dbPath, err)
		}
		if err := os.MkdirAll(tmpDir, 0o750); err != nil {
			return nil, fmt.Errorf("create scenario data dir %s: %w", tmpDir, err)
		}
	}

	cleanupOnErr := true
	defer func() {
		if cleanupOnErr && removeDir {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	sqlDB, err := db.Open(ctx, filepath.Join(tmpDir, "records.db"))
	if err != nil {
		return nil, fmt.Errorf("open disposable sqlite: %w", err)
	}
	defer func() {
		if cleanupOnErr {
			_ = sqlDB.Close()
		}
	}()

	blobs, err := storage.New(filepath.Join(tmpDir, "blobs"), 50<<20)
	if err != nil {
		return nil, fmt.Errorf("open disposable blobs: %w", err)
	}
	svc, err := service.New(ctx, sqlDB, blobs, service.Config{
		LeaseDuration: 10 * time.Minute,
	})
	if err != nil {
		return nil, fmt.Errorf("init service: %w", err)
	}

	loaded := &LoadedScenario{
		Spec:               spec,
		TempDir:            tmpDir,
		DB:                 sqlDB,
		Blobs:              blobs,
		Service:            svc,
		Users:              map[string]UserCredential{},
		Tokens:             map[string]IssuedToken{},
		Contacts:           map[string]*domain.Contact{},
		Groups:             map[string]*domain.Group{},
		Personal:           map[string]string{},
		Vendors:            map[string]*domain.Vendor{},
		Locations:          map[string]string{},
		Cases:              map[string]*domain.Case{},
		TokenActors:        map[string]*domain.Actor{},
		files:              files,
		removeDirOnCleanup: removeDir,
	}

	if err := loaded.seed(ctx); err != nil {
		return nil, err
	}
	cleanupOnErr = false
	return loaded, nil
}

func (l *LoadedScenario) humanActor(ref string) (*domain.Actor, error) {
	uc, ok := l.Users[ref]
	if !ok {
		return nil, fmt.Errorf("unknown user ref %q", ref)
	}
	return &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          uc.Account.ID,
		DisplayName:        uc.Account.DisplayName,
		Email:              uc.Account.Email,
		SelfContactID:      uc.Account.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            uc.Account.IsAdmin,
	}, nil
}

func (l *LoadedScenario) actor(ref string) (*domain.Actor, error) {
	if a, ok := l.TokenActors[ref]; ok {
		return a, nil
	}
	return l.humanActor(ref)
}

func (l *LoadedScenario) resolveGroupID(ref string) (string, error) {
	if strings.HasPrefix(ref, "personal:") {
		uRef := strings.TrimPrefix(ref, "personal:")
		if gid, ok := l.Personal[uRef]; ok {
			return gid, nil
		}
		return "", fmt.Errorf("unknown personal group for user ref %q", uRef)
	}
	if g, ok := l.Groups[ref]; ok {
		return g.ID, nil
	}
	return "", fmt.Errorf("unknown group ref %q", ref)
}

func (l *LoadedScenario) refTable() map[string]string {
	refs := map[string]string{}
	for k, u := range l.Users {
		refs["@"+k] = u.Account.ID
	}
	for k, c := range l.Contacts {
		refs["@"+k] = c.ID
	}
	for k, g := range l.Groups {
		refs["@"+k] = g.ID
	}
	for k, gid := range l.Personal {
		refs["@personal:"+k] = gid
	}
	for k, v := range l.Vendors {
		refs["@"+k] = v.ID
	}
	for k, locID := range l.Locations {
		refs["@"+k] = locID
	}
	for k, cs := range l.Cases {
		refs["@"+k] = cs.ID
	}
	return refs
}

func (l *LoadedScenario) decodeWithRefs(raw json.RawMessage, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	refs := l.refTable()
	s := string(raw)
	for k, v := range refs {
		oldTok, _ := json.Marshal(k)
		newTok, _ := json.Marshal(v)
		s = strings.ReplaceAll(s, string(oldTok), string(newTok))
	}
	return json.Unmarshal([]byte(s), dst)
}

func (l *LoadedScenario) seed(ctx context.Context) error {
	// 1. Users (first user bootstraps instance).
	for i, u := range l.Spec.Users {
		var acc *domain.Account
		var err error
		if i == 0 {
			acc, err = l.Service.Bootstrap(ctx, service.BootstrapInput{
				Email:       u.Email,
				DisplayName: u.DisplayName,
				Password:    u.Password,
			})
		} else {
			acc, err = l.Service.CreateUser(ctx, nil, service.BootstrapInput{
				Email:       u.Email,
				DisplayName: u.DisplayName,
				Password:    u.Password,
			}, u.IsAdmin)
		}
		if err != nil {
			return fmt.Errorf("create user %s: %w", u.Ref, err)
		}
		l.Users[u.Ref] = UserCredential{Ref: u.Ref, Account: acc, Password: u.Password}
		actor, _ := l.humanActor(u.Ref)
		groups, err := l.Service.ListGroups(ctx, actor)
		if err != nil {
			return err
		}
		for _, g := range groups {
			if g.IsPersonal {
				l.Personal[u.Ref] = g.ID
				l.Groups["personal:"+u.Ref] = &g
			}
		}
	}

	// 2. Contacts.
	for _, ct := range l.Spec.Contacts {
		actor, err := l.humanActor(ct.UserRef)
		if err != nil {
			return err
		}
		var linkedID string
		if ct.LinkedUserRef != "" {
			u, ok := l.Users[ct.LinkedUserRef]
			if !ok {
				return fmt.Errorf("contact %s references unknown user %q", ct.Ref, ct.LinkedUserRef)
			}
			linkedID = u.Account.ID
		}
		created, err := l.Service.CreateContact(ctx, actor, service.CreateContactInput{
			DisplayName:     ct.DisplayName,
			Email:           ct.Email,
			Notes:           ct.Notes,
			LinkedAccountID: linkedID,
		})
		if err != nil {
			return fmt.Errorf("create contact %s: %w", ct.Ref, err)
		}
		l.Contacts[ct.Ref] = created
	}

	// 3. Groups.
	for _, g := range l.Spec.Groups {
		actor, err := l.humanActor(g.OwnerRef)
		if err != nil {
			return err
		}
		var parentID *string
		if g.ParentRef != "" {
			pid, err := l.resolveGroupID(g.ParentRef)
			if err != nil {
				return err
			}
			parentID = &pid
		}
		var members []service.GroupMemberInput
		for _, m := range g.Members {
			var pid string
			if m.PartyKind == domain.PartyMember {
				u, ok := l.Users[m.Ref]
				if !ok {
					return fmt.Errorf("group %s member ref %q not found", g.Ref, m.Ref)
				}
				pid = u.Account.ID
			} else {
				c, ok := l.Contacts[m.Ref]
				if !ok {
					return fmt.Errorf("group %s contact ref %q not found", g.Ref, m.Ref)
				}
				pid = c.ID
			}
			members = append(members, service.GroupMemberInput{
				PartyKind:   m.PartyKind,
				PartyID:     pid,
				DisplayName: m.DisplayName,
				Role:        m.Role,
			})
		}
		created, err := l.Service.CreateGroup(ctx, actor, service.CreateGroupInput{
			Name:            g.Name,
			ParentID:        parentID,
			DefaultCurrency: g.DefaultCurrency,
			Members:         members,
		})
		if err != nil {
			return fmt.Errorf("create group %s: %w", g.Ref, err)
		}
		l.Groups[g.Ref] = created
	}

	// 4. Scoped Agent Tokens (created after groups so allowed_group_refs resolve).
	for _, tk := range l.Spec.Tokens {
		actor, err := l.humanActor(tk.UserRef)
		if err != nil {
			return err
		}
		var allowedGroups []string
		for _, gr := range tk.AllowedGroupRefs {
			gid, err := l.resolveGroupID(gr)
			if err != nil {
				return err
			}
			allowedGroups = append(allowedGroups, gid)
		}
		raw, tok, err := l.Service.CreateAgentToken(ctx, actor, service.CreateAgentTokenInput{
			Name:               tk.Name,
			Scopes:             tk.Scopes,
			AllowedGroupIDs:    allowedGroups,
			AllowUncategorized: tk.AllowUncategorized,
		})
		if err != nil {
			return fmt.Errorf("create token %s: %w", tk.Ref, err)
		}
		agActor, err := l.Service.AuthenticateBearerToken(ctx, raw)
		if err != nil {
			return err
		}
		l.Tokens[tk.Ref] = IssuedToken{
			Ref:      tk.Ref,
			Name:     tk.Name,
			UserRef:  tk.UserRef,
			RawToken: raw,
			Token:    tok,
		}
		l.TokenActors[tk.Ref] = agActor
	}

	// 5. Vendors & Locations.
	for _, v := range l.Spec.Vendors {
		actor, err := l.humanActor(v.OwnerRef)
		if err != nil {
			return err
		}
		var gid *string
		if v.GroupRef != "" {
			id, err := l.resolveGroupID(v.GroupRef)
			if err != nil {
				return err
			}
			gid = &id
		}
		created, err := l.Service.CreateVendor(ctx, actor, service.CreateVendorInput{
			CanonicalName: v.CanonicalName,
			Aliases:       v.Aliases,
			GroupID:       gid,
		})
		if err != nil {
			return fmt.Errorf("create vendor %s: %w", v.Ref, err)
		}
		l.Vendors[v.Ref] = created
		for _, loc := range v.Locations {
			cl, err := l.Service.CreateVendorLocation(ctx, actor, created.ID, service.CreateVendorLocationInput{
				DisplayName: loc.DisplayName,
				Address:     loc.Address,
				Locality:    loc.Locality,
				Country:     loc.Country,
				StoreNumber: loc.StoreNumber,
			})
			if err != nil {
				return fmt.Errorf("create vendor location %s: %w", loc.DisplayName, err)
			}
			if loc.Ref != "" {
				l.Locations[loc.Ref] = cl.ID
			}
		}
	}

	// 6. Notes & Standing Rules.
	for _, n := range l.Spec.Notes {
		actor, err := l.humanActor(n.OwnerRef)
		if err != nil {
			return err
		}
		var gid *string
		if n.GroupRef != "" {
			id, err := l.resolveGroupID(n.GroupRef)
			if err != nil {
				return err
			}
			gid = &id
		}
		if _, err := l.Service.UpsertNote(ctx, actor, service.UpsertNoteInput{
			GroupID: gid,
			Title:   n.Title,
			Body:    n.Body,
		}); err != nil {
			return fmt.Errorf("upsert note %q: %w", n.Title, err)
		}
	}
	for _, r := range l.Spec.Rules {
		actor, err := l.humanActor(r.OwnerRef)
		if err != nil {
			return err
		}
		var gid *string
		if r.GroupRef != "" {
			id, err := l.resolveGroupID(r.GroupRef)
			if err != nil {
				return err
			}
			gid = &id
		}
		if _, err := l.Service.UpsertRule(ctx, actor, service.UpsertRuleInput{
			GroupID: gid,
			Title:   r.Title,
			Body:    r.Body,
			Enabled: r.Enabled,
		}); err != nil {
			return fmt.Errorf("upsert rule %q: %w", r.Title, err)
		}
	}

	// 7. Cases.
	for _, cs := range l.Spec.Cases {
		actor, err := l.actor(cs.ActorRef)
		if err != nil {
			return err
		}
		scope := domain.Scope{Kind: domain.ScopeKind(cs.ScopeKind)}
		if scope.Kind == "" {
			scope.Kind = domain.ScopeUncategorized
		}
		if scope.Kind == domain.ScopeGroup {
			gid, err := l.resolveGroupID(cs.GroupRef)
			if err != nil {
				return err
			}
			scope.GroupID = gid
		}

		var fileInputs []service.CaptureFileInput
		for _, f := range cs.Files {
			raw, ok := l.files[f.ArchiveName]
			if !ok {
				return fmt.Errorf("case %s references missing txtar file %q", cs.Ref, f.ArchiveName)
			}
			payload := raw
			if f.Base64 || strings.HasSuffix(f.ArchiveName, ".b64") {
				decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
				if err != nil {
					return fmt.Errorf("decode base64 file %q: %w", f.ArchiveName, err)
				}
				payload = decoded
			}
			fn := f.Filename
			if fn == "" {
				fn = strings.TrimSuffix(filepath.Base(f.ArchiveName), ".b64")
			}
			role := storage.Role(f.Role)
			if role == "" {
				role = storage.RoleOriginal
			}
			fileInputs = append(fileInputs, service.CaptureFileInput{
				Filename:     fn,
				DeclaredMime: f.MimeType,
				Reader:       bytes.NewReader(payload),
				Role:         role,
				Source:       "scenario",
			})
		}

		var factsPtr *domain.RecordFacts
		if len(bytes.TrimSpace(cs.Facts)) > 0 {
			var f domain.RecordFacts
			if err := l.decodeWithRefs(cs.Facts, &f); err != nil {
				return fmt.Errorf("decode facts for case %s: %w", cs.Ref, err)
			}
			factsPtr = &f
		}

		createdList, err := l.Service.CaptureCases(ctx, actor, service.CaptureCaseInput{
			Scope:          scope,
			ProcessingMode: cs.ProcessingMode,
			CaptureNote:    cs.CaptureNote,
			Files:          fileInputs,
			Facts:          factsPtr,
			Model:          cs.Model,
		})
		if err != nil {
			return fmt.Errorf("capture case %s: %w", cs.Ref, err)
		}
		c := createdList[0]
		l.Cases[cs.Ref] = &c
	}

	// 8. Ordered workflow actions.
	for i, act := range l.Spec.Actions {
		if err := l.runAction(ctx, act); err != nil {
			return fmt.Errorf("action %d (%s): %w", i+1, act.Kind, err)
		}
	}
	return nil
}

func (l *LoadedScenario) runAction(ctx context.Context, act ActionSpec) error {
	actor, err := l.actor(act.ActorRef)
	if err != nil {
		return err
	}
	var c *domain.Case
	if act.CaseRef != "" {
		var ok bool
		c, ok = l.Cases[act.CaseRef]
		if !ok {
			return fmt.Errorf("unknown case ref %q", act.CaseRef)
		}
	}

	switch act.Kind {
	case "add_comment":
		_, err := l.Service.AddComment(ctx, actor, c.ID, act.Comment)
		return err
	case "queue_ai":
		var factsPtr *domain.RecordFacts
		if len(bytes.TrimSpace(act.Facts)) > 0 {
			var f domain.RecordFacts
			if err := l.decodeWithRefs(act.Facts, &f); err != nil {
				return err
			}
			factsPtr = &f
		}
		updated, err := l.Service.QueueAI(ctx, actor, c.ID, service.RevisionActionInput{
			BaseRevisionID: c.RevisionID,
			Comment:        act.Comment,
			Facts:          factsPtr,
		})
		if err != nil {
			return err
		}
		l.Cases[act.CaseRef] = updated
		return nil
	case "needs_information":
		updated, err := l.Service.NeedsInformation(ctx, actor, c.ID, service.RevisionActionInput{
			BaseRevisionID: c.RevisionID,
			Comment:        act.Comment,
		})
		if err != nil {
			return err
		}
		l.Cases[act.CaseRef] = updated
		return nil
	case "submit_proposal":
		var facts domain.RecordFacts
		if err := l.decodeWithRefs(act.Facts, &facts); err != nil {
			return err
		}
		var sugScope *domain.Scope
		if act.SuggestedScopeKind != "" {
			sc := domain.Scope{Kind: domain.ScopeKind(act.SuggestedScopeKind)}
			if sc.Kind == domain.ScopeGroup {
				gid, err := l.resolveGroupID(act.SuggestedGroupRef)
				if err != nil {
					return err
				}
				sc.GroupID = gid
			}
			sugScope = &sc
		}
		var leaseID string
		if c.PendingAITask != nil {
			claimed, err := l.Service.ClaimAITask(ctx, actor, c.PendingAITask.ID, service.ClaimAITaskInput{
				BaseRevisionID: c.RevisionID,
			})
			if err != nil {
				return err
			}
			leaseID = claimed.Task.LeaseID
		}
		updated, err := l.Service.SubmitProposal(ctx, actor, c.ID, service.SubmitProposalInput{
			BaseRevisionID: c.RevisionID,
			LeaseID:        leaseID,
			SuggestedScope: sugScope,
			Facts:          facts,
			Model:          act.Model,
			Questions:      act.Questions,
			Comment:        act.Comment,
		})
		if err != nil {
			return err
		}
		l.Cases[act.CaseRef] = updated
		return nil
	case "approve":
		updated, err := l.Service.ApproveRevision(ctx, actor, c.ID, service.ApproveInput{
			BaseRevisionID:        c.RevisionID,
			OverrideDiscrepancies: act.OverrideDiscrepancies,
			SkipAI:                act.SkipAI,
			Reason:                act.Reason,
		})
		if err != nil {
			return err
		}
		l.Cases[act.CaseRef] = updated
		return nil
	case "record_repayment":
		gid, err := l.resolveGroupID(act.GroupRef)
		if err != nil {
			return err
		}
		var fromRef, toRef domain.PartyRef
		if err := l.decodeWithRefs(act.From, &fromRef); err != nil {
			return err
		}
		if err := l.decodeWithRefs(act.To, &toRef); err != nil {
			return err
		}
		var linkedID string
		if act.CaseRef != "" {
			linkedID = c.ID
		}
		_, err = l.Service.RecordRepayment(ctx, actor, gid, service.RecordRepaymentInput{
			From:         fromRef,
			To:           toRef,
			Currency:     act.Currency,
			AmountMinor:  act.AmountMinor,
			LinkedCaseID: linkedID,
			Reference:    act.Reference,
			Note:         act.Comment,
		})
		return err
	default:
		return fmt.Errorf("unsupported action kind %q", act.Kind)
	}
}

// Verify executes all assertions declared in scenario.json against the live seeded database.
func (l *LoadedScenario) Verify(ctx context.Context) error {
	for i, a := range l.Spec.Assertions {
		switch a.Kind {
		case "case_state":
			actor, err := l.actor(a.ActorRef)
			if err != nil {
				return fmt.Errorf("assertion %d: %w", i+1, err)
			}
			c := l.Cases[a.CaseRef]
			if c == nil {
				return fmt.Errorf("assertion %d: unknown case %q", i+1, a.CaseRef)
			}
			got, err := l.Service.GetCase(ctx, actor, c.ID)
			if err != nil {
				return fmt.Errorf("assertion %d GetCase(%s): %w", i+1, a.CaseRef, err)
			}
			if string(got.ApprovalState) != a.ExpectedState {
				return fmt.Errorf("assertion %d case %s state = %q, want %q", i+1, a.CaseRef, got.ApprovalState, a.ExpectedState)
			}
		case "group_display_name":
			actor, err := l.actor(a.ActorRef)
			if err != nil {
				return fmt.Errorf("assertion %d: %w", i+1, err)
			}
			gid, err := l.resolveGroupID(a.GroupRef)
			if err != nil {
				return fmt.Errorf("assertion %d: %w", i+1, err)
			}
			g, err := l.Service.GetGroup(ctx, actor, gid)
			if err != nil {
				return fmt.Errorf("assertion %d GetGroup: %w", i+1, err)
			}
			if g.DisplayName != a.ExpectedName {
				return fmt.Errorf("assertion %d group %s display_name = %q, want %q", i+1, a.GroupRef, g.DisplayName, a.ExpectedName)
			}
		case "assets_count":
			actor, err := l.actor(a.ActorRef)
			if err != nil {
				return fmt.Errorf("assertion %d: %w", i+1, err)
			}
			view := "all"
			var gid string
			if a.GroupRef != "" {
				view = "group"
				gid, err = l.resolveGroupID(a.GroupRef)
				if err != nil {
					return fmt.Errorf("assertion %d: %w", i+1, err)
				}
			}
			assets, err := l.Service.ListAssets(ctx, actor, service.ListAssetsFilter{View: view, GroupID: gid})
			if err != nil {
				return fmt.Errorf("assertion %d ListAssets: %w", i+1, err)
			}
			if len(assets) != a.ExpectedCount {
				return fmt.Errorf("assertion %d assets count = %d, want %d", i+1, len(assets), a.ExpectedCount)
			}
		case "ledger":
			actor, err := l.actor(a.ActorRef)
			if err != nil {
				return fmt.Errorf("assertion %d: %w", i+1, err)
			}
			gid, err := l.resolveGroupID(a.GroupRef)
			if err != nil {
				return fmt.Errorf("assertion %d: %w", i+1, err)
			}
			led, err := l.Service.GetGroupLedger(ctx, actor, gid)
			if err != nil {
				return fmt.Errorf("assertion %d GetGroupLedger: %w", i+1, err)
			}
			debtor := l.Users[a.ExpectedDebtorRef].Account
			creditor := l.Users[a.ExpectedCreditorRef].Account
			found := false
			for _, ps := range led.PairwiseSummaries {
				if ps.Currency == a.ExpectedCurrency && ps.Debtor.ID == debtor.ID && ps.Creditor.ID == creditor.ID && ps.AmountMinor == a.ExpectedAmountMinor {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("assertion %d ledger summary missing %s owes %s %d %s (got %+v)",
					i+1, a.ExpectedDebtorRef, a.ExpectedCreditorRef, a.ExpectedAmountMinor, a.ExpectedCurrency, led.PairwiseSummaries)
			}
		case "agent_cannot_see_case", "user_cannot_see_case":
			actor, err := l.actor(a.ActorRef)
			if err != nil {
				return fmt.Errorf("assertion %d: %w", i+1, err)
			}
			c := l.Cases[a.CaseRef]
			if c == nil {
				return fmt.Errorf("assertion %d: unknown case %q", i+1, a.CaseRef)
			}
			if _, err := l.Service.GetCase(ctx, actor, c.ID); !errors.Is(err, domain.ErrNotFound) {
				return fmt.Errorf("assertion %d expected ErrNotFound for %s reading %s, got %v", i+1, a.ActorRef, a.CaseRef, err)
			}
			list, err := l.Service.ListCases(ctx, actor, service.ListCasesFilter{View: "all"})
			if err != nil {
				return fmt.Errorf("assertion %d ListCases: %w", i+1, err)
			}
			for _, item := range list.Items {
				if item.ID == c.ID {
					return fmt.Errorf("assertion %d ListCases leaked %s to %s", i+1, a.CaseRef, a.ActorRef)
				}
			}
		default:
			return fmt.Errorf("assertion %d: unknown assertion kind %q", i+1, a.Kind)
		}
	}
	return nil
}

// ValidateLoopbackAddr verifies that listenAddr resolves strictly to a loopback host (127.0.0.1, ::1, or localhost)
// so disposable scenario fixtures cannot accidentally be exposed on public interfaces.
func ValidateLoopbackAddr(listenAddr string) error {
	host, _, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", listenAddr, err)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("scenario serve refuses non-loopback address %q (use 127.0.0.1:<port>)", listenAddr)
	}
	return nil
}
