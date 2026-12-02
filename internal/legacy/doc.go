// Package legacy converts the old Python mirror-manager SQLite database into
// mirrord configuration (mirrors.yaml, ondemand.yaml and the volumes block of
// mirrord.yaml).
//
// The old DB is opened strictly read-only (SQLite URI mode=ro) and only the
// configuration tables are read: mirrors, sync_tasks, schedules,
// storage_locations, ondemand_mirrors (and public_endpoints when present).
// Columns that only hold runtime state (timestamps, counters, health) are
// ignored. Every configuration value that has no equivalent in mirrord, or
// that had to be changed, is reported as a warning; nothing is dropped
// silently. Columns added by later old migrations are optional, so databases
// at any old schema version can be imported.
package legacy
