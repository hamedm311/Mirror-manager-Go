package store

import (
	"errors"

	"github.com/ncruces/go-sqlite3"
)

var (
	// ErrNotFound is returned when a single-row lookup finds nothing.
	ErrNotFound = errors.New("store: not found")
	// ErrAlreadyActive is returned by Enqueue when the mirror already has a
	// queued or running run (partial unique index runs_one_active).
	ErrAlreadyActive = errors.New("store: mirror already has an active run")
	// ErrExists is returned when inserting a row whose unique key already exists.
	ErrExists = errors.New("store: already exists")
	// ErrSchemaOutdated is returned by a read-only Open when the database has
	// not yet been migrated to the schema this binary expects.
	ErrSchemaOutdated = errors.New("store: database schema is older than this binary (start the agent to migrate)")
	// ErrSchemaNewer is returned when the database was migrated by a newer binary.
	ErrSchemaNewer = errors.New("store: database schema is newer than this binary")
	// ErrReadOnly is returned by write methods on a read-only Store.
	ErrReadOnly = errors.New("store: opened read-only")
	// ErrInvalidState is returned when a run state transition is not allowed.
	ErrInvalidState = errors.New("store: invalid state transition")
)

// isUnique reports whether err is a UNIQUE or PRIMARY KEY constraint violation.
func isUnique(err error) bool {
	var se *sqlite3.Error
	if !errors.As(err, &se) {
		return false
	}
	c := se.ExtendedCode()
	return c == sqlite3.CONSTRAINT_UNIQUE || c == sqlite3.CONSTRAINT_PRIMARYKEY
}
