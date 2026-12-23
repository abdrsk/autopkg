package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Variables so that tests can fake the machine.
var (
	kexecPaths = []string{"/usr/sbin/kexec", "/sbin/kexec", "/usr/bin/kexec"}
	bootIDFn   = func() string {
		b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
		return strings.TrimSpace(string(b))
	}
	uptimeFn = func() time.Duration {
		b, err := os.ReadFile("/proc/uptime")
		if err != nil {
			return 0
		}
		f := strings.Fields(string(b))
		if len(f) == 0 {
			return 0
		}
		secs, err := strconv.ParseFloat(f[0], 64)
		if err != nil {
			return 0
		}
		return time.Duration(secs * float64(time.Second))
	}
)

// kernelRelease is a variable so tests can fake the running kernel.
var kernelRelease = func() string {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// kernelTokens splits "6.8.0-49-generic" into [6 8 0 49 generic].
func kernelTokens(v string) []string {
	var toks []string
	var cur []rune
	kind := 0 // 1 digit, 2 letter
	flush := func() {
		if len(cur) > 0 {
			toks = append(toks, string(cur))
			cur = nil
		}
	}
	for _, r := range v {
		k := 0
		switch {
		case unicode.IsDigit(r):
			k = 1
		case unicode.IsLetter(r):
			k = 2
		}
		if k == 0 || k != kind {
			flush()
		}
		kind = k
		if k != 0 {
			cur = append(cur, r)
		}
	}
	flush()
	return toks
}

// kernelFlavor is the alphabetic skeleton ("generic", "elx"), so that we only
// ever compare a kernel against others of the same flavor and architecture.
func kernelFlavor(v string) string {
	var parts []string
	for _, t := range kernelTokens(v) {
		if _, err := strconv.Atoi(t); err != nil {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "|")
}

func versionCompare(a, b string) int {
	ta, tb := kernelTokens(a), kernelTokens(b)
	for i := 0; i < len(ta) && i < len(tb); i++ {
		x, xe := strconv.Atoi(ta[i])
		y, ye := strconv.Atoi(tb[i])
		switch {
		case xe == nil && ye == nil:
			if x != y {
				if x > y {
					return 1
				}
				return -1
			}
		case xe == nil:
			return 1
		case ye == nil:
			return -1
		default:
			if c := strings.Compare(ta[i], tb[i]); c != 0 {
				return c
			}
		}
	}
	switch {
	case len(ta) > len(tb):
		return 1
	case len(ta) < len(tb):
		return -1
	}
	return 0
}

// newestKernel returns the newest installed kernel version in bootDir with
// the same flavor as running ("" if none).
func newestKernel(bootDir, running string) string {
	files, _ := filepath.Glob(filepath.Join(bootDir, "vmlinuz-*"))
	flavor := kernelFlavor(running)
	best := ""
	for _, f := range files {
		v := strings.TrimPrefix(filepath.Base(f), "vmlinuz-")
		if strings.Contains(v, "rescue") || kernelFlavor(v) != flavor {
			continue
		}
		if best == "" || versionCompare(v, best) > 0 {
			best = v
		}
	}
	return best
}

// KernelLocator is implemented by backends whose distribution does not keep
// versioned kernels in /boot (Arch: the version is only in /usr/lib/modules).
type KernelLocator interface {
	// NewestKernel is the newest installed kernel of the running flavor.
	NewestKernel(running string) string
	// KernelFiles are the kernel image and initramfs to load for ver.
	KernelFiles(bootDir, ver string) (image, initrd string)
}

func (a *App) newestKernel(running string) string {
	if kl, ok := a.be.(KernelLocator); ok {
		return kl.NewestKernel(running)
	}
	return newestKernel(a.paths.Boot, running)
}

func (a *App) kernelFiles(ver string) (image, initrd string) {
	if kl, ok := a.be.(KernelLocator); ok {
		return kl.KernelFiles(a.paths.Boot, ver)
	}
	return filepath.Join(a.paths.Boot, "vmlinuz-"+ver), findInitrd(a.paths.Boot, ver)
}

func findInitrd(bootDir, ver string) string {
	for _, n := range []string{"initrd.img-" + ver, "initramfs-" + ver + ".img"} {
		p := filepath.Join(bootDir, n)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// postRebootWait keeps this process from starting another cycle while the
// system is going down.
var postRebootWait = 2 * time.Minute

func (a *App) rebootAllowedNow() (bool, string) {
	ok, err := inWindow(a.cfg.Kernel.RebootWindow, time.Now())
	if err != nil {
		return false, err.Error()
	}
	if !ok {
		return false, "outside reboot_window " + a.cfg.Kernel.RebootWindow
	}
	return true, ""
}

// restartGate decides whether a kexec/reboot may happen right now.
func (a *App) restartGate(ctx context.Context, blockReason string) (bool, string) {
	if st, err := a.paths.loadState(); err == nil && st.paused(time.Now()) {
		return false, "autopkg is paused"
	}
	if blockReason != "" {
		return false, blockReason
	}
	if ok, why := a.rebootAllowedNow(); !ok {
		return false, why
	}
	if a.cfg.Kernel.DeferIfLoggedIn {
		if out, _, err := a.run.Capture(ctx, "/usr/bin/who"); err == nil && strings.TrimSpace(out) != "" {
			return false, "users are logged in (kernel.defer_if_logged_in)"
		}
	}
	return true, ""
}

// kernelReady refuses to restart into a kernel whose files look incomplete
// (e.g. an interrupted package configuration left no initramfs).
func (a *App) kernelReady(ctx context.Context, ver string) error {
	if ver != "" {
		img, initrd := a.kernelFiles(ver)
		if fi, err := os.Stat(img); err != nil || fi.Size() == 0 {
			return fmt.Errorf("kernel image %s is missing or empty", img)
		}
		if initrd == "" {
			return fmt.Errorf("no initramfs for kernel %s in %s", ver, a.paths.Boot)
		}
		if fi, err := os.Stat(initrd); err != nil || fi.Size() == 0 {
			return fmt.Errorf("initramfs %s is empty", initrd)
		}
	}
	if pf, ok := a.be.(Preflighter); ok {
		broken, err := pf.Preflight(ctx, false)
		if err != nil {
			return fmt.Errorf("cannot check the package database: %w", err)
		}
		// An unrelated half-configured package is no reason to skip a security
		// restart; a broken kernel, bootloader or core library is.
		if core := a.protectedAmong(broken); len(core) > 0 {
			return fmt.Errorf("core package(s) are half-configured: %s", strings.Join(core, ", "))
		}
	}
	return nil
}

// noteBoot notices a new boot (by boot_id) and keeps track of the last FULL
// boot, i.e. one that went through firmware. A boot that follows a kexec we
// triggered does not count; any other boot is assumed to be a full one.
func (a *App) noteBoot() {
	id := bootIDFn()
	if id == "" {
		return
	}
	if st, err := a.paths.loadState(); err == nil && st.BootID == id {
		return
	}
	bootTime := time.Now().Add(-uptimeFn())
	a.record(func(s *State) {
		if s.BootID == id {
			return
		}
		viaKexec := s.RestartMode == "kexec"
		s.BootID, s.RestartMode = id, ""
		if !viaKexec || s.LastFullBoot.IsZero() {
			s.LastFullBoot = bootTime
		}
	})
}

// fullRebootDue reports whether kernel.full_reboot_every has elapsed.
func fullRebootDue(cfg *Config, st *State, now time.Time) (bool, string) {
	every := cfg.Kernel.FullRebootEvery
	if every <= 0 || st == nil || st.LastFullBoot.IsZero() {
		return false, ""
	}
	age := now.Sub(st.LastFullBoot)
	if age < every {
		return false, ""
	}
	return true, fmt.Sprintf("full reboot due: last one was %s ago (kernel.full_reboot_every=%s)", age.Round(time.Hour), every)
}

// checkRestartHappened notices a restart we asked for that never took place
// (the command returned success but the machine kept running).
func (a *App) checkRestartHappened() {
	st, err := a.paths.loadState()
	id := bootIDFn()
	if err != nil || id == "" || st.RebootReason != reasonInProgress || st.RestartBootID == "" || st.RestartBootID != id {
		return
	}
	a.record(func(s *State) {
		s.RebootPending, s.RebootReason, s.RestartMode, s.RestartBootID = true, "a restart was requested but the machine did not restart", "", ""
	})
	a.notify("failure", "a restart was requested but the machine did not restart (inhibited? hung shutdown?)")
}

const (
	kernelUpToDate     = "up-to-date"
	kernelLeaveToHuman = "leave-to-human"
	kernelAct          = "act"
)

// kernelNeed is the decision about the kernel, free of side effects so that
// handleKernel, `autopkg plan` and `autopkg why` all agree.
type kernelNeed struct {
	Running, Newest string
	Stale           bool
	NeedReboot      bool
	FullDue         bool
	FullWhy         string
	Reason          string
	Strategy        []string
	Action          string
}

func decideKernel(cfg *Config, running, newest string, needReboot bool, st *State, now time.Time) kernelNeed {
	n := kernelNeed{Running: running, Newest: newest, NeedReboot: needReboot}
	n.Stale = newest != "" && versionCompare(newest, running) > 0
	n.FullDue, n.FullWhy = fullRebootDue(cfg, st, now)
	if !n.Stale && !needReboot && !n.FullDue {
		n.Action = kernelUpToDate
		return n
	}
	n.Strategy = cfg.Kernel.Strategy
	n.Reason = "reboot required by installed updates"
	switch {
	case n.Stale:
		n.Reason = fmt.Sprintf("kernel %s installed, running %s", newest, running)
	case needReboot && !cfg.Kernel.RebootIfRequired && !n.FullDue:
		n.Action = kernelLeaveToHuman
		return n
	case !needReboot:
		n.Reason = n.FullWhy
	}
	if n.FullDue && n.Stale {
		n.Reason += "; " + n.FullWhy
	}
	if !n.Stale || n.FullDue {
		// glibc/systemd/microcode, or the periodic full reboot: kexec and live
		// patches do not help, only a plain reboot does (unless strategy is "none").
		n.Strategy = []string{"reboot"}
		if contains(cfg.Kernel.Strategy, "none") {
			n.Strategy = []string{"none"}
		}
	}
	n.Action = kernelAct
	return n
}

// setPending records a pending restart, notifying only when it changes.
func (a *App) setPending(reason string) {
	st, _ := a.paths.loadState()
	changed := st == nil || !st.RebootPending || st.RebootReason != reason
	a.record(func(s *State) { s.RebootPending, s.RebootReason = true, reason })
	if changed {
		a.notify("pending", "restart pending: "+reason)
	}
}

func (a *App) clearPending() {
	a.record(func(s *State) { s.RebootPending, s.RebootReason, s.StaleSince = false, "", time.Time{} })
}

// handleKernel brings the machine onto the newest kernel using the configured
// strategy chain, or records that a restart is pending until it is allowed.
// blockReason, if set, vetoes any restart (live patching is still allowed).
func (a *App) handleKernel(ctx context.Context, blockReason string) error {
	a.noteBoot()
	a.record(func(s *State) { sanitizeState(s, time.Now()) })
	a.checkRestartHappened()
	running := kernelRelease()
	newest := a.newestKernel(running)
	needReboot, err := a.be.RebootRequired(ctx)
	if err != nil {
		slog.Warn("could not query reboot-required", "err", err)
	}
	prev, _ := a.paths.loadState()
	need := decideKernel(a.cfg, running, newest, needReboot, prev, time.Now())
	stale, reason, strategy := need.Stale, need.Reason, need.Strategy
	already := prev != nil && prev.RebootPending // repeat visits while waiting are logged quietly
	lvl := slog.LevelInfo
	if already {
		lvl = slog.LevelDebug
	}
	if need.Action == kernelUpToDate {
		a.clearPending()
		slog.Info("kernel up to date", "running", running)
		return nil
	}

	now := time.Now()
	staleSince := now
	if stale {
		if prev != nil && !prev.StaleSince.IsZero() {
			staleSince = prev.StaleSince
		}
		a.record(func(s *State) {
			if s.StaleSince.IsZero() {
				s.StaleSince = now
			}
		})
	} else {
		a.record(func(s *State) { s.StaleSince = time.Time{} })
	}
	if need.Action == kernelLeaveToHuman {
		slog.Warn("reboot required by installed updates; reboot_if_required=false, leaving it to you")
		a.setPending(reason)
		return nil
	}
	slog.Log(ctx, lvl, "kernel action needed", "reason", reason, "strategy", strategy)

	var errs []error
	for _, mode := range strategy {
		switch mode {
		case "none":
			a.setPending(reason)
			return nil

		case "livepatch":
			if !stale {
				continue
			}
			ok, via, err := a.tryLivepatch(ctx, running)
			if err != nil {
				errs = append(errs, err)
			}
			if !ok {
				continue
			}
			if max := a.cfg.Kernel.Livepatch.MaxAge; max > 0 && now.Sub(staleSince) > max {
				slog.Warn("live patches are in place, but the newer kernel has been waiting longer than kernel.livepatch.max_age; moving on to a restart",
					"waiting", now.Sub(staleSince).Round(time.Hour), "max_age", max)
				continue
			}
			a.record(func(s *State) {
				s.RebootPending, s.RebootReason = false, ""
				s.LivepatchVia, s.LivepatchAt = via, time.Now()
			})
			slog.Info("running kernel is live-patched; the newer image will be used at the next restart", "installed", newest, "running", running)
			return nil

		case "kexec", "reboot":
			if mode == "kexec" && !stale {
				continue
			}
			if ok, why := a.restartGate(ctx, blockReason); !ok {
				slog.Log(ctx, lvl, "deferring restart", "mode", mode, "why", why)
				a.setPending(reason + " (" + why + ")")
				return nil
			}
			readyFor := ""
			if stale {
				readyFor = newest
			}
			if err := a.kernelReady(ctx, readyFor); err != nil {
				a.setPending(reason + " (not ready: " + err.Error() + ")")
				return fmt.Errorf("refusing to restart: %w", err)
			}
			if mode == "reboot" {
				return a.doReboot(ctx, reason, nil, systemctlBin, "reboot")
			}
			if err := a.tryKexec(ctx, newest, reason); err != nil {
				slog.Warn("kexec failed, trying next strategy", "err", err)
				errs = append(errs, err)
				continue
			}
			return nil
		}
	}
	a.setPending(reason + " (no strategy succeeded)")
	return fmt.Errorf("no kernel strategy succeeded for: %s: %w", reason, errors.Join(errs...))
}

func (a *App) tryKexec(ctx context.Context, ver, reason string) error {
	img, initrd := a.kernelFiles(ver)
	if initrd == "" {
		return fmt.Errorf("no initramfs found for %s", ver)
	}
	kexec := ""
	for _, p := range kexecPaths {
		if _, err := os.Stat(p); err == nil {
			kexec = p
			break
		}
	}
	if kexec == "" {
		return fmt.Errorf("kexec-tools is not installed")
	}
	// -s uses kexec_file_load, which is the variant that works under Secure Boot.
	err := a.run.Run(ctx, nil, kexec, "-s", "-l", img, "--initrd="+initrd, "--reuse-cmdline")
	if err != nil {
		slog.Info("kexec -s failed, trying the classic syscall", "err", err)
		err = a.run.Run(ctx, nil, kexec, "-l", img, "--initrd="+initrd, "--reuse-cmdline")
	}
	if err != nil {
		return fmt.Errorf("loading kernel with kexec: %w", err)
	}
	undo := func() { _ = a.run.Run(context.Background(), nil, kexec, "-u") }
	return a.doReboot(ctx, reason, undo, systemctlBin, "kexec")
}

// doReboot applies the loop guard, hook and warning delay, then triggers the
// restart. undo (optional) is called if the restart is not carried out.
func (a *App) doReboot(ctx context.Context, reason string, undo func(), name string, args ...string) error {
	abort := func(err error) error {
		if undo != nil {
			undo()
		}
		return err
	}
	st, _ := a.paths.loadState()
	prev := time.Time{}
	if st != nil {
		prev = st.LastReboot
	}
	if inFuture(prev, time.Now()) {
		prev = time.Time{} // recorded with a wrong clock: not evidence of a recent restart
	}
	if !prev.IsZero() && time.Since(prev) < a.cfg.Kernel.MinRebootInterval {
		a.setPending("restart loop guard")
		return abort(fmt.Errorf("refusing to restart again: the last restart was %s ago (min_reboot_interval=%s); the machine may keep booting an old kernel",
			time.Since(prev).Round(time.Minute), a.cfg.Kernel.MinRebootInterval))
	}
	if err := a.gateHook(ctx, "pre_reboot", a.cfg.Hooks.PreReboot); err != nil {
		a.setPending(reason + " (pre_reboot hook failed)")
		return abort(err)
	}
	msg := fmt.Sprintf("autopkg: restarting in %s to apply security updates (%s)", a.cfg.Kernel.RebootDelay, reason)
	slog.Info(msg)
	if a.cfg.DryRun {
		return a.run.Run(ctx, nil, name, args...)
	}
	_ = a.run.Run(ctx, nil, "/usr/bin/wall", msg)
	if !a.sleep(a.cfg.Kernel.RebootDelay) {
		return abort(fmt.Errorf("stopped while waiting to restart"))
	}
	mode := "reboot"
	if len(args) > 0 && args[0] == "kexec" {
		mode = "kexec"
	}
	bootID := bootIDFn()
	a.record(func(s *State) {
		s.LastReboot, s.RebootPending, s.RebootReason, s.RestartMode = time.Now(), true, reasonInProgress, mode
		s.RestartBootID = bootID
	})
	a.notify("reboot", "restarting now: "+reason)
	_ = a.run.Run(ctx, nil, "/usr/bin/sync")
	if err := a.run.Run(ctx, nil, name, args...); err != nil {
		a.record(func(s *State) {
			s.LastReboot, s.RebootPending, s.RebootReason = prev, true, reason+" (restart command failed)"
			s.RestartMode, s.RestartBootID = "", "" // we are still on the same boot, and nobody told the machine to restart
		})
		return abort(fmt.Errorf("%s %v: %w", name, args, err))
	}
	// The restart is under way; don't let this process start another cycle.
	a.sleep(postRebootWait)
	return nil
}
