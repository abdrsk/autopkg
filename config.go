package main

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

const defaultConfigFile = "/etc/autopkg/config.toml"

type Config struct {
	DryRun bool

	General struct {
		Backend  string // auto | apt | dnf | pacman
		LogLevel string // debug | info | warn | error
	}
	Update struct {
		Interval       time.Duration
		RunAt          string // optional HH:MM anchor (intervals of 1d or more)
		RetryInterval  time.Duration
		Jitter         time.Duration // random extra delay, to spread a fleet
		Window         string        // HH:MM-HH:MM: scheduled cycles only start inside it
		Days           []string      // mon..sun: scheduled cycles only start on these days
		Hold           []string
		Autoremove     bool
		CleanCache     bool
		SecurityOnly   bool // dnf only
		RefreshTimeout time.Duration
		UpgradeTimeout time.Duration // 0 = none (killing dpkg/rpm mid-run is risky)
	}
	Tasks struct {
		MaxAttempts int
		Protected   []string // package globs that tasks may never remove
		Allow       []string // if non-empty, only these globs may be installed
		Deny        []string // globs that may never be installed
	}
	Safety struct {
		MinFreeVarMB      int
		MinFreeBootMB     int
		MaxRemovals       int // abort if an upgrade would remove more packages than this (0 = off)
		MaxUpgrades       int // abort if an upgrade would touch more packages than this (0 = off)
		AutoRepair        bool
		AbortOnHookFailed bool
		AutoCleanup       bool          // free space (cache, old kernels) when /var or /boot is too full
		Quarantine        bool          // hold back packages that fail to install so the rest still updates
		QuarantineRetry   time.Duration // first retry delay; doubles with each repeated failure, capped at 30d
		StuckAfter        time.Duration // flag a package that stays upgradable this long after upgrades
	}
	Hooks struct {
		PreUpdate  string
		PostUpdate string
		PreReboot  string
		Timeout    time.Duration
	}
	Services struct {
		Restart       bool
		Blacklist     []string
		Include       []string // if non-empty, only these units are restarted
		Verify        bool
		VerifyTimeout time.Duration
		RestartPause  time.Duration
	}
	Health struct {
		Commands             []string
		Services             []string
		Retries              int
		Interval             time.Duration
		AbortRebootOnFailure bool
	}
	Kernel struct {
		Strategy          []string // ordered: livepatch, kexec, reboot, none
		RebootWindow      string
		RebootDelay       time.Duration
		MinRebootInterval time.Duration
		RebootIfRequired  bool
		DeferIfLoggedIn   bool
		FullRebootEvery   time.Duration // force a real reboot when the last one is older than this (0 = never)
		Livepatch         struct {
			Sources []string // repo | vendor | command, tried in order
			Command string   // for the "command" source (e.g. an elivepatch client call)
			MaxAge  time.Duration
		}
	}
	Notify struct {
		Command    string
		WebhookURL string
		On         []string // failure | success | reboot | pending
	}
	Metrics struct {
		File string // Prometheus textfile (node_exporter textfile collector); empty = off
	}
	Shim struct {
		AllowReadonly bool
		Mode          string // block | queue | now: what `apt install foo` does
		LockWait      time.Duration
		ThenUpdate    bool
		Confirm       bool
		AutoQueue     bool // deprecated: same as Mode = "queue"
		AllowRaw      bool
		Message       string
	}
}

func defaultConfig() *Config {
	c := &Config{}
	c.General.Backend = "auto"
	c.General.LogLevel = "info"
	c.Update.Interval = 24 * time.Hour
	c.Update.RetryInterval = time.Hour
	c.Update.RefreshTimeout = 20 * time.Minute
	c.Tasks.MaxAttempts = 3
	c.Tasks.Protected = []string{
		"sudo", "openssh-server", "openssh-clients", "openssh", "systemd", "systemd-*", "dpkg", "apt", "apt-get",
		"dnf", "yum", "rpm", "libc6", "glibc", "bash", "coreutils", "util-linux", "login",
		"kernel", "kernel-core*", "kernel-modules*", "linux-image-*", "linux-base", "grub*", "shim*",
		"pacman", "pacman-*", "linux", "linux-lts", "linux-zen", "linux-hardened", "linux-firmware", "base", "filesystem", "archlinux-keyring",
	}
	c.Safety.MinFreeVarMB = 500
	c.Safety.MinFreeBootMB = 100
	c.Safety.MaxRemovals = 25
	c.Safety.AutoRepair = true
	c.Safety.AbortOnHookFailed = true
	c.Safety.AutoCleanup = true
	c.Safety.Quarantine = true
	c.Safety.QuarantineRetry = 3 * 24 * time.Hour
	c.Safety.StuckAfter = 3 * 24 * time.Hour
	c.Hooks.Timeout = 10 * time.Minute
	c.Services.Restart = true
	c.Services.Blacklist = []string{
		"dbus.service", "dbus-broker.service", "systemd-*", "user@*", "getty@*",
		"display-manager.service", "gdm.service", "sddm.service", "lightdm.service",
	}
	c.Services.Verify = true
	c.Services.VerifyTimeout = 30 * time.Second
	c.Health.Retries = 3
	c.Health.Interval = 10 * time.Second
	c.Health.AbortRebootOnFailure = true
	c.Kernel.Strategy = []string{"livepatch", "kexec", "reboot"}
	c.Kernel.RebootDelay = time.Minute
	c.Kernel.MinRebootInterval = 6 * time.Hour
	c.Kernel.RebootIfRequired = true
	c.Kernel.Livepatch.Sources = []string{"repo", "vendor"}
	c.Notify.On = []string{"failure", "reboot", "attention"}
	c.Shim.AllowReadonly = true
	c.Shim.Mode = "block"
	c.Shim.LockWait = 30 * time.Minute
	c.Shim.Confirm = true
	c.Shim.AllowRaw = true
	return c
}

// loadConfig reads p. A missing file yields the defaults. Unknown keys and
// invalid values are errors: a typo in a security tool should be loud.
func loadConfig(p string) (*Config, error) {
	cfg := defaultConfig()
	src, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	doc, err := parseTOML(string(src))
	if err != nil {
		return cfg, fmt.Errorf("%s: %v", p, err)
	}
	if err := decodeConfig(cfg, doc); err != nil {
		return cfg, fmt.Errorf("%s: %v", p, err)
	}
	return cfg, nil
}

type decoder struct {
	errs  []string
	known []string // every "section.key" the decoder looked for (used by tests to keep docs complete)
}

func (d *decoder) errf(f string, a ...any) { d.errs = append(d.errs, fmt.Sprintf(f, a...)) }

func (d *decoder) table(m map[string]any, key string) map[string]any {
	v, ok := m[key]
	if !ok {
		return map[string]any{}
	}
	delete(m, key)
	t, ok := v.(map[string]any)
	if !ok {
		d.errf("%s: expected a table", key)
		return map[string]any{}
	}
	return t
}

func (d *decoder) take(t map[string]any, key string) (any, bool) {
	v, ok := t[key]
	if ok {
		delete(t, key)
	}
	return v, ok
}

func (d *decoder) str(t map[string]any, tbl, key string, dst *string) {
	d.known = append(d.known, tbl+"."+key)
	if v, ok := d.take(t, key); ok {
		if s, ok := v.(string); ok {
			*dst = s
		} else {
			d.errf("%s.%s: expected a string", tbl, key)
		}
	}
}

func (d *decoder) boolean(t map[string]any, tbl, key string, dst *bool) {
	d.known = append(d.known, tbl+"."+key)
	if v, ok := d.take(t, key); ok {
		if b, ok := v.(bool); ok {
			*dst = b
		} else {
			d.errf("%s.%s: expected true or false", tbl, key)
		}
	}
}

func (d *decoder) integer(t map[string]any, tbl, key string, dst *int) {
	d.known = append(d.known, tbl+"."+key)
	if v, ok := d.take(t, key); ok {
		if n, ok := v.(int64); ok {
			*dst = int(n)
		} else {
			d.errf("%s.%s: expected an integer", tbl, key)
		}
	}
}

func (d *decoder) strs(t map[string]any, tbl, key string, dst *[]string) {
	d.known = append(d.known, tbl+"."+key)
	if v, ok := d.take(t, key); ok {
		arr, ok := v.([]any)
		if !ok {
			d.errf("%s.%s: expected an array of strings", tbl, key)
			return
		}
		out := []string{}
		for _, e := range arr {
			s, ok := e.(string)
			if !ok {
				d.errf("%s.%s: expected an array of strings", tbl, key)
				return
			}
			out = append(out, s)
		}
		if len(out) == 0 {
			out = nil // "[]" and "unset" mean the same once the default list was replaced
		}
		*dst = out
	}
}

func (d *decoder) dur(t map[string]any, tbl, key string, dst *time.Duration) {
	d.known = append(d.known, tbl+"."+key)
	v, ok := d.take(t, key)
	if !ok {
		return
	}
	s, isStr := v.(string)
	if !isStr {
		d.errf("%s.%s: expected a duration string like \"24h\"", tbl, key)
		return
	}
	dur, err := parseDuration(s)
	if err != nil {
		d.errf("%s.%s: %v", tbl, key, err)
		return
	}
	*dst = dur
}

func (d *decoder) leftovers(tbl string, t map[string]any) {
	keys := make([]string, 0, len(t))
	for k := range t {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if tbl == "" {
			d.errf("unknown section or key %q", k)
		} else {
			d.errf("unknown key %q in [%s]", k, tbl)
		}
	}
}

func decodeConfig(c *Config, doc map[string]any) error {
	d := &decoder{}
	d.decode(c, doc)
	if len(d.errs) == 0 {
		d.errs = append(d.errs, c.validate()...)
	}
	if len(d.errs) > 0 {
		return fmt.Errorf("%s", strings.Join(d.errs, "; "))
	}
	return nil
}

func (d *decoder) decode(c *Config, doc map[string]any) {

	g := d.table(doc, "general")
	d.str(g, "general", "backend", &c.General.Backend)
	d.str(g, "general", "log_level", &c.General.LogLevel)
	d.leftovers("general", g)

	u := d.table(doc, "update")
	d.dur(u, "update", "interval", &c.Update.Interval)
	d.str(u, "update", "run_at", &c.Update.RunAt)
	d.dur(u, "update", "retry_interval", &c.Update.RetryInterval)
	d.dur(u, "update", "jitter", &c.Update.Jitter)
	d.str(u, "update", "window", &c.Update.Window)
	d.strs(u, "update", "days", &c.Update.Days)
	d.strs(u, "update", "hold", &c.Update.Hold)
	d.boolean(u, "update", "autoremove", &c.Update.Autoremove)
	d.boolean(u, "update", "clean_cache", &c.Update.CleanCache)
	d.boolean(u, "update", "security_only", &c.Update.SecurityOnly)
	d.dur(u, "update", "refresh_timeout", &c.Update.RefreshTimeout)
	d.dur(u, "update", "upgrade_timeout", &c.Update.UpgradeTimeout)
	d.leftovers("update", u)

	t := d.table(doc, "tasks")
	d.integer(t, "tasks", "max_attempts", &c.Tasks.MaxAttempts)
	d.strs(t, "tasks", "protected", &c.Tasks.Protected)
	d.strs(t, "tasks", "allow", &c.Tasks.Allow)
	d.strs(t, "tasks", "deny", &c.Tasks.Deny)
	d.leftovers("tasks", t)

	sf := d.table(doc, "safety")
	d.integer(sf, "safety", "min_free_var_mb", &c.Safety.MinFreeVarMB)
	d.integer(sf, "safety", "min_free_boot_mb", &c.Safety.MinFreeBootMB)
	d.integer(sf, "safety", "max_removals", &c.Safety.MaxRemovals)
	d.integer(sf, "safety", "max_upgrades", &c.Safety.MaxUpgrades)
	d.boolean(sf, "safety", "auto_repair", &c.Safety.AutoRepair)
	d.boolean(sf, "safety", "abort_on_hook_failure", &c.Safety.AbortOnHookFailed)
	d.boolean(sf, "safety", "auto_cleanup", &c.Safety.AutoCleanup)
	d.boolean(sf, "safety", "quarantine", &c.Safety.Quarantine)
	d.dur(sf, "safety", "quarantine_retry", &c.Safety.QuarantineRetry)
	d.dur(sf, "safety", "stuck_after", &c.Safety.StuckAfter)
	d.leftovers("safety", sf)

	h := d.table(doc, "hooks")
	d.str(h, "hooks", "pre_update", &c.Hooks.PreUpdate)
	d.str(h, "hooks", "post_update", &c.Hooks.PostUpdate)
	d.str(h, "hooks", "pre_reboot", &c.Hooks.PreReboot)
	d.dur(h, "hooks", "timeout", &c.Hooks.Timeout)
	d.leftovers("hooks", h)

	s := d.table(doc, "services")
	d.boolean(s, "services", "restart", &c.Services.Restart)
	d.strs(s, "services", "blacklist", &c.Services.Blacklist)
	d.strs(s, "services", "include", &c.Services.Include)
	d.boolean(s, "services", "verify", &c.Services.Verify)
	d.dur(s, "services", "verify_timeout", &c.Services.VerifyTimeout)
	d.dur(s, "services", "restart_pause", &c.Services.RestartPause)
	d.leftovers("services", s)

	hl := d.table(doc, "health")
	d.strs(hl, "health", "commands", &c.Health.Commands)
	d.strs(hl, "health", "services", &c.Health.Services)
	d.integer(hl, "health", "retries", &c.Health.Retries)
	d.dur(hl, "health", "interval", &c.Health.Interval)
	d.boolean(hl, "health", "abort_reboot_on_failure", &c.Health.AbortRebootOnFailure)
	d.leftovers("health", hl)

	k := d.table(doc, "kernel")
	d.strs(k, "kernel", "strategy", &c.Kernel.Strategy)
	d.str(k, "kernel", "reboot_window", &c.Kernel.RebootWindow)
	d.dur(k, "kernel", "reboot_delay", &c.Kernel.RebootDelay)
	d.dur(k, "kernel", "min_reboot_interval", &c.Kernel.MinRebootInterval)
	d.boolean(k, "kernel", "reboot_if_required", &c.Kernel.RebootIfRequired)
	d.boolean(k, "kernel", "defer_if_logged_in", &c.Kernel.DeferIfLoggedIn)
	d.dur(k, "kernel", "full_reboot_every", &c.Kernel.FullRebootEvery)
	var legacy string
	d.str(k, "kernel", "livepatch_command", &legacy) // v0.1 name
	lp := d.table(k, "livepatch")
	d.strs(lp, "kernel.livepatch", "sources", &c.Kernel.Livepatch.Sources)
	d.str(lp, "kernel.livepatch", "command", &c.Kernel.Livepatch.Command)
	d.dur(lp, "kernel.livepatch", "max_age", &c.Kernel.Livepatch.MaxAge)
	d.leftovers("kernel.livepatch", lp)
	d.leftovers("kernel", k)
	if legacy != "" && c.Kernel.Livepatch.Command == "" {
		slog.Warn("kernel.livepatch_command is deprecated; use [kernel.livepatch] command and sources")
		c.Kernel.Livepatch.Command = legacy
		c.Kernel.Livepatch.Sources = append([]string{"command"}, c.Kernel.Livepatch.Sources...)
	}

	n := d.table(doc, "notify")
	d.str(n, "notify", "command", &c.Notify.Command)
	d.str(n, "notify", "webhook_url", &c.Notify.WebhookURL)
	d.strs(n, "notify", "on", &c.Notify.On)
	d.leftovers("notify", n)

	mt := d.table(doc, "metrics")
	d.str(mt, "metrics", "file", &c.Metrics.File)
	d.leftovers("metrics", mt)

	sh := d.table(doc, "shim")
	d.boolean(sh, "shim", "allow_readonly", &c.Shim.AllowReadonly)
	_, modeGiven := sh["mode"]
	d.str(sh, "shim", "mode", &c.Shim.Mode)
	d.dur(sh, "shim", "lock_wait", &c.Shim.LockWait)
	d.boolean(sh, "shim", "then_update", &c.Shim.ThenUpdate)
	d.boolean(sh, "shim", "confirm", &c.Shim.Confirm)
	d.boolean(sh, "shim", "auto_queue", &c.Shim.AutoQueue) // deprecated
	d.boolean(sh, "shim", "allow_raw", &c.Shim.AllowRaw)
	d.str(sh, "shim", "message", &c.Shim.Message)
	d.leftovers("shim", sh)
	if c.Shim.AutoQueue && !modeGiven {
		slog.Warn("shim.auto_queue is deprecated; use shim.mode = \"queue\"")
		c.Shim.Mode = "queue"
	}

	d.leftovers("", doc)
}

// configKeys lists every option the config file understands, as "section.key".
func configKeys() []string {
	d := &decoder{}
	d.decode(defaultConfig(), map[string]any{})
	return d.known
}

func (c *Config) validate() []string {
	var e []string
	add := func(f string, a ...any) { e = append(e, fmt.Sprintf(f, a...)) }

	switch c.General.Backend {
	case "auto", "apt", "dnf", "pacman":
	default:
		add(`general.backend must be "auto", "apt", "dnf" or "pacman"`)
	}
	if _, ok := logLevels[c.General.LogLevel]; !ok {
		add(`general.log_level must be debug, info, warn or error`)
	}
	if c.Update.Interval < 5*time.Minute {
		add("update.interval must be at least 5m")
	}
	if c.Update.RetryInterval < time.Minute {
		add("update.retry_interval must be at least 1m")
	}
	if c.Update.Jitter >= c.Update.Interval {
		add("update.jitter must be smaller than update.interval")
	}
	if c.Update.RunAt != "" {
		if _, _, err := parseClock(c.Update.RunAt); err != nil {
			add("update.run_at: %v", err)
		} else if c.Update.Interval < 24*time.Hour {
			add("update.run_at needs update.interval of 24h or more")
		}
	}
	if _, err := inWindow(c.Update.Window, time.Now()); err != nil {
		add("update.window: %v", err)
	}
	for _, d := range c.Update.Days {
		if _, ok := weekdayNames[strings.ToLower(strings.TrimSpace(d))]; !ok {
			add("update.days: unknown day %q (mon, tue, wed, thu, fri, sat, sun)", d)
		}
	}
	for _, h := range c.Update.Hold {
		if !pkgRe.MatchString(h) {
			add("update.hold: invalid package name %q", h)
		}
	}
	if c.Update.RefreshTimeout < time.Minute {
		add("update.refresh_timeout must be at least 1m")
	}
	if c.Tasks.MaxAttempts < 1 {
		add("tasks.max_attempts must be at least 1")
	}
	for name, list := range map[string][]string{
		"tasks.protected": c.Tasks.Protected, "tasks.allow": c.Tasks.Allow, "tasks.deny": c.Tasks.Deny,
		"services.blacklist": c.Services.Blacklist, "services.include": c.Services.Include,
	} {
		for _, p := range list {
			if _, err := path.Match(p, "x"); err != nil {
				add("%s: bad pattern %q", name, p)
			}
		}
	}
	if c.Safety.MinFreeVarMB < 0 || c.Safety.MinFreeBootMB < 0 || c.Safety.MaxRemovals < 0 || c.Safety.MaxUpgrades < 0 {
		add("safety limits must not be negative")
	}
	for name, cmd := range map[string]string{
		"hooks.pre_update": c.Hooks.PreUpdate, "hooks.post_update": c.Hooks.PostUpdate,
		"hooks.pre_reboot": c.Hooks.PreReboot, "notify.command": c.Notify.Command,
		"kernel.livepatch.command": c.Kernel.Livepatch.Command,
	} {
		if err := cmdlineOK(cmd); err != nil {
			add("%s: %v", name, err)
		}
	}
	for _, cmd := range c.Health.Commands {
		if err := cmdlineOK(cmd); err != nil || strings.TrimSpace(cmd) == "" {
			add("health.commands: %q must be an absolute path with arguments", cmd)
		}
	}
	for _, s := range c.Health.Services {
		if normalizeUnit(s) == "" {
			add("health.services: bad unit name %q", s)
		}
	}
	if c.Safety.QuarantineRetry < time.Hour {
		add("safety.quarantine_retry must be at least 1h")
	}
	if c.Safety.StuckAfter < time.Hour {
		add("safety.stuck_after must be at least 1h")
	}
	if c.Hooks.Timeout < time.Second {
		add("hooks.timeout must be at least 1s")
	}
	if c.Health.Retries < 1 {
		add("health.retries must be at least 1")
	}
	for _, s := range c.Kernel.Strategy {
		switch s {
		case "livepatch", "kexec", "reboot", "none":
		default:
			add("kernel.strategy: unknown mode %q (livepatch, kexec, reboot, none)", s)
		}
	}
	for _, s := range c.Kernel.Livepatch.Sources {
		switch s {
		case "repo", "vendor":
		case "command":
			if strings.TrimSpace(c.Kernel.Livepatch.Command) == "" {
				add(`kernel.livepatch: source "command" needs kernel.livepatch.command`)
			}
		default:
			add("kernel.livepatch.sources: unknown source %q (repo, vendor, command)", s)
		}
	}
	if c.Kernel.FullRebootEvery != 0 && c.Kernel.FullRebootEvery < time.Hour {
		add("kernel.full_reboot_every must be 0 (off) or at least 1h")
	}
	if _, err := inWindow(c.Kernel.RebootWindow, time.Now()); err != nil {
		add("kernel.reboot_window: %v", err)
	}
	if c.Metrics.File != "" && !strings.HasPrefix(c.Metrics.File, "/") {
		add("metrics.file must be an absolute path")
	}
	switch c.Shim.Mode {
	case "block", "queue", "now":
	default:
		add(`shim.mode must be "block", "queue" or "now"`)
	}
	if c.Shim.LockWait < time.Second {
		add("shim.lock_wait must be at least 1s")
	}
	for _, ev := range c.Notify.On {
		switch ev {
		case "failure", "success", "reboot", "pending", "attention", "report":
		default:
			add("notify.on: unknown event %q (failure, success, reboot, pending, attention, report)", ev)
		}
	}
	if c.Notify.WebhookURL != "" {
		if u, err := url.Parse(c.Notify.WebhookURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			add("notify.webhook_url must be an http(s) URL")
		}
	}
	return e
}

var logLevels = map[string]slog.Level{
	"debug": slog.LevelDebug, "info": slog.LevelInfo, "warn": slog.LevelWarn, "error": slog.LevelError,
}
