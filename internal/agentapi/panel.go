package agentapi

import (
	"context"
	"net/http"
	"regexp"
)

// Requests, responses and client calls added for the admin panel: role
// changes, session revocation, TOTP enrolment/reset and marking
// notifications read. Every one is a mutation and is audited by the agent.

// MaxMarkReadIDs bounds MarkReadRequest.IDs.
const MaxMarkReadIDs = 500

// totpSecretRe is an RFC 4648 base32 secret without padding (80..320 bits).
var totpSecretRe = regexp.MustCompile(`^[A-Z2-7]{16,64}$`)

// ValidTOTPSecret reports whether s is an acceptable base32 TOTP secret.
func ValidTOTPSecret(s string) bool { return totpSecretRe.MatchString(s) }

// ValidRole reports whether s is one of the three panel roles.
func ValidRole(s string) bool { return validRole(s) }

// SetRoleRequest is the body of POST /v1/users/{name}/role. Changing a role
// revokes the user's sessions.
type SetRoleRequest struct {
	Role string `json:"role"`
}

func (r SetRoleRequest) validate() error {
	if !validRole(r.Role) {
		return badf("invalid role %q", r.Role)
	}
	return nil
}

// RevokeSessionsResponse answers POST /v1/users/{name}/sessions/revoke and
// POST /v1/users/{name}/role.
type RevokeSessionsResponse struct {
	SessionsRevoked int64 `json:"sessions_revoked"`
}

// EnrollTOTPRequest is the body of POST /v1/users/{name}/totp: the secret the
// panel generated and a current code proving the user's authenticator has it.
// Enrolment is refused when the user already has a secret.
//
// Nonce is LoginResponse.EnrollmentNonce of the login that started the
// enrolment. The agent accepts it once and invalidates it when the user's
// password, role, sessions or TOTP are changed in between, so a pending
// enrolment cannot outlive a password reset or a session revocation.
type EnrollTOTPRequest struct {
	Secret string `json:"secret"`
	Code   string `json:"code"`
	Nonce  string `json:"nonce,omitempty"`
}

func (r EnrollTOTPRequest) validate() error {
	switch {
	case !ValidTOTPSecret(r.Secret):
		return badf("invalid totp secret (base32, 16..64 characters)")
	case !totpRe.MatchString(r.Code):
		return badf("invalid totp code")
	case r.Nonce != "" && !csrfRe.MatchString(r.Nonce):
		return badf("invalid enrolment nonce")
	}
	return nil
}

// MarkReadRequest is the body of POST /v1/notifications/read: either a list
// of ids or All (every unread notification).
type MarkReadRequest struct {
	IDs []int64 `json:"ids,omitempty"`
	All bool    `json:"all,omitempty"`
}

func (r MarkReadRequest) validate() error {
	switch {
	case r.All && len(r.IDs) > 0:
		return badf("ids and all are exclusive")
	case !r.All && len(r.IDs) == 0:
		return badf("no notification ids")
	case len(r.IDs) > MaxMarkReadIDs:
		return badf("at most %d ids", MaxMarkReadIDs)
	}
	for _, id := range r.IDs {
		if id <= 0 {
			return badf("invalid notification id %d", id)
		}
	}
	return nil
}

// MarkReadResponse answers POST /v1/notifications/read.
type MarkReadResponse struct {
	Marked int64 `json:"marked"`
}

// ---- client ----

// SetRole changes a user's role (and revokes the user's sessions).
func (c *Client) SetRole(ctx context.Context, caller Caller, name string, req SetRoleRequest) (RevokeSessionsResponse, error) {
	var out RevokeSessionsResponse
	if err := checkParam(ValidUserName(name), "user name"); err != nil {
		return out, err
	}
	err := c.do(ctx, http.MethodPost, "/v1/users/"+esc(name)+"/role", caller, req, &out)
	return out, err
}

// RevokeSessions deletes every session of a user.
func (c *Client) RevokeSessions(ctx context.Context, caller Caller, name string) (RevokeSessionsResponse, error) {
	var out RevokeSessionsResponse
	if err := checkParam(ValidUserName(name), "user name"); err != nil {
		return out, err
	}
	err := c.do(ctx, http.MethodPost, "/v1/users/"+esc(name)+"/sessions/revoke", caller, nil, &out)
	return out, err
}

// EnrollTOTP stores a verified TOTP secret for a user without one.
func (c *Client) EnrollTOTP(ctx context.Context, caller Caller, name string, req EnrollTOTPRequest) error {
	if err := checkParam(ValidUserName(name), "user name"); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, "/v1/users/"+esc(name)+"/totp", caller, req, nil)
}

// ResetTOTP removes a user's TOTP secret and revokes the user's sessions; an
// admin must enrol again at the next login.
func (c *Client) ResetTOTP(ctx context.Context, caller Caller, name string) error {
	if err := checkParam(ValidUserName(name), "user name"); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, "/v1/users/"+esc(name)+"/totp/reset", caller, nil, nil)
}

// MarkNotificationsRead marks notifications read.
func (c *Client) MarkNotificationsRead(ctx context.Context, caller Caller, req MarkReadRequest) (MarkReadResponse, error) {
	var out MarkReadResponse
	err := c.do(ctx, http.MethodPost, "/v1/notifications/read", caller, req, &out)
	return out, err
}

// ---- server ----

// panelRoutes registers the panel endpoints on route.
func panelRoutes(b Backend, route func(pattern, method string, h handlerFunc)) {
	userName := func(r *http.Request) (string, error) {
		name := r.PathValue("name")
		if !ValidUserName(name) {
			return "", badf("invalid user name")
		}
		return name, nil
	}
	route("/v1/users/{name}/role", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		name, err := userName(r)
		if err != nil {
			return nil, err
		}
		var req SetRoleRequest
		if err := decodeBody(w, r, &req); err != nil {
			return nil, err
		}
		if err := req.validate(); err != nil {
			return nil, err
		}
		return b.SetRole(r.Context(), c, name, req)
	})
	route("/v1/users/{name}/sessions/revoke", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		name, err := userName(r)
		if err != nil {
			return nil, err
		}
		if err := decodeOptionalEmpty(w, r); err != nil {
			return nil, err
		}
		return b.RevokeSessions(r.Context(), c, name)
	})
	route("/v1/users/{name}/totp", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		name, err := userName(r)
		if err != nil {
			return nil, err
		}
		var req EnrollTOTPRequest
		if err := decodeBody(w, r, &req); err != nil {
			return nil, err
		}
		if err := req.validate(); err != nil {
			return nil, err
		}
		return ok{}, b.EnrollTOTP(r.Context(), c, name, req)
	})
	route("/v1/users/{name}/totp/reset", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		name, err := userName(r)
		if err != nil {
			return nil, err
		}
		if err := decodeOptionalEmpty(w, r); err != nil {
			return nil, err
		}
		return ok{}, b.ResetTOTP(r.Context(), c, name)
	})
	route("/v1/notifications/read", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		var req MarkReadRequest
		if err := decodeBody(w, r, &req); err != nil {
			return nil, err
		}
		if err := req.validate(); err != nil {
			return nil, err
		}
		return b.MarkNotificationsRead(r.Context(), c, req)
	})
}
