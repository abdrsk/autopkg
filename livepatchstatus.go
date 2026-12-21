package main

import (
	"context"
	"os"
	"strings"
	"time"
)

// What is the running kernel actually patched with? Each live patch tool is
// asked directly (read-only); we do not trust our own bookkeeping for this.

type LivepatchInfo struct {
	Tool   string `json:"tool"`
	Known  bool   `json:"known"`  // false: we could not tell (output not understood, or needs root)
	Active bool   `json:"active"` // meaningful only if Known
	Detail string `json:"detail,omitempty"`
}

// Overridable for tests.
var (
	kpatchPaths    = []string{kpatchBin}
	canonicalPaths = []string{"/snap/bin/canonical-livepatch", "/usr/bin/canonical-livepatch"}
	kcarePaths     = []string{"/usr/bin/kcarectl", "/usr/sbin/kcarectl"}
)

func firstExisting(paths []string) string {
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// loadedKpatchModules lists the enabled modules shown by `kpatch list`.
func loadedKpatchModules(list string) []string {
	var mods []string
	loaded := false
	for _, line := range strings.Split(list, "\n") {
		l := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(l, "Loaded patch modules"):
			loaded = true
		case strings.HasPrefix(l, "Installed patch modules"):
			loaded = false
		case loaded && strings.Contains(l, "[enabled]"):
			mods = append(mods, strings.TrimSpace(strings.TrimSuffix(l, "[enabled]")))
		}
	}
	return mods
}

// parseCanonical reads `canonical-livepatch status`. The line that matters is
// "patch state:" (a check mark and "all applicable livepatch modules inserted"
// when patched); `--verbose` style "running:" / "fully-patched:" lines are
// understood too.
func parseCanonical(out string) (known, active bool, detail string) {
	var kernel string
	for _, line := range strings.Split(out, "\n") {
		l := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(l, "patch state:"):
			known = true
			low := strings.ToLower(l)
			active = strings.Contains(l, "\u2713") || strings.Contains(low, "all applicable livepatch modules inserted")
			detail = strings.Join(strings.Fields(strings.TrimPrefix(l, "patch state:")), " ")
		case strings.HasPrefix(l, "running:"):
			known = true
			active = strings.Contains(l, "true")
		case strings.HasPrefix(l, "fully-patched:"):
			known = true
			if strings.Contains(l, "true") {
				active = true
			}
			detail = l
		case strings.HasPrefix(l, "kernel:"):
			kernel = l
		}
	}
	if kernel != "" {
		detail = strings.TrimSpace(kernel + "; " + detail)
	}
	return
}

// parseKcare reads `kcarectl --info`; "kpatch-state: patch is applied" is the
// line that matters.
func parseKcare(out string) (known, active bool, detail string) {
	for _, line := range strings.Split(out, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "kpatch-state:") {
			detail = l
			known = true
			active = strings.Contains(l, "patch is applied")
		}
	}
	if !known {
		detail = firstLines(strings.TrimSpace(out), 1)
	}
	return
}

func (a *App) livepatchStatus(ctx context.Context) []LivepatchInfo {
	var out []LivepatchInfo
	if p := firstExisting(kpatchPaths); p != "" {
		info := LivepatchInfo{Tool: "kpatch"}
		o, code, err := a.run.Capture(ctx, p, "list")
		switch {
		case err != nil || code != 0:
			info.Detail = "`kpatch list` failed (root needed?)"
		default:
			mods := loadedKpatchModules(o)
			info.Known, info.Active = true, len(mods) > 0
			if len(mods) > 0 {
				info.Detail = strings.Join(mods, ", ")
			} else {
				info.Detail = "no patch module loaded"
			}
		}
		out = append(out, info)
	}
	if p := firstExisting(canonicalPaths); p != "" {
		info := LivepatchInfo{Tool: "canonical-livepatch"}
		if o, code, err := a.run.Capture(ctx, p, "status"); err != nil || code != 0 {
			info.Detail = "`canonical-livepatch status` failed (not enabled? root needed?)"
		} else {
			info.Known, info.Active, info.Detail = parseCanonical(o)
		}
		out = append(out, info)
	}
	if p := firstExisting(kcarePaths); p != "" {
		info := LivepatchInfo{Tool: "kernelcare"}
		if o, code, err := a.run.Capture(ctx, p, "--info"); err != nil || code != 0 {
			info.Detail = "`kcarectl --info` failed (root needed?)"
		} else {
			info.Known, info.Active, info.Detail = parseKcare(o)
		}
		out = append(out, info)
	}
	return out
}

// LivepatchView is everything `status` says about live patching.
type LivepatchView struct {
	Tools        []LivepatchInfo `json:"tools"`
	LastVia      string          `json:"last_applied_via,omitempty"`
	LastAt       time.Time       `json:"last_applied_at"`
	NewestKernel string          `json:"newer_kernel_waiting,omitempty"`
	WaitingSince time.Time       `json:"waiting_since"`
	MaxAge       string          `json:"max_age,omitempty"`
	RestartBy    time.Time       `json:"restart_by"`
}

func (a *App) livepatchView(ctx context.Context, st *State, running, newest string) LivepatchView {
	v := LivepatchView{Tools: a.livepatchStatus(ctx), LastVia: st.LivepatchVia, LastAt: st.LivepatchAt}
	if newest != "" && versionCompare(newest, running) > 0 {
		v.NewestKernel, v.WaitingSince = newest, st.StaleSince
		if m := a.cfg.Kernel.Livepatch.MaxAge; m > 0 && !st.StaleSince.IsZero() {
			v.MaxAge, v.RestartBy = m.String(), st.StaleSince.Add(m)
		}
	}
	return v
}
