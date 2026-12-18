package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
)

// Config holds runtime service options.
type Config struct {
	LeaseDuration time.Duration
	SessionTTL    time.Duration
}

// Service implements the shared transactional application layer for UI, REST, MCP, and CLI.
type Service struct {
	db         *sql.DB
	blobs      *storage.Store
	instanceID string
	cfg        Config
}

// New constructs a Service backed by an open migrated SQLite DB and immutable blob store.
func New(ctx context.Context, db *sql.DB, blobs *storage.Store, cfg Config) (*Service, error) {
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = 10 * time.Minute
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 14 * 24 * time.Hour
	}
	var instID string
	if err := db.QueryRowContext(ctx, `SELECT instance_id FROM instance_meta WHERE id = 1`).Scan(&instID); err != nil {
		return nil, fmt.Errorf("read instance_id: %w", err)
	}
	return &Service{
		db:         db,
		blobs:      blobs,
		instanceID: instID,
		cfg:        cfg,
	}, nil
}

// InstanceID returns the persisted installation UUID.
func (s *Service) InstanceID() string {
	return s.instanceID
}

// Blobs returns the underlying blob store.
func (s *Service) Blobs() *storage.Store {
	return s.blobs
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func (s *Service) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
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
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}

type queryable interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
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

func requireGroupAccess(ctx context.Context, q queryable, actor *domain.Actor, groupID string) error {
	if actor == nil {
		return domain.UnauthorizedError("authentication required")
	}
	if groupID == "" {
		return domain.ValidationError("invalid_group", "group_id is required", nil)
	}
	if !actor.CanAccessGroup(groupID) {
		return domain.NotFoundError("group not found")
	}
	var exists int
	err := q.QueryRowContext(ctx, `
		SELECT 1 FROM group_members
		WHERE group_id = ? AND account_id = ?
		LIMIT 1
	`, groupID, actor.AccountID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.NotFoundError("group not found")
	}
	if err != nil {
		return fmt.Errorf("check group membership: %w", err)
	}
	return nil
}

func requireScopeAccess(ctx context.Context, q queryable, actor *domain.Actor, scope domain.Scope) error {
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

func requireCaseVisible(ctx context.Context, q queryable, actor *domain.Actor, caseID string) (ownerAccountID string, scope domain.Scope, err error) {
	if actor == nil {
		return "", domain.Scope{}, domain.UnauthorizedError("authentication required")
	}
	var scopeKind, processingMode string
	var groupID sql.NullString
	var aiReleased int
	err = q.QueryRowContext(ctx, `
		SELECT owner_account_id, scope_kind, group_id, processing_mode, ai_released
		FROM cases WHERE id = ?
	`, caseID).Scan(&ownerAccountID, &scopeKind, &groupID, &processingMode, &aiReleased)
	if errors.Is(err, sql.ErrNoRows) {
		return "", domain.Scope{}, domain.NotFoundError("case not found")
	}
	if err != nil {
		return "", domain.Scope{}, fmt.Errorf("load case visibility: %w", err)
	}

	scope = domain.Scope{Kind: domain.ScopeKind(scopeKind), GroupID: groupID.String}
	if scope.Kind == domain.ScopeUncategorized {
		if ownerAccountID != actor.AccountID || !actor.CanAccessUncategorized() {
			return "", domain.Scope{}, domain.NotFoundError("case not found")
		}
	} else if err := requireGroupAccess(ctx, q, actor, scope.GroupID); err != nil {
		return "", domain.Scope{}, domain.NotFoundError("case not found")
	}

	if actor.Kind == domain.ActorAgent && !isCaseAgentEligible(domain.ProcessingMode(processingMode), aiReleased != 0) {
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
