// Package store is mirrord's SQLite database layer.
//
// The agent is the only writer; the panel opens the same file read-only
// (Open(path, true)). The schema lives in migrations/NNNN_*.sql, embedded into
// the binary and applied in order, each in its own transaction, with progress
// tracked by PRAGMA user_version. A read-only open never migrates and fails
// with ErrSchemaOutdated if the file is older than the binary.
//
// All timestamps are unix seconds (int64). In row structs a timestamp or pid of
// 0 means "not set" (NULL in the DB); counters whose "unknown" state matters are
// *int64. Query methods are grouped by table in focused files:
//
//	runs.go          queue: Enqueue, ClaimNext, MarkRunning, Finish, RequestStop, …
//	run_events.go    per-run event lines
//	mirrors.go       mirror_state and health_checks
//	volumes.go       volumes and volume_samples
//	notifications.go notification history and dedup lookup
//	auth.go          users, sessions, login_attempts
//	audit.go         audit_log
//	ondemand.go      instant-mirror stats, cache rows and log cursors
//	kv.go            small key/value settings
//	maintenance.go   Retention and Backup (VACUUM INTO)
package store
