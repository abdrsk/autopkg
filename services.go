package main

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
)

// restartServices restarts every unit the backend reports as running stale
// code, except blacklisted ones, and verifies that each comes back. It returns
// the units it restarted. try-restart only touches units that are running.
func (a *App) restartServices(ctx context.Context) ([]string, error) {
	if !a.cfg.Services.Restart {
		return nil, nil
	}
	units, err := a.be.ServicesToRestart(ctx)
	if err != nil {
		return nil, fmt.Errorf("detecting services to restart: %w", err)
	}
	units = uniq(units)
	sort.Strings(units)

	var done, failed []string
	for _, u := range units {
		switch {
		case u == "autopkg.service" || matchAny(a.cfg.Services.Blacklist, u):
			slog.Info("not restarting (blacklisted)", "unit", u)
			continue
		case len(a.cfg.Services.Include) > 0 && !matchAny(a.cfg.Services.Include, u):
			slog.Info("not restarting (not in services.include)", "unit", u)
			continue
		}
		wasActive := a.unitActive(ctx, u)
		if err := a.run.Run(ctx, nil, systemctlBin, "try-restart", "--", u); err != nil {
			slog.Error("restart failed", "unit", u, "err", err)
			failed = append(failed, u)
			continue
		}
		if a.cfg.Services.Verify && !a.cfg.DryRun && wasActive && !a.waitActive(ctx, u, a.cfg.Services.VerifyTimeout) {
			slog.Warn("unit did not come back, restarting once more", "unit", u)
			_ = a.run.Run(ctx, nil, systemctlBin, "restart", "--", u)
			if !a.waitActive(ctx, u, a.cfg.Services.VerifyTimeout) {
				slog.Error("unit is not active after restart", "unit", u)
				failed = append(failed, u)
				continue
			}
		}
		done = append(done, u)
		a.sleep(a.cfg.Services.RestartPause)
	}
	if len(failed) > 0 {
		return done, fmt.Errorf("services failed to restart or did not come back: %v", failed)
	}
	return done, nil
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
