package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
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

func findInitrd(bootDir, ver string) string {
	for _, n := range []string{"initrd.img-" + ver, "initramfs-" + ver + ".img"} {
		p := filepath.Join(bootDir, n)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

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

// handleKernel brings the machine onto the newest kernel using the configured
// strategy chain, or records that a reboot is pending until the window opens.
func (a *App) handleKernel(ctx context.Context) error {
	running := kernelRelease()
	newest := newestKernel(a.paths.Boot, running)
	stale := newest != "" && versionCompare(newest, running) > 0
	needReboot, err := a.be.RebootRequired(ctx)
	if err != nil {
		slog.Warn("could not query reboot-required", "err", err)
	}

	if !stale && !needReboot {
		a.record(func(s *State) { s.RebootPending, s.RebootReason = false, "" })
		slog.Info("kernel up to date", "running", running)
		return nil
	}

	strategy := a.cfg.Kernel.Strategy
	if !stale {
		// Libc/systemd/microcode etc.: only a plain reboot helps.
		if !a.cfg.Kernel.RebootIfRequired {
			slog.Warn("reboot required by installed updates; reboot_if_required=false, leaving it to you")
			a.record(func(s *State) { s.RebootPending, s.RebootReason = true, "reboot required (non-kernel)" })
			return nil
		}
		strategy = []string{"reboot"}
	}
	reason := "reboot required"
	if stale {
		reason = fmt.Sprintf("kernel %s installed, running %s", newest, running)
	}
	slog.Info("kernel action needed", "reason", reason, "strategy", strategy)

	for _, mode := range strategy {
		switch mode {
		case "none":
			a.record(func(s *State) { s.RebootPending, s.RebootReason = true, reason })
			return nil
		case "livepatch":
			if !stale {
				continue
			}
			done, err := a.tryLivepatch(ctx)
			if err != nil {
				slog.Warn("livepatch failed, trying next strategy", "err", err)
			}
			if done {
				a.record(func(s *State) { s.RebootPending, s.RebootReason = false, "" })
				slog.Info("live patches applied; the new kernel image will be used at the next natural reboot")
				return nil
			}
		case "kexec":
			if !stale {
				continue
			}
			ok, why := a.rebootAllowedNow()
			if !ok {
				a.record(func(s *State) { s.RebootPending, s.RebootReason = true, reason+" ("+why+")" })
				slog.Info("deferring kexec", "why", why)
				return nil
			}
			if err := a.tryKexec(ctx, newest); err != nil {
				slog.Warn("kexec unavailable, trying next strategy", "err", err)
				continue
			}
			return nil
		case "reboot":
			ok, why := a.rebootAllowedNow()
			if !ok {
				a.record(func(s *State) { s.RebootPending, s.RebootReason = true, reason+" ("+why+")" })
				slog.Info("deferring reboot", "why", why)
				return nil
			}
			return a.doReboot(ctx, "/usr/bin/systemctl", "reboot")
		}
	}
	a.record(func(s *State) { s.RebootPending, s.RebootReason = true, reason+" (no strategy succeeded)" })
	return fmt.Errorf("no kernel strategy succeeded: %s", reason)
}

// tryLivepatch runs the configured or auto-detected live-patch client. It
// reports done=true only when a client ran successfully. Live patching fixes
// the *running* kernel; it does not make the newly installed image current.
func (a *App) tryLivepatch(ctx context.Context) (bool, error) {
	cmd := strings.Fields(a.cfg.Kernel.LivepatchCommand)
	if len(cmd) == 0 {
		for _, c := range [][]string{
			{"/usr/bin/kcarectl", "--update"},
			{"/usr/sbin/kcarectl", "--update"},
			{"/snap/bin/canonical-livepatch", "refresh"},
			{"/usr/bin/canonical-livepatch", "refresh"},
		} {
			if _, err := os.Stat(c[0]); err == nil {
				cmd = c
				break
			}
		}
	}
	if len(cmd) == 0 {
		return false, fmt.Errorf("no live-patch client found (kcarectl / canonical-livepatch)")
	}
	if err := a.run.Run(ctx, nil, cmd[0], cmd[1:]...); err != nil {
		return false, err
	}
	return true, nil
}

func (a *App) tryKexec(ctx context.Context, ver string) error {
	img := filepath.Join(a.paths.Boot, "vmlinuz-"+ver)
	initrd := findInitrd(a.paths.Boot, ver)
	if initrd == "" {
		return fmt.Errorf("no initrd found for %s", ver)
	}
	kexec := ""
	for _, p := range []string{"/usr/sbin/kexec", "/sbin/kexec", "/usr/bin/kexec"} {
		if _, err := os.Stat(p); err == nil {
			kexec = p
			break
		}
	}
	if kexec == "" {
		return fmt.Errorf("kexec-tools is not installed")
	}
	if err := a.run.Run(ctx, nil, kexec, "-l", img, "--initrd="+initrd, "--reuse-cmdline"); err != nil {
		return fmt.Errorf("kexec -l: %w", err)
	}
	return a.doReboot(ctx, "/usr/bin/systemctl", "kexec")
}

// doReboot applies the safety interval and warning delay, then triggers it.
func (a *App) doReboot(ctx context.Context, name string, args ...string) error {
	st, _ := a.paths.loadState()
	if st != nil && !st.LastReboot.IsZero() && time.Since(st.LastReboot) < a.cfg.Kernel.MinRebootInterval {
		a.record(func(s *State) { s.RebootPending, s.RebootReason = true, "reboot loop guard" })
		return fmt.Errorf("refusing to restart again: last restart was %s ago (min_reboot_interval=%s); the machine may be booting an old kernel",
			time.Since(st.LastReboot).Round(time.Minute), a.cfg.Kernel.MinRebootInterval)
	}
	msg := fmt.Sprintf("autopkg: restarting in %s to apply security updates", a.cfg.Kernel.RebootDelay)
	slog.Info(msg)
	if !a.cfg.DryRun {
		_ = a.run.Run(ctx, nil, "/usr/bin/wall", msg)
		select {
		case <-time.After(a.cfg.Kernel.RebootDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
		a.record(func(s *State) {
			s.LastReboot = time.Now()
			s.RebootPending = true
			s.RebootReason = "restart in progress"
		})
		_ = a.run.Run(ctx, nil, "/usr/bin/sync")
	}
	return a.run.Run(ctx, nil, name, args...)
}
