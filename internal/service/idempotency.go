package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/arran4/records/internal/domain"
)

// HashIdempotencyPayload computes a deterministic SHA-256 hash over an operation's request body.
func HashIdempotencyPayload(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// CheckIdempotency looks up an existing idempotency record for (actorID, operation, key).
// If found with the same requestHash, it returns (true, statusCode, responseJSON, nil).
// If found with a different requestHash, it returns ErrIdempotencyConflict.
func (s *Service) CheckIdempotency(ctx context.Context, actorID, operation, key, requestHash string) (hit bool, statusCode int, responseJSON string, err error) {
	if key == "" {
		return false, 0, "", nil
	}
	var storedHash, storedResp string
	var storedCode int
	err = s.db.QueryRowContext(ctx, `
		SELECT request_hash, status_code, response_json
		FROM idempotency_keys
		WHERE actor_id = ? AND operation = ? AND key = ?
	`, actorID, operation, key).Scan(&storedHash, &storedCode, &storedResp)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, "", nil
	}
	if err != nil {
		return false, 0, "", fmt.Errorf("lookup idempotency key: %w", err)
	}
	if storedHash != requestHash {
		return false, 0, "", domain.NewError(domain.ErrIdempotencyConflict, "idempotency_conflict", "Idempotency-Key reused with a different request payload", nil)
	}
	return true, storedCode, storedResp, nil
}

// SaveIdempotency records the serialized response for (actorID, operation, key, requestHash).
func (s *Service) SaveIdempotency(ctx context.Context, actorID, operation, key, requestHash string, statusCode int, response any) error {
	if key == "" {
		return nil
	}
	b, err := json.Marshal(response)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO idempotency_keys (actor_id, operation, key, request_hash, status_code, response_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(actor_id, operation, key) DO NOTHING
	`, actorID, operation, key, requestHash, statusCode, string(b), nowUTC())
	return err
}
