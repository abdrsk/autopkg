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

func TestTOML(t *testing.T) {
	doc, err := parseTOML(`
# comment
top = 1
[update]
interval = "24h"   # trailing
hold = [
  "a",   # first
  'b',
]
autoremove = true
[kernel.sub]
x = "has # hash"
`)
	if err != nil {
		t.Fatal(err)
	}
	u := doc["update"].(map[string]any)
	if u["interval"] != "24h" || u["autoremove"] != true || !reflect.DeepEqual(u["hold"], []any{"a", "b"}) {
		t.Fatalf("bad doc: %#v", doc)
	}
	if doc["kernel"].(map[string]any)["sub"].(map[string]any)["x"] != "has # hash" {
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
hold = ["linux-image-generic"]
[kernel]
strategy = ["kexec", "reboot"]
reboot_window = "02:00-05:00"
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Update.Interval != 7*24*time.Hour || cfg.Update.RunAt != "03:30" ||
		!reflect.DeepEqual(cfg.Kernel.Strategy, []string{"kexec", "reboot"}) {
		t.Fatalf("bad cfg %+v", cfg)
	}
	if !cfg.Services.Restart || cfg.Tasks.MaxAttempts != 3 {
		t.Fatal("defaults lost")
	}
	for name, body := range map[string]string{
		"unknown key":   "[update]\nintervl = \"1h\"\n",
		"unknown table": "[nope]\n",
		"bad duration":  "[update]\ninterval = \"soon\"\n",
		"too short":     "[update]\ninterval = \"1m\"\n",
		"bad strategy":  "[kernel]\nstrategy = [\"magic\"]\n",
		"bad window":    "[kernel]\nreboot_window = \"3am\"\n",
		"run_at <24h":   "[update]\ninterval = \"6h\"\nrun_at = \"03:00\"\n",
		"bad hold name": "[update]\nhold = [\"--evil\"]\n",
		"wrong type":    "[update]\nautoremove = \"yes\"\n",
	} {
		if _, err := loadConfig(write(body)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := loadConfig(filepath.Join(dir, "missing.toml")); err != nil {
		t.Errorf("missing file should yield defaults: %v", err)
	}
}

func TestWindowAndDuration(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 1, 1, h, m, 0, 0, time.Local) }
	cases := []struct {
		w    string
		t    time.Time
		want bool
	}{
		{"", at(12, 0), true},
		{"03:00-05:00", at(4, 0), true},
		{"03:00-05:00", at(5, 0), false},
		{"22:00-02:00", at(23, 30), true},
		{"22:00-02:00", at(1, 0), true},
		{"22:00-02:00", at(12, 0), false},
	}
	for _, c := range cases {
		got, err := inWindow(c.w, c.t)
		if err != nil || got != c.want {
			t.Errorf("inWindow(%q,%v)=%v,%v want %v", c.w, c.t.Format("15:04"), got, err, c.want)
		}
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

func TestKernelVersions(t *testing.T) {
	if versionCompare("6.8.0-51-generic", "6.8.0-49-generic") <= 0 {
		t.Error("51 > 49")
	}
	if versionCompare("6.8.0-9-generic", "6.8.0-10-generic") >= 0 {
		t.Error("numeric, not lexical")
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
	os.WriteFile(filepath.Join(boot, "initrd.img-6.8.0-51-generic"), nil, 0o600)
	if findInitrd(boot, "6.8.0-51-generic") == "" || findInitrd(boot, "x") != "" {
		t.Error("initrd lookup")
	}
}

func TestShim(t *testing.T) {
	cases := []struct {
		tool string
		args string
		ro   bool
	}{
		{"apt", "", true},
		{"apt", "search nginx", true},
		{"apt", "-o Foo=bar list --installed", true},
		{"apt", "install nginx", false},
		{"apt-get", "-y upgrade", false},
		{"apt-get", "-s install nginx", true},
		{"apt", "update", false},
		{"apt", "frobnicate", false},
		{"dnf", "info nginx", true},
		{"dnf", "-c /etc/dnf/x.conf install nginx", false},
		{"dnf", "history list", true},
		{"dnf", "history undo 5", false},
		{"dnf", "history", false},
		{"dnf", "module info nodejs", true},
		{"dnf", "module enable nodejs", false},
		{"dnf", "upgrade", false},
		{"yum", "makecache", false},
	}
	for _, c := range cases {
		got := parseShimArgs(strings.Fields(c.args)).readonly(c.tool)
		if got != c.ro {
			t.Errorf("%s %q readonly=%v want %v", c.tool, c.args, got, c.ro)
		}
	}
	call := parseShimArgs(strings.Fields("-y install nginx curl"))
	if call.sub != "install" || !reflect.DeepEqual(call.rest, []string{"nginx", "curl"}) {
		t.Errorf("bad parse %+v", call)
	}
}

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
	st.LastError = "boom"
	if got := nextRun(cfg, st, started, started); !got.Equal(st.LastRun.Add(time.Hour)) {
		t.Errorf("retry: %v", got)
	}
	st.LastError = ""
	cfg.Update.RunAt = "03:00"
	want := time.Date(2026, 1, 2, 3, 0, 0, 0, time.Local)
	if got := nextRun(cfg, st, started, started); !got.Equal(want) {
		t.Errorf("anchored: %v want %v", got, want)
	}
	cfg.Update.Interval = 7 * 24 * time.Hour
	want = time.Date(2026, 1, 8, 3, 0, 0, 0, time.Local)
	if got := nextRun(cfg, st, started, started); !got.Equal(want) {
		t.Errorf("anchored weekly: %v want %v", got, want)
	}
}

type call struct {
	name string
	args []string
}
type fakeRunner struct {
	calls   []call
	failOn  string
	capture map[string]string
}

func (f *fakeRunner) Run(_ context.Context, _ []string, name string, args ...string) error {
	f.calls = append(f.calls, call{name, args})
	if f.failOn != "" && strings.Contains(name+" "+strings.Join(args, " "), f.failOn) {
		return errors.New("simulated failure")
	}
	return nil
}
func (f *fakeRunner) Capture(_ context.Context, name string, args ...string) (string, int, error) {
	return f.capture[name+" "+strings.Join(args, " ")], 0, nil
}

func TestBackendsBuildSafeCommands(t *testing.T) {
	f := &fakeRunner{}
	a := &aptBackend{f}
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
	d := &dnfBackend{f}
	d.Upgrade(context.Background(), []string{"kernel-rt", "foo"})
	last = f.calls[len(f.calls)-1]
	if last.name != dnfBin || !strings.Contains(strings.Join(last.args, " "), "--exclude=kernel-rt,foo") {
		t.Errorf("dnf exclude: %v", last)
	}
}

func TestParseServiceLists(t *testing.T) {
	out := "NEEDRESTART-VER: 3.6\nNEEDRESTART-KCUR: 6.8.0\nNEEDRESTART-SVC: ssh.service\nNEEDRESTART-SVC: cron.service\nNEEDRESTART-SESS: x\n"
	if got := parseNeedrestart(out); !reflect.DeepEqual(got, []string{"ssh.service", "cron.service"}) {
		t.Errorf("needrestart: %v", got)
	}
	for in, want := range map[string]string{"sshd": "sshd.service", "sshd.service": "sshd.service",
		"Updating Subscription Management repositories.": "", "x.timer": "", "": ""} {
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

func newTestApp(t *testing.T, f *fakeRunner) *App {
	dir := t.TempDir()
	cfg := defaultConfig()
	return &App{
		cfg: cfg,
		paths: Paths{StateDir: dir, StateFile: filepath.Join(dir, "state.json"),
			StateLock: filepath.Join(dir, "state.lock"), RunLock: filepath.Join(dir, "run.lock"), Boot: filepath.Join(dir, "boot")},
		run: f,
		be:  &aptBackend{f},
	}
}

func TestTaskLifecycle(t *testing.T) {
	f := &fakeRunner{}
	a := newTestApp(t, f)
	if _, err := a.queueTask("install", []string{"--bad"}); err == nil {
		t.Fatal("invalid name accepted")
	}
	id1, _ := a.queueTask("install", []string{"htop"})
	id2, _ := a.queueTask("remove", []string{"telnet"})
	if id1 != 1 || id2 != 2 {
		t.Fatalf("ids %d %d", id1, id2)
	}

	f.failOn = "remove" // second task fails
	errs := a.runTasks(context.Background())
	if len(errs) != 1 {
		t.Fatalf("errs: %v", errs)
	}
	st, _ := a.paths.loadState()
	if len(st.Tasks) != 1 || st.Tasks[0].ID != 2 || st.Tasks[0].Attempts != 1 || st.Tasks[0].Failed {
		t.Fatalf("after run 1: %+v", st.Tasks)
	}
	a.runTasks(context.Background())
	a.runTasks(context.Background())
	st, _ = a.paths.loadState()
	if !st.Tasks[0].Failed {
		t.Fatalf("should be marked failed after max attempts: %+v", st.Tasks)
	}
	n := len(f.calls)
	a.runTasks(context.Background())
	if len(f.calls) != n {
		t.Error("failed tasks must not be retried automatically")
	}
}

func TestDryRunTouchesNothing(t *testing.T) {
	f := &fakeRunner{}
	a := newTestApp(t, f)
	a.cfg.DryRun = true
	a.record(func(s *State) { s.LastRun = time.Now() })
	if _, err := os.Stat(a.paths.StateFile); err == nil {
		t.Error("dry-run wrote state")
	}
}

func TestUpdateStopsAfterFailedUpgrade(t *testing.T) {
	f := &fakeRunner{failOn: "dist-upgrade"}
	a := newTestApp(t, f)
	a.cfg.Services.Restart = true
	if err := a.runUpdate(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	for _, c := range f.calls {
		if strings.Contains(c.name, "systemctl") {
			t.Error("must not restart services or reboot after a failed upgrade")
		}
	}
	st, _ := a.paths.loadState()
	if st.LastError == "" || !st.LastSuccess.IsZero() {
		t.Errorf("state: %+v", st)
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

func kernelTestApp(t *testing.T, f *fakeRunner, strategy ...string) *App {
	a := newTestApp(t, f)
	os.MkdirAll(a.paths.Boot, 0o755)
	for _, v := range []string{"6.8.0-49-generic", "6.8.0-51-generic"} {
		os.WriteFile(filepath.Join(a.paths.Boot, "vmlinuz-"+v), nil, 0o600)
	}
	kernelRelease = func() string { return "6.8.0-49-generic" }
	t.Cleanup(func() {
		kernelRelease = func() string { b, _ := os.ReadFile("/proc/sys/kernel/osrelease"); return strings.TrimSpace(string(b)) }
	})
	a.cfg.Kernel.Strategy = strategy
	a.cfg.Kernel.RebootDelay = 0
	return a
}

func called(f *fakeRunner, needle string) bool {
	for _, c := range f.calls {
		if strings.Contains(c.name+" "+strings.Join(c.args, " "), needle) {
			return true
		}
	}
	return false
}

func TestKernelReboot(t *testing.T) {
	f := &fakeRunner{}
	a := kernelTestApp(t, f, "reboot")
	if err := a.handleKernel(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !called(f, "systemctl reboot") {
		t.Fatalf("expected reboot, calls: %v", f.calls)
	}
	// reboot loop guard: running kernel unchanged, second attempt must refuse
	f.calls = nil
	if err := a.handleKernel(context.Background()); err == nil || called(f, "systemctl reboot") {
		t.Fatal("loop guard failed")
	}
}

func TestKernelWindowDefers(t *testing.T) {
	f := &fakeRunner{}
	a := kernelTestApp(t, f, "reboot")
	now := time.Now()
	a.cfg.Kernel.RebootWindow = now.Add(2*time.Hour).Format("15:04") + "-" + now.Add(3*time.Hour).Format("15:04")
	if err := a.handleKernel(context.Background()); err != nil {
		t.Fatal(err)
	}
	if called(f, "systemctl") {
		t.Fatal("rebooted outside window")
	}
	st, _ := a.paths.loadState()
	if !st.RebootPending {
		t.Fatal("pending reboot not recorded")
	}
}

func TestKernelUpToDateClearsPending(t *testing.T) {
	f := &fakeRunner{}
	a := kernelTestApp(t, f, "reboot")
	kernelRelease = func() string { return "6.8.0-51-generic" }
	a.record(func(s *State) { s.RebootPending = true })
	if err := a.handleKernel(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, _ := a.paths.loadState()
	if st.RebootPending || called(f, "systemctl") {
		t.Fatal("should clear pending without acting")
	}
}

func TestKernelStrategyNone(t *testing.T) {
	f := &fakeRunner{}
	a := kernelTestApp(t, f, "none")
	a.handleKernel(context.Background())
	st, _ := a.paths.loadState()
	if !st.RebootPending || called(f, "systemctl") {
		t.Fatal("none = flag only")
	}
}
