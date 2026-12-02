// Package migrate is the cut-over tooling from the old cron-based mirror
// system to mirrord (`mirrord migrate plan|shadow-report|cutover-check`).
//
// Everything here is read-only: the old SQLite DB is opened with mode=ro
// (internal/legacy), the crontab and cron logs are only read, mirrord's DB
// is opened read-only, and the cut-over checks only stat, read and walk.
//
//   - Plan pairs every mirror of mirrors.yaml with the old crontab line and
//     the old DB task that sync the same directory (or run the same
//     script) and compares schedule, argv, lock file, trace, path and
//     enabled state. Differences documented in docs/adr/0001-rsync-profiles.md
//     (D1–D5) and the old schedule stagger (S1) are expected; anything else
//     is UNEXPECTED and makes the command fail.
//   - ShadowReport compares what the agent decided while running with
//     `shadow: true` (runs with trigger "shadow" in mirrord.db) with what the
//     old system really ran (old DB jobs, cron log CMD lines) over a window.
//   - Cutover runs the preflight checklist (config, volumes, legacy locks,
//     scripts, instant-mirror ownership, DB group, secrets, active cron
//     lines) and returns a PASS/WARN/FAIL table.
package migrate
