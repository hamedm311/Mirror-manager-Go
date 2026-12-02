package store

import (
	"context"
	"database/sql"
	"fmt"
)

// Roles, lowest to highest privilege.
const (
	RoleViewer   = "viewer"
	RoleOperator = "operator"
	RoleAdmin    = "admin"
)

// User is a panel account.
type User struct {
	ID                int64
	Name              string
	Role              string
	PasswordHash      string // argon2id PHC string
	TOTPSecret        string // base32; empty = not enrolled
	Active            bool
	FailedLogins      int
	LockedUntil       int64
	PasswordChangedAt int64
	CreatedAt         int64
}

const userCols = `id, name, role, password_hash, totp_secret, active, failed_logins, locked_until, password_changed_at, created_at`

func scanUser(sc rowScanner) (User, error) {
	var (
		u      User
		active int
	)
	if err := sc.Scan(&u.ID, &u.Name, &u.Role, &u.PasswordHash, &u.TOTPSecret, &active, &u.FailedLogins,
		&u.LockedUntil, &u.PasswordChangedAt, &u.CreatedAt); err != nil {
		return User{}, err
	}
	u.Active = active != 0
	return u, nil
}

// CreateUser inserts an active user; a duplicate name yields ErrExists.
// PasswordChangedAt and CreatedAt default to now when zero.
func (s *Store) CreateUser(ctx context.Context, u User, now int64) (int64, error) {
	if u.PasswordChangedAt == 0 {
		u.PasswordChangedAt = now
	}
	if u.CreatedAt == 0 {
		u.CreatedAt = now
	}
	res, err := s.exec(ctx, `INSERT INTO users (name, role, password_hash, totp_secret, active, password_changed_at, created_at)
		VALUES (?,?,?,?,1,?,?)`, u.Name, u.Role, u.PasswordHash, u.TOTPSecret, u.PasswordChangedAt, u.CreatedAt)
	if err != nil {
		if isUnique(err) {
			return 0, fmt.Errorf("store: create user %q: %w", u.Name, ErrExists)
		}
		return 0, fmt.Errorf("store: create user %q: %w", u.Name, err)
	}
	return res.LastInsertId()
}

// GetUserByName returns a user by login name.
func (s *Store) GetUserByName(ctx context.Context, name string) (User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE name=?`, name))
	if err != nil {
		return User{}, errNoRows("user "+name, err)
	}
	return u, nil
}

// GetUser returns a user by id.
func (s *Store) GetUser(ctx context.Context, id int64) (User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id=?`, id))
	if err != nil {
		return User{}, errNoRows(fmt.Sprintf("user %d", id), err)
	}
	return u, nil
}

// ListUsers returns all users ordered by name.
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list users: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// UpdatePassword sets a new password hash, resets failed logins and the
// lockout, and revokes all of the user's sessions in the same transaction.
func (s *Store) UpdatePassword(ctx context.Context, userID int64, hash string, now int64) error {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE users SET password_hash=?, password_changed_at=?, failed_logins=0,
			locked_until=0 WHERE id=?`, hash, now, userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=?`, userID)
		return err
	})
	if err != nil {
		return fmt.Errorf("store: update password of user %d: %w", userID, err)
	}
	return nil
}

// SetTOTPSecret sets (or clears with "") the user's TOTP secret.
func (s *Store) SetTOTPSecret(ctx context.Context, userID int64, secret string) error {
	return s.execOne(ctx, fmt.Sprintf("set totp of user %d", userID), `UPDATE users SET totp_secret=? WHERE id=?`, secret, userID)
}

// SetRole changes a user's role.
func (s *Store) SetRole(ctx context.Context, userID int64, role string) error {
	return s.execOne(ctx, fmt.Sprintf("set role of user %d", userID), `UPDATE users SET role=? WHERE id=?`, role, userID)
}

// SetActive enables or disables a user; disabling revokes their sessions.
func (s *Store) SetActive(ctx context.Context, userID int64, active bool) error {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE users SET active=? WHERE id=?`, boolInt(active), userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if !active {
			_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=?`, userID)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("store: set active of user %d: %w", userID, err)
	}
	return nil
}

// RecordLoginFailure increments the user's failed login counter and, once it
// reaches maxFailures (>0), locks the account until lockUntil. It returns the
// new failure count.
func (s *Store) RecordLoginFailure(ctx context.Context, userID int64, maxFailures int, lockUntil int64) (int, error) {
	var n int
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `UPDATE users SET failed_logins=failed_logins+1 WHERE id=? RETURNING failed_logins`,
			userID).Scan(&n); err != nil {
			return err
		}
		if maxFailures > 0 && n >= maxFailures {
			_, err := tx.ExecContext(ctx, `UPDATE users SET locked_until=? WHERE id=?`, lockUntil, userID)
			return err
		}
		return nil
	})
	if err != nil {
		return 0, errNoRows(fmt.Sprintf("record login failure of user %d", userID), err)
	}
	return n, nil
}

// ResetLoginFailures clears the failure counter and lockout after a good login.
func (s *Store) ResetLoginFailures(ctx context.Context, userID int64) error {
	return s.execOne(ctx, fmt.Sprintf("reset login failures of user %d", userID),
		`UPDATE users SET failed_logins=0, locked_until=0 WHERE id=?`, userID)
}

// DeleteUser removes a user (sessions cascade).
func (s *Store) DeleteUser(ctx context.Context, userID int64) error {
	return s.execOne(ctx, fmt.Sprintf("delete user %d", userID), `DELETE FROM users WHERE id=?`, userID)
}

// Session is a server-side login session; the cookie carries the token, the DB
// only its sha256 (TokenHash).
type Session struct {
	TokenHash  string
	UserID     int64
	CSRF       string
	CreatedAt  int64
	LastSeenAt int64
	ExpiresAt  int64 // absolute expiry
	IP         string
	UserAgent  string
}

const sessionCols = `token_hash, user_id, csrf, created_at, last_seen_at, expires_at, ip, user_agent`

func scanSession(sc rowScanner) (Session, error) {
	var x Session
	err := sc.Scan(&x.TokenHash, &x.UserID, &x.CSRF, &x.CreatedAt, &x.LastSeenAt, &x.ExpiresAt, &x.IP, &x.UserAgent)
	return x, err
}

// CreateSession stores a session.
func (s *Store) CreateSession(ctx context.Context, x Session) error {
	_, err := s.exec(ctx, `INSERT INTO sessions (`+sessionCols+`) VALUES (?,?,?,?,?,?,?,?)`,
		x.TokenHash, x.UserID, x.CSRF, x.CreatedAt, x.LastSeenAt, x.ExpiresAt, x.IP, x.UserAgent)
	if err != nil {
		if isUnique(err) {
			return fmt.Errorf("store: create session: %w", ErrExists)
		}
		return fmt.Errorf("store: create session: %w", err)
	}
	return nil
}

// GetSession returns a session by token hash together with its user. It does
// not check expiry; callers compare ExpiresAt/LastSeenAt with their timeouts.
func (s *Store) GetSession(ctx context.Context, tokenHash string) (Session, User, error) {
	row := s.db.QueryRowContext(ctx, `SELECT s.token_hash, s.user_id, s.csrf, s.created_at, s.last_seen_at,
		s.expires_at, s.ip, s.user_agent, u.id, u.name, u.role, u.password_hash, u.totp_secret, u.active,
		u.failed_logins, u.locked_until, u.password_changed_at, u.created_at
		FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token_hash=?`, tokenHash)
	var (
		x      Session
		u      User
		active int
	)
	err := row.Scan(&x.TokenHash, &x.UserID, &x.CSRF, &x.CreatedAt, &x.LastSeenAt, &x.ExpiresAt, &x.IP, &x.UserAgent,
		&u.ID, &u.Name, &u.Role, &u.PasswordHash, &u.TOTPSecret, &active, &u.FailedLogins, &u.LockedUntil,
		&u.PasswordChangedAt, &u.CreatedAt)
	if err != nil {
		return Session{}, User{}, errNoRows("get session", err)
	}
	u.Active = active != 0
	return x, u, nil
}

// TouchSession updates last_seen_at.
func (s *Store) TouchSession(ctx context.Context, tokenHash string, now int64) error {
	return s.execOne(ctx, "touch session", `UPDATE sessions SET last_seen_at=? WHERE token_hash=?`, now, tokenHash)
}

// DeleteSession removes one session (logout).
func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	return s.execOne(ctx, "delete session", `DELETE FROM sessions WHERE token_hash=?`, tokenHash)
}

// DeleteUserSessions removes all sessions of a user and returns how many.
func (s *Store) DeleteUserSessions(ctx context.Context, userID int64) (int64, error) {
	res, err := s.exec(ctx, `DELETE FROM sessions WHERE user_id=?`, userID)
	if err != nil {
		return 0, fmt.Errorf("store: delete sessions of user %d: %w", userID, err)
	}
	return res.RowsAffected()
}

// ListUserSessions returns a user's sessions, newest first.
func (s *Store) ListUserSessions(ctx context.Context, userID int64) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+sessionCols+` FROM sessions WHERE user_id=? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: list sessions of user %d: %w", userID, err)
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		x, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list sessions of user %d: %w", userID, err)
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// ExpireSessions deletes sessions past their absolute expiry or idle longer
// than idle seconds (idle <= 0 disables the idle rule). Returns rows removed.
func (s *Store) ExpireSessions(ctx context.Context, now, idle int64) (int64, error) {
	q, args := `DELETE FROM sessions WHERE expires_at<=?`, []any{now}
	if idle > 0 {
		q += ` OR last_seen_at<=?`
		args = append(args, now-idle)
	}
	res, err := s.exec(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("store: expire sessions: %w", err)
	}
	return res.RowsAffected()
}

// RecordLoginAttempt stores one failed login attempt from ip.
func (s *Store) RecordLoginAttempt(ctx context.Context, ip string, ts int64) error {
	if _, err := s.exec(ctx, `INSERT INTO login_attempts (ip, ts) VALUES (?,?)`, ip, ts); err != nil {
		return fmt.Errorf("store: record login attempt: %w", err)
	}
	return nil
}

// CountLoginAttempts counts attempts from ip with ts >= since.
func (s *Store) CountLoginAttempts(ctx context.Context, ip string, since int64) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM login_attempts WHERE ip=? AND ts>=?`, ip, since).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count login attempts: %w", err)
	}
	return n, nil
}

// ClearLoginAttempts removes the attempts of ip (after a successful login).
func (s *Store) ClearLoginAttempts(ctx context.Context, ip string) error {
	if _, err := s.exec(ctx, `DELETE FROM login_attempts WHERE ip=?`, ip); err != nil {
		return fmt.Errorf("store: clear login attempts: %w", err)
	}
	return nil
}

// TakeLoginAttempt atomically counts the attempts of ip with ts >= since and,
// when fewer than max, records a new attempt at ts. Both steps run in one
// IMMEDIATE transaction, so concurrent logins from one ip cannot all pass
// the limit. It returns the new attempt's id (for DeleteLoginAttempt after a
// successful login) and ok=false, recording nothing, when the limit is
// reached.
func (s *Store) TakeLoginAttempt(ctx context.Context, ip string, since, ts int64, max int) (id int64, ok bool, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM login_attempts WHERE ip=? AND ts>=?`, ip, since).Scan(&n); err != nil {
			return err
		}
		if n >= max {
			return nil
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO login_attempts (ip, ts) VALUES (?,?)`, ip, ts)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		ok = true
		return nil
	})
	if err != nil {
		return 0, false, fmt.Errorf("store: take login attempt: %w", err)
	}
	return id, ok, nil
}

// DeleteLoginAttempt removes one attempt recorded by TakeLoginAttempt (no
// error if it is already gone).
func (s *Store) DeleteLoginAttempt(ctx context.Context, id int64) error {
	if _, err := s.exec(ctx, `DELETE FROM login_attempts WHERE rowid=?`, id); err != nil {
		return fmt.Errorf("store: delete login attempt: %w", err)
	}
	return nil
}
