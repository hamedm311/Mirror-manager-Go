package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
	"github.com/hamedm311/Mirror-manager-Go/internal/volume"
)

// runFetcher implements "mirrord fetcher": the instant-mirror miss handler.
// It refuses to run as root unless -allow-root. SIGHUP reloads the config
// (an invalid config is logged and the previous one kept); SIGTERM/SIGINT
// shut down.
func runFetcher(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("fetcher", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configDir := fs.String("config-dir", defaultConfigDir(), "config directory (mirrord.yaml, mirrors.yaml, ondemand.yaml)")
	stateDir := fs.String("state-dir", "", "override state_dir of mirrord.yaml (event log in <state_dir>/ondemand)")
	addr := fs.String("addr", "", "listen address, unix:/path or ip:port (default nginx.fetcher_addr of mirrord.yaml)")
	adminAddr := fs.String("admin-addr", fetcher.DefaultAdminAddr, `admin (purge) listen address, unix:/path (mode 0600) or loopback ip:port; "" disables`)
	secretFile := fs.String("admin-secret-file", "", "shared secret for the admin endpoint, mode 0600 (default <config-dir>/"+fetcher.AdminSecretFileName+")")
	allowRoot := fs.Bool("allow-root", false, "allow running as root (not recommended)")
	noMountCheck := fs.Bool("no-mount-check", false, "do not verify that instant-mirror roots are on mounted volumes (tests only)")
	debug := fs.Bool("debug", false, "debug logging")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: mirrord fetcher [-config-dir DIR] [-state-dir DIR] [-addr unix:PATH|HOST:PORT] [-admin-addr unix:PATH|HOST:PORT] [-admin-secret-file F] [-allow-root]")
		return 2
	}
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	if os.Geteuid() == 0 && !*allowRoot {
		log.Error("refusing to run as root; run as the fetch user (mirrord-fetch) or pass -allow-root")
		return 1
	}
	cfg, err := config.Load(*configDir)
	if err != nil {
		log.Error("load config", "err", err)
		return 1
	}
	listen := cfg.Global.Nginx.FetcherAddr
	if *addr != "" {
		listen = *addr
	}
	sd := cfg.Global.StateDir
	if *stateDir != "" {
		sd = *stateDir
	}

	sf := *secretFile
	if sf == "" {
		sf = filepath.Join(*configDir, fetcher.AdminSecretFileName)
	}
	if *adminAddr != "" {
		var aerr error
		if strings.HasPrefix(*adminAddr, config.UnixAddrPrefix) {
			_, _, aerr = config.SplitAddr(*adminAddr)
		} else {
			aerr = requireLoopback(*adminAddr)
		}
		if aerr != nil {
			log.Error("admin address", "err", aerr)
			return 2
		}
		if _, err = fetcher.ReadSecretFile(sf); err != nil { // fail fast; re-read on every change later
			log.Error("admin endpoint", "err", err)
			return 1
		}
	}

	events, err := fetcher.OpenEventLog(filepath.Join(sd, "ondemand", fetcher.EventLogName), 0, 0)
	if err != nil {
		log.Error("event log", "err", err)
		return 1
	}
	defer events.Close()
	var vols atomic.Pointer[[]config.Volume]
	vols.Store(&cfg.Global.Volumes)
	opts := fetcher.Options{EventLog: events, Logger: log}
	if !*noMountCheck {
		opts.RootCheck = volumeRootCheck(func() []config.Volume { return *vols.Load() }, volume.New())
	}
	f, err := fetcher.New(cfg.OnDemand, opts)
	if err != nil {
		log.Error("fetcher start failed", "err", err)
		return 1
	}
	defer f.Close()

	// reload re-reads the config (SIGHUP, or POST /admin/reload from the
	// agent after `ctl reload`); an invalid config keeps the previous one.
	var reloadMu sync.Mutex
	reload := func() (int, error) {
		reloadMu.Lock()
		defer reloadMu.Unlock()
		nc, err := config.Load(*configDir)
		if err == nil {
			err = f.Reload(nc.OnDemand)
		}
		if err != nil {
			return 0, err
		}
		vols.Store(&nc.Global.Volumes)
		if nc.Global.Nginx.FetcherAddr != cfg.Global.Nginx.FetcherAddr && *addr == "" {
			log.Warn("fetcher_addr changed; restart the fetcher to apply it")
		}
		return len(nc.OnDemand), nil
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hup:
				n, err := reload()
				if err != nil {
					log.Error("reload failed; keeping the previous config", "err", err)
					continue
				}
				log.Info("reloaded on SIGHUP", "instant_mirrors", n)
			}
		}
	}()

	servers := []*http.Server{{
		Addr: listen, Handler: f, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second,
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}}
	// Socket modes: nginx reaches the miss socket through the group of the
	// socket directory (tmpfiles: /run/mirrord-fetcher 2750 mirrord-fetch:nginx);
	// the admin socket is the fetch user's alone (the root agent connects).
	modes := []os.FileMode{0o660}
	if *adminAddr != "" {
		servers = append(servers, &http.Server{
			Addr: *adminAddr, Handler: f.NewAdminHandler(fetcher.AdminConfig{SecretFile: sf, Reload: reload}), ReadHeaderTimeout: 10 * time.Second,
			ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		})
		modes = append(modes, 0o600)
	}
	errc := make(chan error, len(servers))
	for i, s := range servers {
		ln, err := fetcherListen(s.Addr, modes[i])
		if err != nil {
			log.Error("listen", "addr", s.Addr, "err", err)
			return 1
		}
		if _, isTCP := ln.(*net.TCPListener); isTCP {
			log.Warn("listening on TCP: any local user can take this port while the fetcher is down; prefer unix:/run/mirrord-fetcher/*.sock", "addr", s.Addr)
		}
		log.Info("listening", "addr", ln.Addr().String())
		go func() { errc <- s.Serve(ln) }()
	}
	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errc:
	}
	f.Close() // abort downloads so handlers return promptly
	sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(sctx)
	}
	if runErr != nil && !errors.Is(runErr, http.ErrServerClosed) {
		log.Error("server failed", "err", runErr)
		return 1
	}
	return 0
}

// volumeRootCheck confirms that an instant-mirror root is on its volume and
// that the volume is really mounted (mountpoint in mountinfo, configured
// UUID), so an unmounted /mnt never fills the root filesystem. min_free is
// not checked here (it gates syncs, not cache hits).
func volumeRootCheck(vols func() []config.Volume, insp *volume.Inspector) func(root string) error {
	return func(root string) error {
		for _, v := range vols() {
			if config.Under(root, v.Mount) {
				v.MinFree = 0
				return insp.Preflight(v, root)
			}
		}
		return fmt.Errorf("%s is not under any configured volume", root)
	}
}

// fetcherListen listens on "unix:/path" (stale socket replaced, then
// chmod mode) or a literal ip:port.
func fetcherListen(addr string, mode os.FileMode) (net.Listener, error) {
	if !strings.HasPrefix(addr, config.UnixAddrPrefix) {
		return net.Listen("tcp", addr)
	}
	_, path, err := config.SplitAddr(addr)
	if err != nil {
		return nil, err
	}
	return listenUnix(path, mode)
}

// requireLoopback accepts only literal loopback listen addresses.
func requireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%q: %w", addr, err)
	}
	ip := net.ParseIP(host)
	if host == "localhost" || (ip != nil && ip.IsLoopback()) {
		return nil
	}
	return fmt.Errorf("%q is not a loopback address", addr)
}
