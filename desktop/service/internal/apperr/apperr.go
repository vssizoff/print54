// Package apperr defines safe, typed local errors returned over IPC.
package apperr

import "fmt"

const (
	CodeValidation         = "VALIDATION_ERROR"
	CodeNotFound           = "NOT_FOUND"
	CodeNotEnrolled        = "NOT_ENROLLED"
	CodePCUnavailable      = "PC_UNAVAILABLE"
	CodePCRevoked          = "PC_REVOKED"
	CodeSyncConflict       = "SYNC_CONFLICT"
	CodeRevisionConflict   = "REVISION_CONFLICT"
	CodeCapabilitiesStale  = "CAPABILITIES_STALE"
	CodePrinterUnavailable = "PRINTER_UNAVAILABLE"
	CodeJobExpired         = "JOB_EXPIRED"
	CodeJobTerminal        = "JOB_TERMINAL"
	CodeAttemptActive      = "ATTEMPT_ACTIVE"
	CodeOfflineForbidden   = "OFFLINE_OPERATION_NOT_ALLOWED"
	CodeLeaseActive        = "LEASE_ACTIVE"
	CodeConflict           = "SYNC_CONFLICT"
	CodeInternal           = "INTERNAL_ERROR"
)

type Error struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func (e *Error) Error() string {
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

func New(code, msg string) *Error { return &Error{Code: code, Message: msg} }

func WithDetails(code, msg string, details map[string]any) *Error {
	return &Error{Code: code, Message: msg, Details: details}
}

func Validation(format string, args ...any) *Error {
	return New(CodeValidation, fmt.Sprintf(format, args...))
}

func As(err error) (*Error, bool) {
	if err == nil {
		return nil, false
	}
	e, ok := err.(*Error)
	return e, ok
}
