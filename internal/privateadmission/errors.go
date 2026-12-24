package privateadmission

import (
	"fmt"
	"net/http"
)

// Closed error codes from the canonical private bootstrap v1 contract
// (Mesh Doc 577f22cf and 0111f020).
const (
	CodeInvalidAdmission            = "invalid_admission"
	CodeUnauthenticated             = "unauthenticated"
	CodeActorNotAllowed             = "actor_not_allowed"
	CodeAdmissionNotFound           = "admission_not_found"
	CodePinMismatch                 = "pin_mismatch"
	CodeRevisionConflict            = "revision_conflict"
	CodeIdempotencyConflict         = "idempotency_conflict"
	CodeAdmissionConsumed           = "admission_consumed"
	CodeReportMismatch              = "report_mismatch"
	CodeRollbackAnchorMissing       = "rollback_anchor_missing"
	CodeOperationInProgress         = "operation_in_progress"
	CodeInstallAuthorizationMissing = "install_authorization_missing"
	CodeAdmissionRevoked            = "admission_revoked"
	CodePreflightExpired            = "preflight_expired"
	CodeRecoveryRequired            = "recovery_required"
	CodeAdmissionUnavailable        = "admission_unavailable"
)

// Error is a closed-envelope protocol refusal.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("[%d %s] %s", e.Status, e.Code, e.Message)
}

func NewError(status int, code, msg string) *Error {
	return &Error{Status: status, Code: code, Message: msg}
}

func Invalid(format string, args ...any) *Error {
	return &Error{Status: http.StatusBadRequest, Code: CodeInvalidAdmission, Message: fmt.Sprintf(format, args...)}
}

func Unauthenticated(msg string) *Error {
	return &Error{Status: http.StatusUnauthorized, Code: CodeUnauthenticated, Message: msg}
}

func ActorNotAllowed(msg string) *Error {
	return &Error{Status: http.StatusForbidden, Code: CodeActorNotAllowed, Message: msg}
}

func NotFound(msg string) *Error {
	return &Error{Status: http.StatusNotFound, Code: CodeAdmissionNotFound, Message: msg}
}

func PinMismatch(format string, args ...any) *Error {
	return &Error{Status: http.StatusConflict, Code: CodePinMismatch, Message: fmt.Sprintf(format, args...)}
}

func RevisionConflict(format string, args ...any) *Error {
	return &Error{Status: http.StatusConflict, Code: CodeRevisionConflict, Message: fmt.Sprintf(format, args...)}
}

func IdempotencyConflict(msg string) *Error {
	return &Error{Status: http.StatusConflict, Code: CodeIdempotencyConflict, Message: msg}
}

func AdmissionConsumed(msg string) *Error {
	return &Error{Status: http.StatusConflict, Code: CodeAdmissionConsumed, Message: msg}
}

func ReportMismatch(format string, args ...any) *Error {
	return &Error{Status: http.StatusConflict, Code: CodeReportMismatch, Message: fmt.Sprintf(format, args...)}
}

func RollbackAnchorMissing(msg string) *Error {
	return &Error{Status: http.StatusConflict, Code: CodeRollbackAnchorMissing, Message: msg}
}

func OperationInProgress(msg string) *Error {
	return &Error{Status: http.StatusConflict, Code: CodeOperationInProgress, Message: msg}
}

func InstallAuthMissing(msg string) *Error {
	return &Error{Status: http.StatusConflict, Code: CodeInstallAuthorizationMissing, Message: msg}
}

func AdmissionRevoked(msg string) *Error {
	return &Error{Status: http.StatusGone, Code: CodeAdmissionRevoked, Message: msg}
}

func PreflightExpired(msg string) *Error {
	return &Error{Status: http.StatusPreconditionFailed, Code: CodePreflightExpired, Message: msg}
}

func RecoveryRequired(msg string) *Error {
	return &Error{Status: http.StatusPreconditionFailed, Code: CodeRecoveryRequired, Message: msg}
}

func Unavailable(msg string) *Error {
	return &Error{Status: http.StatusServiceUnavailable, Code: CodeAdmissionUnavailable, Message: msg}
}
