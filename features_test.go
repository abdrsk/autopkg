package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// ------------------------------------------------------------ update report

func TestDiffInstalled(t *testing.T) {
	before := map[string][]string{
		"openssl":            {"3.0.1"},
		"curl":               {"7.0"},
		"oldtool":            {"1.0"},
		"kernel-core.x86_64": {"5.14.0-1", "5.14.0-2"},
		"same":               {"1"},
	}
	after := map[string][]string{
		"openssl":            {"3.0.2"},
		"curl":               {"7.0"},
		"newtool":            {"2.0"},
		"kernel-core.x86_64": {"5.14.0-2", "5.14.0-3"}, // installonly: oldest dropped, newest added
		"same":               {"1"},
	}
	got := diffInstalled(before, after)
	var lines []string
	for _, c := range got {
		lines = append(lines, c.String())
	}
	want := []string{"~ kernel-core 5.14.0-1 -> 5.14.0-3", "+ newtool 2.0", "- oldtool 1.0", "~ openssl 3.0.1 -> 3.0.2"}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("got  %q\nwant %q", lines, want)
	}
	if up, in, rm := countKinds(got); up != 2 || in != 1 || rm != 1 {
		t.Errorf("%d %d %d", up, in, rm)
	}
	if len(diffInstalled(before, before)) != 0 {
		t.Error("no change, no report")
	}
	if displayName("bash.x86_64") != "bash" || displayName("python3.11") != "python3.11" {
		t.Error("displayName strips only architectures")
	}
	// a package installed in a new version next to the old one (kernels, no removal yet)
	if d := diffInstalled(map[string][]string{"k": {"1"}}, map[string][]string{"k": {"1", "2"}}); len(d) != 1 || d[0].Kind() != "installed" {
		t.Errorf("%v", d)
	}
}

func TestFormatChangesAndStorage(t *testing.T) {
	var ch []PkgChange
	for i := 0; i < 100; i++ {
		ch = append(ch, PkgChange{Name: "p" + string(rune('a'+i%26)) + string(rune('a'+i/26)), Old: "1", New: "2"})
	}
	s := formatChanges(ch, 10)
	if strings.Count(s, "\n") != 10 || !strings.HasSuffix(s, "... and 90 more") {
		t.Errorf("%q", s)
	}
	stored, total := storedChanges(ch)
	if len(stored) != maxStoredChanges || total != 100 {
		t.Errorf("stored %d of %d", len(stored), total)
	}
	if got := summaryLine(ch); got != "100 upgraded, 0 installed, 0 removed" {
		t.Errorf("%s", got)
	}
}

func TestParseInstalled(t *testing.T) {
	dpkg := "libc6:amd64\t2.39-0ubuntu8\tii \nhalf\t1.0\tiF \nremoved\t1.0\trc \nbash\t5.2\tii \n"
	got := parseInstalled(dpkg, true)
	if !reflect.DeepEqual(got, map[string][]string{"libc6:amd64": {"2.39-0ubuntu8"}, "bash": {"5.2"}}) {
		t.Errorf("only fully installed packages count: %v", got)
	}
	rpm := "kernel-core.x86_64\t5.14.0-1.el9\nkernel-core.x86_64\t5.14.0-2.el9\nbash.x86_64\t5.1-9.el9\n"
	if got := parseInstalled(rpm, false); len(got["kernel-core.x86_64"]) != 2 || len(got) != 2 {
		t.Errorf("%v", got)
	}
}

func TestCycleProducesAnUpdateReport(t *testing.T) {
	a, f, sb := notifyApp(t)
	a.cfg.Notify.On = []string{"report", "success"}
	sb.snapshots = []map[string][]string{
		{"openssl": {"3.0.1"}, "zlib": {"1"}},
		{"openssl": {"3.0.2"}, "zlib": {"1"}, "newlib": {"9"}},
	}
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatal(err)
	}
	h := state(t, a).History[0]
	if !reflect.DeepEqual(h.Changes, []string{"+ newlib 9", "~ openssl 3.0.1 -> 3.0.2"}) || h.ChangesTotal != 2 || h.Upgrades != 2 {
		t.Fatalf("history: %+v", h)
	}
	var report, success string
	for _, c := range f.calls {
		if c.name != "/opt/notify.sh" {
			continue
		}
		env := strings.Join(c.env, "\n")
		if strings.Contains(env, "AUTOPKG_EVENT=report") {
			report = env
		}
		if strings.Contains(env, "AUTOPKG_EVENT=success") {
			success = env
		}
	}
	if !strings.Contains(report, "openssl 3.0.1 -> 3.0.2") || !strings.Contains(report, "1 upgraded, 1 installed, 0 removed") {
		t.Errorf("report notification: %q", report)
	}
	if !strings.Contains(success, "openssl 3.0.1 -> 3.0.2") {
		t.Errorf("the success message carries the list too: %q", success)
	}
}

func TestNoReportWhenNothingChanged(t *testing.T) {
	a, f, sb := notifyApp(t)
	a.cfg.Notify.On = []string{"report"}
	sb.snapshots = []map[string][]string{{"a": {"1"}}}
	a.runUpdate(context.Background(), RunOpts{})
	if notified(f, "report") != 0 {
		t.Error("a quiet cycle must not send a report")
	}
}

func TestPartialProgressIsReportedEvenWhenTheCycleFails(t *testing.T) {
	a, _, sb := notifyApp(t)
	sb.upgradeEr = errors.New("E: Unable to correct problems")
	sb.snapshots = []map[string][]string{{"a": {"1"}, "b": {"1"}}, {"a": {"2"}, "b": {"1"}}} // dpkg got one package done before dying
	a.runUpdate(context.Background(), RunOpts{})
	h := state(t, a).History[0]
	if h.OK || !reflect.DeepEqual(h.Changes, []string{"~ a 1 -> 2"}) {
		t.Fatalf("what was done before the failure is still reported: %+v", h)
	}
}

func TestDryRunTakesNoSnapshots(t *testing.T) {
	a, _, sb := notifyApp(t)
	a.cfg.DryRun = true
	a.runUpdate(context.Background(), RunOpts{})
	if sb.snapCalls != 0 {
		t.Error("dry-run changes nothing, so there is nothing to compare")
	}
}

// ------------------------------------------------------------ live patch status

func TestLivepatchParsers(t *testing.T) {
	list := "Loaded patch modules:\nkpatch_5_14_0_427_13_1_1_1 [enabled]\nkpatch_other [disabled]\n\nInstalled patch modules:\nkpatch_x (5.14)\n"
	if got := loadedKpatchModules(list); !reflect.DeepEqual(got, []string{"kpatch_5_14_0_427_13_1_1_1"}) {
		t.Errorf("%v", got)
	}
	// verbatim shape of `canonical-livepatch status`
	canon := "last check: 56 seconds ago\nkernel: 5.4.0-26.30-generic\nserver check-in: succeeded\npatch state: \u2713  all applicable livepatch modules inserted\npatch version: 87.1\ntier: updates (Free usage)\n"
	known, active, detail := parseCanonical(canon)
	if !known || !active || !strings.Contains(detail, "5.4.0-26.30-generic") || !strings.Contains(detail, "all applicable") {
		t.Errorf("canonical: %v %v %q", known, active, detail)
	}
	if known, active, _ := parseCanonical("patch state: kernel not supported\n"); !known || active {
		t.Error("an unsupported kernel is known and not active")
	}
	if known, _, _ := parseCanonical("something else entirely\n"); known {
		t.Error("unrecognised output is unknown, not 'inactive'")
	}
	if known, active, d := parseKcare("kpatch-state: patch is applied\nkpatch-for: Linux version 5.4\n"); !known || !active || !strings.Contains(d, "applied") {
		t.Errorf("kcare applied: %v %v %q", known, active, d)
	}
	if known, active, _ := parseKcare("kpatch-state: unknown kernel\n"); !known || active {
		t.Error("kcare unknown kernel")
	}
	if known, _, d := parseKcare("weird output\nsecond line\n"); known || d != "weird output" {
		t.Errorf("kcare unreadable: %v %q", known, d)
	}
}

func TestLivepatchStatusAsksTheTools(t *testing.T) {
	dir := t.TempDir()
	touch := func(n string) string {
		p := filepath.Join(dir, n)
		os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755)
		return p
	}
	kp, kc := touch("kpatch"), touch("kcarectl")
	oldK, oldC, oldN := kpatchPaths, kcarePaths, canonicalPaths
	kpatchPaths, kcarePaths, canonicalPaths = []string{kp}, []string{kc}, []string{filepath.Join(dir, "none")}
	defer func() { kpatchPaths, kcarePaths, canonicalPaths = oldK, oldC, oldN }()

	a, f, _ := stubApp(t)
	f.capture[kp+" list"] = "Loaded patch modules:\nkpatch_a [enabled]\n"
	f.capture[kc+" --info"] = "kpatch-state: patch is applied\n"
	got := a.livepatchStatus(context.Background())
	if len(got) != 2 || got[0].Tool != "kpatch" || !got[0].Active || got[1].Tool != "kernelcare" || !got[1].Active {
		t.Fatalf("%+v", got)
	}
	f.capture[kp+" list"] = "Loaded patch modules:\n\nInstalled patch modules:\n"
	f.exit[kc+" --info"] = 1
	got = a.livepatchStatus(context.Background())
	if !got[0].Known || got[0].Active || got[1].Known {
		t.Fatalf("no module loaded = known & inactive; a failing tool = unknown: %+v", got)
	}
}

func TestLivepatchViewShowsTheWaitingKernel(t *testing.T) {
	a, _, _ := stubApp(t)
	a.cfg.Kernel.Livepatch.MaxAge = 30 * 24 * time.Hour
	since := time.Now().Add(-5 * 24 * time.Hour)
	st := &State{StaleSince: since, LivepatchVia: "repo", LivepatchAt: time.Now()}
	v := a.livepatchView(context.Background(), st, "5.14.0-1.el9.x86_64", "5.14.0-2.el9.x86_64")
	if v.NewestKernel == "" || !v.RestartBy.Equal(since.Add(30*24*time.Hour)) || v.LastVia != "repo" {
		t.Fatalf("%+v", v)
	}
	if v := a.livepatchView(context.Background(), st, "5.14.0-2.el9.x86_64", "5.14.0-2.el9.x86_64"); v.NewestKernel != "" {
		t.Error("a current kernel waits for nothing")
	}
}

func TestSuccessfulLivepatchIsRemembered(t *testing.T) {
	a, _, sb := stubApp(t)
	a.be = stubWithLP{sb}
	sb.repoLP = func() (bool, error) { return true, nil }
	a.cfg.Kernel.Strategy = []string{"livepatch", "reboot"}
	kernelFiles(t, a, "5.14.0-1.el9.x86_64", "5.14.0-1.el9.x86_64", "5.14.0-2.el9.x86_64")
	a.handleKernel(context.Background(), "")
	if st := state(t, a); st.LivepatchVia != "repo" || st.LivepatchAt.IsZero() {
		t.Errorf("%+v", st)
	}
}

// ------------------------------------------------------------ the kernel decision is shared

func TestDecideKernel(t *testing.T) {
	cfg := defaultConfig()
	now := time.Now()
	if n := decideKernel(cfg, "6.8.0-51-generic", "6.8.0-51-generic", false, &State{}, now); n.Action != kernelUpToDate {
		t.Errorf("%+v", n)
	}
	n := decideKernel(cfg, "6.8.0-49-generic", "6.8.0-51-generic", false, &State{}, now)
	if n.Action != kernelAct || !n.Stale || !reflect.DeepEqual(n.Strategy, cfg.Kernel.Strategy) {
		t.Errorf("%+v", n)
	}
	cfg.Kernel.RebootIfRequired = false
	if n := decideKernel(cfg, "6.8.0-51-generic", "6.8.0-51-generic", true, &State{}, now); n.Action != kernelLeaveToHuman {
		t.Errorf("%+v", n)
	}
	cfg.Kernel.RebootIfRequired = true
	if n := decideKernel(cfg, "6.8.0-51-generic", "6.8.0-51-generic", true, &State{}, now); n.Action != kernelAct || !reflect.DeepEqual(n.Strategy, []string{"reboot"}) {
		t.Errorf("only a plain reboot helps for glibc & co: %+v", n)
	}
	cfg.Kernel.FullRebootEvery = 24 * time.Hour
	old := &State{LastFullBoot: now.Add(-48 * time.Hour)}
	if n := decideKernel(cfg, "6.8.0-49-generic", "6.8.0-51-generic", false, old, now); !n.FullDue || !reflect.DeepEqual(n.Strategy, []string{"reboot"}) {
		t.Errorf("a due full reboot beats kexec: %+v", n)
	}
	cfg.Kernel.Strategy = []string{"none"}
	if n := decideKernel(cfg, "6.8.0-49-generic", "6.8.0-51-generic", false, old, now); !reflect.DeepEqual(n.Strategy, []string{"none"}) {
		t.Errorf("none stays none: %+v", n)
	}
}

// ------------------------------------------------------------ plan

func TestPlanIsReadOnlyAndAccurate(t *testing.T) {
	a, f, sb := stubApp(t)
	sb.plan = Plan{Known: true, Upgrades: 3, UpgradeNames: []string{"a", "b", "c"}, KeptBack: []string{"k"}}
	sb.services = []string{"nginx.service", "dbus.service"}
	a.cfg.Update.Hold = []string{"pinned"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	now := time.Now()
	a.cfg.Kernel.RebootWindow = now.Add(2*time.Hour).Format("15:04") + "-" + now.Add(3*time.Hour).Format("15:04")
	a.queueTask("install", []string{"htop"})
	a.queueTask("remove", []string{"sudo"}) // refused at queue time: cannot even be queued
	a.record(func(s *State) {
		s.Tasks = append(s.Tasks, Task{ID: 9, Action: "install", Packages: []string{"vim"}, Failed: true, Attempts: 3, LastError: "boom"})
		s.Quarantine = []Quarantined{{Name: "badpkg", RetryAt: now.Add(time.Hour)}}
	})
	f.calls = nil
	before, _ := os.ReadFile(a.paths.StateFile)

	r, err := a.buildPlan(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Tasks) != 2 || r.Tasks[0].Verdict != "would run" || !strings.Contains(r.Tasks[1].Verdict, "parked") {
		t.Errorf("tasks: %+v", r.Tasks)
	}
	if r.Upgrade.Upgrades != 3 || r.Upgrade.Verdict != "would proceed" || !reflect.DeepEqual(r.Upgrade.KeptBack, []string{"k"}) {
		t.Errorf("upgrade: %+v", r.Upgrade)
	}
	if !reflect.DeepEqual(r.Restart, []string{"nginx.service"}) || !reflect.DeepEqual(r.NotRestarted, []string{"dbus.service"}) {
		t.Errorf("services: %v / %v", r.Restart, r.NotRestarted)
	}
	if !reflect.DeepEqual(r.Quarantined, []string{"badpkg"}) || !reflect.DeepEqual(r.Held, []string{"pinned"}) {
		t.Errorf("holds: %v %v", r.Held, r.Quarantined)
	}
	if r.Kernel.Action != kernelAct || !strings.Contains(r.Kernel.Gate, "reboot_window") || !strings.Contains(r.Kernel.Summary, "kexec") {
		t.Errorf("kernel: %+v", r.Kernel)
	}
	for _, c := range f.calls {
		if c.name == "stub" && c.args[0] != "" {
			switch {
			case strings.HasPrefix(c.args[0], "install"), strings.HasPrefix(c.args[0], "remove"), c.args[0] == "upgrade", c.args[0] == "refresh":
				t.Fatalf("a plan must not change anything: %v", c.args)
			}
		}
		if c.name == systemctlBin {
			t.Fatal("a plan restarts nothing")
		}
	}
	after, _ := os.ReadFile(a.paths.StateFile)
	if string(before) != string(after) {
		t.Error("a plan must not touch the state file")
	}
	var out strings.Builder
	r.Print(&out)
	for _, want := range []string{"3 to upgrade", "would restart: nginx.service", "left alone", "quarantined", "reboot_window"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("printed plan lacks %q:\n%s", want, out.String())
		}
	}
	if _, err := json.Marshal(r); err != nil {
		t.Error(err)
	}
}

func TestPlanWarnsAboutAbortsAndGates(t *testing.T) {
	a, _, sb := stubApp(t)
	sb.plan = Plan{Known: true, Upgrades: 5, Removals: 40}
	a.cfg.Update.Window = "01:00-02:00"
	a.cfg.Update.Days = []string{"mon"}
	a.record(func(s *State) { s.PausedUntil = time.Now().Add(time.Hour) })
	r, err := a.buildPlan(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Upgrade.Verdict, "would ABORT") || !r.Paused || !strings.Contains(r.RunGate, "would start at") {
		t.Errorf("%+v", r)
	}
	sb.planErr = errors.New("E: held broken packages")
	r, _ = a.buildPlan(context.Background(), false)
	if r.UpgradeError == "" || !strings.Contains(r.Upgrade.Verdict, "cannot be simulated") {
		t.Errorf("%+v", r)
	}
}

func TestPlanShowsRefusedTasks(t *testing.T) {
	a, _, sb := stubApp(t)
	a.queueTask("install", []string{"htop"})
	a.cfg.Tasks.Deny = []string{"htop"} // tightened after queueing
	r, _ := a.buildPlan(context.Background(), false)
	if !strings.Contains(r.Tasks[0].Verdict, "refused") {
		t.Errorf("%+v", r.Tasks)
	}
	a.cfg.Tasks.Deny = nil
	sb.changePlan = Plan{Removals: 1, RemovedNames: []string{"openssh-server"}}
	r, _ = a.buildPlan(context.Background(), false)
	if !strings.Contains(r.Tasks[0].Verdict, "would fail") || !strings.Contains(r.Tasks[0].Verdict, "protected") {
		t.Errorf("%+v", r.Tasks)
	}
}

func TestNextAllowedAndWindowOpen(t *testing.T) {
	cfg := defaultConfig()
	cfg.Update.Days = []string{"mon"}
	cfg.Update.Window = "03:00-04:00"
	from := time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local) // a Thursday
	at, ok := nextAllowed(cfg, from)
	if !ok || at.Weekday() != time.Monday || at.Hour() != 3 || at.Minute() != 0 {
		t.Errorf("%v %v", at, ok)
	}
	cfg.Update.Days = nil
	cfg.Update.Window = "00:00-00:00" // start == end means always
	if at, ok := nextAllowed(cfg, from); !ok || !at.Equal(from) {
		t.Errorf("%v", at)
	}
	if at, ok := nextWindowOpen("22:00-23:00", from); !ok || at.Hour() != 22 {
		t.Errorf("%v", at)
	}
}

// ------------------------------------------------------------ why

func joined(lines []string) string { return strings.Join(lines, "\n") }

func TestWhyUpdates(t *testing.T) {
	a, f, _ := stubApp(t)
	f.capture[systemctlBin+" is-active autopkg.service"] = "inactive\n"
	a.cfg.Update.Window, a.cfg.Update.Days = "01:00-02:00", []string{"mon"}
	a.record(func(s *State) {
		s.LastRun = time.Now().Add(-48 * time.Hour)
		s.LastError, s.FailStreak = "E: Unable to correct problems", 2
		s.PausedUntil = time.Now().Add(time.Hour)
		s.Quarantine = []Quarantined{{Name: "badpkg", Failures: 2, RetryAt: time.Now().Add(time.Hour), Reason: "postinst"}}
		s.Broken = []Flagged{{Name: "brk"}}
		s.RepoWarnings = []string{"Err:2 http://mirror"}
		s.Tasks = []Task{{ID: 4, Action: "install", Packages: []string{"x"}, Failed: true, LastError: "no"}}
	})
	got := joined(a.whyUpdates(context.Background()))
	for _, want := range []string{"daemon is not running", "PAUSED", "FAILED (2 in a row)", "badpkg is in quarantine", "brk is half-configured", "repository problem", "task #4", "update.window"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestWhyUpdatesWhenAllIsWell(t *testing.T) {
	a, f, _ := stubApp(t)
	f.capture[systemctlBin+" is-active autopkg.service"] = "active\n"
	a.record(func(s *State) { s.LastRun = time.Now().Add(-time.Hour); s.LastSuccess = time.Now().Add(-time.Hour) })
	got := joined(a.whyUpdates(context.Background()))
	if !strings.Contains(got, "succeeded") || !strings.Contains(got, "next cycle is due") || strings.Contains(got, "not running") || strings.Contains(got, "BLOCKED") {
		t.Errorf("%s", got)
	}
}

func TestWhyUpdatesSeesARunningCycle(t *testing.T) {
	a, _, _ := stubApp(t)
	a.record(func(s *State) { s.Cycle = &CycleJournal{Start: time.Now(), Step: "upgrade", StepSince: time.Now()} })
	lock, _ := acquire(a.paths.RunLock, 0)
	defer lock.release()
	if got := joined(a.whyUpdates(context.Background())); !strings.Contains(got, `running right now, in step "upgrade"`) {
		t.Errorf("%s", got)
	}
}

func TestWhyRestart(t *testing.T) {
	a, f, _ := stubApp(t)
	// nothing needed
	kernelFiles(t, a, "6.8.0-51-generic", "6.8.0-51-generic")
	if got := joined(a.whyRestart(context.Background())); !strings.Contains(got, "no restart is needed") {
		t.Errorf("%s", got)
	}
	// wanted and blocked in several ways at once
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	os.Remove(filepath.Join(a.paths.Boot, "initrd.img-6.8.0-51-generic"))
	now := time.Now()
	a.cfg.Kernel.RebootWindow = now.Add(2*time.Hour).Format("15:04") + "-" + now.Add(3*time.Hour).Format("15:04")
	a.cfg.Kernel.DeferIfLoggedIn = true
	f.capture["/usr/bin/who "] = "root pts/0\n"
	a.cfg.Hooks.PreReboot = "/opt/veto.sh"
	a.record(func(s *State) {
		s.PausedUntil = now.Add(time.Hour)
		s.LastReboot = now.Add(-time.Hour)
		s.LivepatchAt, s.LivepatchVia = now, "repo"
	})
	got := joined(a.whyRestart(context.Background()))
	for _, want := range []string{"BLOCKED: autopkg is paused", "BLOCKED: outside reboot_window", "window opens", "BLOCKED: users are logged in", "BLOCKED: the loop guard", "BLOCKED: the new kernel is not ready", "live patches were applied", "hooks.pre_reboot"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// nothing in the way
	a2, _, _ := stubApp(t)
	kernelFiles(t, a2, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	if got := joined(a2.whyRestart(context.Background())); !strings.Contains(got, "nothing blocks it") {
		t.Errorf("%s", got)
	}
	a2.cfg.Kernel.Strategy = []string{"none"}
	if got := joined(a2.whyRestart(context.Background())); !strings.Contains(got, `"none"`) {
		t.Errorf("%s", got)
	}
	a2.cfg.Kernel.Strategy = []string{"reboot"}
	a2.cfg.Kernel.RebootIfRequired = false
	kernelFiles(t, a2, "6.8.0-51-generic", "6.8.0-51-generic")
	a2.be.(*stubBackend).reboot = true
	if got := joined(a2.whyRestart(context.Background())); !strings.Contains(got, "reboot_if_required=false") {
		t.Errorf("%s", got)
	}
}

// ------------------------------------------------------------ metrics

func TestMetrics(t *testing.T) {
	a, _, _ := stubApp(t)
	now := time.Now()
	a.cfg.Kernel.FullRebootEvery = 30 * 24 * time.Hour
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	a.record(func(s *State) {
		s.LastRun, s.LastSuccess = now.Add(-time.Hour), now.Add(-time.Hour)
		s.FailStreak = 2
		s.StaleSince = now.Add(-2 * time.Hour)
		s.LastFullBoot = now.Add(-10 * 24 * time.Hour)
		s.Quarantine = []Quarantined{{Name: `we"ird\name`}}
		s.Stuck = []Flagged{{Name: "s1"}, {Name: "s2"}}
		s.Tasks = []Task{{ID: 1}, {ID: 2, Failed: true}}
		s.History = []HistoryEntry{{Start: now.Add(-time.Hour), End: now.Add(-time.Hour + 90*time.Second), OK: true, Upgrades: 7, Removals: 1}}
	})
	out := a.metricsText()
	for _, want := range []string{
		`autopkg_info{backend="stub",version="` + version + `"} 1`,
		"autopkg_failed_cycles_in_a_row 2",
		`autopkg_tasks{state="pending"} 1`,
		`autopkg_tasks{state="failed"} 1`,
		`autopkg_flagged_packages{kind="stuck"} 2`,
		`autopkg_flagged_package{kind="quarantined",name="we\"ird\\name"} 1`,
		"autopkg_kernel_stale 1",
		"autopkg_last_cycle_upgraded_packages 7",
		"autopkg_last_cycle_duration_seconds 90",
		"# TYPE autopkg_paused gauge",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if !strings.Contains(out, "autopkg_full_reboot_due_timestamp_seconds 1") { // a real unix time, not 0
		t.Errorf("full reboot due time missing")
	}
	if strings.Count(out, "# HELP autopkg_tasks ") != 1 {
		t.Error("HELP/TYPE once per metric family")
	}
	// every non-comment line is "name{labels} number"
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.HasPrefix(l, "#") {
			continue
		}
		if i := strings.LastIndex(l, " "); i < 0 || strings.ContainsAny(l[i+1:], " \t") {
			t.Errorf("malformed line %q", l)
		}
	}
}

func TestMetricsCardinalityIsBounded(t *testing.T) {
	a, _, _ := stubApp(t)
	var fl []Flagged
	for i := 0; i < 200; i++ {
		fl = append(fl, Flagged{Name: "p" + string(rune('a'+i%26)) + string(rune('a'+i/26))})
	}
	a.record(func(s *State) { s.Stuck = fl })
	if n := strings.Count(a.metricsText(), "autopkg_flagged_package{"); n != maxFlaggedSeries {
		t.Errorf("%d series", n)
	}
}

func TestWriteMetricsFile(t *testing.T) {
	a, _, _ := stubApp(t)
	a.writeMetrics() // off: nothing
	p := filepath.Join(t.TempDir(), "sub", "autopkg.prom")
	a.cfg.Metrics.File = p
	a.cfg.DryRun = true
	a.writeMetrics()
	if _, err := os.Stat(p); err == nil {
		t.Fatal("dry-run writes nothing")
	}
	a.cfg.DryRun = false
	a.writeMetrics()
	b, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(b), "autopkg_info") {
		t.Fatalf("%v %q", err, b)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o644 {
		t.Errorf("the collector must be able to read it: %v", fi.Mode())
	}
	if _, err := os.Stat(p + ".tmp"); err == nil {
		t.Error("temp file left behind")
	}
}

func TestMetricsConfigValidation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.toml")
	os.WriteFile(p, []byte("[metrics]\nfile = \"relative.prom\"\n"), 0o600)
	if _, err := loadConfig(p); err == nil {
		t.Error("a relative metrics path must be rejected")
	}
	os.WriteFile(p, []byte("[metrics]\nfile = \"/var/lib/node_exporter/textfile_collector/autopkg.prom\"\n"), 0o600)
	if cfg, err := loadConfig(p); err != nil || cfg.Metrics.File == "" {
		t.Errorf("%v", err)
	}
}

// ------------------------------------------------------------ crash recovery

func TestCycleJournalLifecycle(t *testing.T) {
	a, _, sb := stubApp(t)
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic")
	var seen []string
	sb.upgradeFn = func(int) error {
		if st, err := a.paths.loadState(); err == nil && st.Cycle != nil {
			seen = append(seen, st.Cycle.Step)
		}
		return nil
	}
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(seen, []string{stepUpgrade}) {
		t.Errorf("during the upgrade the journal says so: %v", seen)
	}
	if state(t, a).Cycle != nil {
		t.Error("the journal must be gone when the cycle ends")
	}
}

func TestInterruptedCycleIsReportedAndResumed(t *testing.T) {
	a, f, _ := notifyApp(t)
	fakeBoot(t, "boot-1")
	started := time.Now().Add(-10 * time.Minute)
	a.record(func(s *State) {
		s.Cycle = &CycleJournal{Start: started, Step: stepUpgrade, StepSince: started, BootID: "boot-1", PID: 4242}
	})
	// "kill -9": a new process finds the journal
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatal(err)
	}
	st := state(t, a)
	var intr *HistoryEntry
	for i := range st.History {
		if st.History[i].Interrupted {
			intr = &st.History[i]
		}
	}
	if intr == nil || intr.OK || !strings.Contains(intr.Error, `"upgrade"`) || !strings.Contains(intr.Error, "process died") {
		t.Fatalf("the interrupted cycle must be in the history with its step: %+v", st.History)
	}
	if len(st.History) != 2 || !st.History[1].OK || st.Cycle != nil {
		t.Errorf("and the new cycle ran normally afterwards: %+v", st.History)
	}
	if notified(f, "failure") != 1 {
		t.Errorf("reported once: %d", notified(f, "failure"))
	}
}

func TestInterruptionByRebootOrPowerLoss(t *testing.T) {
	a, f, _ := notifyApp(t)
	fakeBoot(t, "boot-2") // the machine has booted since the journal was written
	a.record(func(s *State) {
		s.Cycle = &CycleJournal{Start: time.Now().Add(-time.Hour), Step: stepServices, BootID: "boot-1"}
	})
	a.recoverInterrupted()
	st := state(t, a)
	if !strings.Contains(st.LastError, "machine restarted") || !st.LastTransient || st.FailStreak != 1 || st.Cycle != nil {
		t.Fatalf("%+v", st)
	}
	if notified(f, "failure") != 1 {
		t.Error("not reported")
	}
	// resuming: a transient failure is retried within 15 minutes
	if next := nextRun(a.cfg, st, time.Now(), time.Now()); next.After(st.LastRun.Add(16*time.Minute)) && !st.LastRun.IsZero() {
		t.Errorf("should resume soon: %v", next)
	}
	a.recoverInterrupted() // idempotent
	if state(t, a).FailStreak != 1 || notified(f, "failure") != 1 {
		t.Error("recovering twice must not count twice")
	}
}

func TestTheRestartWeRequestedIsNotAFailure(t *testing.T) {
	a, f, _ := notifyApp(t)
	fakeBoot(t, "boot-2")
	a.record(func(s *State) {
		s.Cycle = &CycleJournal{Start: time.Now().Add(-time.Hour), Step: stepKernel, BootID: "boot-1"}
		s.History = []HistoryEntry{{Start: time.Now().Add(-time.Hour), OK: true, Upgrades: 3}}
	})
	a.recoverInterrupted()
	st := state(t, a)
	if st.Cycle != nil || st.LastError != "" || st.FailStreak != 0 || !st.History[0].OK || notified(f, "failure") != 0 {
		t.Fatalf("a cycle that ended in the reboot it asked for is a success: %+v", st)
	}
}

func TestDiedDuringKernelStepOnTheSameBootIsAFailure(t *testing.T) {
	a, _, _ := notifyApp(t)
	fakeBoot(t, "boot-1")
	start := time.Now().Add(-time.Hour)
	a.record(func(s *State) {
		s.Cycle = &CycleJournal{Start: start, Step: stepKernel, BootID: "boot-1"}
		s.History = []HistoryEntry{{Start: start, OK: true}} // committed before the kernel step
	})
	a.recoverInterrupted()
	if h := state(t, a).History[0]; h.OK || !h.Interrupted {
		t.Errorf("the committed entry must be marked interrupted: %+v", h)
	}
}

func TestNoJournalNoFuss(t *testing.T) {
	a, f, _ := notifyApp(t)
	a.recoverInterrupted()
	if state(t, a).FailStreak != 0 || notified(f, "failure") != 0 {
		t.Error("nothing to recover")
	}
}

func TestDryRunWritesNoJournal(t *testing.T) {
	a, _, _ := notifyApp(t)
	a.cfg.DryRun = true
	a.beginCycle(time.Now())
	if _, err := os.Stat(a.paths.StateFile); err == nil {
		t.Error("dry-run must not write state")
	}
}
