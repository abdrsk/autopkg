package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const version = "0.1.0"

const usage = `autopkg - scheduled, locked, auto-updating wrapper around apt and dnf

usage: autopkg [-config FILE] [-dry-run] <command> [args]

commands:
  daemon                     run the scheduler (this is what the systemd unit runs)
  update                     run a full update cycle now
  install [--now] PKG...     queue an install for the next update (or do it now)
  remove  [--now] PKG...     queue a removal for the next update (or do it now)
  tasks [list]               show the task queue
  tasks cancel ID            drop a queued task
  tasks retry                give failed tasks a fresh set of attempts
  tasks clear                drop all tasks
  status                     schedule, queue, kernel and reboot state
  check-config               validate the config file and print the effective settings
  raw TOOL ARGS...           escape hatch: run the real apt/apt-get/dnf/yum under the lock
  version

Invoked as apt, apt-get, dnf or yum (via symlinks in /usr/local/bin) it acts as
the blocking shim for manual package manager calls.
`

func main() { os.Exit(run(os.Args)) }

func setupLogging() {
	opts := &slog.HandlerOptions{}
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

func configPath() string { return envOr("AUTOPKG_CONFIG", defaultConfigFile) }

func run(argv []string) int {
	setupLogging()

	if base := filepath.Base(argv[0]); isShimName(base) {
		cfg, err := loadConfig(configPath())
		if err != nil {
			cfg = defaultConfig() // a broken config must not open the gate
		}
		return shimMain(base, argv[1:], cfg)
	}

	fs := flag.NewFlagSet("autopkg", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfgPath := fs.String("config", configPath(), "config file")
	dry := fs.Bool("dry-run", false, "log what would be done without doing it")
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	if err := fs.Parse(argv[1:]); err != nil {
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
	cmd, args := rest[0], rest[1:]

	if cmd == "version" {
		fmt.Println("autopkg", version)
		return 0
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "autopkg: config error:", err)
		return 1
	}
	cfg.DryRun = *dry

	if cmd == "check-config" {
		return cmdCheckConfig(cfg, *cfgPath)
	}
	needRoot := cmd != "status" && !(cmd == "tasks" && (len(args) == 0 || args[0] == "list"))
	if needRoot && os.Geteuid() != 0 && !*dry {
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
		rerr = app.cmdUpdate()
	case "install", "remove":
		rerr = app.cmdChange(cmd, args)
	case "tasks":
		rerr = app.cmdTasks(args)
	case "status":
		rerr = app.cmdStatus()
	case "raw":
		rerr = app.cmdRaw(args)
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

func (a *App) cmdUpdate() error {
	l, err := a.lockOrWait(30 * time.Minute)
	if err != nil {
		return err
	}
	defer l.release()
	return a.runUpdate(context.Background())
}

func (a *App) cmdChange(action string, args []string) error {
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	now := fs.Bool("now", false, "apply immediately instead of queueing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pkgs := fs.Args()
	if err := validPackages(pkgs); err != nil {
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
	l, err := a.lockOrWait(15 * time.Minute)
	if err != nil {
		return err
	}
	defer l.release()
	ctx := context.Background()
	if err := a.be.Refresh(ctx); err != nil {
		return err
	}
	if action == "install" {
		return a.be.Install(ctx, pkgs)
	}
	return a.be.Remove(ctx, pkgs)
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

func (a *App) cmdStatus() error {
	st, err := a.paths.loadState()
	if err != nil {
		return err
	}
	fmt.Printf("backend:        %s\n", a.be.Name())
	fmt.Printf("interval:       %s", a.cfg.Update.Interval)
	if a.cfg.Update.RunAt != "" {
		fmt.Printf(" (anchored at %s)", a.cfg.Update.RunAt)
	}
	fmt.Println()
	ts := func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return t.Local().Format("2006-01-02 15:04:05")
	}
	fmt.Printf("last run:       %s\n", ts(st.LastRun))
	fmt.Printf("last success:   %s\n", ts(st.LastSuccess))
	if st.LastError != "" {
		fmt.Printf("last error:     %s\n", st.LastError)
	}
	fmt.Printf("next run:       %s\n", ts(nextRun(a.cfg, st, time.Now(), time.Now())))
	running := kernelRelease()
	newest := newestKernel(a.paths.Boot, running)
	fmt.Printf("kernel:         running %s, newest installed %s\n", running, orDash(newest))
	if st.RebootPending {
		fmt.Printf("restart:        PENDING (%s)\n", st.RebootReason)
	}
	pending := 0
	for _, t := range st.Tasks {
		if !t.Failed {
			pending++
		}
	}
	fmt.Printf("tasks:          %d pending, %d failed\n", pending, len(st.Tasks)-pending)
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func cmdCheckConfig(cfg *Config, path string) int {
	fmt.Printf("%s: OK\n\n", path)
	fmt.Printf("backend            %s\n", cfg.General.Backend)
	fmt.Printf("interval           %s (retry after failure: %s)\n", cfg.Update.Interval, cfg.Update.RetryInterval)
	fmt.Printf("run_at             %s\n", orDash(cfg.Update.RunAt))
	fmt.Printf("hold               %v\n", cfg.Update.Hold)
	fmt.Printf("restart services   %v (blacklist %v)\n", cfg.Services.Restart, cfg.Services.Blacklist)
	fmt.Printf("kernel strategy    %v, window %s, delay %s\n", cfg.Kernel.Strategy, orDash(cfg.Kernel.RebootWindow), cfg.Kernel.RebootDelay)
	fmt.Printf("shim               readonly passthrough=%v auto_queue=%v raw=%v\n", cfg.Shim.AllowReadonly, cfg.Shim.AutoQueue, cfg.Shim.AllowRaw)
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
	cmd := exec.Command(real, args[1:]...)
	cmd.Env = append(baseEnv(), "TERM="+os.Getenv("TERM"))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
