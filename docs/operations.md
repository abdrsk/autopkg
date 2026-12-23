# Operating autopkg

## Where things are

| what | where |
|---|---|
| config | `/etc/autopkg/config.toml` (`autopkg default-config` prints the documented defaults) |
| state (queue, history, pause, restart bookkeeping) | `/var/lib/autopkg/state.json` (mode 0600) |
| lock | `/run/autopkg.lock` (one package operation at a time: daemon, `update`, `install --now`, `raw`) |
| daemon log | `journalctl -u autopkg` |
| audit trail (blocked calls, raw calls, `--now`, pause) | `journalctl -t autopkg` |
| binary / shims | `/usr/local/sbin/autopkg`; `/usr/local/bin/{apt,apt-get,dnf,yum}` are symlinks to it |
| hook examples | `/usr/local/lib/autopkg/hooks/` |

Exit codes: `0` success, `1` error, `2` usage.

## Day to day

```sh
autopkg status            # last/next run, kernel, live patch state, pending restart, queue, packages needing attention
autopkg status -json      # same, for monitoring
autopkg plan              # what the NEXT cycle would do (read-only; -refresh fetches fresh package lists first)
autopkg why               # plain words: why did / didn't an update or restart happen?
autopkg history -v        # recent cycles with outcome, error and the packages that changed (name, old -> new)
autopkg metrics           # Prometheus metrics (or set [metrics] file)
autopkg doctor            # what weakens this setup
autopkg install htop      # queue; runs at the next cycle (or: autopkg update)
autopkg tasks             # the queue; FAILED entries show the last error
autopkg pause 3d          # change freeze: no scheduled cycles, no automatic restarts
autopkg resume
```

`autopkg -dry-run <command>` works for every command that does something and logs what it would run.

## Reading `status`, `plan` and `why`

- `status` shows **live patch** state straight from the tools (`kpatch list`, `canonical-livepatch status`, `kcarectl --info`: best effort, shown as "state unknown" if the output is not understood), when autopkg last applied live patches, and how long a newer kernel image has been waiting, including the date a real restart is forced (`kernel.livepatch.max_age`).
- `plan` runs the same checks a cycle would (task policy and simulation, the upgrade simulation and limits, which services would restart and which are blacklisted, the kernel decision and whether a restart would have to wait) and changes nothing.
- `why` lists only facts about this machine right now: daemon not running, paused, a cycle running (and its step), window/days gating with the time it opens, the last failure, quarantined or broken packages, and for restarts every gate that is closed (pause, window, logged-in users, loop guard, kernel not ready, live patches covering) or "nothing blocks it".
- `history -v` is the **update report**: the packages that really changed during each cycle, from a before/after snapshot of what is installed, so it also covers tasks, partial progress around a failed package, and autoremove. The same list goes into the `success` notification (first 10) and the `report` notification (first 25).

## Crash recovery

While a cycle runs it records the step it is in (`preflight`, `refresh`, `tasks`, `plan`, `upgrade`, ...) in the state file. If autopkg is killed, crashes, or the machine loses power mid-cycle, the **next** cycle (or the daemon, within 30 seconds) finds that record and:

1. reports it: the history entry is marked `INTERRUPTED` with the step, a `failure` notification is sent once, and `status` / `why` mention it;
2. tells apart a crash from the restart autopkg itself asked for (a cycle that ends in a reboot is not a failure);
3. starts a fresh cycle soon (within 15 minutes, as for temporary failures) instead of waiting out the full retry interval. Every step is safe to repeat, and the package database is checked and repaired first, which is what an interrupted dpkg/rpm run needs.

## Packages needing attention

`autopkg status` ends with a "needs attention" block when something is wrong that autopkg could not fix itself:

| label | meaning | what to do |
|---|---|---|
| `QUARANTINED` | the package failed to install or configure; it is held back and retried later | read the reason, fix the cause (often a broken postinst script or a file conflict), then `autopkg quarantine release PKG` |
| `HALF-CONFIGURED` | dpkg could not finish configuring it | `dpkg --audit`, then `dpkg --configure PKG` and read the error |
| `WON'T UPDATE` | still upgradable after upgrades "succeeded" | `apt-get -s dist-upgrade` (look at "kept back") or `dnf upgrade --assumeno`; usually a dependency or a repository problem; `apt-mark showhold` for holds you forgot |
| `REPOSITORY` | a package source could not be fetched | check network, mirror, GPG key |

You are notified once per problem (event `attention`). It disappears from the list by itself when the cause is gone.

## "Why did / didn't it ...?"

| question | look at |
|---|---|
| ... run last night? | `autopkg status` (next run), `update.window` / `update.days` (a due cycle outside them waits), `autopkg status` shows `PAUSED`, `journalctl -u autopkg` |
| ... not restart the machine? | `autopkg status` shows `restart: PENDING (<reason>)`. Reasons: outside `reboot_window`, paused, health check failed, users logged in, new kernel not ready (no initramfs), restart loop guard, `strategy = ["none"]`, `reboot_if_required = false`, `pre_reboot` hook said no |
| ... restart the machine at all? | `journalctl -u autopkg -t autopkg`; the `wall` message; notification `reboot` |
| ... refuse an upgrade? | `autopkg history`: `max_removals` / `max_upgrades`, free space, hook failure, `dpkg` not clean |
| ... not install my package? | `autopkg tasks`: parked as FAILED, or refused by `tasks.allow` / `tasks.deny` |
| ... not restart service X? | blacklist, `services.include`, or it was not running (`try-restart`) |
| ... the shim let a command through? | read-only commands are allowed (`shim.allow_readonly`); absolute paths and `sudo` on RHEL bypass it (see README) |

## Problems and fixes

**A cycle failed.** `autopkg history` shows the error. Fix the cause, then `autopkg update` (or wait for the retry, `update.retry_interval`). An identical failure is reported once; a different one is reported again.

**"another autopkg operation is running".** Something holds the lock: a cycle in progress (`journalctl -u autopkg -f`) or a manual command. Locks vanish if the process dies, so a stale lock does not happen.

**apt/dpkg is half configured.** With `safety.auto_repair = true` the next cycle runs `dpkg --configure -a` itself. To do it by hand: `autopkg raw apt-get -f install`, or `dpkg --configure -a`.

**Disk full.** The cycle refuses to start below `safety.min_free_var_mb` / `min_free_boot_mb`. Free space (old kernels: `autopkg raw apt-get autoremove`; or set `update.autoremove = true` and `update.clean_cache = true`).

**A task is FAILED.** `autopkg tasks` shows why. Fix, then `autopkg tasks retry`, or `autopkg tasks cancel ID`.

**The machine did not come back on the new kernel.** autopkg will not restart again within `kernel.min_reboot_interval` (the loop guard) and says so. Check the bootloader default entry; then `autopkg kernel`.

**A restart is pending and I want it now.** `autopkg kernel` (still obeys window / pause / checks). To ignore the window, reboot yourself: `systemctl reboot`. autopkg notices at the next tick.

**`apt install` says "waiting for another autopkg operation".** (`shim.mode = "now"`) A cycle or another install holds the lock; yours runs right after, up to `shim.lock_wait`. Check with `journalctl -u autopkg -f`.

**I need to run apt/dnf/pacman directly.** `autopkg raw apt-get <args>` / `autopkg raw dnf <args>`: same tool, under the lock, logged. If `shim.allow_raw = false`, use the absolute path (`/usr/bin/apt-get`) knowing it is unlocked and unlogged.

**Rolling back an update.** autopkg does not roll back by itself. Use the snapshot your `pre_update` hook made, or `dnf history undo <id>` / reinstall the previous package versions. This is why `[hooks] pre_update` with a snapshot is recommended.

## Upgrading autopkg itself

Unzip the new release and run `sudo ./install.sh` again. The binary, unit file and shims are replaced; **your `/etc/autopkg/config.toml` and `/var/lib/autopkg` are kept**. Then `autopkg check-config && systemctl restart autopkg`. New releases add options with the old behaviour as default, so an existing config keeps working; `autopkg default-config` shows everything that exists.

## Removing it

`sudo ./uninstall.sh` removes the service, binary and shims, and keeps config and state. Re-enable your distro's own updater if you want one (`unattended-upgrades`, `dnf-automatic`).

## Environment variables (testing)

`AUTOPKG_CONFIG`, `AUTOPKG_STATE_DIR`, `AUTOPKG_RUN_LOCK`, `AUTOPKG_BOOT_DIR`, `AUTOPKG_VAR_DIR` override the paths above. They exist for tests; do not set them in production (the shim honours `AUTOPKG_CONFIG` too, and the shim is advisory anyway).
