# Configuration reference

File: `/etc/autopkg/config.toml` (TOML). Print the documented defaults with `autopkg default-config`.
Check a file with `autopkg check-config`; apply changes with `systemctl reload autopkg`.

General rules

- Every key is optional; a missing file means all defaults.
- Unknown keys, wrong types and invalid values are **errors**. The daemon refuses to start, and a reload with a bad file keeps the old config.
- An array **replaces** the default list; it does not extend it. To add one entry to `services.blacklist`, repeat the defaults and add yours.
- **Durations**: `"90s"`, `"30m"`, `"24h"`, `"7d"`, `"2w"`. **Times**: `"HH:MM"`, 24-hour, system local time. **Windows**: `"HH:MM-HH:MM"` (may cross midnight, e.g. `"22:00-02:00"`).
- **Command lines** (`hooks.*`, `health.commands`, `notify.command`, `kernel.livepatch.command`): absolute path first, then arguments; split on whitespace; **no shell** (no pipes, quotes, `$VAR`, `&&`). Use a script for anything more.
- **Globs** (`tasks.*`, `services.*`): `*` and `?` as in shell globbing, matched against the whole name.

Not supported by the built-in TOML reader: inline tables, arrays of tables, floats, dates, multi-line strings.

---

## [general]

| key | type | default | |
|---|---|---|---|
| `general.backend` | string | `"auto"` | `auto`, `apt`, `dnf` or `pacman`. `auto` uses dnf if `/usr/bin/dnf` exists, otherwise apt, otherwise pacman. See "Arch Linux (pacman)" below. |
| `general.log_level` | string | `"info"` | `debug`, `info`, `warn`, `error`. `debug` also shows quiet repeat messages (e.g. each retry while a restart is deferred). |

## [update]: when and what

| key | type | default | |
|---|---|---|---|
| `update.interval` | duration | `"24h"` | Time between scheduled cycles, counted from the start of the last one. Minimum 5m. |
| `update.run_at` | time | `""` | Anchor cycles to a time of day. Needs `interval` of 24h or more. With an anchor the next run is *N* days after the last run at this time, where *N* is the interval in days. The very first run is the next occurrence of this time. Without an anchor the first run is 2 minutes after the daemon starts. |
| `update.jitter` | duration | `"0s"` | Random extra delay (0 up to this value) added to each scheduled run; picked at the start of every cycle. Spreads a fleet. Must be smaller than `interval`. Not applied to retries. |
| `update.window` | window | `""` | Scheduled cycles only **start** inside this window. A due cycle outside it simply waits. |
| `update.days` | list | `[]` | Scheduled cycles only start on these weekdays (`mon`..`sun` or full names, any case). Empty = every day. |
| `update.retry_interval` | duration | `"1h"` | After a **failed** cycle, the next attempt is this long after the failed one started. Minimum 1m. |
| `update.hold` | list | `[]` | Package names never upgraded automatically. apt: `apt-mark hold` (autopkg only unholds ones it set itself). dnf: `--exclude`. Holding a package that is not installed is only a warning. |
| `update.autoremove` | bool | `false` | Run `autoremove` after the upgrade. |
| `update.clean_cache` | bool | `false` | Run `apt-get clean` / `dnf clean packages` after the upgrade. |
| `update.security_only` | bool | `false` | dnf: `--security`. On apt it is ignored with a warning (apt has no equivalent that is safe to emulate). |
| `update.refresh_timeout` | duration | `"20m"` | Kills a hung metadata refresh. Minimum 1m. Refresh is safe to kill. |
| `update.upgrade_timeout` | duration | `"0s"` | `0` = no limit. Killing dpkg/rpm half way can corrupt the package database, so there is no limit by default. |

`window` and `days` apply to the **daemon's** scheduled cycles only; `autopkg update` always runs when you ask. Pausing (`autopkg pause`) stops scheduled cycles too.

## [tasks]: the install/remove queue

| key | type | default | |
|---|---|---|---|
| `tasks.max_attempts` | int | `3` | A task that fails this many times is parked as FAILED and skipped until `autopkg tasks retry`. |
| `tasks.protected` | list | see below | Globs of package names that tasks can **never remove or purge**. A trailing `:arch` on the package is ignored (`sudo:amd64` matches `sudo`). |
| `tasks.allow` | list | `[]` | If non-empty, tasks may only **install** names matching these globs. |
| `tasks.deny` | list | `[]` | Tasks may never **install** names matching these globs. |

Default `tasks.protected`: `sudo`, `openssh-server`, `openssh-clients`, `openssh`, `systemd`, `systemd-*`, `dpkg`, `apt`, `apt-get`, `dnf`, `yum`, `rpm`, `libc6`, `glibc`, `bash`, `coreutils`, `util-linux`, `login`, `kernel`, `kernel-core*`, `kernel-modules*`, `linux-image-*`, `linux-base`, `grub*`, `shim*`, and for Arch `pacman`, `pacman-*`, `linux`, `linux-lts`, `linux-zen`, `linux-hardened`, `linux-firmware`, `base`, `filesystem`, `archlinux-keyring`.

Policy is checked when a task is queued **and again when it runs**, so tightening the config also catches tasks queued earlier (they are parked as FAILED at once). Matching is on the name you typed; it cannot see what a package depends on.

## [safety]: fail-safes

| key | type | default | |
|---|---|---|---|
| `safety.min_free_var_mb` | int | `500` | Refuse to start a cycle if `/var` has less free space (MB). `0` = no check. |
| `safety.min_free_boot_mb` | int | `100` | Same for `/boot` (skipped if it does not exist). New kernels are what fills `/boot`. |
| `safety.max_removals` | int | `25` | Abort the cycle if the simulated upgrade would **remove** more packages than this. `0` = off. |
| `safety.max_upgrades` | int | `0` | Abort if it would upgrade more than this. `0` = off. |
| `safety.auto_repair` | bool | `true` | apt: if `dpkg --audit` reports a half-configured system (an interrupted earlier run), run `dpkg --configure -a`. If false, such a system is just refused. |
| `safety.abort_on_hook_failure` | bool | `true` | A failing `pre_update` or `pre_reboot` hook stops the operation. If false it is logged and ignored. |
| `safety.auto_cleanup` | bool | `true` | If `/var` or `/boot` is below its minimum, first free the package cache, then run `autoremove` (which drops old kernels) and re-check, instead of failing at once. Otherwise a full `/boot` would block every update, including the one that frees it. |
| `safety.quarantine` | bool | `true` | When an upgrade fails because particular packages could not be unpacked or configured, hold *those* back ("quarantine"), let everything else update, and flag them. Without it one bad package fails every cycle. See "When packages refuse to update" below. |
| `safety.quarantine_retry` | duration | `"3d"` | A quarantined package is tried again after this long; each repeated failure doubles the wait (maximum 30d). Minimum 1h. |
| `safety.stuck_after` | duration | `"3d"` | A package that is still upgradable after upgrades that reported success (kept back, blocked by dependencies, vanished from the repository) is flagged once it has been that way this long. Minimum 1h. |

`max_removals` also guards queued tasks and immediate installs: before a task or `apt install` in `now` mode runs, autopkg simulates it and refuses if it would remove protected packages or more than `max_removals` other packages.

`autopkg update -force` overrides `max_removals` and `max_upgrades` for that run. It does **not** override a failed simulation (broken dependencies): that always aborts.

## [hooks]

| key | type | default | |
|---|---|---|---|
| `hooks.pre_update` | command | `""` | Runs before anything is changed, e.g. a snapshot. Non-zero exit aborts the cycle (see `safety.abort_on_hook_failure`). |
| `hooks.post_update` | command | `""` | Runs at the end of every cycle, success or failure. Cannot fail the cycle. Gets `AUTOPKG_RESULT=ok\|failed`. |
| `hooks.pre_reboot` | command | `""` | Runs right before a kexec/reboot. Non-zero exit vetoes the restart; it stays pending. |
| `hooks.timeout` | duration | `"10m"` | Limit for each hook and each health command. Minimum 1s. |

Environment passed to hooks: `AUTOPKG_PHASE`, `AUTOPKG_BACKEND`, and for `post_update` also `AUTOPKG_RESULT`. The environment is otherwise scrubbed (`PATH=/usr/sbin:/usr/bin:/sbin:/bin`, `LC_ALL=C`).

## [services]: restarting services after an upgrade

| key | type | default | |
|---|---|---|---|
| `services.restart` | bool | `true` | Restart services still running outdated code (apt: `needrestart`, dnf: `dnf needs-restarting -s`). |
| `services.blacklist` | list | see below | Globs of unit names never restarted. `.service` is optional. `autopkg.service` is always excluded. |
| `services.include` | list | `[]` | If non-empty, **only** matching units are restarted. |
| `services.verify` | bool | `true` | A unit that was active before must be active again within `verify_timeout`; if not it is restarted once more; if still not, the cycle fails. |
| `services.verify_timeout` | duration | `"30s"` | |
| `services.restart_pause` | duration | `"0s"` | Wait between units. |

Default `services.blacklist`: `dbus.service`, `dbus-broker.service`, `systemd-*`, `user@*`, `getty@*`, `display-manager.service`, `gdm.service`, `sddm.service`, `lightdm.service`.

Units are restarted with `systemctl try-restart`, so a unit that is not running stays stopped.

## [health]: "did the update break anything?"

Runs after the service restarts (and again after the machine restarts itself). If it fails the cycle is marked failed and, with `abort_reboot_on_failure`, **no restart of the machine happens** that cycle (live patching is still allowed).

| key | type | default | |
|---|---|---|---|
| `health.services` | list | `[]` | Units that must be active. Names without `.service` are fine. |
| `health.commands` | list | `[]` | Commands that must exit 0 (absolute path, no shell). Each is limited by `hooks.timeout`. |
| `health.retries` | int | `3` | Attempts before declaring failure (services need a moment after a restart). At least 1. |
| `health.interval` | duration | `"10s"` | Pause between attempts. |
| `health.abort_reboot_on_failure` | bool | `true` | See above. |

## [kernel]: getting onto the new kernel

autopkg compares the running kernel (`/proc/sys/kernel/osrelease`) with the newest `vmlinuz-*` of the **same flavor** in `/boot` (so `-azure` never gets compared to `-generic`, rescue images are ignored). If a newer one is installed, it walks `kernel.strategy`. Separately, if the package manager says a reboot is required but the kernel is unchanged (glibc, systemd, microcode), only a plain reboot helps; that is governed by `reboot_if_required`.

| key | type | default | |
|---|---|---|---|
| `kernel.strategy` | list | `["livepatch","kexec","reboot"]` | Modes tried in order until one succeeds. `livepatch`: patch the running kernel. `kexec`: load the new kernel and jump into it. `reboot`: `systemctl reboot`. `none`: do nothing but record "restart pending". |
| `kernel.reboot_window` | window | `""` | `kexec`/`reboot` only start inside this window; otherwise the restart stays pending and the daemon retries every few minutes. Empty = any time. |
| `kernel.reboot_delay` | duration | `"1m"` | After the `wall` warning, wait this long. |
| `kernel.min_reboot_interval` | duration | `"6h"` | Loop guard: refuse another restart this soon after the last (a machine that keeps booting the old kernel would otherwise reboot nightly). |
| `kernel.reboot_if_required` | bool | `true` | Plain reboot when updates require it but the kernel did not change. If false it is only flagged as pending. |
| `kernel.defer_if_logged_in` | bool | `false` | Keep a restart pending while `who` shows anyone logged in. A permanent tmux/ssh session then blocks restarts forever. |
| `kernel.full_reboot_every` | duration | `"0s"` | `0` = off. Otherwise a **real reboot** is forced once the last full boot is older than this, even if no update is pending. Use it with `strategy = ["kexec", ...]`: kexec stays the normal way onto a new kernel, and this brings the machine through firmware now and then. Minimum 1h. See below. |

Checks before every kexec/reboot, in this order: not paused, not vetoed by a failed health check, inside `reboot_window`, nobody logged in (if enabled), new kernel image and initramfs exist and are non-empty, package database clean (apt), loop guard, `pre_reboot` hook, `wall` message, delay. `kexec` first tries `kexec -s` (kexec_file_load, works under Secure Boot) and falls back to the classic syscall; if kexec is unavailable the chain moves on to the next mode.

### Periodic full reboot (`kernel.full_reboot_every`)

kexec skips firmware, bootloader and hardware re-initialisation. Firmware updates, microcode loaded by the firmware, devices that need a power cycle and the bootloader only get exercised by a real reboot. With `full_reboot_every = "30d"`:

- A kernel update still goes in via your strategy (e.g. kexec).
- autopkg remembers when the machine last booted **through firmware**. A boot that followed a kexec it triggered does not count; any other boot (its own reboot, a manual reboot, power loss) does. The first time it runs it counts from the current boot.
- When that is older than the interval, a **plain reboot** is due, whatever the strategy says (except `none`, which only flags it). It obeys the same gates as any restart: `reboot_window`, pause, health veto, logged-in users, kernel/package readiness, `pre_reboot` hook, `reboot_delay`, loop guard. If it is due outside the window it stays pending and starts when the window opens.
- If a kernel update and a due full reboot coincide, one reboot does both; kexec is skipped.
- `autopkg status` shows the last full boot and when the next one is due.

### [kernel.livepatch]

| key | type | default | |
|---|---|---|---|
| `kernel.livepatch.sources` | list | `["repo","vendor"]` | Where live patches come from, tried in order; the first that succeeds wins. |
| `kernel.livepatch.command` | command | `""` | Used by the `command` source. |
| `kernel.livepatch.max_age` | duration | `"0s"` | If a newer kernel image has been waiting longer than this, a live patch alone is no longer accepted and the chain continues to `kexec`/`reboot`. `0` = never. |

Sources:

- **`repo`**: dnf only. Derives the patch package from the running kernel (`5.14.0-427.13.1.el9_4.x86_64` becomes `kpatch-patch-5_14_0-427_13_1`), checks it exists in the enabled repositories, installs `kpatch` and that package, runs `systemctl enable --now kpatch.service` so patches reload at boot, then requires `kpatch list` to show an *enabled* loaded module. No such package (kernel out of live-patch support, repo disabled) is a failure of this source, not of the cycle. Skipped on apt: Debian and Ubuntu do not ship live patches in their repositories.
- **`vendor`**: runs `kcarectl --update` (KernelCare) or `canonical-livepatch refresh`, whichever exists.
- **`command`**: runs `kernel.livepatch.command`. Exit 0 = patched. Required if `command` is in `sources`.

A live patch fixes the running kernel; it does not install the new image. Use `max_age` to bound how long you rely on it.

### Deprecated

`kernel.livepatch_command` (0.1) is still read: it sets `kernel.livepatch.command` and puts `command` first in `sources`, with a warning.

## [notify]

| key | type | default | |
|---|---|---|---|
| `notify.on` | list | `["failure","reboot","attention"]` | Events to report: `failure`, `success` (includes the first 10 package changes), `reboot` (restart starting / system came back), `pending` (a restart is waiting; sent when the reason changes, not every retry), `attention` (a package refuses to update, is quarantined or half-configured, or a repository cannot be reached; sent once per problem), `report` (after every cycle that changed packages: the update report with up to 25 changes, name and old -> new version). |
| `notify.command` | command | `""` | Run per event with `AUTOPKG_EVENT`, `AUTOPKG_MESSAGE`, `AUTOPKG_HOST` in its environment. 1 minute limit. |
| `notify.webhook_url` | string | `""` | `http(s)` URL; receives a JSON POST `{"event","host","message","time"}`. 15 second limit. |

Delivery problems are logged, never fatal. The same failure text as the previous cycle is reported once, and failures that look temporary (network trouble, a busy package lock) are retried after at most 15 minutes and only reported once they have happened three cycles in a row.

## [metrics]

| key | type | default | |
|---|---|---|---|
| `metrics.file` | path | `""` | Write Prometheus metrics (text exposition format) to this file, atomically, at daemon start, after every cycle and once a minute. Point it into node_exporter's textfile collector directory. Empty = off. `autopkg metrics` prints the same text on demand. The values come from the state file; no package manager is run to produce them. |

Metrics: `autopkg_last_success_timestamp_seconds`, `autopkg_last_cycle_ok`, `autopkg_failed_cycles_in_a_row`, `autopkg_next_run_timestamp_seconds`, `autopkg_paused`, `autopkg_cycle_running`, `autopkg_tasks{state}`, `autopkg_flagged_packages{kind}` and `autopkg_flagged_package{kind,name}`, `autopkg_repo_warnings`, `autopkg_restart_pending`, `autopkg_kernel_stale`, `autopkg_kernel_waiting_seconds`, `autopkg_last_full_boot_timestamp_seconds`, `autopkg_full_reboot_due_timestamp_seconds`, `autopkg_livepatch_last_applied_timestamp_seconds`, `autopkg_last_cycle_duration_seconds` / `_upgraded_packages` / `_removed_packages`, `autopkg_info{version,backend}`. Useful alerts: `time() - autopkg_last_success_timestamp_seconds > 3*86400`, `autopkg_flagged_packages > 0`, `autopkg_kernel_waiting_seconds > 7*86400`.

## [shim]

| key | type | default | |
|---|---|---|---|
| `shim.allow_readonly` | bool | `true` | Pass `search`, `show`, `info`, `list`, `policy`, simulations (`apt -s`) ... through to the real tool. |
| `shim.mode` | string | `"block"` | What `apt`/`apt-get`/`dnf`/`yum` `install`, `remove`, `purge`, `erase` do: `block` (refuse and explain), `queue` (becomes a task for the next cycle, exit 0), `now` (do it immediately, through autopkg; see below). |
| `shim.lock_wait` | duration | `"30m"` | Mode `now` and `autopkg install --now`: how long to wait for a running autopkg operation (a cycle, another install) before giving up. Minimum 1s. |
| `shim.then_update` | bool | `false` | Mode `now`: after the change, also run a full update cycle, **without** the kernel/restart step (so typing `apt install` never reboots the machine). |
| `shim.confirm` | bool | `true` | Mode `now`: on a terminal, ask `Continue? [Y/n]` unless `-y` / `--yes` / `--assume-yes` was given. Scripts (no terminal) are never asked. |
| `shim.allow_raw` | bool | `true` | Allow `autopkg raw <tool> ...`: the real tool, under the lock, logged to the system log. |
| `shim.message` | string | `""` | Extra line shown whenever a call is blocked. |
| `shim.auto_queue` | bool | `false` | **Deprecated**: `true` means `shim.mode = "queue"` (ignored if `mode` is set). |

The shim fails closed: a subcommand it does not recognise is blocked, and a broken config file means default (blocking) behaviour.

### `shim.mode = "now"`: install through autopkg

`sudo apt install htop` (or `dnf install`, `yum install`, `apt-get remove` ...) is carried out by autopkg itself, in the same careful steps as `autopkg install --now`:

1. policy check: `tasks.protected` / `allow` / `deny` (so `apt remove sudo` is still refused)
2. **wait for the run lock**: if an update cycle or another install is running in the background, say so and wait up to `shim.lock_wait`, then proceed. Nothing runs at the same time as anything else
3. preflight (free space, dpkg state), refresh the package lists (the "update" half)
4. the install / remove, with `-y` and non-interactive settings
5. queued tasks that this change made redundant are dropped, so the next cycle does not repeat them
6. services that now run stale libraries are restarted (the usual `services.*` rules, including the blacklist and verification)
7. with `shim.then_update = true`: a full update cycle, minus the kernel step

Only what can be done faithfully is handled: **plain package names**. Versions (`foo=1.2`), local files (`./x.deb`), repository options (`--enablerepo`, `-t`, `--no-install-recommends`, ...) are refused with an explanation rather than silently dropped; use `autopkg raw` for those. Changing packages needs root; run it with `sudo`. Anything autopkg starts itself (hooks, health checks) bypasses the shim automatically, so hooks can call `apt` without deadlocking on the lock autopkg holds.

---

## When packages refuse to update

autopkg expects things to go wrong and keeps one bad package from stopping the rest of the machine from being patched. Everything below shows up in `autopkg status`, `autopkg doctor` and (event `attention`) in notifications.

| situation | what autopkg does |
|---|---|
| A package **fails to unpack or configure** during the upgrade (a failing postinst, a file conflict). dpkg/rpm carry on with the other packages, but the command exits non-zero | The failed package is put in **quarantine** (held back; for apt with `apt-mark hold`, for dnf with `--exclude`). If everything else is already updated the cycle counts as a success; otherwise the upgrade is retried once without it. It is tried again after `quarantine_retry`, with doubling waits. `autopkg quarantine release PKG` retries it at the next cycle |
| A package is **half-configured** from an earlier run (`dpkg --audit`) | `dpkg --configure -a` is attempted (`safety.auto_repair`). If that does not help, the package is flagged `HALF-CONFIGURED` and the cycle **continues**: apt upgrades everything else around it. Only if a *protected* core package (kernel, libc, systemd, dpkg ...) is broken, or more than five packages are, does the cycle stop. A restart is only refused if a protected package is broken |
| After a *successful* upgrade a package is **still upgradable** (kept back, held by dependencies, dropped from the repo, phased) | Remembered per cycle; flagged `WON'T UPDATE` after `stuck_after`. Held and quarantined packages are not counted |
| A repository **cannot be fetched** but `apt-get update` still exits 0 | The error lines are shown as `REPOSITORY` warnings and reported once, because updates from that source silently stop |
| **Disk is nearly full** | Cache is cleaned, then `autoremove` runs, then the space is checked again (`auto_cleanup`) |
| A queued task or `apt install` would **remove protected packages** or very many others | Refused after a simulation |
| **Temporary failures**: network down, apt lock held by another process | Retried after at most 15 minutes; reported only if it happens three cycles in a row |
| autopkg's own **bug** (a panic) in a cycle or a daemon tick | Recovered: logged with a stack trace, counted as a failed cycle, the daemon keeps running |
| **State file** truncated or corrupt | Moved aside as `state.json.corrupt-<time>` (the last three are kept), a clean state is started and an error is logged. The task queue, pause and history are lost, patching is not |
| **Clock** wrong (a machine that boots believing it is 1970 or 2030) | Nothing is scheduled until the clock is after 2024-01-01; timestamps recorded in the future are repaired, so updates and restarts are not postponed for years |
| State **cannot be written** (disk full, read-only) | At most one cycle is started every 5 minutes no matter what the schedule says, so a broken disk cannot cause an update storm |
| A restart was requested but the machine **did not restart** | Detected through `boot_id`; reported as a failure |
| `apt-get`/`dnf` output piped to something that exits (`autopkg update \| head`) | The package manager never sees a broken pipe: output is drained and kept, so dpkg is not killed half way |
| Ctrl-C at the terminal | The package manager runs in its own process group; autopkg stops *waiting* but lets the current operation finish |

---

## Arch Linux (pacman)

`general.backend = "pacman"` (or `auto` on a system with only pacman). Official repositories only: **the AUR is not supported**. pacman differs from apt and dnf in ways that autopkg handles for you:

| topic | behaviour on Arch |
|---|---|
| **No partial upgrades** | Arch does not support installing a package on freshly synced databases without upgrading everything. Therefore **queued tasks run after the full upgrade**, and `autopkg install --now` / `shim.mode = "now"` do **upgrade everything, then install** (the usual `safety.max_*` limits apply to that upgrade; a warning is logged). Removals do not need an upgrade |
| Holds, quarantine | `update.hold` and quarantined packages become `pacman --ignore a,b`. A file conflict aborts pacman's whole transaction, so isolating the guilty package and running again is exactly what is needed |
| Failed packages | recognised from pacman's messages: `<pkg>: <file> exists in filesystem`, `unable to satisfy dependency ... required by <pkg>`, `installing <pkg> breaks dependency`, `failed retrieving file '<pkg>-<ver>.pkg.tar...'` |
| Removals | pacman never removes conflicting packages with `--noconfirm` (it fails instead), so an upgrade cannot silently remove anything; `safety.max_removals` guards `autopkg remove` and queued removals, which are simulated with `pacman -Rp` first |
| Keyring | if `archlinux-keyring` is upgradable it is upgraded first, alone (Arch's own advice) |
| Kernels | the version is not in `/boot`; autopkg reads `/usr/lib/modules/<version>/vmlinuz` and the initramfs `/boot/initramfs-<pkgbase>.img` (pkgbase from `/usr/lib/modules/<version>/pkgbase`), so `linux`, `linux-lts`, `linux-zen` are told apart by flavor. kexec and reboot work as elsewhere |
| Reboot required | pacman deletes the running kernel's `/usr/lib/modules/<running>` when the kernel package is upgraded; a missing directory for the running kernel means a restart is due |
| Live patching | none on Arch: the `repo` source is skipped (use `command` if you have your own) |
| Stale lock | a killed pacman leaves `/var/lib/pacman/db.lck`. The preflight removes it when **no pacman process is running** (`safety.auto_repair`); with a pacman running, the cycle waits (reported as a temporary failure) |
| `.pacnew` files | configuration files an upgrade could not merge are listed as a to-do in `autopkg status` / `doctor`, reported once as an `attention` event, and counted in `autopkg_notices` |
| `security_only` | not supported (Arch has no security-only upgrades); ignored with a warning |
| Cache | `update.clean_cache` uses `paccache -r -k2` (package `pacman-contrib`); `pacman -Sc` is deliberately not used because with `--noconfirm` it also drops unused sync databases |
| Services | `needrestart` (package of the same name in `extra`) is used if installed |
| Shim | `/usr/local/bin/pacman` is linked too. Queries (`-Q...`), `-Ss -Si -Sl -Sg -Sp`, `-F` pass through. Modes `queue`/`now` handle `-S pkg...` (plain names) and `-R pkg...` / `-Rn pkg...`; `-Sy`, `-Su`, `-Syu`, `-Rs`, `-U` and unknown options are refused with a hint |
| Package lists | a cycle syncs with `pacman -Sy` and upgrades in the same cycle. If a cycle is aborted in between (for instance by a safety limit) the databases stay newer than the system, so run `autopkg update` (or `pacman -Syu`), never a bare `pacman -S foo`, until it has completed |
