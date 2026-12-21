package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"
)

// nextRun computes when the next update is due, from the wall clock.
func nextRun(cfg *Config, st *State, started, now time.Time) time.Time {
	hasAnchor := cfg.Update.RunAt != "" && cfg.Update.Interval >= 24*time.Hour
	if inFuture(st.LastRun, now) { // recorded with a wrong clock: treat as "never ran"
		cp := *st
		cp.LastRun = time.Time{}
		st = &cp
	}
	if st.LastRun.IsZero() {
		if hasAnchor {
			h, m, _ := parseClock(cfg.Update.RunAt)
			t := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, now.Location())
			if !t.After(now) {
				t = t.AddDate(0, 0, 1)
			}
			return t
		}
		return started.Add(2 * time.Minute) // first ever run: short grace after start
	}
	jitter := time.Duration(st.JitterNS)
	if st.LastError != "" {
		retry := cfg.Update.RetryInterval
		if st.LastTransient && retry > transientRetry {
			retry = transientRetry // network blips and busy locks deserve a quick second look
		}
		return st.LastRun.Add(retry)
	}
	if hasAnchor {
		h, m, _ := parseClock(cfg.Update.RunAt)
		days := int((cfg.Update.Interval + 12*time.Hour) / (24 * time.Hour))
		if days < 1 {
			days = 1
		}
		l := st.LastRun.In(now.Location())
		return time.Date(l.Year(), l.Month(), l.Day()+days, h, m, 0, 0, now.Location()).Add(jitter)
	}
	return st.LastRun.Add(cfg.Update.Interval).Add(jitter)
}

// updateAllowed applies update.window and update.days to scheduled cycles.
func updateAllowed(cfg *Config, now time.Time) bool {
	if !dayAllowed(cfg.Update.Days, now) {
		return false
	}
	ok, err := inWindow(cfg.Update.Window, now)
	return err == nil && ok
}

const (
	kernelRetryEvery = 5 * time.Minute
	transientRetry   = 15 * time.Minute
	// minCycleGap bounds how often the daemon starts a cycle no matter what the
	// state file says: if the state cannot be written (disk full, read-only /var)
	// the schedule would otherwise think a cycle is always due.
	minCycleGap = 5 * time.Minute
)

// daemon wakes every 30s. It never interrupts a running package operation:
// on SIGTERM it finishes the current cycle first (see TimeoutStopSec in the
// unit file); only waits (reboot delay, health-check pauses) are cut short.
func daemon(cfgPath string, initial *Config) error {
	app, err := newApp(initial)
	if err != nil {
		return err
	}
	stop := make(chan struct{})
	app.stop = stop
	hup := make(chan os.Signal, 1)
	sig := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-sig; close(stop) }()

	started := time.Now()
	var lastKernelTry time.Time
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	applyLogLevel(app.cfg)
	app.noteBoot()
	slog.Info("daemon started", "backend", app.be.Name(), "interval", app.cfg.Update.Interval, "config", cfgPath)

	var lastCycleStart, lastClockWarn, lastMetrics time.Time
	check := func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("internal error in daemon tick (recovered; the daemon keeps running)", "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			}
		}()
		now := time.Now()
		if !clockSane(now) {
			if now.Sub(lastClockWarn) > time.Hour {
				slog.Warn("the system clock looks unset (before 2024); waiting for time synchronisation before scheduling anything", "now", now)
				lastClockWarn = now
			}
			return
		}
		st, err := app.paths.loadState()
		if err != nil {
			slog.Error("state unreadable", "err", err)
			return
		}
		if sanitizeState(st, now) {
			slog.Warn("repaired timestamps that were recorded with a wrong clock")
			app.record(func(s *State) { sanitizeState(s, now) })
		}
		defer func() {
			if now.Sub(lastMetrics) >= time.Minute || lastCycleStart.Equal(now) {
				lastMetrics = now
				app.writeMetrics()
			}
		}()
		if st.Cycle != nil { // a cycle died without cleaning up: report it as soon as nobody else holds the lock
			if lock, lerr := acquire(app.paths.RunLock, 0); lerr == nil {
				app.recoverInterrupted()
				lock.release()
				if st2, e := app.paths.loadState(); e == nil {
					st = st2
				}
			}
		}
		if st.paused(now) {
			slog.Debug("paused", "until", st.PausedUntil)
			return
		}
		due := !nextRun(app.cfg, st, started, now).After(now)
		cameBack := st.RebootPending && st.RebootReason == reasonInProgress && (bootIDFn() == "" || st.RestartBootID != bootIDFn())
		fullDue, _ := fullRebootDue(app.cfg, st, now)
		kernelDue := (st.RebootPending || fullDue) && (cameBack || now.Sub(lastKernelTry) >= kernelRetryEvery)
		if due && !updateAllowed(app.cfg, now) {
			slog.Debug("update due but outside update.window / update.days")
			due = false
		}
		if due && now.Sub(lastCycleStart) < minCycleGap {
			slog.Debug("update due, but one was started moments ago; waiting")
			due = false
		}
		if !due && !kernelDue {
			return
		}
		lock, err := acquire(app.paths.RunLock, 0)
		if err != nil {
			slog.Info("busy, will retry", "why", err)
			return
		}
		defer lock.release()
		ctx := context.Background()
		if due {
			lastCycleStart = now
			_ = app.runUpdate(ctx, RunOpts{}) // errors are logged, recorded and notified
			return
		}
		lastKernelTry = now
		if err := app.handleKernel(ctx, ""); err != nil {
			slog.Error("kernel handling failed", "err", err)
		}
		if cameBack {
			app.afterRestart(ctx)
		}
	}

	check()
	for {
		select {
		case <-tick.C:
			check()
		case <-hup:
			ncfg, err := loadConfig(cfgPath)
			if err != nil {
				slog.Error("reload failed, keeping old config", "err", err)
				continue
			}
			ncfg.DryRun = app.cfg.DryRun
			nb, err := detectBackend(ncfg.General.Backend, app.run, ncfg)
			if err != nil {
				slog.Error("reload failed, keeping old config", "err", err)
				continue
			}
			app.cfg, app.be = ncfg, nb
			applyLogLevel(ncfg)
			slog.Info("config reloaded")
		case <-stop:
			slog.Info("stopping")
			return nil
		}
	}
}

// afterRestart runs once when we come back from a restart we triggered.
func (a *App) afterRestart(ctx context.Context) {
	running := kernelRelease()
	msg := "system restarted, running kernel " + running
	if err := a.healthCheck(ctx); err != nil {
		a.notify("failure", msg+"; "+err.Error())
		return
	}
	slog.Info(msg)
	a.notify("reboot", msg+", health checks passed")
}
