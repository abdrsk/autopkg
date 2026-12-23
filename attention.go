package main

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

// This file is about things going wrong in ways nobody planned for: a package
// that refuses to install or update, a half-configured package, a repository
// that cannot be reached, a panic. The aim is that one bad thing never stops
// the rest of the machine from being patched, and that a human is told.

// safely runs fn and turns a panic into an error, so a bug cannot take the
// daemon down in the middle of a cycle.
func (a *App) safely(what string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("internal error (recovered)", "in", what, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			err = fmt.Errorf("internal error in %s: %v (this is a bug in autopkg; the stack trace is in the journal)", what, r)
		}
	}()
	return fn()
}

var transientMarkers = []string{
	"could not get lock", "unable to acquire the dpkg frontend lock", "is another process using it",
	"temporary failure resolving", "could not resolve host", "failed to fetch", "connection timed out",
	"connection refused", "could not connect", "cannot download", "curl error", "failed to download metadata",
	"no route to host", "network is unreachable", "temporary failure", "timed out", "context deadline exceeded",
	"cannot prepare internal mirrorlist", "status code: 5", "service unavailable", "hash sum mismatch",
	"another autopkg operation is running", "unable to lock database", "could not lock database",
}

// isTransient recognises failures that usually go away on their own (network
// trouble, a busy package lock). They are retried sooner and only reported if
// they keep happening.
func isTransient(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, m := range transientMarkers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// ---- quarantine: packages that refuse to install -----------------------------

func activeQuarantine(st *State, now time.Time) []string {
	var names []string
	for _, q := range st.Quarantine {
		if now.Before(q.RetryAt) {
			names = append(names, q.Name)
		}
	}
	return names
}

func (a *App) currentState() *State {
	if st, err := a.paths.loadState(); err == nil {
		return st
	}
	return &State{}
}

// effectiveHold is everything that must not be touched this cycle: the
// configured holds plus packages currently in quarantine.
func (a *App) effectiveHold() []string {
	hold := append([]string(nil), a.cfg.Update.Hold...)
	if st, err := a.paths.loadState(); err == nil {
		hold = append(hold, activeQuarantine(st, time.Now())...)
	}
	return sortedUnique(hold)
}

const maxQuarantinePerCycle = 5

// failureReason is the part of an error worth showing to a person: the lines
// of command output that explain it, not the command line.
func failureReason(err error) string {
	if tail := outputTail(err); tail != "" {
		return strings.ReplaceAll(summarizeOutput(tail), "\n", " | ")
	}
	return strings.ReplaceAll(strings.TrimSpace(firstLines(err.Error(), 3)), "\n", " | ")
}

// quarantine holds back packages that failed, backing off exponentially.
func (a *App) quarantine(names []string, cause error) {
	now := time.Now()
	reason := truncate(failureReason(cause), 240)
	a.record(func(s *State) {
		for _, n := range names {
			found := false
			for i := range s.Quarantine {
				if s.Quarantine[i].Name == n {
					q := &s.Quarantine[i]
					q.Failures++
					q.Reason = reason
					q.RetryAt = now.Add(backoff(a.cfg.Safety.QuarantineRetry, q.Failures))
					found = true
				}
			}
			if !found {
				s.Quarantine = append(s.Quarantine, Quarantined{Name: n, Reason: reason, Since: now, Failures: 1,
					RetryAt: now.Add(backoff(a.cfg.Safety.QuarantineRetry, 1))})
			}
		}
	})
	a.notify("attention", fmt.Sprintf("package(s) %s failed to install or configure and were put in quarantine; everything else keeps updating. Reason: %s",
		strings.Join(names, ", "), truncate(failureReason(cause), 300)))
}

func backoff(base time.Duration, failures int) time.Duration {
	d := base
	for i := 1; i < failures && d < 30*24*time.Hour; i++ {
		d *= 2
	}
	if d > 30*24*time.Hour {
		d = 30 * 24 * time.Hour
	}
	return d
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}

// reconcileQuarantine forgets quarantined packages that have recovered: their
// retry time has passed and they are no longer upgradable.
func (a *App) reconcileQuarantine(pending []string) {
	now := time.Now()
	var recovered []string
	a.record(func(s *State) {
		kept := s.Quarantine[:0]
		for _, q := range s.Quarantine {
			if !now.Before(q.RetryAt) && !contains(pending, q.Name) {
				recovered = append(recovered, q.Name)
				continue
			}
			kept = append(kept, q)
		}
		s.Quarantine = kept
	})
	if len(recovered) > 0 {
		slog.Info("quarantined packages recovered", "packages", recovered)
	}
}

// ---- flags: stuck and broken packages ----------------------------------------

// mergeFlags updates a list of flagged packages to match the names seen now:
// new names are added, continuing ones keep their first-seen time, gone ones
// are dropped.
func mergeFlags(old []Flagged, names []string, reason string, now time.Time) []Flagged {
	var out []Flagged
	for _, n := range names {
		f := Flagged{Name: n, Reason: reason, FirstSeen: now, LastSeen: now, Cycles: 1}
		for _, o := range old {
			if o.Name == n {
				f = o
				f.LastSeen = now
				f.Cycles++
				f.Reason = reason
			}
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// trackStuck remembers packages that are still upgradable after an upgrade
// that reported success, and raises a flag once one has been in that state for
// safety.stuck_after (typical causes: kept back by dependencies, a repository
// that no longer carries the dependency, phased updates).
func (a *App) trackStuck(pending []string) {
	now := time.Now()
	// held and quarantined packages are expected not to update
	exclude := a.effectiveHold()
	var names []string
	for _, p := range pending {
		if !contains(exclude, p) {
			names = append(names, p)
		}
	}
	var report []string
	a.record(func(s *State) {
		s.Stuck = mergeFlags(s.Stuck, names, "still upgradable after the upgrade (kept back or blocked)", now)
		for i := range s.Stuck {
			f := &s.Stuck[i]
			if !f.Notified && now.Sub(f.FirstSeen) >= a.cfg.Safety.StuckAfter {
				f.Notified = true
				report = append(report, f.Name)
			}
		}
	})
	if len(report) > 0 {
		a.notify("attention", fmt.Sprintf("package(s) have refused to update for more than %s: %s. Look at them with `apt-get -s dist-upgrade` / `dnf upgrade --assumeno`, or `autopkg status`.",
			a.cfg.Safety.StuckAfter, strings.Join(report, ", ")))
	}
}

// trackBroken records half-configured packages found by the preflight.
func (a *App) trackBroken(names []string) {
	now := time.Now()
	var fresh []string
	quarantined := activeQuarantine(a.currentState(), now)
	a.record(func(s *State) {
		s.Broken = mergeFlags(s.Broken, names, "half-configured: dpkg could not finish configuring it", now)
		for i := range s.Broken {
			if !s.Broken[i].Notified {
				s.Broken[i].Notified = true
				if !contains(quarantined, s.Broken[i].Name) { // already reported as quarantined
					fresh = append(fresh, s.Broken[i].Name)
				}
			}
		}
	})
	if len(fresh) > 0 {
		a.notify("attention", fmt.Sprintf("package(s) are half-configured and need fixing by hand: %s (see `dpkg --audit`; autopkg keeps updating everything else)", strings.Join(fresh, ", ")))
	}
}

func (a *App) trackRepoWarnings(warns []string) {
	var fresh bool
	a.record(func(s *State) {
		fresh = strings.Join(s.RepoWarnings, "\n") != strings.Join(warns, "\n") && len(warns) > 0
		s.RepoWarnings = warns
	})
	if len(warns) > 0 {
		slog.Warn("some package sources could not be used", "warnings", warns)
	}
	if fresh {
		a.notify("attention", "package sources could not be fetched, so some updates may be missing: "+truncate(strings.Join(warns, " | "), 500))
	}
}

// protectedAmong returns the names matching tasks.protected.
func (a *App) protectedAmong(names []string) []string {
	var out []string
	for _, n := range names {
		if matchGlobs(a.cfg.Tasks.Protected, n) {
			out = append(out, n)
		}
	}
	return out
}

// upgradeStep runs the upgrade; if it fails because particular packages could
// not be installed it isolates them and lets everything else go through.
func (a *App) upgradeStep(ctx, uctx context.Context, rep *cycleReport) error {
	err := a.be.Upgrade(uctx, a.effectiveHold())
	if err == nil {
		return nil
	}
	if !a.cfg.Safety.Quarantine {
		return err
	}
	names := a.be.FailedPackages(err)
	if len(names) == 0 {
		return err
	}
	if len(names) > maxQuarantinePerCycle {
		return fmt.Errorf("%d packages failed (%s ...): too many to isolate, treating this as a systemic problem: %w", len(names), strings.Join(names[:maxQuarantinePerCycle], ", "), err)
	}
	// A package that is already quarantined (held, but still half-installed so
	// apt keeps tripping over it) is not news: no new strike, no new alarm.
	known := activeQuarantine(a.currentState(), time.Now())
	if fresh := without(names, known); len(fresh) > 0 {
		slog.Warn("packages failed to install or configure; isolating them so that everything else can update", "packages", fresh)
		a.quarantine(fresh, err)
		rep.quarantined = fresh
	} else {
		slog.Warn("already-quarantined package(s) failed again; ignoring them", "packages", names)
	}

	hold := a.effectiveHold()
	if h, ok := a.be.(Holder); ok {
		if herr := a.syncHolds(ctx, h); herr != nil {
			return fmt.Errorf("%w (and holding the failed packages also failed: %v)", err, herr)
		}
	}
	pending, perr := a.be.Pending(ctx, hold)
	if perr != nil {
		return err // cannot tell what is left: report the original failure
	}
	pending = without(pending, names)
	if len(pending) == 0 {
		slog.Warn("everything else is up to date; the failed package(s) are flagged", "packages", names)
		return nil // degraded success: the rest of the system is patched
	}
	slog.Info("retrying the upgrade without the failed packages", "still_pending", len(pending))
	if err2 := a.be.Upgrade(uctx, hold); err2 != nil {
		return fmt.Errorf("%w (after isolating %s)", err2, strings.Join(names, ", "))
	}
	return nil
}

func without(list, drop []string) []string {
	var out []string
	for _, s := range list {
		if !contains(drop, s) {
			out = append(out, s)
		}
	}
	return out
}

// afterUpgrade flags packages that are still upgradable.
func (a *App) afterUpgrade(ctx context.Context) {
	pending, err := a.be.Pending(ctx, a.effectiveHold())
	if err != nil {
		slog.Debug("could not list remaining updates", "err", err)
		return
	}
	a.reconcileQuarantine(pending)
	a.trackStuck(pending)
	a.trackNotices(ctx)
}

// trackNotices records backend-specific things a human must do (merging
// *.pacnew files after a pacman upgrade) and reports a change once.
func (a *App) trackNotices(ctx context.Context) {
	n, ok := a.be.(Noticer)
	if !ok {
		return
	}
	notices := n.Notices(ctx)
	changed := false
	a.record(func(s *State) {
		changed = strings.Join(s.Notices, "\n") != strings.Join(notices, "\n") && len(notices) > 0
		s.Notices = notices
	})
	if changed {
		a.notify("attention", strings.Join(notices, "; "))
	}
}

// recheckBroken refreshes the half-configured list after the upgrade, so a
// package the upgrade just fixed stops being flagged.
func (a *App) recheckBroken(ctx context.Context) {
	if pf, ok := a.be.(Preflighter); ok {
		if broken, err := pf.Preflight(ctx, false); err == nil {
			a.trackBroken(broken)
		}
	}
}
