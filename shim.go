package main

import (
	"bufio"
	"context"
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
	"dnf": "/usr/bin/dnf", "yum": "/usr/bin/yum", "pacman": "/usr/bin/pacman",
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
	opts      []string // every other option seen
	yes       bool     // -y / --yes / --assume-yes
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
		case a == "-y" || a == "--yes" || a == "--assume-yes":
			c.yes = true
		case a == "--version" || a == "--help" || a == "-h" || a == "-v" && c.sub == "":
			c.infoFlags = true
		case strings.HasPrefix(a, "-"):
			c.opts = append(c.opts, a)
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

// Options that change nothing about WHAT is installed. Any other option
// (--enablerepo, -t release, --no-install-recommends, ...) is refused in
// queue/now mode rather than silently dropped.
var harmlessOpts = map[string]bool{"-q": true, "-qq": true, "--quiet": true}

func (c shimCall) unsupportedOpts() []string {
	var bad []string
	for _, o := range c.opts {
		if !harmlessOpts[o] {
			bad = append(bad, o)
		}
	}
	return bad
}

type shimKind int

const (
	shimPass shimKind = iota
	shimBlock
	shimQueue
	shimNow
)

type shimDecision struct {
	kind   shimKind
	action string // install | remove | purge
	pkgs   []string
	yes    bool
	why    string // extra explanation for a block
}

var shimActions = map[string]string{"install": "install", "remove": "remove", "purge": "purge", "erase": "remove"}

// shimDecide is the whole policy of the shim, kept free of side effects.
func shimDecide(tool string, args []string, cfg *Config) shimDecision {
	if tool == "pacman" {
		return pacmanDecide(args, cfg)
	}
	call := parseShimArgs(args)
	if cfg.Shim.AllowReadonly && call.readonly(tool) {
		return shimDecision{kind: shimPass}
	}
	action := shimActions[call.sub]
	if action == "" || (cfg.Shim.Mode != "queue" && cfg.Shim.Mode != "now") {
		return shimDecision{kind: shimBlock}
	}
	if err := validPackages(call.rest); err != nil {
		return shimDecision{kind: shimBlock, why: fmt.Sprintf("only plain package names are handled automatically (%v); for versions, files or other forms use `autopkg raw %s ...`", err, tool)}
	}
	if bad := call.unsupportedOpts(); len(bad) > 0 {
		return shimDecision{kind: shimBlock, why: fmt.Sprintf("option(s) %s are not supported in automatic mode and would be ignored; use `autopkg raw %s ...` if you really need them", strings.Join(bad, " "), tool)}
	}
	kind := shimQueue
	if cfg.Shim.Mode == "now" {
		kind = shimNow
	}
	return shimDecision{kind: kind, action: action, pkgs: call.rest, yes: call.yes}
}

func execReal(real string, args []string) int {
	err := syscall.Exec(real, append([]string{real}, args...), os.Environ())
	fmt.Fprintf(os.Stderr, "autopkg: cannot exec %s: %v\n", real, err)
	return 127
}

func shimMain(tool string, args []string, cfg *Config) int {
	real := shimTools[tool]
	// Anything autopkg itself starts (hooks, health checks) must reach the
	// real tool, or it would wait for the lock autopkg is holding.
	if os.Getenv("AUTOPKG_ACTIVE") == "1" {
		return execReal(real, args)
	}
	d := shimDecide(tool, args, cfg)
	switch d.kind {
	case shimPass:
		return execReal(real, args)
	case shimQueue:
		app := &App{cfg: cfg, paths: defaultPaths()}
		id, err := app.queueTask(d.action, d.pkgs)
		if err == nil {
			audit(fmt.Sprintf("queued via shim: %s %s (%s)", d.action, strings.Join(d.pkgs, " "), whoAmI()))
			fmt.Fprintf(os.Stderr, "autopkg: queued task #%d (%s %s); it runs at the next update cycle\n",
				id, d.action, strings.Join(d.pkgs, " "))
			return 0
		}
		fmt.Fprintf(os.Stderr, "autopkg: could not queue: %v\n", err)
		return 1
	case shimNow:
		return shimRunNow(tool, d, cfg)
	}
	return shimBlocked(real, args, d, cfg)
}

func backendFor(tool string) string {
	switch {
	case strings.HasPrefix(tool, "apt"):
		return "apt"
	case tool == "pacman":
		return "pacman"
	}
	return "dnf"
}

func stdinIsTerminal() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// shimRunNow performs the change immediately, but through autopkg's own steps
// (wait for the lock, preflight, refresh, install, clean up) so it can never
// collide with a cycle running in the background.
func shimRunNow(tool string, d shimDecision, cfg *Config) int {
	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "autopkg: changing packages needs root (use sudo)")
		return 1
	}
	r := &execRunner{}
	be, err := detectBackend(backendFor(tool), r, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "autopkg:", err)
		return 1
	}
	app := &App{cfg: cfg, paths: defaultPaths(), run: r, be: be, stop: stopOnSignal()}
	if err := app.taskPolicy(d.action, d.pkgs); err != nil {
		fmt.Fprintln(os.Stderr, "autopkg:", err)
		return 1
	}
	if cfg.Shim.Confirm && !d.yes && stdinIsTerminal() {
		fmt.Fprintf(os.Stderr, "autopkg: will %s %s through autopkg (waits for running updates, refreshes package lists, restarts affected services). Continue? [Y/n] ",
			d.action, strings.Join(d.pkgs, " "))
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); strings.HasPrefix(a, "n") {
			fmt.Fprintln(os.Stderr, "autopkg: cancelled")
			return 1
		}
	}
	err = app.changeNow(context.Background(), d.action, d.pkgs, nowOpts{LockWait: cfg.Shim.LockWait, ThenUpdate: cfg.Shim.ThenUpdate})
	if err != nil {
		fmt.Fprintln(os.Stderr, "autopkg:", err)
		return 1
	}
	return 0
}

func shimBlocked(real string, args []string, d shimDecision, cfg *Config) int {
	call := parseShimArgs(args)
	name := filepath.Base(real)
	if name == "pacman" {
		call.sub = strings.Join(args, " ") // pacman has no subcommands, only operation flags
	}
	audit(fmt.Sprintf("blocked: %s %s (%s)", name, strings.Join(args, " "), whoAmI()))
	if cfg.Shim.Message != "" {
		fmt.Fprintln(os.Stderr, cfg.Shim.Message)
	}
	fmt.Fprintf(os.Stderr, `autopkg: direct '%s %s' is disabled on this host (updates are managed automatically).
`, name, call.sub)
	if d.why != "" {
		fmt.Fprintf(os.Stderr, "autopkg: %s\n", d.why)
	}
	fmt.Fprint(os.Stderr, `
  queue a change for the next update run:   autopkg install <pkg...>   |   autopkg remove <pkg...>
  apply a change right now, via autopkg:    autopkg install --now <pkg...>
  run a full update cycle now:              autopkg update
  see what is queued / scheduled:           autopkg tasks   |   autopkg status
`)
	return 1
}

// ---- pacman -----------------------------------------------------------------

type pacCall struct {
	op      rune
	flags   map[rune]bool
	targets []string
	opts    []string // anything we do not understand or support
	yes     bool
}

var pacOps = map[string]rune{"sync": 'S', "remove": 'R', "query": 'Q', "upgrade": 'U', "database": 'D',
	"files": 'F', "deptest": 'T', "version": 'V', "help": 'h'}
var pacLongFlags = map[string]rune{"search": 's', "info": 'i', "list": 'l', "groups": 'g', "print": 'p', "refresh": 'y',
	"sysupgrade": 'u', "clean": 'c', "downloadonly": 'w', "recursive": 's', "nosave": 'n', "quiet": 'q'}

// options that take a value (a separate word unless written --opt=value)
var pacValueLongs = map[string]bool{"config": true, "root": true, "dbpath": true, "cachedir": true, "arch": true, "ignore": true,
	"ignoregroup": true, "overwrite": true, "logfile": true, "gpgdir": true, "hookdir": true, "print-format": true,
	"assume-installed": true, "sysroot": true, "color": true, "disable-download-timeout": false}

func parsePacmanArgs(args []string) pacCall {
	c := pacCall{flags: map[rune]bool{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			c.targets = append(c.targets, args[i+1:]...)
			return c
		case strings.HasPrefix(a, "--"):
			name, _, hasVal := strings.Cut(a[2:], "=")
			switch {
			case pacOps[name] != 0:
				c.op = pacOps[name]
			case name == "noconfirm":
				c.yes = true
			case name == "needed" || name == "noprogressbar":
			case pacLongFlags[name] != 0:
				c.flags[pacLongFlags[name]] = true
			default:
				c.opts = append(c.opts, a)
				if pacValueLongs[name] && !hasVal && i+1 < len(args) {
					i++
				}
			}
		case strings.HasPrefix(a, "-") && len(a) > 1:
			for _, r := range a[1:] {
				switch {
				case strings.ContainsRune("SRQUDFTV", r):
					c.op = r
				case r == 'h':
					c.op = 'h'
				case r == 'b' || r == 'r': // take a value
					c.opts = append(c.opts, "-"+string(r))
					if i+1 < len(args) {
						i++
					}
				default:
					c.flags[r] = true
				}
			}
		default:
			c.targets = append(c.targets, a)
		}
	}
	return c
}

func pacmanDecide(args []string, cfg *Config) shimDecision {
	c := parsePacmanArgs(args)
	f := c.flags
	readonly := false
	switch c.op {
	case 0, 'Q', 'T', 'V', 'h':
		readonly = true
	case 'F':
		readonly = !f['y']
	case 'S':
		readonly = (f['s'] || f['i'] || f['l'] || f['g'] || f['p']) && !f['y'] && !f['u'] && !f['w'] && !f['c']
	}
	if cfg.Shim.AllowReadonly && readonly {
		return shimDecision{kind: shimPass}
	}
	if (cfg.Shim.Mode != "queue" && cfg.Shim.Mode != "now") || (c.op != 'S' && c.op != 'R') {
		return shimDecision{kind: shimBlock}
	}
	action := "install"
	switch c.op {
	case 'S':
		if f['y'] || f['u'] || f['c'] || f['w'] {
			return shimDecision{kind: shimBlock, why: "database syncs and system upgrades (-Sy, -Su, -Syu) are done by autopkg (`autopkg update`); Arch does not support partial upgrades, so installing a package via autopkg always includes a full upgrade"}
		}
	case 'R':
		if f['s'] {
			return shimDecision{kind: shimBlock, why: "removing dependencies (-Rs, -Rns) is not handled automatically; use `autopkg raw pacman ...`"}
		}
		action = "remove"
		if f['n'] {
			action = "purge"
		}
	}
	for r := range f {
		if r != 'q' && !(c.op == 'R' && r == 'n') {
			return shimDecision{kind: shimBlock, why: fmt.Sprintf("option -%c is not supported in automatic mode and would be ignored; use `autopkg raw pacman ...` if you really need it", r)}
		}
	}
	if len(c.opts) > 0 {
		return shimDecision{kind: shimBlock, why: fmt.Sprintf("option(s) %s are not supported in automatic mode and would be ignored; use `autopkg raw pacman ...` if you really need them", strings.Join(c.opts, " "))}
	}
	if err := validPackages(c.targets); err != nil {
		return shimDecision{kind: shimBlock, why: fmt.Sprintf("only plain package names are handled automatically (%v); use `autopkg raw pacman ...`", err)}
	}
	kind := shimQueue
	if cfg.Shim.Mode == "now" {
		kind = shimNow
	}
	return shimDecision{kind: kind, action: action, pkgs: c.targets, yes: c.yes}
}
