-- Subset of the old mirror-manager schema (app/mirrormgr/schema.py, migrations
-- 1..14): the configuration tables plus jobs (run history) for the migrate tests.
CREATE TABLE mirrors (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL,
  distribution TEXT NOT NULL, distribution_version TEXT, description TEXT,
  repo_type TEXT NOT NULL CHECK (repo_type IN ('apt','yum','pacman','bsd','gentoo','iso','app','other')),
  validator TEXT NOT NULL DEFAULT 'generic', official INTEGER NOT NULL DEFAULT 0,
  last_attempt_at TEXT, last_success_at TEXT, last_change_at TEXT,
  last_check_at TEXT, last_validation_at TEXT,
  consecutive_failures INTEGER NOT NULL DEFAULT 0,
  health_state TEXT NOT NULL DEFAULT 'unknown' CHECK (health_state IN
    ('healthy','healthy_nochange','syncing_lag','stale_broken','paused','disabled','failed_mount','unknown')),
  status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','paused','disabled')),
  webroot_symlink TEXT,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  size_bytes INTEGER, size_files INTEGER
);
CREATE TABLE public_endpoints (
  id INTEGER PRIMARY KEY, mirror_id INTEGER NOT NULL REFERENCES mirrors(id) ON DELETE CASCADE,
  domain TEXT NOT NULL, url_scheme TEXT NOT NULL DEFAULT 'https',
  public_url TEXT NOT NULL, doc_root TEXT NOT NULL, path_prefix TEXT,
  served_by TEXT NOT NULL DEFAULT 'nginx' CHECK (served_by IN ('nginx','rsyncd','other')),
  nginx_conf_ref TEXT, rsyncd_module TEXT,
  status TEXT NOT NULL DEFAULT 'published' CHECK (status IN ('published','unpublished','unknown')),
  last_probe_at TEXT, last_probe_code INTEGER, notes TEXT
);
CREATE TABLE storage_locations (
  id INTEGER PRIMARY KEY, path TEXT NOT NULL UNIQUE,
  device_id TEXT, fs_type TEXT, expected_mounted INTEGER NOT NULL DEFAULT 1,
  max_concurrent INTEGER NOT NULL DEFAULT 1,
  min_free_bytes INTEGER NOT NULL DEFAULT 53687091200,
  warn_pct REAL NOT NULL DEFAULT 85, crit_pct REAL NOT NULL DEFAULT 92,
  warn_free_bytes INTEGER NOT NULL DEFAULT 1099511627776,
  crit_free_bytes INTEGER NOT NULL DEFAULT 536870912000,
  is_active INTEGER NOT NULL DEFAULT 1, last_statvfs_at TEXT,
  fs_uuid TEXT
);
CREATE TABLE adapter_definitions (
  type TEXT PRIMARY KEY, version TEXT NOT NULL, class_path TEXT NOT NULL,
  capabilities_json TEXT NOT NULL, param_schema_json TEXT NOT NULL, builtin INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE sync_tasks (
  id INTEGER PRIMARY KEY, mirror_id INTEGER NOT NULL REFERENCES mirrors(id) ON DELETE CASCADE,
  name TEXT NOT NULL, adapter_type TEXT NOT NULL REFERENCES adapter_definitions(type),
  enabled INTEGER NOT NULL DEFAULT 0,
  source TEXT NOT NULL, destination TEXT NOT NULL,
  flags_json TEXT NOT NULL DEFAULT '[]', excludes_json TEXT NOT NULL DEFAULT '[]',
  delete_policy TEXT NOT NULL DEFAULT 'none' CHECK (delete_policy IN ('none','after','delay','delay-delay','custom')),
  script_path TEXT, extra_args_json TEXT NOT NULL DEFAULT '{}',
  lock_resource TEXT NOT NULL, legacy_lock_path TEXT,
  trace_file_rel TEXT, timeout_sec INTEGER NOT NULL DEFAULT 28800,
  bwlimit_kbps INTEGER, concurrency_group TEXT, priority INTEGER NOT NULL DEFAULT 9,
  dry_run_expected_hash TEXT,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  health_after_sync INTEGER NOT NULL DEFAULT 0,
  UNIQUE(mirror_id, name)
);
CREATE TABLE schedules (
  id INTEGER PRIMARY KEY, task_id INTEGER NOT NULL UNIQUE REFERENCES sync_tasks(id) ON DELETE CASCADE,
  kind TEXT NOT NULL CHECK (kind IN ('cron','daily','weekly','monthly','interval','health_reactive')),
  cron_expr TEXT, tz TEXT NOT NULL DEFAULT 'UTC',
  stagger_sec INTEGER NOT NULL DEFAULT 0,
  misfire_policy TEXT NOT NULL DEFAULT 'run_once' CHECK (misfire_policy IN ('run_once','skip','catchup_max_1')),
  max_attempts INTEGER NOT NULL DEFAULT 2, retry_backoff_json TEXT NOT NULL DEFAULT '["15m","60m"]',
  enabled INTEGER NOT NULL DEFAULT 0, paused INTEGER NOT NULL DEFAULT 0,
  lag_probe_sec INTEGER NOT NULL DEFAULT 900,
  next_run_at TEXT, last_run_at TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE ondemand_mirrors (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  domain TEXT NOT NULL UNIQUE,
  filename TEXT NOT NULL UNIQUE,
  origin_base TEXT NOT NULL,
  origin_host TEXT NOT NULL,
  storage_root TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  max_concurrent INTEGER NOT NULL DEFAULT 4,
  max_file_mb INTEGER NOT NULL DEFAULT 4096,
  allow_insecure_origin INTEGER NOT NULL DEFAULT 0,
  fetches_ok INTEGER NOT NULL DEFAULT 0,
  fetches_fail INTEGER NOT NULL DEFAULT 0,
  bytes_fetched INTEGER NOT NULL DEFAULT 0,
  last_fetch_at TEXT, last_fetch_path TEXT,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  ttl_sec INTEGER NOT NULL DEFAULT 0,
  stale_grace_sec INTEGER NOT NULL DEFAULT 86400,
  max_cache_mb INTEGER NOT NULL DEFAULT 0,
  aliases_json TEXT NOT NULL DEFAULT '[]',
  ssl_mode TEXT NOT NULL DEFAULT 'auto' CHECK (ssl_mode IN ('off','auto','manual')),
  ssl_cert_path TEXT NOT NULL DEFAULT '',
  ssl_key_path TEXT NOT NULL DEFAULT '',
  redirect_hosts TEXT NOT NULL DEFAULT '',
  fetch_connections INTEGER NOT NULL DEFAULT 8,
  parallel_min_mb INTEGER NOT NULL DEFAULT 2
);
;
-- seed_builtins(): adapter types referenced by sync_tasks.adapter_type
INSERT INTO adapter_definitions(type, version, class_path, capabilities_json, param_schema_json) VALUES
  ('rsync','1.0','mirrormgr.adapters.rsync:RsyncAdapter','{}','{}'),
  ('shell-script','1.0','mirrormgr.adapters.shellscript:ShellScriptAdapter','{}','{}'),
  ('http-cpanelsync','0.1','-','{}','{}'),
  ('manual','1.0','-','{}','{}')
;
CREATE TABLE jobs (
  id INTEGER PRIMARY KEY,
  task_id INTEGER NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
  mirror_id INTEGER NOT NULL REFERENCES mirrors(id) ON DELETE CASCADE,
  trigger TEXT NOT NULL CHECK (trigger IN ('schedule','manual','api','migration','retry')),
  state TEXT NOT NULL DEFAULT 'pending',
  outcome TEXT,
  priority INTEGER NOT NULL DEFAULT 9,
  attempt INTEGER NOT NULL DEFAULT 1, stop_requested INTEGER NOT NULL DEFAULT 0,
  queued_at TEXT, started_at TEXT, ended_at TEXT, duration_sec INTEGER,
  exit_code INTEGER, worker_pid INTEGER, boot_id TEXT, log_path TEXT,
  error_summary TEXT, retry_at TEXT, created_at TEXT NOT NULL,
  dry_run INTEGER NOT NULL DEFAULT 0
)
