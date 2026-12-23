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

// Output samples below were captured from a real pacman 6.0.2.

func newPac(t *testing.T) (*pacmanBackend, *fakeRunner) {
	f := &fakeRunner{capture: map[string]string{}, exit: map[string]int{}}
	return &pacmanBackend{f, defaultConfig()}, f
}

func TestPacmanFailureParsing(t *testing.T) {
	conflict := "checking for file conflicts...\nerror: failed to commit transaction (conflicting files)\nclash: /usr/share/alpha/version exists in filesystem (owned by alpha)\nErrors occurred, no packages were upgraded.\n"
	if got := pacmanFailedPackages(conflict); !reflect.DeepEqual(got, []string{"clash"}) {
		t.Errorf("file conflict: %v", got)
	}
	dep := "resolving dependencies...\nwarning: cannot resolve \"ghostdep\", a dependency of \"needsghost\"\n:: The following package cannot be upgraded due to unresolvable dependencies:\n      needsghost\n\n:: Do you want to skip the above package for this upgrade? [y/N] error: failed to prepare transaction (could not satisfy dependencies)\n\n:: unable to satisfy dependency 'ghostdep' required by needsghost\n"
	if got := pacmanFailedPackages(dep); !reflect.DeepEqual(got, []string{"needsghost"}) {
		t.Errorf("missing dependency: %v", got)
	}
	dl := "error: failed retrieving file 'vanish-1-1-any.pkg.tar.gz' from disk : Couldn't open file /tmp/pm/repo/vanish-1-1-any.pkg.tar.gz\nwarning: failed to retrieve some files\nerror: failed to commit transaction (download library error)\n"
	if got := pacmanFailedPackages(dl); !reflect.DeepEqual(got, []string{"vanish"}) {
		t.Errorf("download failure: %v", got)
	}
	br := "error: failed to prepare transaction (could not satisfy dependencies)\n:: installing libfoo (2.0-1) breaks dependency 'libfoo<2' required by bar\n"
	if got := pacmanFailedPackages(br); !reflect.DeepEqual(got, []string{"bar", "libfoo"}) {
		t.Errorf("breaks dependency: %v", got)
	}
	if len(pacmanFailedPackages("error: target not found: nosuchpkg\n")) != 0 {
		t.Error("an unknown target is not a failing package")
	}
	// the summary of a failure must contain the line that names the culprit
	s := summarizeOutput(conflict)
	if !strings.Contains(s, "clash: /usr/share/alpha/version exists in filesystem") || strings.Contains(s, "checking for file conflicts") {
		t.Errorf("%q", s)
	}
}

func TestPacmanPlan(t *testing.T) {
	p, f := newPac(t)
	f.capture[pacmanBin+" -Su --print --print-format %n|%v"] = "alpha|2-1\nbeta|2-1\nnewdep|1-1\n"
	f.capture[pacmanBin+" -Qu -q"] = "alpha\nbeta\nstays\n"
	plan, err := p.Plan(context.Background(), nil)
	if err != nil || !plan.Known || plan.Upgrades != 2 || plan.Installs != 1 || plan.Removals != 0 {
		t.Fatalf("%+v %v", plan, err)
	}
	if !reflect.DeepEqual(plan.KeptBack, []string{"stays"}) || !reflect.DeepEqual(plan.UpgradeNames, []string{"alpha", "beta"}) {
		t.Errorf("an upgradable package that is not part of the transaction is 'kept back': %+v", plan)
	}
	// holds are --ignore
	f.capture[pacmanBin+" -Su --ignore stays,beta --print --print-format %n|%v"] = "alpha|2-1\n"
	plan, err = p.Plan(context.Background(), []string{"stays", "beta"})
	if err != nil || plan.Upgrades != 1 || len(plan.KeptBack) != 0 {
		t.Errorf("%+v %v", plan, err)
	}
	// no updates: pacman -Qu exits 1 with no output
	f.capture[pacmanBin+" -Su --print --print-format %n|%v"] = ""
	f.capture[pacmanBin+" -Qu -q"] = ""
	f.exit[pacmanBin+" -Qu -q"] = 1
	if pl, err := p.Plan(context.Background(), nil); err != nil || pl.Upgrades != 0 {
		t.Errorf("nothing to upgrade is not an error: %+v %v", pl, err)
	}
}

func TestPacmanPlanChange(t *testing.T) {
	p, f := newPac(t)
	f.capture[pacmanBin+" -R delta --print --print-format %n|%v"] = "delta|1-1\n"
	plan, err := p.PlanChange(context.Background(), "remove", []string{"delta"})
	if err != nil || plan.Removals != 1 || !reflect.DeepEqual(plan.RemovedNames, []string{"delta"}) {
		t.Fatalf("%+v %v", plan, err)
	}
	// a package others depend on: pacman refuses, which is a refusal for us too
	f.capture[pacmanBin+" -R alpha --print --print-format %n|%v"] = "error: failed to prepare transaction (could not satisfy dependencies)\n:: removing alpha breaks dependency 'alpha' required by gamma\n"
	f.exit[pacmanBin+" -R alpha --print --print-format %n|%v"] = 1
	if _, err := p.PlanChange(context.Background(), "remove", []string{"alpha"}); err == nil || !strings.Contains(err.Error(), "breaks dependency") {
		t.Errorf("%v", err)
	}
	f.capture[pacmanBin+" -S --needed zeta --print --print-format %n|%v"] = "zeta|1-1\nzdep|1-1\n"
	if plan, err := p.PlanChange(context.Background(), "install", []string{"zeta"}); err != nil || plan.Installs != 2 || plan.Removals != 0 {
		t.Errorf("%+v %v", plan, err)
	}
	f.capture[pacmanBin+" -Rn delta --print --print-format %n|%v"] = "delta|1-1\n"
	if _, err := p.PlanChange(context.Background(), "purge", []string{"delta"}); err != nil {
		t.Errorf("purge simulates -Rn: %v", err)
	}
}

func TestPacmanCommands(t *testing.T) {
	p, f := newPac(t)
	ctx := context.Background()
	line := func() string { c := f.calls[len(f.calls)-1]; return c.name + " " + strings.Join(c.args, " ") }

	p.Refresh(ctx)
	if line() != pacmanBin+" -Sy --noconfirm --noprogressbar" {
		t.Errorf("refresh: %s", line())
	}
	f.capture[pacmanBin+" -Qu -q"] = ""
	p.Upgrade(ctx, []string{"holdme", "alsohold"})
	if line() != pacmanBin+" -Su --noconfirm --noprogressbar --ignore holdme,alsohold" {
		t.Errorf("upgrade: %s", line())
	}
	p.Install(ctx, []string{"htop"})
	if line() != pacmanBin+" -S --needed --noconfirm --noprogressbar htop" {
		t.Errorf("install: %s", line())
	}
	p.Remove(ctx, []string{"htop"})
	if line() != pacmanBin+" -R --noconfirm --noprogressbar htop" {
		t.Errorf("remove: %s", line())
	}
	p.Purge(ctx, []string{"htop"})
	if line() != pacmanBin+" -Rn --noconfirm --noprogressbar htop" {
		t.Errorf("purge: %s", line())
	}
}

func TestPacmanUpdatesTheKeyringFirst(t *testing.T) {
	p, f := newPac(t)
	f.capture[pacmanBin+" -Qu -q"] = "archlinux-keyring\nbash\n"
	p.Upgrade(context.Background(), nil)
	if len(f.calls) != 2 || !strings.Contains(strings.Join(f.calls[0].args, " "), "-S --needed --noconfirm --noprogressbar archlinux-keyring") || f.calls[1].args[0] != "-Su" {
		t.Fatalf("the keyring goes first, alone: %v", f.calls)
	}
	f.calls = nil
	f.capture[pacmanBin+" -Qu -q"] = "archlinux-keyring\n"
	p.Upgrade(context.Background(), []string{"archlinux-keyring"})
	if len(f.calls) != 1 {
		t.Error("a held keyring is left alone")
	}
}

func TestPacmanOrphansAndCache(t *testing.T) {
	p, f := newPac(t)
	ctx := context.Background()
	f.exit[pacmanBin+" -Qdtq"] = 1
	if err := p.Autoremove(ctx); err != nil || len(f.calls) != 0 {
		t.Errorf("no orphans, nothing to do: %v %v", err, f.calls)
	}
	f.capture[pacmanBin+" -Qdtq"] = "orphan1\norphan2\n--evil\n"
	f.exit[pacmanBin+" -Qdtq"] = 0
	p.Autoremove(ctx)
	if l := f.calls[len(f.calls)-1]; strings.Join(l.args, " ") != "-Rns --noconfirm --noprogressbar orphan1 orphan2" {
		t.Errorf("only valid names are passed on: %v", l.args)
	}
	f.calls = nil
	old := paccachePaths
	defer func() { paccachePaths = old }()
	paccachePaths = []string{"/nonexistent/paccache"}
	if err := p.CleanCache(ctx); err != nil || len(f.calls) != 0 {
		t.Error("without paccache the cache is left alone (pacman -Sc would drop sync databases)")
	}
	pc := filepath.Join(t.TempDir(), "paccache")
	os.WriteFile(pc, nil, 0o755)
	paccachePaths = []string{pc}
	p.CleanCache(ctx)
	if f.calls[0].name != pc || strings.Join(f.calls[0].args, " ") != "-r -k2" {
		t.Errorf("%v", f.calls)
	}
}

func TestPacmanInstalled(t *testing.T) {
	p, f := newPac(t)
	f.capture[pacmanBin+" -Q"] = "alpha 2-1\nbeta 3-1\nmalformed\n"
	got, err := p.Installed(context.Background())
	if err != nil || !reflect.DeepEqual(got, map[string][]string{"alpha": {"2-1"}, "beta": {"3-1"}}) {
		t.Errorf("%v %v", got, err)
	}
}

func fakeModules(t *testing.T, vers ...string) string {
	dir := t.TempDir()
	for _, v := range vers {
		os.MkdirAll(filepath.Join(dir, v), 0o755)
		os.WriteFile(filepath.Join(dir, v, "vmlinuz"), []byte("k"), 0o644)
		base := "linux"
		if strings.Contains(v, "lts") {
			base = "linux-lts"
		}
		os.WriteFile(filepath.Join(dir, v, "pkgbase"), []byte(base+"\n"), 0o644)
	}
	old := modulesDir
	modulesDir = dir
	t.Cleanup(func() { modulesDir = old })
	return dir
}

func TestPacmanKernelLocator(t *testing.T) {
	fakeModules(t, "6.8.1-arch1-1", "6.8.2-arch1-1", "6.6.30-1-lts", "6.6.31-1-lts")
	os.MkdirAll(filepath.Join(modulesDir, "6.9.0-arch1-1"), 0o755) // leftover directory without a kernel image
	p, _ := newPac(t)
	if got := p.NewestKernel("6.8.1-arch1-1"); got != "6.8.2-arch1-1" {
		t.Errorf("linux: %q", got)
	}
	if got := p.NewestKernel("6.6.30-1-lts"); got != "6.6.31-1-lts" {
		t.Errorf("linux-lts must not be compared with linux: %q", got)
	}
	boot := t.TempDir()
	os.WriteFile(filepath.Join(boot, "initramfs-linux.img"), []byte("i"), 0o644)
	img, initrd := p.KernelFiles(boot, "6.8.2-arch1-1")
	if img != filepath.Join(modulesDir, "6.8.2-arch1-1", "vmlinuz") || initrd != filepath.Join(boot, "initramfs-linux.img") {
		t.Errorf("%q %q", img, initrd)
	}
	if _, initrd := p.KernelFiles(boot, "6.6.31-1-lts"); initrd != "" {
		t.Errorf("no initramfs for lts in this boot dir: %q", initrd)
	}
}

func TestPacmanRebootRequiredWhenRunningModulesAreGone(t *testing.T) {
	dir := fakeModules(t, "6.8.2-arch1-1")
	p, _ := newPac(t)
	old := kernelRelease
	defer func() { kernelRelease = old }()
	kernelRelease = func() string { return "6.8.1-arch1-1" } // its modules were removed by the upgrade
	if need, _ := p.RebootRequired(context.Background()); !need {
		t.Error("a running kernel without its modules directory must be restarted")
	}
	kernelRelease = func() string { return "6.8.2-arch1-1" }
	if need, _ := p.RebootRequired(context.Background()); need {
		t.Error("the running kernel's modules are there")
	}
	_ = dir
}

func TestPacmanKernelGoesThroughTheSharedLogic(t *testing.T) {
	// the generic handleKernel uses the backend's locator: stale kernel -> reboot
	a, f, _ := stubApp(t)
	fakeModules(t, "6.8.1-arch1-1", "6.8.2-arch1-1")
	boot := a.paths.Boot
	os.MkdirAll(boot, 0o755)
	os.WriteFile(filepath.Join(boot, "initramfs-linux.img"), []byte("i"), 0o644)
	pb := &pacmanBackend{f, a.cfg}
	a.be = pb
	old := kernelRelease
	defer func() { kernelRelease = old }()
	kernelRelease = func() string { return "6.8.1-arch1-1" }
	a.cfg.Kernel.Strategy = []string{"reboot"}
	a.cfg.Kernel.RebootDelay = 0
	if err := a.handleKernel(context.Background(), ""); err != nil || !f.called("systemctl reboot") {
		t.Fatalf("%v %v", err, f.calls)
	}
	// and a kernel without an initramfs is refused, as everywhere
	os.Remove(filepath.Join(boot, "initramfs-linux.img"))
	f.calls = nil
	a.record(func(s *State) { s.LastReboot = time.Time{} })
	if err := a.handleKernel(context.Background(), ""); err == nil || f.called("systemctl reboot") {
		t.Fatalf("no initramfs: %v", err)
	}
}

func TestPacmanStaleLock(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "db.lck")
	oldL, oldR := pacmanLockFile, pacmanRunning
	pacmanLockFile = lock
	defer func() { pacmanLockFile, pacmanRunning = oldL, oldR }()
	p, _ := newPac(t)
	ctx := context.Background()

	if _, err := p.Preflight(ctx, true); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(lock, nil, 0o644)
	pacmanRunning = func() []int { return []int{4242} }
	if _, err := p.Preflight(ctx, true); err == nil || !isTransient(err) || !fileExists(lock) {
		t.Fatalf("a running pacman owns the lock: wait (transient), never delete it: %v", err)
	}
	pacmanRunning = func() []int { return nil }
	if _, err := p.Preflight(ctx, false); err == nil || !fileExists(lock) {
		t.Fatalf("without auto_repair the stale lock is reported, not removed: %v", err)
	}
	p.cfg.DryRun = true
	p.Preflight(ctx, true)
	if !fileExists(lock) {
		t.Fatal("dry-run removes nothing")
	}
	p.cfg.DryRun = false
	if _, err := p.Preflight(ctx, true); err != nil || fileExists(lock) {
		t.Fatalf("a stale lock is removed: %v", err)
	}
}

func TestPacmanNotices(t *testing.T) {
	dir := t.TempDir()
	old := pacnewRoot
	pacnewRoot = dir
	defer func() { pacnewRoot = old }()
	p, _ := newPac(t)
	if len(p.Notices(context.Background())) != 0 {
		t.Fatal("nothing to merge")
	}
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	for _, n := range []string{"a.conf.pacnew", "sub/b.conf.pacnew", "c.conf"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o644)
	}
	got := p.Notices(context.Background())
	if len(got) != 1 || !strings.Contains(got[0], "2 configuration file(s)") || strings.Contains(got[0], "c.conf ") {
		t.Errorf("%v", got)
	}
}

func TestNoticesAreReportedOnceAndShownInTheState(t *testing.T) {
	a, f, sb := notifyApp(t)
	a.be = noticingBackend{sb, []string{"1 configuration file(s) need merging"}}
	a.runUpdate(context.Background(), RunOpts{})
	a.runUpdate(context.Background(), RunOpts{})
	if notified(f, "attention") != 1 || len(state(t, a).Notices) != 1 {
		t.Errorf("once: %d %v", notified(f, "attention"), state(t, a).Notices)
	}
	a.be = noticingBackend{sb, nil} // merged by the admin
	a.runUpdate(context.Background(), RunOpts{})
	if len(state(t, a).Notices) != 0 {
		t.Error("cleared when done")
	}
}

type noticingBackend struct {
	*stubBackend
	n []string
}

func (n noticingBackend) Notices(context.Context) []string { return n.n }

// ------------------------------------------------------------ ordering: no partial upgrades

type upgradeFirstBackend struct{ *stubBackend }

func (upgradeFirstBackend) UpgradeBeforeTasks() bool { return true }

func stepOrder(f *fakeRunner) []string {
	var order []string
	for _, c := range f.calls {
		if c.name == "stub" && c.args[0] != "" && !strings.HasPrefix(c.args[0], "clean") {
			order = append(order, c.args[0])
		}
	}
	return order
}

func TestTasksRunAfterTheUpgradeWhereTheDistroRequiresIt(t *testing.T) {
	a, f, sb := stubApp(t)
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic")
	a.queueTask("install", []string{"htop"})
	a.be = upgradeFirstBackend{sb}
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatal(err)
	}
	if got := stepOrder(f); !reflect.DeepEqual(got, []string{"refresh", "upgrade", "install htop"}) {
		t.Errorf("Arch: upgrade first, then the queued install: %v", got)
	}
	f.calls = nil
	a.be = sb
	a.queueTask("install", []string{"vim"})
	a.runUpdate(context.Background(), RunOpts{})
	if got := stepOrder(f); !reflect.DeepEqual(got, []string{"refresh", "install vim", "upgrade"}) {
		t.Errorf("elsewhere the order is unchanged: %v", got)
	}
}

func TestImmediateInstallUpgradesFirstOnArch(t *testing.T) {
	a, f, sb := stubApp(t)
	a.be = upgradeFirstBackend{sb}
	if err := a.changeNow(context.Background(), "install", []string{"zeta"}, nowOpts{LockWait: time.Second}); err != nil {
		t.Fatal(err)
	}
	if got := stepOrder(f); !reflect.DeepEqual(got, []string{"refresh", "upgrade", "install zeta"}) {
		t.Fatalf("no partial upgrades: %v", got)
	}
	// removals need no upgrade
	f.calls = nil
	a.changeNow(context.Background(), "remove", []string{"zeta"}, nowOpts{LockWait: time.Second})
	if got := stepOrder(f); !reflect.DeepEqual(got, []string{"refresh", "remove zeta"}) {
		t.Errorf("%v", got)
	}
	// the safety limits apply to the upgrade an install drags in
	sb.plan = Plan{Known: true, Upgrades: 900}
	a.cfg.Safety.MaxUpgrades = 100
	f.calls = nil
	if err := a.changeNow(context.Background(), "install", []string{"zeta"}, nowOpts{LockWait: time.Second}); err == nil || f.called("install zeta") || f.called("upgrade") {
		t.Fatalf("limits must stop it: %v", err)
	}
	// and a failing full upgrade stops the install
	sb.plan = Plan{Known: true}
	sb.upgradeEr = errors.New("conflict")
	f.calls = nil
	if err := a.changeNow(context.Background(), "install", []string{"zeta"}, nowOpts{LockWait: time.Second}); err == nil || f.called("install zeta") {
		t.Fatalf("a failed upgrade must not be followed by a partial install: %v", err)
	}
}

// ------------------------------------------------------------ shim

func TestPacmanShimDecisions(t *testing.T) {
	cfg := defaultConfig()
	dec := func(args string) shimDecision { return shimDecide("pacman", strings.Fields(args), cfg) }
	for _, ro := range []string{"", "-Q", "-Qi bash", "-Qu", "-Ss htop", "-Si bash", "-Sl", "-Sg", "-Sp bash", "-F /bin/ls", "-V", "-h", "--query --info bash", "--version"} {
		if d := dec(ro); d.kind != shimPass {
			t.Errorf("%q must pass through: %+v", ro, d)
		}
	}
	for _, mut := range []string{"-S htop", "-Sy", "-Syu", "-Su", "-Syyu", "-Sc", "-Sw htop", "-R htop", "-Rns htop", "-U x.pkg.tar.zst", "-Fy", "-D --asdeps htop", "-Siy bash", "--sync --refresh"} {
		if d := dec(mut); d.kind != shimBlock {
			t.Errorf("%q must be blocked in block mode: %+v", mut, d)
		}
	}
	cfg.Shim.Mode = "now"
	if d := dec("-S --needed --noconfirm htop tmux"); d.kind != shimNow || d.action != "install" || !d.yes || !reflect.DeepEqual(d.pkgs, []string{"htop", "tmux"}) {
		t.Errorf("%+v", d)
	}
	if d := dec("-R htop"); d.kind != shimNow || d.action != "remove" {
		t.Errorf("%+v", d)
	}
	if d := dec("-Rn htop"); d.kind != shimNow || d.action != "purge" {
		t.Errorf("%+v", d)
	}
	if d := dec("--sync htop"); d.kind != shimNow || d.action != "install" {
		t.Errorf("long options: %+v", d)
	}
	for _, refused := range []string{"-Syu", "-Sy htop", "-Su", "-Rs htop", "-Rns htop", "-S --ignore foo htop", "-S -d htop", "-S htop=1.0", "-S ./x.pkg.tar.zst", "-U x.pkg.tar.zst", "-S --overwrite * htop", "-S", "-D --asdeps htop"} {
		d := dec(refused)
		if d.kind != shimBlock {
			t.Errorf("%q must not be handled automatically: %+v", refused, d)
		}
	}
	if d := dec("-Syu"); !strings.Contains(d.why, "autopkg update") {
		t.Errorf("the refusal should point to autopkg update: %q", d.why)
	}
	cfg.Shim.Mode = "queue"
	if d := dec("-S htop"); d.kind != shimQueue {
		t.Errorf("%+v", d)
	}
	cfg.Shim.AllowReadonly = false
	if d := dec("-Q"); d.kind == shimPass {
		t.Error("allow_readonly=false blocks queries too")
	}
	if backendFor("pacman") != "pacman" || !isShimName("pacman") {
		t.Error("pacman is a shim tool")
	}
}

func TestPacmanConfigAndDetection(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.toml")
	os.WriteFile(p, []byte("[general]\nbackend = \"pacman\"\n"), 0o600)
	cfg, err := loadConfig(p)
	if err != nil || cfg.General.Backend != "pacman" {
		t.Fatalf("%v", err)
	}
	be, err := detectBackend("pacman", &fakeRunner{}, cfg)
	if err != nil || be.Name() != "pacman" {
		t.Fatalf("%v", err)
	}
	if uf, ok := be.(UpgradeFirst); !ok || !uf.UpgradeBeforeTasks() {
		t.Error("pacman must declare upgrade-first: Arch does not support partial upgrades")
	}
	for _, other := range []string{"apt", "dnf"} {
		ob, _ := detectBackend(other, &fakeRunner{}, cfg)
		if uf, ok := ob.(UpgradeFirst); ok && uf.UpgradeBeforeTasks() {
			t.Errorf("%s must keep its normal order", other)
		}
	}
	if _, ok := be.(KernelLocator); !ok {
		t.Error("pacman must provide its own kernel locator")
	}
	if cfg2 := defaultConfig(); !matchGlobs(cfg2.Tasks.Protected, "linux-lts") || !matchGlobs(cfg2.Tasks.Protected, "pacman") {
		t.Error("Arch's critical packages are protected by default")
	}
}

func TestPacmanThroughACompleteCycle(t *testing.T) {
	// the whole cycle on a pacman-shaped backend, with a conflicting package isolated via --ignore
	a, f, _ := stubApp(t)
	pb := &pacmanBackend{f, a.cfg}
	a.be = pb
	a.cfg.Notify.Command = "/opt/notify.sh"
	a.cfg.Notify.On = []string{"attention"}
	kernelFiles(t, a, "6.8.0-49-generic", "6.8.0-49-generic")
	conflict := "error: failed to commit transaction (conflicting files)\ndelta: /usr/share/alpha/version exists in filesystem (owned by alpha)\nErrors occurred, no packages were upgraded.\n"
	f.capture[pacmanBin+" -Su --print --print-format %n|%v"] = "beta|3-1\ndelta|2-1\n"
	f.capture[pacmanBin+" -Qu -q"] = "beta\ndelta\n"
	f.capture[pacmanBin+" -Su --ignore delta --print --print-format %n|%v"] = "beta|3-1\n"
	// the first unrestricted upgrade fails with a file conflict; the retry with --ignore delta works
	f2 := &failFirst{fakeRunner: f, pattern: "-Su --noconfirm --noprogressbar", out: conflict}
	pb.r = f2
	a.run = f2
	if err := a.runUpdate(context.Background(), RunOpts{}); err != nil {
		t.Fatalf("the rest of the system must still update: %v", err)
	}
	st := state(t, a)
	if len(st.Quarantine) != 1 || st.Quarantine[0].Name != "delta" {
		t.Fatalf("%+v", st.Quarantine)
	}
	if !f2.called("--ignore delta") {
		t.Errorf("the retry must exclude the conflicting package: %v", f2.calls)
	}
}

// failFirst makes the first command matching pattern fail with the given output.
type failFirst struct {
	*fakeRunner
	pattern, out string
	done         bool
}

func (f *failFirst) Run(ctx context.Context, env []string, name string, args ...string) error {
	line := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call{name, args, env})
	if !f.done && strings.Contains(line, f.pattern) && !strings.Contains(line, "--ignore") {
		f.done = true
		return &CmdError{Cmd: line, Err: errors.New("exit status 1"), Tail: f.out}
	}
	return nil
}
