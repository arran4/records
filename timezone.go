package records

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
)

// ValidateTimezone validates an optional IANA timezone name for display preferences.
// Empty string means unset (UTC display). "Local" is rejected so the server host
// timezone never leaks into a user's persisted preference (#128).
func ValidateTimezone(tz string) (string, error) {
	clean := strings.TrimSpace(tz)
	if clean == "" {
		return "", nil
	}
	if strings.EqualFold(clean, "Local") {
		return "", domain.ValidationError("invalid_timezone", "use an explicit IANA timezone (e.g. Australia/Melbourne or UTC), not Local", nil)
	}
	if _, err := time.LoadLocation(clean); err != nil {
		return "", domain.ValidationError("invalid_timezone", fmt.Sprintf("unknown IANA timezone %q", clean), nil)
	}
	return clean, nil
}

// FormatDisplayTimestamp converts an explicit RFC3339/RFC3339Nano instant into the
// viewer's IANA display timezone (or UTC when unset), while preserving date-only
// values (YYYY-MM-DD) and naive offset-free timestamps verbatim without shifting
// or inventing offsets (#128).
func FormatDisplayTimestamp(raw, tz string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Preserve date-only merchant/receipt dates verbatim.
	if len(s) == 10 {
		if _, err := time.Parse(time.DateOnly, s); err == nil {
			return s
		}
	}
	// Parse explicit RFC3339/RFC3339Nano instants only (requires Z or numeric offset).
	var parsed time.Time
	var err error
	parsed, err = time.Parse(time.RFC3339Nano, s)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339, s)
	}
	if err != nil {
		// Naive or unrecognized source timestamp: preserve verbatim without inventing an offset.
		return s
	}
	loc := time.UTC
	if clean := strings.TrimSpace(tz); clean != "" && !strings.EqualFold(clean, "Local") {
		if l, lErr := time.LoadLocation(clean); lErr == nil {
			loc = l
		}
	}
	return parsed.In(loc).Format("2006-01-02 15:04 MST")
}

// GetAccountTimezone returns the authenticated user's display timezone preference.
func (s *Records) GetAccountTimezone(ctx context.Context, actor *domain.Actor) (string, error) {
	if actor == nil {
		return "", domain.UnauthorizedError("authentication required")
	}
	tz, err := s.q.GetAccountTimezone(ctx, actor.AccountID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", domain.NotFoundError("account not found")
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(tz), nil
}

// SetAccountTimezone updates only the authenticated human user's personal display
// timezone preference without altering any stored UTC instants or receipt dates (#128).
func (s *Records) SetAccountTimezone(ctx context.Context, actor *domain.Actor, tz string) (string, error) {
	if err := requireHuman(actor); err != nil {
		return "", err
	}
	clean, err := ValidateTimezone(tz)
	if err != nil {
		return "", err
	}
	if err := s.q.UpdateAccountTimezone(ctx, sqlc.UpdateAccountTimezoneParams{
		Timezone: clean,
		ID:       actor.AccountID,
	}); err != nil {
		return "", err
	}
	return clean, nil
}
