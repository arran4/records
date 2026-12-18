package domain

import (
	"errors"
	"fmt"
)

var (
	ErrUnauthorized        = errors.New("unauthenticated")
	ErrForbidden           = errors.New("forbidden")
	ErrNotFound            = errors.New("not found")
	ErrConflict            = errors.New("conflict")
	ErrValidation          = errors.New("validation failed")
	ErrIdempotencyConflict = errors.New("idempotency key reused with different payload")
)

// APIError carries a machine-readable error code, message, and optional structured details
// (such as current_revision_id on 409 conflicts or discrepancies on validation failures).
type APIError struct {
	Sentinel error
	Code     string
	Message  string
	Details  map[string]any
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Sentinel != nil {
		return e.Sentinel.Error()
	}
	return e.Code
}

func (e *APIError) Unwrap() error {
	return e.Sentinel
}

func NewError(sentinel error, code, msg string, details map[string]any) error {
	return &APIError{
		Sentinel: sentinel,
		Code:     code,
		Message:  msg,
		Details:  details,
	}
}

func ValidationError(code, msg string, details map[string]any) error {
	return NewError(ErrValidation, code, msg, details)
}

func ConflictError(code, msg string, details map[string]any) error {
	return NewError(ErrConflict, code, msg, details)
}

func ForbiddenError(msg string) error {
	return NewError(ErrForbidden, "forbidden", msg, nil)
}

func NotFoundError(msg string) error {
	return NewError(ErrNotFound, "not_found", msg, nil)
}

func UnauthorizedError(msg string) error {
	return NewError(ErrUnauthorized, "unauthenticated", msg, nil)
}

func Wrapf(sentinel error, code, format string, args ...any) error {
	return NewError(sentinel, code, fmt.Sprintf(format, args...), nil)
}
