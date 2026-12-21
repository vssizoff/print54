// Package apperr defines typed application errors that map to API error codes.
package apperr

import (
	"errors"
	"net/http"
)

const (
	CodeUnauthorized        = "UNAUTHORIZED"
	CodeForbidden           = "FORBIDDEN"
	CodeUserPending         = "USER_PENDING"
	CodeUserBlocked         = "USER_BLOCKED"
	CodeFileTooLarge        = "FILE_TOO_LARGE"
	CodeUnsupportedFile     = "UNSUPPORTED_FILE"
	CodePDFPassword         = "PDF_PASSWORD_PROTECTED"
	CodeConversionFailed    = "CONVERSION_FAILED"
	CodePrinterUnavailable  = "PRINTER_UNAVAILABLE"
	CodeCapabilitiesStale   = "CAPABILITIES_STALE"
	CodeControlTransferred  = "CONTROL_ALREADY_TRANSFERRED"
	CodeRevisionConflict    = "REVISION_CONFLICT"
	CodeJobExpired          = "JOB_EXPIRED"
	CodeJobTerminal         = "JOB_TERMINAL"
	CodePCRevoked           = "PC_REVOKED"
	CodeLeaseActive         = "LEASE_ACTIVE"
	CodeValidation          = "VALIDATION_ERROR"
	CodeNotFound            = "NOT_FOUND"
	CodePCUnavailable       = "PC_UNAVAILABLE"
	CodeSyncConflict        = "SYNC_CONFLICT"
	CodeOfflineRevConflict  = "OFFLINE_REVISION_CONFLICT"
	CodeInvalidToken        = "INVALID_TOKEN"
	CodeInternal            = "INTERNAL_ERROR"
	CodeIdempotencyConflict = "IDEMPOTENCY_CONFLICT"
	CodeAttemptActive       = "ATTEMPT_ACTIVE"
)

type Error struct {
	Code       string         `json:"code"`
	Message    string         `json:"message"`
	Details    map[string]any `json:"details,omitempty"`
	HTTPStatus int            `json:"-"`
	Cause      error          `json:"-"`
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return e.Code + ": " + e.Message + ": " + e.Cause.Error()
	}
	return e.Code + ": " + e.Message
}

func (e *Error) Unwrap() error { return e.Cause }

func New(code, message string, details map[string]any) *Error {
	return &Error{Code: code, Message: message, Details: details}
}

func WithStatus(code, message string, status int, details map[string]any) *Error {
	e := New(code, message, details)
	e.HTTPStatus = status
	return e
}

// As extracts an *Error from err.
func As(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

// Status maps a code to an HTTP status.
func Status(err error) (int, string, string, map[string]any) {
	if e, ok := As(err); ok {
		status := e.HTTPStatus
		if status == 0 {
			status = defaultStatus(e.Code)
		}
		return status, e.Code, e.Message, e.Details
	}
	return http.StatusInternalServerError, CodeInternal, "внутренняя ошибка сервера", nil
}

func defaultStatus(code string) int {
	switch code {
	case CodeUnauthorized, CodeInvalidToken:
		return http.StatusUnauthorized
	case CodeForbidden, CodeUserPending, CodeUserBlocked, CodePCRevoked:
		return http.StatusForbidden
	case CodeNotFound:
		return http.StatusNotFound
	case CodeFileTooLarge:
		return http.StatusRequestEntityTooLarge
	case CodeUnsupportedFile, CodePDFPassword:
		return http.StatusUnprocessableEntity
	case CodeRevisionConflict, CodeControlTransferred, CodeLeaseActive, CodeOfflineRevConflict, CodeSyncConflict, CodeIdempotencyConflict:
		return http.StatusConflict
	case CodeJobExpired:
		return http.StatusGone
	case CodeJobTerminal, CodePrinterUnavailable, CodeCapabilitiesStale, CodePCUnavailable, CodeAttemptActive:
		return http.StatusConflict
	case CodeValidation:
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}
