package main

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Package names are passed to apt/dnf as argv (never through a shell), but we
// still refuse anything that could be read as an option or a path.
var pkgRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+._:-]*$`)

func validPackages(pkgs []string) error {
	if len(pkgs) == 0 {
		return fmt.Errorf("no packages given")
	}
	for _, p := range pkgs {
		if !pkgRe.MatchString(p) {
			return fmt.Errorf("invalid package name %q", p)
		}
	}
	return nil
}

// parseDuration extends time.ParseDuration with d (days) and w (weeks).
func parseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if n := len(s); n > 1 && (s[n-1] == 'd' || s[n-1] == 'w') {
		v, err := strconv.Atoi(s[:n-1])
		if err != nil || v < 0 {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		unit := 24 * time.Hour
		if s[n-1] == 'w' {
			unit = 7 * 24 * time.Hour
		}
		return time.Duration(v) * unit, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("bad duration %q (examples: 90m, 24h, 7d)", s)
	}
	return d, nil
}

// parseClock parses "HH:MM".
func parseClock(s string) (h, m int, err error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, 0, fmt.Errorf("bad time %q (want HH:MM)", s)
	}
	return t.Hour(), t.Minute(), nil
}

// inWindow reports whether now falls inside "HH:MM-HH:MM" (local time; may
// wrap past midnight). An empty window means "always".
func inWindow(window string, now time.Time) (bool, error) {
	window = strings.TrimSpace(window)
	if window == "" {
		return true, nil
	}
	parts := strings.Split(window, "-")
	if len(parts) != 2 {
		return false, fmt.Errorf("bad window %q (want HH:MM-HH:MM)", window)
	}
	h1, m1, err := parseClock(parts[0])
	if err != nil {
		return false, err
	}
	h2, m2, err := parseClock(parts[1])
	if err != nil {
		return false, err
	}
	cur := now.Hour()*60 + now.Minute()
	start, end := h1*60+m1, h2*60+m2
	switch {
	case start == end:
		return true, nil
	case start < end:
		return cur >= start && cur < end, nil
	default:
		return cur >= start || cur < end, nil
	}
}

// matchAny reports whether name matches any glob in patterns. The ".service"
// suffix is optional on either side.
func matchAny(patterns []string, name string) bool {
	bare := strings.TrimSuffix(name, ".service")
	for _, p := range patterns {
		for _, cand := range []string{name, bare} {
			if ok, _ := path.Match(p, cand); ok {
				return true
			}
			if ok, _ := path.Match(strings.TrimSuffix(p, ".service"), cand); ok {
				return true
			}
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

var weekdayNames = map[string]time.Weekday{
	"sun": time.Sunday, "sunday": time.Sunday, "mon": time.Monday, "monday": time.Monday,
	"tue": time.Tuesday, "tuesday": time.Tuesday, "wed": time.Wednesday, "wednesday": time.Wednesday,
	"thu": time.Thursday, "thursday": time.Thursday, "fri": time.Friday, "friday": time.Friday,
	"sat": time.Saturday, "saturday": time.Saturday,
}

// dayAllowed: an empty list means every day.
func dayAllowed(days []string, t time.Time) bool {
	if len(days) == 0 {
		return true
	}
	for _, d := range days {
		if wd, ok := weekdayNames[strings.ToLower(strings.TrimSpace(d))]; ok && wd == t.Weekday() {
			return true
		}
	}
	return false
}

// cmdlineOK checks that a configured command line starts with an absolute path.
// Command lines are split on whitespace and run without a shell.
func cmdlineOK(s string) error {
	f := strings.Fields(s)
	if len(f) == 0 {
		return nil
	}
	if !strings.HasPrefix(f[0], "/") {
		return fmt.Errorf("%q: command must be an absolute path", f[0])
	}
	return nil
}

func sleepCtx(ctxDone <-chan struct{}, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	select {
	case <-time.After(d):
		return true
	case <-ctxDone:
		return false
	}
}
