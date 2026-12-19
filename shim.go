package main

import (
	"fmt"
	"log/syslog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// audit writes to the system log (journald picks it up), so blocked or raw
// package manager attempts leave a trace even though the shim is not a daemon.
func audit(msg string) {
	if w, err := syslog.New(syslog.LOG_WARNING|syslog.LOG_AUTH, "autopkg"); err == nil {
		defer w.Close()
		_ = w.Warning(msg)
	}
}

func whoAmI() string {
	u := fmt.Sprintf("uid=%d", os.Getuid())
	if s := os.Getenv("SUDO_USER"); s != "" {
		u += " sudo_user=" + s
	}
	return u
}

// The shim is what /usr/local/bin/{apt,apt-get,dnf,yum} (symlinks to autopkg)
// run. It is advisory: /usr/bin/apt still works if called by absolute path.
// It fails closed: anything it cannot positively identify as read-only is
// blocked.

var shimTools = map[string]string{
	"apt": "/usr/bin/apt", "apt-get": "/usr/bin/apt-get",
	"dnf": "/usr/bin/dnf", "yum": "/usr/bin/yum",
}

func isShimName(n string) bool { _, ok := shimTools[n]; return ok }

var aptReadonly = map[string]bool{
	"list": true, "search": true, "show": true, "showpkg": true, "policy": true,
	"depends": true, "rdepends": true, "madison": true, "help": true, "check": true,
}
var dnfReadonly = map[string]bool{
	"list": true, "search": true, "info": true, "repoquery": true, "provides": true,
	"whatprovides": true, "repolist": true, "repoinfo": true, "deplist": true,
	"check-update": true, "help": true, "updateinfo": true, "needs-restarting": true, "check": true,
}
var dnfReadonlySub = map[string]map[string]bool{
	"history": {"list": true, "info": true},
	"module":  {"list": true, "info": true},
	"group":   {"list": true, "info": true, "summary": true},
	"groups":  {"list": true, "info": true, "summary": true},
	"repo":    {"list": true, "info": true},
}

// options that consume the following argument
var valueOpts = map[string]bool{
	"-o": true, "-c": true, "-t": true, "-x": true, "--config": true, "--installroot": true,
	"--releasever": true, "--enablerepo": true, "--disablerepo": true, "--repo": true,
	"--setopt": true, "--exclude": true, "--disableexcludes": true,
}

type shimCall struct {
	sub       string   // first non-option argument ("" if none)
	rest      []string // non-option arguments after sub
	simulate  bool     // apt -s / --simulate / --dry-run
	infoFlags bool     // --version / --help / -h
}

func parseShimArgs(args []string) shimCall {
	var c shimCall
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			continue
		case a == "-s" || a == "--simulate" || a == "--dry-run" || a == "--just-print" || a == "--no-act":
			c.simulate = true
		case a == "--version" || a == "--help" || a == "-h" || a == "-v" && c.sub == "":
			c.infoFlags = true
		case strings.HasPrefix(a, "-"):
			if valueOpts[a] && i+1 < len(args) {
				i++
			}
		case c.sub == "":
			c.sub = a
		default:
			c.rest = append(c.rest, a)
		}
	}
	return c
}

func (c shimCall) readonly(tool string) bool {
	if c.sub == "" {
		return true // bare "apt"/"dnf" and --version/--help only print text
	}
	if strings.HasPrefix(tool, "apt") {
		return aptReadonly[c.sub] || c.simulate
	}
	if sub, ok := dnfReadonlySub[c.sub]; ok {
		return len(c.rest) > 0 && sub[c.rest[0]]
	}
	return dnfReadonly[c.sub]
}

func shimMain(tool string, args []string, cfg *Config) int {
	call := parseShimArgs(args)
	real := shimTools[tool]

	if cfg.Shim.AllowReadonly && call.readonly(tool) {
		argv := append([]string{real}, args...)
		err := syscall.Exec(real, argv, os.Environ())
		fmt.Fprintf(os.Stderr, "autopkg: cannot exec %s: %v\n", real, err)
		return 127
	}

	// Optionally turn simple install/remove into queued tasks.
	if cfg.Shim.AutoQueue {
		action := map[string]string{"install": "install", "remove": "remove", "purge": "purge", "erase": "remove"}[call.sub]
		if action != "" && validPackages(call.rest) == nil {
			app := &App{cfg: cfg, paths: defaultPaths()}
			id, err := app.queueTask(action, call.rest)
			if err == nil {
				audit(fmt.Sprintf("queued via shim: %s %s (%s)", action, strings.Join(call.rest, " "), whoAmI()))
				fmt.Fprintf(os.Stderr, "autopkg: queued task #%d (%s %s); it runs at the next update cycle\n",
					id, action, strings.Join(call.rest, " "))
				return 0
			}
			fmt.Fprintf(os.Stderr, "autopkg: could not queue: %v\n", err)
		}
	}

	name := filepath.Base(real)
	audit(fmt.Sprintf("blocked: %s %s (%s)", name, strings.Join(args, " "), whoAmI()))
	if cfg.Shim.Message != "" {
		fmt.Fprintln(os.Stderr, cfg.Shim.Message)
	}
	fmt.Fprintf(os.Stderr, `autopkg: direct '%s %s' is disabled on this host (updates are managed automatically).

  queue a change for the next update run:   autopkg install <pkg...>   |   autopkg remove <pkg...>
  apply a change right now, via autopkg:    autopkg install --now <pkg...>
  run a full update cycle now:              autopkg update
  see what is queued / scheduled:           autopkg tasks   |   autopkg status
`, name, call.sub)
	return 1
}
