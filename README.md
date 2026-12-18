# autopkg

A Go wrapper around **apt** and **dnf** that keeps a server patched without anyone touching the package manager.

- Runs on the system clock and updates every *n* hours/days (`/etc/autopkg/config.toml`)
- Blocks manual `apt` / `apt-get` / `dnf` / `yum` calls with a PATH shim
- Has a task queue (installs/removals) that runs as part of each update, and can also be driven manually via `autopkg`
- Restarts services that run outdated libraries (with a configurable blacklist)
- Brings the machine onto the new kernel via live patch → kexec → reboot (configurable chain, window and delay)
- Single static binary, standard library only, no runtime dependencies

## Install

```sh
unzip autopkg-0.1.0.zip && cd autopkg
sudo ./install.sh --disable-competitors     # add --enable to start the service immediately
sudo $EDITOR /etc/autopkg/config.toml
autopkg check-config
sudo autopkg -dry-run update                # shows every command a cycle would run
sudo systemctl enable --now autopkg
```

Prebuilt binaries for linux/amd64 and linux/arm64 are in `dist/`. Or build: `make dist` (needs Go 1.21+).
Recommended packages: `needrestart` (Debian/Ubuntu) for service restarts, `kexec-tools` for the kexec strategy, `dnf-plugins-core` on dnf4 systems for `needs-restarting`.

## Commands

| command | what it does |
|---|---|
| `autopkg daemon` | the scheduler (what the systemd unit runs; `systemctl reload autopkg` re-reads config) |
| `autopkg update` | run a full cycle now |
| `autopkg install [--now] PKG…` | queue an install for the next cycle, or do it immediately |
| `autopkg remove [--now] PKG…` | same, for removal |
| `autopkg tasks [list\|cancel ID\|retry\|clear]` | manage the queue |
| `autopkg status` | last/next run, queue, running vs newest kernel, pending restart |
| `autopkg check-config` | validate config (unknown keys and bad values are errors) |
| `autopkg raw TOOL ARGS…` | logged, locked escape hatch to the real `apt-get`/`dnf` (`shim.allow_raw`) |
| `-dry-run` (global flag) | log commands instead of running them; state is not modified |

## What one cycle does

1. refresh package metadata (abort on failure)
2. apply holds (`apt-mark hold`, or `--exclude=` for dnf)
3. run queued tasks in order; a task that fails `max_attempts` times is parked as FAILED (`autopkg tasks retry`)
4. full upgrade (`apt-get dist-upgrade`, so new kernel packages actually install; `dnf upgrade`)
5. restart services reported by `needrestart` / `dnf needs-restarting -s`, minus the blacklist
6. kernel: if a newer kernel is installed than the running one, walk `kernel.strategy` in order
   - `livepatch`: run `kcarectl --update` / `canonical-livepatch refresh` (or `livepatch_command`). Patches the *running* kernel; no restart.
   - `kexec`: `kexec -l` the new kernel and `systemctl kexec`. Skips firmware and bootloader. Falls through if kexec-tools or the initrd is missing.
   - `reboot`: `systemctl reboot`
   - `none`: only flag "restart pending" in `autopkg status`

   `kexec` and `reboot` respect `reboot_window` (a restart is deferred and the daemon retries every 30 s until the window opens), warn with `wall`, wait `reboot_delay`, and are refused if the last restart was less than `min_reboot_interval` ago (loop guard for a box that keeps booting the old kernel).
   If updates need a reboot but the kernel is unchanged (glibc, systemd…), `reboot_if_required` triggers a plain reboot.

If step 1 or 4 fails, nothing after it runs: no service restarts or reboots on top of a half-upgraded system. A failed cycle is retried after `retry_interval`.

Safety properties: all package/command arguments are passed as argv (never a shell); package names are validated; real binaries are called by absolute path with a scrubbed environment; one flock serializes the daemon, manual commands and the shim; SIGTERM never interrupts dpkg/rpm mid-run (the unit has `TimeoutStopSec=30min`); a missing config means defaults, a *broken* config makes the CLI refuse to run and the shim keep blocking.

## The shim, and its limits

`install.sh` symlinks `/usr/local/bin/{apt,apt-get,dnf,yum}` to `autopkg`. Read-only calls (`apt search`, `dnf info`, `apt-get -s install …`) pass straight through; everything else, including anything it doesn't recognise, is refused with instructions. With `shim.auto_queue = true`, `apt install foo` becomes a queued task instead.

This is **advisory**, as discussed:
- `/usr/bin/apt-get` by absolute path, `ansible`'s apt/dnf modules, `dpkg -i`, `rpm -i`, `pip`, and anything that runs as a different PATH all bypass it.
- On RHEL/Fedora, `sudo` uses `secure_path`, which doesn't include `/usr/local/bin`, so `sudo dnf …` skips the shim. Fix with a drop-in (`visudo -f /etc/sudoers.d/autopkg`): `Defaults secure_path="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"`.
- Scripts that call `apt-get install` (cloud-init, Dockerfiles, vendor installers) will now fail unless you use `auto_queue` or `autopkg raw`.
- Disable the distro's own updaters so they don't fight over the lock: `install.sh --disable-competitors` handles `apt-daily*`, `unattended-upgrades` and `dnf-automatic*`.

## Honest caveats

- "Never a security vuln" is the goal, not a guarantee: held packages, software installed outside the package manager, a deferred reboot window, and kernels without live-patch coverage all leave gaps. `autopkg status` shows pending restarts; watch it.
- Live patching needs a vendor client (KernelCare, Canonical Livepatch); `kpatch` alone is not auto-detected. A live-patched box still runs the *old image* until its next real restart.
- `kexec` can fail under Secure Boot lockdown or with some drivers; that's what the fallback chain is for. Test it once while you're at the console.
- Fully automatic updates occasionally break things. Use `update.hold`, snapshot your VM/volume, and consider `autopkg -dry-run update` first.
- apt `hold` entries that autopkg set are removed again if you drop them from `update.hold`; holds you set by hand are untouched.

## Testing status

Unit tests (`make test`) cover the TOML/config parser, scheduling, reboot windows, kernel version/flavor logic, shim classification, task lifecycle, lock behaviour, failed-upgrade abort and the kernel strategy chain with a fake runner. End-to-end on Ubuntu 24.04 (apt): queueing, real `install --now`, dry-run cycle, shim block/pass-through, lock contention, daemon start/stop.
**Not yet exercised on real hardware:** the dnf backend, a real kexec/reboot/live-patch, and `needrestart`/`needs-restarting` against live output. Try those in a VM first.

## Layout

```
main.go app.go daemon.go     CLI, update cycle, scheduler
backend.go                   apt + dnf implementations (Backend interface)
kernel.go services.go        kernel strategy chain, service restarts
shim.go                      the blocking shim
config.go toml.go            config + minimal TOML parser
state.go lock.go runner.go   persisted state (/var/lib/autopkg), flock, command runner
packaging/                   install.sh, uninstall.sh, systemd unit, example config
```
