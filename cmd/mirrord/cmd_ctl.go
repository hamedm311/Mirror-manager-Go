package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// Exit codes of "mirrord ctl".
const (
	ctlOK          = 0
	ctlAPIError    = 1 // the agent answered with an error
	ctlUsage       = 2
	ctlUnavailable = 3 // the agent could not be reached
)

// ctlIO is the terminal of a ctl invocation (injectable for tests).
type ctlIO struct {
	in       io.Reader
	inIsTTY  bool
	out, err io.Writer
}

func defaultSocket() string {
	if s := os.Getenv("MIRRORD_SOCKET"); s != "" {
		return s
	}
	return "/run/mirrord/agent.sock"
}

const ctlUsageText = `usage: mirrord ctl [-socket PATH] [-timeout D] [-json] <command> [args]

commands:
  status                      agent state, queue and running syncs
  run ID                      queue a manual sync of mirror ID
  stop ID                     cancel the queued / interrupt the running sync of ID
  pause ID | resume ID        operator pause toggle (does not stop a running sync)
  reload                      re-read the YAML config (an invalid config is rejected)
  purge ID [PATH]             purge an instant mirror (whole mirror without PATH)
  user-add NAME -role ROLE    create a panel user (viewer|operator|admin); the
                              password is read from stdin, or generated and
                              printed once when stdin is a terminal or empty
  passwd NAME                 set a user's password (same input rules); revokes sessions
`

// runCtl implements "mirrord ctl".
func runCtl(args []string, tio ctlIO) int {
	fs := flag.NewFlagSet("ctl", flag.ContinueOnError)
	fs.SetOutput(tio.err)
	fs.Usage = func() { fmt.Fprint(tio.err, ctlUsageText) }
	socket := fs.String("socket", defaultSocket(), "agent socket")
	timeout := fs.Duration("timeout", 30*time.Second, "request timeout")
	asJSON := fs.Bool("json", false, "print the raw JSON answer")
	if err := fs.Parse(args); err != nil {
		return ctlUsage
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return ctlUsage
	}
	cmd, rest := fs.Arg(0), fs.Args()[1:]
	c := agentapi.NewClient(*socket, agentapi.WithTimeout(*timeout))
	defer c.Close()
	ctx := context.Background()
	caller := agentapi.Caller{Actor: ctlActor()}

	var (
		out any
		err error
	)
	needID := func() (string, bool) {
		if len(rest) != 1 {
			fmt.Fprintf(tio.err, "usage: mirrord ctl %s ID\n", cmd)
			return "", false
		}
		return rest[0], true
	}
	switch cmd {
	case "status":
		if len(rest) != 0 {
			fs.Usage()
			return ctlUsage
		}
		var st agentapi.StatusResponse
		st, err = c.Status(ctx, caller)
		if err == nil && !*asJSON {
			printStatus(tio.out, st)
			return ctlOK
		}
		out = st
	case "run", "stop", "pause", "resume":
		id, ok := needID()
		if !ok {
			return ctlUsage
		}
		switch cmd {
		case "run":
			out, err = c.Run(ctx, caller, id)
		case "stop":
			out, err = c.Stop(ctx, caller, id)
		case "pause":
			out, err = c.Pause(ctx, caller, id)
		case "resume":
			out, err = c.Resume(ctx, caller, id)
		}
	case "reload":
		if len(rest) != 0 {
			fs.Usage()
			return ctlUsage
		}
		out, err = c.Reload(ctx, caller)
	case "purge":
		if len(rest) < 1 || len(rest) > 2 {
			fmt.Fprintln(tio.err, "usage: mirrord ctl purge ID [PATH]")
			return ctlUsage
		}
		path := ""
		if len(rest) == 2 {
			path = rest[1]
		}
		out, err = c.Purge(ctx, caller, rest[0], path)
	case "user-add":
		ufs := flag.NewFlagSet("user-add", flag.ContinueOnError)
		ufs.SetOutput(tio.err)
		role := ufs.String("role", "", "viewer|operator|admin")
		name, ok := nameAndFlags(ufs, rest)
		if !ok || *role == "" {
			fmt.Fprintln(tio.err, "usage: mirrord ctl user-add NAME -role viewer|operator|admin")
			return ctlUsage
		}
		pw, generated, perr := readPassword(tio)
		if perr != nil {
			fmt.Fprintln(tio.err, "mirrord ctl:", perr)
			return ctlUsage
		}
		var u agentapi.UserInfo
		u, err = c.CreateUser(ctx, caller, agentapi.CreateUserRequest{Name: name, Role: *role, Password: pw})
		if err == nil {
			fmt.Fprintf(tio.out, "user %s (id %d, role %s) created\n", u.Name, u.ID, u.Role)
			if generated {
				fmt.Fprintf(tio.out, "one-time password (shown only now): %s\n", pw)
			}
			return ctlOK
		}
	case "passwd":
		ufs := flag.NewFlagSet("passwd", flag.ContinueOnError)
		ufs.SetOutput(tio.err)
		name, ok := nameAndFlags(ufs, rest)
		if !ok {
			fmt.Fprintln(tio.err, "usage: mirrord ctl passwd NAME")
			return ctlUsage
		}
		pw, generated, perr := readPassword(tio)
		if perr != nil {
			fmt.Fprintln(tio.err, "mirrord ctl:", perr)
			return ctlUsage
		}
		var r agentapi.SetPasswordResponse
		r, err = c.SetPassword(ctx, caller, name, agentapi.SetPasswordRequest{Password: pw})
		if err == nil {
			fmt.Fprintf(tio.out, "password of %s changed; %d session(s) revoked\n", name, r.SessionsRevoked)
			if generated {
				fmt.Fprintf(tio.out, "one-time password (shown only now): %s\n", pw)
			}
			return ctlOK
		}
	default:
		fmt.Fprintf(tio.err, "mirrord ctl: unknown command %q\n", cmd)
		fs.Usage()
		return ctlUsage
	}
	if err != nil {
		fmt.Fprintln(tio.err, "mirrord ctl:", err)
		if agentapi.IsUnavailable(err) {
			return ctlUnavailable
		}
		return ctlAPIError
	}
	if *asJSON {
		enc := json.NewEncoder(tio.out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
		return ctlOK
	}
	printResult(tio.out, out)
	return ctlOK
}

// nameAndFlags accepts "NAME -flag v" and "-flag v NAME".
func nameAndFlags(fs *flag.FlagSet, args []string) (string, bool) {
	name := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return "", false
	}
	switch {
	case name == "" && fs.NArg() == 1:
		name = fs.Arg(0)
	case fs.NArg() != 0:
		return "", false
	}
	return name, name != ""
}

// readPassword reads one line from stdin; a terminal or an empty input means
// "generate one".
func readPassword(tio ctlIO) (pw string, generated bool, err error) {
	if !tio.inIsTTY && tio.in != nil {
		line, rerr := bufio.NewReader(io.LimitReader(tio.in, 4096)).ReadString('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return "", false, fmt.Errorf("read password: %w", rerr)
		}
		if pw = strings.TrimRight(line, "\r\n"); pw != "" {
			return pw, false, nil
		}
	}
	return generatePassword(), true, nil
}

// generatePassword returns 20 characters from an unambiguous alphabet
// (≈ 115 bits).
func generatePassword() string {
	const alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 20)
	_, _ = rand.Read(b) // never fails (crypto/rand panics instead)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

var actorUnsafe = regexp.MustCompile(`[^A-Za-z0-9_.@:+-]`)

// ctlActor is "ctl:<login>" (or ctl:uid<N>), audited by the agent.
func ctlActor() string {
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	if s := os.Getenv("SUDO_USER"); s != "" {
		name = s + "+sudo"
	}
	name = actorUnsafe.ReplaceAllString(name, "_")
	if name == "" {
		name = "uid" + strconv.Itoa(os.Getuid())
	}
	a := "ctl:" + name
	if len(a) > 64 {
		a = a[:64]
	}
	return a
}

func stdinIsTTY() bool {
	_, err := unix.IoctlGetTermios(int(os.Stdin.Fd()), unix.TCGETS)
	return err == nil
}

func fmtTime(unixSec int64) string {
	if unixSec <= 0 {
		return "-"
	}
	return time.Unix(unixSec, 0).UTC().Format("2006-01-02 15:04:05Z")
}

func printStatus(w io.Writer, st agentapi.StatusResponse) {
	fmt.Fprintf(w, "agent:    mirrord %s, pid %d, up since %s, boot %s\n", st.Version, st.PID, fmtTime(st.StartedAt), st.BootID)
	mode := "live"
	if st.Shadow {
		mode = "SHADOW (nothing is executed)"
	}
	fmt.Fprintf(w, "config:   %d mirrors, loaded %s, mode %s\n", st.Mirrors, fmtTime(st.ConfigLoadedAt), mode)
	for _, warn := range st.Warnings {
		fmt.Fprintf(w, "          WARNING: %s\n", warn)
	}
	if st.ConfigError != "" {
		fmt.Fprintf(w, "          last reload REJECTED: %s\n", st.ConfigError)
	}
	fmt.Fprintf(w, "queue:    %d queued, %d running\n", st.Queued, len(st.Running))
	for _, r := range st.Running {
		fmt.Fprintf(w, "  run %-6d %-24s %-8s pid %-7d since %s %s\n", r.RunID, r.MirrorID, r.Trigger, r.PID, fmtTime(r.StartedAt), r.Upstream)
	}
	if len(st.Locks) > 0 {
		fmt.Fprintln(w, "limiter:")
		for _, l := range st.Locks {
			fmt.Fprintf(w, "  %-24s volume %-8s upstream %s\n", l.RunKey, l.Volume, l.Upstream)
		}
	}
	channels := "NONE (failures are only visible here and in the panel)"
	if len(st.NotifyChannels) > 0 {
		channels = strings.Join(st.NotifyChannels, ", ")
	}
	fmt.Fprintf(w, "notify:   %s\n", channels)
	if len(st.Volumes) > 0 {
		fmt.Fprintln(w, "volumes:")
		for _, v := range st.Volumes {
			state := "ok"
			switch {
			case v.CheckedAt == 0:
				state = "not sampled yet"
			case !v.Mounted:
				state = "NOT MOUNTED"
			case !v.OK:
				state = "PROBLEM"
			}
			line := fmt.Sprintf("  %-10s %-24s %-15s", v.ID, v.Mount, state)
			if v.TotalBytes > 0 {
				line += fmt.Sprintf(" %5.1f%% used, %s free", v.UsedPct, config.Size(v.FreeBytes))
			}
			if v.Detail != "" && state != "ok" {
				line += "  " + v.Detail
			}
			fmt.Fprintf(w, "%s  (checked %s)\n", strings.TrimRight(line, " "), fmtTime(v.CheckedAt))
		}
	}
	if len(st.Health) > 0 {
		fmt.Fprintln(w, "health:")
		for _, h := range st.Health {
			line := fmt.Sprintf("  %-24s %-8s last success %s", h.MirrorID, h.Health, fmtTime(h.LastSuccessAt))
			if h.Paused {
				line += ", PAUSED"
			}
			if h.ConsecutiveFailures > 0 {
				line += fmt.Sprintf(", %d consecutive failures", h.ConsecutiveFailures)
			}
			if h.Detail != "" && h.Health != "healthy" {
				line += ": " + h.Detail
			}
			fmt.Fprintln(w, line)
		}
	}
}

func printResult(w io.Writer, v any) {
	switch r := v.(type) {
	case agentapi.RunResponse:
		s := fmt.Sprintf("mirror %s: run %d %s", r.MirrorID, r.RunID, r.State)
		if r.StopRequested {
			s += " (stop requested)"
		}
		fmt.Fprintln(w, s)
	case agentapi.PauseResponse:
		state := "resumed"
		if r.Paused {
			state = "paused"
		}
		fmt.Fprintf(w, "mirror %s: %s\n", r.MirrorID, state)
	case agentapi.ReloadResponse:
		fmt.Fprintf(w, "config reloaded: %d mirrors, %d instant mirrors, changed=%t\n", r.Mirrors, r.OnDemand, r.Changed)
		for _, x := range r.Warnings {
			fmt.Fprintln(w, "warning:", x)
		}
	case agentapi.PurgeResponse:
		fmt.Fprintf(w, "purged %s/%s: %d files, %d bytes\n", r.OnDemandID, r.Path, r.RemovedFiles, r.RemovedBytes)
	default:
		fmt.Fprintf(w, "%+v\n", r)
	}
}
