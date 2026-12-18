package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
)

// Backend hides the differences between apt and dnf.
type Backend interface {
	Name() string
	Refresh(ctx context.Context) error
	Upgrade(ctx context.Context, hold []string) error
	Install(ctx context.Context, pkgs []string) error
	Remove(ctx context.Context, pkgs []string) error
	Autoremove(ctx context.Context) error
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

const (
	aptGetBin      = "/usr/bin/apt-get"
	aptMarkBin     = "/usr/bin/apt-mark"
	dnfBin         = "/usr/bin/dnf"
	needrestartBin = "/usr/sbin/needrestart"
)

func detectBackend(name string, r Runner) (Backend, error) {
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	switch name {
	case "apt":
		return &aptBackend{r}, nil
	case "dnf":
		return &dnfBackend{r}, nil
	}
	switch {
	case exists(dnfBin):
		return &dnfBackend{r}, nil
	case exists(aptGetBin):
		return &aptBackend{r}, nil
	}
	return nil, fmt.Errorf("neither %s nor %s found", dnfBin, aptGetBin)
}

// ---------------------------------------------------------------- apt

type aptBackend struct{ r Runner }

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

func (a *aptBackend) Autoremove(ctx context.Context) error {
	return a.r.Run(ctx, a.env(), aptGetBin, append(a.opts(), "autoremove")...)
}

func (a *aptBackend) SetHolds(ctx context.Context, hold, unhold []string) error {
	if len(hold) > 0 {
		if err := a.r.Run(ctx, nil, aptMarkBin, append([]string{"hold"}, hold...)...); err != nil {
			return err
		}
	}
	if len(unhold) > 0 {
		return a.r.Run(ctx, nil, aptMarkBin, append([]string{"unhold"}, unhold...)...)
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

type dnfBackend struct{ r Runner }

func (d *dnfBackend) Name() string { return "dnf" }

func (d *dnfBackend) Refresh(ctx context.Context) error {
	return d.r.Run(ctx, nil, dnfBin, "-y", "makecache")
}

func (d *dnfBackend) Upgrade(ctx context.Context, hold []string) error {
	args := []string{"-y", "upgrade", "--refresh"}
	if len(hold) > 0 {
		args = append(args, "--exclude="+strings.Join(hold, ","))
	}
	return d.r.Run(ctx, nil, dnfBin, args...)
}

func (d *dnfBackend) Install(ctx context.Context, pkgs []string) error {
	return d.r.Run(ctx, nil, dnfBin, append([]string{"-y", "install"}, pkgs...)...)
}

func (d *dnfBackend) Remove(ctx context.Context, pkgs []string) error {
	return d.r.Run(ctx, nil, dnfBin, append([]string{"-y", "remove"}, pkgs...)...)
}

func (d *dnfBackend) Autoremove(ctx context.Context) error {
	return d.r.Run(ctx, nil, dnfBin, "-y", "autoremove")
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

var unitRe = regexp.MustCompile(`^[A-Za-z0-9:_.@\\-]+$`)

// normalizeUnit returns "name.service" for a plausible unit name, else "".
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
