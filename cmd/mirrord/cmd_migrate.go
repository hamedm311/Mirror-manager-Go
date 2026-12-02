package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/legacy"
	"github.com/hamedm311/Mirror-manager-Go/internal/migrate"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

const migrateUsage = `usage: mirrord migrate <command> [flags]
  plan           compare the old crontab/DB with mirrors.yaml (schedule, argv, lock, path, enabled)
  shadow-report  compare the agent's shadow decisions with what the old system ran
  cutover-check  read-only preflight checklist before switching shadow off
Every command only reads. Exit status: 0 ok, 1 differences/failures found, 2 usage or input errors.`

// runMigrate implements "mirrord migrate …".
func runMigrate(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, migrateUsage)
		return 2
	}
	switch args[0] {
	case "plan":
		return runMigratePlan(args[1:], stdout, stderr)
	case "shadow-report":
		return runMigrateShadow(args[1:], stdout, stderr)
	case "cutover-check":
		return runMigrateCutover(args[1:], stdout, stderr)
	case "-h", "-help", "--help", "help":
		fmt.Fprintln(stdout, migrateUsage)
		return 0
	}
	fmt.Fprintf(stderr, "mirrord migrate: unknown command %q\n%s\n", args[0], migrateUsage)
	return 2
}

// listFlag collects a repeatable string flag.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

// durFlag is a duration flag that also accepts whole days and years ("7d",
// "1y"), like the durations of mirrord.yaml (config.ParseDuration).
type durFlag time.Duration

func (d *durFlag) String() string { return config.FormatDuration(time.Duration(*d)) }
func (d *durFlag) Set(v string) error {
	x, err := config.ParseDuration(v)
	if err != nil {
		return err
	}
	*d = durFlag(x)
	return nil
}

func loadConfigOrReport(dir string, stderr io.Writer) (*config.Config, bool) {
	cfg, err := config.Load(dir)
	if err != nil {
		fmt.Fprintf(stderr, "config in %s is INVALID:\n", dir)
		for _, e := range flattenErrors(err) {
			fmt.Fprintf(stderr, "  - %v\n", e)
		}
		return nil, false
	}
	return cfg, true
}

func runMigratePlan(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("migrate plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", defaultConfigDir(), "mirrord config directory")
	oldDB := fs.String("old-db", "", "old mirror-manager SQLite DB (opened read-only)")
	crontab := fs.String("crontab", "", "saved copy of the old root crontab (e.g. crontab -l > file)")
	cronTZ := fs.String("cron-tz", "UTC", "time zone cron evaluates the crontab in (the old host's local zone)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || (*oldDB == "" && *crontab == "") {
		fmt.Fprintln(stderr, "usage: mirrord migrate plan [-dir DIR] [-old-db FILE] [-crontab FILE] [-cron-tz ZONE]  (at least one of -old-db, -crontab)")
		return 2
	}
	loc, err := time.LoadLocation(*cronTZ)
	if err != nil {
		fmt.Fprintf(stderr, "migrate plan: -cron-tz: %v\n", err)
		return 2
	}
	cfg, ok := loadConfigOrReport(*dir, stderr)
	if !ok {
		return 2
	}
	in := migrate.PlanInput{Config: cfg, CronLocation: loc}
	if *oldDB != "" {
		if in.Tasks, err = legacy.ReadTasks(*oldDB); err != nil {
			fmt.Fprintf(stderr, "migrate plan: %v\n", err)
			return 2
		}
		in.HaveDB = true
	}
	if *crontab != "" {
		if in.Cron, err = legacy.ReadCrontab(*crontab); err != nil {
			fmt.Fprintf(stderr, "migrate plan: %v\n", err)
			return 2
		}
		in.HaveCron = true
	}
	res := migrate.Plan(in)
	res.Write(stdout)
	if res.Unexpected() > 0 {
		return 1
	}
	return 0
}

func runMigrateShadow(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("migrate shadow-report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", defaultConfigDir(), "mirrord config directory")
	dbPath := fs.String("db", "", "mirrord.db (default <state_dir>/mirrord.db; opened read-only)")
	oldDB := fs.String("old-db", "", "old mirror-manager SQLite DB: its jobs table (opened read-only)")
	var cronLogs listFlag
	fs.Var(&cronLogs, "cron-log", "cron log with CMD lines (syslog, /var/log/cron, journalctl -u cron output); repeatable")
	cronTZ := fs.String("cron-tz", "UTC", "time zone of classic syslog timestamps in -cron-log")
	since := durFlag(7 * 24 * time.Hour)
	fs.Var(&since, "since", "window length ending at -to (e.g. 7d, 168h)")
	toFlag := fs.String("to", "", "window end, RFC 3339 (default now)")
	fromFlag := fs.String("from", "", "window start, RFC 3339 (overrides -since)")
	tol := durFlag(migrate.DefaultTolerance)
	fs.Var(&tol, "tolerance", "max distance between a shadow decision and the old run it pairs with")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || (*oldDB == "" && len(cronLogs) == 0) {
		fmt.Fprintln(stderr, "usage: mirrord migrate shadow-report [-dir DIR] [-db FILE] [-old-db FILE] [-cron-log FILE]… [-since 7d|168h | -from T] [-to T] [-tolerance 1h]  (at least one of -old-db, -cron-log)")
		return 2
	}
	loc, err := time.LoadLocation(*cronTZ)
	if err != nil {
		fmt.Fprintf(stderr, "migrate shadow-report: -cron-tz: %v\n", err)
		return 2
	}
	to := time.Now().UTC()
	if *toFlag != "" {
		if to, err = time.Parse(time.RFC3339, *toFlag); err != nil {
			fmt.Fprintf(stderr, "migrate shadow-report: -to: %v\n", err)
			return 2
		}
	}
	from := to.Add(-time.Duration(since))
	if *fromFlag != "" {
		if from, err = time.Parse(time.RFC3339, *fromFlag); err != nil {
			fmt.Fprintf(stderr, "migrate shadow-report: -from: %v\n", err)
			return 2
		}
	}
	if !from.Before(to) {
		fmt.Fprintln(stderr, "migrate shadow-report: empty window (-from must be before -to)")
		return 2
	}
	cfg, ok := loadConfigOrReport(*dir, stderr)
	if !ok {
		return 2
	}
	p := *dbPath
	if p == "" {
		p = filepath.Join(cfg.Global.StateDir, "mirrord.db")
	}
	st, err := store.Open(p, true)
	if err != nil {
		fmt.Fprintf(stderr, "migrate shadow-report: %v\n", err)
		return 2
	}
	defer st.Close()
	runs, err := st.ListQueuedBetween(context.Background(), from.Unix(), to.Unix(), store.TriggerShadow)
	if err != nil {
		fmt.Fprintf(stderr, "migrate shadow-report: %v\n", err)
		return 2
	}
	in := migrate.ShadowInput{Config: cfg, Shadow: runs, From: from, To: to, Tolerance: time.Duration(tol)}
	if *oldDB != "" {
		if in.Tasks, err = legacy.ReadTasks(*oldDB); err == nil {
			in.Jobs, err = legacy.ReadJobs(*oldDB, from, to)
		}
		if err != nil {
			fmt.Fprintf(stderr, "migrate shadow-report: %v\n", err)
			return 2
		}
	}
	for _, f := range cronLogs {
		fh, err := os.Open(f)
		if err != nil {
			fmt.Fprintf(stderr, "migrate shadow-report: %v\n", err)
			return 2
		}
		cr, err := migrate.ParseCronLog(fh, loc, to)
		fh.Close()
		if err != nil {
			fmt.Fprintf(stderr, "migrate shadow-report: %s: %v\n", f, err)
			return 2
		}
		in.CronRuns = append(in.CronRuns, cr...)
	}
	res := migrate.ShadowReport(in)
	res.Write(stdout)
	if res.Problems() > 0 {
		return 1
	}
	return 0
}

func runMigrateCutover(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("migrate cutover-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", defaultConfigDir(), "mirrord config directory")
	stateDir := fs.String("state-dir", "", "override state_dir of mirrord.yaml")
	var crontabs listFlag
	fs.Var(&crontabs, "crontab", `crontab file to inspect (repeatable; default the root crontab; "none" skips)`)
	secret := fs.String("fetcher-secret", "", "fetcher admin secret (default <dir>/fetcher-admin.secret)")
	oldDB := fs.String("old-db", "", "old mirror-manager SQLite DB (read-only): FAIL for a mirror mirrord runs live that is still enabled there")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: mirrord migrate cutover-check [-dir DIR] [-state-dir DIR] [-crontab FILE|none]… [-fetcher-secret FILE] [-old-db FILE]")
		return 2
	}
	o := migrate.CutoverOptions{ConfigDir: *dir, StateDir: *stateDir, FetcherSecret: *secret, OldDB: *oldDB}
	switch {
	case len(crontabs) == 1 && crontabs[0] == "none":
		o.Crontabs = []string{}
	case len(crontabs) > 0:
		o.Crontabs = crontabs
	}
	cs := migrate.Cutover(o)
	migrate.WriteChecks(stdout, cs)
	if migrate.Failed(cs) {
		return 1
	}
	return 0
}
