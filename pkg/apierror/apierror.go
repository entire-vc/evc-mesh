package apierror

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// Error represents a structured API error response.
//
// Code is the HTTP status and stays a number: clients already depend on it.
// ErrorCode is the stable machine-readable identifier clients translate by
// (see catalog.go); Message is always English.
type Error struct {
	Code       int               `json:"code"`
	ErrorCode  string            `json:"error_code,omitempty"`
	Message    string            `json:"message"`
	Details    string            `json:"details,omitempty"`
	Validation map[string]string `json:"validation,omitempty"`
	// Context carries machine-readable facts about the refusal (for example
	// who holds a contended resource); clients may ignore it.
	Context map[string]any `json:"context,omitempty"`
}

// MarshalJSON guarantees every response carries a stable error_code: an error
// built directly (without a factory) gets the generic code of its HTTP status.
func (e *Error) MarshalJSON() ([]byte, error) {
	type plain Error
	c := plain(*e)
	if c.ErrorCode == "" {
		c.ErrorCode = codeForStatus(c.Code)
	}
	return json.Marshal(c)
}

func codeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return CodeBadRequest
	case http.StatusUnauthorized:
		return CodeUnauthorized
	case http.StatusPaymentRequired:
		return CodePaymentRequired
	case http.StatusForbidden:
		return CodeForbidden
	case http.StatusNotFound:
		return CodeNotFound
	case http.StatusConflict:
		return CodeConflict
	case http.StatusTooManyRequests:
		return CodeRateLimited
	case http.StatusServiceUnavailable:
		return CodeServiceUnavailable
	}
	return CodeInternalError
}

// Error implements the error interface.
func (e *Error) Error() string {
	if e.Details != "" {
		return fmt.Sprintf("[%d] %s: %s", e.Code, e.Message, e.Details)
	}
	return fmt.Sprintf("[%d] %s", e.Code, e.Message)
}

// StatusCode returns the HTTP status code for this error.
func (e *Error) StatusCode() int {
	return e.Code
}

// --- Factory functions for common errors ---

// BadRequest creates a 400 error.
func BadRequest(message string) *Error {
	return &Error{Code: http.StatusBadRequest, ErrorCode: CodeBadRequest, Message: message}
}

// BadRequestWithDetails creates a 400 error with details.
func BadRequestWithDetails(message, details string) *Error {
	return &Error{Code: http.StatusBadRequest, ErrorCode: CodeBadRequest, Message: message, Details: details}
}

// ValidationError creates a 400 error with field-level validation details.
func ValidationError(fields map[string]string) *Error {
	return &Error{
		Code:       http.StatusBadRequest,
		ErrorCode:  CodeValidationFailed,
		Message:    "Validation failed",
		Validation: fields,
	}
}

// Unauthorized creates a 401 error.
func Unauthorized(message string) *Error {
	if message == "" {
		message = "Unauthorized"
	}
	return &Error{Code: http.StatusUnauthorized, ErrorCode: CodeUnauthorized, Message: message}
}

// Forbidden creates a 403 error.
func Forbidden(message string) *Error {
	if message == "" {
		message = "Forbidden"
	}
	return &Error{Code: http.StatusForbidden, ErrorCode: CodeForbidden, Message: message}
}

// ForbiddenWithDetails creates a 403 error with details.
func ForbiddenWithDetails(message, details string) *Error {
	return &Error{Code: http.StatusForbidden, ErrorCode: CodeForbidden, Message: message, Details: details}
}

// PaymentRequired creates a 402 error.
func PaymentRequired(message string) *Error {
	if message == "" {
		message = "Payment required"
	}
	return &Error{Code: http.StatusPaymentRequired, ErrorCode: CodePaymentRequired, Message: message}
}

// QuotaExceeded creates a 402 error with structured quota context.
func QuotaExceeded(resource string, current, limit int64, planID, upgradeURL string) *Error {
	return &Error{
		Code:      http.StatusPaymentRequired,
		ErrorCode: CodeQuotaExceeded,
		Message:   fmt.Sprintf("quota exceeded for %s (%d/%d)", resource, current, limit),
		Context: map[string]any{
			"resource":    resource,
			"current":     current,
			"limit":       limit,
			"plan_id":     planID,
			"upgrade_url": upgradeURL,
		},
	}
}

// WorkspaceCreationDisabled creates a 403 error when self-service workspace creation is disabled.
func WorkspaceCreationDisabled() *Error {
	return &Error{
		Code:      http.StatusForbidden,
		ErrorCode: CodeWorkspaceCreationDisabled,
		Message:   "workspace creation is disabled on this instance",
	}
}

// WorkspaceDeletionDisabled creates a 403 error when self-service workspace deletion is disabled.
func WorkspaceDeletionDisabled() *Error {
	return &Error{
		Code:      http.StatusForbidden,
		ErrorCode: CodeWorkspaceDeletionDisabled,
		Message:   "workspace deletion is disabled on this instance",
	}
}

// WorkspaceReadOnly creates a 403 error when a workspace is in read-only mode.
func WorkspaceReadOnly(reason string) *Error {
	var ctx map[string]any
	if reason != "" {
		ctx = map[string]any{"reason": reason}
	}
	return &Error{
		Code:      http.StatusForbidden,
		ErrorCode: CodeWorkspaceReadOnly,
		Message:   "workspace is in read-only mode",
		Context:   ctx,
	}
}

// NotFound creates a 404 error.
func NotFound(resource string) *Error {
	return &Error{
		Code:      http.StatusNotFound,
		ErrorCode: CodeNotFound,
		Message:   fmt.Sprintf("%s not found", resource),
	}
}

// NotFoundWithDetails creates a 404 error that also says what to do about it.
// Use it where "not found" is a fork in the flow rather than a dead end.
func NotFoundWithDetails(resource, details string) *Error {
	return &Error{
		Code:      http.StatusNotFound,
		ErrorCode: CodeNotFound,
		Message:   fmt.Sprintf("%s not found", resource),
		Details:   details,
	}
}

// Unprocessable creates a 422 error: the request is well formed but the
// operation is refused for a reason the caller can fix. Details names it.
func Unprocessable(message, details string) *Error {
	return &Error{Code: http.StatusUnprocessableEntity, ErrorCode: CodeBadRequest, Message: message, Details: details}
}

// Conflict creates a 409 error.
func Conflict(message string) *Error {
	return &Error{Code: http.StatusConflict, ErrorCode: CodeConflict, Message: message}
}

// CodeDocumentSlugTaken marks a 409 where a live sibling already holds the
// document's slug. It is not a version race: retrying with another base_version
// cannot help, the slug has to change or the other document has to go.
const CodeDocumentSlugTaken = "document_slug_taken"

// DocumentSlugTaken creates the 409 for a slug already used by a live sibling.
func DocumentSlugTaken() *Error {
	return &Error{
		Code:      http.StatusConflict,
		ErrorCode: CodeDocumentSlugTaken,
		Message: "slug is already taken in the target folder: a live document with this slug exists in this " +
			"location. Rename or delete that document, or choose another slug. This is not a version conflict.",
	}
}

// CodeDocumentShrinkRefused marks a 409 where a whole-body write would cut the
// document to less than half and drop headings it had — what a section written
// back as the whole document looks like. Nothing was written. It is not a
// version race and not a failure: retrying the same write is refused again; an
// intended cut is resent with allow_shrink=true.
const CodeDocumentShrinkRefused = "document_shrink_refused"

// DocumentShrinkRefused creates the 409 for a whole-body write the shrink guard
// stopped. context carries current_bytes, next_bytes and dropped_sections.
func DocumentShrinkRefused(message string, context map[string]any) *Error {
	return &Error{Code: http.StatusConflict, ErrorCode: CodeDocumentShrinkRefused, Message: message, Context: context}
}

// TooManyRequests creates a 429 error.
func TooManyRequests(message string) *Error {
	if message == "" {
		message = "Rate limit exceeded"
	}
	return &Error{Code: http.StatusTooManyRequests, ErrorCode: CodeRateLimited, Message: message}
}

// ServiceUnavailable creates a 503 error.
func ServiceUnavailable(message string) *Error {
	if message == "" {
		message = "Service unavailable"
	}
	return &Error{Code: http.StatusServiceUnavailable, ErrorCode: CodeServiceUnavailable, Message: message}
}

// InternalError creates a 500 error.
func InternalError(message string) *Error {
	if message == "" {
		message = "Internal server error"
	}
	return &Error{Code: http.StatusInternalServerError, ErrorCode: CodeInternalError, Message: message}
}

// Wrap creates an InternalError that wraps an underlying error.
func Wrap(err error) *Error {
	return &Error{
		Code:      http.StatusInternalServerError,
		ErrorCode: CodeInternalError,
		Message:   "Internal server error",
		Details:   err.Error(),
	}
}
