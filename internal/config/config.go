package config

import "time"

// Duration is a time.Duration that unmarshals from YAML strings like "30m",
// "2160h", "90d" or "2y" (see units.go).
type Duration struct{ time.Duration }

// Size is a byte count that unmarshals from strings like "50G", "400M", "0"
// or plain integers (bytes). Units are binary (K = 1024).
type Size int64

// Global is mirrord.yaml.
type Global struct {
	StateDir  string `yaml:"state_dir,omitempty"`  // default /var/lib/mirrord
	RunDir    string `yaml:"run_dir,omitempty"`    // default /run/mirrord
	Webroot   string `yaml:"webroot,omitempty"`    // default /mnt/mirror.hostbaran.com
	SiteURL   string `yaml:"site_url,omitempty"`   // https://mirror.hostbaran.com
	RsyncURL  string `yaml:"rsync_url,omitempty"`  // rsync://mirror.hostbaran.com/
	RsyncBin  string `yaml:"rsync_bin,omitempty"`  // default /usr/bin/rsync
	NginxBin  string `yaml:"nginx_bin,omitempty"`  // default /usr/sbin/nginx
	Shadow    bool   `yaml:"shadow,omitempty"`     // compute schedule, never execute
	Timezone  string `yaml:"timezone,omitempty"`   // display only, default Asia/Tehran
	PanelUser string `yaml:"panel_user,omitempty"` // default mirrord-panel
	FetchUser string `yaml:"fetch_user,omitempty"` // default mirrord-fetch

	Limits struct {
		MaxGlobal      int        `yaml:"max_global,omitempty"`       // default 2
		MaxPerVolume   int        `yaml:"max_per_volume,omitempty"`   // default 1
		MaxPerUpstream int        `yaml:"max_per_upstream,omitempty"` // default 1
		MisfireWindow  Duration   `yaml:"misfire_window,omitempty"`   // default 30m
		MaxAttempts    int        `yaml:"max_attempts,omitempty"`     // default 2
		RetryBackoff   []Duration `yaml:"retry_backoff,omitempty"`    // default [15m, 60m]
		StopGrace      Duration   `yaml:"stop_grace,omitempty"`       // default 30s
	} `yaml:"limits,omitempty"`

	Retention struct {
		RunLogs      Duration `yaml:"run_logs,omitempty"`      // default 90d
		Runs         Duration `yaml:"runs,omitempty"`          // default 2y
		HealthChecks Duration `yaml:"health_checks,omitempty"` // default 90d
		Samples      Duration `yaml:"samples,omitempty"`       // default 30d
		Backups      int      `yaml:"backups,omitempty"`       // default 14
	} `yaml:"retention,omitempty"`

	Health struct {
		Interval Duration `yaml:"interval,omitempty"` // default 1h; checks run one mirror at a time
	} `yaml:"health,omitempty"`

	Volumes []Volume `yaml:"volumes"`

	Notify Notify `yaml:"notify,omitempty"`

	Site struct {
		DataFile string `yaml:"data_file,omitempty"` // default /etc/mirrord/site.yaml
		SignKey  string `yaml:"sign_key,omitempty"`  // optional minisign secret key path
	} `yaml:"site,omitempty"`

	Rsyncd struct {
		Enabled bool   `yaml:"enabled,omitempty"`
		File    string `yaml:"file,omitempty"`     // default /etc/rsyncd.d/mirrord.conf
		PidFile string `yaml:"pid_file,omitempty"` // default /var/run/rsyncd.pid (HUP target)
	} `yaml:"rsyncd,omitempty"`

	Nginx struct {
		ConfDir          string   `yaml:"conf_dir,omitempty"`           // default /etc/nginx/mirrord
		LogDir           string   `yaml:"log_dir,omitempty"`            // default /var/log/nginx/mirrord
		FetcherAddr      string   `yaml:"fetcher_addr,omitempty"`       // unix:/path or ip:port, default unix:/run/mirrord-fetcher/fetch.sock
		ProxyReadTimeout Duration `yaml:"proxy_read_timeout,omitempty"` // default 3600s
	} `yaml:"nginx,omitempty"`
}

// Volume is a mounted filesystem holding mirrors. Identity is the filesystem UUID.
type Volume struct {
	ID      string `yaml:"id"`                 // e.g. mnt2
	Mount   string `yaml:"mount"`              // e.g. /mnt2
	UUID    string `yaml:"uuid,omitempty"`     // filesystem UUID; empty = only "is a mountpoint" check
	MinFree Size   `yaml:"min_free"`           // preflight floor, default 50G (explicit "0" disables)
	WarnPct int    `yaml:"warn_pct,omitempty"` // default 85
	CritPct int    `yaml:"crit_pct,omitempty"` // default 92
}

// TelegramConfig is the Telegram Bot API channel.
type TelegramConfig struct {
	TokenFile string  `yaml:"token_file"` // file with bot token, mode 0600
	ChatIDs   []int64 `yaml:"chat_ids"`
}

// SMTPConfig is the e-mail channel (STARTTLS).
type SMTPConfig struct {
	Host         string   `yaml:"host"`
	Port         int      `yaml:"port,omitempty"` // default 587 (STARTTLS)
	Username     string   `yaml:"username,omitempty"`
	PasswordFile string   `yaml:"password_file,omitempty"`
	From         string   `yaml:"from"`
	To           []string `yaml:"to"`
}

// Notify configures notification channels.
type Notify struct {
	Telegram    *TelegramConfig `yaml:"telegram,omitempty"`
	SMTP        *SMTPConfig     `yaml:"smtp,omitempty"`
	DedupWindow Duration        `yaml:"dedup_window,omitempty"` // default 6h
}

// MirrorsFile is mirrors.yaml.
type MirrorsFile struct {
	Mirrors []Mirror `yaml:"mirrors"`
}

// Mirror is one synced mirror. ID is stable and used in URLs, DB rows and lock names.
type Mirror struct {
	ID         string   `yaml:"id"`                    // ^[a-z0-9][a-z0-9-]{0,62}$
	Name       string   `yaml:"name"`                  // display name; printable, no newlines
	Category   string   `yaml:"category"`              // debian|rhel|independent|security|iso|bsd|app
	Volume     string   `yaml:"volume"`                // Volume.ID
	Path       string   `yaml:"path"`                  // absolute, under the volume mount
	Enabled    bool     `yaml:"enabled"`               // default false
	Upstreams  []string `yaml:"upstreams"`             // tried in order on transient failure
	Schedule   string   `yaml:"schedule"`              // 5-field cron, UTC
	Profile    string   `yaml:"profile"`               // see profiles.go
	Script     string   `yaml:"script,omitempty"`      // only for profile "script": absolute allow-listed path
	Excludes   []string `yaml:"excludes,omitempty"`    //
	Delete     string   `yaml:"delete,omitempty"`      // optional override among profile.AllowedDelete
	Bwlimit    Size     `yaml:"bwlimit,omitempty"`     // bytes/s; 0 = unlimited; passed to rsync in KiB
	Timeout    Duration `yaml:"timeout,omitempty"`     // whole run; default 8h
	IOTimeout  Duration `yaml:"io_timeout,omitempty"`  // rsync --timeout; default 600s
	Priority   int      `yaml:"priority,omitempty"`    // lower runs first; 1..99, default 9
	LegacyLock string   `yaml:"legacy_lock,omitempty"` // old cron flock file to also hold
	Trace      *Trace   `yaml:"trace,omitempty"`
	Health     Health   `yaml:"health,omitempty"`
	Publish    Publish  `yaml:"publish,omitempty"`
	WebName    string   `yaml:"web_name,omitempty"` // name of the webroot symlink, default ID
}

// Trace is the Debian/Ubuntu-style trace file written after a successful run.
type Trace struct {
	File     string `yaml:"file"`     // relative to Path, e.g. project/trace/mirror.hostbaran.com
	Hostname string `yaml:"hostname"` // content host name
}

// Health configures freshness checking.
type Health struct {
	Kind     string   `yaml:"kind,omitempty"`     // apt|yum|pacman|bsd|gentoo|iso|generic (default generic)
	Sentinel string   `yaml:"sentinel,omitempty"` // relative path; required for generic
	MaxAge   Duration `yaml:"max_age,omitempty"`  // stale threshold; default 2× schedule period, min 6h
}

// Publish controls what the agent generates for this mirror.
type Publish struct {
	HTTPS       bool `yaml:"https,omitempty"`        // listed on the public site
	RsyncModule bool `yaml:"rsync_module,omitempty"` // module in rsyncd.conf
}

// OnDemandFile is ondemand.yaml.
type OnDemandFile struct {
	Mirrors []OnDemand `yaml:"mirrors"`
}

// OnDemandTLS selects how the instant-mirror vhost gets its certificate.
type OnDemandTLS struct {
	Mode string `yaml:"mode,omitempty"` // none|acme|manual (default acme, as the old ssl_mode=auto)
	Cert string `yaml:"cert,omitempty"` // manual: required; acme: optional override
	Key  string `yaml:"key,omitempty"`
}

// OnDemand is one instant mirror (pull-through cache). Field meanings and defaults
// match the old ondemand_mirrors table.
type OnDemand struct {
	ID                 string      `yaml:"id"` // X-OD-Mirror value
	Domain             string      `yaml:"domain"`
	Aliases            []string    `yaml:"aliases,omitempty"`
	Enabled            bool        `yaml:"enabled"`
	Origin             string      `yaml:"origin"`                         // https://host[:port]/base
	RedirectHosts      []string    `yaml:"redirect_hosts,omitempty"`       // extra hosts a redirect may land on
	Root               string      `yaml:"root"`                           // storage root, under a volume
	TTL                Duration    `yaml:"ttl,omitempty"`                  // 0 = classic, fetch once keep forever
	StaleGrace         Duration    `yaml:"stale_grace"`                    // default 24h (explicit "0" allowed)
	MaxConcurrent      int         `yaml:"max_concurrent,omitempty"`       // default 4, 1..32
	MaxFileMB          int         `yaml:"max_file_mb,omitempty"`          // default 4096, 1..65536
	MaxCacheMB         int         `yaml:"max_cache_mb,omitempty"`         // 0 = unlimited
	FetchConnections   int         `yaml:"fetch_connections,omitempty"`    // default 8, 1..16
	ParallelMinMB      int         `yaml:"parallel_min_mb"`                // default 2, 0..1024 (explicit 0 allowed)
	AllowPrivateOrigin bool        `yaml:"allow_private_origin,omitempty"` // test harness only
	InsecureTLS        bool        `yaml:"insecure_tls,omitempty"`         // test harness only
	TLS                OnDemandTLS `yaml:"tls,omitempty"`
}

// Config is the fully loaded, validated configuration.
type Config struct {
	Dir      string
	Global   Global
	Mirrors  []Mirror
	OnDemand []OnDemand
}
