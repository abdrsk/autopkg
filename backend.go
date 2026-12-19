package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Plan is what an upgrade would do, computed with a simulation.
type Plan struct {
	Installs, Upgrades, Removals int
	Known                        bool // false if the output could not be understood
}

// Backend hides the differences between apt and dnf.
type Backend interface {
	Name() string
	Refresh(ctx context.Context) error
	Plan(ctx context.Context, hold []string) (Plan, error)
	Upgrade(ctx context.Context, hold []string) error
	Install(ctx context.Context, pkgs []string) error
	Remove(ctx context.Context, pkgs []string) error
	Purge(ctx context.Context, pkgs []string) error
	Autoremove(ctx context.Context) error
	CleanCache(ctx context.Context) error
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

// Preflighter checks (and optionally repairs) the package database.
type Preflighter interface {
	Preflight(ctx context.Context, repair bool) error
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
	dnfBin         = "/usr/bin/dnf"
	needrestartBin = "/usr/sbin/needrestart"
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
	}
	switch {
	case exists(dnfBin):
		return &dnfBackend{r, cfg}, nil
	case exists(aptGetBin):
		return &aptBackend{r, cfg}, nil
	}
	return nil, fmt.Errorf("neither %s nor %s found", dnfBin, aptGetBin)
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

func (a *aptBackend) Refresh(ctx context.Context) error {
	return a.r.Run(ctx, a.env(), aptGetBin, "update", "-q", "-o", "DPkg::Lock::Timeout=300")
}

var aptInstRe = regexp.MustCompile(`^Inst (\S+)( \[[^\]]*\])?`)

func (a *aptBackend) Plan(ctx context.Context, _ []string) (Plan, error) {
	out, code, err := a.r.Capture(ctx, aptGetBin, "-s", "-q", "-o", "Debug::NoLocking=1", "dist-upgrade")
	if err != nil {
		return Plan{}, err
	}
	if code != 0 {
		return Plan{}, fmt.Errorf("apt-get -s dist-upgrade exited %d (broken or held-back dependencies?):\n%s", code, tail(out, 12))
	}
	return parseAptPlan(out), nil
}

func parseAptPlan(out string) Plan {
	p := Plan{Known: true}
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "Remv "), strings.HasPrefix(line, "Purg "):
			p.Removals++
		case strings.HasPrefix(line, "Inst "):
			if m := aptInstRe.FindStringSubmatch(line); m != nil && m[2] != "" {
				p.Upgrades++
			} else {
				p.Installs++
			}
		}
	}
	return p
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

func (a *aptBackend) Preflight(ctx context.Context, repair bool) error {
	audit := func() (string, error) {
		out, _, err := a.r.Capture(ctx, dpkgBin, "--audit")
		return strings.TrimSpace(out), err
	}
	out, err := audit()
	if err != nil {
		return err
	}
	if out == "" {
		return nil
	}
	if !repair {
		return fmt.Errorf("dpkg reports packages in an inconsistent state (run: dpkg --configure -a):\n%s", tail(out, 10))
	}
	slog.Warn("dpkg database is inconsistent, attempting dpkg --configure -a", "audit", tail(out, 5))
	if err := a.r.Run(ctx, a.env(), dpkgBin, "--configure", "-a", "--force-confdef", "--force-confold"); err != nil {
		return fmt.Errorf("dpkg --configure -a failed: %w", err)
	}
	if a.cfg != nil && a.cfg.DryRun {
		return nil
	}
	if out, err = audit(); err != nil {
		return err
	}
	if out != "" {
		return fmt.Errorf("dpkg is still inconsistent after repair:\n%s", tail(out, 10))
	}
	return nil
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
	if _, err := os.Stat(needrestartBin); err != nil {
		slog.Warn("needrestart is not installed; cannot detect services needing restart (apt install needrestart)")
		return nil, nil
	}
	out, code, err := a.r.Capture(ctx, needrestartBin, "-b", "-r", "l")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("needrestart exited %d", code)
	}
	return parseNeedrestart(out), nil
}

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

func (d *dnfBackend) Refresh(ctx context.Context) error {
	return d.r.Run(ctx, nil, dnfBin, "-y", "makecache")
}

var dnfSummaryRe = regexp.MustCompile(`(?mi)^\s*(Install|Installing|Upgrade|Upgrading|Remove|Removing|Downgrade|Downgrading|Reinstall|Reinstalling)\s*:?\s+(\d+)\s+packages?`)

func (d *dnfBackend) Plan(ctx context.Context, hold []string) (Plan, error) {
	args := append(d.upgradeArgs(hold), "--assumeno")
	out, _, err := d.r.Capture(ctx, dnfBin, args...)
	if err != nil {
		return Plan{}, err
	}
	return parseDnfPlan(out)
}

func parseDnfPlan(out string) (Plan, error) {
	if strings.Contains(out, "Nothing to do") {
		return Plan{Known: true}, nil
	}
	ms := dnfSummaryRe.FindAllStringSubmatch(out, -1)
	if len(ms) == 0 {
		return Plan{}, fmt.Errorf("could not understand dnf's transaction summary:\n%s", tail(out, 12))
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
