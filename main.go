package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const version = "0.7.0"

const usage = `autopkg - scheduled, locked, auto-updating wrapper around apt and dnf

usage: autopkg [-config FILE] [-dry-run] <command> [args]

commands:
  daemon                         run the scheduler (what the systemd unit runs)
  update [flags]                 run a full update cycle now
        -force                   ignore safety.max_removals / max_upgrades
        -no-services             skip service restarts
        -no-kernel               skip the kernel / restart step
  kernel                         run only the kernel step (live patch / kexec / reboot)
  install|remove|purge [--now [--update]] PKG...
                                 queue a change for the next update, or do it now
                                 (waits for running autopkg work; --update also runs a cycle)
  tasks [list]                   show the task queue
  tasks cancel ID | retry | clear
  status [-json]                 schedule, queue, kernel, live patch and restart state, packages needing attention
  plan [-json] [-refresh]        what the next cycle would do (changes nothing)
  why [updates|restart]          plain-words explanation of why no update / no restart happened
  metrics                        Prometheus metrics (same text as [metrics] file)
  quarantine [list|release PKG|clear]
                                 packages held back because they failed to install
  history [-v]                   outcome of recent update cycles (-v: the packages that changed)
  pause [DURATION|forever]       stop scheduled updates and restarts (default 24h)
  resume                         undo pause
  doctor                         check this host for things that weaken autopkg
  check-config                   validate the config file and print effective settings
  raw TOOL ARGS...               escape hatch: run the real apt/apt-get/dnf/yum under the lock
  version

Invoked as apt, apt-get, dnf or yum (via symlinks in /usr/local/bin) it acts as
the blocking shim for manual package manager calls.
`

func main() { os.Exit(run(os.Args)) }

var logLevel slog.LevelVar

func setupLogging() {
	opts := &slog.HandlerOptions{Level: &logLevel}
	if os.Getenv("JOURNAL_STREAM") != "" { // journald adds its own timestamps
		opts.ReplaceAttr = func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, opts)))
}

func applyLogLevel(cfg *Config) { logLevel.Set(logLevels[cfg.General.LogLevel]) }

func configPath() string { return envOr("AUTOPKG_CONFIG", defaultConfigFile) }

// extractDryRun removes -dry-run / --dry-run tokens that appear before `raw`
// (after it they belong to the real package manager).
func extractDryRun(args []string) ([]string, bool) {
	var out []string
	dry := false
	seenRaw := false
	skipNext := false
	for i, a := range args {
		switch {
		case skipNext:
			skipNext = false
		case seenRaw:
		case a == "-config" || a == "--config":
			skipNext = true
		case a == "-dry-run" || a == "--dry-run":
			dry = true
			continue
		case a == "raw":
			seenRaw = true
		}
		out = append(out, args[i])
	}
	return out, dry
}

func stopOnSignal() <-chan struct{} {
	stop := make(chan struct{})
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		fmt.Fprintln(os.Stderr, "autopkg: stop requested; finishing the current package operation first")
		close(stop)
	}()
	return stop
}

func run(argv []string) int {
	setupLogging()

	if base := filepath.Base(argv[0]); isShimName(base) {
		cfg, err := loadConfig(configPath())
		if err != nil {
			cfg = defaultConfig() // a broken config must not open the gate
		}
		return shimMain(base, argv[1:], cfg)
	}

	args, dry := extractDryRun(argv[1:])
	fs := flag.NewFlagSet("autopkg", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfgPath := fs.String("config", configPath(), "config file")
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	cmd, cargs := rest[0], rest[1:]

	if cmd == "version" {
		fmt.Println("autopkg", version)
		return 0
	}
	if cmd == "default-config" {
		fmt.Print(defaultConfigText)
		return 0
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "autopkg: config error:", err)
		return 1
	}
	cfg.DryRun = dry
	applyLogLevel(cfg)

	if cmd == "check-config" {
		return cmdCheckConfig(cfg, *cfgPath)
	}
	readOnly := map[string]bool{"status": true, "history": true, "doctor": true, "plan": true, "why": true, "metrics": true}
	if cmd == "quarantine" && (len(cargs) == 0 || cargs[0] == "list") {
		readOnly["quarantine"] = true
	}
	needRoot := !readOnly[cmd] && !(cmd == "tasks" && (len(cargs) == 0 || cargs[0] == "list"))
	if needRoot && os.Geteuid() != 0 && !dry {
		fmt.Fprintln(os.Stderr, "autopkg: this command needs root")
		return 1
	}
	app, err := newApp(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "autopkg:", err)
		return 1
	}

	var rerr error
	switch cmd {
	case "daemon":
		rerr = daemon(*cfgPath, cfg)
	case "update":
		rerr = app.cmdUpdate(cargs)
	case "kernel":
		rerr = app.cmdKernel()
	case "install", "remove", "purge":
		rerr = app.cmdChange(cmd, cargs)
	case "tasks":
		rerr = app.cmdTasks(cargs)
	case "status":
		rerr = app.cmdStatus(cargs)
	case "history":
		rerr = app.cmdHistory(cargs)
	case "plan":
		rerr = app.cmdPlan(cargs)
	case "why":
		rerr = app.cmdWhy(cargs)
	case "metrics":
		fmt.Print(app.metricsText())
	case "quarantine":
		rerr = app.cmdQuarantine(cargs)
	case "pause":
		rerr = app.cmdPause(cargs)
	case "resume":
		rerr = app.cmdResume()
	case "doctor":
		return app.doctor(context.Background())
	case "raw":
		rerr = app.cmdRaw(cargs)
	default:
		fmt.Fprintf(os.Stderr, "autopkg: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	if rerr != nil {
		fmt.Fprintln(os.Stderr, "autopkg:", rerr)
		return 1
	}
	return 0
}

func (a *App) lockOrWait(wait time.Duration) (*fileLock, error) {
	if err := os.MkdirAll(a.paths.StateDir, 0o700); err != nil {
		return nil, err
	}
	l, err := acquire(a.paths.RunLock, wait)
	if err != nil {
		return nil, fmt.Errorf("%w (waited %s)", err, wait)
	}
	return l, nil
}

func (a *App) warnIfPaused() {
	if st, err := a.paths.loadState(); err == nil && st.paused(time.Now()) {
		fmt.Fprintf(os.Stderr, "autopkg: note: scheduled updates are paused until %s; running because you asked\n",
			st.PausedUntil.Local().Format("2006-01-02 15:04"))
	}
}

func (a *App) cmdUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	var o RunOpts
	fs.BoolVar(&o.Force, "force", false, "ignore safety.max_removals / max_upgrades")
	fs.BoolVar(&o.NoServices, "no-services", false, "skip service restarts")
	fs.BoolVar(&o.NoKernel, "no-kernel", false, "skip the kernel / restart step")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.warnIfPaused()
	l, err := a.lockOrWait(30 * time.Minute)
	if err != nil {
		return err
	}
	defer l.release()
	a.stop = stopOnSignal()
	return a.runUpdate(context.Background(), o)
}

func (a *App) cmdKernel() error {
	l, err := a.lockOrWait(30 * time.Minute)
	if err != nil {
		return err
	}
	defer l.release()
	a.stop = stopOnSignal()
	return a.handleKernel(context.Background(), "")
}

func (a *App) cmdChange(action string, args []string) error {
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	now := fs.Bool("now", false, "apply immediately instead of queueing")
	thenUpdate := fs.Bool("update", false, "with --now: also run a full update cycle afterwards (without the kernel step)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pkgs := fs.Args()
	if err := validPackages(pkgs); err != nil {
		return err
	}
	if err := a.taskPolicy(action, pkgs); err != nil {
		return err
	}
	if !*now {
		id, err := a.queueTask(action, pkgs)
		if err != nil {
			return err
		}
		fmt.Printf("queued task #%d: %s %s\nit runs at the next update cycle (autopkg status), or now with: autopkg update\n",
			id, action, strings.Join(pkgs, " "))
		return nil
	}
	a.stop = stopOnSignal()
	return a.changeNow(context.Background(), action, pkgs, nowOpts{LockWait: a.cfg.Shim.LockWait, ThenUpdate: *thenUpdate})
}

func (a *App) cmdTasks(args []string) error {
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "list":
		st, err := a.paths.loadState()
		if err != nil {
			return err
		}
		if len(st.Tasks) == 0 {
			fmt.Println("no queued tasks")
		}
		for _, t := range st.Tasks {
			status := "pending"
			if t.Failed {
				status = "FAILED"
			}
			fmt.Printf("#%d  %-7s %-8s %s  (added %s, attempts %d)\n", t.ID, status, t.Action,
				strings.Join(t.Packages, " "), t.Added.Local().Format("2006-01-02 15:04"), t.Attempts)
			if t.LastError != "" {
				fmt.Printf("      last error: %s\n", t.LastError)
			}
		}
		return nil
	case "cancel":
		if len(args) != 2 {
			return fmt.Errorf("usage: autopkg tasks cancel ID")
		}
		id, err := strconv.Atoi(args[1])
		if err != nil {
			return fmt.Errorf("bad task id %q", args[1])
		}
		found := false
		_, err = a.paths.withState(func(s *State) {
			kept := s.Tasks[:0]
			for _, t := range s.Tasks {
				if t.ID == id {
					found = true
					continue
				}
				kept = append(kept, t)
			}
			s.Tasks = kept
		})
		if err == nil && !found {
			err = fmt.Errorf("no task #%d", id)
		}
		return err
	case "retry":
		_, err := a.paths.withState(func(s *State) {
			for i := range s.Tasks {
				s.Tasks[i].Failed, s.Tasks[i].Attempts, s.Tasks[i].LastError = false, 0, ""
			}
		})
		return err
	case "clear":
		_, err := a.paths.withState(func(s *State) { s.Tasks = nil })
		return err
	}
	return fmt.Errorf("unknown tasks subcommand %q", sub)
}

type statusInfo struct {
	Backend       string         `json:"backend"`
	Interval      string         `json:"interval"`
	LastRun       time.Time      `json:"last_run"`
	LastSuccess   time.Time      `json:"last_success"`
	LastError     string         `json:"last_error,omitempty"`
	NextRun       time.Time      `json:"next_run"`
	Paused        bool           `json:"paused"`
	PausedUntil   time.Time      `json:"paused_until"`
	RunningKernel string         `json:"running_kernel"`
	NewestKernel  string         `json:"newest_kernel"`
	RebootPending bool           `json:"restart_pending"`
	RebootReason  string         `json:"restart_reason,omitempty"`
	LastFullBoot  time.Time      `json:"last_full_boot"`
	FullRebootDue time.Time      `json:"full_reboot_due,omitempty"`
	FailStreak    int            `json:"failed_cycles_in_a_row"`
	LivePatch     *LivepatchView `json:"live_patch,omitempty"`
	InterruptedAt string         `json:"interrupted_cycle,omitempty"`
	RunningCycle  string         `json:"running_cycle,omitempty"`
	Stuck         []Flagged      `json:"stuck,omitempty"`
	Broken        []Flagged      `json:"broken,omitempty"`
	Quarantine    []Quarantined  `json:"quarantine,omitempty"`
	RepoWarnings  []string       `json:"repo_warnings,omitempty"`
	Notices       []string       `json:"notices,omitempty"`
	TasksPending  int            `json:"tasks_pending"`
	TasksFailed   int            `json:"tasks_failed"`
}

func (a *App) status() (*statusInfo, error) {
	st, err := a.paths.loadState()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	running := kernelRelease()
	i := &statusInfo{
		Backend: a.be.Name(), Interval: a.cfg.Update.Interval.String(),
		LastRun: st.LastRun, LastSuccess: st.LastSuccess, LastError: st.LastError,
		NextRun: nextRun(a.cfg, st, now, now), Paused: st.paused(now), PausedUntil: st.PausedUntil,
		RunningKernel: running, NewestKernel: a.newestKernel(running),
		RebootPending: st.RebootPending, RebootReason: st.RebootReason, LastFullBoot: st.LastFullBoot,
		FailStreak: st.FailStreak, Stuck: st.Stuck, Broken: st.Broken, Quarantine: st.Quarantine, RepoWarnings: st.RepoWarnings, Notices: st.Notices,
	}
	if e := a.cfg.Kernel.FullRebootEvery; e > 0 && !st.LastFullBoot.IsZero() {
		i.FullRebootDue = st.LastFullBoot.Add(e)
	}
	if lv := a.livepatchView(context.Background(), st, running, i.NewestKernel); len(lv.Tools) > 0 || !lv.LastAt.IsZero() || lv.NewestKernel != "" {
		i.LivePatch = &lv
	}
	if st.Cycle != nil {
		if lock, lerr := acquire(a.paths.RunLock, 0); lerr == nil { // nobody holds the lock: that cycle is gone
			lock.release()
			i.InterruptedAt = fmt.Sprintf("a cycle started %s DIED in step %q (the next cycle reports it)", st.Cycle.Start.Local().Format("2006-01-02 15:04:05"), st.Cycle.Step)
		} else {
			i.RunningCycle = fmt.Sprintf("running, step %q since %s", st.Cycle.Step, st.Cycle.StepSince.Local().Format("15:04:05"))
		}
	}
	for _, t := range st.Tasks {
		if t.Failed {
			i.TasksFailed++
		} else {
			i.TasksPending++
		}
	}
	return i, nil
}

func (a *App) cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	i, err := a.status()
	if err != nil {
		return err
	}
	if *asJSON {
		b, _ := json.MarshalIndent(i, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	ts := func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return t.Local().Format("2006-01-02 15:04:05")
	}
	fmt.Printf("backend:        %s\n", i.Backend)
	fmt.Printf("interval:       %s", i.Interval)
	if a.cfg.Update.RunAt != "" {
		fmt.Printf(" (anchored at %s)", a.cfg.Update.RunAt)
	}
	fmt.Println()
	if i.Paused {
		fmt.Printf("PAUSED until:   %s\n", ts(i.PausedUntil))
	}
	fmt.Printf("last run:       %s\n", ts(i.LastRun))
	fmt.Printf("last success:   %s\n", ts(i.LastSuccess))
	if i.LastError != "" {
		fmt.Printf("last error:     %s\n", i.LastError)
	}
	fmt.Printf("next run:       %s\n", ts(i.NextRun))
	fmt.Printf("kernel:         running %s, newest installed %s\n", i.RunningKernel, orDash(i.NewestKernel))
	if i.RebootPending {
		fmt.Printf("restart:        PENDING (%s)\n", i.RebootReason)
	}
	printLivepatch(i.LivePatch, ts)
	if i.RunningCycle != "" {
		fmt.Printf("cycle:          %s\n", i.RunningCycle)
	}
	if i.InterruptedAt != "" {
		fmt.Printf("cycle:          %s\n", i.InterruptedAt)
	}
	if !i.LastFullBoot.IsZero() {
		fmt.Printf("last full boot: %s\n", ts(i.LastFullBoot))
	}
	if !i.FullRebootDue.IsZero() {
		fmt.Printf("full reboot:    due %s (kernel.full_reboot_every=%s)\n", ts(i.FullRebootDue), a.cfg.Kernel.FullRebootEvery)
	}
	fmt.Printf("tasks:          %d pending, %d failed\n", i.TasksPending, i.TasksFailed)
	printAttention(i)
	return nil
}

func printLivepatch(v *LivepatchView, ts func(time.Time) string) {
	if v == nil {
		return
	}
	for _, t := range v.Tools {
		state := "state unknown"
		if t.Known && t.Active {
			state = "ACTIVE"
		} else if t.Known {
			state = "not active"
		}
		fmt.Printf("live patch:     %s: %s", t.Tool, state)
		if t.Detail != "" {
			fmt.Printf(" (%s)", truncate(t.Detail, 120))
		}
		fmt.Println()
	}
	if !v.LastAt.IsZero() {
		fmt.Printf("                last applied by autopkg via %q on %s\n", v.LastVia, ts(v.LastAt))
	}
	if v.NewestKernel != "" {
		line := fmt.Sprintf("                newer kernel image %s installed", v.NewestKernel)
		if !v.WaitingSince.IsZero() {
			line += fmt.Sprintf(", waiting %s", time.Since(v.WaitingSince).Round(time.Hour))
		}
		if !v.RestartBy.IsZero() {
			line += fmt.Sprintf("; a real restart is forced by %s (kernel.livepatch.max_age=%s)", ts(v.RestartBy), v.MaxAge)
		}
		fmt.Println(line)
	}
}

// printAttention lists everything a human should look at.
func printAttention(i *statusInfo) {
	if len(i.Broken)+len(i.Quarantine)+len(i.Stuck)+len(i.RepoWarnings)+len(i.Notices) == 0 && i.FailStreak == 0 {
		return
	}
	fmt.Println("\nneeds attention:")
	if i.FailStreak > 0 {
		fmt.Printf("  %d update cycle(s) failed in a row (autopkg history)\n", i.FailStreak)
	}
	for _, b := range i.Broken {
		fmt.Printf("  HALF-CONFIGURED  %-28s since %s  (dpkg --audit; fix by hand)\n", b.Name, b.FirstSeen.Local().Format("2006-01-02"))
	}
	for _, q := range i.Quarantine {
		fmt.Printf("  QUARANTINED      %-28s failed %dx, retry %s: %s\n", q.Name, q.Failures,
			q.RetryAt.Local().Format("2006-01-02 15:04"), truncate(q.Reason, 110))
	}
	for _, s := range i.Stuck {
		fmt.Printf("  WON'T UPDATE     %-28s for %s (%d cycles)\n", s.Name, time.Since(s.FirstSeen).Round(time.Hour), s.Cycles)
	}
	for _, w := range i.RepoWarnings {
		fmt.Printf("  REPOSITORY       %s\n", w)
	}
	for _, n := range i.Notices {
		fmt.Printf("  TO DO            %s\n", n)
	}
}

func (a *App) cmdQuarantine(args []string) error {
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "list":
		st, err := a.paths.loadState()
		if err != nil {
			return err
		}
		if len(st.Quarantine) == 0 {
			fmt.Println("nothing in quarantine")
		}
		for _, q := range st.Quarantine {
			fmt.Printf("%-28s failed %dx since %s, next retry %s\n    %s\n", q.Name, q.Failures,
				q.Since.Local().Format("2006-01-02"), q.RetryAt.Local().Format("2006-01-02 15:04"), q.Reason)
		}
		return nil
	case "release":
		if len(args) != 2 {
			return fmt.Errorf("usage: autopkg quarantine release PKG")
		}
		found := false
		_, err := a.paths.withState(func(s *State) {
			kept := s.Quarantine[:0]
			for _, q := range s.Quarantine {
				if q.Name == args[1] {
					found = true
					continue
				}
				kept = append(kept, q)
			}
			s.Quarantine = kept
		})
		if err == nil && !found {
			err = fmt.Errorf("%q is not in quarantine", args[1])
		}
		if err == nil {
			fmt.Printf("released %s; the next update cycle will try it again\n", args[1])
		}
		return err
	case "clear":
		_, err := a.paths.withState(func(s *State) { s.Quarantine = nil })
		return err
	}
	return fmt.Errorf("unknown quarantine subcommand %q", sub)
}

func (a *App) cmdHistory(args []string) error {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	verbose := fs.Bool("v", false, "list the packages that changed in each cycle")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := a.paths.loadState()
	if err != nil {
		return err
	}
	if len(st.History) == 0 {
		fmt.Println("no update cycles recorded yet")
	}
	for i := len(st.History) - 1; i >= 0; i-- {
		h := st.History[i]
		res := "ok         "
		switch {
		case h.Interrupted:
			res = "INTERRUPTED"
		case !h.OK:
			res = "FAILED     "
		}
		fmt.Printf("%s  %s  took %-6s upgraded %-3d removed %-3d tasks %-2d restarted %d\n",
			h.Start.Local().Format("2006-01-02 15:04"), res, h.End.Sub(h.Start).Round(time.Second),
			h.Upgrades, h.Removals, h.Tasks, len(h.Restarted))
		if h.Error != "" {
			fmt.Printf("    %s\n", strings.ReplaceAll(h.Error, "\n", "\n    "))
		}
		if *verbose {
			for _, c := range h.Changes {
				fmt.Printf("    %s\n", c)
			}
			if h.ChangesTotal > len(h.Changes) {
				fmt.Printf("    ... and %d more\n", h.ChangesTotal-len(h.Changes))
			}
		}
	}
	return nil
}

func (a *App) cmdPlan(args []string) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "machine-readable output")
	refresh := fs.Bool("refresh", false, "fetch fresh package lists first (needs root)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *refresh && os.Geteuid() != 0 {
		return fmt.Errorf("-refresh needs root")
	}
	r, err := a.buildPlan(context.Background(), *refresh)
	if err != nil {
		return err
	}
	if *asJSON {
		b, _ := json.MarshalIndent(r, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	r.Print(os.Stdout)
	return nil
}

func (a *App) cmdWhy(args []string) error {
	topic := ""
	if len(args) > 0 {
		topic = args[0]
	}
	ctx := context.Background()
	show := func(title string, lines []string) {
		fmt.Println(title)
		for _, l := range lines {
			fmt.Println("  - " + l)
		}
		fmt.Println()
	}
	switch topic {
	case "":
		show("Updates:", a.whyUpdates(ctx))
		show("Restart:", a.whyRestart(ctx))
	case "updates", "update":
		show("Updates:", a.whyUpdates(ctx))
	case "restart", "reboot":
		show("Restart:", a.whyRestart(ctx))
	default:
		return fmt.Errorf("usage: autopkg why [updates|restart]")
	}
	return nil
}

func (a *App) cmdPause(args []string) error {
	d := 24 * time.Hour
	until := time.Time{}
	if len(args) > 0 {
		if args[0] == "forever" {
			until = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
		} else {
			var err error
			if d, err = parseDuration(args[0]); err != nil || d <= 0 {
				return fmt.Errorf("usage: autopkg pause [DURATION|forever]  (e.g. 12h, 3d)")
			}
		}
	}
	if until.IsZero() {
		until = time.Now().Add(d)
	}
	if _, err := a.paths.withState(func(s *State) { s.PausedUntil = until }); err != nil {
		return err
	}
	audit(fmt.Sprintf("paused until %s (%s)", until.Format(time.RFC3339), whoAmI()))
	fmt.Printf("paused until %s (scheduled updates and automatic restarts are off; `autopkg update` still works)\n",
		until.Local().Format("2006-01-02 15:04"))
	return nil
}

func (a *App) cmdResume() error {
	_, err := a.paths.withState(func(s *State) { s.PausedUntil = time.Time{} })
	if err == nil {
		fmt.Println("resumed")
	}
	return err
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func cmdCheckConfig(cfg *Config, path string) int {
	fmt.Printf("%s: OK\n\n", path)
	fmt.Printf("backend              %s\n", cfg.General.Backend)
	fmt.Printf("interval             %s (retry after failure: %s, jitter %s)\n", cfg.Update.Interval, cfg.Update.RetryInterval, cfg.Update.Jitter)
	fmt.Printf("run_at / window      %s / %s   days %v\n", orDash(cfg.Update.RunAt), orDash(cfg.Update.Window), cfg.Update.Days)
	fmt.Printf("hold                 %v\n", cfg.Update.Hold)
	fmt.Printf("safety               min free /var %d MB, /boot %d MB, max removals %d, max upgrades %d\n",
		cfg.Safety.MinFreeVarMB, cfg.Safety.MinFreeBootMB, cfg.Safety.MaxRemovals, cfg.Safety.MaxUpgrades)
	fmt.Printf("restart services     %v (verify %v, blacklist %v)\n", cfg.Services.Restart, cfg.Services.Verify, cfg.Services.Blacklist)
	fmt.Printf("health               services %v, commands %v\n", cfg.Health.Services, cfg.Health.Commands)
	fmt.Printf("kernel strategy      %v, window %s, delay %s\n", cfg.Kernel.Strategy, orDash(cfg.Kernel.RebootWindow), cfg.Kernel.RebootDelay)
	fmt.Printf("live patch sources   %v (max age %s)\n", cfg.Kernel.Livepatch.Sources, cfg.Kernel.Livepatch.MaxAge)
	fmt.Printf("notify               %v command=%s webhook=%v\n", cfg.Notify.On, orDash(cfg.Notify.Command), cfg.Notify.WebhookURL != "")
	fmt.Printf("shim                 mode=%s readonly passthrough=%v raw=%v lock_wait=%s then_update=%v confirm=%v\n",
		cfg.Shim.Mode, cfg.Shim.AllowReadonly, cfg.Shim.AllowRaw, cfg.Shim.LockWait, cfg.Shim.ThenUpdate, cfg.Shim.Confirm)
	return 0
}

// cmdRaw runs the real package manager interactively, under the lock.
func (a *App) cmdRaw(args []string) error {
	if !a.cfg.Shim.AllowRaw {
		return fmt.Errorf("raw access is disabled (shim.allow_raw = false)")
	}
	if len(args) == 0 {
		return fmt.Errorf("usage: autopkg raw <apt|apt-get|dnf|yum> [args...]")
	}
	real, ok := shimTools[args[0]]
	if !ok {
		return fmt.Errorf("unknown tool %q", args[0])
	}
	l, err := a.lockOrWait(15 * time.Minute)
	if err != nil {
		return err
	}
	defer l.release()
	slog.Warn("raw package manager invocation", "cmd", real, "args", args[1:], "uid", os.Getuid(), "sudo_user", os.Getenv("SUDO_USER"))
	audit(fmt.Sprintf("raw: %s %s (%s)", filepath.Base(real), strings.Join(args[1:], " "), whoAmI()))
	cmd := exec.Command(real, args[1:]...)
	cmd.Env = append(baseEnv(), "TERM="+os.Getenv("TERM"))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
