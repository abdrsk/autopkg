package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// `autopkg why` explains, in plain words, why nothing has happened (or what
// is in the way). Every line is a fact about this machine right now.

func (a *App) whyUpdates(ctx context.Context) []string {
	var out []string
	add := func(f string, args ...any) { out = append(out, fmt.Sprintf(f, args...)) }
	now := time.Now()
	st, err := a.paths.loadState()
	if err != nil {
		return []string{"the state file cannot be read: " + err.Error()}
	}

	if active, _, cerr := a.run.Capture(ctx, systemctlBin, "is-active", "autopkg.service"); cerr == nil {
		if s := strings.TrimSpace(active); s != "active" && s != "" {
			add("the autopkg daemon is not running (systemctl says %q): nothing is scheduled. Start it with: systemctl enable --now autopkg", s)
		}
	}
	if !clockSane(now) {
		add("the system clock looks unset (before 2024): the daemon waits for time synchronisation before scheduling anything")
	}
	if lock, lerr := acquire(a.paths.RunLock, 0); lerr != nil {
		msg := "an autopkg operation is running right now"
		if st.Cycle != nil {
			msg = fmt.Sprintf("an update cycle is running right now, in step %q since %s", st.Cycle.Step, st.Cycle.StepSince.Local().Format("15:04:05"))
		}
		add("%s; new cycles wait for it", msg)
	} else {
		lock.release()
		if st.Cycle != nil {
			add("an earlier cycle (started %s) was interrupted during step %q; it will be reported and a fresh cycle started at the next opportunity",
				st.Cycle.Start.Local().Format("2006-01-02 15:04"), st.Cycle.Step)
		}
	}
	if st.paused(now) {
		add("autopkg is PAUSED until %s: scheduled updates and restarts are off (`autopkg resume`; a manual `autopkg update` still works)", st.PausedUntil.Local().Format("2006-01-02 15:04"))
	}

	switch {
	case st.LastRun.IsZero():
		add("no cycle has ever run on this machine")
	case st.LastError != "":
		add("the last cycle (%s) FAILED (%d in a row): %s", st.LastRun.Local().Format("2006-01-02 15:04"), st.FailStreak, truncate(st.LastError, 300))
	default:
		add("the last cycle ran %s and succeeded", st.LastRun.Local().Format("2006-01-02 15:04"))
	}

	next := nextRun(a.cfg, st, now, now)
	switch {
	case next.After(now):
		add("the next cycle is due %s (update.interval=%s)", next.Local().Format("Mon 2006-01-02 15:04"), a.cfg.Update.Interval)
	default:
		if !updateAllowed(a.cfg, now) {
			if at, ok := nextAllowed(a.cfg, now); ok {
				add("a cycle is due, but update.window=%q / update.days=%v do not allow starting one now; it will start at %s",
					a.cfg.Update.Window, a.cfg.Update.Days, at.Local().Format("Mon 2006-01-02 15:04"))
			} else {
				add("a cycle is due, but update.window / update.days never allow one to start: fix the config")
			}
		} else if !st.paused(now) {
			add("a cycle is due now and nothing blocks it; the daemon starts it within 30 seconds")
		}
	}

	for _, q := range st.Quarantine {
		add("package %s is in quarantine (failed %dx, retry %s): %s", q.Name, q.Failures, q.RetryAt.Local().Format("2006-01-02 15:04"), truncate(q.Reason, 160))
	}
	for _, b := range st.Broken {
		add("package %s is half-configured: fix it by hand (`dpkg --audit`)", b.Name)
	}
	for _, s := range st.Stuck {
		add("package %s has not updated for %s although updates exist", s.Name, time.Since(s.FirstSeen).Round(time.Hour))
	}
	for _, w := range st.RepoWarnings {
		add("repository problem, so some updates may be missing: %s", w)
	}
	for _, n := range st.Notices {
		add("%s", n)
	}
	for _, t := range st.Tasks {
		if t.Failed {
			add("task #%d (%s %s) is parked as FAILED: %s", t.ID, t.Action, strings.Join(t.Packages, " "), truncate(t.LastError, 160))
		}
	}
	return out
}

func (a *App) whyRestart(ctx context.Context) []string {
	var out []string
	add := func(f string, args ...any) { out = append(out, fmt.Sprintf(f, args...)) }
	now := time.Now()
	st, err := a.paths.loadState()
	if err != nil {
		return []string{"the state file cannot be read: " + err.Error()}
	}
	running := kernelRelease()
	newest := a.newestKernel(running)
	needReboot, _ := a.be.RebootRequired(ctx)
	need := decideKernel(a.cfg, running, newest, needReboot, st, now)

	if need.Action == kernelUpToDate {
		add("no restart is needed: the running kernel (%s) is the newest installed and nothing requires a reboot", orDash(running))
		if e := a.cfg.Kernel.FullRebootEvery; e > 0 && !st.LastFullBoot.IsZero() {
			add("the periodic full reboot (kernel.full_reboot_every=%s) is due %s", e, st.LastFullBoot.Add(e).Local().Format("2006-01-02 15:04"))
		}
		return out
	}
	add("a restart is wanted: %s", need.Reason)
	if need.Action == kernelLeaveToHuman {
		add("but kernel.reboot_if_required=false, so autopkg only flags it; reboot yourself when it suits you")
		return out
	}
	add("strategy: %s", strings.Join(need.Strategy, " -> "))
	if contains(need.Strategy, "none") {
		add("strategy contains \"none\": autopkg never restarts the machine; it only reports that a restart is pending")
		return out
	}

	blocked := false
	block := func(f string, args ...any) { blocked = true; add("BLOCKED: "+f, args...) }
	if need.Strategy[0] == "livepatch" && need.Stale && !st.LivepatchAt.IsZero() {
		msg := fmt.Sprintf("live patches were applied via %q on %s, so the newer image can wait", st.LivepatchVia, st.LivepatchAt.Local().Format("2006-01-02 15:04"))
		if m := a.cfg.Kernel.Livepatch.MaxAge; m > 0 && !st.StaleSince.IsZero() {
			msg += fmt.Sprintf("; a real restart is due %s (kernel.livepatch.max_age=%s)", st.StaleSince.Add(m).Local().Format("2006-01-02"), m)
		} else {
			msg += " (kernel.livepatch.max_age is 0: no real restart is forced)"
		}
		add("%s", msg)
	}
	if st.paused(now) {
		block("autopkg is paused until %s", st.PausedUntil.Local().Format("2006-01-02 15:04"))
	}
	if ok, why := a.rebootAllowedNow(); !ok {
		if at, found := nextWindowOpen(a.cfg.Kernel.RebootWindow, now); found {
			block("%s; the window opens %s", why, at.Local().Format("Mon 15:04"))
		} else {
			block("%s", why)
		}
	}
	if a.cfg.Kernel.DeferIfLoggedIn {
		if who, _, werr := a.run.Capture(ctx, "/usr/bin/who"); werr == nil && strings.TrimSpace(who) != "" {
			block("users are logged in (kernel.defer_if_logged_in=true)")
		}
	}
	if !st.LastReboot.IsZero() && !inFuture(st.LastReboot, now) && now.Sub(st.LastReboot) < a.cfg.Kernel.MinRebootInterval {
		block("the loop guard: the last restart was %s ago; another is allowed at %s (kernel.min_reboot_interval=%s)",
			now.Sub(st.LastReboot).Round(time.Minute), st.LastReboot.Add(a.cfg.Kernel.MinRebootInterval).Local().Format("15:04"), a.cfg.Kernel.MinRebootInterval)
	}
	if need.Stale {
		if kerr := a.kernelReady(ctx, newest); kerr != nil {
			block("the new kernel is not ready: %s", kerr)
		}
	} else if kerr := a.kernelReady(ctx, ""); kerr != nil {
		block("%s", kerr)
	}
	if st.RebootPending && st.RebootReason != "" {
		add("recorded reason for the pending restart: %s", st.RebootReason)
	}
	if strings.Contains(st.LastError, "health check failed") {
		add("the last cycle's health check failed, which vetoes a restart until a cycle passes it")
	}
	if a.cfg.Hooks.PreReboot != "" {
		add("hooks.pre_reboot (%s) can still veto it at the last moment", a.cfg.Hooks.PreReboot)
	}
	if !blocked {
		add("nothing blocks it: the restart happens at the next cycle, or within 5 minutes if one is already pending")
	}
	return out
}
