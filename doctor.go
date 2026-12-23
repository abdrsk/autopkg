package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type finding struct{ level, msg string } // level: ok | warn | fail

// doctor inspects the host for the things that make autopkg ineffective or risky.
func (a *App) doctor(ctx context.Context) int {
	var fs []finding
	add := func(level, f string, args ...any) { fs = append(fs, finding{level, fmt.Sprintf(f, args...)}) }
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	active := func(unit string) bool {
		out, _, _ := a.run.Capture(ctx, systemctlBin, "is-enabled", unit)
		return strings.TrimSpace(out) == "enabled"
	}

	add("ok", "package manager backend: %s", a.be.Name())
	if !exists(systemctlBin) {
		add("fail", "systemd not found: services, health checks and restarts will not work")
	}

	// the shim
	for _, t := range []string{"apt", "apt-get", "dnf", "yum", "pacman"} {
		if !exists("/usr/bin/" + t) {
			continue
		}
		link, err := os.Readlink("/usr/local/bin/" + t)
		if err != nil || filepath.Base(link) != "autopkg" {
			add("warn", "/usr/local/bin/%s is not the autopkg shim: manual %s calls are not blocked", t, t)
		} else {
			add("ok", "shim in place for %s", t)
		}
	}
	if sudoers := readSudoers(); strings.Contains(sudoers, "secure_path") && !strings.Contains(sudoers, "/usr/local/bin") {
		add("warn", "sudo's secure_path lacks /usr/local/bin: `sudo apt/dnf ...` bypasses the shim (see README)")
	}

	// competing updaters
	for _, u := range []string{"apt-daily-upgrade.timer", "unattended-upgrades.service", "dnf-automatic.timer",
		"dnf-automatic-install.timer", "dnf-automatic-notifyonly.timer", "packagekit.service"} {
		if active(u) {
			add("warn", "%s is enabled and may compete for the package lock (install.sh --disable-competitors)", u)
		}
	}

	// tools
	if a.be.Name() == "apt" {
		if needrestartPath() != "" {
			add("ok", "needrestart present (service restarts work)")
		} else {
			add("warn", "needrestart missing: autopkg cannot detect services running outdated libraries (apt install needrestart)")
		}
	} else if _, code, err := a.run.Capture(ctx, dnfBin, "needs-restarting", "-r"); err != nil || code > 1 {
		add("warn", "`dnf needs-restarting` is unavailable (install dnf-plugins-core): reboot and service detection will not work")
	} else {
		add("ok", "dnf needs-restarting works")
	}
	if a.be.Name() == "pacman" {
		if firstExisting(paccachePaths) == "" {
			add("warn", "pacman-contrib is not installed: no package cache cleaning (paccache) and no pacdiff for merging .pacnew files")
		}
		if firstExisting([]string{"/usr/bin/rkhunter"}) == "" && !fileExists(modulesDir) {
			add("warn", "%s not found: autopkg cannot tell which kernels are installed", modulesDir)
		}
	}
	hasKexec := exists("/usr/sbin/kexec") || exists("/sbin/kexec") || exists("/usr/bin/kexec")
	for _, s := range a.cfg.Kernel.Strategy {
		if s == "kexec" && !hasKexec {
			add("warn", "kernel.strategy includes kexec but kexec-tools is not installed (it will fall through to the next mode)")
		}
	}
	if out, _, err := a.run.Capture(ctx, "/usr/bin/mokutil", "--sb-state"); err == nil && strings.Contains(out, "enabled") {
		add("warn", "Secure Boot is enabled: kexec only works with signed kernels (autopkg tries kexec_file_load first, then falls back)")
	}
	if contains(a.cfg.Kernel.Strategy, "livepatch") {
		switch a.be.Name() {
		case "dnf":
			if exists(kpatchBin) {
				add("ok", "kpatch tooling installed")
			} else {
				add("ok", "kpatch not installed yet; autopkg installs kpatch and kpatch-patch-<kernel> from the repositories when needed")
			}
		default:
			if !exists("/usr/bin/kcarectl") && !exists("/snap/bin/canonical-livepatch") && !exists("/usr/bin/canonical-livepatch") &&
				strings.TrimSpace(a.cfg.Kernel.Livepatch.Command) == "" {
				add("warn", "live patching requested but no vendor client or kernel.livepatch.command is configured on this apt system")
			}
		}
	}

	// space
	for _, c := range []struct {
		p  string
		mb int
	}{{a.paths.VarDir, a.cfg.Safety.MinFreeVarMB}, {a.paths.Boot, a.cfg.Safety.MinFreeBootMB}} {
		if !exists(c.p) {
			continue
		}
		if err := checkFree(c.p, c.mb); err != nil {
			add("fail", "%v", err)
		} else if f, err := freeMB(c.p); err == nil {
			add("ok", "%s: %d MB free", c.p, f)
		}
	}
	if st, err := a.paths.loadState(); err == nil {
		if st.paused(time.Now()) {
			add("warn", "autopkg is PAUSED until %s", st.PausedUntil.Local().Format("2006-01-02 15:04"))
		}
		if st.LastError != "" {
			add("warn", "last update cycle failed (%d in a row): %s", st.FailStreak, truncate(st.LastError, 200))
		}
		for _, b := range st.Broken {
			add("warn", "package %s is half-configured (since %s): fix it by hand, see `dpkg --audit`", b.Name, b.FirstSeen.Local().Format("2006-01-02"))
		}
		for _, q := range st.Quarantine {
			add("warn", "package %s is in quarantine (failed %dx, retry %s): %s", q.Name, q.Failures, q.RetryAt.Local().Format("2006-01-02"), truncate(q.Reason, 120))
		}
		for _, s := range st.Stuck {
			add("warn", "package %s has not updated for %s although updates are available", s.Name, time.Since(s.FirstSeen).Round(time.Hour))
		}
		for _, w := range st.RepoWarnings {
			add("warn", "repository problem: %s", w)
		}
		for _, n := range st.Notices {
			add("warn", "%s", n)
		}
		failed := 0
		for _, t := range st.Tasks {
			if t.Failed {
				failed++
			}
		}
		if failed > 0 {
			add("warn", "%d task(s) are parked as FAILED (autopkg tasks)", failed)
		}
	}
	if len(a.cfg.Health.Commands)+len(a.cfg.Health.Services) == 0 {
		add("warn", "no health checks configured ([health]): a bad update is only noticed by you")
	}
	if a.cfg.Notify.Command == "" && a.cfg.Notify.WebhookURL == "" {
		add("warn", "no notification channel configured ([notify]): failures and restarts are only in the journal")
	}

	worst := 0
	for _, f := range fs {
		tag := map[string]string{"ok": " OK ", "warn": "WARN", "fail": "FAIL"}[f.level]
		fmt.Printf("[%s] %s\n", tag, f.msg)
		if f.level == "warn" && worst < 1 {
			worst = 1
		}
		if f.level == "fail" {
			worst = 2
		}
	}
	if worst == 2 {
		return 1
	}
	return 0
}

func readSudoers() string {
	var b strings.Builder
	files, _ := filepath.Glob("/etc/sudoers.d/*")
	for _, f := range append([]string{"/etc/sudoers"}, files...) {
		if data, err := os.ReadFile(f); err == nil {
			b.Write(data)
		}
	}
	return b.String()
}
