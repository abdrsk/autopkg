package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func init() { postRebootWait = 0 }

// ------------------------------------------------------------ fakes

type call struct {
	name string
	args []string
	env  []string
}

type fakeRunner struct {
	calls   []call
	failOn  string              // substring of "name args" that makes Run fail
	capture map[string]string   // "name args" -> stdout
	exit    map[string]int      // "name args" -> exit code
	seq     map[string][]string // consumed one by one before falling back to capture
	tail    string              // what LastTail returns (output of the "last command")
	runOut  map[string]string   // "name args" substring -> output attached to a failing Run
}

func (f *fakeRunner) LastTail() string { return f.tail }

func (f *fakeRunner) Run(_ context.Context, env []string, name string, args ...string) error {
	f.calls = append(f.calls, call{name, args, env})
	line := name + " " + strings.Join(args, " ")
	if f.failOn != "" && strings.Contains(line, f.failOn) {
		out := ""
		for k, v := range f.runOut {
			if strings.Contains(line, k) {
				out = v
			}
		}
		return &CmdError{Cmd: line, Err: errors.New("simulated failure"), Tail: out}
	}
	return nil
}

func (f *fakeRunner) Capture(_ context.Context, name string, args ...string) (string, int, error) {
	k := name + " " + strings.Join(args, " ")
	if q := f.seq[k]; len(q) > 0 {
		f.seq[k] = q[1:]
		return q[0], f.exit[k], nil
	}
	return f.capture[k], f.exit[k], nil
}

func (f *fakeRunner) called(needle string) bool {
	for _, c := range f.calls {
		if strings.Contains(c.name+" "+strings.Join(c.args, " "), needle) {
			return true
		}
	}
	return false
}

// stubBackend lets cycle tests run without apt or dnf.
type stubBackend struct {
	r         *fakeRunner
	plan      Plan
	planErr   error
	upgradeEr error
	reboot    bool
	services  []string
	repoLP    func() (bool, error) // nil = backend has no repo live patching

	refreshWarn []string
	failed      []string // what FailedPackages reports
	pending     []string // what Pending reports
	pendingErr  error
	changePlan  Plan // what PlanChange reports
	changeErr   error
	upgradeFn   func(n int) error // overrides upgradeEr: called with the 1-based call count
	upgrades    int
	snapshots   []map[string][]string // returned by Installed, one per call; then the last one repeats
	snapCalls   int
}

func (s *stubBackend) Installed(context.Context) (map[string][]string, error) {
	i := s.snapCalls
	s.snapCalls++
	if len(s.snapshots) == 0 {
		return map[string][]string{}, nil
	}
	if i >= len(s.snapshots) {
		i = len(s.snapshots) - 1
	}
	return s.snapshots[i], nil
}

func (s *stubBackend) PlanChange(context.Context, string, []string) (Plan, error) {
	if s.changeErr != nil {
		return Plan{}, s.changeErr
	}
	p := s.changePlan
	p.Known = true
	return p, nil
}
func (s *stubBackend) Pending(context.Context, []string) ([]string, error) {
	return s.pending, s.pendingErr
}
func (s *stubBackend) FailedPackages(error) []string { return s.failed }

func (s *stubBackend) log(x string) {
	s.r.calls = append(s.r.calls, call{name: "stub", args: []string{x}})
}
func (s *stubBackend) Name() string { return "stub" }
func (s *stubBackend) Refresh(context.Context) ([]string, error) {
	s.log("refresh")
	return s.refreshWarn, nil
}
func (s *stubBackend) Plan(context.Context, []string) (Plan, error) { return s.plan, s.planErr }
func (s *stubBackend) Install(_ context.Context, p []string) error {
	s.log("install " + strings.Join(p, " "))
	return nil
}
func (s *stubBackend) Remove(_ context.Context, p []string) error {
	s.log("remove " + strings.Join(p, " "))
	return nil
}
func (s *stubBackend) Purge(_ context.Context, p []string) error {
	s.log("purge " + strings.Join(p, " "))
	return nil
}
func (s *stubBackend) Autoremove(context.Context) error                    { s.log("autoremove"); return nil }
func (s *stubBackend) CleanCache(context.Context) error                    { s.log("clean"); return nil }
func (s *stubBackend) RebootRequired(context.Context) (bool, error)        { return s.reboot, nil }
func (s *stubBackend) ServicesToRestart(context.Context) ([]string, error) { return s.services, nil }
func (s *stubBackend) Upgrade(context.Context, []string) error {
	s.log("upgrade")
	s.upgrades++
	if s.upgradeFn != nil {
		return s.upgradeFn(s.upgrades)
	}
	return s.upgradeEr
}

type stubWithLP struct{ *stubBackend }

func (s stubWithLP) RepoLivepatch(context.Context, string) (bool, error) { return s.repoLP() }

func newTestApp(t *testing.T, f *fakeRunner) *App {
	dir := t.TempDir()
	cfg := defaultConfig()
	cfg.Safety.MinFreeVarMB, cfg.Safety.MinFreeBootMB = 0, 0
	cfg.Services.VerifyTimeout = time.Millisecond
	cfg.Health.Interval = time.Millisecond
	cfg.Kernel.RebootDelay = 0
	return &App{
		cfg: cfg,
		paths: Paths{StateDir: dir, StateFile: filepath.Join(dir, "state.json"), StateLock: filepath.Join(dir, "state.lock"),
			RunLock: filepath.Join(dir, "run.lock"), Boot: filepath.Join(dir, "boot"), VarDir: dir},
		run: f,
		be:  &aptBackend{f, cfg},
	}
}

func stubApp(t *testing.T) (*App, *fakeRunner, *stubBackend) {
	f := &fakeRunner{capture: map[string]string{}, exit: map[string]int{}}
	a := newTestApp(t, f)
	sb := &stubBackend{r: f, plan: Plan{Known: true, Upgrades: 3}}
	a.be = sb
	return a, f, sb
}

func kernelFiles(t *testing.T, a *App, running string, vers ...string) {
	os.MkdirAll(a.paths.Boot, 0o755)
	for _, v := range vers {
		os.WriteFile(filepath.Join(a.paths.Boot, "vmlinuz-"+v), []byte("k"), 0o600)
		os.WriteFile(filepath.Join(a.paths.Boot, "initrd.img-"+v), []byte("i"), 0o600)
	}
	old := kernelRelease
	kernelRelease = func() string { return running }
	t.Cleanup(func() { kernelRelease = old })
}

func state(t *testing.T, a *App) *State {
	st, err := a.paths.loadState()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// ------------------------------------------------------------ parsing & config

func TestTOML(t *testing.T) {
	doc, err := parseTOML(`
# comment
[update]
interval = "24h"   # trailing
hold = [
  "a",   # first
  'b',
]
autoremove = true
[kernel.livepatch]
x = "has # hash"
`)
	if err != nil {
		t.Fatal(err)
	}
	u := doc["update"].(map[string]any)
	if u["interval"] != "24h" || u["autoremove"] != true || !reflect.DeepEqual(u["hold"], []any{"a", "b"}) {
		t.Fatalf("bad doc: %#v", doc)
	}
	if doc["kernel"].(map[string]any)["livepatch"].(map[string]any)["x"] != "has # hash" {
		t.Fatal("hash inside string mishandled")
	}
	for _, bad := range []string{"[[arr]]", "a = ", "a = 1.5", "a = 1\na = 2", "[x\n"} {
		if _, err := parseTOML(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "c.toml")
		os.WriteFile(p, []byte(s), 0o600)
		return p
	}
	cfg, err := loadConfig(write(`
[update]
interval = "7d"
run_at = "03:30"
jitter = "30m"
days = ["tue", "Thu"]
window = "01:00-05:00"
hold = ["linux-image-generic"]
[kernel]
strategy = ["livepatch", "reboot"]
reboot_window = "02:00-05:00"
[kernel.livepatch]
sources = ["repo", "command"]
command = "/usr/local/bin/elivepatch-client --apply"
max_age = "30d"
[hooks]
pre_update = "/usr/local/sbin/snapshot.sh create"
[health]
services = ["nginx"]
commands = ["/usr/bin/curl -fsS http://localhost/"]
[notify]
on = ["failure", "success"]
webhook_url = "https://example.org/hook"
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Update.Interval != 7*24*time.Hour || cfg.Update.Jitter != 30*time.Minute ||
		!reflect.DeepEqual(cfg.Kernel.Livepatch.Sources, []string{"repo", "command"}) ||
		cfg.Kernel.Livepatch.MaxAge != 30*24*time.Hour || cfg.Hooks.PreUpdate == "" {
		t.Fatalf("bad cfg %+v", cfg)
	}
	if !cfg.Services.Restart || cfg.Tasks.MaxAttempts != 3 || cfg.Safety.MaxRemovals != 25 {
		t.Fatal("defaults lost")
	}
	legacy, err := loadConfig(write("[kernel]\nlivepatch_command = \"/usr/bin/kcarectl --update\"\n"))
	if err != nil || legacy.Kernel.Livepatch.Command == "" || legacy.Kernel.Livepatch.Sources[0] != "command" {
		t.Fatalf("legacy key: %v %+v", err, legacy.Kernel.Livepatch)
	}
	for name, body := range map[string]string{
		"unknown key":           "[update]\nintervl = \"1h\"\n",
		"unknown table":         "[nope]\n",
		"bad duration":          "[update]\ninterval = \"soon\"\n",
		"too short":             "[update]\ninterval = \"1m\"\n",
		"bad strategy":          "[kernel]\nstrategy = [\"magic\"]\n",
		"bad window":            "[kernel]\nreboot_window = \"3am\"\n",
		"run_at <24h":           "[update]\ninterval = \"6h\"\nrun_at = \"03:00\"\n",
		"jitter >= interval":    "[update]\ninterval = \"1h\"\njitter = \"2h\"\n",
		"bad hold name":         "[update]\nhold = [\"--evil\"]\n",
		"wrong type":            "[update]\nautoremove = \"yes\"\n",
		"bad day":               "[update]\ndays = [\"someday\"]\n",
		"relative hook":         "[hooks]\npre_update = \"snapshot.sh\"\n",
		"command src no cmd":    "[kernel.livepatch]\nsources = [\"command\"]\n",
		"bad lp source":         "[kernel.livepatch]\nsources = [\"magic\"]\n",
		"bad notify event":      "[notify]\non = [\"boom\"]\n",
		"bad webhook":           "[notify]\nwebhook_url = \"ftp://x\"\n",
		"negative limit":        "[safety]\nmax_removals = -1\n",
		"bad health command":    "[health]\ncommands = [\"curl localhost\"]\n",
		"bad health unit":       "[health]\nservices = [\"-x\"]\n",
		"bad log level":         "[general]\nlog_level = \"loud\"\n",
		"unknown livepatch key": "[kernel.livepatch]\nfoo = 1\n",
	} {
		if _, err := loadConfig(write(body)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := loadConfig(filepath.Join(dir, "missing.toml")); err != nil {
		t.Errorf("missing file should yield defaults: %v", err)
	}
}

func TestWindowDaysDuration(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 1, 1, h, m, 0, 0, time.Local) } // a Thursday
	for _, c := range []struct {
		w    string
		t    time.Time
		want bool
	}{
		{"", at(12, 0), true}, {"03:00-05:00", at(4, 0), true}, {"03:00-05:00", at(5, 0), false},
		{"22:00-02:00", at(23, 30), true}, {"22:00-02:00", at(1, 0), true}, {"22:00-02:00", at(12, 0), false},
	} {
		if got, err := inWindow(c.w, c.t); err != nil || got != c.want {
			t.Errorf("inWindow(%q,%v)=%v,%v", c.w, c.t.Format("15:04"), got, err)
		}
	}
	if !dayAllowed(nil, at(1, 0)) || !dayAllowed([]string{"THU"}, at(1, 0)) || dayAllowed([]string{"mon", "tue"}, at(1, 0)) {
		t.Error("dayAllowed")
	}
	cfg := defaultConfig()
	cfg.Update.Days, cfg.Update.Window = []string{"thu"}, "03:00-05:00"
	if !updateAllowed(cfg, at(4, 0)) || updateAllowed(cfg, at(6, 0)) {
		t.Error("updateAllowed window")
	}
	cfg.Update.Days = []string{"fri"}
	if updateAllowed(cfg, at(4, 0)) {
		t.Error("updateAllowed day")
	}
	for in, want := range map[string]time.Duration{"90m": 90 * time.Minute, "2d": 48 * time.Hour, "1w": 168 * time.Hour} {
		if d, err := parseDuration(in); err != nil || d != want {
			t.Errorf("parseDuration(%q)=%v,%v", in, d, err)
		}
	}
}

func TestPackageNames(t *testing.T) {
	for _, ok := range []string{"nginx", "libstdc++6", "python3.11", "foo:amd64", "a-b_c"} {
		if validPackages([]string{ok}) != nil {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "-y", "--force", "a b", "a;b", "$(x)", "../x", "a*"} {
		if validPackages([]string{bad}) == nil {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

func TestExtractDryRun(t *testing.T) {
	got, dry := extractDryRun([]string{"-config", "x", "update", "-dry-run", "-force"})
	if !dry || !reflect.DeepEqual(got, []string{"-config", "x", "update", "-force"}) {
		t.Errorf("%v %v", got, dry)
	}
	got, dry = extractDryRun([]string{"raw", "apt-get", "--dry-run", "install", "x"})
	if dry || len(got) != 5 {
		t.Errorf("raw args must pass through untouched: %v %v", got, dry)
	}
}

// ------------------------------------------------------------ kernel logic

func TestKernelVersions(t *testing.T) {
	if versionCompare("6.8.0-51-generic", "6.8.0-49-generic") <= 0 || versionCompare("6.8.0-9-generic", "6.8.0-10-generic") >= 0 {
		t.Error("ordering")
	}
	if versionCompare("5.14.0-427.13.1.el9_4.x86_64", "5.14.0-362.8.1.el9_3.x86_64") <= 0 {
		t.Error("rhel ordering")
	}
	if versionCompare("6.8.0-49-generic", "6.8.0-49-generic") != 0 {
		t.Error("equal")
	}
	boot := t.TempDir()
	for _, f := range []string{"vmlinuz-6.8.0-49-generic", "vmlinuz-6.8.0-51-generic", "vmlinuz-6.9.0-1-azure", "vmlinuz-0-rescue-abc"} {
		os.WriteFile(filepath.Join(boot, f), nil, 0o600)
	}
	if got := newestKernel(boot, "6.8.0-49-generic"); got != "6.8.0-51-generic" {
		t.Errorf("newest = %q (must ignore other flavors and rescue)", got)
	}
}

func TestKpatchNaming(t *testing.T) {
	for in, want := range map[string]string{
		"5.14.0-427.13.1.el9_4.x86_64": "kpatch-patch-5_14_0-427_13_1",
		"4.18.0-305.7.1.el8_4.x86_64":  "kpatch-patch-4_18_0-305_7_1",
		"5.14.0-70.13.1.el9_0.aarch64": "kpatch-patch-5_14_0-70_13_1",
	} {
		if got, err := kpatchPackageName(in); err != nil || got != want {
			t.Errorf("kpatchPackageName(%q)=%q,%v want %q", in, got, err, want)
		}
	}
	if _, err := kpatchPackageName("garbage"); err == nil {
		t.Error("garbage accepted")
	}
	list := "Loaded patch modules:\nkpatch_5_14_0_427_13_1_1_1 [enabled]\n\nInstalled patch modules:\nkpatch_x (5.14)\n"
	if !kpatchLoaded(list) || kpatchLoaded("Loaded patch modules:\n\nInstalled patch modules:\nkpatch_x [enabled]\n") {
		t.Error("kpatchLoaded")
	}
}

func TestPlanParsing(t *testing.T) {
	apt := "Inst libc6 [2.39-0ubuntu8.2] (2.39-0ubuntu8.3 Ubuntu:24.04/noble-updates [amd64])\nInst linux-image-6.8.0-51-generic (6.8.0-51.52 Ubuntu:24.04/noble-security [amd64])\nRemv oldpkg [1.0]\nConf libc6\n"
	if p := parseAptPlan(apt); p.Upgrades != 1 || p.Installs != 1 || p.Removals != 1 {
		t.Errorf("apt plan %+v", p)
	}
	dnf4 := "Dependencies resolved.\n==========\nTransaction Summary\n==========\nInstall   2 Packages\nUpgrade  10 Packages\nRemove    1 Package\n\nOperation aborted.\n"
	if p, err := parseDnfPlan(dnf4); err != nil || p.Upgrades != 10 || p.Installs != 2 || p.Removals != 1 {
		t.Errorf("dnf4 plan %+v %v", p, err)
	}
	dnf5 := "Transaction Summary:\n Installing:         1 package\n Upgrading:          4 packages\n Removing:           0 packages\n"
	if p, err := parseDnfPlan(dnf5); err != nil || p.Upgrades != 4 || p.Installs != 1 {
		t.Errorf("dnf5 plan %+v %v", p, err)
	}
	if p, err := parseDnfPlan("Last metadata expiration check...\nNothing to do.\nComplete!\n"); err != nil || p.Upgrades != 0 || !p.Known {
		t.Errorf("nothing to do: %+v %v", p, err)
	}
	if _, err := parseDnfPlan("Error: Problem: conflicting requests\n"); err == nil {
		t.Error("dnf error output must not parse as an empty plan")
	}
}

func TestParseServiceLists(t *testing.T) {
	out := "NEEDRESTART-VER: 3.6\nNEEDRESTART-SVC: ssh.service\nNEEDRESTART-SVC: cron.service\nNEEDRESTART-SESS: x\n"
	if got := parseNeedrestart(out); !reflect.DeepEqual(got, []string{"ssh.service", "cron.service"}) {
		t.Errorf("needrestart: %v", got)
	}
	for in, want := range map[string]string{"sshd": "sshd.service", "sshd.service": "sshd.service",
		"Updating Subscription Management repositories.": "", "x.timer": "", "": "", "-rf": "", "--now": ""} {
		if got := normalizeUnit(in); got != want {
			t.Errorf("normalizeUnit(%q)=%q want %q", in, got, want)
		}
	}
	bl := defaultConfig().Services.Blacklist
	for _, u := range []string{"dbus.service", "systemd-logind.service", "getty@tty1.service"} {
		if !matchAny(bl, u) {
			t.Errorf("%s should be blacklisted by default", u)
		}
	}
	if matchAny(bl, "nginx.service") {
		t.Error("nginx should not be blacklisted")
	}
}

// ------------------------------------------------------------ shim

func TestShim(t *testing.T) {
	for _, c := range []struct {
		tool, args string
		ro         bool
	}{
		{"apt", "", true}, {"apt", "search nginx", true}, {"apt", "-o Foo=bar list --installed", true},
		{"apt", "install nginx", false}, {"apt-get", "-y upgrade", false}, {"apt-get", "-s install nginx", true},
		{"apt", "update", false}, {"apt", "frobnicate", false}, {"apt", "full-upgrade", false},
		{"dnf", "info nginx", true}, {"dnf", "-c /etc/dnf/x.conf install nginx", false},
		{"dnf", "history list", true}, {"dnf", "history undo 5", false}, {"dnf", "history", false},
		{"dnf", "module info nodejs", true}, {"dnf", "module enable nodejs", false},
		{"dnf", "upgrade", false}, {"dnf", "autoremove", false}, {"yum", "makecache", false},
	} {
		if got := parseShimArgs(strings.Fields(c.args)).readonly(c.tool); got != c.ro {
			t.Errorf("%s %q readonly=%v want %v", c.tool, c.args, got, c.ro)
		}
	}
	call := parseShimArgs(strings.Fields("-y install nginx curl"))
	if call.sub != "install" || !reflect.DeepEqual(call.rest, []string{"nginx", "curl"}) {
		t.Errorf("bad parse %+v", call)
	}
}

// ------------------------------------------------------------ scheduling

func TestNextRun(t *testing.T) {
	cfg := defaultConfig()
	started := time.Date(2026, 1, 1, 10, 0, 0, 0, time.Local)
	st := &State{}
	if got := nextRun(cfg, st, started, started); !got.Equal(started.Add(2 * time.Minute)) {
		t.Errorf("first run grace: %v", got)
	}
	st.LastRun = time.Date(2026, 1, 1, 3, 0, 5, 0, time.Local)
	if got := nextRun(cfg, st, started, started); !got.Equal(st.LastRun.Add(24 * time.Hour)) {
		t.Errorf("interval: %v", got)
	}
	st.JitterNS = int64(10 * time.Minute)
	if got := nextRun(cfg, st, started, started); !got.Equal(st.LastRun.Add(24*time.Hour + 10*time.Minute)) {
		t.Errorf("jitter: %v", got)
	}
	st.JitterNS = 0
	st.LastError = "boom"
	if got := nextRun(cfg, st, started, started); !got.Equal(st.LastRun.Add(time.Hour)) {
		t.Errorf("retry: %v", got)
	}
	st.LastError = ""
	cfg.Update.RunAt = "03:00"
	if got, want := nextRun(cfg, st, started, started), time.Date(2026, 1, 2, 3, 0, 0, 0, time.Local); !got.Equal(want) {
		t.Errorf("anchored: %v want %v", got, want)
	}
	cfg.Update.Interval = 7 * 24 * time.Hour
	if got, want := nextRun(cfg, st, started, started), time.Date(2026, 1, 8, 3, 0, 0, 0, time.Local); !got.Equal(want) {
		t.Errorf("anchored weekly: %v want %v", got, want)
	}
}

func TestJitterBounded(t *testing.T) {
	a := newTestApp(t, &fakeRunner{})
	a.cfg.Update.Jitter = time.Hour
	for i := 0; i < 200; i++ {
		if j := a.newJitter(); j < 0 || j >= int64(time.Hour) {
			t.Fatalf("jitter out of range: %d", j)
		}
	}
	a.cfg.Update.Jitter = 0
	if a.newJitter() != 0 {
		t.Fatal("zero jitter")
	}
}

// ------------------------------------------------------------ backends

func TestBackendsBuildSafeCommands(t *testing.T) {
	f := &fakeRunner{}
	cfg := defaultConfig()
	a := &aptBackend{f, cfg}
	a.Install(context.Background(), []string{"nginx"})
	last := f.calls[len(f.calls)-1]
	joined := strings.Join(last.args, " ")
	if last.name != aptGetBin || !strings.HasSuffix(joined, "install nginx") || !strings.Contains(joined, "confold") {
		t.Errorf("apt install: %s %s", last.name, joined)
	}
	a.Upgrade(context.Background(), nil)
	if !strings.Contains(strings.Join(f.calls[len(f.calls)-1].args, " "), "dist-upgrade") {
		t.Error("apt must dist-upgrade so new kernel packages are installed")
	}
	a.Purge(context.Background(), []string{"x"})
	if !strings.Contains(strings.Join(f.calls[len(f.calls)-1].args, " "), "purge x") {
		t.Error("purge")
	}
	d := &dnfBackend{f, cfg}
	d.Upgrade(context.Background(), []string{"kernel-rt", "foo"})
	last = f.calls[len(f.calls)-1]
	if last.name != dnfBin || !strings.Contains(strings.Join(last.args, " "), "--exclude=kernel-rt,foo") {
		t.Errorf("dnf exclude: %v", last)
	}
	cfg.Update.SecurityOnly = true
	d.Upgrade(context.Background(), nil)
	if !strings.Contains(strings.Join(f.calls[len(f.calls)-1].args, " "), "--security") {
		t.Error("dnf security_only")
	}
}

func TestAptHoldsTolerateMissingPackage(t *testing.T) {
	f := &fakeRunner{failOn: "apt-mark hold ghost", exit: map[string]int{dpkgBin + " -s ghost": 1}}
	a := &aptBackend{f, defaultConfig()}
	if err := a.SetHolds(context.Background(), []string{"ghost"}, nil); err != nil {
		t.Errorf("holding a package that is not installed must not fail the cycle: %v", err)
	}
	f2 := &fakeRunner{failOn: "apt-mark hold real"} // dpkg -s exits 0: installed
	if err := (&aptBackend{f2, defaultConfig()}).SetHolds(context.Background(), []string{"real"}, nil); err == nil {
		t.Error("failing to hold an installed package must be an error")
	}
}

// Real `dpkg --audit` output, captured in a sandbox with a package whose postinst fails.
const auditSample = "The following packages are only half configured, probably due to problems\nconfiguring them the first time.  The configuration should be retried using\ndpkg --configure <package> or the configure menu option in dselect:\n badpkg               test pkg\n\n"

func TestAptPreflightToleratesABrokenPackage(t *testing.T) {
	f := &fakeRunner{capture: map[string]string{}}
	a := &aptBackend{f, defaultConfig()}
	if broken, err := a.Preflight(context.Background(), true); err != nil || len(broken) != 0 {
		t.Fatalf("clean system: %v %v", broken, err)
	}
	f.capture[dpkgBin+" --audit"] = auditSample
	broken, err := a.Preflight(context.Background(), false)
	if err != nil || !reflect.DeepEqual(broken, []string{"badpkg"}) || f.called("--configure") {
		t.Fatalf("no repair requested: %v %v %v", broken, err, f.calls)
	}
	// repair is attempted, FAILS (the postinst still blows up), and that is not an error
	f.failOn = "dpkg --configure -a"
	broken, err = a.Preflight(context.Background(), true)
	if err != nil || !reflect.DeepEqual(broken, []string{"badpkg"}) || !f.called("dpkg --configure -a") {
		t.Fatalf("a failed repair must report the broken package, not fail: %v %v", broken, err)
	}
}

func TestParseAudit(t *testing.T) {
	two := auditSample + "The following packages are in a mess because of unconfigured prerequisites:\n foo:amd64   bar thing\n"
	if got := parseAudit(two); !reflect.DeepEqual(got, []string{"badpkg", "foo"}) {
		t.Errorf("%v", got)
	}
	if len(parseAudit("")) != 0 {
		t.Error("empty audit")
	}
}

func TestRepoLivepatchDnf(t *testing.T) {
	f := &fakeRunner{capture: map[string]string{}, exit: map[string]int{}}
	d := &dnfBackend{f, defaultConfig()}
	rel := "5.14.0-427.13.1.el9_4.x86_64"
	q := dnfBin + " -q repoquery kpatch-patch-5_14_0-427_13_1"

	if ok, err := d.RepoLivepatch(context.Background(), rel); ok || err == nil {
		t.Fatalf("no package in repos must fail: %v %v", ok, err)
	}
	f.capture[q] = "kpatch-patch-5_14_0-427_13_1-0:1-3.el9_4.x86_64\n"
	if ok, err := d.RepoLivepatch(context.Background(), rel); ok || err == nil {
		t.Fatalf("installed but not loaded must fail: %v %v", ok, err)
	}
	if !f.called("install kpatch kpatch-patch-5_14_0-427_13_1") || !f.called("enable --now kpatch.service") {
		t.Errorf("expected install + enable, got %v", f.calls)
	}
	f.capture[kpatchBin+" list"] = "Loaded patch modules:\nkpatch_5_14_0_427_13_1_1_3 [enabled]\n"
	if ok, err := d.RepoLivepatch(context.Background(), rel); !ok || err != nil {
		t.Fatalf("loaded patch must succeed: %v %v", ok, err)
	}
}

// ------------------------------------------------------------ tasks & policy

func TestTaskLifecycle(t *testing.T) {
	a, f, _ := stubApp(t)
	if _, err := a.queueTask("install", []string{"--bad"}); err == nil {
		t.Fatal("invalid name accepted")
	}
	if _, err := a.queueTask("explode", []string{"x"}); err == nil {
		t.Fatal("unknown action accepted")
	}
	id1, _ := a.queueTask("install", []string{"htop"})
	id2, _ := a.queueTask("remove", []string{"telnet"})
	if id1 != 1 || id2 != 2 {
		t.Fatalf("ids %d %d", id1, id2)
	}
	n, errs := a.runTasks(context.Background())
	if n != 2 || len(errs) != 0 || len(state(t, a).Tasks) != 0 {
		t.Fatalf("run: %d %v %+v", n, errs, state(t, a).Tasks)
	}
	if !f.called("install htop") || !f.called("remove telnet") {
		t.Error("tasks not executed in order")
	}
}

type failingBackend struct{ *stubBackend }

func (failingBackend) Remove(context.Context, []string) error { return errors.New("boom") }

func TestFailingTaskIsParked(t *testing.T) {
	a, f, sb := stubApp(t)
	a.be = failingBackend{sb}
	a.queueTask("remove", []string{"telnet"})
	for i := 0; i < 3; i++ {
		if _, errs := a.runTasks(context.Background()); len(errs) != 1 {
			t.Fatalf("round %d errs=%v", i, errs)
		}
	}
	if st := state(t, a); !st.Tasks[0].Failed || st.Tasks[0].Attempts != 3 {
		t.Fatalf("%+v", st.Tasks)
	}
	n := len(f.calls)
	a.runTasks(context.Background())
	if len(f.calls) != n {
		t.Error("failed tasks must not be retried automatically")
	}
}

func TestTaskPolicy(t *testing.T) {
	a, _, _ := stubApp(t)
	for _, p := range []string{"sudo", "openssh-server", "linux-image-6.8.0-49-generic", "systemd-resolved"} {
		if _, err := a.queueTask("remove", []string{p}); err == nil {
			t.Errorf("removing protected %q must be refused", p)
		}
		if _, err := a.queueTask("purge", []string{p}); err == nil {
			t.Errorf("purging protected %q must be refused", p)
		}
	}
	if _, err := a.queueTask("install", []string{"sudo"}); err != nil {
		t.Errorf("installing is fine: %v", err)
	}
	a.cfg.Tasks.Deny = []string{"telnet*"}
	if _, err := a.queueTask("install", []string{"telnetd"}); err == nil {
		t.Error("deny list ignored")
	}
	a.cfg.Tasks.Allow = []string{"htop", "nginx*"}
	if _, err := a.queueTask("install", []string{"vim"}); err == nil {
		t.Error("allow list ignored")
	}
	if _, err := a.queueTask("install", []string{"nginx-extras"}); err != nil {
		t.Errorf("allowed by glob: %v", err)
	}
	// A task queued before the policy tightened is re-checked and parked when it runs.
	a.cfg.Tasks.Allow = nil
	a.queueTask("install", []string{"htop"})
	a.cfg.Tasks.Deny = []string{"htop"}
	_, errs := a.runTasks(context.Background())
	if len(errs) == 0 {
		t.Fatal("policy not re-checked at run time")
	}
	for _, tk := range state(t, a).Tasks {
		if tk.ID == 2 && !tk.Failed {
			t.Error("policy violation should be parked immediately")
		}
	}
}

// ------------------------------------------------------------ the update cycle

func TestDryRunTouchesNothing(t *testing.T) {
	a, _, _ := stubApp(t)
	a.cfg.DryRun = true
	a.record(func(s *State) { s.LastRun = time.Now() })
	if _, err := os.Stat(a.paths.StateFile); err == nil {
		t.Error("dry-run wrote state")
	}
}

func TestCycleHappyPath(t *testing.T) {
	a, f, sb := stubApp(t)
	sb.snapshots = []map[string][]string{
		{"a": {"1"}, "b": {"1"}, "c": {"1"}},
		{"a": {"2"}, "b": {"2"}, "c": {"2"}},
	}
	a.cfg.Update.Autoremove = true
	a.cfg.Update.CleanCache = true
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic")
	a.queueTask("install", []string{"htop"})
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, c := range f.calls {
		if c.name == "stub" {
			order = append(order, c.args[0])
		}
	}
	if !reflect.DeepEqual(order, []string{"refresh", "install htop", "upgrade", "autoremove", "clean"}) {
		t.Errorf("order: %v", order)
	}
	st := state(t, a)
	if st.LastError != "" || st.LastSuccess.IsZero() || len(st.History) != 1 || !st.History[0].OK || st.History[0].Upgrades != 3 || st.History[0].Tasks != 1 || len(st.History[0].Changes) != 3 {
		t.Errorf("state %+v", st)
	}
}

func TestFailedUpgradeStopsEverythingAfter(t *testing.T) {
	a, f, sb := stubApp(t)
	sb.upgradeEr = errors.New("dpkg exploded")
	sb.services = []string{"nginx.service"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	if err := a.runUpdate(context.Background(), RunOpts{}); err == nil {
		t.Fatal("expected error")
	}
	if f.called("systemctl") {
		t.Error("must not restart services or reboot after a failed upgrade")
	}
	if st := state(t, a); st.LastError == "" || !st.LastSuccess.IsZero() || st.History[0].OK {
		t.Errorf("state: %+v", st)
	}
}

func TestSafetyLimits(t *testing.T) {
	a, f, sb := stubApp(t)
	sb.plan = Plan{Known: true, Upgrades: 5, Removals: 40}
	err := a.runUpdate(context.Background(), RunOpts{})
	if err == nil || !strings.Contains(err.Error(), "max_removals") {
		t.Fatalf("expected max_removals refusal, got %v", err)
	}
	for _, c := range f.calls {
		if c.name == "stub" && c.args[0] == "upgrade" {
			t.Fatal("upgrade ran despite the limit")
		}
	}
	f.calls = nil
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic")
	if err := a.runUpdate(context.Background(), RunOpts{Force: true}); err != nil {
		t.Fatalf("-force should override: %v", err)
	}
	sb.plan = Plan{Known: true, Upgrades: 500}
	a.cfg.Safety.MaxUpgrades = 100
	if err := a.runUpdate(context.Background(), RunOpts{}); err == nil || !strings.Contains(err.Error(), "max_upgrades") {
		t.Fatalf("max_upgrades: %v", err)
	}
	sb.planErr = errors.New("broken deps")
	if err := a.runUpdate(context.Background(), RunOpts{Force: true}); err == nil {
		t.Fatal("a failed plan must abort even with -force")
	}
}

func TestPreflightDiskSpace(t *testing.T) {
	a, f, _ := stubApp(t)
	a.cfg.Safety.MinFreeVarMB = 1 << 30
	err := a.runUpdate(context.Background(), RunOpts{})
	if err == nil || !strings.Contains(err.Error(), "free on") {
		t.Fatalf("expected disk space refusal, got %v", err)
	}
	if f.called("refresh") {
		t.Error("nothing may run after a failed preflight")
	}
}

func TestHooks(t *testing.T) {
	a, f, _ := stubApp(t)
	a.cfg.Hooks.PreUpdate = "/opt/snap.sh create"
	a.cfg.Hooks.PostUpdate = "/opt/post.sh"
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic")
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatal(err)
	}
	var post call
	for _, c := range f.calls {
		if c.name == "/opt/post.sh" {
			post = c
		}
	}
	if !f.called("/opt/snap.sh create") || !strings.Contains(strings.Join(post.env, " "), "AUTOPKG_RESULT=ok") {
		t.Errorf("hooks not run properly: %v", f.calls)
	}

	f.calls = nil
	f.failOn = "/opt/snap.sh"
	if err := a.runUpdate(context.Background(), RunOpts{}); err == nil {
		t.Fatal("failing pre_update hook must abort the cycle")
	}
	for _, c := range f.calls {
		if c.name == "stub" {
			t.Fatal("package operations ran after a failed pre_update hook")
		}
	}
	a.cfg.Safety.AbortOnHookFailed = false
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatalf("with abort_on_hook_failure=false the cycle continues: %v", err)
	}
}

func TestServiceRestarts(t *testing.T) {
	a, f, sb := stubApp(t)
	sb.services = []string{"nginx.service", "dbus.service", "postgres.service", "autopkg.service"}
	f.capture[systemctlBin+" is-active -- nginx.service"] = "active\n"
	f.capture[systemctlBin+" is-active -- postgres.service"] = "active\n"
	done, err := a.restartServices(context.Background())
	if err != nil || !reflect.DeepEqual(done, []string{"nginx.service", "postgres.service"}) {
		t.Fatalf("done=%v err=%v", done, err)
	}
	if f.called("dbus.service") || f.called("autopkg.service") {
		t.Error("blacklisted units must not be touched")
	}
	f.calls = nil
	a.cfg.Services.Include = []string{"nginx"}
	if done, _ := a.restartServices(context.Background()); !reflect.DeepEqual(done, []string{"nginx.service"}) {
		t.Errorf("include list: %v", done)
	}
	// a unit that was running but does not come back is an error
	a.cfg.Services.Include = nil
	sb.services = []string{"web.service"}
	k := systemctlBin + " is-active -- web.service"
	f.seq = map[string][]string{k: {"active\n", "failed\n", "failed\n"}}
	f.capture[k] = "failed\n"
	if _, err := a.restartServices(context.Background()); err == nil {
		t.Error("a unit that does not come back must be reported")
	}
	if !f.called("restart -- web.service") {
		t.Error("it should have been restarted a second time")
	}
	// a unit that was not running before is not our business
	f.seq = nil
	if _, err := a.restartServices(context.Background()); err != nil {
		t.Errorf("a unit that was not running before must not be flagged: %v", err)
	}
	// recovers on the second look
	f.seq = map[string][]string{k: {"active\n", "activating\n", "active\n"}}
	if done, err := a.restartServices(context.Background()); err != nil || len(done) != 1 {
		t.Errorf("slow-starting unit: %v %v", done, err)
	}
	a.cfg.Services.Restart = false
	if done, _ := a.restartServices(context.Background()); done != nil {
		t.Error("services.restart=false")
	}
}

func TestHealthCheckBlocksRestart(t *testing.T) {
	a, f, sb := stubApp(t)
	sb.reboot = true
	a.cfg.Health.Services = []string{"nginx"}
	a.cfg.Health.Retries = 2
	f.capture[systemctlBin+" is-active -- nginx.service"] = "failed\n"
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic")
	a.cfg.Kernel.Strategy = []string{"reboot"}
	err := a.runUpdate(context.Background(), RunOpts{})
	if err == nil || !strings.Contains(err.Error(), "health check failed") {
		t.Fatalf("expected health failure, got %v", err)
	}
	if f.called("systemctl reboot") {
		t.Fatal("rebooted although the health check failed")
	}
	if st := state(t, a); !st.RebootPending || !strings.Contains(st.RebootReason, "health") {
		t.Errorf("pending reason: %+v", st)
	}
	f.capture[systemctlBin+" is-active -- nginx.service"] = "active\n"
	f.calls = nil
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil || !f.called("systemctl reboot") {
		t.Fatalf("healthy: %v, calls %v", err, f.calls)
	}
}

func TestNotifications(t *testing.T) {
	a, f, sb := stubApp(t)
	a.cfg.Notify.Command = "/opt/notify.sh"
	a.cfg.Notify.On = []string{"failure"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic")
	a.runUpdate(context.Background(), RunOpts{})
	if f.called("/opt/notify.sh") {
		t.Error("success must not notify when only failure is subscribed")
	}
	sb.upgradeEr = errors.New("bad")
	a.runUpdate(context.Background(), RunOpts{})
	n := 0
	for _, c := range f.calls {
		if c.name == "/opt/notify.sh" {
			n++
			if !strings.Contains(strings.Join(c.env, " "), "AUTOPKG_EVENT=failure") {
				t.Errorf("env: %v", c.env)
			}
		}
	}
	if n != 1 {
		t.Errorf("failure notified %d times, want 1", n)
	}
}

func TestHistoryIsCapped(t *testing.T) {
	a, _, _ := stubApp(t)
	for i := 0; i < maxHistory+10; i++ {
		a.commit(time.Unix(int64(1000+i), 0), &cycleReport{}, nil)
	}
	h := state(t, a).History
	if len(h) != maxHistory || !h[len(h)-1].Start.Equal(time.Unix(int64(1000+maxHistory+9), 0)) {
		t.Errorf("history len %d", len(h))
	}
	a.commit(time.Unix(int64(1000+maxHistory+9), 0), &cycleReport{}, errors.New("late failure"))
	h = state(t, a).History
	if len(h) != maxHistory || h[len(h)-1].OK {
		t.Error("commit must update the entry of the same cycle, not append")
	}
}

// ------------------------------------------------------------ kernel step

func TestKernelReboot(t *testing.T) {
	a, f, _ := stubApp(t)
	a.cfg.Kernel.Strategy = []string{"reboot"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	if err := a.handleKernel(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if !f.called("systemctl reboot") || !f.called("wall") {
		t.Fatalf("expected warned reboot, calls: %v", f.calls)
	}
	if st := state(t, a); st.LastReboot.IsZero() || st.RebootReason != reasonInProgress {
		t.Errorf("state %+v", st)
	}
	f.calls = nil
	if err := a.handleKernel(context.Background(), ""); err == nil || f.called("systemctl reboot") {
		t.Fatal("loop guard failed: second restart must be refused")
	}
}

func TestKernelRestartCommandFails(t *testing.T) {
	a, f, _ := stubApp(t)
	a.cfg.Kernel.Strategy = []string{"reboot"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	f.failOn = "systemctl reboot"
	if err := a.handleKernel(context.Background(), ""); err == nil {
		t.Fatal("expected error")
	}
	st := state(t, a)
	if !st.LastReboot.IsZero() || st.RebootReason == reasonInProgress {
		t.Errorf("a failed restart must not leave 'restart in progress' / a LastReboot behind: %+v", st)
	}
	f.failOn = ""
	f.calls = nil
	if err := a.handleKernel(context.Background(), ""); err != nil || !f.called("systemctl reboot") {
		t.Fatalf("retry after a failed restart must be possible: %v", err)
	}
}

func TestKernelGates(t *testing.T) {
	a, f, _ := stubApp(t)
	a.cfg.Kernel.Strategy = []string{"reboot"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")

	now := time.Now()
	a.cfg.Kernel.RebootWindow = now.Add(2*time.Hour).Format("15:04") + "-" + now.Add(3*time.Hour).Format("15:04")
	a.handleKernel(context.Background(), "")
	if f.called("systemctl") || !state(t, a).RebootPending {
		t.Fatal("restarted outside the window")
	}
	a.cfg.Kernel.RebootWindow = ""

	a.handleKernel(context.Background(), "something is wrong")
	if f.called("systemctl") {
		t.Fatal("blockReason ignored")
	}

	a.record(func(s *State) { s.PausedUntil = time.Now().Add(time.Hour) })
	a.handleKernel(context.Background(), "")
	if f.called("systemctl") {
		t.Fatal("restarted while paused")
	}
	a.record(func(s *State) { s.PausedUntil = time.Time{} })

	a.cfg.Kernel.DeferIfLoggedIn = true
	f.capture["/usr/bin/who "] = "root pts/0 2026-01-01 10:00\n"
	a.handleKernel(context.Background(), "")
	if f.called("systemctl") {
		t.Fatal("restarted with users logged in")
	}
	f.capture["/usr/bin/who "] = ""
	if err := a.handleKernel(context.Background(), ""); err != nil || !f.called("systemctl reboot") {
		t.Fatalf("all gates open: %v", err)
	}
}

func TestKernelNotReadyRefusesRestart(t *testing.T) {
	a, f, _ := stubApp(t)
	a.cfg.Kernel.Strategy = []string{"reboot"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	os.Remove(filepath.Join(a.paths.Boot, "initrd.img-6.8.0-51-generic"))
	if err := a.handleKernel(context.Background(), ""); err == nil || f.called("systemctl") {
		t.Fatalf("must not restart into a kernel without initramfs: %v", err)
	}
	os.WriteFile(filepath.Join(a.paths.Boot, "initrd.img-6.8.0-51-generic"), nil, 0o600) // empty
	if err := a.handleKernel(context.Background(), ""); err == nil || f.called("systemctl") {
		t.Fatal("empty initramfs must be refused too")
	}
}

func TestKernelUpToDateClearsPending(t *testing.T) {
	a, f, _ := stubApp(t)
	kernelFiles(t, a, "6.8.0-51-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	a.record(func(s *State) { s.RebootPending, s.StaleSince = true, time.Now() })
	if err := a.handleKernel(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if st := state(t, a); st.RebootPending || !st.StaleSince.IsZero() || f.called("systemctl") {
		t.Fatalf("state %+v", st)
	}
}

func TestKernelStrategyNoneAndRebootIfRequired(t *testing.T) {
	a, f, sb := stubApp(t)
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	a.cfg.Kernel.Strategy = []string{"none"}
	a.handleKernel(context.Background(), "")
	if !state(t, a).RebootPending || f.called("systemctl") {
		t.Fatal("none = flag only")
	}
	// same kernel but userspace needs a reboot
	kernelFiles(t, a, "6.8.0-51-generic", "6.8.0-51-generic")
	sb.reboot = true
	a.cfg.Kernel.RebootIfRequired = false
	a.handleKernel(context.Background(), "")
	if f.called("systemctl") {
		t.Fatal("reboot_if_required=false must not reboot")
	}
	a.cfg.Kernel.RebootIfRequired = true
	a.cfg.Kernel.Strategy = []string{"livepatch"} // irrelevant for non-kernel reboots
	if err := a.handleKernel(context.Background(), ""); err != nil || !f.called("systemctl reboot") {
		t.Fatalf("reboot_if_required: %v", err)
	}
}

func TestLivepatchFromRepoAvoidsRestart(t *testing.T) {
	a, f, sb := stubApp(t)
	applied := 0
	a.be = stubWithLP{sb}
	sb.repoLP = func() (bool, error) { applied++; return true, nil }
	a.cfg.Kernel.Strategy = []string{"livepatch", "reboot"}
	kernelFiles(t, a, "5.14.0-427.13.1.el9_4.x86_64", "5.14.0-427.13.1.el9_4.x86_64", "5.14.0-503.11.1.el9_5.x86_64")
	if err := a.handleKernel(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if applied != 1 || f.called("systemctl") {
		t.Fatalf("repo patch applied %d times, calls %v", applied, f.calls)
	}
	st := state(t, a)
	if st.RebootPending || st.StaleSince.IsZero() {
		t.Errorf("live-patched: no pending restart, but staleness is tracked: %+v", st)
	}
}

func TestLivepatchFallsThrough(t *testing.T) {
	a, f, sb := stubApp(t)
	a.be = stubWithLP{sb}
	sb.repoLP = func() (bool, error) { return false, errors.New("no patch for this kernel") }
	a.cfg.Kernel.Strategy = []string{"livepatch", "reboot"}
	kernelFiles(t, a, "5.14.0-1.el9.x86_64", "5.14.0-1.el9.x86_64", "5.14.0-2.el9.x86_64")
	if err := a.handleKernel(context.Background(), ""); err != nil || !f.called("systemctl reboot") {
		t.Fatalf("failed live patching must fall through to reboot: %v", err)
	}
}

func TestLivepatchMaxAge(t *testing.T) {
	a, f, sb := stubApp(t)
	a.be = stubWithLP{sb}
	sb.repoLP = func() (bool, error) { return true, nil }
	a.cfg.Kernel.Strategy = []string{"livepatch", "reboot"}
	a.cfg.Kernel.Livepatch.MaxAge = 24 * time.Hour
	kernelFiles(t, a, "5.14.0-1.el9.x86_64", "5.14.0-1.el9.x86_64", "5.14.0-2.el9.x86_64")
	a.record(func(s *State) { s.StaleSince = time.Now().Add(-time.Hour) })
	a.handleKernel(context.Background(), "")
	if f.called("systemctl") {
		t.Fatal("within max_age live patching is enough")
	}
	a.record(func(s *State) { s.StaleSince = time.Now().Add(-48 * time.Hour) })
	if err := a.handleKernel(context.Background(), ""); err != nil || !f.called("systemctl reboot") {
		t.Fatalf("beyond max_age a real restart is due: %v", err)
	}
}

func TestLivepatchCommandSource(t *testing.T) {
	a, f, _ := stubApp(t)
	a.cfg.Kernel.Strategy = []string{"livepatch"}
	a.cfg.Kernel.Livepatch.Sources = []string{"repo", "command"} // stub backend has no repo support: skipped
	a.cfg.Kernel.Livepatch.Command = "/opt/elivepatch-client --apply --now"
	kernelFiles(t, a, "6.1.0-1-amd64", "6.1.0-1-amd64", "6.1.0-2-amd64")
	if err := a.handleKernel(context.Background(), ""); err != nil || !f.called("/opt/elivepatch-client --apply --now") || f.called("systemctl") {
		t.Fatalf("command source: %v %v", err, f.calls)
	}
}

func TestPauseDoesNotBlockManualUpdate(t *testing.T) {
	a, _, _ := stubApp(t)
	a.record(func(s *State) { s.PausedUntil = time.Now().Add(time.Hour) })
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic")
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatalf("manual update while paused: %v", err)
	}
}

func TestLocking(t *testing.T) {
	p := filepath.Join(t.TempDir(), "l")
	l1, err := acquire(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acquire(p, 0); !errors.Is(err, errLockBusy) {
		t.Fatalf("second lock should be busy, got %v", err)
	}
	l1.release()
	l2, err := acquire(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	l2.release()
}

func TestFailureNotificationsAreDeduplicated(t *testing.T) {
	a, f, sb := stubApp(t)
	a.cfg.Notify.Command = "/opt/notify.sh"
	sb.upgradeEr = errors.New("same problem")
	for i := 0; i < 3; i++ {
		a.runUpdate(context.Background(), RunOpts{})
	}
	n := 0
	for _, c := range f.calls {
		if c.name == "/opt/notify.sh" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("a persistent failure was notified %d times, want 1", n)
	}
	sb.upgradeEr = errors.New("a different problem")
	a.runUpdate(context.Background(), RunOpts{})
	n = 0
	for _, c := range f.calls {
		if c.name == "/opt/notify.sh" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("a new failure must notify again, got %d total", n)
	}
}

func TestProtectedIgnoresArchSuffix(t *testing.T) {
	a, _, _ := stubApp(t)
	if _, err := a.queueTask("remove", []string{"sudo:amd64"}); err == nil {
		t.Error("sudo:amd64 must be protected like sudo")
	}
}

func TestDnfPlanUsesAssumeNoWithoutYes(t *testing.T) {
	f := &fakeRunner{capture: map[string]string{}}
	d := &dnfBackend{f, defaultConfig()}
	f.capture[dnfBin+" upgrade --assumeno"] = "Nothing to do.\n"
	if p, err := d.Plan(context.Background(), nil); err != nil || !p.Known {
		t.Fatalf("%+v %v", p, err)
	}
	d.Upgrade(context.Background(), nil)
	if got := strings.Join(f.calls[len(f.calls)-1].args, " "); got != "-y upgrade" {
		t.Errorf("upgrade args: %q", got)
	}
}

// ------------------------------------------------------------ periodic full reboot

func fakeBoot(t *testing.T, id string) {
	oldID, oldUp := bootIDFn, uptimeFn
	bootIDFn = func() string { return id }
	uptimeFn = func() time.Duration { return time.Hour }
	t.Cleanup(func() { bootIDFn, uptimeFn = oldID, oldUp })
}

func TestNoteBootTracksFullBoots(t *testing.T) {
	a, _, _ := stubApp(t)
	fakeBoot(t, "boot-1")
	a.noteBoot()
	st := state(t, a)
	if st.BootID != "boot-1" || st.LastFullBoot.IsZero() {
		t.Fatalf("first sight counts as a full boot: %+v", st)
	}
	first := st.LastFullBoot
	a.noteBoot() // same boot: nothing changes
	if !state(t, a).LastFullBoot.Equal(first) {
		t.Fatal("same boot must not touch LastFullBoot")
	}
	// a boot that followed OUR kexec is not a full boot
	a.record(func(s *State) { s.RestartMode = "kexec"; s.LastFullBoot = time.Now().Add(-10 * 24 * time.Hour) })
	old := state(t, a).LastFullBoot
	fakeBoot(t, "boot-2")
	a.noteBoot()
	if st := state(t, a); !st.LastFullBoot.Equal(old) || st.BootID != "boot-2" || st.RestartMode != "" {
		t.Fatalf("kexec boot must keep LastFullBoot: %+v", st)
	}
	// our own reboot, or any unknown boot, is a full boot
	a.record(func(s *State) { s.RestartMode = "reboot" })
	fakeBoot(t, "boot-3")
	a.noteBoot()
	if !state(t, a).LastFullBoot.After(old) {
		t.Fatal("reboot must reset LastFullBoot")
	}
	a.record(func(s *State) { s.LastFullBoot = old })
	fakeBoot(t, "boot-4") // nobody told us: assume a full boot
	a.noteBoot()
	if !state(t, a).LastFullBoot.After(old) {
		t.Fatal("unknown boot must count as full")
	}
}

func TestFullRebootDue(t *testing.T) {
	cfg := defaultConfig()
	st := &State{LastFullBoot: time.Now().Add(-40 * 24 * time.Hour)}
	if due, _ := fullRebootDue(cfg, st, time.Now()); due {
		t.Fatal("off by default")
	}
	cfg.Kernel.FullRebootEvery = 30 * 24 * time.Hour
	if due, why := fullRebootDue(cfg, st, time.Now()); !due || why == "" {
		t.Fatal("40 days > 30 days")
	}
	st.LastFullBoot = time.Now().Add(-10 * 24 * time.Hour)
	if due, _ := fullRebootDue(cfg, st, time.Now()); due {
		t.Fatal("10 days < 30 days")
	}
	if due, _ := fullRebootDue(cfg, &State{}, time.Now()); due {
		t.Fatal("unknown boot time must not trigger")
	}
}

func fullRebootApp(t *testing.T) (*App, *fakeRunner) {
	a, f, _ := stubApp(t)
	fakeBoot(t, "boot-x")
	a.cfg.Kernel.Strategy = []string{"kexec", "reboot"}
	a.cfg.Kernel.FullRebootEvery = 30 * 24 * time.Hour
	kernelFiles(t, a, "6.8.0-51-generic", "6.8.0-51-generic") // up to date
	// fake kexec binary so the kexec path is available
	kx := filepath.Join(t.TempDir(), "kexec")
	os.WriteFile(kx, []byte("#!/bin/sh\n"), 0o755)
	old := kexecPaths
	kexecPaths = []string{kx}
	t.Cleanup(func() { kexecPaths = old })
	return a, f
}

func TestPeriodicFullRebootWhenNothingElseIsPending(t *testing.T) {
	a, f := fullRebootApp(t)
	a.noteBoot()
	a.record(func(s *State) { s.LastFullBoot = time.Now().Add(-5 * 24 * time.Hour) })
	if err := a.handleKernel(context.Background(), ""); err != nil || f.called("systemctl") {
		t.Fatalf("not due yet: %v %v", err, f.calls)
	}
	a.record(func(s *State) { s.LastFullBoot = time.Now().Add(-31 * 24 * time.Hour) })
	if err := a.handleKernel(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if !f.called("systemctl reboot") || f.called("kexec") {
		t.Fatalf("a due full reboot must be a real reboot, never kexec: %v", f.calls)
	}
	if st := state(t, a); st.RestartMode != "reboot" {
		t.Errorf("restart mode: %+v", st)
	}
}

func TestKexecIsUsedWhileFullRebootIsNotDue(t *testing.T) {
	a, f := fullRebootApp(t)
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic") // stale kernel
	a.noteBoot()
	a.record(func(s *State) { s.LastFullBoot = time.Now().Add(-5 * 24 * time.Hour) })
	if err := a.handleKernel(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if !f.called("systemctl kexec") || f.called("systemctl reboot") {
		t.Fatalf("kernel update should go in via kexec: %v", f.calls)
	}
	if st := state(t, a); st.RestartMode != "kexec" {
		t.Errorf("restart mode: %+v", st)
	}
}

func TestStaleKernelPlusDueFullRebootIsOneRealReboot(t *testing.T) {
	a, f := fullRebootApp(t)
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic")
	a.noteBoot()
	a.record(func(s *State) { s.LastFullBoot = time.Now().Add(-40 * 24 * time.Hour) })
	if err := a.handleKernel(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if !f.called("systemctl reboot") || f.called("kexec") || f.called("kcarectl") {
		t.Fatalf("expected a single real reboot: %v", f.calls)
	}
}

func TestFullRebootObeysGates(t *testing.T) {
	a, f := fullRebootApp(t)
	a.noteBoot()
	a.record(func(s *State) { s.LastFullBoot = time.Now().Add(-40 * 24 * time.Hour) })
	now := time.Now()
	a.cfg.Kernel.RebootWindow = now.Add(2*time.Hour).Format("15:04") + "-" + now.Add(3*time.Hour).Format("15:04")
	a.handleKernel(context.Background(), "")
	if f.called("systemctl") || !state(t, a).RebootPending {
		t.Fatal("a due full reboot outside the window must stay pending")
	}
	a.cfg.Kernel.RebootWindow = ""
	a.handleKernel(context.Background(), "health check failed")
	if f.called("systemctl") {
		t.Fatal("health veto ignored")
	}
	a.cfg.Kernel.Strategy = []string{"none"}
	a.handleKernel(context.Background(), "")
	if f.called("systemctl") {
		t.Fatal(`strategy "none" must never restart, even for the periodic reboot`)
	}
}

func TestFullRebootResetsAfterTheBoot(t *testing.T) {
	a, _ := fullRebootApp(t)
	a.noteBoot()
	a.record(func(s *State) {
		s.LastFullBoot = time.Now().Add(-40 * 24 * time.Hour)
		s.RestartMode = "reboot"
		s.RebootPending = true
		s.RebootReason = reasonInProgress
	})
	fakeBoot(t, "boot-after-reboot") // the machine came back
	if err := a.handleKernel(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	st := state(t, a)
	if st.RebootPending || time.Since(st.LastFullBoot) > 2*time.Hour {
		t.Fatalf("after the reboot nothing is due any more: %+v", st)
	}
}

func TestFullRebootConfigValidation(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "c.toml")
		os.WriteFile(p, []byte(s), 0o600)
		return p
	}
	cfg, err := loadConfig(write("[kernel]\nfull_reboot_every = \"30d\"\n"))
	if err != nil || cfg.Kernel.FullRebootEvery != 30*24*time.Hour {
		t.Fatalf("%v %+v", err, cfg.Kernel)
	}
	if _, err := loadConfig(write("[kernel]\nfull_reboot_every = \"5m\"\n")); err == nil {
		t.Error("5m is far too short and must be rejected")
	}
}

// ------------------------------------------------------------ shim modes & immediate changes

func TestShimDecide(t *testing.T) {
	cfg := defaultConfig()
	kind := func(tool, args string) shimDecision { return shimDecide(tool, strings.Fields(args), cfg) }

	// block (default)
	if d := kind("apt", "install -y htop"); d.kind != shimBlock {
		t.Fatalf("default mode must block: %+v", d)
	}
	if d := kind("apt", "search htop"); d.kind != shimPass {
		t.Fatal("read-only passes through in every mode")
	}

	cfg.Shim.Mode = "now"
	d := kind("apt", "install -y htop tmux")
	if d.kind != shimNow || d.action != "install" || !reflect.DeepEqual(d.pkgs, []string{"htop", "tmux"}) || !d.yes {
		t.Fatalf("%+v", d)
	}
	if d := kind("dnf", "erase htop"); d.kind != shimNow || d.action != "remove" {
		t.Fatalf("dnf erase: %+v", d)
	}
	if d := kind("apt-get", "purge htop"); d.action != "purge" {
		t.Fatalf("purge: %+v", d)
	}
	// things that would be silently altered are refused, with a reason
	for _, args := range []string{"install htop=1.0", "install ./x.deb", "install -t bookworm-backports htop",
		"install --no-install-recommends htop", "install", "install --enablerepo=epel htop"} {
		if d := kind("apt", args); d.kind != shimBlock || d.why == "" {
			t.Errorf("%q must be refused with an explanation, got %+v", args, d)
		}
	}
	// -q is harmless
	if d := kind("apt-get", "-qq install htop"); d.kind != shimNow {
		t.Errorf("-qq: %+v", d)
	}
	// upgrades etc. are never handled by the shim, whatever the mode
	for _, args := range []string{"upgrade", "dist-upgrade", "update", "autoremove", "full-upgrade"} {
		if d := kind("apt", args); d.kind != shimBlock {
			t.Errorf("%q must stay blocked in now mode: %+v", args, d)
		}
	}
	cfg.Shim.Mode = "queue"
	if d := kind("apt", "install htop"); d.kind != shimQueue {
		t.Fatalf("queue: %+v", d)
	}
	cfg.Shim.AllowReadonly = false
	if d := kind("apt", "search htop"); d.kind == shimPass {
		t.Fatal("allow_readonly=false must block searches")
	}
}

func TestShimConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "c.toml")
		os.WriteFile(p, []byte(s), 0o600)
		return p
	}
	cfg, err := loadConfig(write("[shim]\nmode = \"now\"\nlock_wait = \"45m\"\nthen_update = true\nconfirm = false\n"))
	if err != nil || cfg.Shim.Mode != "now" || cfg.Shim.LockWait != 45*time.Minute || !cfg.Shim.ThenUpdate || cfg.Shim.Confirm {
		t.Fatalf("%v %+v", err, cfg.Shim)
	}
	if cfg, err := loadConfig(write("[shim]\nauto_queue = true\n")); err != nil || cfg.Shim.Mode != "queue" {
		t.Fatalf("deprecated auto_queue must mean mode=queue: %v %+v", err, cfg.Shim)
	}
	if cfg, err := loadConfig(write("[shim]\nauto_queue = true\nmode = \"block\"\n")); err != nil || cfg.Shim.Mode != "block" {
		t.Fatalf("an explicit mode wins over auto_queue: %v %+v", err, cfg.Shim)
	}
	for _, bad := range []string{"[shim]\nmode = \"yolo\"\n", "[shim]\nlock_wait = \"0s\"\n"} {
		if _, err := loadConfig(write(bad)); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}

func TestChangeNowSteps(t *testing.T) {
	a, f, sb := stubApp(t)
	sb.services = []string{"nginx.service"}
	f.capture[systemctlBin+" is-active -- nginx.service"] = "active\n"
	a.queueTask("install", []string{"htop"})        // made redundant by the change below
	a.queueTask("install", []string{"htop", "vim"}) // only partly covered: must stay
	a.queueTask("remove", []string{"htop"})         // different action: must stay

	if err := a.changeNow(context.Background(), "install", []string{"htop"}, nowOpts{LockWait: time.Second}); err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, c := range f.calls {
		if c.name == "stub" {
			steps = append(steps, c.args[0])
		}
	}
	if !reflect.DeepEqual(steps, []string{"refresh", "install htop"}) {
		t.Errorf("steps: %v", steps)
	}
	if !f.called("try-restart -- nginx.service") {
		t.Error("services running stale code should be restarted afterwards")
	}
	var left []string
	for _, tk := range state(t, a).Tasks {
		left = append(left, tk.Action+":"+strings.Join(tk.Packages, ","))
	}
	if !reflect.DeepEqual(left, []string{"install:htop,vim", "remove:htop"}) {
		t.Errorf("only the covered task may be dropped, left: %v", left)
	}
	if _, err := os.Stat(a.paths.RunLock); err != nil {
		t.Error("lock file expected")
	}
	if l, err := acquire(a.paths.RunLock, 0); err != nil {
		t.Errorf("the lock must be released afterwards: %v", err)
	} else {
		l.release()
	}
}

func TestChangeNowWaitsForBackgroundCycle(t *testing.T) {
	a, f, _ := stubApp(t)
	bg, err := acquire(a.paths.RunLock, 0) // a cycle is "running" in the background
	if err != nil {
		t.Fatal(err)
	}
	// too impatient: gives up, changes nothing
	if err := a.changeNow(context.Background(), "install", []string{"htop"}, nowOpts{LockWait: 100 * time.Millisecond}); !errors.Is(err, errLockBusy) {
		t.Fatalf("expected lock busy, got %v", err)
	}
	if f.called("install htop") || f.called("refresh") {
		t.Fatal("nothing may run while another operation holds the lock")
	}
	// patient: the background cycle finishes, then the install runs
	done := make(chan error, 1)
	go func() {
		done <- a.changeNow(context.Background(), "install", []string{"htop"}, nowOpts{LockWait: 10 * time.Second})
	}()
	time.Sleep(700 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("must not proceed while the lock is held")
	default:
	}
	bg.release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !f.called("install htop") {
		t.Fatal("install did not run after the lock was released")
	}
}

func TestChangeNowRefusals(t *testing.T) {
	a, f, sb := stubApp(t)
	if err := a.changeNow(context.Background(), "remove", []string{"sudo"}, nowOpts{LockWait: time.Second}); err == nil {
		t.Error("protected package must be refused even for an immediate change")
	}
	if err := a.changeNow(context.Background(), "install", []string{"--evil"}, nowOpts{LockWait: time.Second}); err == nil {
		t.Error("invalid name accepted")
	}
	a.cfg.Safety.MinFreeVarMB = 1 << 30
	if err := a.changeNow(context.Background(), "install", []string{"htop"}, nowOpts{LockWait: time.Second}); err == nil || !strings.Contains(err.Error(), "preflight") {
		t.Errorf("preflight must apply: %v", err)
	}
	a.cfg.Safety.MinFreeVarMB = 0
	if f.called("install") {
		t.Error("nothing may be installed after a refusal")
	}
	// a failing install is reported and leaves queued tasks alone
	a.be = failingInstall{sb}
	a.queueTask("install", []string{"htop"})
	if err := a.changeNow(context.Background(), "install", []string{"htop"}, nowOpts{LockWait: time.Second}); err == nil {
		t.Fatal("failure must be reported")
	}
	if len(state(t, a).Tasks) != 1 {
		t.Error("a failed change must not drop the queued task")
	}
}

type failingInstall struct{ *stubBackend }

func (failingInstall) Install(context.Context, []string) error {
	return errors.New("E: unable to locate package")
}

func TestChangeNowThenUpdateSkipsKernelStep(t *testing.T) {
	a, f, sb := stubApp(t)
	sb.reboot = true
	a.cfg.Kernel.Strategy = []string{"reboot"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic", "6.8.0-51-generic") // a restart would be due
	if err := a.changeNow(context.Background(), "install", []string{"htop"}, nowOpts{LockWait: time.Second, ThenUpdate: true}); err != nil {
		t.Fatal(err)
	}
	if !f.called("upgrade") {
		t.Error("then_update should run the upgrade")
	}
	if f.called("systemctl reboot") || f.called("systemctl kexec") {
		t.Fatal("typing apt install must never restart the machine")
	}
}

func TestChildProcessesBypassTheShim(t *testing.T) {
	found := false
	for _, e := range baseEnv() {
		if e == "AUTOPKG_ACTIVE=1" {
			found = true
		}
	}
	if !found {
		t.Fatal("processes started by autopkg must carry AUTOPKG_ACTIVE=1 so a hook calling `apt` cannot deadlock on autopkg's own lock")
	}
}
