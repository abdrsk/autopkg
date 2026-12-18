package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// nextRun computes when the next update is due, from the wall clock.
func nextRun(cfg *Config, st *State, started, now time.Time) time.Time {
	hasAnchor := cfg.Update.RunAt != "" && cfg.Update.Interval >= 24*time.Hour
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
	if st.LastError != "" {
		return st.LastRun.Add(cfg.Update.RetryInterval)
	}
	if hasAnchor {
		h, m, _ := parseClock(cfg.Update.RunAt)
		days := int((cfg.Update.Interval + 12*time.Hour) / (24 * time.Hour))
		if days < 1 {
			days = 1
		}
		l := st.LastRun.In(now.Location())
		return time.Date(l.Year(), l.Month(), l.Day()+days, h, m, 0, 0, now.Location())
	}
	return st.LastRun.Add(cfg.Update.Interval)
}

// daemon wakes every 30s. It never interrupts a running package operation:
// on SIGTERM it finishes the current cycle first (see TimeoutStopSec in the
// unit file).
func daemon(cfgPath string, initial *Config) error {
	cfg := initial
	app, err := newApp(cfg)
	if err != nil {
		return err
	}
	started := time.Now()
	hup := make(chan os.Signal, 1)
	stop := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()

	slog.Info("daemon started", "backend", app.be.Name(), "interval", cfg.Update.Interval, "config", cfgPath)
	check := func() {
		st, err := app.paths.loadState()
		if err != nil {
			slog.Error("state unreadable", "err", err)
			return
		}
		now := time.Now()
		due := !nextRun(app.cfg, st, started, now).After(now)
		pendingReboot := st.RebootPending
		if !due && !pendingReboot {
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
			_ = app.runUpdate(ctx) // errors are logged and recorded
			return
		}
		// "restart in progress" means we just came back from our own restart:
		// re-verify immediately, whatever the window says.
		if ok, _ := app.rebootAllowedNow(); ok || st.RebootReason == "restart in progress" {
			if err := app.handleKernel(ctx); err != nil {
				slog.Error("kernel handling failed", "err", err)
			}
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
			ncfg.DryRun = cfg.DryRun
			if nb, err := detectBackend(ncfg.General.Backend, app.run); err == nil {
				app.be = nb
			}
			cfg, app.cfg = ncfg, ncfg
			slog.Info("config reloaded")
		case s := <-stop:
			slog.Info("stopping", "signal", s.String())
			return nil
		}
	}
}
