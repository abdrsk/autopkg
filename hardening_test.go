package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// ------------------------------------------------------------ helpers

func notified(f *fakeRunner, event string) int {
	n := 0
	for _, c := range f.calls {
		if c.name == "/opt/notify.sh" && strings.Contains(strings.Join(c.env, " "), "AUTOPKG_EVENT="+event) {
			n++
		}
	}
	return n
}

func notifyApp(t *testing.T) (*App, *fakeRunner, *stubBackend) {
	a, f, sb := stubApp(t)
	a.cfg.Notify.Command = "/opt/notify.sh"
	a.cfg.Notify.On = []string{"failure", "success", "reboot", "pending", "attention"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic") // nothing to restart
	return a, f, sb
}

type stubPF struct {
	*stubBackend
	broken []string
	err    error
}

func (s stubPF) Preflight(context.Context, bool) ([]string, error) { return s.broken, s.err }

type panicBackend struct{ *stubBackend }

func (panicBackend) Refresh(context.Context) ([]string, error) { panic("boom") }

func badPkgErr() error {
	return &CmdError{Cmd: "apt-get dist-upgrade", Err: errors.New("exit status 100"),
		Tail: "Setting up badpkg (2) ...\nErrors were encountered while processing:\n badpkg\nE: Sub-process /usr/bin/dpkg returned an error code (1)\n"}
}

// ------------------------------------------------------------ real command runner

func TestRunnerKeepsOutputTailInErrors(t *testing.T) {
	r := &execRunner{}
	err := r.Run(context.Background(), nil, "/bin/sh", "-c", "echo progress; echo 'E: it broke badly' >&2; exit 3")
	var ce *CmdError
	if !errors.As(err, &ce) || !strings.Contains(ce.Tail, "progress") || !strings.Contains(err.Error(), "E: it broke badly") {
		t.Fatalf("error must carry the explaining output: %v", err)
	}
	if strings.Contains(summarizeOutput(ce.Tail), "progress") {
		t.Error("noise lines should not clutter the summary of the failure")
	}
	if got := outputTail(err); !strings.Contains(got, "progress") {
		t.Errorf("outputTail: %q", got)
	}
}

func TestRunnerNeverBreaksTheChildsPipe(t *testing.T) {
	// our own output going nowhere must not make the package manager die of SIGPIPE
	w := &tailWriter{out: errWriter{}}
	if n, err := w.Write([]byte("hello")); n != 5 || err != nil {
		t.Fatalf("tailWriter must swallow output errors: %d %v", n, err)
	}
	big := strings.Repeat("x", tailMax*2)
	w.Write([]byte(big))
	if len(w.String()) > tailMax {
		t.Error("tail must be bounded")
	}
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestRunnerTimeoutKillsTheWholeGroupAndDoesNotHang(t *testing.T) {
	old := waitDelay
	waitDelay = 300 * time.Millisecond
	defer func() { waitDelay = old }()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := (&execRunner{}).Run(ctx, nil, "/bin/sh", "-c", "sleep 30 & sleep 30")
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("a timed out command must be killed promptly: %v after %v", err, time.Since(start))
	}
}

func TestRunnerDaemonizedGrandchildDoesNotHangWait(t *testing.T) {
	old := waitDelay
	waitDelay = 300 * time.Millisecond
	defer func() { waitDelay = old }()
	start := time.Now()
	// the shell exits at once, but a background process keeps our pipe open (a postinst starting a daemon)
	err := (&execRunner{}).Run(context.Background(), nil, "/bin/sh", "-c", "sleep 20 & echo started")
	if time.Since(start) > 5*time.Second {
		t.Fatalf("Wait hung on an inherited pipe: %v", time.Since(start))
	}
	_ = err
}

func TestSummarizeOutputIsStable(t *testing.T) {
	a := summarizeOutput("Get:1 http://x [1 kB]\nSetting up foo\nE: Failed to fetch http://x/foo.deb  404  Not Found\nE: Unable to fetch some archives\n")
	b := summarizeOutput("Get:1 http://x [9 kB]\nSetting up foo (2)\nE: Failed to fetch http://x/foo.deb  404  Not Found\nE: Unable to fetch some archives\n")
	if a != b || !strings.Contains(a, "404") || strings.Contains(a, "Get:1") {
		t.Errorf("identical failures must produce identical text:\n%q\n%q", a, b)
	}
}

// ------------------------------------------------------------ parsing real-world output

func TestFailedPackageParsing(t *testing.T) {
	// verbatim from a real apt run in a sandbox
	real := "Setting up badpkg (2) ...\r\nbadpkg: postinst blows up\r\ndpkg: error processing package badpkg (--configure):\r\n installed badpkg package post-installation script subprocess returned error exit status 1\r\nSetting up goodpkg (3) ...\r\nErrors were encountered while processing:\r\n badpkg\r\nE: Sub-process /usr/bin/dpkg returned an error code (1)\r\n"
	if got := aptFailedPackages(real); !reflect.DeepEqual(got, []string{"badpkg"}) {
		t.Errorf("%v", got)
	}
	multi := "dpkg: error processing archive /var/cache/apt/archives/x.deb (--unpack):\n trying to overwrite\ndpkg: error processing package foo:amd64 (--configure):\nErrors were encountered while processing:\n /var/cache/apt/archives/x.deb\n foo:amd64\n bar\nE: Sub-process\n"
	if got := aptFailedPackages(multi); !reflect.DeepEqual(got, []string{"bar", "foo"}) {
		t.Errorf("archives are not package names, arch is stripped: %v", got)
	}
	if len(aptFailedPackages("E: Unable to locate package x\n")) != 0 {
		t.Error("no failed packages in an unrelated error")
	}
	dnf := "Error: Transaction test error:\n  file /usr/bin/x from install of foo-2.0-1.el9.x86_64 conflicts with file from package bar-1.0-1.el9.x86_64\nError in POSTIN scriptlet in rpm package nginx\n"
	if got := dnfFailedPackages(dnf); !reflect.DeepEqual(got, []string{"foo", "nginx"}) {
		t.Errorf("dnf: %v", got)
	}
}

func TestKeptBackAndRefreshWarnings(t *testing.T) {
	out := "The following packages have been kept back:\n  libfoo1 python3-bar\nThe following packages will be upgraded:\n  zlib1g\n0 upgraded, 0 newly installed\nInst zlib1g [1] (2 x [amd64])\n"
	p := parseAptPlan(out)
	if !reflect.DeepEqual(p.KeptBack, []string{"libfoo1", "python3-bar"}) || !reflect.DeepEqual(p.UpgradeNames, []string{"zlib1g"}) {
		t.Errorf("%+v", p)
	}
	w := refreshWarnings("Hit:1 http://a\nErr:2 http://b noble InRelease\n  Could not resolve 'b'\nW: Failed to fetch http://b/dists/noble/InRelease  Could not resolve 'b'\nW: Some index files failed to download. They have been ignored, or old ones used instead.\n")
	if len(w) != 3 || !strings.HasPrefix(w[0], "Err:2") {
		t.Errorf("refresh warnings: %v", w)
	}
	if len(refreshWarnings("Hit:1 http://a\nReading package lists...\n")) != 0 {
		t.Error("a clean refresh has no warnings")
	}
}

func TestDnfPlanFormatChangeDoesNotBlockPatching(t *testing.T) {
	p, err := parseDnfPlan("some brand new dnf output format nobody has seen\n")
	if err != nil || p.Known {
		t.Fatalf("unknown format must be an unknown plan, not a failure: %+v %v", p, err)
	}
	if _, err := parseDnfPlan("Error: \n Problem: package foo requires bar, but none of the providers can be installed\n"); err == nil {
		t.Fatal("a real resolution error must still fail")
	}
	if _, err := parseDnfPlan("No match for argument: nosuchpkg\nError: Unable to find a match: nosuchpkg\n"); err == nil {
		t.Fatal("missing package must fail")
	}
}

func TestDnfPendingParsing(t *testing.T) {
	f := &fakeRunner{capture: map[string]string{}, exit: map[string]int{}}
	d := &dnfBackend{f, defaultConfig()}
	k := dnfBin + " -q check-update"
	f.exit[k] = 100
	f.capture[k] = "\nbash.x86_64    5.1.8-9.el9    baseos\nkernel.x86_64  5.14.0-503.el9 baseos\ntzdata.noarch  2024b-1.el9    baseos\n\nObsoleting Packages\nold.x86_64 1 2\n"
	got, err := d.Pending(context.Background(), nil)
	if err != nil || !reflect.DeepEqual(got, []string{"bash", "kernel", "tzdata"}) {
		t.Fatalf("%v %v", got, err)
	}
	f.exit[k] = 0
	if got, err := d.Pending(context.Background(), nil); err != nil || len(got) != 0 {
		t.Fatalf("exit 0 = nothing pending: %v %v", got, err)
	}
	f.exit[k] = 1
	if _, err := d.Pending(context.Background(), nil); err == nil {
		t.Fatal("exit 1 is a failure")
	}
}

// ------------------------------------------------------------ small utilities

func TestSanitizeTextAndDurations(t *testing.T) {
	got := sanitizeText("ok\x00bad\x07bell\xff\nnext")
	if strings.ContainsAny(got, "\x00\x07\xff") || !strings.Contains(got, "\nnext") {
		t.Errorf("%q", got)
	}
	if _, err := parseDuration("999999999d"); err == nil {
		t.Error("a duration that overflows must be rejected")
	}
	if d, err := parseDuration("36500d"); err != nil || d <= 0 {
		t.Errorf("100 years is the limit: %v %v", d, err)
	}
}

// ------------------------------------------------------------ state file

func TestCorruptStateDoesNotStopPatching(t *testing.T) {
	a, _, _ := stubApp(t)
	a.queueTask("install", []string{"htop"})
	if err := os.WriteFile(a.paths.StateFile, []byte(`{"tasks": [ {"id": 1, "act`), 0o600); err != nil { // truncated
		t.Fatal(err)
	}
	st, err := a.paths.loadState()
	if err != nil || st.NextTaskID != 1 || len(st.Tasks) != 0 {
		t.Fatalf("must start clean: %v %+v", err, st)
	}
	files, _ := filepath.Glob(a.paths.StateFile + ".corrupt-*")
	if len(files) != 1 {
		t.Fatalf("the bad file must be kept for inspection: %v", files)
	}
	if _, err := a.queueTask("install", []string{"vim"}); err != nil {
		t.Fatalf("and everything works again: %v", err)
	}
	for i := 0; i < 6; i++ { // only the newest few are kept
		os.WriteFile(fmt.Sprintf("%s.corrupt-%d", a.paths.StateFile, 100+i), nil, 0o600)
	}
	pruneCorrupt(a.paths.StateFile)
	if files, _ := filepath.Glob(a.paths.StateFile + ".corrupt-*"); len(files) != 3 {
		t.Errorf("prune: %v", files)
	}
}

func TestStateWriteIsAtomicAndLeavesNoTempFile(t *testing.T) {
	a, _, _ := stubApp(t)
	a.queueTask("install", []string{"htop"})
	if _, err := os.Stat(a.paths.StateFile + ".tmp"); err == nil {
		t.Error("temp file left behind")
	}
	b, _ := os.ReadFile(a.paths.StateFile)
	if !strings.Contains(string(b), `"htop"`) {
		t.Errorf("state content: %s", b)
	}
	if fi, _ := os.Stat(a.paths.StateFile); fi.Mode().Perm() != 0o600 {
		t.Errorf("state must not be world readable: %v", fi.Mode())
	}
}

// ------------------------------------------------------------ clocks

func TestWrongClockIsRepairedNotObeyed(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	future := now.Add(4 * 365 * 24 * time.Hour)
	st := &State{LastRun: future, LastSuccess: future, LastReboot: future, StaleSince: future, LastFullBoot: future}
	if !sanitizeState(st, now) || !st.LastRun.IsZero() || !st.LastReboot.IsZero() || !st.LastFullBoot.Equal(now) {
		t.Fatalf("%+v", st)
	}
	if sanitizeState(&State{LastRun: now.Add(time.Minute)}, now) {
		t.Error("a minute of skew is normal")
	}
	if sanitizeState(&State{LastRun: future}, time.Date(1970, 1, 1, 0, 0, 5, 0, time.UTC)) {
		t.Error("an unset clock must not be used to 'repair' anything")
	}
	if clockSane(time.Unix(5, 0)) || !clockSane(now) {
		t.Error("clockSane")
	}
	// scheduling: a LastRun recorded in the future must not postpone updates for years
	cfg := defaultConfig()
	s2 := &State{LastRun: future}
	if got := nextRun(cfg, s2, now, now); got.After(now.Add(time.Hour)) {
		t.Errorf("next run %v is years away", got)
	}
}

func TestRestartLoopGuardIgnoresFutureTimestamp(t *testing.T) {
	a, f, _ := stubApp(t)
	a.cfg.Kernel.Strategy = []string{"reboot"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	a.record(func(s *State) { s.LastReboot = time.Now().Add(400 * 24 * time.Hour) })
	if err := a.handleKernel(context.Background(), ""); err != nil || !f.called("systemctl reboot") {
		t.Fatalf("a LastReboot from a wrong clock must not block restarts forever: %v", err)
	}
}

// ------------------------------------------------------------ kernel bookkeeping bugs found in review

func TestFailedRestartLeavesNoRestartModeBehind(t *testing.T) {
	a, f, _ := stubApp(t)
	a.cfg.Kernel.Strategy = []string{"reboot"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	fakeBoot(t, "boot-1")
	f.failOn = "systemctl reboot"
	a.handleKernel(context.Background(), "")
	if st := state(t, a); st.RestartMode != "" || st.RestartBootID != "" {
		t.Fatalf("a restart that never happened must not mislabel the next boot: %+v", st)
	}
}

func TestRestartThatDidNotHappenIsReported(t *testing.T) {
	a, f, _ := notifyApp(t)
	a.cfg.Kernel.Strategy = []string{"reboot"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	fakeBoot(t, "boot-1")
	if err := a.handleKernel(context.Background(), ""); err != nil { // "restart" requested; the boot id stays the same
		t.Fatal(err)
	}
	f.calls = nil
	a.handleKernel(context.Background(), "")
	if notified(f, "failure") != 1 {
		t.Fatalf("the machine did not restart: that must be reported: %v", f.calls)
	}
	if st := state(t, a); st.RebootReason == reasonInProgress {
		t.Errorf("must not keep claiming a restart is in progress: %+v", st)
	}
}

// ------------------------------------------------------------ quarantine

func TestQuarantineIsolatesAFailingPackageAndPatchesTheRest(t *testing.T) {
	a, f, sb := notifyApp(t)
	sb.upgradeFn = func(int) error { return badPkgErr() }
	sb.failed = []string{"badpkg"}
	sb.pending = nil // dpkg already upgraded everything else (verified against real apt)
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatalf("everything else is updated: the cycle must succeed: %v", err)
	}
	st := state(t, a)
	if len(st.Quarantine) != 1 || st.Quarantine[0].Name != "badpkg" || st.Quarantine[0].Failures != 1 || !st.Quarantine[0].RetryAt.After(time.Now().Add(2*24*time.Hour)) {
		t.Fatalf("quarantine: %+v", st.Quarantine)
	}
	if !st.History[0].OK || st.LastError != "" || sb.upgrades != 1 {
		t.Errorf("history/upgrades: %+v upgrades=%d", st.History[0], sb.upgrades)
	}
	if notified(f, "attention") != 1 {
		t.Errorf("the quarantine must be reported once: %d", notified(f, "attention"))
	}
	if !reflect.DeepEqual(a.effectiveHold(), []string{"badpkg"}) {
		t.Errorf("the quarantined package must be held: %v", a.effectiveHold())
	}
}

func TestQuarantineRetriesTheUpgradeWithoutTheBadPackage(t *testing.T) {
	a, _, sb := notifyApp(t)
	sb.upgradeFn = func(n int) error {
		if n == 1 {
			return badPkgErr()
		}
		return nil
	}
	sb.failed = []string{"badpkg"}
	sb.pending = []string{"other"} // not everything else got done
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil || sb.upgrades != 2 {
		t.Fatalf("one retry without the failed package: err=%v upgrades=%d", err, sb.upgrades)
	}
	sb.upgradeFn = func(int) error { return badPkgErr() }
	sb.upgrades = 0
	a.record(func(s *State) { s.Quarantine = nil })
	if err := a.runUpdate(context.Background(), RunOpts{}); err == nil || !strings.Contains(err.Error(), "after isolating") {
		t.Fatalf("if the retry fails too, the cycle fails: %v", err)
	}
}

func TestQuarantineDoesNotHideSystemicFailures(t *testing.T) {
	a, _, sb := notifyApp(t)
	sb.upgradeFn = func(int) error { return badPkgErr() }
	sb.failed = []string{"a1", "a2", "a3", "a4", "a5", "a6"}
	if err := a.runUpdate(context.Background(), RunOpts{}); err == nil || !strings.Contains(err.Error(), "systemic") {
		t.Fatalf("too many failures is not 'one bad package': %v", err)
	}
	if len(state(t, a).Quarantine) != 0 {
		t.Error("nothing may be quarantined in that case")
	}
	sb.failed = nil // failure we cannot attribute to a package
	if err := a.runUpdate(context.Background(), RunOpts{}); err == nil {
		t.Fatal("an unattributable failure stays a failure")
	}
	a.cfg.Safety.Quarantine = false
	sb.failed = []string{"badpkg"}
	if err := a.runUpdate(context.Background(), RunOpts{}); err == nil || len(state(t, a).Quarantine) != 0 {
		t.Fatal("safety.quarantine=false must disable it")
	}
}

func TestQuarantineBackoffExpiryAndRecovery(t *testing.T) {
	if backoff(3*24*time.Hour, 1) != 3*24*time.Hour || backoff(3*24*time.Hour, 2) != 6*24*time.Hour || backoff(3*24*time.Hour, 20) != 30*24*time.Hour {
		t.Error("backoff doubles and is capped at 30 days")
	}
	a, _, sb := notifyApp(t)
	sb.upgradeFn = func(int) error { return badPkgErr() }
	sb.failed = []string{"badpkg"}
	a.runUpdate(context.Background(), RunOpts{})
	// retry time arrives: it is no longer held, so the next upgrade tries it again; it works now
	a.record(func(s *State) { s.Quarantine[0].RetryAt = time.Now().Add(-time.Minute) })
	if len(a.effectiveHold()) != 0 {
		t.Fatal("an expired quarantine must be released for a retry")
	}
	sb.upgradeFn = nil
	sb.upgradeEr = nil
	sb.pending = nil
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatal(err)
	}
	if len(state(t, a).Quarantine) != 0 {
		t.Errorf("a recovered package leaves quarantine: %+v", state(t, a).Quarantine)
	}
	// and if it fails again, the wait doubles
	sb.upgradeFn = func(int) error { return badPkgErr() }
	a.runUpdate(context.Background(), RunOpts{})
	a.record(func(s *State) { s.Quarantine[0].RetryAt = time.Now().Add(-time.Minute) })
	a.runUpdate(context.Background(), RunOpts{})
	if q := state(t, a).Quarantine[0]; q.Failures != 2 || !q.RetryAt.After(time.Now().Add(5*24*time.Hour)) {
		t.Errorf("second failure: %+v", q)
	}
}

func TestQuarantineCommand(t *testing.T) {
	a, _, _ := stubApp(t)
	a.record(func(s *State) { s.Quarantine = []Quarantined{{Name: "badpkg", RetryAt: time.Now().Add(time.Hour)}} })
	if err := a.cmdQuarantine([]string{"release", "nosuch"}); err == nil {
		t.Error("unknown package")
	}
	if err := a.cmdQuarantine([]string{"release", "badpkg"}); err != nil || len(state(t, a).Quarantine) != 0 {
		t.Fatalf("release: %v", err)
	}
}

// ------------------------------------------------------------ packages that won't update

func TestStuckPackagesAreFlaggedOnceAndForgottenWhenFixed(t *testing.T) {
	a, f, sb := notifyApp(t)
	a.cfg.Update.Hold = []string{"pinned"}
	sb.pending = []string{"libstuck", "pinned"}
	a.runUpdate(context.Background(), RunOpts{})
	st := state(t, a)
	if len(st.Stuck) != 1 || st.Stuck[0].Name != "libstuck" || st.Stuck[0].Notified {
		t.Fatalf("held packages are not 'stuck', and one cycle is not yet a problem: %+v", st.Stuck)
	}
	a.record(func(s *State) { s.Stuck[0].FirstSeen = time.Now().Add(-4 * 24 * time.Hour) })
	a.runUpdate(context.Background(), RunOpts{})
	a.runUpdate(context.Background(), RunOpts{})
	if notified(f, "attention") != 1 {
		t.Fatalf("flagged exactly once, got %d", notified(f, "attention"))
	}
	if s := state(t, a).Stuck[0]; s.Cycles < 3 || !s.Notified {
		t.Errorf("%+v", s)
	}
	sb.pending = nil
	a.runUpdate(context.Background(), RunOpts{})
	if len(state(t, a).Stuck) != 0 {
		t.Error("a package that updated is no longer stuck")
	}
	sb.pendingErr = errors.New("simulation failed") // cannot tell: must not invent problems or fail the cycle
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatalf("an unreadable pending list must not fail the cycle: %v", err)
	}
}

// ------------------------------------------------------------ half-configured packages

func TestHalfConfiguredPackageDoesNotFreezeUpdates(t *testing.T) {
	a, f, sb := notifyApp(t)
	a.be = stubPF{sb, []string{"badpkg"}, nil}
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatalf("one broken package must not stop the cycle: %v", err)
	}
	if sb.upgrades != 1 {
		t.Fatal("the upgrade must still run")
	}
	if st := state(t, a); len(st.Broken) != 1 || st.Broken[0].Name != "badpkg" {
		t.Fatalf("it must be flagged: %+v", st.Broken)
	}
	a.runUpdate(context.Background(), RunOpts{})
	if notified(f, "attention") != 1 {
		t.Errorf("reported once, got %d", notified(f, "attention"))
	}
	a.be = stubPF{sb, nil, nil} // fixed by hand
	a.runUpdate(context.Background(), RunOpts{})
	if len(state(t, a).Broken) != 0 {
		t.Error("flag must clear when the package is fixed")
	}
}

func TestBrokenCorePackageStopsTheCycle(t *testing.T) {
	a, _, sb := notifyApp(t)
	a.be = stubPF{sb, []string{"linux-image-6.8.0-51-generic"}, nil}
	err := a.runUpdate(context.Background(), RunOpts{})
	if err == nil || !strings.Contains(err.Error(), "core package") || sb.upgrades != 0 {
		t.Fatalf("upgrading on top of a broken kernel package is unsafe: %v upgrades=%d", err, sb.upgrades)
	}
	a.be = stubPF{sb, []string{"a", "b", "c", "d", "e", "f"}, nil}
	if err := a.runUpdate(context.Background(), RunOpts{}); err == nil {
		t.Fatal("six broken packages is a systemic problem")
	}
}

func TestBrokenUnrelatedPackageDoesNotBlockASecurityRestart(t *testing.T) {
	a, f, sb := notifyApp(t)
	a.cfg.Kernel.Strategy = []string{"reboot"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	a.be = stubPF{sb, []string{"badpkg"}, nil}
	if err := a.handleKernel(context.Background(), ""); err != nil || !f.called("systemctl reboot") {
		t.Fatalf("an unrelated broken package must not stop a security restart: %v", err)
	}
	f.calls = nil
	state := a.paths
	_ = state
	a.record(func(s *State) { s.LastReboot = time.Time{} })
	a.be = stubPF{sb, []string{"initramfs-tools"}, nil}
	a.cfg.Tasks.Protected = append(a.cfg.Tasks.Protected, "initramfs-tools")
	if err := a.handleKernel(context.Background(), ""); err == nil || f.called("systemctl reboot") {
		t.Fatalf("a broken core package must: %v", err)
	}
}

// ------------------------------------------------------------ repositories

func TestRepositoryWarningsAreSurfacedOnce(t *testing.T) {
	a, f, sb := notifyApp(t)
	sb.refreshWarn = []string{"Err:2 http://mirror noble InRelease"}
	a.runUpdate(context.Background(), RunOpts{})
	a.runUpdate(context.Background(), RunOpts{})
	if st := state(t, a); !reflect.DeepEqual(st.RepoWarnings, sb.refreshWarn) {
		t.Fatalf("%+v", st.RepoWarnings)
	}
	if notified(f, "attention") != 1 {
		t.Errorf("once, got %d", notified(f, "attention"))
	}
	sb.refreshWarn = nil
	a.runUpdate(context.Background(), RunOpts{})
	if len(state(t, a).RepoWarnings) != 0 {
		t.Error("warnings clear when the repository works again")
	}
}

// ------------------------------------------------------------ disk space

func TestLowSpaceTriesToFreeSomeFirst(t *testing.T) {
	a, f, _ := stubApp(t)
	a.cfg.Safety.MinFreeVarMB = 1 << 30 // can never be satisfied here
	err := a.preflight(context.Background())
	if err == nil {
		t.Fatal("still too full: must fail")
	}
	cleaned, removed := f.called("clean"), f.called("autoremove")
	var order []string
	for _, c := range f.calls {
		if c.name == "stub" {
			order = append(order, c.args[0])
		}
	}
	if !reflect.DeepEqual(order, []string{"clean", "autoremove"}) {
		t.Fatalf("expected cache clean, then autoremove: %v %v %v", order, cleaned, removed)
	}
	f.calls = nil
	a.cfg.Safety.AutoCleanup = false
	a.preflight(context.Background())
	if len(f.calls) != 0 {
		t.Error("auto_cleanup=false must not touch packages")
	}
}

// ------------------------------------------------------------ simulating changes before making them

func TestGuardChange(t *testing.T) {
	a, _, sb := stubApp(t)
	ctx := context.Background()
	sb.changePlan = Plan{Removals: 1, RemovedNames: []string{"sudo"}}
	if err := a.guardChange(ctx, "install", []string{"foo"}); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Fatalf("an install that drags out sudo: %v", err)
	}
	sb.changePlan = Plan{Removals: 30}
	if err := a.guardChange(ctx, "install", []string{"foo"}); err == nil {
		t.Fatal("too many removals")
	}
	sb.changePlan = Plan{Removals: 2, RemovedNames: []string{"htop", "libhtop"}}
	if err := a.guardChange(ctx, "remove", []string{"htop"}); err != nil {
		t.Fatalf("removing what was asked for (and one dependent) is fine: %v", err)
	}
	sb.changePlan = Plan{Removals: 27, RemovedNames: []string{"htop"}}
	if err := a.guardChange(ctx, "remove", []string{"htop"}); err == nil {
		t.Fatal("26 dependents is too many")
	}
	sb.changeErr = errors.New("E: Unable to locate package nosuch")
	if err := a.guardChange(ctx, "install", []string{"nosuch"}); err == nil {
		t.Fatal("a failed simulation is a refusal")
	}
}

func TestTasksAndImmediateChangesAreGuarded(t *testing.T) {
	a, f, sb := stubApp(t)
	sb.changePlan = Plan{Removals: 1, RemovedNames: []string{"openssh-server"}}
	a.queueTask("install", []string{"some-conflicting-pkg"})
	_, errs := a.runTasks(context.Background())
	if len(errs) != 1 || f.called("install some-conflicting-pkg") {
		t.Fatalf("a task that would remove sshd must not run: %v", errs)
	}
	if err := a.changeNow(context.Background(), "install", []string{"some-conflicting-pkg"}, nowOpts{LockWait: time.Second}); err == nil || f.called("install some-conflicting-pkg") {
		t.Fatalf("nor an immediate install: %v", err)
	}
}

// ------------------------------------------------------------ temporary failures and bugs

func TestTemporaryFailuresRetrySoonAndNotifyLate(t *testing.T) {
	if !isTransient(errors.New("E: Could not get lock /var/lib/dpkg/lock-frontend")) ||
		!isTransient(errors.New("Temporary failure resolving 'archive.ubuntu.com'")) ||
		isTransient(errors.New("E: Unable to correct problems, you have held broken packages")) {
		t.Fatal("classification")
	}
	cfg := defaultConfig()
	now := time.Now()
	st := &State{LastRun: now.Add(-time.Minute), LastError: "x", LastTransient: true}
	if got := nextRun(cfg, st, now, now); got.After(st.LastRun.Add(16 * time.Minute)) {
		t.Errorf("transient failures retry within 15 minutes, got %v", got.Sub(st.LastRun))
	}
	st.LastTransient = false
	if got := nextRun(cfg, st, now, now); !got.Equal(st.LastRun.Add(time.Hour)) {
		t.Errorf("other failures use retry_interval: %v", got.Sub(st.LastRun))
	}

	a, f, sb := notifyApp(t)
	sb.upgradeEr = errors.New("E: Failed to fetch http://mirror/x.deb Temporary failure resolving 'mirror'")
	for i := 1; i <= 4; i++ {
		a.runUpdate(context.Background(), RunOpts{})
		want := map[int]int{1: 0, 2: 0, 3: 1, 4: 1}[i]
		if got := notified(f, "failure"); got != want {
			t.Fatalf("after %d identical temporary failures %d notifications, want %d", i, got, want)
		}
	}
	if st := state(t, a); st.FailStreak != 4 {
		t.Errorf("streak %d", st.FailStreak)
	}
	sb.upgradeEr = errors.New("E: Unable to correct problems")
	a.runUpdate(context.Background(), RunOpts{})
	if notified(f, "failure") != 2 {
		t.Error("a real failure is reported at once")
	}
	sb.upgradeEr = nil
	a.runUpdate(context.Background(), RunOpts{})
	if st := state(t, a); st.FailStreak != 0 || st.LastError != "" || st.LastTransient {
		t.Errorf("success resets: %+v", st)
	}
}

func TestAPanicInACycleIsRecovered(t *testing.T) {
	a, f, sb := notifyApp(t)
	a.be = panicBackend{sb}
	err := a.runUpdate(context.Background(), RunOpts{})
	if err == nil || !strings.Contains(err.Error(), "internal error") {
		t.Fatalf("a panic must become an ordinary failed cycle: %v", err)
	}
	if st := state(t, a); st.LastError == "" || len(st.History) != 1 || st.History[0].OK {
		t.Errorf("it must be recorded: %+v", st)
	}
	if notified(f, "failure") != 1 {
		t.Error("and reported")
	}
}

func TestFailedCycleStreakIsCountedOncePerCycle(t *testing.T) {
	a, _, sb := notifyApp(t)
	sb.reboot = true
	sb.upgradeEr = nil
	a.cfg.Kernel.Strategy = []string{"none"}
	a.cfg.Services.Restart = true
	sb.services = []string{"web.service"}
	f := a.run.(*fakeRunner)
	f.capture[systemctlBin+" is-active -- web.service"] = "active\n"
	f.failOn = "try-restart -- web.service"
	a.runUpdate(context.Background(), RunOpts{}) // fails before AND (maybe) after the kernel step: two commits
	if st := state(t, a); st.FailStreak != 1 {
		t.Fatalf("one failed cycle is one failure, got %d", st.FailStreak)
	}
}

func TestSafelyOnlyCatchesPanics(t *testing.T) {
	a, _, _ := stubApp(t)
	if err := a.safely("x", func() error { return nil }); err != nil {
		t.Error(err)
	}
	want := errors.New("plain")
	if err := a.safely("x", func() error { return want }); err != want {
		t.Error("errors pass through")
	}
}

type seqPF struct {
	*stubBackend
	seq *[][]string
}

func (s seqPF) Preflight(context.Context, bool) ([]string, error) {
	q := *s.seq
	if len(q) == 0 {
		return nil, nil
	}
	*s.seq = q[1:]
	return q[0], nil
}

func TestAlreadyQuarantinedPackageIsNotAStrikeAgain(t *testing.T) {
	a, f, sb := notifyApp(t)
	sb.upgradeFn = func(int) error { return badPkgErr() }
	sb.failed = []string{"badpkg"}
	a.runUpdate(context.Background(), RunOpts{})
	first := state(t, a).Quarantine[0]
	before := notified(f, "attention")
	// next cycle: apt trips over the held, half-installed package again
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatal(err)
	}
	q := state(t, a).Quarantine[0]
	if q.Failures != 1 || !q.RetryAt.Equal(first.RetryAt) {
		t.Errorf("no new strike for a package that is already held: %+v", q)
	}
	if notified(f, "attention") != before {
		t.Error("and no second alarm")
	}
}

func TestBrokenFlagClearsWhenTheUpgradeFixesThePackage(t *testing.T) {
	a, _, sb := notifyApp(t)
	seq := [][]string{{"badpkg"}, nil} // broken at preflight, fine when checked again after the upgrade
	a.be = seqPF{sb, &seq}
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatal(err)
	}
	if len(state(t, a).Broken) != 0 {
		t.Errorf("fixed by this very cycle, must not stay flagged: %+v", state(t, a).Broken)
	}
}
