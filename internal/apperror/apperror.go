// Package apperror provides stable, client-safe application errors while
// retaining the original cause for logs and audit records.
package apperror

import (
	"errors"
	"fmt"
	"strings"
)

// Public is implemented by domain errors that know how they should be exposed
// to callers without importing this package.
type Public interface {
	PublicError() (code, message string, status int)
}

// Error is a client-safe error with a stable code and HTTP-compatible status.
// Error() deliberately returns only the public message; the detailed cause is
// available through Detail for logging and audit paths.
type Error struct {
	Code    string
	Message string
	Status  int
	cause   error
}

func New(code, message string, status int) *Error {
	return &Error{Code: code, Message: message, Status: normalizeStatus(status)}
}

func Wrap(err error, code, message string, status int) *Error {
	if err == nil {
		return nil
	}
	return &Error{Code: code, Message: message, Status: normalizeStatus(status), cause: err}
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// From returns the client-safe representation of err. Unknown errors become a
// generic internal error so raw provider, tool, path or database details do not
// cross the application boundary.
func From(err error) *Error {
	if err == nil {
		return nil
	}
	var appErr *Error
	if errors.As(err, &appErr) {
		return appErr
	}
	var public Public
	if errors.As(err, &public) {
		code, message, status := public.PublicError()
		if code == "" {
			code = "application_error"
		}
		if message == "" {
			message = "request failed"
		}
		return Wrap(err, code, message, status)
	}
	return Wrap(err, "internal_error", "internal server error", 500)
}

// Detail returns a log-only representation that includes wrapped causes.
func Detail(err error) string {
	if err == nil {
		return ""
	}
	cause := errors.Unwrap(err)
	if cause == nil {
		return err.Error()
	}
	causeDetail := Detail(cause)
	if causeDetail == "" || strings.Contains(err.Error(), causeDetail) {
		return err.Error()
	}
	return fmt.Sprintf("%s: %s", err.Error(), causeDetail)
}

func normalizeStatus(status int) int {
	if status < 400 || status > 599 {
		return 500
	}
	return status
}
