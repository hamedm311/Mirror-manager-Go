package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/health"
	"github.com/hamedm311/Mirror-manager-Go/internal/lock"
	"github.com/hamedm311/Mirror-manager-Go/internal/notify"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand"
	"github.com/hamedm311/Mirror-manager-Go/internal/site"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
	"github.com/hamedm311/Mirror-manager-Go/internal/volume"
)

// Defaults of Options.
const (
	DefaultTick         = 30 * time.Second
	DefaultPollInterval = time.Second
	DefaultStopPoll     = time.Second
	DefaultOrphanPoll   = 2 * time.Second
	// DefaultHealthStartDelay is the wait before the first full health
	// pass after start (recovery and the first syncs go first).
	DefaultHealthStartDelay = time.Minute
	// DefaultVolumeInterval is the volume sampling period.
	DefaultVolumeInterval = 5 * time.Minute
	// DBFileName is the database file inside state_dir.
	DBFileName = "mirrord.db"
	// SocketName is the agent socket inside run_dir.
	SocketName = "agent.sock"
	// InstanceLockName is the single-instance flock inside state_dir.
	InstanceLockName = DBFileName + ".lock"
)

// ErrAlreadyRunning is returned by New when another agent holds the
// instance lock of the same state_dir.
var ErrAlreadyRunning = errors.New("agent: another agent is already running on this state dir")

// Options configure an Agent. Only ConfigDir is required; every other field
// has a production default and exists so tests can inject fakes.
type Options struct {
	ConfigDir string // directory with mirrord.yaml / mirrors.yaml / ondemand.yaml
	StateDir  string // overrides global state_dir when set (absolute)
	RunDir    string // overrides global run_dir when set (absolute)

	// SocketPath of the API; default run_dir/agent.sock. "-" disables the API.
	SocketPath string
	// AllowedUIDs may call the API. Default: 0, the agent's own uid and the
	// uid of global panel_user (if it exists).
	AllowedUIDs []uint32

	Version string
	Logger  *slog.Logger

	Now          func() time.Time                         // default time.Now
	BootID       func() (string, error)                   // default reads /proc/sys/kernel/random/boot_id
	IsAlive      func(pid int, argv0 string) bool         // default kill(pid,0) + /proc/<pid>/cmdline check
	LoadConfig   func(dir string) (*config.Config, error) // default config.Load
	Inspector    *volume.Inspector                        // default volume.New()
	Tick         time.Duration                            // scheduler period, default 30 s
	PollInterval time.Duration                            // worker queue poll, default 1 s
	StopPoll     time.Duration                            // DB stop_requested poll per run, default 1 s
	OrphanPoll   time.Duration                            // poll of runs left alive by a previous agent, default 2 s

	// HealthRunner executes the health checks' `rsync --list-only`
	// (default health.ExecRunner).
	HealthRunner health.Runner
	// HealthInterval overrides mirrord.yaml health.interval when > 0.
	HealthInterval time.Duration
	// HealthStartDelay is the wait before the first full health pass,
	// default 1 m.
	HealthStartDelay time.Duration
	// VolumeInterval is the volume sampling period, default 5 m.
	VolumeInterval time.Duration
	// VolumeStartDelay delays the first volume sample (0 = at start).
	VolumeStartDelay time.Duration
	// Notify carries the injectable parts of the notification channels
	// (HTTP client, Telegram base URL, SMTP dialer/TLS); Store, Now and
	// Logger are set by the agent.
	Notify notify.Options

	// Publishing (publish.go): public site, rsyncd and nginx generation,
	// instant-mirror statistics and purge.

	// SiteDebounce is the minimum gap between post-sync site builds, default 5 m.
	SiteDebounce time.Duration
	// SiteSigner signs setup.sh (default: minisign when installed).
	SiteSigner site.Signer
	// RsyncdSignal sends SIGHUP to rsyncd (default kill(2)).
	RsyncdSignal func(pid int) error
	// NginxRunner runs `nginx -t` / `nginx -s reload` (default
	// ondemand.ExecRunner); NginxArgs are put before -t / -s and NginxConf
	// overrides listen/ACME settings of the generated vhosts (tests).
	NginxRunner ondemand.Runner
	NginxArgs   []string
	NginxConf   ondemand.ConfOptions
	// StatsInterval is the instant-mirror log ingest period, default 60 s.
	StatsInterval time.Duration
	// CacheScanInterval is the cache scan period (one mirror each), default 5 m.
	CacheScanInterval time.Duration
	// EventsLog is the fetcher event log, default state_dir/ondemand/events.log.
	EventsLog string
	// FetcherAdminAddr is the fetcher's admin listener (purge, reload),
	// default unix:/run/mirrord-fetcher/admin.sock (the secret is sent only
	// after SO_PEERCRED shows fetch_user); FetcherAdminSecret its shared
	// secret file, default <config dir>/fetcher-admin.secret.
	FetcherAdminAddr   string
	FetcherAdminSecret string

	// Fetcher liveness (fetcherprobe.go). FetcherProbe checks that the
	// fetcher answers on nginx.fetcher_addr (default: an HTTP HEAD, any
	// response counts); FetcherProbeInterval is its period (default 1 m,
	// < 0 disables); after FetcherDownAfter consecutive failures (default
	// 3) fetcher_down is notified.
	FetcherProbe         func(ctx context.Context, addr string) error
	FetcherProbeInterval time.Duration
	FetcherDownAfter     int
}

// Agent is the daemon. Create it with New, run it with Run.
type Agent struct {
	opts      Options
	log       *slog.Logger
	store     *store.Store
	limiter   *lock.Limiter
	insp      *volume.Inspector
	bootID    string
	startedAt time.Time
	stateDir  string // fixed at start (the DB lives there)
	runDir    string

	cfg         atomic.Pointer[config.Config]
	cfgLoadedAt atomic.Int64
	reloadMu    sync.Mutex
	cfgErrMu    sync.Mutex
	cfgErr      string

	wake chan struct{} // nudges the worker loop

	mu         sync.Mutex
	active     map[int64]*activeRun // runs executing in this process
	orphans    map[int64]*orphan    // runs left alive by a previous agent
	lockWarned map[int64]bool       // runs whose lock failure was already logged
	optsWarned map[string]bool      // volumes whose missing nosuid/nodev was logged
	workers    sync.WaitGroup
	runCtx     context.Context
	cancelRuns context.CancelFunc

	maintRunning atomic.Bool

	// Monitoring (monitor.go).
	notifier      atomic.Pointer[notify.Notifier]
	notifyErr     atomic.Pointer[string] // channel configuration problem ("" = none)
	healthWake    chan struct{}          // post-sync health requests pending
	healthPending map[string]bool        // guarded by mu
	bg            sync.WaitGroup         // asynchronous notifications
	pub           publishState           // site / rsyncd / nginx generation (publish.go)
	fetcher       fetcherState           // fetcher liveness (fetcherprobe.go)

	instLock  *lock.FileLock // single-instance guard (state_dir/mirrord.db.lock)
	closeOnce sync.Once

	// API access: uids allowed through SO_PEERCRED and the panel's group
	// for the socket file, refreshed on reload and on every scheduler tick.
	allowed     atomic.Pointer[[]uint32]
	panelMu     sync.Mutex
	panelErr    string // why the panel user could not be resolved ("" = ok)
	panelGID    int    // group currently applied to the socket (-1 none)
	sockPath    string // the listening socket ("" when the API is off)
	sockDirMine bool   // the agent created the socket's directory

	hashSem chan struct{} // bounds concurrent argon2 computations

	// enqueue inserts a run; a seam so tests can inject store failures.
	enqueue func(context.Context, store.NewRun) (int64, error)
}

type activeRun struct {
	mirrorID string
	stop     chan struct{}
	once     sync.Once
}

func (r *activeRun) requestStop() { r.once.Do(func() { close(r.stop) }) }

// New loads and validates the configuration, opens (and migrates) the
// database and reads the boot id. It does not start anything.
func New(opts Options) (*Agent, error) {
	if opts.ConfigDir == "" {
		return nil, errors.New("agent: config dir is required")
	}
	for name, p := range map[string]string{"state dir": opts.StateDir, "run dir": opts.RunDir} {
		if p != "" && !filepath.IsAbs(p) {
			return nil, fmt.Errorf("agent: %s %q must be absolute", name, p)
		}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.BootID == nil {
		opts.BootID = ReadBootID
	}
	if opts.IsAlive == nil {
		opts.IsAlive = ProcessAlive
	}
	if opts.LoadConfig == nil {
		opts.LoadConfig = config.Load
	}
	if opts.Inspector == nil {
		opts.Inspector = volume.New()
	}
	opts.Tick = orDefault(opts.Tick, DefaultTick)
	opts.PollInterval = orDefault(opts.PollInterval, DefaultPollInterval)
	opts.StopPoll = orDefault(opts.StopPoll, DefaultStopPoll)
	opts.OrphanPoll = orDefault(opts.OrphanPoll, DefaultOrphanPoll)
	opts.HealthStartDelay = orDefault(opts.HealthStartDelay, DefaultHealthStartDelay)
	opts.VolumeInterval = orDefault(opts.VolumeInterval, DefaultVolumeInterval)
	opts.SiteDebounce = orDefault(opts.SiteDebounce, DefaultSiteDebounce)
	opts.StatsInterval = orDefault(opts.StatsInterval, DefaultStatsInterval)
	opts.CacheScanInterval = orDefault(opts.CacheScanInterval, DefaultCacheScanInterval)
	if opts.FetcherProbeInterval == 0 {
		opts.FetcherProbeInterval = DefaultFetcherProbeInterval
	}
	if opts.FetcherDownAfter <= 0 {
		opts.FetcherDownAfter = DefaultFetcherDownAfter
	}
	if opts.FetcherProbe == nil {
		opts.FetcherProbe = ProbeFetcherHTTP
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}

	a := &Agent{
		opts:       opts,
		log:        opts.Logger,
		insp:       opts.Inspector,
		wake:       make(chan struct{}, 1),
		active:     map[int64]*activeRun{},
		orphans:    map[int64]*orphan{},
		lockWarned: map[int64]bool{},
		hashSem:    make(chan struct{}, MaxConcurrentHashes),
		panelGID:   -1,

		healthWake:    make(chan struct{}, 1),
		pub:           newPublishState(),
		healthPending: map[string]bool{},
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, fmt.Errorf("agent: load config: %w", err)
	}
	a.stateDir, a.runDir = cfg.Global.StateDir, cfg.Global.RunDir
	if a.bootID, err = opts.BootID(); err != nil {
		return nil, fmt.Errorf("agent: boot id: %w", err)
	}
	if err := os.MkdirAll(a.stateDir, 0o750); err != nil {
		return nil, fmt.Errorf("agent: state dir: %w", err)
	}
	if fi, err := os.Stat(a.stateDir); err == nil && fi.Mode().Perm()&0o007 != 0 {
		a.log.Warn("state dir is accessible by other users; consider chmod o-rwx (the DB files themselves are kept 0640)",
			"dir", a.stateDir, "mode", fi.Mode().Perm().String())
	}
	// Single-instance guard, taken before the DB is migrated or recovered:
	// a second agent must not mark the first one's runs interrupted.
	il, err := lock.TryLock(filepath.Join(a.stateDir, InstanceLockName))
	if errors.Is(err, lock.ErrLocked) {
		return nil, fmt.Errorf("%w (%s)", ErrAlreadyRunning, a.stateDir)
	}
	if err != nil {
		return nil, fmt.Errorf("agent: instance lock: %w", err)
	}
	a.instLock = il
	st, err := store.Open(filepath.Join(a.stateDir, DBFileName), false)
	if err != nil {
		_ = il.Release()
		return nil, fmt.Errorf("agent: %w", err)
	}
	a.store = st
	a.enqueue = st.Enqueue
	a.limiter = lock.NewLimiter(limitsOf(cfg.Global))
	a.setConfig(cfg)
	return a, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

func limitsOf(g config.Global) lock.Limits {
	return lock.Limits{Global: g.Limits.MaxGlobal, PerVolume: g.Limits.MaxPerVolume, PerUpstream: g.Limits.MaxPerUpstream}
}

// Close closes the database and releases the instance lock. Run calls it on
// return; call it directly only for an Agent that is never run. It is safe
// to call more than once.
func (a *Agent) Close() error {
	var err error
	a.closeOnce.Do(func() {
		err = errors.Join(a.store.Close(), a.instLock.Release())
	})
	return err
}

// Store exposes the database (tests, status tooling).
func (a *Agent) Store() *store.Store { return a.store }

// Config returns the active configuration.
func (a *Agent) Config() *config.Config { return a.cfg.Load() }

func (a *Agent) now() time.Time { return a.opts.Now() }

// loadConfig loads the YAML files and applies the directory overrides.
func (a *Agent) loadConfig() (*config.Config, error) {
	cfg, err := a.opts.LoadConfig(a.opts.ConfigDir)
	if err != nil {
		return nil, err
	}
	if a.opts.StateDir != "" {
		cfg.Global.StateDir = a.opts.StateDir
	}
	if a.opts.RunDir != "" {
		cfg.Global.RunDir = a.opts.RunDir
	}
	return cfg, nil
}

func (a *Agent) setConfig(cfg *config.Config) {
	a.cfg.Store(cfg)
	a.cfgLoadedAt.Store(a.now().Unix())
	a.limiter.SetLimits(limitsOf(cfg.Global))
	a.refreshPanelAccess(cfg)
	a.setNotifier(cfg)
}

func (a *Agent) configError() string {
	a.cfgErrMu.Lock()
	defer a.cfgErrMu.Unlock()
	return a.cfgErr
}

func (a *Agent) setConfigError(s string) {
	a.cfgErrMu.Lock()
	a.cfgErr = s
	a.cfgErrMu.Unlock()
}

// ReloadResult describes a successful reload.
type ReloadResult struct {
	Changed  bool
	Warnings []string
}

// ReloadConfig re-reads the configuration. An invalid configuration is rejected
// (the error lists every problem) and the previous one stays active.
func (a *Agent) ReloadConfig(ctx context.Context) (ReloadResult, error) {
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()
	cfg, err := a.loadConfig()
	if err != nil {
		a.setConfigError(err.Error())
		a.log.Error("config reload rejected; keeping the previous config", "err", err)
		return ReloadResult{}, err
	}
	old := a.cfg.Load()
	var res ReloadResult
	if cfg.Global.StateDir != a.stateDir {
		res.Warnings = append(res.Warnings, fmt.Sprintf("state_dir change to %s needs an agent restart (still using %s)", cfg.Global.StateDir, a.stateDir))
		cfg.Global.StateDir = a.stateDir
	}
	if cfg.Global.RunDir != a.runDir {
		res.Warnings = append(res.Warnings, fmt.Sprintf("run_dir change to %s needs an agent restart (still using %s)", cfg.Global.RunDir, a.runDir))
		cfg.Global.RunDir = a.runDir
	}
	res.Changed = !reflect.DeepEqual(old.Global, cfg.Global) || !reflect.DeepEqual(old.Mirrors, cfg.Mirrors) ||
		!reflect.DeepEqual(old.OnDemand, cfg.OnDemand)
	a.setConfig(cfg)
	a.setConfigError("")
	if err := a.ensureMirrorStates(ctx, cfg); err != nil {
		a.log.Warn("reload: ensure mirror state", "err", err)
	}
	// rsyncd, fetcher (when the instant mirrors changed), nginx vhosts, site
	res.Warnings = append(res.Warnings, a.regenerate(ctx, !reflect.DeepEqual(old.OnDemand, cfg.OnDemand))...)
	a.log.Info("config reloaded", "mirrors", len(cfg.Mirrors), "ondemand", len(cfg.OnDemand), "changed", res.Changed, "shadow", cfg.Global.Shadow)
	a.nudge()
	return res, nil
}

func (a *Agent) ensureMirrorStates(ctx context.Context, cfg *config.Config) error {
	ids := make([]string, 0, len(cfg.Mirrors))
	for _, m := range cfg.Mirrors {
		ids = append(ids, m.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	return a.store.EnsureMirrorState(ctx, ids...)
}

// nudge wakes the worker loop without blocking.
func (a *Agent) nudge() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// Run starts recovery, the API server, the scheduler, the worker and the
// maintenance loops, and blocks until ctx is cancelled. Shutdown order: the
// API stops accepting, the loops stop, running syncs are interrupted
// (SIGTERM, then SIGKILL after stop_grace) and recorded as interrupted, then
// the database is closed. A clean shutdown returns nil.
func (a *Agent) Run(ctx context.Context) error {
	defer a.Close()
	a.startedAt = a.now()
	a.runCtx, a.cancelRuns = context.WithCancel(context.Background())
	defer a.cancelRuns()

	cfg := a.cfg.Load()
	if err := a.ensureMirrorStates(ctx, cfg); err != nil {
		return fmt.Errorf("agent: %w", err)
	}
	if err := a.recover(ctx); err != nil {
		return fmt.Errorf("agent: recovery: %w", err)
	}
	a.log.Info("agent started", "version", a.opts.Version, "boot_id", a.bootID, "state_dir", a.stateDir,
		"run_dir", a.runDir, "mirrors", len(cfg.Mirrors), "shadow", cfg.Global.Shadow)

	loopCtx, stopLoops := context.WithCancel(ctx)
	defer stopLoops()
	var loops sync.WaitGroup
	serverErr := make(chan error, 1)
	if a.opts.SocketPath != "-" {
		ln, err := a.listen(cfg)
		if err != nil {
			return fmt.Errorf("agent: %w", err)
		}
		srv := &agentapi.Server{Backend: a.Backend(), AllowUID: a.uidAllowed, Logger: a.log}
		loops.Add(1)
		go func() {
			defer loops.Done()
			if err := srv.ServeListener(loopCtx, ln); err != nil {
				serverErr <- err
			}
		}()
	}
	a.regenerate(loopCtx, false) // rsyncd, nginx vhosts and (via the site loop) the public site
	loops.Add(9)
	go func() { defer loops.Done(); a.fetcherLoop(loopCtx) }()
	go func() { defer loops.Done(); a.siteLoop(loopCtx) }()
	go func() { defer loops.Done(); a.statsLoop(loopCtx) }()
	go func() { defer loops.Done(); a.cacheLoop(loopCtx) }()
	go func() { defer loops.Done(); a.schedulerLoop(loopCtx) }()
	go func() { defer loops.Done(); a.workerLoop(loopCtx) }()
	go func() { defer loops.Done(); a.maintenanceLoop(loopCtx) }()
	go func() { defer loops.Done(); a.healthLoop(loopCtx) }()
	go func() { defer loops.Done(); a.volumeLoop(loopCtx) }()

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-serverErr:
		a.log.Error("api server failed; shutting down", "err", runErr)
	}
	a.log.Info("agent shutting down")
	stopLoops()
	loops.Wait()
	a.cancelRuns()
	a.workers.Wait()
	a.bg.Wait() // pending notifications (each bounded by its channel timeouts)
	a.log.Info("agent stopped")
	return runErr
}

func (a *Agent) socketPath(cfg *config.Config) string {
	if a.opts.SocketPath != "" {
		return a.opts.SocketPath
	}
	return filepath.Join(cfg.Global.RunDir, SocketName)
}

// listen creates the socket directory (0750) if needed and the socket
// (0660), and hands both to the panel user's group so the panel can
// connect (ARCHITECTURE §1: 0660 root:mirrord).
func (a *Agent) listen(cfg *config.Config) (*net.UnixListener, error) {
	path := a.socketPath(cfg)
	dir := filepath.Dir(path)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("socket dir: %w", err)
		}
		a.panelMu.Lock()
		a.sockDirMine = true
		a.panelMu.Unlock()
	}
	ln, err := agentapi.Listen(path)
	if err != nil {
		return nil, err
	}
	a.panelMu.Lock()
	a.sockPath = path
	a.panelGID = -1
	a.panelMu.Unlock()
	if err := a.refreshPanelAccess(cfg); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// uidAllowed is the API's peer-credential check; it reads the set computed
// by refreshPanelAccess.
func (a *Agent) uidAllowed(uid uint32) bool {
	p := a.allowed.Load()
	return p != nil && slices.Contains(*p, uid)
}

// panelLookup resolves a user name to uid and primary gid (a var for tests).
var panelLookup = func(name string) (uid, gid uint32, err error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, err
	}
	n, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("uid %q: %w", u.Uid, err)
	}
	g, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("gid %q: %w", u.Gid, err)
	}
	return uint32(n), uint32(g), nil
}

// refreshPanelAccess recomputes the allowed uids (0, the agent's own uid,
// the panel user's uid) and, when the API listens, gives the socket (and
// the socket directory if the agent created it) the panel user's primary
// group. It runs at start, on every config change and on every scheduler
// tick, so a panel user created after the agent started, or a changed
// panel_user, is picked up without a restart. A failing chown is returned
// (and recorded for status).
func (a *Agent) refreshPanelAccess(cfg *config.Config) error {
	uids := []uint32{0}
	if me := uint32(os.Getuid()); me != 0 {
		uids = append(uids, me)
	}
	gid := -1
	var problem string
	if a.opts.AllowedUIDs != nil {
		uids = append([]uint32(nil), a.opts.AllowedUIDs...)
	} else if puid, pgid, err := panelLookup(cfg.Global.PanelUser); err == nil {
		uids = append(uids, puid)
		gid = int(pgid)
	} else {
		problem = fmt.Sprintf("panel user %q not found (%v); the panel cannot reach the agent", cfg.Global.PanelUser, err)
	}
	a.allowed.Store(&uids)

	a.panelMu.Lock()
	defer a.panelMu.Unlock()
	var err error
	if gid >= 0 && a.sockPath != "" && gid != a.panelGID {
		if err = agentapi.SetSocketGroup(a.sockPath, gid); err == nil && a.sockDirMine {
			dir := filepath.Dir(a.sockPath)
			if err = os.Lchown(dir, -1, gid); err == nil {
				err = os.Chmod(dir, 0o750)
			}
			if err != nil {
				err = fmt.Errorf("socket dir %s: %w", dir, err)
			}
		}
		if err == nil {
			a.panelGID = gid
		} else {
			problem = fmt.Sprintf("cannot give the agent socket to the panel's group %d: %v", gid, err)
		}
	}
	if problem != a.panelErr {
		if problem != "" {
			a.log.Warn(problem)
		} else if a.panelErr != "" {
			a.log.Info("panel user resolved; the panel can reach the agent", "user", cfg.Global.PanelUser)
		}
		a.panelErr = problem
	}
	return err
}

// panelProblem is the current panel-access problem ("" = none).
func (a *Agent) panelProblem() string {
	a.panelMu.Lock()
	defer a.panelMu.Unlock()
	return a.panelErr
}
