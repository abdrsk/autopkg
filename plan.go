package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"
)

// `autopkg plan` answers "what would the next cycle do?" without doing any of
// it. It uses the same decision code as the real cycle (policy, simulation,
// limits, kernel decision, restart gates), so the answer cannot drift.

type TaskVerdict struct {
	ID       int      `json:"id"`
	Action   string   `json:"action"`
	Packages []string `json:"packages"`
	Verdict  string   `json:"verdict"`
}

type UpgradeVerdict struct {
	Known    bool     `json:"known"`
	Upgrades int      `json:"upgrades"`
	Installs int      `json:"new_installs"`
	Removals int      `json:"removals"`
	Names    []string `json:"upgrade_names,omitempty"`
	KeptBack []string `json:"kept_back,omitempty"`
	Verdict  string   `json:"verdict"`
}

type KernelPlan struct {
	Running  string   `json:"running"`
	Newest   string   `json:"newest_installed"`
	Action   string   `json:"action"`
	Reason   string   `json:"reason,omitempty"`
	Strategy []string `json:"strategy,omitempty"`
	Gate     string   `json:"gate,omitempty"` // why a restart would wait right now ("" = nothing blocks it now)
	Summary  string   `json:"summary"`
}

type PlanReport struct {
	Now          time.Time      `json:"now"`
	Backend      string         `json:"backend"`
	ListsFresh   bool           `json:"lists_refreshed_for_this_plan"`
	NextRun      time.Time      `json:"next_run"`
	Paused       bool           `json:"paused"`
	RunGate      string         `json:"run_gate,omitempty"`
	Tasks        []TaskVerdict  `json:"tasks"`
	Upgrade      UpgradeVerdict `json:"upgrade"`
	UpgradeError string         `json:"upgrade_error,omitempty"`
	Held         []string       `json:"held,omitempty"`
	Quarantined  []string       `json:"quarantined,omitempty"`
	Restart      []string       `json:"services_to_restart,omitempty"`
	NotRestarted []string       `json:"services_left_alone,omitempty"`
	Kernel       KernelPlan     `json:"kernel"`
}

// nextAllowed finds the first minute at or after from when update.window and
// update.days allow a scheduled cycle to start (searching one week ahead).
func nextAllowed(cfg *Config, from time.Time) (time.Time, bool) {
	t := from.Truncate(time.Minute)
	for i := 0; i < 8*24*60; i++ {
		if updateAllowed(cfg, t) {
			return t, true
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}, false
}

// nextWindowOpen is the same for kernel.reboot_window.
func nextWindowOpen(window string, from time.Time) (time.Time, bool) {
	t := from.Truncate(time.Minute)
	for i := 0; i < 24*60+1; i++ {
		if ok, _ := inWindow(window, t); ok {
			return t, true
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}, false
}

func (a *App) buildPlan(ctx context.Context, refresh bool) (*PlanReport, error) {
	st, err := a.paths.loadState()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	r := &PlanReport{Now: now, Backend: a.be.Name(), Paused: st.paused(now)}

	if refresh {
		lock, err := a.lockWithNotice(a.cfg.Shim.LockWait)
		if err != nil {
			return nil, err
		}
		rctx, cancel := context.WithTimeout(ctx, a.cfg.Update.RefreshTimeout)
		_, err = a.be.Refresh(rctx)
		cancel()
		lock.release()
		if err != nil {
			return nil, fmt.Errorf("refreshing package metadata: %w", err)
		}
		r.ListsFresh = true
	}

	r.NextRun = nextRun(a.cfg, st, now, now)
	when := r.NextRun
	if when.Before(now) {
		when = now
	}
	if !updateAllowed(a.cfg, when) {
		if at, ok := nextAllowed(a.cfg, when); ok {
			r.RunGate = "update.window / update.days do not allow a cycle at that time; it would start at " + at.Local().Format("Mon 2006-01-02 15:04")
		} else {
			r.RunGate = "update.window / update.days never allow a cycle to start"
		}
	}

	for _, t := range st.Tasks {
		v := TaskVerdict{ID: t.ID, Action: t.Action, Packages: t.Packages}
		switch {
		case t.Failed:
			v.Verdict = fmt.Sprintf("parked after %d failed attempts (autopkg tasks retry): %s", t.Attempts, t.LastError)
		default:
			if perr := a.taskPolicy(t.Action, t.Packages); perr != nil {
				v.Verdict = "would be refused: " + perr.Error()
			} else if gerr := a.guardChange(ctx, t.Action, t.Packages); gerr != nil {
				v.Verdict = "would fail: " + truncate(strings.ReplaceAll(gerr.Error(), "\n", " "), 200)
			} else {
				v.Verdict = "would run"
			}
		}
		r.Tasks = append(r.Tasks, v)
	}

	hold := a.effectiveHold()
	r.Held = a.cfg.Update.Hold
	r.Quarantined = activeQuarantine(st, now)
	plan, perr := a.be.Plan(ctx, hold)
	switch {
	case perr != nil:
		r.UpgradeError = truncate(strings.ReplaceAll(perr.Error(), "\n", " "), 300)
		r.Upgrade.Verdict = "the upgrade cannot be simulated, so a cycle would fail here"
	default:
		r.Upgrade = UpgradeVerdict{Known: plan.Known, Upgrades: plan.Upgrades, Installs: plan.Installs, Removals: plan.Removals,
			Names: plan.UpgradeNames, KeptBack: plan.KeptBack, Verdict: "would proceed"}
		if m := a.cfg.Safety.MaxRemovals; plan.Known && m > 0 && plan.Removals > m {
			r.Upgrade.Verdict = fmt.Sprintf("would ABORT: %d removals exceed safety.max_removals=%d (autopkg update -force overrides)", plan.Removals, m)
		} else if m := a.cfg.Safety.MaxUpgrades; plan.Known && m > 0 && plan.Upgrades > m {
			r.Upgrade.Verdict = fmt.Sprintf("would ABORT: %d upgrades exceed safety.max_upgrades=%d (autopkg update -force overrides)", plan.Upgrades, m)
		} else if !plan.Known {
			r.Upgrade.Verdict = "would proceed (the transaction summary could not be read, so limits are not checked)"
		}
	}

	if a.cfg.Services.Restart {
		if units, serr := a.be.ServicesToRestart(ctx); serr == nil {
			for _, u := range sortedUnique(units) {
				if u == "autopkg.service" || matchAny(a.cfg.Services.Blacklist, u) ||
					(len(a.cfg.Services.Include) > 0 && !matchAny(a.cfg.Services.Include, u)) {
					r.NotRestarted = append(r.NotRestarted, u)
				} else {
					r.Restart = append(r.Restart, u)
				}
			}
		}
	}

	running := kernelRelease()
	newest := newestKernel(a.paths.Boot, running)
	needReboot, _ := a.be.RebootRequired(ctx)
	need := decideKernel(a.cfg, running, newest, needReboot, st, now)
	r.Kernel = KernelPlan{Running: running, Newest: newest, Action: need.Action, Reason: need.Reason, Strategy: need.Strategy}
	switch need.Action {
	case kernelUpToDate:
		r.Kernel.Summary = "nothing to do: the running kernel is current and nothing requires a restart"
	case kernelLeaveToHuman:
		r.Kernel.Summary = "a reboot is required but kernel.reboot_if_required=false: it would only be flagged"
	default:
		_, gate := a.restartGate(ctx, "")
		r.Kernel.Gate = gate
		sum := need.Reason + " -> " + strings.Join(need.Strategy, " -> ")
		if gate != "" {
			sum += "; a restart would wait right now: " + gate
		}
		r.Kernel.Summary = sum
	}
	return r, nil
}

func (r *PlanReport) Print(w io.Writer) {
	ts := func(t time.Time) string { return t.Local().Format("Mon 2006-01-02 15:04") }
	p := func(f string, a ...any) { fmt.Fprintf(w, f+"\n", a...) }
	p("What the next update cycle would do (%s backend)", r.Backend)
	if !r.ListsFresh {
		p("(package lists as of the last refresh; `autopkg plan -refresh` fetches new ones first)")
	}
	p("")
	state := "due " + ts(r.NextRun)
	if r.NextRun.Before(r.Now) {
		state = "due now"
	}
	if r.Paused {
		state += " -- but autopkg is PAUSED, so scheduled cycles will not run"
	}
	p("schedule:  %s", state)
	if r.RunGate != "" {
		p("           %s", r.RunGate)
	}
	p("")
	p("tasks:     %d queued", len(r.Tasks))
	for _, t := range r.Tasks {
		p("  #%d %s %s: %s", t.ID, t.Action, strings.Join(t.Packages, " "), t.Verdict)
	}
	p("")
	if r.UpgradeError != "" {
		p("upgrade:   %s\n           %s", r.Upgrade.Verdict, r.UpgradeError)
	} else {
		p("upgrade:   %d to upgrade, %d new, %d to remove -- %s", r.Upgrade.Upgrades, r.Upgrade.Installs, r.Upgrade.Removals, r.Upgrade.Verdict)
		if len(r.Upgrade.Names) > 0 {
			p("           upgrading: %s", truncate(strings.Join(r.Upgrade.Names, " "), 300))
		}
		if len(r.Upgrade.KeptBack) > 0 {
			p("           kept back by the package manager: %s", strings.Join(r.Upgrade.KeptBack, " "))
		}
	}
	if len(r.Held) > 0 {
		p("           held by update.hold: %s", strings.Join(r.Held, " "))
	}
	if len(r.Quarantined) > 0 {
		p("           quarantined (not touched): %s", strings.Join(r.Quarantined, " "))
	}
	p("")
	if len(r.Restart) == 0 && len(r.NotRestarted) == 0 {
		p("services:  none need a restart right now (more may after the upgrade)")
	} else {
		if len(r.Restart) > 0 {
			p("services:  would restart: %s", strings.Join(r.Restart, " "))
		}
		if len(r.NotRestarted) > 0 {
			p("           left alone (blacklist/include): %s", strings.Join(r.NotRestarted, " "))
		}
	}
	p("")
	p("kernel:    running %s, newest installed %s", orDash(r.Kernel.Running), orDash(r.Kernel.Newest))
	p("           %s", r.Kernel.Summary)
}
