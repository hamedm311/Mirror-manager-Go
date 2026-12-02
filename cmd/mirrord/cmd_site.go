package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/agent"
	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/site"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// runSite implements "mirrord site build": a one-shot public site build
// (the agent also builds after syncs and on reload). The database is opened
// read-only for health, sizes and sync times; without it the site is built
// with unknown live data. In shadow mode the old system still owns the
// webroot, so (like the agent) it refuses to write the configured webroot
// unless -webroot points elsewhere or -force is given.
// Exit 0 on success, 1 on failure, 2 on usage.
func runSite(args []string, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintln(stderr, "usage: mirrord site build [-config-dir DIR] [-state-dir DIR] [-run-dir DIR] [-webroot DIR] [-data FILE] [-force]")
		return 2
	}
	if len(args) == 0 || args[0] != "build" {
		return usage()
	}
	fset := flag.NewFlagSet("site build", flag.ContinueOnError)
	fset.SetOutput(stderr)
	configDir := fset.String("config-dir", defaultConfigDir(), "config directory")
	stateDir := fset.String("state-dir", "", "override state_dir of mirrord.yaml (database location)")
	runDir := fset.String("run-dir", "", "override run_dir of mirrord.yaml (build lock location)")
	webroot := fset.String("webroot", "", "override webroot of mirrord.yaml")
	dataFile := fset.String("data", "", "override site.data_file of mirrord.yaml")
	force := fset.Bool("force", false, "write the configured webroot even in shadow mode (the old system still publishes it)")
	if err := fset.Parse(args[1:]); err != nil {
		return 2
	}
	if fset.NArg() != 0 {
		return usage()
	}
	cfg, err := config.Load(*configDir)
	if err != nil {
		fmt.Fprintf(stderr, "mirrord site build: %v\n", err)
		return 1
	}
	if cfg.Global.Shadow && !*force && (*webroot == "" || filepath.Clean(*webroot) == filepath.Clean(cfg.Global.Webroot)) {
		fmt.Fprintf(stderr, "mirrord site build: shadow mode: the old system still owns %s; preview with -webroot DIR, or pass -force\n", cfg.Global.Webroot)
		return 1
	}
	if *stateDir != "" {
		cfg.Global.StateDir = *stateDir
	}
	if *runDir != "" {
		cfg.Global.RunDir = *runDir
	}
	if *dataFile == "" {
		*dataFile = cfg.Global.Site.DataFile
	}
	data, err := site.LoadData(*dataFile)
	if err != nil {
		fmt.Fprintf(stderr, "mirrord site build: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	now := time.Now()
	live := map[string]site.Live{}
	dbPath := filepath.Join(cfg.Global.StateDir, agent.DBFileName)
	if _, err := os.Stat(dbPath); errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(stderr, "mirrord site build: warning: no database at %s; health and sync times are unknown\n", dbPath)
	} else if st, err := store.Open(dbPath, true); err != nil {
		fmt.Fprintf(stderr, "mirrord site build: warning: %v; health and sync times are unknown\n", err)
	} else {
		live, err = site.LiveFromStore(ctx, st, cfg, now)
		st.Close()
		if err != nil {
			fmt.Fprintf(stderr, "mirrord site build: %v\n", err)
			return 1
		}
	}
	res, err := site.Build(ctx, site.Input{Config: cfg, Data: data, Live: live, Now: now}, site.Options{Webroot: *webroot})
	if err != nil {
		fmt.Fprintf(stderr, "mirrord site build: %v\n", err)
		return 1
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", w)
	}
	root := *webroot
	if root == "" {
		root = cfg.Global.Webroot
	}
	fmt.Fprintf(stdout, "site built in %s: %d files written, %d unchanged, %d symlinks created\n",
		root, len(res.Written), res.Unchanged, len(res.Symlinks))
	return 0
}
