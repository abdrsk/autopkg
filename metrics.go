package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Prometheus metrics in the text exposition format, for node_exporter's
// textfile collector:
//
//	[metrics]
//	file = "/var/lib/node_exporter/textfile_collector/autopkg.prom"
//
// They are derived from the state file (no package manager is run), so
// writing them is cheap and cannot interfere with a cycle.

type metricWriter struct {
	b    strings.Builder
	seen map[string]bool
}

func (m *metricWriter) add(name, help, typ string, labels map[string]string, value float64) {
	if m.seen == nil {
		m.seen = map[string]bool{}
	}
	if !m.seen[name] {
		m.seen[name] = true
		fmt.Fprintf(&m.b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
	}
	m.b.WriteString(name)
	if len(labels) > 0 {
		keys := make([]string, 0, len(labels))
		for k := range labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf(`%s="%s"`, k, escapeLabel(labels[k])))
		}
		m.b.WriteString("{" + strings.Join(parts, ",") + "}")
	}
	fmt.Fprintf(&m.b, " %g\n", value)
}

func escapeLabel(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return strings.ReplaceAll(s, "\n", `\n`)
}

func ts(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.Unix())
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

const maxFlaggedSeries = 50

func (a *App) metricsText() string {
	st, err := a.paths.loadState()
	if err != nil {
		st = &State{}
	}
	now := time.Now()
	m := &metricWriter{}
	m.add("autopkg_info", "autopkg version and package manager backend.", "gauge", map[string]string{"version": version, "backend": a.be.Name()}, 1)
	m.add("autopkg_last_run_timestamp_seconds", "Start of the most recent update cycle (0 = never).", "gauge", nil, ts(st.LastRun))
	m.add("autopkg_last_success_timestamp_seconds", "End of the most recent successful update cycle (0 = never).", "gauge", nil, ts(st.LastSuccess))
	m.add("autopkg_last_cycle_ok", "1 if the most recent cycle succeeded.", "gauge", nil, b2f(!st.LastRun.IsZero() && st.LastError == ""))
	m.add("autopkg_failed_cycles_in_a_row", "Consecutive failed update cycles.", "gauge", nil, float64(st.FailStreak))
	m.add("autopkg_next_run_timestamp_seconds", "When the next scheduled cycle is due.", "gauge", nil, ts(nextRun(a.cfg, st, now, now)))
	m.add("autopkg_paused", "1 while autopkg is paused.", "gauge", nil, b2f(st.paused(now)))
	m.add("autopkg_cycle_running", "1 while a cycle is recorded as running.", "gauge", nil, b2f(st.Cycle != nil))

	pending, failed := 0, 0
	for _, t := range st.Tasks {
		if t.Failed {
			failed++
		} else {
			pending++
		}
	}
	m.add("autopkg_tasks", "Queued install/remove tasks by state.", "gauge", map[string]string{"state": "pending"}, float64(pending))
	m.add("autopkg_tasks", "", "gauge", map[string]string{"state": "failed"}, float64(failed))

	m.add("autopkg_flagged_packages", "Packages needing attention, by kind.", "gauge", map[string]string{"kind": "quarantined"}, float64(len(st.Quarantine)))
	m.add("autopkg_flagged_packages", "", "gauge", map[string]string{"kind": "stuck"}, float64(len(st.Stuck)))
	m.add("autopkg_flagged_packages", "", "gauge", map[string]string{"kind": "broken"}, float64(len(st.Broken)))
	n := 0
	emit := func(kind, name string) {
		if n < maxFlaggedSeries {
			m.add("autopkg_flagged_package", "A package needing attention (at most 50 are listed).", "gauge", map[string]string{"kind": kind, "name": name}, 1)
			n++
		}
	}
	for _, q := range st.Quarantine {
		emit("quarantined", q.Name)
	}
	for _, f := range st.Stuck {
		emit("stuck", f.Name)
	}
	for _, f := range st.Broken {
		emit("broken", f.Name)
	}
	m.add("autopkg_notices", "Things for a human to do (e.g. .pacnew files to merge).", "gauge", nil, float64(len(st.Notices)))
	m.add("autopkg_repo_warnings", "Package sources that could not be fetched at the last refresh.", "gauge", nil, float64(len(st.RepoWarnings)))

	running := kernelRelease()
	newest := a.newestKernel(running)
	need := decideKernel(a.cfg, running, newest, st.RebootPending, st, now)
	m.add("autopkg_restart_pending", "1 if a restart is waiting to happen.", "gauge", nil, b2f(st.RebootPending))
	m.add("autopkg_kernel_stale", "1 if a newer kernel than the running one is installed.", "gauge", nil, b2f(need.Stale))
	waiting := 0.0
	if need.Stale && !st.StaleSince.IsZero() {
		waiting = now.Sub(st.StaleSince).Seconds()
	}
	m.add("autopkg_kernel_waiting_seconds", "How long a newer kernel image has been waiting for a restart.", "gauge", nil, waiting)
	m.add("autopkg_last_full_boot_timestamp_seconds", "Last boot that went through firmware (0 = unknown).", "gauge", nil, ts(st.LastFullBoot))
	due := 0.0
	if e := a.cfg.Kernel.FullRebootEvery; e > 0 && !st.LastFullBoot.IsZero() {
		due = ts(st.LastFullBoot.Add(e))
	}
	m.add("autopkg_full_reboot_due_timestamp_seconds", "When the periodic full reboot is due (0 = not configured).", "gauge", nil, due)
	m.add("autopkg_livepatch_last_applied_timestamp_seconds", "When live patches were last applied by autopkg (0 = never).", "gauge", nil, ts(st.LivepatchAt))

	if len(st.History) > 0 {
		h := st.History[len(st.History)-1]
		m.add("autopkg_last_cycle_duration_seconds", "Duration of the most recent cycle.", "gauge", nil, h.End.Sub(h.Start).Seconds())
		m.add("autopkg_last_cycle_upgraded_packages", "Packages installed or upgraded in the most recent cycle.", "gauge", nil, float64(h.Upgrades))
		m.add("autopkg_last_cycle_removed_packages", "Packages removed in the most recent cycle.", "gauge", nil, float64(h.Removals))
	}
	return m.b.String()
}

// writeMetrics refreshes the textfile, if one is configured.
func (a *App) writeMetrics() {
	p := a.cfg.Metrics.File
	if p == "" || a.cfg.DryRun {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		slog.Warn("cannot write metrics", "file", p, "err", err)
		return
	}
	if err := writeFileAtomic(p, []byte(a.metricsText()), 0o644); err != nil {
		slog.Warn("cannot write metrics", "file", p, "err", err)
	}
}
