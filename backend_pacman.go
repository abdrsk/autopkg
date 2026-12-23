package main

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Arch Linux (pacman). Official repositories only; the AUR is out of scope.
//
// What is different from apt and dnf, and how autopkg deals with it:
//
//   - Arch does not support partial upgrades: installing a package on top of
//     freshly synced databases without upgrading everything is unsupported
//     (it can break the system). So for pacman, queued installs run AFTER the
//     full upgrade, and an immediate install is "upgrade everything, then
//     install" (UpgradeBeforeTasks).
//   - Kernels have no version in /boot/vmlinuz-linux; the installed version is
//     in /usr/lib/modules/<version>/ (KernelLocator).
//   - pacman never removes conflicting packages with --noconfirm (it fails
//     instead), so an upgrade cannot silently remove packages.
//   - A killed pacman leaves /var/lib/pacman/db.lck behind; the preflight
//     removes it when no pacman is running.
//   - New config files arrive as *.pacnew and need merging by a human; they are
//     reported as notices.
//   - Holds are --ignore options, like dnf's --exclude.

type pacmanBackend struct {
	r   Runner
	cfg *Config
}

// Overridable for tests.
var (
	pacmanLockFile = "/var/lib/pacman/db.lck"
	modulesDir     = "/usr/lib/modules"
	pacnewRoot     = "/etc"
	paccachePaths  = []string{"/usr/bin/paccache"}
	pacmanRunning  = func() []int { return processesNamed("pacman") }
)

func (p *pacmanBackend) Name() string { return "pacman" }

// UpgradeBeforeTasks: see the comment at the top of the file.
func (p *pacmanBackend) UpgradeBeforeTasks() bool { return true }

func (p *pacmanBackend) base() []string { return []string{"--noconfirm", "--noprogressbar"} }

func ignoreArgs(hold []string) []string {
	if len(hold) == 0 {
		return nil
	}
	return []string{"--ignore", strings.Join(hold, ",")}
}

func (p *pacmanBackend) Refresh(ctx context.Context) ([]string, error) {
	return nil, p.r.Run(ctx, nil, pacmanBin, append([]string{"-Sy"}, p.base()...)...)
}

// targets parses `--print --print-format "%n|%v"` output.
func parsePacmanTargets(out string) (names []string) {
	for _, l := range strings.Split(out, "\n") {
		if n, _, ok := strings.Cut(strings.TrimSpace(l), "|"); ok && pkgRe.MatchString(n) {
			names = append(names, n)
		}
	}
	return sortedUnique(names)
}

func (p *pacmanBackend) printTargets(ctx context.Context, args ...string) ([]string, error) {
	full := append(args, "--print", "--print-format", "%n|%v")
	out, code, err := p.r.Capture(ctx, pacmanBin, full...)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("pacman %s exited %d:\n%s", strings.Join(args, " "), code, tail(out, 8))
	}
	return parsePacmanTargets(out), nil
}

func (p *pacmanBackend) upgradable(ctx context.Context) ([]string, error) {
	out, code, err := p.r.Capture(ctx, pacmanBin, "-Qu", "-q")
	if err != nil {
		return nil, err
	}
	if code != 0 && strings.TrimSpace(out) != "" { // exit 1 with no output just means "nothing to upgrade"
		return nil, fmt.Errorf("pacman -Qu exited %d", code)
	}
	var names []string
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) > 0 && pkgRe.MatchString(f[0]) {
			names = append(names, f[0])
		}
	}
	return sortedUnique(names), nil
}

func (p *pacmanBackend) Plan(ctx context.Context, hold []string) (Plan, error) {
	targets, err := p.printTargets(ctx, append([]string{"-Su"}, ignoreArgs(hold)...)...)
	if err != nil {
		return Plan{}, err
	}
	up, err := p.upgradable(ctx)
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{Known: true}
	for _, t := range targets {
		if contains(up, t) {
			plan.Upgrades++
			plan.UpgradeNames = append(plan.UpgradeNames, t)
		} else {
			plan.Installs++
		}
	}
	for _, u := range up { // upgradable, but not part of this transaction: ignored or blocked
		if !contains(targets, u) && !contains(hold, u) {
			plan.KeptBack = append(plan.KeptBack, u)
		}
	}
	return plan, nil
}

func (p *pacmanBackend) PlanChange(ctx context.Context, action string, pkgs []string) (Plan, error) {
	var targets []string
	var err error
	if action == "install" {
		targets, err = p.printTargets(ctx, append([]string{"-S", "--needed"}, pkgs...)...)
	} else {
		flags := "-R"
		if action == "purge" {
			flags = "-Rn"
		}
		targets, err = p.printTargets(ctx, append([]string{flags}, pkgs...)...)
	}
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{Known: true}
	if action == "install" {
		plan.Installs = len(targets)
	} else {
		plan.Removals, plan.RemovedNames = len(targets), targets
	}
	return plan, nil
}

func (p *pacmanBackend) Pending(ctx context.Context, _ []string) ([]string, error) {
	return p.upgradable(ctx)
}

// Upgrade is the one full system upgrade (-Su; the databases were synced by
// Refresh). If the keyring itself is out of date it goes first: signatures of
// the other packages may depend on it (Arch's own advice for systems that have
// not been updated for a while).
func (p *pacmanBackend) Upgrade(ctx context.Context, hold []string) error {
	if up, err := p.upgradable(ctx); err == nil && contains(up, "archlinux-keyring") && !contains(hold, "archlinux-keyring") {
		if err := p.r.Run(ctx, nil, pacmanBin, append([]string{"-S", "--needed"}, append(p.base(), "archlinux-keyring")...)...); err != nil {
			return fmt.Errorf("updating archlinux-keyring first: %w", err)
		}
	}
	args := append([]string{"-Su"}, p.base()...)
	return p.r.Run(ctx, nil, pacmanBin, append(args, ignoreArgs(hold)...)...)
}

func (p *pacmanBackend) Install(ctx context.Context, pkgs []string) error {
	return p.r.Run(ctx, nil, pacmanBin, append(append([]string{"-S", "--needed"}, p.base()...), pkgs...)...)
}

func (p *pacmanBackend) Remove(ctx context.Context, pkgs []string) error {
	return p.r.Run(ctx, nil, pacmanBin, append(append([]string{"-R"}, p.base()...), pkgs...)...)
}

func (p *pacmanBackend) Purge(ctx context.Context, pkgs []string) error {
	return p.r.Run(ctx, nil, pacmanBin, append(append([]string{"-Rn"}, p.base()...), pkgs...)...)
}

// Autoremove removes orphans (dependencies nothing needs any more).
func (p *pacmanBackend) Autoremove(ctx context.Context) error {
	out, _, err := p.r.Capture(ctx, pacmanBin, "-Qdtq")
	if err != nil {
		return err
	}
	var orphans []string
	for _, l := range strings.Split(out, "\n") {
		if n := strings.TrimSpace(l); pkgRe.MatchString(n) {
			orphans = append(orphans, n)
		}
	}
	if len(orphans) == 0 {
		return nil
	}
	return p.r.Run(ctx, nil, pacmanBin, append(append([]string{"-Rns"}, p.base()...), orphans...)...)
}

// CleanCache uses paccache (pacman-contrib), which keeps the last versions.
// `pacman -Sc` is avoided: with --noconfirm it also drops unused sync databases.
func (p *pacmanBackend) CleanCache(ctx context.Context) error {
	pc := firstExisting(paccachePaths)
	if pc == "" {
		slog.Info("paccache is not installed (pacman-contrib); not cleaning the package cache")
		return nil
	}
	return p.r.Run(ctx, nil, pc, "-r", "-k2")
}

func (p *pacmanBackend) Installed(ctx context.Context) (map[string][]string, error) {
	out, code, err := p.r.Capture(ctx, pacmanBin, "-Q")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("pacman -Q exited %d", code)
	}
	m := map[string][]string{}
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) == 2 {
			m[f[0]] = append(m[f[0]], f[1])
		}
	}
	return m, nil
}

var (
	pacConflictRe = regexp.MustCompile(`(?m)^(\S+): \S.* exists in filesystem`)
	pacRequiredRe = regexp.MustCompile(`(?m)required by (\S+)\s*$`)
	pacBreaksRe   = regexp.MustCompile(`(?m)^:: installing (\S+) \([^)]*\) breaks dependency`)
	pacCannotRe   = regexp.MustCompile(`a dependency of "([^"]+)"`)
	pacFileRe     = regexp.MustCompile(`failed retrieving file '([^']+)'`)
	pacPkgFileRe  = regexp.MustCompile(`^(.+)-[^-]+-[^-]+-[^-]+\.pkg\.tar`)
)

func (p *pacmanBackend) FailedPackages(err error) []string {
	return pacmanFailedPackages(outputTail(err))
}

// pacmanFailedPackages names the packages behind a failed transaction. pacman
// aborts the whole transaction for these, so excluding them (--ignore) and
// running again is a genuine way forward.
func pacmanFailedPackages(out string) []string {
	var names []string
	add := func(n string) {
		if pkgRe.MatchString(n) {
			names = append(names, n)
		}
	}
	for _, m := range pacConflictRe.FindAllStringSubmatch(out, -1) {
		add(m[1])
	}
	for _, re := range []*regexp.Regexp{pacRequiredRe, pacBreaksRe, pacCannotRe} {
		for _, m := range re.FindAllStringSubmatch(out, -1) {
			add(strings.Trim(m[1], `'"`))
		}
	}
	for _, m := range pacFileRe.FindAllStringSubmatch(out, -1) {
		if mm := pacPkgFileRe.FindStringSubmatch(m[1]); mm != nil {
			add(mm[1])
		}
	}
	return sortedUnique(names)
}

// RebootRequired: when a kernel package is upgraded, pacman deletes the old
// /usr/lib/modules/<version>; a running kernel whose directory is gone can no
// longer load modules, which is the one reliable "reboot now" signal on Arch.
func (p *pacmanBackend) RebootRequired(context.Context) (bool, error) {
	running := kernelRelease()
	if running == "" {
		return false, nil
	}
	if _, err := os.Stat(filepath.Join(modulesDir, running)); os.IsNotExist(err) {
		return true, nil
	}
	return false, nil
}

func (p *pacmanBackend) ServicesToRestart(ctx context.Context) ([]string, error) {
	nr := needrestartPath()
	if nr == "" {
		slog.Warn("needrestart is not installed; cannot detect services needing restart (pacman -S needrestart)")
		return nil, nil
	}
	out, code, err := p.r.Capture(ctx, nr, "-b", "-r", "l")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("needrestart exited %d", code)
	}
	return parseNeedrestart(out), nil
}

// NewestKernel scans /usr/lib/modules for kernels of the running flavor.
func (p *pacmanBackend) NewestKernel(running string) string {
	entries, _ := os.ReadDir(modulesDir)
	flavor := kernelFlavor(running)
	best := ""
	for _, e := range entries {
		v := e.Name()
		if _, err := os.Stat(filepath.Join(modulesDir, v, "vmlinuz")); err != nil || kernelFlavor(v) != flavor {
			continue
		}
		if best == "" || versionCompare(v, best) > 0 {
			best = v
		}
	}
	return best
}

// KernelFiles: the image ships in the modules directory; the initramfs is
// named after the package base (linux, linux-lts, ...) recorded next to it.
func (p *pacmanBackend) KernelFiles(bootDir, ver string) (string, string) {
	img := filepath.Join(modulesDir, ver, "vmlinuz")
	b, err := os.ReadFile(filepath.Join(modulesDir, ver, "pkgbase"))
	if err != nil {
		return img, ""
	}
	base := strings.TrimSpace(string(b))
	for _, n := range []string{"initramfs-" + base + ".img", "initramfs-" + base + "-fallback.img"} {
		if f := filepath.Join(bootDir, n); fileExists(f) {
			return img, f
		}
	}
	return img, ""
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// Preflight clears the stale database lock a killed pacman leaves behind, but
// never while a pacman is really running. pacman has no "half-configured"
// state, so there are no broken packages to report.
func (p *pacmanBackend) Preflight(ctx context.Context, repair bool) ([]string, error) {
	if !fileExists(pacmanLockFile) {
		return nil, nil
	}
	if pids := pacmanRunning(); len(pids) > 0 {
		return nil, fmt.Errorf("another process is using pacman (pid %d): unable to lock database", pids[0])
	}
	if !repair {
		return nil, fmt.Errorf("stale pacman database lock %s (no pacman is running); safety.auto_repair removes it", pacmanLockFile)
	}
	slog.Warn("removing a stale pacman database lock (no pacman is running)", "file", pacmanLockFile)
	if p.cfg != nil && p.cfg.DryRun {
		return nil, nil
	}
	if err := os.Remove(pacmanLockFile); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("cannot remove the stale lock: %w", err)
	}
	return nil, nil
}

// Notices reports *.pacnew files: configuration files the upgrade could not
// merge itself.
func (p *pacmanBackend) Notices(context.Context) []string {
	var files []string
	_ = filepath.WalkDir(pacnewRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(path, ".pacnew") {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)
	if len(files) == 0 {
		return nil
	}
	shown := files
	if len(shown) > 5 {
		shown = shown[:5]
	}
	more := ""
	if len(files) > 5 {
		more = " and " + strconv.Itoa(len(files)-5) + " more"
	}
	return []string{fmt.Sprintf("%d configuration file(s) need merging by hand (pacdiff, from pacman-contrib): %s%s", len(files), strings.Join(shown, ", "), more)}
}

// processesNamed lists pids whose command name is name (except our own).
func processesNamed(name string) []int {
	var pids []int
	dirs, _ := filepath.Glob("/proc/[0-9]*/comm")
	for _, d := range dirs {
		b, err := os.ReadFile(d)
		if err != nil || strings.TrimSpace(string(b)) != name {
			continue
		}
		if pid, err := strconv.Atoi(strings.Split(d, "/")[2]); err == nil && pid != os.Getpid() {
			pids = append(pids, pid)
		}
	}
	return pids
}
