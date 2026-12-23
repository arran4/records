package records

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
)

// HashIdempotencyPayload computes a deterministic SHA-256 hash over an operation's request body.
func HashIdempotencyPayload(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ClaimIdempotency atomically reserves (actorID, operation, key) for execution.
//   - If the caller wins the claim, returns (false, 0, "", nil); caller MUST call
//     CompleteIdempotency on success or AbortIdempotency on failure.
//   - If a completed record exists with the same requestHash, returns (true, statusCode, responseJSON, nil).
//   - If an in-progress claim exists with the same requestHash, returns 409 idempotency_in_progress.
//   - If an entry exists with a different requestHash, returns 409 idempotency_conflict.
func (s *Records) ClaimIdempotency(ctx context.Context, actorID, operation, key, requestHash string) (replay bool, statusCode int, responseJSON string, err error) {
	if key == "" {
		return false, 0, "", nil
	}
	now := nowUTC()
	rows, err := s.q.ClaimIdempotencyKey(ctx, sqlc.ClaimIdempotencyKeyParams{
		ActorID:     actorID,
		Operation:   operation,
		Key:         key,
		RequestHash: requestHash,
		CreatedAt:   now,
		UpdatedAt:   now,
	})
	if err != nil {
		return false, 0, "", fmt.Errorf("claim idempotency key: %w", err)
	}
	if rows == 1 {
		return false, 0, "", nil
	}

	row, err := s.q.GetIdempotencyKey(ctx, sqlc.GetIdempotencyKeyParams{
		ActorID:   actorID,
		Operation: operation,
		Key:       key,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, "", domain.ConflictError("idempotency_in_progress", "idempotency key state changed; retry shortly", nil)
	}
	if err != nil {
		return false, 0, "", fmt.Errorf("lookup idempotency key: %w", err)
	}
	if row.RequestHash != requestHash {
		return false, 0, "", domain.NewError(domain.ErrIdempotencyConflict, "idempotency_conflict", "Idempotency-Key reused with a different request payload", nil)
	}
	if row.Status == "in_progress" {
		return false, 0, "", domain.ConflictError("idempotency_in_progress", "a request with this Idempotency-Key is currently in progress; retry shortly", nil)
	}
	return true, int(row.StatusCode), row.ResponseJson, nil
}

// CompleteIdempotency transitions a claimed in_progress key to completed and verifies persistence.
func (s *Records) CompleteIdempotency(ctx context.Context, actorID, operation, key, requestHash string, statusCode int, response any) error {
	if key == "" {
		return nil
	}
	b, err := json.Marshal(response)
	if err != nil {
		return err
	}
	rows, err := s.q.CompleteIdempotencyKey(ctx, sqlc.CompleteIdempotencyKeyParams{
		StatusCode:   int64(statusCode),
		ResponseJson: string(b),
		UpdatedAt:    nowUTC(),
		ActorID:      actorID,
		Operation:    operation,
		Key:          key,
		RequestHash:  requestHash,
	})
	if err != nil {
		return fmt.Errorf("complete idempotency key: %w", err)
	}
	if rows != 1 {
		return fmt.Errorf("complete idempotency key updated %d rows (expected 1)", rows)
	}
	return nil
}

// AbortIdempotency releases an in_progress claim after a failed operation so retries can execute cleanly.
func (s *Records) AbortIdempotency(ctx context.Context, actorID, operation, key string) {
	if key == "" {
		return
	}
	_ = s.q.DeleteInProgressIdempotencyKey(ctx, sqlc.DeleteInProgressIdempotencyKeyParams{
		ActorID:   actorID,
		Operation: operation,
		Key:       key,
	})
}

// CheckIdempotency looks up an existing idempotency record for (actorID, operation, key).
func (s *Records) CheckIdempotency(ctx context.Context, actorID, operation, key, requestHash string) (hit bool, statusCode int, responseJSON string, err error) {
	if key == "" {
		return false, 0, "", nil
	}
	row, err := s.q.GetIdempotencyKey(ctx, sqlc.GetIdempotencyKeyParams{
		ActorID:   actorID,
		Operation: operation,
		Key:       key,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, "", nil
	}
	if err != nil {
		return false, 0, "", fmt.Errorf("lookup idempotency key: %w", err)
	}
	if row.RequestHash != requestHash {
		return false, 0, "", domain.NewError(domain.ErrIdempotencyConflict, "idempotency_conflict", "Idempotency-Key reused with a different request payload", nil)
	}
	if row.Status == "in_progress" {
		return false, 0, "", domain.ConflictError("idempotency_in_progress", "a request with this Idempotency-Key is currently in progress; retry shortly", nil)
	}
	return true, int(row.StatusCode), row.ResponseJson, nil
}

// SaveIdempotency records a completed serialized response for (actorID, operation, key, requestHash).
func (s *Records) SaveIdempotency(ctx context.Context, actorID, operation, key, requestHash string, statusCode int, response any) error {
	if key == "" {
		return nil
	}
	b, err := json.Marshal(response)
	if err != nil {
		return err
	}
	now := nowUTC()
	return s.q.InsertIdempotencyKey(ctx, sqlc.InsertIdempotencyKeyParams{
		ActorID:      actorID,
		Operation:    operation,
		Key:          key,
		RequestHash:  requestHash,
		StatusCode:   int64(statusCode),
		ResponseJson: string(b),
		CreatedAt:    now,
		UpdatedAt:    now,
	})
}
