package records

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/events"
	"github.com/arran4/records/internal/storage"
	"github.com/arran4/records/internal/version"
)

// Config holds runtime service options.
type Config struct {
	LeaseDuration    time.Duration
	SessionTTL       time.Duration
	OAuthAccessTTL   time.Duration
	OAuthRefreshTTL  time.Duration
	OAuthAuthCodeTTL time.Duration
	UploadTTL        time.Duration
	AppVersion       string
	PublicURL        string
	Now              func() time.Time
}

// Records implements the shared transactional application layer for UI, REST, MCP, and CLI.
type Records struct {
	db         *sql.DB
	q          *sqlc.Queries
	blobs      *storage.Store
	hub        *events.Hub
	instanceID string
	cfg        Config
	ownsDB     bool
}

// OpenOptions specifies the persisted data paths and runtime options for Records.
type OpenOptions struct {
	DatabasePath   string
	BlobsPath      string
	MaxUploadBytes int64
	Config         Config
}

// Open opens the application and runs its existing database migrations and startup checks.
func Open(ctx context.Context, opts OpenOptions) (*Records, error) {
	sqlDB, err := db.Open(ctx, opts.DatabasePath)
	if err != nil {
		return nil, err
	}
	blobs, err := storage.New(opts.BlobsPath, opts.MaxUploadBytes)
	if err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	app, err := New(ctx, sqlDB, blobs, opts.Config)
	if err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	app.ownsDB = true
	return app, nil
}

// Close closes the database when Records opened it. A database passed to New
// remains owned by its caller.
func (s *Records) Close() error {
	if !s.ownsDB {
		return nil
	}
	return s.db.Close()
}

// New constructs a Records backed by an open migrated SQLite DB and immutable blob store.
func New(ctx context.Context, db *sql.DB, blobs *storage.Store, cfg Config) (*Records, error) {
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = 10 * time.Minute
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 14 * 24 * time.Hour
	}
	if cfg.OAuthAccessTTL <= 0 {
		cfg.OAuthAccessTTL = time.Hour
	}
	if cfg.OAuthRefreshTTL <= 0 {
		cfg.OAuthRefreshTTL = 30 * 24 * time.Hour
	}
	if cfg.OAuthAuthCodeTTL <= 0 {
		cfg.OAuthAuthCodeTTL = 5 * time.Minute
	}
	if cfg.UploadTTL <= 0 {
		cfg.UploadTTL = 15 * time.Minute
	}
	if cfg.AppVersion == "" {
		cfg.AppVersion = version.String()
	}
	cfg.PublicURL = strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	q := sqlc.New(db)
	instID, err := q.GetInstanceID(ctx)
	if err != nil {
		return nil, fmt.Errorf("read instance_id: %w", err)
	}
	// Remove stale sessions at startup, even if their cookies are never presented.
	if err := q.DeleteSessionsFromOtherVersions(ctx, cfg.AppVersion); err != nil {
		return nil, fmt.Errorf("invalidate browser sessions: %w", err)
	}
	// Heal any pre-existing stale queued (unclaimed) AI tasks from older versions.
	if err := q.RefreshAllStaleQueuedAITasks(ctx, nowUTC()); err != nil {
		return nil, fmt.Errorf("refresh stale queued ai tasks: %w", err)
	}
	return &Records{
		db:         db,
		q:          q,
		blobs:      blobs,
		hub:        events.NewHub(events.DefaultMaxPerAccount, events.DefaultBufferSize),
		instanceID: instID,
		cfg:        cfg,
	}, nil
}

// InstanceID returns the persisted installation UUID.
func (s *Records) InstanceID() string {
	return s.instanceID
}

// AppVersion returns the runtime version used for browser session validation.
func (s *Records) AppVersion() string { return s.cfg.AppVersion }

// PublicURL returns the configured public base URL with any trailing slash removed.
func (s *Records) PublicURL() string { return s.cfg.PublicURL }

// RecordURL returns the canonical human-facing record URL under PublicURL
// (preserving any configured base path), or "" when PublicURL or recordID is empty.
func (s *Records) RecordURL(recordID string) string {
	base := s.cfg.PublicURL
	rid := strings.TrimSpace(recordID)
	if base == "" || rid == "" {
		return ""
	}
	return base + "/records/" + url.PathEscape(rid)
}

// AttachURL returns the canonical human-facing attach URL for an existing record.
func (s *Records) AttachURL(recordID string) string {
	rec := s.RecordURL(recordID)
	if rec == "" {
		return ""
	}
	return rec + "?attach=1"
}

// AuthorizeCaseAttach verifies that actor holds cases:capture and can access caseID.
func (s *Records) AuthorizeCaseAttach(ctx context.Context, actor *domain.Actor, caseID string) error {
	if err := requireScope(actor, domain.ScopeCasesCapture); err != nil {
		return err
	}
	_, _, err := requireCaseVisible(ctx, s.q, actor, caseID)
	return err
}

// Blobs returns the underlying blob store.
func (s *Records) Blobs() *storage.Store {
	return s.blobs
}

// MaxUploadBytes returns the configured maximum upload size in bytes.
func (s *Records) MaxUploadBytes() int64 {
	if s.blobs == nil {
		return 0
	}
	return s.blobs.MaxBytes()
}

// AuthorizeCapture verifies that actor holds cases:capture and may write to scope.
func (s *Records) AuthorizeCapture(ctx context.Context, actor *domain.Actor, scope domain.Scope) error {
	if err := requireScope(actor, domain.ScopeCasesCapture); err != nil {
		return err
	}
	if scope.Kind == "" {
		scope.Kind = domain.ScopeUncategorized
	}
	return requireScopeAccess(ctx, s.q, actor, scope)
}

func (s *Records) now() time.Time {
	if s.cfg.Now != nil {
		return s.cfg.Now().UTC()
	}
	return time.Now().UTC()
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func (s *Records) withTx(ctx context.Context, fn func(q *sqlc.Queries) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
	}()
	if err := fn(s.q.WithTx(tx)); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}

func nullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func nullStrPtr(p *string) sql.NullString {
	if p == nil || *p == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: *p, Valid: true}
}

func nullInt64Ptr(p *int64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *p, Valid: true}
}

func requireHuman(actor *domain.Actor) error {
	if actor == nil {
		return domain.UnauthorizedError("authentication required")
	}
	if actor.Kind != domain.ActorHuman {
		return domain.ForbiddenError("human session required for this operation")
	}
	return nil
}

func requireScope(actor *domain.Actor, scope string) error {
	if actor == nil {
		return domain.UnauthorizedError("authentication required")
	}
	if !actor.HasScope(scope) {
		return domain.ForbiddenError(fmt.Sprintf("missing required scope %q", scope))
	}
	return nil
}

func requireGroupAccess(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, groupID string) error {
	if actor == nil {
		return domain.UnauthorizedError("authentication required")
	}
	if groupID == "" {
		return domain.ValidationError("invalid_group", "group_id is required", nil)
	}
	if !actor.CanAccessGroup(groupID) {
		return domain.NotFoundError("group not found")
	}
	_, err := q.CheckGroupMembership(ctx, sqlc.CheckGroupMembershipParams{
		GroupID:   groupID,
		AccountID: nullStr(actor.AccountID),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.NotFoundError("group not found")
	}
	if err != nil {
		return fmt.Errorf("check group membership: %w", err)
	}
	return nil
}

func requireScopeAccess(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, scope domain.Scope) error {
	if actor == nil {
		return domain.UnauthorizedError("authentication required")
	}
	switch scope.Kind {
	case domain.ScopeUncategorized:
		if !actor.CanAccessUncategorized() {
			return domain.ForbiddenError("credential is not permitted to access private uncategorized scope")
		}
		return nil
	case domain.ScopeGroup:
		return requireGroupAccess(ctx, q, actor, scope.GroupID)
	default:
		return domain.ValidationError("invalid_scope", fmt.Sprintf("unsupported scope kind %q", scope.Kind), nil)
	}
}

const agentCaseEligibilitySQL = `(c.processing_mode = 'normal' OR (c.processing_mode = 'human_first' AND c.ai_released = 1))`

func isCaseAgentEligible(mode domain.ProcessingMode, aiReleased bool) bool {
	switch mode {
	case domain.ModeNormal:
		return true
	case domain.ModeHumanFirst:
		return aiReleased
	default:
		// human_only and any unknown mode are never exposed to agents.
		return false
	}
}

func requireCaseVisible(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, caseID string) (ownerAccountID string, scope domain.Scope, err error) {
	if actor == nil {
		return "", domain.Scope{}, domain.UnauthorizedError("authentication required")
	}
	row, err := q.GetCaseVisibility(ctx, caseID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", domain.Scope{}, domain.NotFoundError("case not found")
	}
	if err != nil {
		return "", domain.Scope{}, fmt.Errorf("load case visibility: %w", err)
	}

	ownerAccountID = row.OwnerAccountID
	scope = domain.Scope{Kind: domain.ScopeKind(row.ScopeKind), GroupID: row.GroupID.String}
	if scope.Kind == domain.ScopeUncategorized {
		if ownerAccountID != actor.AccountID || !actor.CanAccessUncategorized() {
			return "", domain.Scope{}, domain.NotFoundError("case not found")
		}
	} else if err := requireGroupAccess(ctx, q, actor, scope.GroupID); err != nil {
		return "", domain.Scope{}, domain.NotFoundError("case not found")
	}

	if actor.Kind == domain.ActorAgent && !isCaseAgentEligible(domain.ProcessingMode(row.ProcessingMode), row.AiReleased != 0) {
		return "", domain.Scope{}, domain.NotFoundError("case not found")
	}
	return ownerAccountID, scope, nil
}

func encodeJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func decodeJSON(raw string, dst any) {
	if strings.TrimSpace(raw) == "" {
		return
	}
	_ = json.Unmarshal([]byte(raw), dst)
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
