package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// File names inside the config dir.
const (
	GlobalFileName   = "mirrord.yaml"
	MirrorsFileName  = "mirrors.yaml"
	OnDemandFileName = "ondemand.yaml"
)

// Defaults (also documented next to each field in config.go).
const (
	DefaultStateDir         = "/var/lib/mirrord"
	DefaultRunDir           = "/run/mirrord"
	DefaultWebroot          = "/mnt/mirror.hostbaran.com"
	DefaultNginxBin         = "/usr/sbin/nginx"
	DefaultTimezone         = "Asia/Tehran"
	DefaultPanelUser        = "mirrord-panel"
	DefaultFetchUser        = "mirrord-fetch"
	DefaultSiteDataFile     = "/etc/mirrord/site.yaml"
	DefaultRsyncdFile       = "/etc/rsyncd.d/mirrord.conf"
	DefaultRsyncdPidFile    = "/var/run/rsyncd.pid"
	DefaultNginxConfDir     = "/etc/nginx/mirrord"
	DefaultNginxLogDir      = "/var/log/nginx/mirrord"
	DefaultFetcherAddr      = "unix:/run/mirrord-fetcher/fetch.sock"
	DefaultMinFree          = Size(50 << 30)
	DefaultWarnPct          = 85
	DefaultCritPct          = 92
	DefaultHealthKind       = "generic"
	DefaultMinMaxAge        = 6 * time.Hour
	DefaultODStaleGrace     = 24 * time.Hour
	DefaultODMaxConcurrent  = 4
	DefaultODMaxFileMB      = 4096
	DefaultODFetchConns     = 8
	DefaultODParallelMinMB  = 2
	DefaultODTLSMode        = "acme"
	DefaultSMTPPort         = 587
	DefaultProxyReadTimeout = 3600 * time.Second
)

// Load reads mirrord.yaml and mirrors.yaml (required) and ondemand.yaml
// (optional) from dir, applies defaults and validates. On any error the
// returned *Config is nil and the error lists every problem found.
func Load(dir string) (*Config, error) {
	read := func(name string, optional bool) ([]byte, error) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if optional && errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read config: %w", err)
		}
		return b, nil
	}
	g, err := read(GlobalFileName, false)
	if err != nil {
		return nil, err
	}
	m, err := read(MirrorsFileName, false)
	if err != nil {
		return nil, err
	}
	od, err := read(OnDemandFileName, true)
	if err != nil {
		return nil, err
	}
	return Parse(dir, g, m, od)
}

// Parse is Load on in-memory file contents. ondemandYAML may be nil.
func Parse(dir string, globalYAML, mirrorsYAML, ondemandYAML []byte) (*Config, error) {
	var (
		errs []error
		gl   Global
		mf   MirrorsFile
		of   OnDemandFile
	)
	gp, err := decodeStrict(globalYAML, &gl)
	if err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", GlobalFileName, err))
	}
	_, err = decodeStrict(mirrorsYAML, &mf)
	if err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", MirrorsFileName, err))
	}
	op, err := decodeStrict(ondemandYAML, &of)
	if err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", OnDemandFileName, err))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	c := &Config{Dir: dir, Global: gl, Mirrors: mf.Mirrors, OnDemand: of.Mirrors}
	applyDefaults(c, gp, op)
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// decodeStrict decodes a single YAML document rejecting unknown keys, and
// also returns the raw node tree so defaults can tell "absent" from "zero".
func decodeStrict(data []byte, v any) (*yaml.Node, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("only one YAML document is allowed")
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	return &root, nil
}

// present reports whether the mapping path (string keys, int sequence
// indexes) exists in the document rooted at n.
func present(n *yaml.Node, path ...any) bool {
	if n == nil {
		return false
	}
	if n.Kind == yaml.DocumentNode && len(n.Content) == 1 {
		n = n.Content[0]
	}
	for _, p := range path {
		switch k := p.(type) {
		case string:
			if n.Kind != yaml.MappingNode {
				return false
			}
			var next *yaml.Node
			for i := 0; i+1 < len(n.Content); i += 2 {
				if n.Content[i].Value == k {
					next = n.Content[i+1]
				}
			}
			if next == nil {
				return false
			}
			n = next
		case int:
			if n.Kind != yaml.SequenceNode || k >= len(n.Content) {
				return false
			}
			n = n.Content[k]
		}
	}
	return true
}

func defStr(s *string, d string) {
	if *s == "" {
		*s = d
	}
}

func defInt(i *int, d int) {
	if *i == 0 {
		*i = d
	}
}

func defDur(x *Duration, d time.Duration) {
	if x.Duration == 0 {
		x.Duration = d
	}
}

// ApplyDefaults fills zero fields with their defaults. Load calls it; it is
// exported for callers that build a Config in memory (tests, import-legacy).
// Without the YAML trees it cannot tell an explicit 0 from an absent key, so
// explicit-zero-capable fields (min_free, stale_grace, parallel_min_mb) get
// their defaults when zero.
func ApplyDefaults(c *Config) { applyDefaults(c, nil, nil) }

func applyDefaults(c *Config, gp, op *yaml.Node) {
	g := &c.Global
	defStr(&g.StateDir, DefaultStateDir)
	defStr(&g.RunDir, DefaultRunDir)
	defStr(&g.Webroot, DefaultWebroot)
	defStr(&g.RsyncBin, DefaultRsyncBin)
	defStr(&g.NginxBin, DefaultNginxBin)
	defStr(&g.Timezone, DefaultTimezone)
	defStr(&g.PanelUser, DefaultPanelUser)
	defStr(&g.FetchUser, DefaultFetchUser)
	defInt(&g.Limits.MaxGlobal, 2)
	defInt(&g.Limits.MaxPerVolume, 1)
	defInt(&g.Limits.MaxPerUpstream, 1)
	defDur(&g.Limits.MisfireWindow, 30*time.Minute)
	defInt(&g.Limits.MaxAttempts, 2)
	if len(g.Limits.RetryBackoff) == 0 {
		g.Limits.RetryBackoff = []Duration{{15 * time.Minute}, {60 * time.Minute}}
	}
	defDur(&g.Limits.StopGrace, 30*time.Second)
	defDur(&g.Retention.RunLogs, 90*day)
	defDur(&g.Retention.Runs, 2*year)
	defDur(&g.Retention.HealthChecks, 90*day)
	defDur(&g.Retention.Samples, 30*day)
	defInt(&g.Retention.Backups, 14)
	defDur(&g.Health.Interval, time.Hour)
	defDur(&g.Notify.DedupWindow, 6*time.Hour)
	if g.Notify.SMTP != nil {
		defInt(&g.Notify.SMTP.Port, DefaultSMTPPort)
	}
	defStr(&g.Site.DataFile, DefaultSiteDataFile)
	defStr(&g.Rsyncd.File, DefaultRsyncdFile)
	defStr(&g.Rsyncd.PidFile, DefaultRsyncdPidFile)
	defStr(&g.Nginx.ConfDir, DefaultNginxConfDir)
	defStr(&g.Nginx.LogDir, DefaultNginxLogDir)
	defStr(&g.Nginx.FetcherAddr, DefaultFetcherAddr)
	defDur(&g.Nginx.ProxyReadTimeout, DefaultProxyReadTimeout)
	for i := range g.Volumes {
		v := &g.Volumes[i]
		if v.MinFree == 0 && !present(gp, "volumes", i, "min_free") {
			v.MinFree = DefaultMinFree
		}
		defInt(&v.WarnPct, DefaultWarnPct)
		defInt(&v.CritPct, DefaultCritPct)
	}

	for i := range c.Mirrors {
		m := &c.Mirrors[i]
		defDur(&m.Timeout, DefaultTimeout)
		defDur(&m.IOTimeout, DefaultIOTimeout)
		defInt(&m.Priority, DefaultPriority)
		defStr(&m.WebName, m.ID)
		defStr(&m.Health.Kind, DefaultHealthKind)
		if m.Delete == "" {
			if p, ok := profiles[m.Profile]; ok {
				m.Delete = p.DefaultDelete
			}
		}
		if m.Health.MaxAge.Duration == 0 {
			if period, err := SchedulePeriod(m.Schedule); err == nil {
				m.Health.MaxAge.Duration = max(2*period, DefaultMinMaxAge)
			}
		}
	}

	for i := range c.OnDemand {
		o := &c.OnDemand[i]
		if o.StaleGrace.Duration == 0 && !present(op, "mirrors", i, "stale_grace") {
			o.StaleGrace.Duration = DefaultODStaleGrace
		}
		defInt(&o.MaxConcurrent, DefaultODMaxConcurrent)
		defInt(&o.MaxFileMB, DefaultODMaxFileMB)
		defInt(&o.FetchConnections, DefaultODFetchConns)
		if o.ParallelMinMB == 0 && !present(op, "mirrors", i, "parallel_min_mb") {
			o.ParallelMinMB = DefaultODParallelMinMB
		}
		defStr(&o.TLS.Mode, DefaultODTLSMode)
	}
}
