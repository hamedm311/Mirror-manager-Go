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
	"net/netip"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/panel"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// defaultPanelSocket is where nginx reaches the panel.
const defaultPanelSocket = "/run/mirrord-panel/panel.sock"

// runPanel implements "mirrord panel": the admin web UI. It opens the DB
// read-only, sends every mutation to the agent socket, and listens on a unix
// socket (nginx proxies to it, setting X-Real-IP) or a loopback TCP address.
// It refuses to run as root unless -allow-root. The config files are
// re-read automatically when they change.
func runPanel(args []string, stderr io.Writer) int {
	return runPanelCtx(context.Background(), args, stderr, nil)
}

// runPanelCtx is runPanel with a parent context (tests) and an optional
// callback receiving the bound listen address.
func runPanelCtx(parent context.Context, args []string, stderr io.Writer, ready func(addr string)) int {
	fs := flag.NewFlagSet("panel", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configDir := fs.String("config-dir", defaultConfigDir(), "config directory (mirrord.yaml, mirrors.yaml, ondemand.yaml)")
	stateDir := fs.String("state-dir", "", "override state_dir of mirrord.yaml (database and run logs)")
	dbPath := fs.String("db", "", "database file (default <state_dir>/mirrord.db), opened read-only")
	socket := fs.String("agent-socket", defaultSocket(), "agent API socket")
	listen := fs.String("listen", defaultPanelSocket, "unix socket path (absolute) or loopback HOST:PORT")
	ipHeader := fs.String("ip-header", "X-Real-IP", "header carrying the client IP set by the reverse proxy")
	proxyUser := fs.String("proxy-user", "nginx", `unix listener: user of the reverse proxy (nginx workers) whose -ip-header is trusted; "" trusts nobody`)
	trustedProxy := fs.String("trusted-proxy", "", "TCP listener: comma-separated peer IPs whose -ip-header is trusted (default none)")
	allowRoot := fs.Bool("allow-root", false, "allow running as root (not recommended)")
	debug := fs.Bool("debug", false, "debug logging")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: mirrord panel [-config-dir DIR] [-state-dir DIR] [-db FILE] [-agent-socket PATH] [-listen PATH|HOST:PORT] [-proxy-user USER] [-trusted-proxy IP,…] [-allow-root]")
		return 2
	}
	var trusted []netip.Addr
	for _, f := range strings.Split(*trustedProxy, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		a, err := netip.ParseAddr(f)
		if err != nil {
			fmt.Fprintf(stderr, "mirrord panel: -trusted-proxy %q: %v\n", f, err)
			return 2
		}
		trusted = append(trusted, a.Unmap())
	}
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level}))

	if os.Geteuid() == 0 && !*allowRoot {
		log.Error("refusing to run as root; run as the panel user (mirrord-panel) or pass -allow-root")
		return 1
	}
	cfg, err := config.Load(*configDir)
	if err != nil {
		log.Error("load config", "err", err)
		return 1
	}
	sd := cfg.Global.StateDir
	if *stateDir != "" {
		sd = *stateDir
	}
	db := *dbPath
	if db == "" {
		db = filepath.Join(sd, "mirrord.db")
	}
	st, err := store.Open(db, true)
	if err != nil {
		log.Error("open database read-only", "path", db, "err", err)
		return 1
	}
	defer st.Close()
	client := agentapi.NewClient(*socket)
	defer client.Close()

	var proxyUIDs []int
	if *proxyUser != "" && strings.HasPrefix(*listen, "/") {
		u, err := user.Lookup(*proxyUser)
		if err != nil {
			log.Error("-proxy-user: the reverse proxy's user is needed to trust its client-IP header; pass -proxy-user USER, or \"\" to trust nobody", "user", *proxyUser, "err", err)
			return 1
		}
		uid, err := strconv.Atoi(u.Uid)
		if err != nil {
			log.Error("-proxy-user", "user", *proxyUser, "err", err)
			return 1
		}
		proxyUIDs = []int{uid}
	}
	srv, err := panel.New(panel.Options{
		ConfigDir: *configDir, Store: st, Agent: client, StateDir: sd, Logger: log,
		Version: version, TrustedIPHeader: *ipHeader, ProxyUIDs: proxyUIDs, TrustedProxies: trusted,
	})
	if err != nil {
		log.Error("panel start failed", "err", err)
		return 1
	}
	ln, err := panelListen(*listen)
	if err != nil {
		log.Error("listen", "addr", *listen, "err", err)
		return 1
	}
	hs := &http.Server{
		Handler:           srv.Handler(),
		ConnContext:       panel.ConnContext,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      3 * time.Minute, // live log streams extend their own deadline
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	ctx, stop := signal.NotifyContext(parent, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()
	log.Info("panel listening", "addr", ln.Addr().String(), "agent_socket", *socket, "db", db)
	if ready != nil {
		ready(ln.Addr().String())
	}
	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errc:
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		hs.Close()
	}
	if runErr != nil && !errors.Is(runErr, http.ErrServerClosed) {
		log.Error("server failed", "err", runErr)
		return 1
	}
	log.Info("panel stopped")
	return 0
}

// panelListen listens on an absolute unix socket path (mode 0660, a stale
// socket is replaced, any other file is refused) or a loopback TCP address.
func panelListen(addr string) (net.Listener, error) {
	if !strings.HasPrefix(addr, "/") {
		if err := requireLoopback(addr); err != nil {
			return nil, err
		}
		return net.Listen("tcp", addr)
	}
	return listenUnix(addr, 0o660)
}

// listenUnix listens on the socket path addr and chmods it to mode. A stale
// socket is replaced; a live one ("in use") or any other file is refused.
func listenUnix(addr string, mode os.FileMode) (net.Listener, error) {
	if fi, err := os.Lstat(addr); err == nil {
		if fi.Mode().Type() != os.ModeSocket {
			return nil, fmt.Errorf("%s exists and is not a socket", addr)
		}
		if c, err := net.DialTimeout("unix", addr, 500*time.Millisecond); err == nil {
			c.Close()
			return nil, fmt.Errorf("%s is in use", addr)
		}
		if err := os.Remove(addr); err != nil {
			return nil, fmt.Errorf("remove stale socket: %w", err)
		}
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: addr, Net: "unix"})
	if err != nil {
		return nil, err
	}
	ln.SetUnlinkOnClose(true)
	if err := os.Chmod(addr, mode); err != nil {
		ln.Close()
		return nil, fmt.Errorf("chmod %s: %w", addr, err)
	}
	return ln, nil
}
