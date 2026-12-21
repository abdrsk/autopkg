package main

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
)

// The update report: what actually changed on the machine during a cycle,
// computed from a before/after snapshot of installed packages. It therefore
// covers everything (tasks, the upgrade, partial progress around a failed
// package, autoremove) and works the same for apt and dnf.

type PkgChange struct {
	Name, Old, New string
}

func (c PkgChange) Kind() string {
	switch {
	case c.Old != "" && c.New != "":
		return "upgraded"
	case c.New != "":
		return "installed"
	}
	return "removed"
}

func (c PkgChange) String() string {
	switch c.Kind() {
	case "upgraded":
		return fmt.Sprintf("~ %s %s -> %s", c.Name, c.Old, c.New)
	case "installed":
		return fmt.Sprintf("+ %s %s", c.Name, c.New)
	}
	return fmt.Sprintf("- %s %s", c.Name, c.Old)
}

// displayName drops the architecture rpm adds for multilib.
func displayName(n string) string {
	if i := strings.LastIndex(n, "."); i > 0 && dnfArches[n[i+1:]] {
		return n[:i]
	}
	return n
}

func setDiff(a, b []string) []string {
	in := map[string]bool{}
	for _, v := range b {
		in[v] = true
	}
	var out []string
	for _, v := range a {
		if !in[v] {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return versionCompare(out[i], out[j]) < 0 })
	return out
}

// diffInstalled compares two snapshots (name -> installed versions). Packages
// that can be installed in several versions at once (kernels) are handled by
// pairing removed with added versions in ascending order.
func diffInstalled(before, after map[string][]string) []PkgChange {
	names := map[string]bool{}
	for n := range before {
		names[n] = true
	}
	for n := range after {
		names[n] = true
	}
	var out []PkgChange
	for n := range names {
		olds, news := setDiff(before[n], after[n]), setDiff(after[n], before[n])
		i := 0
		for ; i < len(olds) && i < len(news); i++ {
			out = append(out, PkgChange{displayName(n), olds[i], news[i]})
		}
		for ; i < len(news); i++ {
			out = append(out, PkgChange{Name: displayName(n), New: news[i]})
		}
		for j := i; j < len(olds); j++ {
			out = append(out, PkgChange{Name: displayName(n), Old: olds[j]})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].New < out[j].New
	})
	return out
}

const maxStoredChanges = 60

func countKinds(ch []PkgChange) (up, inst, rem int) {
	for _, c := range ch {
		switch c.Kind() {
		case "upgraded":
			up++
		case "installed":
			inst++
		default:
			rem++
		}
	}
	return
}

// formatChanges renders at most max changes, with a count of the rest.
func formatChanges(ch []PkgChange, max int) string {
	var b strings.Builder
	for i, c := range ch {
		if i == max {
			fmt.Fprintf(&b, "... and %d more\n", len(ch)-max)
			break
		}
		b.WriteString(c.String() + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func summaryLine(ch []PkgChange) string {
	up, inst, rem := countKinds(ch)
	return fmt.Sprintf("%d upgraded, %d installed, %d removed", up, inst, rem)
}

// snapshot takes the "before" picture. It never fails the cycle.
func (a *App) snapshot(ctx context.Context) map[string][]string {
	if a.cfg.DryRun {
		return nil
	}
	m, err := a.be.Installed(ctx)
	if err != nil {
		slog.Debug("could not list installed packages; no update report this cycle", "err", err)
		return nil
	}
	return m
}

// fillChanges computes the report from the snapshot taken at the start.
func (a *App) fillChanges(ctx context.Context, rep *cycleReport) {
	if rep.before == nil {
		return
	}
	after, err := a.be.Installed(ctx)
	if err != nil {
		return
	}
	rep.changes = diffInstalled(rep.before, after)
	rep.haveReport = true
}

// storedChanges is the compact form kept in the history.
func storedChanges(ch []PkgChange) ([]string, int) {
	var out []string
	for i, c := range ch {
		if i == maxStoredChanges {
			break
		}
		out = append(out, c.String())
	}
	return out, len(ch)
}
