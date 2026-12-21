package config

import (
	"errors"
	"fmt"
)

// ErrConflict is the sentinel matched by ConflictError. HTTP handlers use
// errors.Is(err, ErrConflict) to answer 409 instead of matching message text
// (finding F57).
var ErrConflict = errors.New("configuration conflict")

// ConflictError reports a uniqueness or port conflict found while validating
// the configuration: a virtual port that collides with another listener or
// device, or a duplicated Mode 2 ID. Message is the exact operator-facing
// text, so classifying the error never changes what the user sees (DEC14).
type ConflictError struct {
	Message string
}

// Error implements error.
func (e *ConflictError) Error() string { return e.Message }

// Is matches ErrConflict so errors.Is works even when the error is wrapped.
func (e *ConflictError) Is(target error) bool { return target == ErrConflict }

// conflictf builds a ConflictError with a formatted message.
func conflictf(format string, args ...any) error {
	return &ConflictError{Message: fmt.Sprintf(format, args...)}
}
