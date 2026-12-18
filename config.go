package main

import (
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

const defaultConfigFile = "/etc/autopkg/config.toml"

type Config struct {
	DryRun bool `json:"-"`

	General struct {
		Backend string // auto | apt | dnf
	}
	Update struct {
		Interval      time.Duration
		RunAt         string // optional HH:MM anchor (intervals of 1d or more)
		RetryInterval time.Duration
		Hold          []string
		Autoremove    bool
	}
	Tasks struct {
		MaxAttempts int
	}
	Services struct {
		Restart   bool
		Blacklist []string
	}
	Kernel struct {
		Strategy          []string // ordered: livepatch, kexec, reboot, none
		RebootWindow      string   // HH:MM-HH:MM, empty = any time
		RebootDelay       time.Duration
		MinRebootInterval time.Duration
		RebootIfRequired  bool
		LivepatchCommand  string
	}
	Shim struct {
		AllowReadonly bool
		AutoQueue     bool
		AllowRaw      bool
	}
}

func defaultConfig() *Config {
	c := &Config{}
	c.General.Backend = "auto"
	c.Update.Interval = 24 * time.Hour
	c.Update.RetryInterval = time.Hour
	c.Tasks.MaxAttempts = 3
	c.Services.Restart = true
	c.Services.Blacklist = []string{
		"dbus.service", "dbus-broker.service", "systemd-*", "user@*", "getty@*",
		"display-manager.service", "gdm.service", "sddm.service", "lightdm.service",
	}
	c.Kernel.Strategy = []string{"livepatch", "kexec", "reboot"}
	c.Kernel.RebootDelay = time.Minute
	c.Kernel.MinRebootInterval = 6 * time.Hour
	c.Kernel.RebootIfRequired = true
	c.Shim.AllowReadonly = true
	c.Shim.AllowRaw = true
	return c
}

// loadConfig reads path. A missing file yields the defaults. Unknown keys and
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

type decoder struct{ errs []string }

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

func (d *decoder) take(t map[string]any, tbl, key string) (any, bool) {
	v, ok := t[key]
	if ok {
		delete(t, key)
	}
	return v, ok
}

func (d *decoder) str(t map[string]any, tbl, key string, dst *string) {
	if v, ok := d.take(t, tbl, key); ok {
		if s, ok := v.(string); ok {
			*dst = s
		} else {
			d.errf("%s.%s: expected a string", tbl, key)
		}
	}
}

func (d *decoder) boolean(t map[string]any, tbl, key string, dst *bool) {
	if v, ok := d.take(t, tbl, key); ok {
		if b, ok := v.(bool); ok {
			*dst = b
		} else {
			d.errf("%s.%s: expected true or false", tbl, key)
		}
	}
}

func (d *decoder) integer(t map[string]any, tbl, key string, dst *int) {
	if v, ok := d.take(t, tbl, key); ok {
		if n, ok := v.(int64); ok {
			*dst = int(n)
		} else {
			d.errf("%s.%s: expected an integer", tbl, key)
		}
	}
}

func (d *decoder) strs(t map[string]any, tbl, key string, dst *[]string) {
	if v, ok := d.take(t, tbl, key); ok {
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
		*dst = out
	}
}

func (d *decoder) dur(t map[string]any, tbl, key string, dst *time.Duration) {
	var s string
	if v, ok := t[key]; ok {
		if _, isStr := v.(string); !isStr {
			d.errf("%s.%s: expected a duration string like \"24h\"", tbl, key)
			delete(t, key)
			return
		}
	}
	has := false
	if _, ok := t[key]; ok {
		has = true
	}
	d.str(t, tbl, key, &s)
	if !has {
		return
	}
	v, err := parseDuration(s)
	if err != nil {
		d.errf("%s.%s: %v", tbl, key, err)
		return
	}
	*dst = v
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

	g := d.table(doc, "general")
	d.str(g, "general", "backend", &c.General.Backend)
	d.leftovers("general", g)

	u := d.table(doc, "update")
	d.dur(u, "update", "interval", &c.Update.Interval)
	d.str(u, "update", "run_at", &c.Update.RunAt)
	d.dur(u, "update", "retry_interval", &c.Update.RetryInterval)
	d.strs(u, "update", "hold", &c.Update.Hold)
	d.boolean(u, "update", "autoremove", &c.Update.Autoremove)
	d.leftovers("update", u)

	t := d.table(doc, "tasks")
	d.integer(t, "tasks", "max_attempts", &c.Tasks.MaxAttempts)
	d.leftovers("tasks", t)

	s := d.table(doc, "services")
	d.boolean(s, "services", "restart", &c.Services.Restart)
	d.strs(s, "services", "blacklist", &c.Services.Blacklist)
	d.leftovers("services", s)

	k := d.table(doc, "kernel")
	d.strs(k, "kernel", "strategy", &c.Kernel.Strategy)
	d.str(k, "kernel", "reboot_window", &c.Kernel.RebootWindow)
	d.dur(k, "kernel", "reboot_delay", &c.Kernel.RebootDelay)
	d.dur(k, "kernel", "min_reboot_interval", &c.Kernel.MinRebootInterval)
	d.boolean(k, "kernel", "reboot_if_required", &c.Kernel.RebootIfRequired)
	d.str(k, "kernel", "livepatch_command", &c.Kernel.LivepatchCommand)
	d.leftovers("kernel", k)

	sh := d.table(doc, "shim")
	d.boolean(sh, "shim", "allow_readonly", &c.Shim.AllowReadonly)
	d.boolean(sh, "shim", "auto_queue", &c.Shim.AutoQueue)
	d.boolean(sh, "shim", "allow_raw", &c.Shim.AllowRaw)
	d.leftovers("shim", sh)

	d.leftovers("", doc)

	if len(d.errs) == 0 {
		d.errs = append(d.errs, c.validate()...)
	}
	if len(d.errs) > 0 {
		return fmt.Errorf("%s", strings.Join(d.errs, "; "))
	}
	return nil
}

func (c *Config) validate() []string {
	var e []string
	switch c.General.Backend {
	case "auto", "apt", "dnf":
	default:
		e = append(e, `general.backend must be "auto", "apt" or "dnf"`)
	}
	if c.Update.Interval < 5*time.Minute {
		e = append(e, "update.interval must be at least 5m")
	}
	if c.Update.RetryInterval < time.Minute {
		e = append(e, "update.retry_interval must be at least 1m")
	}
	if c.Update.RunAt != "" {
		if _, _, err := parseClock(c.Update.RunAt); err != nil {
			e = append(e, "update.run_at: "+err.Error())
		} else if c.Update.Interval < 24*time.Hour {
			e = append(e, "update.run_at needs update.interval of 24h or more")
		}
	}
	for _, h := range c.Update.Hold {
		if !pkgRe.MatchString(h) {
			e = append(e, fmt.Sprintf("update.hold: invalid package name %q", h))
		}
	}
	if c.Tasks.MaxAttempts < 1 {
		e = append(e, "tasks.max_attempts must be at least 1")
	}
	for _, p := range c.Services.Blacklist {
		if _, err := path.Match(p, "x"); err != nil {
			e = append(e, fmt.Sprintf("services.blacklist: bad pattern %q", p))
		}
	}
	for _, s := range c.Kernel.Strategy {
		switch s {
		case "livepatch", "kexec", "reboot", "none":
		default:
			e = append(e, fmt.Sprintf("kernel.strategy: unknown mode %q (livepatch, kexec, reboot, none)", s))
		}
	}
	if _, err := inWindow(c.Kernel.RebootWindow, time.Now()); err != nil {
		e = append(e, "kernel.reboot_window: "+err.Error())
	}
	return e
}
