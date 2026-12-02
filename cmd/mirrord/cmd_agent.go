package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/hamedm311/Mirror-manager-Go/internal/agent"
)

// runAgent implements "mirrord agent [-config-dir D] [-state-dir D] [-run-dir D]".
// SIGTERM/SIGINT shut down gracefully (exit 0); SIGHUP reloads the config.
func runAgent(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configDir := fs.String("config-dir", defaultConfigDir(), "config directory (mirrord.yaml, mirrors.yaml, ondemand.yaml)")
	stateDir := fs.String("state-dir", "", "override state_dir of mirrord.yaml")
	runDir := fs.String("run-dir", "", "override run_dir of mirrord.yaml")
	socket := fs.String("socket", "", "API socket path (default <run_dir>/agent.sock)")
	debug := fs.Bool("debug", false, "debug logging")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: mirrord agent [-config-dir DIR] [-state-dir DIR] [-run-dir DIR] [-socket PATH]")
		return 2
	}
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	a, err := agent.New(agent.Options{
		ConfigDir: *configDir, StateDir: *stateDir, RunDir: *runDir, SocketPath: *socket,
		Version: version, Logger: log,
	})
	if err != nil {
		log.Error("agent start failed", "err", err)
		return 1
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
				if _, err := a.ReloadConfig(ctx); err == nil {
					log.Info("reloaded on SIGHUP")
				}
			}
		}
	}()
	if err := a.Run(ctx); err != nil {
		log.Error("agent failed", "err", err)
		return 1
	}
	return 0
}
