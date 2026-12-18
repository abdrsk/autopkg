package main

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
)

// restartServices restarts every unit the backend reports as running stale
// code, except blacklisted ones. try-restart only touches running units.
func (a *App) restartServices(ctx context.Context) error {
	if !a.cfg.Services.Restart {
		return nil
	}
	units, err := a.be.ServicesToRestart(ctx)
	if err != nil {
		return fmt.Errorf("detecting services to restart: %w", err)
	}
	units = uniq(units)
	sort.Strings(units)
	var failed []string
	for _, u := range units {
		if u == "autopkg.service" || matchAny(a.cfg.Services.Blacklist, u) {
			slog.Info("not restarting (blacklisted)", "unit", u)
			continue
		}
		if err := a.run.Run(ctx, nil, "/usr/bin/systemctl", "try-restart", "--", u); err != nil {
			slog.Error("restart failed", "unit", u, "err", err)
			failed = append(failed, u)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("failed to restart: %v", failed)
	}
	return nil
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
