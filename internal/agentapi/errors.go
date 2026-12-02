package agentapi

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Code is the machine-readable error code of the error envelope.
type Code string

// Error codes. The HTTP status for each is fixed (see Code.HTTPStatus).
const (
	CodeBadRequest         Code = "bad_request"            // malformed request or invalid field
	CodeForbidden          Code = "forbidden"              // caller not allowed
	CodeNotFound           Code = "not_found"              // unknown mirror/user/session/route
	CodeMethodNotAllowed   Code = "method_not_allowed"     // wrong HTTP method for the route
	CodeConflict           Code = "conflict"               // e.g. user already exists
	CodeAlreadyActive      Code = "already_active"         // mirror already has a queued/running run
	CodeInvalid            Code = "invalid"                // semantically rejected (e.g. invalid config on reload)
	CodeInvalidCredentials Code = "invalid_credentials"    // wrong user/password/TOTP
	CodeTOTPRequired       Code = "totp_required"          // password ok, TOTP code missing
	CodeLocked             Code = "locked"                 // account locked out
	CodeRateLimited        Code = "rate_limited"           // too many attempts from this IP
	CodeTooLarge           Code = "too_large"              // body over MaxBodyBytes
	CodeUnsupportedMedia   Code = "unsupported_media_type" // body not application/json
	CodeUnavailable        Code = "unavailable"            // agent busy/shutting down/dependency down
	CodeInternal           Code = "internal"               // anything else; details only in the agent log
)

// HTTPStatus returns the HTTP status used on the wire for c.
func (c Code) HTTPStatus() int {
	switch c {
	case CodeBadRequest:
		return http.StatusBadRequest
	case CodeForbidden:
		return http.StatusForbidden
	case CodeNotFound:
		return http.StatusNotFound
	case CodeMethodNotAllowed:
		return http.StatusMethodNotAllowed
	case CodeConflict, CodeAlreadyActive:
		return http.StatusConflict
	case CodeInvalid:
		return http.StatusUnprocessableEntity
	case CodeInvalidCredentials, CodeTOTPRequired:
		return http.StatusUnauthorized
	case CodeLocked:
		return http.StatusLocked
	case CodeRateLimited:
		return http.StatusTooManyRequests
	case CodeTooLarge:
		return http.StatusRequestEntityTooLarge
	case CodeUnsupportedMedia:
		return http.StatusUnsupportedMediaType
	case CodeUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// Error is an API error. Backends return it (directly, via Errorf, or by
// wrapping one of the Err* sentinels) to choose the code; the client returns
// it for every non-2xx response.
type Error struct {
	Code    Code   `json:"code"`
	Message string `json:"error"`
}

func (e *Error) Error() string {
	if e.Message == "" {
		return "agentapi: " + string(e.Code)
	}
	return fmt.Sprintf("agentapi: %s: %s", e.Code, e.Message)
}

// Is reports whether target is an *Error with the same code and either no
// message (a sentinel) or the same message. It makes
// errors.Is(err, agentapi.ErrNotFound) work on both sides of the socket.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return t.Code == e.Code && (t.Message == "" || t.Message == e.Message)
}

// Errorf builds an *Error with a formatted message.
func Errorf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Sentinels for errors.Is and for wrapping in backends:
//
//	return fmt.Errorf("mirror %q: %w", id, agentapi.ErrNotFound)
var (
	ErrBadRequest         = &Error{Code: CodeBadRequest}
	ErrForbidden          = &Error{Code: CodeForbidden}
	ErrNotFound           = &Error{Code: CodeNotFound}
	ErrConflict           = &Error{Code: CodeConflict}
	ErrAlreadyActive      = &Error{Code: CodeAlreadyActive}
	ErrInvalid            = &Error{Code: CodeInvalid}
	ErrInvalidCredentials = &Error{Code: CodeInvalidCredentials}
	ErrTOTPRequired       = &Error{Code: CodeTOTPRequired}
	ErrLocked             = &Error{Code: CodeLocked}
	ErrRateLimited        = &Error{Code: CodeRateLimited}
	ErrUnavailable        = &Error{Code: CodeUnavailable}
	ErrInternal           = &Error{Code: CodeInternal}
)

// toAPIError converts a backend error to what goes on the wire and reports
// whether it is internal (and so must be logged, not shown).
func toAPIError(err error) (*Error, bool) {
	var ae *Error
	if !errors.As(err, &ae) || ae.Code == CodeInternal || ae.Code == "" {
		return &Error{Code: CodeInternal, Message: "internal error"}, true
	}
	msg := ae.Message
	if msg == "" {
		// A wrapped sentinel: the wrapping text is the useful message.
		msg = strings.TrimSuffix(err.Error(), ": "+ae.Error())
		if msg == ae.Error() {
			msg = string(ae.Code)
		}
	}
	return &Error{Code: ae.Code, Message: msg}, false
}
