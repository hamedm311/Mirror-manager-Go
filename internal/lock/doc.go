// Package lock provides the agent's concurrency guards.
//
// Limiter is an in-process admission controller: a run may start only if the
// global cap, the cap for its volume and the cap for its upstream host all have
// room. Acquisition is all-or-nothing and the returned release func is
// idempotent.
//
// FileLock is a real kernel flock(LOCK_EX|LOCK_NB) on a file. flock locks
// belong to the open file description, so two FileLocks on the same path in
// one process exclude each other, a crashed holder's lock vanishes with its
// fds, and the old cron jobs (`flock -n <file> …`) and mirrord can never run
// the same mirror at the same time. Lock files are never deleted: deleting a
// held lock file would let a second process lock a new inode at the same path.
//
// AcquireAll takes the per-mirror lock and, if configured, the mirror's legacy
// cron lock — both or neither.
package lock
