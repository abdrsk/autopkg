# autopkg 0.7.0

> [!CAUTION] 
> This app was made by claude, i didnt read the code. It does work tho i guess. 
  
> [!NOTE] 
> No money or goods were given to big tech while devoloping this project (i used the free version of claude)

A Go wrapper around **apt**, **dnf** and **pacman** (Arch, official repositories; no AUR) that keeps a server patched without anyone touching the package manager. Single static binary, standard library only.

- Scheduled updates on the system clock (interval, anchor time, window, weekdays, jitter), pausable
- Blocks manual `apt` / `apt-get` / `dnf` / `yum` / `pacman` with a PATH shim; read-only calls pass through. Or, with `shim.mode = "now"`, lets `sudo apt install foo` work **through autopkg**: it waits for any running update, runs the safety checks, refreshes the lists, installs, and tidies up, so it can never collide with background work
- Task queue (install / remove / purge) applied during each update; also drivable by hand
- Restarts services that run outdated libraries (blacklist / include list), verifies they come back
- Kernel: **live patch (from the distro repos, a vendor client, or your own command) → kexec → reboot**, with window, delay, loop guard; optional **periodic full reboot** (`kernel.full_reboot_every`) so kexec doesn't skip firmware forever
- Visibility: `plan`, `why`, live patch status, an update report (name, old -> new) in history and notifications, Prometheus metrics, and crash recovery (an interrupted cycle is detected, reported with the step it died in, and resumed)
- Fail-safes: disk-space and dpkg-state preflight (with self-cleaning), plan limits, hooks (snapshots), health checks, notifications, **quarantine of packages that refuse to install** so the rest still updates, flags for packages that won't update or are half-configured, recovery from corrupt state, wrong clocks, panics and temporary network failures (see docs/configuration.md, "When packages refuse to update")

## Install

```sh
unzip autopkg-0.7.0.zip && cd autopkg
sudo ./install.sh --disable-competitors      # add --enable to start the service immediately
sudo $EDITOR /etc/autopkg/config.toml        # a fully documented default config is installed
autopkg check-config
autopkg doctor                               # what weakens this setup on this host
sudo autopkg -dry-run update                 # every command a cycle would run
sudo systemctl enable --now autopkg
```

## Documentation

| | |
|---|---|
| `/etc/autopkg/config.toml` | the documented **default config**: every option with its default and an `# example:` value. Also `autopkg default-config` |
| [`docs/configuration.md`](docs/configuration.md) | reference for every option |
| [`docs/examples.md`](docs/examples.md) + `examples/*.toml` | twelve ready-made setups (web server, RHEL + kpatch, Ubuntu + Livepatch, database, fleet, custom live patch command, lockdown, first-day trial) and recipes |
| [`docs/operations.md`](docs/operations.md) | day-to-day use, "why did / didn't it ...", recovery, upgrading, removing |

The test suite checks that the default file equals the built-in defaults, that every example loads, that every option is documented, and that every TOML snippet in the docs is valid.

Prebuilt binaries for linux/amd64 and linux/arm64 are in `dist/`; or `make dist` (Go 1.21+).
Recommended packages: `needrestart` (Debian/Ubuntu and Arch), `dnf-plugins-core` (dnf4), `pacman-contrib` (Arch: paccache, pacdiff), `kexec-tools` (kexec strategy). Arch specifics (no partial upgrades, kernels under `/usr/lib/modules`, stale `db.lck`, `.pacnew` files) are in `docs/configuration.md`, "Arch Linux (pacman)".

## Commands

| command | |
|---|---|
| `autopkg daemon` | the scheduler (systemd runs this; `systemctl reload autopkg` re-reads config) |
| `autopkg update [-force] [-no-services] [-no-kernel]` | run a full cycle now |
| `autopkg kernel` | run only the kernel step |
| `autopkg install\|remove\|purge [--now] PKG…` | queue for the next cycle, or apply now |
| `autopkg tasks [list\|cancel ID\|retry\|clear]` | the queue |
| `autopkg status [-json]` / `autopkg history [-v]` | schedule, kernel, live patch state, pending restart, packages needing attention / outcome of recent cycles with the packages that changed |
| `autopkg plan [-refresh]` / `autopkg why` | what the next cycle would do (read-only) / plain-words reasons why no update or restart happened |
| `autopkg metrics` | Prometheus text (or set `[metrics] file` for the textfile collector) |
| `autopkg pause [12h\|3d\|forever]` / `resume` | stop scheduled updates **and** automatic restarts (manual `update` still works) |
| `autopkg doctor` | competing updaters, missing tools, shim coverage, space, Secure Boot, … |
| `autopkg check-config` | strict validation; unknown keys are errors |
| `autopkg default-config` | print the documented default config |
| `autopkg raw TOOL ARGS…` | logged, locked escape hatch to the real tool |
| `-dry-run` | global flag (before or after the command): log commands, change nothing |

## One cycle

1. **Preflight**: free space on `/var` and `/boot`; apt: `dpkg --audit`, auto-repaired with `dpkg --configure -a` after an interrupted run
2. `pre_update` hook (non-zero exit aborts, e.g. a failed snapshot)
3. Refresh metadata (with timeout), apply holds
4. Queued tasks, in order. Protected packages can't be removed; allow/deny lists are re-checked at run time. A task that fails `max_attempts` times is parked
5. **Plan** with a simulation: abort if the upgrade would remove more than `max_removals` packages (override once with `-force`)
6. Upgrade (`apt-get dist-upgrade`, `dnf upgrade`), optional autoremove / cache clean
7. Restart stale services minus the blacklist; each previously running unit must be active again (one retry)
8. Health checks (`[health]`); failure fails the cycle and **vetoes any restart**
9. Kernel step. If a newer kernel than the running one is installed, walk `kernel.strategy`:
   - `livepatch`: sources in order `repo` / `vendor` / `command`; counts as done when one succeeds
   - `kexec`: `kexec_file_load` first (works under Secure Boot), classic `kexec -l` as fallback
   - `reboot`
   Before kexec/reboot: window, pause, no veto, optional "nobody logged in", the new kernel's image and initramfs exist and are non-empty, package database clean, `pre_reboot` hook, `wall` warning + delay, loop guard (`min_reboot_interval`). If the restart command fails, state is rolled back and a loaded kexec image is unloaded.
10. `post_update` hook; notifications

A failure at 1–6 stops the cycle: no service restarts or reboots on top of a half-upgraded system. The outcome is saved before any restart, because a restart can kill this process. A persistent identical failure is notified once, not hourly.

## Live patching from the repositories

`kernel.livepatch.sources = ["repo", "vendor", "command"]`

- **repo** (dnf / RHEL family): maps the running kernel to its patch package (`5.14.0-427.13.1.el9_4.x86_64` → `kpatch-patch-5_14_0-427_13_1`), checks it exists in the enabled repos, installs `kpatch` + that package with dnf, enables `kpatch.service` (patches reload at boot), then verifies via `kpatch list` that a patch module is loaded and enabled. Newer revisions of an installed patch package are also picked up by the normal upgrade. If the kernel has no patch package (too old, or repo not enabled) the source fails and the chain moves on. **Debian/Ubuntu have no live patches in their repos**, so on apt this source is skipped; use `vendor` (Canonical Livepatch, KernelCare).
- **vendor**: `kcarectl --update` or `canonical-livepatch refresh`, whichever is installed.
- **command**: any command you configure in `kernel.livepatch.command` (absolute path, no shell). This is how to plug in an **elivepatch** client: I did not hard-code its CLI because I couldn't verify its flags. Example: `command = "/usr/local/bin/elivepatch-client --apply"`, `sources = ["repo", "command"]`.
- `kernel.livepatch.max_age = "30d"`: a live-patched box still has a newer kernel image waiting; after this long autopkg does a real restart anyway. Default is never.

A live patch fixes the *running* kernel for the CVEs the vendor patched; it does not make the new image current.

## Notifications, hooks, health

- `[notify]`: `command` (env `AUTOPKG_EVENT` / `AUTOPKG_MESSAGE` / `AUTOPKG_HOST`) and/or `webhook_url` (JSON POST). Events: `failure`, `success`, `reboot`, `pending`. After a restart autopkg re-runs the health checks and reports.
- `[hooks]`: `packaging/hooks/snapshot.sh` (btrfs / LVM) and `notify-mail.sh` are **examples**, installed to `/usr/local/lib/autopkg/hooks/`; adapt before use, they are not tested on real volumes.
- Every blocked shim call, raw call, `--now` change and pause is written to the system log (`journalctl -t autopkg`).

## The shim, and its limits

`install.sh` symlinks `/usr/local/bin/{apt,apt-get,dnf,yum}` to `autopkg`. Read-only calls pass through. For `install`/`remove`/`purge`/`erase`, `shim.mode` decides: `block` (default: refuse and explain), `queue` (becomes a task for the next cycle) or `now` (done immediately, through autopkg: lock wait, preflight, refresh, install, drop redundant tasks, restart stale services; plain package names only, no silently ignored options; `shim.then_update` adds a full update without the kernel step). Everything else, and anything it can't positively identify, is refused; a broken config still blocks. See `docs/configuration.md`. **Advisory only**:
- `/usr/bin/apt-get` by absolute path, Ansible's apt/dnf modules, `dpkg -i`, `rpm -i`, `pip` all bypass it.
- RHEL/Fedora `sudo` uses `secure_path` without `/usr/local/bin`, so `sudo dnf …` bypasses it. Fix: `Defaults secure_path="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"` in a sudoers drop-in. `autopkg doctor` warns about this.
- Scripts calling `apt-get install` will fail in `block` mode; use `shim.mode = "queue"` or `"now"`, or `autopkg raw`.
- Disable the distro's updaters (`install.sh --disable-competitors`); `doctor` reports any still enabled.

## Honest caveats

- "Never a vulnerability" is the goal, not a guarantee: held packages, software outside the package manager, a deferred restart window and kernels without live-patch coverage leave gaps. Watch `autopkg status` and set up `[notify]`.
- `security_only` works with dnf only. Protected-package matching is on the package *name*.
- Automatic updates occasionally break things. Use snapshots (`pre_update` hook), health checks and `max_removals`.
- apt holds that autopkg set are removed again if you drop them from `update.hold`; holds you set by hand are untouched.

## Testing status

`make test` (about 149 tests, also run under `-race`): config/TOML, scheduling, jitter, windows, kernel logic and every restart gate, plan parsing (apt, dnf4, dnf5 samples), live-patch chain, shim classification and modes, task policy and simulation guards, limits, hooks, health vetoes, service verification, notification dedup, locking, and the fault paths listed in `docs/configuration.md` ("When packages refuse to update"): quarantine and backoff, stuck and half-configured packages, repository warnings, space self-cleaning, corrupt state, wrong clocks, panics, temporary failures, restarts that never happen, broken pipes and hung grandchildren.

Real runs on Ubuntu 24.04 (apt) and, with a local repository built with makepkg, **real pacman 6.0.2** (upgrade, conflicting package isolated with `--ignore`, stale `db.lck`, `.pacnew` notice, queued install after the upgrade, upgrade-then-install, removal simulation, quarantine recovery). The pacman output samples in the tests are verbatim.
Real runs on Ubuntu 24.04 (apt): queueing, `install --now`, the simulation of 50 pending upgrades, dry-run cycles, doctor, pause/resume, the shim in every mode, lock contention, install/uninstall. **The failure handling was developed against real apt behaviour**: a local repository with a package whose postinst fails showed that dpkg upgrades everything else around it, leaves it half-configured, and that the old preflight would have frozen all updates. autopkg now handles that case end to end (flag, quarantine, continue, recover when the package is fixed); the run is reproduced in the tests with verbatim apt/dpkg output. The update report, `plan`, `why`, metrics and crash recovery were also run against real apt, including a real `kill -9` in the middle of a cycle.

**Not exercised on a real machine:** pacman on an actual Arch system (kernel detection under `/usr/lib/modules`, `needrestart`, kexec), the dnf backend (including its package snapshot via `rpm -qa`), the Canonical Livepatch / KernelCare status parsers (written against their documented output; unreadable output is shown as "state unknown") (including its failed-package parsing, which is best effort), `kpatch`/`kcarectl`/`canonical-livepatch` runs, a real kexec/reboot, `needrestart` / `dnf needs-restarting` on live output, the example hooks. Try these in a VM first.

## Layout

```
main.go app.go daemon.go      CLI, update cycle, scheduler
attention.go                  quarantine, stuck/broken flags, panic recovery, transient failures
backend.go livepatch.go       apt + dnf, live patch sources
kernel.go services.go         kernel strategy and gates, service restarts
safety.go                     preflight, task policy, hooks, notify, health
shim.go doctor.go             the blocking shim, host checks
config.go toml.go             config + minimal TOML parser
state.go lock.go runner.go    persisted state, flock, command runner
install.sh uninstall.sh       installer (binary, config, shims, docs) and remover
packaging/                    systemd unit, default config, example hooks
examples/ docs/               example configs; configuration, examples, operations guides
```
