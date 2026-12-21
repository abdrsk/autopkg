package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
)

// Live patching. Three sources, tried in the order of kernel.livepatch.sources:
//
//	repo    patches shipped as packages in the distro's own repositories
//	        (RHEL family: kpatch-patch-<kernel>, installed with dnf)
//	vendor  a vendor client that fetches patches itself
//	        (KernelCare kcarectl, Canonical Livepatch)
//	command your own command, e.g. an elivepatch client invocation
//
// A live patch fixes the *running* kernel; it does not make a newer installed
// kernel image current. kernel.livepatch.max_age bounds how long we rely on it.

func (a *App) tryLivepatch(ctx context.Context, running string) (bool, string, error) {
	var errs []error
	for _, src := range a.cfg.Kernel.Livepatch.Sources {
		var ok bool
		var err error
		switch src {
		case "repo":
			rl, can := a.be.(RepoLivepatcher)
			if !can {
				slog.Info("live patches from the repositories are only available with dnf (kpatch-patch); skipping", "backend", a.be.Name())
				continue
			}
			ok, err = rl.RepoLivepatch(ctx, running)
		case "vendor":
			ok, err = a.livepatchVendor(ctx)
		case "command":
			f := strings.Fields(a.cfg.Kernel.Livepatch.Command)
			if len(f) == 0 {
				continue
			}
			err = a.run.Run(ctx, nil, f[0], f[1:]...)
			ok = err == nil
		}
		if ok {
			slog.Info("live patching in place", "source", src)
			return true, src, nil
		}
		if err != nil {
			slog.Warn("live patch source failed", "source", src, "err", err)
			errs = append(errs, fmt.Errorf("%s: %w", src, err))
		}
	}
	return false, "", errors.Join(errs...)
}

func (a *App) livepatchVendor(ctx context.Context) (bool, error) {
	for _, c := range [][]string{
		{"/usr/bin/kcarectl", "--update"},
		{"/usr/sbin/kcarectl", "--update"},
		{"/snap/bin/canonical-livepatch", "refresh"},
		{"/usr/bin/canonical-livepatch", "refresh"},
	} {
		if _, err := os.Stat(c[0]); err == nil {
			if err := a.run.Run(ctx, nil, c[0], c[1:]...); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	return false, fmt.Errorf("no vendor live-patch client found (kcarectl / canonical-livepatch)")
}

var kpatchVerRe = regexp.MustCompile(`^(\d+(?:\.\d+)*)-(\d+(?:\.\d+)*)(?:\..*)?$`)

// kpatchPackageName maps a running kernel release to the kpatch-patch package
// that carries its live patches, following the RHEL convention:
//
//	5.14.0-427.13.1.el9_4.x86_64  ->  kpatch-patch-5_14_0-427_13_1
func kpatchPackageName(release string) (string, error) {
	m := kpatchVerRe.FindStringSubmatch(release)
	if m == nil {
		return "", fmt.Errorf("cannot derive a kpatch-patch package name from kernel %q", release)
	}
	us := func(s string) string { return strings.ReplaceAll(s, ".", "_") }
	return "kpatch-patch-" + us(m[1]) + "-" + us(m[2]), nil
}

func (d *dnfBackend) RepoLivepatch(ctx context.Context, running string) (bool, error) {
	pkg, err := kpatchPackageName(running)
	if err != nil {
		return false, err
	}
	out, code, err := d.r.Capture(ctx, dnfBin, "-q", "repoquery", pkg)
	if err != nil {
		return false, err
	}
	if code != 0 {
		return false, fmt.Errorf("dnf repoquery %s exited %d", pkg, code)
	}
	if strings.TrimSpace(out) == "" {
		return false, fmt.Errorf("no %s in the enabled repositories: kernel %s has no live patches (out of live-patch support, or repo not enabled)", pkg, running)
	}
	// Installing is also how a newer revision of the patch package is picked up.
	if err := d.r.Run(ctx, nil, dnfBin, "-y", "install", "kpatch", pkg); err != nil {
		return false, fmt.Errorf("installing %s: %w", pkg, err)
	}
	// Re-load the patches on every boot.
	if err := d.r.Run(ctx, nil, systemctlBin, "enable", "--now", "kpatch.service"); err != nil {
		slog.Warn("could not enable kpatch.service; patches will not reload after a reboot", "err", err)
	}
	if d.cfg != nil && d.cfg.DryRun {
		return true, nil
	}
	list, _, err := d.r.Capture(ctx, kpatchBin, "list")
	if err != nil {
		return false, fmt.Errorf("kpatch list: %w", err)
	}
	if !kpatchLoaded(list) {
		return false, fmt.Errorf("%s installed but no live patch module is loaded and enabled (kpatch list)", pkg)
	}
	return true, nil
}

// kpatchLoaded reports whether `kpatch list` shows an enabled loaded module.
func kpatchLoaded(list string) bool {
	loaded := false
	for _, line := range strings.Split(list, "\n") {
		l := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(l, "Loaded patch modules"):
			loaded = true
		case strings.HasPrefix(l, "Installed patch modules"):
			loaded = false
		case loaded && strings.Contains(l, "[enabled]"):
			return true
		}
	}
	return false
}
