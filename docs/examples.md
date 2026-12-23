# Example configurations

Ready-made setups live in `examples/` (installed to `/usr/local/share/doc/autopkg/examples/`).
Every one of them is validated by the test suite, so they always load.

```sh
sudo cp examples/01-minimal-web-server.toml /etc/autopkg/config.toml   # or merge pieces into your own
autopkg check-config
autopkg -dry-run update          # shows every command, changes nothing
sudo systemctl reload autopkg
```

A file only needs the keys that differ from the defaults. Remember that an array replaces the default list.

| file | for | what it shows |
|---|---|---|
| `01-minimal-web-server.toml` | a small web server | nightly at 03:30, kexec/reboot in a quiet window, health check on nginx, mail on failure/restart |
| `02-rhel-kpatch-from-repos.toml` | RHEL / Rocky / Alma | `security_only`, live patches from the distro repos (`kpatch-patch-*`), real restart after 30 days, webhook |
| `03-ubuntu-canonical-livepatch.toml` | Ubuntu / Debian | vendor live patching (Canonical Livepatch or KernelCare), cycles only at night |
| `04-database-server-conservative.toml` | a database host | Tue/Wed night window, held packages, snapshot hook, restart veto script, never restarts by itself (`"none"`) |
| `05-fleet.toml` | many identical machines | jitter, window, longer reboot delay, chat webhook, `auto_queue`, custom block message |
| `06-custom-livepatch-command-elivepatch.toml` | your own live patch source | the `command` source, e.g. an elivepatch client behind a wrapper script |
| `07-lockdown-allowlist.toml` | locked-down appliance | task allow-list, nothing removable, no `raw` escape hatch, restart allow-list |
| `08-dry-run-trial.toml` | first day on a new machine | never restarts, debug logging, strict limits, every event notified |
| `10-apt-install-through-autopkg.toml` | people who type `apt install` | `shim.mode = "now"`: the install runs through autopkg, waits for background work, never collides |
| `11-monitoring.toml` | anyone who wants to see it working | Prometheus textfile metrics, alert ideas, an update report after every changing cycle |
| `12-arch-linux.toml` | Arch Linux | `backend = "pacman"`, kexec plus a monthly real reboot, cache cleaning, `.pacnew` reminders |
| `09-kexec-with-monthly-reboot.toml` | kexec normally, real reboot monthly | `strategy = ["kexec","reboot"]` + `full_reboot_every = "30d"` |

## Recipes

**Patch only at night, restart only at 03:00-05:00**
```toml
[update]
window = "00:00-05:00"
[kernel]
reboot_window = "03:00-05:00"
```

**kexec for updates, a real reboot every 30 days**
```toml
[kernel]
strategy = ["kexec", "reboot"]
full_reboot_every = "30d"
reboot_window = "03:00-05:00"
```

**Never restart the machine on its own, but tell me**
```toml
[kernel]
strategy = ["livepatch", "none"]
[notify]
on = ["failure", "pending"]
```

**Take a snapshot first; stop if it fails**
```toml
[hooks]
pre_update = "/usr/local/lib/autopkg/hooks/snapshot.sh create 3"
[safety]
abort_on_hook_failure = true
```

**Refuse suspicious upgrades**
```toml
[safety]
max_removals = 5
max_upgrades = 200
```
A cycle that trips a limit fails loudly and changes nothing. After you have looked: `autopkg update -force`.

**Keep a package where it is**
```toml
[update]
hold = ["postgresql-16"]
```

**Let `apt install` work, but through autopkg** (never collides with a running update)
```toml
[shim]
mode = "now"
lock_wait = "45m"
```

**Queue `apt install` for the next cycle instead, and only allow a few packages**
```toml
[shim]
mode = "queue"               # `apt install htop` is queued, not run
[tasks]
allow = ["htop", "tmux", "nginx*"]
```

**Add one unit to the restart blacklist** (arrays replace the default list, so repeat it)
```toml
[services]
blacklist = [
  "dbus.service", "dbus-broker.service", "systemd-*", "user@*", "getty@*",
  "display-manager.service", "gdm.service", "sddm.service", "lightdm.service",
  "docker.service",
]
```

## Writing a hook or health command

Anything with an absolute path works, run without a shell:

```sh
#!/bin/sh
# /usr/local/sbin/db-ready-for-restart   (used as hooks.pre_reboot)
# exit 0 = restart now, anything else = not now
[ "$(psql -Atc 'select count(*) from pg_stat_activity where state = $$active$$')" -lt 3 ]
```
Remember: `PATH` inside hooks is `/usr/sbin:/usr/bin:/sbin:/bin`, the rest of the environment is empty apart from the `AUTOPKG_*` variables.
