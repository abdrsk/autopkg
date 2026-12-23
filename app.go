package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"strings"
	"time"
)

type App struct {
	cfg   *Config
	paths Paths
	run   Runner
	be    Backend
	stop  <-chan struct{} // closed when the process is asked to stop; nil = never
}

func newApp(cfg *Config) (*App, error) {
	r := &execRunner{dry: cfg.DryRun}
	be, err := detectBackend(cfg.General.Backend, r, cfg)
	if err != nil {
		return nil, err
	}
	if cfg.Update.SecurityOnly && be.Name() != "dnf" {
		slog.Warn("update.security_only is only supported with dnf; ignored for apt")
	}
	return &App{cfg: cfg, paths: defaultPaths(), run: r, be: be}, nil
}

// sleep waits d, returning false if the process was asked to stop meanwhile.
func (a *App) sleep(d time.Duration) bool { return sleepCtx(a.stop, d) }

// record mutates persisted state, except in dry-run mode.
func (a *App) record(fn func(*State)) {
	if a.cfg.DryRun {
		return
	}
	if _, err := a.paths.withState(fn); err != nil {
		slog.Error("could not save state", "err", err)
	}
}

// RunOpts tune a single manual cycle.
type RunOpts struct {
	Force      bool // ignore safety.max_removals / max_upgrades
	NoServices bool // skip service restarts
	NoKernel   bool // skip the kernel/reboot step
}

type cycleReport struct {
	upgrades, removals, tasks int
	restarted                 []string
	quarantined               []string
	before                    map[string][]string // installed packages at the start of the cycle
	changes                   []PkgChange         // the update report
	haveReport                bool
	notifiedText              string // failure text already reported for this cycle
}

func (a *App) newJitter() int64 {
	if a.cfg.Update.Jitter <= 0 {
		return 0
	}
	return rand.Int63n(int64(a.cfg.Update.Jitter))
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// commit stores the outcome of the cycle (idempotent per cycle start time).
func (a *App) commit(start time.Time, rep *cycleReport, err error) {
	repeat := false // commit() is called twice for one cycle when a restart follows; count it once
	if st, lerr := a.paths.loadState(); lerr == nil {
		for _, h := range st.History {
			repeat = repeat || (h.Start.Equal(start) && !h.OK)
		}
	}
	a.record(func(s *State) {
		e := HistoryEntry{Start: start, End: time.Now(), OK: err == nil, Upgrades: rep.upgrades,
			Removals: rep.removals, Tasks: rep.tasks, Restarted: rep.restarted}
		if rep.haveReport {
			up, inst, rem := countKinds(rep.changes)
			e.Upgrades, e.Removals = up+inst, rem // what really happened, not what was planned
			e.Changes, e.ChangesTotal = storedChanges(rep.changes)
		}
		for _, h := range s.History {
			if h.Start.Equal(start) {
				e.Interrupted = h.Interrupted
			}
		}
		if err != nil {
			e.Error = truncate(err.Error(), 600)
			s.LastError = e.Error
			s.LastTransient = isTransient(err)
			if !repeat {
				s.FailStreak++
			}
		} else {
			s.LastError, s.LastTransient, s.FailStreak = "", false, 0
			s.LastSuccess = e.End
		}
		replaced := false
		for i := range s.History {
			if s.History[i].Start.Equal(start) {
				s.History[i], replaced = e, true
			}
		}
		if !replaced {
			s.History = append(s.History, e)
		}
		if len(s.History) > maxHistory {
			s.History = s.History[len(s.History)-maxHistory:]
		}
	})
}

// failAndNotify records a failed cycle and reports it, unless it is the same
// failure as the previous cycle's (a persistent problem retried every hour
// should not page anyone every hour).
func (a *App) failAndNotify(start time.Time, rep *cycleReport, err error) {
	var prevText string
	streak := 1
	if st, lerr := a.paths.loadState(); lerr == nil {
		prevText, streak = st.LastError, st.FailStreak+1
	}
	a.commit(start, rep, err)
	rep.notifiedText = err.Error()
	msg := truncate(sanitizeText(err.Error()), 800)
	transient := isTransient(err)
	switch {
	case transient && streak < 3:
		slog.Warn("update failed, probably temporarily; will be reported if it keeps failing", "failures_in_a_row", streak)
	case transient && streak == 3:
		a.notify("failure", fmt.Sprintf("update has failed %d times in a row: %s", streak, msg))
	case truncate(err.Error(), 600) == prevText:
		slog.Info("same failure as the previous cycle; not notifying again")
	default:
		a.notify("failure", msg)
	}
}

// runUpdate is one full cycle. The caller must hold the run lock.
func (a *App) runUpdate(ctx context.Context, o RunOpts) error {
	start := time.Now()
	rep := &cycleReport{}
	a.record(func(s *State) { s.LastRun = start; s.JitterNS = a.newJitter() })
	slog.Info("update cycle starting", "backend", a.be.Name(), "dry_run", a.cfg.DryRun)

	a.recoverInterrupted() // we hold the run lock: a journal left behind belongs to a cycle that died
	a.beginCycle(start)
	defer a.endCycle()
	rep.before = a.snapshot(ctx)
	err := a.safely("update cycle", func() error { return a.cycle(ctx, o, rep, start) })
	a.fillChanges(ctx, rep)
	result := "ok"
	if err != nil {
		result = "failed"
		slog.Error("update cycle failed", "err", err)
		if err.Error() != rep.notifiedText {
			a.failAndNotify(start, rep, err)
		} else {
			a.commit(start, rep, err)
		}
	} else {
		a.commit(start, rep, nil)
		slog.Info("update cycle finished", "upgrades", rep.upgrades, "removals", rep.removals, "tasks", rep.tasks)
		msg := fmt.Sprintf("update finished: %d upgraded, %d removed, %d tasks run", rep.upgrades, rep.removals, rep.tasks)
		if len(rep.quarantined) > 0 {
			msg += "; quarantined: " + strings.Join(rep.quarantined, ", ")
		}
		if rep.haveReport && len(rep.changes) > 0 {
			msg += "\n" + formatChanges(rep.changes, 10)
		}
		a.notify("success", msg)
	}
	if rep.haveReport && len(rep.changes) > 0 {
		a.notify("report", fmt.Sprintf("update report (%s):\n%s", summaryLine(rep.changes), formatChanges(rep.changes, 25)))
	}
	a.step(stepPost)
	defer a.writeMetrics() // runs after endCycle (deferred earlier), so "cycle_running" is already 0
	if herr := a.runHook(ctx, "post_update", a.cfg.Hooks.PostUpdate, "AUTOPKG_RESULT="+result); herr != nil {
		slog.Warn("post_update hook failed", "err", herr)
	}
	return err
}

// cycle: preflight, hooks, refresh, holds, tasks, plan, upgrade, cleanup,
// service restarts, health check, kernel. Anything that fails before the
// upgrade stops the cycle; a failed upgrade stops everything after it, so we
// never restart services or reboot on top of a half-upgraded system.
func (a *App) cycle(ctx context.Context, o RunOpts, rep *cycleReport, start time.Time) error {
	a.step(stepPreflight)
	if err := a.preflight(ctx); err != nil {
		return fmt.Errorf("preflight: %w", err)
	}
	a.step(stepHooks)
	if err := a.gateHook(ctx, "pre_update", a.cfg.Hooks.PreUpdate); err != nil {
		return err
	}
	a.step(stepRefresh)

	rctx, cancel := context.WithTimeout(ctx, a.cfg.Update.RefreshTimeout)
	warns, err := a.be.Refresh(rctx)
	cancel()
	if err != nil {
		return fmt.Errorf("refreshing package metadata: %w", err)
	}
	a.trackRepoWarnings(warns)
	if h, ok := a.be.(Holder); ok {
		if err := a.syncHolds(ctx, h); err != nil {
			return fmt.Errorf("applying holds: %w", err)
		}
	}

	var errs []error
	// Arch does not support partial upgrades: there, queued installs wait until
	// the system has been fully upgraded.
	tasksAfter := false
	if uf, ok := a.be.(UpgradeFirst); ok && uf.UpgradeBeforeTasks() {
		tasksAfter = true
	}
	doTasks := func() {
		a.step(stepTasks)
		n, terrs := a.runTasks(ctx)
		rep.tasks = n
		errs = append(errs, terrs...)
	}
	if !tasksAfter {
		doTasks()
	}

	a.step(stepPlan)
	plan, err := a.be.Plan(ctx, a.effectiveHold())
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("planning the upgrade: %w", err))...)
	}
	rep.upgrades, rep.removals = plan.Upgrades, plan.Removals
	slog.Info("upgrade plan", "upgrades", plan.Upgrades, "new", plan.Installs, "removals", plan.Removals)
	if lerr := a.checkLimits(plan, o.Force); lerr != nil {
		return errors.Join(append(errs, lerr)...)
	}

	a.step(stepUpgrade)
	uctx := ctx
	if t := a.cfg.Update.UpgradeTimeout; t > 0 {
		var ucancel context.CancelFunc
		uctx, ucancel = context.WithTimeout(ctx, t)
		defer ucancel()
	}
	if err := a.upgradeStep(ctx, uctx, rep); err != nil {
		return errors.Join(append(errs, fmt.Errorf("upgrade: %w", err))...)
	}
	a.afterUpgrade(ctx)
	a.recheckBroken(ctx)
	if tasksAfter {
		doTasks()
	}
	a.step(stepCleanup)
	if a.cfg.Update.Autoremove {
		if err := a.be.Autoremove(ctx); err != nil {
			errs = append(errs, fmt.Errorf("autoremove: %w", err))
		}
	}
	if a.cfg.Update.CleanCache {
		if err := a.be.CleanCache(ctx); err != nil {
			slog.Warn("cache clean failed", "err", err)
		}
	}

	a.step(stepServices)
	if !o.NoServices {
		restarted, err := a.restartServices(ctx)
		rep.restarted = restarted
		if err != nil {
			errs = append(errs, err)
		}
	}

	block := ""
	a.step(stepHealth)
	if err := a.healthCheck(ctx); err != nil {
		errs = append(errs, err)
		if a.cfg.Health.AbortRebootOnFailure {
			block = "post-update health check failed"
		}
	}

	if o.NoKernel {
		return errors.Join(errs...)
	}
	// A restart may kill this process, so record the outcome so far first.
	a.fillChanges(ctx, rep)
	if pre := errors.Join(errs...); pre != nil {
		a.failAndNotify(start, rep, pre)
	} else {
		a.commit(start, rep, nil)
	}
	a.step(stepKernel)
	if err := a.handleKernel(ctx, block); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// checkLimits applies safety.max_removals / max_upgrades to an upgrade plan.
func (a *App) checkLimits(plan Plan, force bool) error {
	if force || !plan.Known {
		return nil
	}
	if m := a.cfg.Safety.MaxRemovals; m > 0 && plan.Removals > m {
		return fmt.Errorf("refusing to upgrade: it would remove %d packages (safety.max_removals=%d); review with the package manager or run `autopkg update -force`", plan.Removals, m)
	}
	if m := a.cfg.Safety.MaxUpgrades; m > 0 && plan.Upgrades > m {
		return fmt.Errorf("refusing to upgrade: it would upgrade %d packages (safety.max_upgrades=%d); run `autopkg update -force` to proceed", plan.Upgrades, m)
	}
	return nil
}

func (a *App) syncHolds(ctx context.Context, h Holder) error {
	st, err := a.paths.loadState()
	if err != nil {
		return err
	}
	want := a.effectiveHold()
	var add, drop []string
	for _, p := range want {
		if !contains(st.Held, p) {
			add = append(add, p)
		}
	}
	for _, p := range st.Held {
		if !contains(want, p) {
			drop = append(drop, p)
		}
	}
	if len(add)+len(drop) == 0 {
		return nil
	}
	if err := h.SetHolds(ctx, add, drop); err != nil {
		return err
	}
	a.record(func(s *State) { s.Held = want })
	return nil
}

var taskActions = map[string]bool{"install": true, "remove": true, "purge": true}

func (a *App) runTasks(ctx context.Context) (int, []error) {
	st, err := a.paths.loadState()
	if err != nil {
		return 0, []error{err}
	}
	var todo []Task
	for _, t := range st.Tasks {
		if !t.Failed {
			todo = append(todo, t)
		}
	}
	var errs []error
	ran := 0
	for _, t := range todo {
		slog.Info("running task", "id", t.ID, "action", t.Action, "packages", t.Packages)
		permanent := false
		err := a.taskPolicy(t.Action, t.Packages)
		if err != nil {
			permanent = true // a policy violation will not fix itself on retry
		} else if err = a.guardChange(ctx, t.Action, t.Packages); err == nil {
			switch t.Action {
			case "install":
				err = a.be.Install(ctx, t.Packages)
			case "remove":
				err = a.be.Remove(ctx, t.Packages)
			case "purge":
				err = a.be.Purge(ctx, t.Packages)
			default:
				err, permanent = fmt.Errorf("unknown action %q", t.Action), true
			}
		}
		if err == nil {
			ran++
		} else {
			errs = append(errs, fmt.Errorf("task #%d (%s %s): %w", t.ID, t.Action, strings.Join(t.Packages, " "), err))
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
					x.LastError = truncate(err.Error(), 300)
					if permanent || x.Attempts >= max {
						x.Failed = true
					}
				}
				kept = append(kept, x)
			}
			s.Tasks = kept
		})
	}
	return ran, errs
}

// queueTask validates and appends a task.
func (a *App) queueTask(action string, pkgs []string) (int, error) {
	if !taskActions[action] {
		return 0, fmt.Errorf("unknown action %q", action)
	}
	if err := validPackages(pkgs); err != nil {
		return 0, err
	}
	if err := a.taskPolicy(action, pkgs); err != nil {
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

// nowOpts tune an immediate package change.
type nowOpts struct {
	LockWait   time.Duration // how long to wait for a running autopkg operation
	ThenUpdate bool          // run a full update cycle (without the kernel step) afterwards
}

// lockWithNotice takes the run lock, telling the person if it has to wait.
func (a *App) lockWithNotice(wait time.Duration) (*fileLock, error) {
	if err := os.MkdirAll(a.paths.StateDir, 0o700); err != nil {
		return nil, err
	}
	l, err := acquire(a.paths.RunLock, 0)
	if err == nil {
		return l, nil
	}
	if !errors.Is(err, errLockBusy) {
		return nil, err
	}
	fmt.Fprintf(os.Stderr, "autopkg: another autopkg operation is running (probably an update cycle); waiting up to %s for it to finish...\n", wait)
	if l, err = acquire(a.paths.RunLock, wait); err != nil {
		return nil, fmt.Errorf("%w (waited %s)", err, wait)
	}
	return l, nil
}

// changeNow installs/removes packages immediately, but with the same care as a
// cycle, so it cannot collide with one running in the background: it waits for
// the run lock, runs the preflight checks, refreshes the package lists, makes
// the change, drops queued tasks the change has made redundant, and restarts
// services that now run stale code.
func (a *App) changeNow(ctx context.Context, action string, pkgs []string, o nowOpts) error {
	if !taskActions[action] {
		return fmt.Errorf("unknown action %q", action)
	}
	if err := validPackages(pkgs); err != nil {
		return err
	}
	if err := a.taskPolicy(action, pkgs); err != nil {
		return err
	}
	lock, err := a.lockWithNotice(o.LockWait)
	if err != nil {
		return err
	}
	defer lock.release()

	if err := a.preflight(ctx); err != nil {
		return fmt.Errorf("preflight: %w", err)
	}
	rctx, cancel := context.WithTimeout(ctx, a.cfg.Update.RefreshTimeout)
	_, err = a.be.Refresh(rctx)
	cancel()
	if err != nil {
		return fmt.Errorf("refreshing package metadata: %w", err)
	}
	if uf, ok := a.be.(UpgradeFirst); ok && uf.UpgradeBeforeTasks() && action == "install" {
		// No partial upgrades on Arch: "install foo" means "upgrade everything, then install foo".
		slog.Warn("this distribution does not support partial upgrades: upgrading the whole system before installing", "packages", pkgs)
		plan, perr := a.be.Plan(ctx, a.effectiveHold())
		if perr != nil {
			return fmt.Errorf("planning the full upgrade that an install requires here: %w", perr)
		}
		if lerr := a.checkLimits(plan, false); lerr != nil {
			return lerr
		}
		if uerr := a.upgradeStep(ctx, ctx, &cycleReport{}); uerr != nil {
			return fmt.Errorf("the full upgrade that an install requires here failed: %w", uerr)
		}
	}
	if err := a.guardChange(ctx, action, pkgs); err != nil {
		return fmt.Errorf("refusing to %s %s: %w", action, strings.Join(pkgs, " "), err)
	}

	slog.Warn("package change via autopkg", "action", action, "packages", pkgs, "uid", os.Getuid(), "sudo_user", os.Getenv("SUDO_USER"))
	audit(fmt.Sprintf("now: %s %s (%s)", action, strings.Join(pkgs, " "), whoAmI()))
	switch action {
	case "install":
		err = a.be.Install(ctx, pkgs)
	case "remove":
		err = a.be.Remove(ctx, pkgs)
	default:
		err = a.be.Purge(ctx, pkgs)
	}
	if err != nil {
		return fmt.Errorf("%s %s: %w", action, strings.Join(pkgs, " "), err)
	}

	a.dropCoveredTasks(action, pkgs)
	if _, serr := a.restartServices(ctx); serr != nil {
		slog.Warn("the change succeeded, but restarting services afterwards failed", "err", serr)
	}
	if o.ThenUpdate {
		return a.runUpdate(ctx, RunOpts{NoKernel: true})
	}
	return nil
}

// dropCoveredTasks removes queued tasks that this change has made redundant.
func (a *App) dropCoveredTasks(action string, pkgs []string) {
	a.record(func(s *State) {
		kept := s.Tasks[:0]
		for _, t := range s.Tasks {
			covered := t.Action == action
			for _, p := range t.Packages {
				covered = covered && contains(pkgs, p)
			}
			if !covered {
				kept = append(kept, t)
			}
		}
		s.Tasks = kept
	})
}
