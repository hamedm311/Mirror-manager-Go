package deploy

import (
	"bufio"
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hamedm311/Mirror-manager-Go/internal/agent"
	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
)

const (
	binPath     = "/usr/local/bin/mirrord"
	configGroup = "mirrord" // readers of /etc/mirrord/*.yaml (panel, fetcher)
)

// configDir is the production config dir (cmd/mirrord defaultConfigDir).
var configDir = filepath.Dir(config.DefaultSiteDataFile)

// ---- cmd/mirrord flags (parsed from source) ----------------------------------

type cmdInfo struct {
	flags  map[string]map[string]bool // subcommand -> flag names
	consts map[string]string          // package-level string consts
}

// subcommand -> function that defines its flags.
// fetcherSockDir holds the fetcher's unix sockets (tmpfiles.d).
const fetcherSockDir = "/run/mirrord-fetcher"

var flagFuncs = map[string]string{"agent": "runAgent", "panel": "runPanelCtx", "fetcher": "runFetcher"}

func parseCmd(t *testing.T) cmdInfo {
	t.Helper()
	fset := token.NewFileSet()
	files, err := filepath.Glob("../cmd/mirrord/*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("cmd/mirrord sources: %v", err)
	}
	ci := cmdInfo{flags: map[string]map[string]bool{}, consts: map[string]string{}}
	byFunc := map[string]string{}
	for sub, fn := range flagFuncs {
		byFunc[fn] = sub
		ci.flags[sub] = map[string]bool{}
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			switch d := d.(type) {
			case *ast.GenDecl:
				if d.Tok != token.CONST {
					continue
				}
				for _, s := range d.Specs {
					vs := s.(*ast.ValueSpec)
					for i, n := range vs.Names {
						if i < len(vs.Values) {
							if bl, ok := vs.Values[i].(*ast.BasicLit); ok && bl.Kind == token.STRING {
								ci.consts[n.Name], _ = strconv.Unquote(bl.Value)
							}
						}
					}
				}
			case *ast.FuncDecl:
				sub, ok := byFunc[d.Name.Name]
				if !ok {
					continue
				}
				ast.Inspect(d.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					arg := -1
					switch sel.Sel.Name {
					case "String", "Bool", "Int", "Int64", "Uint", "Uint64", "Float64", "Duration", "Func":
						arg = 0
					case "StringVar", "BoolVar", "IntVar", "Int64Var", "UintVar", "Uint64Var", "Float64Var", "DurationVar", "Var", "TextVar":
						arg = 1
					}
					if arg < 0 || len(call.Args) <= arg {
						return true
					}
					if bl, ok := call.Args[arg].(*ast.BasicLit); ok && bl.Kind == token.STRING {
						name, _ := strconv.Unquote(bl.Value)
						ci.flags[sub][name] = true
					}
					return true
				})
			}
		}
	}
	for sub, fl := range ci.flags {
		if len(fl) == 0 {
			t.Fatalf("no flags found for %q (%s); did the function move?", sub, flagFuncs[sub])
		}
	}
	return ci
}

// ---- unit files ----------------------------------------------------------------

type unit map[string][]string // key -> values (repeated keys accumulate)

func (u unit) one(t *testing.T, name, key string) string {
	t.Helper()
	v := u[key]
	if len(v) != 1 {
		t.Fatalf("%s: want exactly one %s=, got %q", name, key, v)
	}
	return v[0]
}

// fields splits every value of key into fields (ReadWritePaths=a b).
func (u unit) fields(key string) []string {
	var out []string
	for _, v := range u[key] {
		out = append(out, strings.Fields(v)...)
	}
	return out
}

func parseUnit(t *testing.T, path string) unit {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	u := unit{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" || l[0] == '#' || l[0] == ';' || l[0] == '[' {
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			t.Fatalf("%s: malformed line %q", path, l)
		}
		if strings.HasSuffix(v, "\\") {
			t.Fatalf("%s: line continuations are not supported by this test: %q", path, l)
		}
		u[k] = append(u[k], v)
	}
	return u
}

// execFlags returns the subcommand and flag -> value of an ExecStart line
// ("-name value" or "-name=value"; boolean flags must use -name=true).
func execFlags(t *testing.T, name, line string, known map[string]bool) (string, map[string]string) {
	t.Helper()
	f := strings.Fields(line)
	if len(f) < 2 || f[0] != binPath {
		t.Fatalf("%s: ExecStart must start with %s <subcommand>: %q", name, binPath, line)
	}
	out := map[string]string{}
	for i := 2; i < len(f); i++ {
		a := f[i]
		if !strings.HasPrefix(a, "-") {
			t.Fatalf("%s: unexpected positional argument %q", name, a)
		}
		k := strings.TrimLeft(a, "-")
		k, v, hasVal := strings.Cut(k, "=")
		if !known[k] {
			t.Errorf("%s: flag -%s does not exist on `mirrord %s` (known: %v)", name, k, f[1], keys(known))
			continue
		}
		if !hasVal {
			if i+1 >= len(f) {
				t.Fatalf("%s: flag -%s needs a value", name, k)
			}
			i++
			v = f[i]
		}
		out[k] = v
	}
	return f[1], out
}

func keys(m map[string]bool) []string {
	var k []string
	for s := range m {
		k = append(k, s)
	}
	slices.Sort(k)
	return k
}

func TestUnitsMatchCode(t *testing.T) {
	ci := parseCmd(t)
	panelSock := ci.consts["defaultPanelSocket"]
	if panelSock == "" {
		t.Fatal("const defaultPanelSocket not found in cmd/mirrord")
	}
	agentSock := filepath.Join(config.DefaultRunDir, agent.SocketName)
	ondemandDir := filepath.Dir(ondemand.EventsLogPath(config.DefaultStateDir))

	common := func(name string, u unit) {
		if u.one(t, name, "NoNewPrivileges") != "yes" {
			t.Errorf("%s: NoNewPrivileges must be yes", name)
		}
		for _, k := range []string{"CapabilityBoundingSet", "ProtectSystem", "ProtectHome", "PrivateTmp",
			"RestrictAddressFamilies", "SystemCallFilter", "SystemCallArchitectures", "ProtectKernelModules"} {
			if len(u[k]) == 0 {
				t.Errorf("%s: %s= is not set", name, k)
			}
		}
		if u.one(t, name, "PrivateTmp") != "yes" {
			t.Errorf("%s: PrivateTmp must be yes", name)
		}
		if got := u["WantedBy"]; !slices.Equal(got, []string{"multi-user.target"}) {
			t.Errorf("%s: WantedBy = %q", name, got)
		}
	}

	t.Run("agent", func(t *testing.T) {
		name := "mirrord-agent.service"
		u := parseUnit(t, "systemd/"+name)
		common(name, u)
		sub, fl := execFlags(t, name, u.one(t, name, "ExecStart"), ci.flags["agent"])
		if sub != "agent" {
			t.Fatalf("%s runs %q", name, sub)
		}
		if fl["config-dir"] != configDir {
			t.Errorf("%s: -config-dir %q, want %q", name, fl["config-dir"], configDir)
		}
		if s, ok := fl["socket"]; ok && s != agentSock {
			t.Errorf("%s: -socket %q, the panel unit expects %q", name, s, agentSock)
		}
		if len(u["User"]) != 0 {
			t.Errorf("%s: the agent runs as root (ARCHITECTURE §1); User=%q", name, u["User"])
		}
		rw := u.fields("ReadWritePaths")
		for _, want := range []string{config.DefaultNginxConfDir, "-" + filepath.Dir(config.DefaultRsyncdFile)} {
			if !slices.Contains(rw, want) {
				t.Errorf("%s: ReadWritePaths lacks %s (got %q)", name, want, rw)
			}
		}
		// The volumes must not be bind-mounted (see the unit's comment).
		for _, p := range rw {
			if p == "/mnt" || strings.HasPrefix(strings.TrimPrefix(p, "-"), "/mnt") {
				t.Errorf("%s: ReadWritePaths must not list volume paths: %s", name, p)
			}
		}
		if ps := u.one(t, name, "ProtectSystem"); ps != "full" {
			t.Errorf("%s: ProtectSystem=%s; strict would need bind mounts of the volumes", name, ps)
		}
		caps := u.fields("CapabilityBoundingSet")
		for _, c := range []string{"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_NET_BIND_SERVICE", "CAP_KILL"} {
			if !slices.Contains(caps, c) {
				t.Errorf("%s: CapabilityBoundingSet lacks %s", name, c)
			}
		}
		for _, c := range []string{"CAP_SYS_ADMIN", "CAP_SYS_PTRACE", "CAP_NET_ADMIN", "CAP_SYS_MODULE"} {
			if slices.Contains(caps, c) {
				t.Errorf("%s: CapabilityBoundingSet must not contain %s", name, c)
			}
		}
		if slices.Contains(u["PrivateDevices"], "yes") {
			t.Errorf("%s: PrivateDevices hides /dev/disk/by-uuid (volume identity)", name)
		}
	})

	t.Run("panel", func(t *testing.T) {
		name := "mirrord-panel.service"
		u := parseUnit(t, "systemd/"+name)
		common(name, u)
		sub, fl := execFlags(t, name, u.one(t, name, "ExecStart"), ci.flags["panel"])
		if sub != "panel" {
			t.Fatalf("%s runs %q", name, sub)
		}
		if fl["config-dir"] != configDir {
			t.Errorf("%s: -config-dir %q, want %q", name, fl["config-dir"], configDir)
		}
		if fl["listen"] != panelSock {
			t.Errorf("%s: -listen %q, want %q", name, fl["listen"], panelSock)
		}
		if fl["agent-socket"] != agentSock {
			t.Errorf("%s: -agent-socket %q, want %q", name, fl["agent-socket"], agentSock)
		}
		if _, ok := fl["allow-root"]; ok {
			t.Errorf("%s: must not pass -allow-root", name)
		}
		if fl["proxy-user"] != "nginx" { // install.sh rewrites it with --nginx-group
			t.Errorf("%s: -proxy-user %q, want nginx (X-Real-IP is trusted only from the nginx workers)", name, fl["proxy-user"])
		}
		if u.one(t, name, "User") != config.DefaultPanelUser || u.one(t, name, "Group") != config.DefaultPanelUser {
			t.Errorf("%s: User/Group must be %s (its primary group owns the agent socket and the DB)", name, config.DefaultPanelUser)
		}
		if u.one(t, name, "SupplementaryGroups") != configGroup {
			t.Errorf("%s: SupplementaryGroups must be %s", name, configGroup)
		}
		if rw := u.fields("ReadWritePaths"); !slices.Equal(rw, []string{filepath.Dir(panelSock)}) {
			t.Errorf("%s: ReadWritePaths = %q, want only %s", name, rw, filepath.Dir(panelSock))
		}
		if u.one(t, name, "ProtectSystem") != "strict" {
			t.Errorf("%s: ProtectSystem must be strict", name)
		}
		if got := strings.TrimSpace(u.one(t, name, "CapabilityBoundingSet")); got != "" {
			t.Errorf("%s: CapabilityBoundingSet must be empty, got %q", name, got)
		}
		if got := u.fields("RestrictAddressFamilies"); !slices.Equal(got, []string{"AF_UNIX"}) {
			t.Errorf("%s: RestrictAddressFamilies = %q, want AF_UNIX", name, got)
		}
	})

	t.Run("fetcher", func(t *testing.T) {
		name := "mirrord-fetcher.service"
		u := parseUnit(t, "systemd/"+name)
		common(name, u)
		sub, fl := execFlags(t, name, u.one(t, name, "ExecStart"), ci.flags["fetcher"])
		if sub != "fetcher" {
			t.Fatalf("%s runs %q", name, sub)
		}
		if fl["config-dir"] != configDir {
			t.Errorf("%s: -config-dir %q, want %q", name, fl["config-dir"], configDir)
		}
		if a, ok := fl["admin-addr"]; ok && a != fetcher.DefaultAdminAddr {
			t.Errorf("%s: -admin-addr %q; the agent purges via %q", name, a, fetcher.DefaultAdminAddr)
		}
		if s, ok := fl["admin-secret-file"]; ok && s != filepath.Join(configDir, fetcher.AdminSecretFileName) {
			t.Errorf("%s: -admin-secret-file %q; the agent reads %q", name, s, filepath.Join(configDir, fetcher.AdminSecretFileName))
		}
		if a, ok := fl["addr"]; ok && a != config.DefaultFetcherAddr {
			t.Errorf("%s: -addr %q differs from nginx.fetcher_addr default %q used by the generated vhosts", name, a, config.DefaultFetcherAddr)
		}
		for _, bad := range []string{"allow-root", "no-mount-check"} {
			if _, ok := fl[bad]; ok {
				t.Errorf("%s: must not pass -%s", name, bad)
			}
		}
		if u.one(t, name, "User") != config.DefaultFetchUser || u.one(t, name, "Group") != config.DefaultFetchUser {
			t.Errorf("%s: User/Group must be %s", name, config.DefaultFetchUser)
		}
		if u.one(t, name, "SupplementaryGroups") != configGroup {
			t.Errorf("%s: SupplementaryGroups must be %s", name, configGroup)
		}
		if rw := u.fields("ReadWritePaths"); !slices.Equal(rw, []string{ondemandDir}) {
			t.Errorf("%s: ReadWritePaths = %q, want only %s", name, rw, ondemandDir)
		}
		if u.one(t, name, "UMask") != "0022" {
			t.Errorf("%s: UMask must be 0022 (nginx traverses the cache directories)", name)
		}
		if got := strings.TrimSpace(u.one(t, name, "CapabilityBoundingSet")); got != "" {
			t.Errorf("%s: CapabilityBoundingSet must be empty, got %q", name, got)
		}
		if slices.Contains(u.fields("RestrictAddressFamilies"), "AF_NETLINK") {
			t.Errorf("%s: no AF_NETLINK for the fetcher", name)
		}
		if !slices.Contains(u.fields("RestrictAddressFamilies"), "AF_UNIX") {
			t.Errorf("%s: AF_UNIX is needed for the socket listeners", name)
		}
		// Both listeners are unix sockets in the fetcher's own directory: a
		// loopback TCP port could be taken by any local user.
		for _, a := range []string{config.DefaultFetcherAddr, fetcher.DefaultAdminAddr} {
			if !strings.HasPrefix(a, config.UnixAddrPrefix+fetcherSockDir+"/") {
				t.Errorf("default fetcher address %q is not in %s", a, fetcherSockDir)
			}
		}
	})
}

// ---- sysusers.d / tmpfiles.d -----------------------------------------------------

func confLines(t *testing.T, path string) [][]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || l[0] == '#' {
			continue
		}
		out = append(out, strings.Fields(l))
	}
	return out
}

func TestSysusers(t *testing.T) {
	users, groups, members := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, f := range confLines(t, "sysusers.d/mirrord.conf") {
		switch f[0] {
		case "u":
			users[f[1]] = true
		case "g":
			groups[f[1]] = true
		case "m":
			members[f[1]+":"+f[2]] = true
		default:
			t.Errorf("unexpected sysusers line %q", f)
		}
	}
	for _, u := range []string{config.DefaultPanelUser, config.DefaultFetchUser} {
		if !users[u] {
			t.Errorf("sysusers: user %s (config default) missing", u)
		}
		if !members[u+":"+configGroup] {
			t.Errorf("sysusers: %s must be a member of %s (reads the YAML)", u, configGroup)
		}
	}
	if !groups[configGroup] {
		t.Errorf("sysusers: group %s missing", configGroup)
	}
	// Nobody may join the panel's primary group: it reads the DB.
	for m := range members {
		if strings.HasSuffix(m, ":"+config.DefaultPanelUser) {
			t.Errorf("sysusers: %s joins the DB group %s", m, config.DefaultPanelUser)
		}
	}
}

type tmpEntry struct{ typ, mode, user, group, arg string }

func parseTmpfiles(t *testing.T, path string) map[string][]tmpEntry {
	t.Helper()
	out := map[string][]tmpEntry{}
	for _, f := range confLines(t, path) {
		if len(f) < 6 {
			t.Fatalf("%s: short line %q", path, f)
		}
		e := tmpEntry{typ: f[0], mode: f[2], user: f[3], group: f[4]}
		if len(f) > 6 {
			e.arg = strings.Join(f[6:], " ")
		}
		out[f[1]] = append(out[f[1]], e)
	}
	return out
}

func TestTmpfiles(t *testing.T) {
	ci := parseCmd(t)
	tf := parseTmpfiles(t, "tmpfiles.d/mirrord.conf")
	dir := func(path, mode, user, group string) {
		t.Helper()
		for _, e := range tf[path] {
			if e.typ == "d" {
				if e.mode != mode || e.user != user || e.group != group {
					t.Errorf("tmpfiles %s: %s %s:%s, want %s %s:%s", path, e.mode, e.user, e.group, mode, user, group)
				}
				return
			}
		}
		t.Errorf("tmpfiles: no d entry for %s", path)
	}
	pu, fu := config.DefaultPanelUser, config.DefaultFetchUser
	// Agent socket dir: the panel (primary group) must reach agent.sock.
	dir(config.DefaultRunDir, "0750", "root", pu)
	dir(filepath.Join(config.DefaultRunDir, "locks"), "0750", "root", "root")
	// Panel socket dir: setgid so the socket gets nginx's group.
	dir(filepath.Dir(ci.consts["defaultPanelSocket"]), "2750", pu, "nginx")
	// Fetcher socket dir: only the fetch user creates sockets there; nginx
	// reaches fetch.sock through the group.
	dir(fetcherSockDir, "2750", fu, "nginx")
	// state_dir: setgid DB group, never world-accessible (agent warns).
	dir(config.DefaultStateDir, "2750", "root", pu)
	dir(filepath.Join(config.DefaultStateDir, "logs"), "2750", "root", pu)
	dir(filepath.Join(config.DefaultStateDir, "backups"), "0700", "root", "root")
	dir(filepath.Dir(ondemand.EventsLogPath(config.DefaultStateDir)), "0750", fu, fu)
	dir(config.DefaultNginxConfDir, "0755", "root", "root")
	dir(config.DefaultNginxLogDir, "0711", "root", "root")
	dir(filepath.Dir(config.DefaultRsyncdFile), "0755", "root", "root")
	dir(ondemand.DefaultAcmeRoot, "0755", "root", "root")

	acl := false
	for _, e := range tf[config.DefaultStateDir] {
		if (e.typ == "a" || e.typ == "a+") && e.arg == "u:"+fu+":--x" {
			acl = true
		}
	}
	if !acl {
		t.Errorf("tmpfiles: %s needs the search-only ACL u:%s:--x", config.DefaultStateDir, fu)
	}
}

// ---- logrotate and nginx samples ---------------------------------------------------

// active returns the non-comment content of a config file.
func active(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, l := range strings.Split(string(b), "\n") {
		if s := strings.TrimSpace(l); s != "" && s[0] != '#' {
			keep = append(keep, s)
		}
	}
	return strings.Join(keep, "\n")
}

func TestLogrotate(t *testing.T) {
	s := active(t, "logrotate.d/mirrord")
	if !strings.HasPrefix(s, config.DefaultNginxLogDir+"/*.log {") {
		t.Errorf("logrotate must rotate %s/*.log, got:\n%s", config.DefaultNginxLogDir, s)
	}
	// The ingest finishes a rotated file only as <name>.1, uncompressed.
	for _, want := range []string{"nodateext", "delaycompress", "postrotate"} {
		if !strings.Contains(s, want) {
			t.Errorf("logrotate lacks %s", want)
		}
	}
	for _, l := range strings.Split(s, "\n") {
		switch f := strings.Fields(l); {
		case len(f) == 0:
		case f[0] == "copytruncate", f[0] == "dateext", f[0] == "olddir":
			t.Errorf("logrotate must not use %q (the ingest follows renames to <name>.1)", l)
		}
	}
	for _, bad := range []string{"events.log", "logs/runs"} {
		if strings.Contains(s, bad) {
			t.Errorf("logrotate must not rotate %s (rotated/pruned by mirrord itself)", bad)
		}
	}
}

func TestNginxSamples(t *testing.T) {
	ci := parseCmd(t)
	panel := active(t, "nginx/mirrord-panel.conf")
	for _, want := range []string{
		"proxy_pass http://unix:" + ci.consts["defaultPanelSocket"] + ";",
		"proxy_set_header X-Real-IP $remote_addr;",
		"deny all;",
		"allow 127.0.0.1;",
	} {
		if !strings.Contains(panel, want) {
			t.Errorf("mirrord-panel.conf lacks %q", want)
		}
	}
	// Closed by default: no "allow all" and deny comes after every allow.
	if strings.Contains(panel, "allow all") || strings.LastIndex(panel, "allow ") > strings.Index(panel, "deny all;") {
		t.Error("mirrord-panel.conf: the allow-list must end with deny all and must not allow all")
	}
	od := active(t, "nginx/mirrord-ondemand.conf")
	if !strings.Contains(od, "include "+config.DefaultNginxConfDir+"/*.conf;") {
		t.Errorf("mirrord-ondemand.conf must include %s/*.conf", config.DefaultNginxConfDir)
	}
	site := active(t, "nginx/mirrord-site.conf")
	if !strings.Contains(site, "root "+config.DefaultWebroot+";") {
		t.Errorf("mirrord-site.conf must serve root %s", config.DefaultWebroot)
	}
	for _, p := range []string{"/status.json", "/mirrors.json", "setup", "/about/", "/status/"} {
		if !strings.Contains(site, p) {
			t.Errorf("mirrord-site.conf has no location for %s", p)
		}
	}
	// The generated parts (log format, instant vhosts) are never duplicated.
	for name, s := range map[string]string{"panel": panel, "ondemand": od, "site": site} {
		if strings.Contains(s, "log_format") || strings.Contains(s, ondemand.LogFormatName) || strings.Contains(s, fetcher.StaticPrefix) {
			t.Errorf("%s sample duplicates generated nginx config", name)
		}
	}
}

// ---- install.sh -------------------------------------------------------------------

func needBash(t *testing.T) string {
	t.Helper()
	b, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}
	return b
}

func TestInstallScriptSyntax(t *testing.T) {
	bash := needBash(t)
	if out, err := exec.Command(bash, "-n", "install.sh").CombinedOutput(); err != nil {
		t.Fatalf("bash -n install.sh: %v\n%s", err, out)
	}
	if sc, err := exec.LookPath("shellcheck"); err == nil {
		if out, err := exec.Command(sc, "-s", "bash", "install.sh").CombinedOutput(); err != nil {
			t.Errorf("shellcheck install.sh: %v\n%s", err, out)
		}
	}
	// The script's names must be the config defaults.
	b, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"PANEL_USER=" + config.DefaultPanelUser + "\n",
		"FETCH_USER=" + config.DefaultFetchUser + "\n",
		"CONFIG_GROUP=" + configGroup + "\n",
		"CONFIG_DIR=" + configDir + "\n",
		"STATE_DIR=" + config.DefaultStateDir + "\n",
	} {
		if !bytes.Contains(b, []byte(want)) {
			t.Errorf("install.sh lacks %q", strings.TrimSpace(want))
		}
	}
}

// fakeBinary writes a stand-in for the mirrord binary.
func fakeBinary(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mirrord")
	if err := os.WriteFile(p, []byte("#!/bin/sh\necho mirrord test\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func runInstall(t *testing.T, bash string, args ...string) string {
	t.Helper()
	return runInstallOS(t, bash, "ID=\"rhel\"\nID_LIKE=\"fedora\"\n", args...)
}

// runInstallOS runs install.sh with a fake /etc/os-release, so the nginx
// group detection does not depend on the host running the tests.
func runInstallOS(t *testing.T, bash, osRelease string, args ...string) string {
	t.Helper()
	osr := filepath.Join(t.TempDir(), "os-release")
	if err := os.WriteFile(osr, []byte(osRelease), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, append([]string{"install.sh"}, args...)...)
	cmd.Env = append(os.Environ(), "DESTDIR=", "MIRRORD_OS_RELEASE="+osr) // only --destdir counts
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install.sh %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestInstallDryRunDestdir(t *testing.T) {
	bash := needBash(t)
	dest := t.TempDir()
	out := runInstall(t, bash, "--binary", fakeBinary(t), "--destdir", dest, "--dry-run")
	ents, err := os.ReadDir(dest)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Errorf("--dry-run wrote into DESTDIR: %v\n%s", ents, out)
	}
	if !strings.Contains(out, "[dry-run]") || !strings.Contains(out, "nothing was changed") {
		t.Errorf("dry-run output does not show the planned changes:\n%s", out)
	}
	// A DESTDIR install never calls systemctl/sysusers/tmpfiles.
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "[dry-run]") {
			for _, bad := range []string{"systemctl", "systemd-sysusers", "systemd-tmpfiles", "chown"} {
				if strings.Contains(l, bad) {
					t.Errorf("DESTDIR dry-run plans %q: %s", bad, l)
				}
			}
			if f := strings.Fields(l); len(f) > 1 {
				last := f[len(f)-1]
				if strings.HasPrefix(last, "/") && !strings.HasPrefix(last, dest) && !strings.HasPrefix(last, os.TempDir()) {
					t.Errorf("DESTDIR dry-run touches a path outside DESTDIR: %s", l)
				}
			}
		}
	}
}

func TestInstallDestdir(t *testing.T) {
	bash := needBash(t)
	if os.Geteuid() == 0 {
		t.Skip("not run as root")
	}
	dest := t.TempDir()
	bin := fakeBinary(t)
	runInstall(t, bash, "--binary", bin, "--destdir", dest)

	mode := func(p string) fs.FileMode {
		t.Helper()
		fi, err := os.Lstat(filepath.Join(dest, p))
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode() & (fs.ModePerm | fs.ModeSetgid)
	}
	want := map[string]fs.FileMode{
		binPath: 0o755,
		"/etc/systemd/system/mirrord-agent.service":                  0o644,
		"/etc/systemd/system/mirrord-panel.service":                  0o644,
		"/etc/systemd/system/mirrord-fetcher.service":                0o644,
		"/etc/sysusers.d/mirrord.conf":                               0o644,
		"/etc/tmpfiles.d/mirrord.conf":                               0o644,
		"/etc/logrotate.d/mirrord":                                   0o644,
		configDir:                                                    0o750,
		configDir + "/secrets":                                       0o700,
		configDir + "/mirrord.yaml":                                  0o640,
		configDir + "/site.yaml":                                     0o640,
		filepath.Join(configDir, fetcher.AdminSecretFileName):        0o600,
		config.DefaultStateDir:                                       0o750 | fs.ModeSetgid,
		filepath.Dir(ondemand.EventsLogPath(config.DefaultStateDir)): 0o750,
		filepath.Join(config.DefaultStateDir, "backups"):             0o700,
		config.DefaultRunDir:                                         0o750,
		config.DefaultNginxConfDir:                                   0o755,
		"/usr/local/share/mirrord/nginx/mirrord-panel.conf":          0o644,
		"/usr/local/share/mirrord/examples/mirrors.yaml":             0o644,
	}
	for p, m := range want {
		if got := mode(p); got != m {
			t.Errorf("%s: mode %v, want %v", p, got, m)
		}
	}
	// The secret is accepted by the fetcher's own rules.
	secretPath := filepath.Join(dest, configDir, fetcher.AdminSecretFileName)
	secret, err := fetcher.ReadSecretFile(secretPath)
	if err != nil {
		t.Fatalf("generated secret: %v", err)
	}
	// mirrors.yaml / ondemand.yaml are never invented.
	for _, f := range []string{config.MirrorsFileName, config.OnDemandFileName} {
		if _, err := os.Stat(filepath.Join(dest, configDir, f)); err == nil {
			t.Errorf("install.sh created %s", f)
		}
	}

	// Idempotent; existing config and secret are never overwritten.
	cfgPath := filepath.Join(dest, configDir, config.GlobalFileName)
	if err := os.WriteFile(cfgPath, []byte("# operator's config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfgPath, 0o600); err != nil {
		t.Fatal(err)
	}
	out := runInstall(t, bash, "--binary", bin, "--destdir", dest)
	if strings.Contains(out, "installed ") {
		t.Errorf("second run reinstalled files:\n%s", out)
	}
	if b, _ := os.ReadFile(cfgPath); string(b) != "# operator's config\n" {
		t.Errorf("mirrord.yaml was overwritten: %q", b)
	}
	if m := mode(filepath.Join(configDir, config.GlobalFileName)); m != 0o640 {
		t.Errorf("mirrord.yaml mode %v after rerun, want 0640", m)
	}
	if again, err := fetcher.ReadSecretFile(secretPath); err != nil || !bytes.Equal(again, secret) {
		t.Errorf("secret changed on rerun (err %v)", err)
	}

	// The installed tmpfiles/units are the repository's (nginx group default).
	for _, f := range []string{"systemd/mirrord-agent.service", "systemd/mirrord-panel.service", "tmpfiles.d/mirrord.conf"} {
		src, _ := os.ReadFile(f)
		dstName := map[string]string{
			"systemd/mirrord-agent.service": "/etc/systemd/system/mirrord-agent.service",
			"systemd/mirrord-panel.service": "/etc/systemd/system/mirrord-panel.service",
			"tmpfiles.d/mirrord.conf":       "/etc/tmpfiles.d/mirrord.conf",
		}[f]
		dst, _ := os.ReadFile(filepath.Join(dest, dstName))
		if !bytes.Equal(src, dst) {
			t.Errorf("%s differs from %s", dstName, f)
		}
	}
}

func TestInstallNginxGroup(t *testing.T) {
	bash := needBash(t)
	dest := t.TempDir()
	runInstall(t, bash, "--binary", fakeBinary(t), "--destdir", dest, "--nginx-group", "www-data")
	tf := parseTmpfiles(t, filepath.Join(dest, "etc/tmpfiles.d/mirrord.conf"))
	for _, d := range []string{"/run/mirrord-panel", fetcherSockDir} {
		if e := tf[d]; len(e) != 1 || e[0].group != "www-data" {
			t.Errorf("--nginx-group not applied to %s: %+v", d, e)
		}
	}
	unit, _ := os.ReadFile(filepath.Join(dest, "etc/systemd/system/mirrord-panel.service"))
	if !strings.Contains(string(unit), " -proxy-user www-data ") || strings.Contains(string(unit), "-proxy-user nginx") {
		t.Errorf("--nginx-group not applied to the panel's -proxy-user:\n%s", unit)
	}
	if e := tf[config.DefaultRunDir]; len(e) != 1 || e[0].group != config.DefaultPanelUser {
		t.Errorf("--nginx-group changed another line: %+v", e)
	}
}

func TestInstallDetectsNginxGroup(t *testing.T) {
	bash := needBash(t)
	for _, tc := range []struct{ osRelease, want string }{
		{"NAME=\"Ubuntu\"\nID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"24.04\"\n", "www-data"},
		{"ID=debian\n", "www-data"},
		{"ID=\"rocky\"\nID_LIKE=\"rhel centos fedora\"\n", "nginx"},
	} {
		dest := t.TempDir()
		out := runInstallOS(t, bash, tc.osRelease, "--binary", fakeBinary(t), "--destdir", dest)
		if !strings.Contains(out, "nginx worker group: "+tc.want) {
			t.Errorf("%q: detection did not report %s:\n%s", tc.osRelease, tc.want, out)
		}
		tf := parseTmpfiles(t, filepath.Join(dest, "etc/tmpfiles.d/mirrord.conf"))
		if e := tf["/run/mirrord-panel"]; len(e) != 1 || e[0].group != tc.want {
			t.Errorf("%q: /run/mirrord-panel group %+v, want %s", tc.osRelease, e, tc.want)
		}
		unit, _ := os.ReadFile(filepath.Join(dest, "etc/systemd/system/mirrord-panel.service"))
		if !strings.Contains(string(unit), " -proxy-user "+tc.want+" ") {
			t.Errorf("%q: panel -proxy-user not %s:\n%s", tc.osRelease, tc.want, unit)
		}
	}
}

func TestInstallRejectsBadInput(t *testing.T) {
	bash := needBash(t)
	for _, args := range [][]string{
		{},                                   // no --binary
		{"--binary", "/nonexistent/mirrord"}, // not a file
		{"--binary", fakeBinary(t), "--destdir", "relative"},
		{"--binary", fakeBinary(t), "--destdir", t.TempDir(), "--enable"},
		{"--binary", fakeBinary(t), "--destdir", t.TempDir(), "--nginx-group", "bad;group"},
		{"--binary", fakeBinary(t), "--bogus"},
	} {
		cmd := exec.Command(bash, append([]string{"install.sh"}, args...)...)
		cmd.Env = append(os.Environ(), "DESTDIR=")
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Errorf("install.sh %v succeeded:\n%s", args, out)
		}
	}
}
