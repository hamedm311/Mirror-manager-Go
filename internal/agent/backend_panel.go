package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// Backend methods used by the admin panel (users page, TOTP enrolment,
// notifications page). Each one is audited.

func (a *backend) userByName(ctx context.Context, name string) (store.User, error) {
	u, err := a.store.GetUserByName(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return store.User{}, agentapi.Errorf(agentapi.CodeNotFound, "unknown user %q", name)
	}
	return u, err
}

// TOTP enrolment tickets. ValidateLogin issues one (for an admin without a
// secret); EnrollTOTP consumes it; every change of the user's credential
// state (password, role, sessions, TOTP reset) drops it, so an enrolment
// started before a password reset or revocation cannot finish afterwards.
const enrollTicketTTL = 10 * time.Minute

func enrollKey(uid int64) string { return "totp.enroll." + strconv.FormatInt(uid, 10) }

func nonceHash(n string) string {
	h := sha256.Sum256([]byte(n))
	return hex.EncodeToString(h[:])
}

// issueEnrollTicket stores a new ticket for uid (replacing an older one) and
// returns its nonce.
func (a *backend) issueEnrollTicket(ctx context.Context, uid int64) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("enrolment nonce: %w", err)
	}
	nonce := base64.RawURLEncoding.EncodeToString(b)
	exp := a.now().Add(enrollTicketTTL).Unix()
	if err := a.store.KVSet(ctx, enrollKey(uid), nonceHash(nonce)+":"+strconv.FormatInt(exp, 10)); err != nil {
		return "", err
	}
	return nonce, nil
}

// checkEnrollTicket reports whether nonce is the live ticket of uid.
func (a *backend) checkEnrollTicket(ctx context.Context, uid int64, nonce string) (bool, error) {
	if nonce == "" {
		return false, nil
	}
	v, ok, err := a.store.KVGet(ctx, enrollKey(uid))
	if err != nil || !ok {
		return false, err
	}
	h, expS, found := strings.Cut(v, ":")
	exp, perr := strconv.ParseInt(expS, 10, 64)
	if !found || perr != nil || a.now().Unix() > exp {
		return false, nil
	}
	return subtle.ConstantTimeCompare([]byte(h), []byte(nonceHash(nonce))) == 1, nil
}

// dropEnrollTicket invalidates a pending enrolment of uid.
func (a *backend) dropEnrollTicket(ctx context.Context, uid int64) {
	if err := a.store.KVDelete(ctx, enrollKey(uid)); err != nil {
		a.log.Error("drop totp enrolment ticket", "uid", uid, "err", err)
	}
}

// SetRole implements agentapi.Backend. The user's sessions are revoked so the
// new role (and, for admin, the TOTP requirement) applies from the next
// login. Demoting the last active admin is refused.
func (a *backend) SetRole(ctx context.Context, c agentapi.Caller, name string, req agentapi.SetRoleRequest) (agentapi.RevokeSessionsResponse, error) {
	u, err := a.userByName(ctx, name)
	if err != nil {
		return agentapi.RevokeSessionsResponse{}, err
	}
	if u.Role == store.RoleAdmin && req.Role != store.RoleAdmin && u.Active {
		users, err := a.store.ListUsers(ctx)
		if err != nil {
			return agentapi.RevokeSessionsResponse{}, err
		}
		admins := 0
		for _, x := range users {
			if x.Role == store.RoleAdmin && x.Active {
				admins++
			}
		}
		if admins <= 1 {
			return agentapi.RevokeSessionsResponse{}, agentapi.Errorf(agentapi.CodeConflict, "cannot demote the last admin")
		}
	}
	if err := a.store.SetRole(ctx, u.ID, req.Role); err != nil {
		return agentapi.RevokeSessionsResponse{}, err
	}
	a.dropEnrollTicket(ctx, u.ID)
	n, err := a.store.DeleteUserSessions(ctx, u.ID)
	if err != nil {
		return agentapi.RevokeSessionsResponse{}, err
	}
	a.audit(ctx, c, "user.role", name, fmt.Sprintf("%s -> %s; sessions revoked: %d", u.Role, req.Role, n))
	return agentapi.RevokeSessionsResponse{SessionsRevoked: n}, nil
}

// RevokeSessions implements agentapi.Backend.
func (a *backend) RevokeSessions(ctx context.Context, c agentapi.Caller, name string) (agentapi.RevokeSessionsResponse, error) {
	u, err := a.userByName(ctx, name)
	if err != nil {
		return agentapi.RevokeSessionsResponse{}, err
	}
	a.dropEnrollTicket(ctx, u.ID)
	n, err := a.store.DeleteUserSessions(ctx, u.ID)
	if err != nil {
		return agentapi.RevokeSessionsResponse{}, err
	}
	a.audit(ctx, c, "user.sessions_revoke", name, fmt.Sprintf("sessions revoked: %d", n))
	return agentapi.RevokeSessionsResponse{SessionsRevoked: n}, nil
}

// EnrollTOTP implements agentapi.Backend. The code must be valid for the new
// secret; its time step is recorded so the same code cannot also be used to
// log in.
func (a *backend) EnrollTOTP(ctx context.Context, c agentapi.Caller, name string, req agentapi.EnrollTOTPRequest) error {
	u, err := a.userByName(ctx, name)
	if err != nil {
		return err
	}
	if !u.Active {
		return agentapi.Errorf(agentapi.CodeNotFound, "unknown user %q", name)
	}
	if u.TOTPSecret != "" {
		return agentapi.Errorf(agentapi.CodeConflict, "user %q already has TOTP enrolled", name)
	}
	if ok, err := a.checkEnrollTicket(ctx, u.ID, req.Nonce); err != nil {
		return err
	} else if !ok {
		a.audit(ctx, c, "user.totp_enroll_failed", name, "enrolment ticket invalid or revoked")
		return agentapi.Errorf(agentapi.CodeConflict, "enrolment ticket of %q is no longer valid; log in again", name)
	}
	step, ok := CheckTOTP(req.Secret, req.Code, a.now())
	if !ok {
		a.audit(ctx, c, "user.totp_enroll_failed", name, "bad code")
		return agentapi.Errorf(agentapi.CodeInvalidCredentials, "invalid totp code")
	}
	if err := a.store.SetTOTPSecret(ctx, u.ID, req.Secret); err != nil {
		return err
	}
	a.dropEnrollTicket(ctx, u.ID) // single use
	if _, err := a.store.KVAdvanceInt(ctx, "totp.last_step."+strconv.FormatInt(u.ID, 10), step); err != nil {
		a.log.Error("totp enrol: record step", "user", name, "err", err)
	}
	a.audit(ctx, c, "user.totp_enroll", name, "")
	return nil
}

// ResetTOTP implements agentapi.Backend.
func (a *backend) ResetTOTP(ctx context.Context, c agentapi.Caller, name string) error {
	u, err := a.userByName(ctx, name)
	if err != nil {
		return err
	}
	if err := a.store.SetTOTPSecret(ctx, u.ID, ""); err != nil {
		return err
	}
	a.dropEnrollTicket(ctx, u.ID)
	n, err := a.store.DeleteUserSessions(ctx, u.ID)
	if err != nil {
		return err
	}
	a.audit(ctx, c, "user.totp_reset", name, fmt.Sprintf("sessions revoked: %d", n))
	return nil
}

// MarkNotificationsRead implements agentapi.Backend.
func (a *backend) MarkNotificationsRead(ctx context.Context, c agentapi.Caller, req agentapi.MarkReadRequest) (agentapi.MarkReadResponse, error) {
	var (
		n   int64
		err error
	)
	if req.All {
		n, err = a.store.MarkRead(ctx)
	} else {
		n, err = a.store.MarkRead(ctx, req.IDs...)
	}
	if err != nil {
		return agentapi.MarkReadResponse{}, err
	}
	detail := "all"
	if !req.All {
		detail = fmt.Sprintf("%d ids", len(req.IDs))
	}
	a.audit(ctx, c, "notifications.read", "", fmt.Sprintf("%s; marked %d", detail, n))
	return agentapi.MarkReadResponse{Marked: n}, nil
}
