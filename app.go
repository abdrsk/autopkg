package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

type App struct {
	cfg   *Config
	paths Paths
	run   Runner
	be    Backend
}

func newApp(cfg *Config) (*App, error) {
	r := execRunner{dry: cfg.DryRun}
	be, err := detectBackend(cfg.General.Backend, r)
	if err != nil {
		return nil, err
	}
	return &App{cfg: cfg, paths: defaultPaths(), run: r, be: be}, nil
}

// record mutates persisted state, except in dry-run mode.
func (a *App) record(fn func(*State)) {
	if a.cfg.DryRun {
		return
	}
	if _, err := a.paths.withState(fn); err != nil {
		slog.Error("could not save state", "err", err)
	}
}

// runUpdate is one full cycle. Caller must hold the run lock.
// Order: refresh metadata, apply holds, queued tasks, upgrade, restart
// services, kernel. Nothing after a failed upgrade runs: we never reboot or
// restart things on top of a half-upgraded system.
func (a *App) runUpdate(ctx context.Context) error {
	slog.Info("update cycle starting", "backend", a.be.Name(), "dry_run", a.cfg.DryRun)
	a.record(func(s *State) { s.LastRun = time.Now() })

	fail := func(err error) error {
		a.record(func(s *State) { s.LastError = err.Error() })
		slog.Error("update cycle failed", "err", err)
		return err
	}

	if err := a.be.Refresh(ctx); err != nil {
		return fail(fmt.Errorf("refreshing package metadata: %w", err))
	}
	if h, ok := a.be.(Holder); ok {
		if err := a.syncHolds(ctx, h); err != nil {
			return fail(fmt.Errorf("applying holds: %w", err))
		}
	}

	var errs []error
	errs = append(errs, a.runTasks(ctx)...)

	if err := a.be.Upgrade(ctx, a.cfg.Update.Hold); err != nil {
		errs = append(errs, fmt.Errorf("upgrade: %w", err))
		return fail(errors.Join(errs...))
	}
	if a.cfg.Update.Autoremove {
		if err := a.be.Autoremove(ctx); err != nil {
			errs = append(errs, fmt.Errorf("autoremove: %w", err))
		}
	}
	if err := a.restartServices(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := a.handleKernel(ctx); err != nil {
		errs = append(errs, err)
	}

	if err := errors.Join(errs...); err != nil {
		return fail(err)
	}
	a.record(func(s *State) { s.LastSuccess = time.Now(); s.LastError = "" })
	slog.Info("update cycle finished")
	return nil
}

func (a *App) syncHolds(ctx context.Context, h Holder) error {
	st, err := a.paths.loadState()
	if err != nil {
		return err
	}
	var add, drop []string
	for _, p := range a.cfg.Update.Hold {
		if !contains(st.Held, p) {
			add = append(add, p)
		}
	}
	for _, p := range st.Held {
		if !contains(a.cfg.Update.Hold, p) {
			drop = append(drop, p)
		}
	}
	if len(add)+len(drop) == 0 {
		return nil
	}
	if err := h.SetHolds(ctx, add, drop); err != nil {
		return err
	}
	held := append([]string(nil), a.cfg.Update.Hold...)
	a.record(func(s *State) { s.Held = held })
	return nil
}

func (a *App) runTasks(ctx context.Context) []error {
	st, err := a.paths.loadState()
	if err != nil {
		return []error{err}
	}
	var todo []Task
	for _, t := range st.Tasks {
		if !t.Failed {
			todo = append(todo, t)
		}
	}
	var errs []error
	for _, t := range todo {
		slog.Info("running task", "id", t.ID, "action", t.Action, "packages", t.Packages)
		var err error
		switch t.Action {
		case "install":
			err = a.be.Install(ctx, t.Packages)
		case "remove":
			err = a.be.Remove(ctx, t.Packages)
		default:
			err = fmt.Errorf("unknown action %q", t.Action)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("task #%d (%s %v): %w", t.ID, t.Action, t.Packages, err))
		}
		max := a.cfg.Tasks.MaxAttempts
		a.record(func(s *State) {
			kept := s.Tasks[:0]
			for _, x := range s.Tasks {
				if x.ID == t.ID {
					if err == nil {
						continue // done: drop it
					}
					x.Attempts++
					x.LastError = err.Error()
					if x.Attempts >= max {
						x.Failed = true
					}
				}
				kept = append(kept, x)
			}
			s.Tasks = kept
		})
	}
	return errs
}

// queueTask validates and appends a task.
func (a *App) queueTask(action string, pkgs []string) (int, error) {
	if err := validPackages(pkgs); err != nil {
		return 0, err
	}
	id := 0
	_, err := a.paths.withState(func(s *State) {
		id = s.NextTaskID
		s.NextTaskID++
		s.Tasks = append(s.Tasks, Task{ID: id, Action: action, Packages: pkgs, Added: time.Now()})
	})
	return id, err
}
