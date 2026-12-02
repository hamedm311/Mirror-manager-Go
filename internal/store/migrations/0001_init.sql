-- mirrord schema v1. Only the agent writes; panel opens read-only.
CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT NOT NULL);

CREATE TABLE mirror_state (
  mirror_id      TEXT PRIMARY KEY,           -- config Mirror.ID
  paused         INTEGER NOT NULL DEFAULT 0,
  health         TEXT NOT NULL DEFAULT 'unknown' CHECK (health IN ('healthy','lagging','stale','broken','unknown')),
  health_detail  TEXT NOT NULL DEFAULT '',
  last_attempt_at INTEGER, last_success_at INTEGER, last_change_at INTEGER, last_check_at INTEGER,
  consecutive_failures INTEGER NOT NULL DEFAULT 0,
  size_bytes INTEGER, size_files INTEGER,
  next_run_at INTEGER
);

CREATE TABLE runs (
  id           INTEGER PRIMARY KEY,
  mirror_id    TEXT NOT NULL,
  trigger      TEXT NOT NULL CHECK (trigger IN ('schedule','manual','retry','shadow')),
  state        TEXT NOT NULL CHECK (state IN ('queued','running','success','no_change','warn','failed','interrupted','cancelled','shadow')),
  attempt      INTEGER NOT NULL DEFAULT 1,
  priority     INTEGER NOT NULL DEFAULT 9,
  upstream     TEXT NOT NULL DEFAULT '',
  queued_at    INTEGER NOT NULL, not_before INTEGER NOT NULL DEFAULT 0,
  started_at   INTEGER, finished_at INTEGER,
  pid          INTEGER, boot_id TEXT,
  exit_code    INTEGER,
  bytes_transferred INTEGER, files_transferred INTEGER, files_deleted INTEGER,
  total_size INTEGER, total_files INTEGER,
  error        TEXT NOT NULL DEFAULT '',
  log_path     TEXT NOT NULL DEFAULT '',
  requested_by TEXT NOT NULL DEFAULT '',
  stop_requested INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX runs_one_active ON runs(mirror_id) WHERE state IN ('queued','running');
CREATE INDEX runs_mirror_time ON runs(mirror_id, queued_at DESC);
CREATE INDEX runs_state ON runs(state);

CREATE TABLE run_events (
  id INTEGER PRIMARY KEY, run_id INTEGER NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  ts INTEGER NOT NULL, level TEXT NOT NULL CHECK (level IN ('info','warn','error')), message TEXT NOT NULL
);
CREATE INDEX run_events_run ON run_events(run_id);

CREATE TABLE health_checks (
  id INTEGER PRIMARY KEY, mirror_id TEXT NOT NULL, ts INTEGER NOT NULL,
  state TEXT NOT NULL, local_mtime INTEGER, upstream_mtime INTEGER, detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX health_checks_mirror ON health_checks(mirror_id, ts DESC);

CREATE TABLE volumes (
  id TEXT PRIMARY KEY, mount TEXT NOT NULL, uuid TEXT NOT NULL DEFAULT '',
  mounted INTEGER NOT NULL DEFAULT 0, ok INTEGER NOT NULL DEFAULT 0, detail TEXT NOT NULL DEFAULT '',
  total_bytes INTEGER, free_bytes INTEGER, checked_at INTEGER
);
CREATE TABLE volume_samples (
  volume_id TEXT NOT NULL, ts INTEGER NOT NULL, total_bytes INTEGER NOT NULL, free_bytes INTEGER NOT NULL,
  PRIMARY KEY (volume_id, ts)
);

CREATE TABLE notifications (
  id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, event TEXT NOT NULL, subject TEXT NOT NULL,
  severity TEXT NOT NULL CHECK (severity IN ('info','warn','crit')), message TEXT NOT NULL,
  dedup_key TEXT NOT NULL, delivered TEXT NOT NULL DEFAULT '{}', read INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX notifications_dedup ON notifications(dedup_key, ts DESC);

CREATE TABLE users (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE,
  role TEXT NOT NULL CHECK (role IN ('viewer','operator','admin')),
  password_hash TEXT NOT NULL, totp_secret TEXT NOT NULL DEFAULT '',
  active INTEGER NOT NULL DEFAULT 1, failed_logins INTEGER NOT NULL DEFAULT 0, locked_until INTEGER NOT NULL DEFAULT 0,
  password_changed_at INTEGER NOT NULL, created_at INTEGER NOT NULL
);
CREATE TABLE sessions (
  token_hash TEXT PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  csrf TEXT NOT NULL, created_at INTEGER NOT NULL, last_seen_at INTEGER NOT NULL, expires_at INTEGER NOT NULL,
  ip TEXT NOT NULL DEFAULT '', user_agent TEXT NOT NULL DEFAULT ''
);
CREATE TABLE login_attempts (ip TEXT NOT NULL, ts INTEGER NOT NULL);
CREATE INDEX login_attempts_ip ON login_attempts(ip, ts);

CREATE TABLE audit_log (
  id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL,
  target TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '', ip TEXT NOT NULL DEFAULT ''
);
CREATE INDEX audit_log_ts ON audit_log(ts DESC);

CREATE TABLE ondemand_stats_hourly (
  mirror_id TEXT NOT NULL, hour INTEGER NOT NULL,   -- unix seconds, start of hour UTC
  hits INTEGER NOT NULL DEFAULT 0, misses INTEGER NOT NULL DEFAULT 0, bytes_served INTEGER NOT NULL DEFAULT 0,
  fetch_ok INTEGER NOT NULL DEFAULT 0, fetch_fail INTEGER NOT NULL DEFAULT 0, fetch_bytes INTEGER NOT NULL DEFAULT 0,
  fetch_ms_sum INTEGER NOT NULL DEFAULT 0, fetch_ms_max INTEGER NOT NULL DEFAULT 0,
  stale_served INTEGER NOT NULL DEFAULT 0, revalidated INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (mirror_id, hour)
);
CREATE TABLE ondemand_cache (
  mirror_id TEXT PRIMARY KEY, files INTEGER NOT NULL DEFAULT 0, bytes INTEGER NOT NULL DEFAULT 0,
  oldest_mtime INTEGER, newest_mtime INTEGER, scanned_at INTEGER, scan_ms INTEGER
);
CREATE TABLE log_cursors (file TEXT PRIMARY KEY, inode INTEGER NOT NULL, offset INTEGER NOT NULL, partial TEXT NOT NULL DEFAULT '');
