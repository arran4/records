package id

import (
	"fmt"

	"github.com/google/uuid"
)

// New generates a new UUIDv7 string for portable entities, revisions, and events.
func New() string {
	u, err := uuid.NewV7()
	if err != nil {
		// Fall back to v4 only if OS entropy/clock fails unexpectedly.
		return uuid.New().String()
	}
	return u.String()
}

// Validate checks that s is a valid canonical UUID string.
func Validate(s string) error {
	if s == "" {
		return fmt.Errorf("empty uuid")
	}
	if _, err := uuid.Parse(s); err != nil {
		return fmt.Errorf("invalid uuid %q: %w", s, err)
	}
	return nil
}

// IsValid reports whether s is a valid UUID string.
func IsValid(s string) bool {
	return Validate(s) == nil
}
