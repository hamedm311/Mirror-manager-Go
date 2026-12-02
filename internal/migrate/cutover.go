package migrate

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/legacy"
	"github.com/hamedm311/Mirror-manager-Go/internal/notify"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
	"github.com/hamedm311/Mirror-manager-Go/internal/volume"
)

// Check results.
const (
	Pass = "PASS"
	Warn = "WARN"
	Fail = "FAIL"
	Info = "INFO"
)

// Check is one line of the cut-over checklist.
type Check struct {
	Name    string // check family, e.g. "volume"
	Subject string // what it is about, e.g. "mnt2"
	Status  string // PASS|WARN|FAIL|INFO
	Detail  string
}

// Account is a resolved system user.
type Account struct {
	UID, GID int
	Groups   []int // supplementary + primary group ids
}

// CutoverOptions configure Cutover. Zero values select production defaults.
type CutoverOptions struct {
	ConfigDir string // required
	StateDir  string // overrides state_dir of mirrord.yaml
	// Crontabs are the crontab files to inspect; nil = the first existing
	// of legacy.DefaultCrontabs; an empty non-nil slice skips the check.
	Crontabs      []string
	FetcherSecret string // default <ConfigDir>/fetcher-admin.secret
	// OldDB is the old mirror-manager SQLite DB (read-only); "" skips the
	// check that no mirror mirrord runs live is still enabled there.
	OldDB      string
	Inspector  *volume.Inspector
	LookupUser func(name string) (Account, error) // default os/user
	// WalkMax bounds the directories visited under each instant-mirror
	// root (default 200000).
	WalkMax int
}

// DefaultWalkMax bounds the ownership walk of each instant-mirror root.
const DefaultWalkMax = 200000

func lookupUser(name string) (Account, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return Account{}, err
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err := errors.Join(err1, err2); err != nil {
		return Account{}, err
	}
	a := Account{UID: uid, GID: gid, Groups: []int{gid}}
	if gs, err := u.GroupIds(); err == nil {
		for _, g := range gs {
			if n, err := strconv.Atoi(g); err == nil && !slices.Contains(a.Groups, n) {
				a.Groups = append(a.Groups, n)
			}
		}
	}
	return a, nil
}

// Cutover runs the read-only cut-over checklist. It never writes, locks or
// creates anything.
func Cutover(o CutoverOptions) []Check {
	if o.Inspector == nil {
		o.Inspector = volume.New()
	}
	if o.LookupUser == nil {
		o.LookupUser = lookupUser
	}
	if o.WalkMax <= 0 {
		o.WalkMax = DefaultWalkMax
	}
	if o.FetcherSecret == "" {
		o.FetcherSecret = filepath.Join(o.ConfigDir, fetcher.AdminSecretFileName)
	}
	var out []Check
	add := func(name, subject, status, format string, a ...any) {
		out = append(out, Check{Name: name, Subject: subject, Status: status, Detail: fmt.Sprintf(format, a...)})
	}

	cfg, err := config.Load(o.ConfigDir)
	if err != nil {
		add("config", o.ConfigDir, Fail, "invalid: %v", strings.ReplaceAll(err.Error(), "\n", "; "))
		return out
	}
	add("config", o.ConfigDir, Pass, "%d mirrors, %d instant mirrors, %d volumes", len(cfg.Mirrors), len(cfg.OnDemand), len(cfg.Global.Volumes))
	if cfg.Global.Shadow {
		add("mode", "shadow", Info, "shadow: true — the agent executes nothing; set shadow: false at cut-over")
	} else {
		add("mode", "shadow", Info, "shadow: false — the agent runs enabled mirrors")
	}

	// Volumes: mounted, and the filesystem UUID is the configured one.
	for _, v := range cfg.Global.Volumes {
		s := o.Inspector.Sample(v)
		switch {
		case !s.Mounted || errors.Is(s.Err, volume.ErrNotMounted) || errors.Is(s.Err, volume.ErrWrongFilesystem):
			add("volume", v.ID, Fail, "%s: %s", v.Mount, orDash(s.Detail))
		case v.UUID == "":
			add("volume", v.ID, Warn, "%s mounted (UUID %s) but no uuid configured: only the mountpoint is checked", v.Mount, orDash(s.UUID))
		case !strings.EqualFold(s.UUID, v.UUID):
			add("volume", v.ID, Fail, "%s has UUID %s, configured %s", v.Mount, orDash(s.UUID), v.UUID)
		case !s.OK:
			add("volume", v.ID, Warn, "%s UUID ok, but: %s", v.Mount, s.Detail)
		case len(s.MissingOpts) > 0:
			add("volume", v.ID, Warn, "%s mounted, UUID %s, but without %s: upstream content could plant setuid files or device nodes; add nosuid,nodev to its fstab line",
				v.Mount, s.UUID, strings.Join(s.MissingOpts, ","))
		default:
			add("volume", v.ID, Pass, "%s mounted, UUID %s", v.Mount, s.UUID)
		}
	}

	// Legacy lock files and scripts.
	for _, m := range cfg.Mirrors {
		if m.LegacyLock != "" {
			fi, err := os.Lstat(m.LegacyLock)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				add("legacy-lock", m.ID, Warn, "%s does not exist: cron has not run since boot or the path is wrong (mirrord would create it)", m.LegacyLock)
			case err != nil:
				add("legacy-lock", m.ID, Fail, "%v", err)
			case !fi.Mode().IsRegular():
				add("legacy-lock", m.ID, Fail, "%s is not a regular file (%s)", m.LegacyLock, fi.Mode().Type())
			default:
				add("legacy-lock", m.ID, Pass, "%s present", m.LegacyLock)
			}
		}
		if isScript(m) {
			st, d := checkScript(m.Script)
			add("script", m.ID, st, "%s", d)
		}
	}

	// Instant-mirror trees must be writable by the fetch user.
	if len(cfg.OnDemand) > 0 {
		acct, err := o.LookupUser(cfg.Global.FetchUser)
		if err != nil {
			add("ondemand-owner", cfg.Global.FetchUser, Fail, "fetch user %q: %v", cfg.Global.FetchUser, err)
		} else {
			roots := map[string]bool{}
			for _, od := range cfg.OnDemand {
				if roots[od.Root] {
					continue
				}
				roots[od.Root] = true
				st, d := checkTree(od.Root, acct, o.WalkMax)
				add("ondemand-owner", od.ID, st, "%s", d)
			}
		}
		if _, err := fetcher.ReadSecretFile(o.FetcherSecret); err != nil {
			add("secret", "fetcher-admin", Fail, "%v", err)
		} else if acct, aerr := o.LookupUser(cfg.Global.FetchUser); aerr == nil && !ownedBy(o.FetcherSecret, acct.UID) {
			add("secret", "fetcher-admin", Fail, "%s must be owned by %s (the fetcher reads it)", o.FetcherSecret, cfg.Global.FetchUser)
		} else {
			add("secret", "fetcher-admin", Pass, "%s mode 0600, length ok", o.FetcherSecret)
		}
	}

	// Panel access to the DB: the files belong to the panel user's group.
	stateDir := cfg.Global.StateDir
	if o.StateDir != "" {
		stateDir = o.StateDir
	}
	out = append(out, checkDBGroup(filepath.Join(stateDir, "mirrord.db"), cfg.Global.PanelUser, o.LookupUser)...)

	// Notification and signing secrets.
	if t := cfg.Global.Notify.Telegram; t != nil {
		st, d := secretStatus(t.TokenFile)
		add("secret", "telegram", st, "%s", d)
	}
	if s := cfg.Global.Notify.SMTP; s != nil && s.PasswordFile != "" {
		st, d := secretStatus(s.PasswordFile)
		add("secret", "smtp", st, "%s", d)
	}
	if k := cfg.Global.Site.SignKey; k != "" {
		st, d := secretStatus(k)
		add("secret", "site-sign-key", st, "%s", d)
	}
	if cfg.Global.Notify.Telegram == nil && cfg.Global.Notify.SMTP == nil {
		add("secret", "notify", Warn, "no notification channel configured: nobody hears about failures")
	}

	out = append(out, checkCron(o.Crontabs, cfg)...)
	if o.OldDB != "" {
		out = append(out, checkOldTasks(o.OldDB, cfg)...)
	}
	return out
}

// checkOldTasks fails for every mirror mirrord runs live (enabled, not
// shadow) whose old DB task is still enabled and not paused: the old
// scheduler/worker would run it too, and its worker takes no flock.
// Tasks are paired with mirrors like `migrate plan` (same directory or
// script, else the import-legacy id).
func checkOldTasks(path string, cfg *config.Config) []Check {
	tasks, err := legacy.ReadTasks(path)
	if err != nil {
		return []Check{{Name: "old-db", Subject: path, Status: Fail, Detail: "cannot read: " + err.Error()}}
	}
	taskBy, taskByID := map[string]int{}, map[string]int{}
	for i, t := range tasks {
		if _, dup := taskBy[t.Key()]; !dup {
			taskBy[t.Key()] = i
		}
		taskByID[t.ID] = i
	}
	var out []Check
	live := 0
	for _, m := range cfg.Mirrors {
		ti, ok := taskBy[mirrorKey(m)]
		if !ok {
			ti, ok = taskByID[m.ID]
		}
		if !ok {
			continue
		}
		t := tasks[ti]
		if !t.Enabled || t.Paused {
			continue
		}
		if m.Enabled && !cfg.Global.Shadow {
			live++
			out = append(out, Check{Name: "old-db", Subject: m.ID, Status: Fail,
				Detail: fmt.Sprintf("old task %q is enabled and mirrord runs %s live; the old worker takes no shared lock: disable it in the old panel", t.TaskName, m.ID)})
		}
	}
	out = append(out, Check{Name: "old-db", Subject: path, Status: Info,
		Detail: fmt.Sprintf("%d old tasks, %d enabled there while mirrord runs them live", len(tasks), live)})
	return out
}

func checkScript(p string) (string, string) {
	fi, err := os.Stat(p)
	if err != nil {
		return Fail, err.Error()
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return Fail, p + " is not an executable file (mirrord runs it directly: chmod +x)"
	}
	f, err := os.Open(p)
	if err != nil {
		return Fail, err.Error()
	}
	defer f.Close()
	head := make([]byte, 2)
	if n, _ := io.ReadFull(f, head); n < 2 || string(head) != "#!" {
		return Fail, p + " has no #! line (it was run as `/bin/sh script`; add #!/bin/sh)"
	}
	return Pass, p + " executable with a shebang"
}

func secretStatus(p string) (string, string) {
	if _, err := notify.ReadSecret(p); err != nil {
		return Fail, err.Error()
	}
	return Pass, p + " mode 0600"
}

func ownedBy(p string, uid int) bool {
	fi, err := os.Lstat(p)
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

// writableBy reports whether a can create entries in directory fi.
func writableBy(fi fs.FileInfo, a Account) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	perm := fi.Mode().Perm()
	switch {
	case a.UID == 0:
		return true
	case int(st.Uid) == a.UID:
		return perm&0o300 == 0o300
	case slices.Contains(a.Groups, int(st.Gid)):
		return perm&0o030 == 0o030
	}
	return perm&0o003 == 0o003
}

// checkTree walks the directories under root (never following symlinks,
// at most max) and fails if the account cannot write into any of them.
func checkTree(root string, a Account, max int) (string, string) {
	fi, err := os.Lstat(root)
	if err != nil {
		return Fail, fmt.Sprintf("root %s: %v", root, err)
	}
	if !fi.IsDir() {
		return Fail, fmt.Sprintf("root %s is not a directory", root)
	}
	var seen, bad int
	var first string
	truncated := false
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if bad++; first == "" {
				first = p + " (" + err.Error() + ")"
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if seen++; seen > max {
			truncated = true
			return filepath.SkipAll
		}
		info, err := d.Info()
		if err != nil || !writableBy(info, a) {
			if bad++; first == "" {
				first = p
			}
		}
		return nil
	})
	scope := fmt.Sprintf("%d dirs", min(seen, max))
	if truncated {
		scope += " (walk truncated)"
	}
	if bad > 0 {
		return Fail, fmt.Sprintf("%s: %d of %s not writable by uid %d, first %s (chown -R the fetch user)", root, bad, scope, a.UID, first)
	}
	st := Pass
	if truncated {
		st = Warn
	}
	return st, fmt.Sprintf("%s: %s writable by uid %d", root, scope, a.UID)
}

// checkDBGroup checks that mirrord.db and its -wal/-shm belong to the
// panel user's primary group, are group-readable and not world-accessible.
func checkDBGroup(db, panelUser string, lookup func(string) (Account, error)) []Check {
	c := Check{Name: "db-group", Subject: filepath.Base(db)}
	acct, err := lookup(panelUser)
	if err != nil {
		c.Status, c.Detail = Fail, fmt.Sprintf("panel user %q: %v", panelUser, err)
		return []Check{c}
	}
	if _, err := os.Lstat(db); errors.Is(err, fs.ErrNotExist) {
		c.Status, c.Detail = Warn, db+" does not exist yet (the agent creates it; then chgrp it to the panel's group)"
		return []Check{c}
	}
	var problems []string
	for _, p := range []string{db, db + "-wal", db + "-shm"} {
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) && p != db {
			continue
		}
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		perm := fi.Mode().Perm()
		if int(st.Gid) != acct.GID {
			problems = append(problems, fmt.Sprintf("%s group %d, want %d (%s's group)", filepath.Base(p), st.Gid, acct.GID, panelUser))
		}
		if perm&0o040 == 0 || perm&0o007 != 0 {
			problems = append(problems, fmt.Sprintf("%s mode %04o, want 0640", filepath.Base(p), perm))
		}
	}
	if len(problems) > 0 {
		c.Status, c.Detail = Fail, strings.Join(problems, "; ")
	} else {
		c.Status, c.Detail = Pass, fmt.Sprintf("%s group %d (%s), mode 0640", db, acct.GID, panelUser)
	}
	return []Check{c}
}

// checkCron warns about crontab lines that still sync a mirror. A line for
// a mirror mirrord runs (enabled, not shadow) without the shared flock is
// a failure: both would sync the same tree at once.
func checkCron(files []string, cfg *config.Config) []Check {
	if files == nil {
		if p := legacy.FindCrontab(); p != "" {
			files = []string{p}
		} else {
			return []Check{{Name: "cron", Subject: "crontab", Status: Info, Detail: "no root crontab found (" + strings.Join(legacy.DefaultCrontabs, ", ") + ")"}}
		}
	}
	byKey := map[string]config.Mirror{}
	for _, m := range cfg.Mirrors {
		byKey[mirrorKey(m)] = m
	}
	var out []Check
	for _, f := range files {
		entries, err := legacy.ReadCrontab(f)
		if err != nil {
			out = append(out, Check{Name: "cron", Subject: f, Status: Warn, Detail: "cannot read: " + err.Error()})
			continue
		}
		active, commented := 0, 0
		for _, e := range entries {
			if e.Commented {
				commented++
				continue
			}
			active++
			subj := fmt.Sprintf("%s:%d", filepath.Base(f), e.Line)
			m, ok := byKey[e.Key()]
			switch {
			case !ok:
				out = append(out, Check{Name: "cron", Subject: subj, Status: Warn,
					Detail: "active sync line for " + strings.SplitN(e.Key(), ":", 2)[1] + ", which no mirror in mirrors.yaml syncs"})
			case m.Enabled && !cfg.Global.Shadow && (e.LegacyLock == "" || e.LegacyLock != m.LegacyLock):
				out = append(out, Check{Name: "cron", Subject: subj, Status: Fail,
					Detail: fmt.Sprintf("still active for %s, which mirrord runs, and they share no flock: comment the line out", m.ID)})
			default:
				out = append(out, Check{Name: "cron", Subject: subj, Status: Warn,
					Detail: fmt.Sprintf("still active for %s: comment it out when %s moves to mirrord", m.ID, m.ID)})
			}
		}
		out = append(out, Check{Name: "cron", Subject: f, Status: Info,
			Detail: fmt.Sprintf("%d active and %d commented-out sync lines", active, commented)})
	}
	return out
}

// Failed reports whether any check failed.
func Failed(cs []Check) bool {
	return slices.ContainsFunc(cs, func(c Check) bool { return c.Status == Fail })
}

// WriteChecks prints the checklist as a table plus a verdict line.
func WriteChecks(w io.Writer, cs []Check) {
	nw, sw := len("CHECK"), len("SUBJECT")
	for _, c := range cs {
		nw, sw = max(nw, len(c.Name)), max(sw, len(c.Subject))
	}
	fmt.Fprintf(w, "%-6s %-*s %-*s %s\n", "RESULT", nw, "CHECK", sw, "SUBJECT", "DETAIL")
	counts := map[string]int{}
	for _, c := range cs {
		counts[c.Status]++
		fmt.Fprintf(w, "%-6s %-*s %-*s %s\n", c.Status, nw, c.Name, sw, c.Subject, c.Detail)
	}
	verdict := "PASS"
	if counts[Fail] > 0 {
		verdict = "FAIL"
	}
	fmt.Fprintf(w, "\ncut-over check: %s (%d pass, %d warn, %d fail)\n", verdict, counts[Pass], counts[Warn], counts[Fail])
}
