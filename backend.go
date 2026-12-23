package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Plan is what an operation would do, computed with a simulation.
type Plan struct {
	Installs, Upgrades, Removals int
	UpgradeNames                 []string // apt only: packages that would be upgraded
	RemovedNames                 []string // apt only: packages that would be removed
	KeptBack                     []string // apt only: packages apt refuses to upgrade
	Known                        bool     // false if the output could not be understood
}

// Backend hides the differences between apt and dnf.
type Backend interface {
	Name() string
	// Refresh updates package metadata. It returns warnings about sources that
	// could not be reached even though the command as a whole succeeded.
	Refresh(ctx context.Context) ([]string, error)
	Plan(ctx context.Context, hold []string) (Plan, error)
	// PlanChange simulates install/remove/purge of pkgs.
	PlanChange(ctx context.Context, action string, pkgs []string) (Plan, error)
	// Pending lists packages that still have an update available.
	Pending(ctx context.Context, hold []string) ([]string, error)
	Upgrade(ctx context.Context, hold []string) error
	Install(ctx context.Context, pkgs []string) error
	Remove(ctx context.Context, pkgs []string) error
	Purge(ctx context.Context, pkgs []string) error
	Autoremove(ctx context.Context) error
	CleanCache(ctx context.Context) error
	// Installed returns name -> installed versions, for before/after reports.
	Installed(ctx context.Context) (map[string][]string, error)
	// FailedPackages names the packages that made a failed command fail.
	FailedPackages(err error) []string
	// RebootRequired reports whether the distro says a reboot is needed.
	RebootRequired(ctx context.Context) (bool, error)
	// ServicesToRestart lists systemd units running outdated code/libraries.
	ServicesToRestart(ctx context.Context) ([]string, error)
}

// Holder is implemented by backends that need persistent package holds
// (apt); dnf uses --exclude on the command line instead.
type Holder interface {
	SetHolds(ctx context.Context, hold, unhold []string) error
}

// Preflighter checks (and optionally repairs) the package database. It returns
// the packages that are still broken (half-configured) afterwards.
type Preflighter interface {
	Preflight(ctx context.Context, repair bool) (broken []string, err error)
}

// UpgradeFirst is implemented by backends that do not support partial
// upgrades (Arch): installing before the full upgrade is not allowed, so
// queued tasks run after it and an immediate install is upgrade-then-install.
type UpgradeFirst interface{ UpgradeBeforeTasks() bool }

// Noticer reports things a human should look at that are not packages
// (configuration files waiting to be merged).
type Noticer interface {
	Notices(ctx context.Context) []string
}

// RepoLivepatcher installs live patches for the running kernel from the
// distribution's package repositories.
type RepoLivepatcher interface {
	RepoLivepatch(ctx context.Context, running string) (bool, error)
}

const (
	aptGetBin      = "/usr/bin/apt-get"
	aptMarkBin     = "/usr/bin/apt-mark"
	dpkgBin        = "/usr/bin/dpkg"
	dpkgQueryBin   = "/usr/bin/dpkg-query"
	rpmBin         = "/usr/bin/rpm"
	dnfBin         = "/usr/bin/dnf"
	needrestartBin = "/usr/sbin/needrestart"
	pacmanBin      = "/usr/bin/pacman"
	kpatchBin      = "/usr/sbin/kpatch"
	systemctlBin   = "/usr/bin/systemctl"
)

func detectBackend(name string, r Runner, cfg *Config) (Backend, error) {
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	switch name {
	case "apt":
		return &aptBackend{r, cfg}, nil
	case "dnf":
		return &dnfBackend{r, cfg}, nil
	case "pacman":
		return &pacmanBackend{r, cfg}, nil
	}
	switch {
	case exists(dnfBin):
		return &dnfBackend{r, cfg}, nil
	case exists(aptGetBin):
		return &aptBackend{r, cfg}, nil
	case exists(pacmanBin):
		return &pacmanBackend{r, cfg}, nil
	}
	return nil, fmt.Errorf("none of %s, %s or %s found", dnfBin, aptGetBin, pacmanBin)
}

// ---------------------------------------------------------------- apt

type aptBackend struct {
	r   Runner
	cfg *Config
}

func (a *aptBackend) Name() string { return "apt" }

func (a *aptBackend) env() []string {
	return []string{
		"DEBIAN_FRONTEND=noninteractive",
		"APT_LISTCHANGES_FRONTEND=none",
		"NEEDRESTART_SUSPEND=1", // we run needrestart ourselves, after the upgrade
	}
}

func (a *aptBackend) opts() []string {
	return []string{
		"-y", "-q",
		"-o", "Dpkg::Options::=--force-confdef",
		"-o", "Dpkg::Options::=--force-confold",
		"-o", "DPkg::Lock::Timeout=300",
	}
}

func (a *aptBackend) Refresh(ctx context.Context) ([]string, error) {
	if err := a.r.Run(ctx, a.env(), aptGetBin, "update", "-q", "-o", "DPkg::Lock::Timeout=300"); err != nil {
		return nil, err
	}
	// `apt-get update` exits 0 even when some sources could not be fetched.
	return refreshWarnings(a.r.LastTail()), nil
}

var refreshWarnRe = regexp.MustCompile(`^(Err:|W: Failed to fetch|W: GPG error|W: Some index files failed|E: Some index files failed|W: An error occurred during the signature verification|W: The repository .* (does not have|is not signed))`)

func refreshWarnings(tail string) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range strings.Split(strings.ReplaceAll(tail, "\r", ""), "\n") {
		l = strings.TrimSpace(l)
		if refreshWarnRe.MatchString(l) && !seen[l] {
			seen[l] = true
			out = append(out, truncate(l, 200))
		}
		if len(out) == 5 {
			break
		}
	}
	return out
}

var aptInstRe = regexp.MustCompile(`^Inst (\S+)( \[[^\]]*\])?`)

func (a *aptBackend) simulate(ctx context.Context, args ...string) (Plan, error) {
	full := append([]string{"-s", "-q", "-o", "Debug::NoLocking=1"}, args...)
	out, code, err := a.r.Capture(ctx, aptGetBin, full...)
	if err != nil {
		return Plan{}, err
	}
	if code != 0 {
		return Plan{}, fmt.Errorf("apt-get %s exited %d (broken or held-back dependencies?):\n%s", strings.Join(args, " "), code, tail(out, 12))
	}
	return parseAptPlan(out), nil
}

func (a *aptBackend) Plan(ctx context.Context, _ []string) (Plan, error) {
	return a.simulate(ctx, "dist-upgrade")
}

func (a *aptBackend) PlanChange(ctx context.Context, action string, pkgs []string) (Plan, error) {
	return a.simulate(ctx, append([]string{action}, pkgs...)...)
}

func (a *aptBackend) Pending(ctx context.Context, hold []string) ([]string, error) {
	p, err := a.Plan(ctx, hold)
	if err != nil {
		return nil, err
	}
	return sortedUnique(append(append([]string(nil), p.UpgradeNames...), p.KeptBack...)), nil
}

func (a *aptBackend) Installed(ctx context.Context) (map[string][]string, error) {
	out, code, err := a.r.Capture(ctx, dpkgQueryBin, "-W", "-f", "${binary:Package}\t${Version}\t${db:Status-Abbrev}\n")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("dpkg-query exited %d", code)
	}
	return parseInstalled(out, true), nil
}

// parseInstalled reads "name<TAB>version[<TAB>status]" lines. With status,
// only fully installed ("ii") packages are counted.
func parseInstalled(out string, hasStatus bool) map[string][]string {
	m := map[string][]string{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimRight(l, "\r"), "\t")
		if len(f) < 2 || f[0] == "" {
			continue
		}
		if hasStatus && (len(f) < 3 || !strings.HasPrefix(strings.TrimSpace(f[2]), "ii")) {
			continue
		}
		m[f[0]] = append(m[f[0]], f[1])
	}
	return m
}

func (a *aptBackend) FailedPackages(err error) []string { return aptFailedPackages(outputTail(err)) }

func parseAptPlan(out string) Plan {
	p := Plan{Known: true}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) >= 2 && (f[0] == "Remv" || f[0] == "Purg"):
			p.Removals++
			p.RemovedNames = append(p.RemovedNames, stripArch(f[1]))
		case strings.HasPrefix(line, "Inst "):
			if m := aptInstRe.FindStringSubmatch(line); m != nil && m[2] != "" {
				p.Upgrades++
				p.UpgradeNames = append(p.UpgradeNames, stripArch(m[1]))
			} else {
				p.Installs++
			}
		}
	}
	p.KeptBack = parseKeptBack(out)
	return p
}

func stripArch(n string) string { n, _, _ = strings.Cut(n, ":"); return n }

func parseKeptBack(out string) []string {
	var names []string
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		if !strings.Contains(l, "have been kept back") {
			continue
		}
		for _, n := range lines[i+1:] {
			if !strings.HasPrefix(n, "  ") {
				break
			}
			for _, f := range strings.Fields(n) {
				if pkgRe.MatchString(f) {
					names = append(names, stripArch(f))
				}
			}
		}
	}
	return names
}

var dpkgErrRe = regexp.MustCompile(`dpkg: error processing package (\S+) \(`)

// aptFailedPackages names the packages dpkg could not unpack or configure.
func aptFailedPackages(out string) []string {
	var names []string
	add := func(n string) {
		n = stripArch(strings.TrimSpace(n))
		if pkgRe.MatchString(n) && !strings.HasSuffix(n, ".deb") {
			names = append(names, n)
		}
	}
	inList := false
	for _, l := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		switch {
		case strings.HasPrefix(l, "Errors were encountered while processing"):
			inList = true
			continue
		case inList && strings.HasPrefix(l, " ") && len(strings.Fields(l)) > 0:
			add(strings.Fields(l)[0])
			continue
		case inList:
			inList = false
		}
		if m := dpkgErrRe.FindStringSubmatch(l); m != nil {
			add(m[1])
		}
	}
	return sortedUnique(names)
}

func sortedUnique(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// dist-upgrade (not upgrade): new kernel packages are new package names and
// "upgrade" would hold them back forever.
func (a *aptBackend) Upgrade(ctx context.Context, _ []string) error {
	return a.r.Run(ctx, a.env(), aptGetBin, append(a.opts(), "dist-upgrade")...)
}

func (a *aptBackend) Install(ctx context.Context, pkgs []string) error {
	return a.r.Run(ctx, a.env(), aptGetBin, append(append(a.opts(), "install"), pkgs...)...)
}

func (a *aptBackend) Remove(ctx context.Context, pkgs []string) error {
	return a.r.Run(ctx, a.env(), aptGetBin, append(append(a.opts(), "remove"), pkgs...)...)
}

func (a *aptBackend) Purge(ctx context.Context, pkgs []string) error {
	return a.r.Run(ctx, a.env(), aptGetBin, append(append(a.opts(), "purge"), pkgs...)...)
}

func (a *aptBackend) Autoremove(ctx context.Context) error {
	return a.r.Run(ctx, a.env(), aptGetBin, append(a.opts(), "autoremove")...)
}

func (a *aptBackend) CleanCache(ctx context.Context) error {
	return a.r.Run(ctx, a.env(), aptGetBin, "clean", "-q")
}

// SetHolds holds/unholds one package at a time. Holding a package that is not
// installed is harmless and only warned about; any other failure is an error.
func (a *aptBackend) SetHolds(ctx context.Context, hold, unhold []string) error {
	for _, p := range hold {
		if err := a.r.Run(ctx, nil, aptMarkBin, "hold", p); err != nil {
			if a.installed(ctx, p) {
				return fmt.Errorf("apt-mark hold %s: %w", p, err)
			}
			slog.Warn("cannot hold package that is not installed", "package", p)
		}
	}
	for _, p := range unhold {
		if err := a.r.Run(ctx, nil, aptMarkBin, "unhold", p); err != nil {
			slog.Warn("apt-mark unhold failed", "package", p, "err", err)
		}
	}
	return nil
}

func (a *aptBackend) installed(ctx context.Context, pkg string) bool {
	_, code, err := a.r.Capture(ctx, dpkgBin, "-s", pkg)
	return err == nil && code == 0
}

// parseAudit extracts the package names from `dpkg --audit` output: the
// package lines are the ones indented by a single space.
func parseAudit(out string) []string {
	var names []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "  ") {
			if f := strings.Fields(l); len(f) > 0 && pkgRe.MatchString(f[0]) {
				names = append(names, stripArch(f[0]))
			}
		}
	}
	return sortedUnique(names)
}

// Preflight returns the packages that are still half-configured. A failed
// repair is NOT an error: apt-get still upgrades everything else around a
// package that will not configure (verified against real apt), so one broken
// package must not freeze updates for the whole machine.
func (a *aptBackend) Preflight(ctx context.Context, repair bool) ([]string, error) {
	audit := func() ([]string, string, error) {
		out, _, err := a.r.Capture(ctx, dpkgBin, "--audit")
		return parseAudit(out), strings.TrimSpace(out), err
	}
	broken, raw, err := audit()
	if err != nil {
		return nil, err
	}
	if raw == "" || !repair {
		return broken, nil
	}
	slog.Warn("dpkg database is inconsistent, attempting dpkg --configure -a", "packages", broken)
	if err := a.r.Run(ctx, a.env(), dpkgBin, "--configure", "-a", "--force-confdef", "--force-confold"); err != nil {
		slog.Warn("dpkg --configure -a did not succeed", "err", err)
	}
	if a.cfg != nil && a.cfg.DryRun {
		return broken, nil
	}
	broken, _, err = audit()
	return broken, err
}

func (a *aptBackend) RebootRequired(context.Context) (bool, error) {
	for _, p := range []string{"/var/run/reboot-required", "/run/reboot-required"} {
		if _, err := os.Stat(p); err == nil {
			return true, nil
		}
	}
	return false, nil
}

func (a *aptBackend) ServicesToRestart(ctx context.Context) ([]string, error) {
	nr := needrestartPath()
	if nr == "" {
		slog.Warn("needrestart is not installed; cannot detect services needing restart (apt install needrestart)")
		return nil, nil
	}
	out, code, err := a.r.Capture(ctx, nr, "-b", "-r", "l")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("needrestart exited %d", code)
	}
	return parseNeedrestart(out), nil
}

// needrestartPath: /usr/sbin on Debian/Ubuntu, /usr/bin on Arch.
var needrestartPaths = []string{"/usr/sbin/needrestart", "/usr/bin/needrestart"}

func needrestartPath() string { return firstExisting(needrestartPaths) }

func parseNeedrestart(out string) []string {
	var svcs []string
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "NEEDRESTART-SVC:"); ok {
			if u := normalizeUnit(rest); u != "" {
				svcs = append(svcs, u)
			}
		}
	}
	return svcs
}

// ---------------------------------------------------------------- dnf

type dnfBackend struct {
	r   Runner
	cfg *Config
}

func (d *dnfBackend) Name() string { return "dnf" }

func (d *dnfBackend) upgradeArgs(hold []string) []string {
	args := []string{"upgrade"}
	if d.cfg != nil && d.cfg.Update.SecurityOnly {
		args = append(args, "--security")
	}
	if len(hold) > 0 {
		args = append(args, "--exclude="+strings.Join(hold, ","))
	}
	return args
}

func (d *dnfBackend) Refresh(ctx context.Context) ([]string, error) {
	return nil, d.r.Run(ctx, nil, dnfBin, "-y", "makecache")
}

var dnfSummaryRe = regexp.MustCompile(`(?mi)^\s*(Install|Installing|Upgrade|Upgrading|Remove|Removing|Downgrade|Downgrading|Reinstall|Reinstalling)\s*:?\s+(\d+)\s+packages?`)

func (d *dnfBackend) Plan(ctx context.Context, hold []string) (Plan, error) {
	return d.simulate(ctx, append(d.upgradeArgs(hold), "--assumeno"))
}

func (d *dnfBackend) PlanChange(ctx context.Context, action string, pkgs []string) (Plan, error) {
	verb := "install"
	if action != "install" {
		verb = "remove"
	}
	return d.simulate(ctx, append([]string{verb, "--assumeno"}, pkgs...))
}

func (d *dnfBackend) simulate(ctx context.Context, args []string) (Plan, error) {
	out, _, err := d.r.Capture(ctx, dnfBin, args...)
	if err != nil {
		return Plan{}, err
	}
	return parseDnfPlan(out)
}

var dnfErrorRe = regexp.MustCompile(`(?mi)^(Error:|No match for argument|Problem( \d+)?:|Failed to|Cannot |Curl error)`)

// parseDnfPlan reads dnf's transaction summary. Output that is clearly an
// error is an error; output in a format we do not recognise is an UNKNOWN
// plan, not a failure, so a changed dnf output format cannot block patching.
func parseDnfPlan(out string) (Plan, error) {
	if strings.Contains(out, "Nothing to do") {
		return Plan{Known: true}, nil
	}
	ms := dnfSummaryRe.FindAllStringSubmatch(out, -1)
	if len(ms) == 0 {
		if dnfErrorRe.MatchString(out) {
			return Plan{}, fmt.Errorf("dnf could not resolve the transaction:\n%s", tail(out, 12))
		}
		slog.Warn("could not read dnf's transaction summary; the safety limits cannot be checked this time", "output", tail(out, 6))
		return Plan{Known: false}, nil
	}
	p := Plan{Known: true}
	for _, m := range ms {
		n, _ := strconv.Atoi(m[2])
		switch strings.ToLower(m[1])[:3] {
		case "ins":
			p.Installs += n
		case "upg", "dow", "rei":
			p.Upgrades += n
		case "rem":
			p.Removals += n
		}
	}
	return p, nil
}

var dnfArches = map[string]bool{"x86_64": true, "aarch64": true, "noarch": true, "i686": true, "ppc64le": true, "s390x": true, "armv7hl": true}

// Pending uses `dnf check-update`: exit 100 = updates available (listed),
// 0 = none, anything else = failure.
func (d *dnfBackend) Pending(ctx context.Context, hold []string) ([]string, error) {
	args := []string{"-q", "check-update"}
	if d.cfg != nil && d.cfg.Update.SecurityOnly {
		args = append(args, "--security")
	}
	if len(hold) > 0 {
		args = append(args, "--exclude="+strings.Join(hold, ","))
	}
	out, code, err := d.r.Capture(ctx, dnfBin, args...)
	if err != nil {
		return nil, err
	}
	switch code {
	case 0:
		return nil, nil
	case 100:
	default:
		return nil, fmt.Errorf("dnf check-update exited %d", code)
	}
	var names []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			if len(names) > 0 {
				break
			}
			continue
		}
		if strings.HasPrefix(l, "Obsoleting") || len(f) < 3 {
			break
		}
		name := f[0]
		if i := strings.LastIndex(name, "."); i > 0 && dnfArches[name[i+1:]] {
			name = name[:i]
		}
		if pkgRe.MatchString(name) {
			names = append(names, name)
		}
	}
	return sortedUnique(names), nil
}

var (
	dnfScriptletRe = regexp.MustCompile(`Error in \w+ scriptlet in rpm package (\S+)`)
	dnfConflictRe  = regexp.MustCompile(`from install of (\S+) conflicts`)
	nevraRe        = regexp.MustCompile(`^(.+)-[^-]+-[^-]+\.[A-Za-z0-9_]+$`)
)

func (d *dnfBackend) Installed(ctx context.Context) (map[string][]string, error) {
	out, code, err := d.r.Capture(ctx, rpmBin, "-qa", "--qf", "%{NAME}.%{ARCH}\t%{VERSION}-%{RELEASE}\n")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("rpm -qa exited %d", code)
	}
	return parseInstalled(out, false), nil
}

func (d *dnfBackend) FailedPackages(err error) []string { return dnfFailedPackages(outputTail(err)) }

func dnfFailedPackages(out string) []string {
	var names []string
	add := func(n string) {
		if m := nevraRe.FindStringSubmatch(n); m != nil {
			n = m[1]
		}
		if pkgRe.MatchString(n) {
			names = append(names, n)
		}
	}
	for _, m := range dnfScriptletRe.FindAllStringSubmatch(out, -1) {
		add(m[1])
	}
	for _, m := range dnfConflictRe.FindAllStringSubmatch(out, -1) {
		add(m[1])
	}
	return sortedUnique(names)
}

func (d *dnfBackend) Upgrade(ctx context.Context, hold []string) error {
	return d.r.Run(ctx, nil, dnfBin, append([]string{"-y"}, d.upgradeArgs(hold)...)...)
}

func (d *dnfBackend) Install(ctx context.Context, pkgs []string) error {
	return d.r.Run(ctx, nil, dnfBin, append([]string{"-y", "install"}, pkgs...)...)
}

func (d *dnfBackend) Remove(ctx context.Context, pkgs []string) error {
	return d.r.Run(ctx, nil, dnfBin, append([]string{"-y", "remove"}, pkgs...)...)
}

func (d *dnfBackend) Purge(ctx context.Context, pkgs []string) error { return d.Remove(ctx, pkgs) }

func (d *dnfBackend) Autoremove(ctx context.Context) error {
	return d.r.Run(ctx, nil, dnfBin, "-y", "autoremove")
}

func (d *dnfBackend) CleanCache(ctx context.Context) error {
	return d.r.Run(ctx, nil, dnfBin, "-y", "clean", "packages")
}

// needs-restarting ships in dnf-plugins-core (dnf4) / the dnf5 core.
// Exit 1 means "reboot required"; any other non-zero is a real failure.
func (d *dnfBackend) RebootRequired(ctx context.Context) (bool, error) {
	_, code, err := d.r.Capture(ctx, dnfBin, "needs-restarting", "-r")
	if err != nil {
		return false, err
	}
	switch code {
	case 0:
		return false, nil
	case 1:
		return true, nil
	}
	return false, fmt.Errorf("dnf needs-restarting -r exited %d (is dnf-plugins-core installed?)", code)
}

func (d *dnfBackend) ServicesToRestart(ctx context.Context) ([]string, error) {
	out, code, err := d.r.Capture(ctx, dnfBin, "needs-restarting", "-s")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("dnf needs-restarting -s exited %d", code)
	}
	var svcs []string
	for _, line := range strings.Split(out, "\n") {
		if u := normalizeUnit(line); u != "" {
			svcs = append(svcs, u)
		}
	}
	return svcs, nil
}

var unitRe = regexp.MustCompile(`^[A-Za-z0-9:_.@][A-Za-z0-9:_.@\\-]*$`)

// normalizeUnit returns "name.service" for a plausible unit name, else "".
// A leading '-' is refused so a unit name can never be read as an option.
func normalizeUnit(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || !unitRe.MatchString(s) {
		return ""
	}
	if !strings.Contains(s, ".") {
		return s + ".service"
	}
	if !strings.HasSuffix(s, ".service") {
		return ""
	}
	return s
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
