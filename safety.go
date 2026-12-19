package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strings"
	"syscall"
	"time"
)

// ---- free space -----------------------------------------------------------

func freeMB(p string) (int, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(p, &st); err != nil {
		return 0, err
	}
	return int(uint64(st.Bavail) * uint64(st.Bsize) / (1 << 20)), nil
}

func checkFree(p string, minMB int) error {
	if minMB <= 0 {
		return nil
	}
	if _, err := os.Stat(p); err != nil {
		return nil // not present on this system (e.g. no /boot)
	}
	free, err := freeMB(p)
	if err != nil {
		return fmt.Errorf("cannot check free space on %s: %w", p, err)
	}
	if free < minMB {
		return fmt.Errorf("only %d MB free on %s, need at least %d MB (a full disk mid-upgrade leaves a broken system)", free, p, minMB)
	}
	return nil
}

// preflight runs the cheap checks that must pass before touching packages.
func (a *App) preflight(ctx context.Context) error {
	if err := checkFree(a.paths.VarDir, a.cfg.Safety.MinFreeVarMB); err != nil {
		return err
	}
	if err := checkFree(a.paths.Boot, a.cfg.Safety.MinFreeBootMB); err != nil {
		return err
	}
	if pf, ok := a.be.(Preflighter); ok {
		if err := pf.Preflight(ctx, a.cfg.Safety.AutoRepair); err != nil {
			return err
		}
	}
	return nil
}

// ---- task policy ------------------------------------------------------------

// taskPolicy enforces tasks.protected / allow / deny. Applied when a task is
// queued and again when it runs, because the config may have changed since.
func (a *App) taskPolicy(action string, pkgs []string) error {
	for _, p := range pkgs {
		switch action {
		case "remove", "purge":
			if matchGlobs(a.cfg.Tasks.Protected, p) {
				return fmt.Errorf("%q is protected (tasks.protected) and cannot be removed by a task", p)
			}
		case "install":
			if matchGlobs(a.cfg.Tasks.Deny, p) {
				return fmt.Errorf("%q is denied by tasks.deny", p)
			}
			if len(a.cfg.Tasks.Allow) > 0 && !matchGlobs(a.cfg.Tasks.Allow, p) {
				return fmt.Errorf("%q is not in tasks.allow", p)
			}
		}
	}
	return nil
}

func matchGlobs(patterns []string, name string) bool {
	name, _, _ = strings.Cut(name, ":") // "sudo:amd64" is still sudo
	for _, p := range patterns {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

// ---- hooks ------------------------------------------------------------------

// runHook runs a configured command line (absolute path, no shell).
func (a *App) runHook(ctx context.Context, phase, cmdline string, extra ...string) error {
	f := strings.Fields(cmdline)
	if len(f) == 0 {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, a.cfg.Hooks.Timeout)
	defer cancel()
	env := append([]string{"AUTOPKG_PHASE=" + phase, "AUTOPKG_BACKEND=" + a.be.Name()}, extra...)
	slog.Info("running hook", "phase", phase, "cmd", cmdline)
	if err := a.run.Run(cctx, env, f[0], f[1:]...); err != nil {
		return fmt.Errorf("hook %s (%s): %w", phase, f[0], err)
	}
	return nil
}

// gateHook runs a hook whose failure may abort the operation.
func (a *App) gateHook(ctx context.Context, phase, cmdline string) error {
	err := a.runHook(ctx, phase, cmdline)
	if err != nil && !a.cfg.Safety.AbortOnHookFailed {
		slog.Warn("hook failed, continuing (safety.abort_on_hook_failure=false)", "err", err)
		return nil
	}
	return err
}

// ---- notifications --------------------------------------------------------------

func (a *App) notify(event, msg string) {
	if !contains(a.cfg.Notify.On, event) {
		return
	}
	host, _ := os.Hostname()
	slog.Info("notify", "event", event, "message", msg)
	if a.cfg.DryRun {
		return
	}
	if f := strings.Fields(a.cfg.Notify.Command); len(f) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err := a.run.Run(ctx, []string{"AUTOPKG_EVENT=" + event, "AUTOPKG_MESSAGE=" + msg, "AUTOPKG_HOST=" + host}, f[0], f[1:]...)
		cancel()
		if err != nil {
			slog.Error("notify command failed", "err", err)
		}
	}
	if u := a.cfg.Notify.WebhookURL; u != "" {
		body, _ := json.Marshal(map[string]string{"event": event, "host": host, "message": msg, "time": time.Now().Format(time.RFC3339)})
		client := &http.Client{Timeout: 15 * time.Second}
		resp, err := client.Post(u, "application/json", bytes.NewReader(body))
		if err != nil {
			slog.Error("notify webhook failed", "err", err)
			return
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			slog.Error("notify webhook rejected", "status", resp.Status)
		}
	}
}

// ---- health checks ------------------------------------------------------------------

func (a *App) unitActive(ctx context.Context, unit string) bool {
	out, _, err := a.run.Capture(ctx, systemctlBin, "is-active", "--", unit)
	return err == nil && strings.TrimSpace(out) == "active"
}

func (a *App) waitActive(ctx context.Context, unit string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if a.unitActive(ctx, unit) {
			return true
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		step := time.Second
		if remaining < step {
			step = remaining
		}
		if !a.sleep(step) {
			return false
		}
	}
}

func (a *App) healthOnce(ctx context.Context) error {
	var bad []string
	for _, s := range a.cfg.Health.Services {
		if u := normalizeUnit(s); !a.unitActive(ctx, u) {
			bad = append(bad, u+" is not active")
		}
	}
	for _, c := range a.cfg.Health.Commands {
		f := strings.Fields(c)
		cctx, cancel := context.WithTimeout(ctx, a.cfg.Hooks.Timeout)
		err := a.run.Run(cctx, []string{"AUTOPKG_PHASE=health"}, f[0], f[1:]...)
		cancel()
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", f[0], err))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%s", strings.Join(bad, "; "))
	}
	return nil
}

// healthCheck retries, because services need a moment to settle after a restart.
func (a *App) healthCheck(ctx context.Context) error {
	if len(a.cfg.Health.Commands)+len(a.cfg.Health.Services) == 0 {
		return nil
	}
	var err error
	for i := 1; i <= a.cfg.Health.Retries; i++ {
		if err = a.healthOnce(ctx); err == nil {
			return nil
		}
		slog.Warn("health check failed", "attempt", i, "of", a.cfg.Health.Retries, "err", err)
		if i < a.cfg.Health.Retries && !a.sleep(a.cfg.Health.Interval) {
			break
		}
	}
	return fmt.Errorf("health check failed: %w", err)
}
