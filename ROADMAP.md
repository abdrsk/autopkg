# Roadmap

`[x]` done, `[~]` in progress, `[ ]` not started. Items are roughly in priority order within each group.

## Done in 0.7
- [x] **pacman (Arch Linux)**, official repositories

## Done in 0.6
- [x] **Live patch status**: `autopkg status` shows what is patched (kpatch modules, Canonical Livepatch, KernelCare) and how long a newer kernel image has been waiting
- [x] **`autopkg plan`**: what the next cycle would do (tasks, upgrades, limits, restarts, kernel action), read-only
- [x] **`autopkg why`**: plain-words explanation of why no update / no restart happened
- [x] **Update report**: before/after package list (name, old and new version) in history and notifications
- [x] **Metrics**: Prometheus textfile (`autopkg metrics`, `[metrics] file`)
- [x] **Crash recovery**: a cycle journal; an interrupted cycle is detected, reported with the step it died in, and resumed by the next cycle

## Next: validate what exists
- [ ] Real-machine tests in VMs (Rocky/Alma/Fedora: dnf backend, `needs-restarting`, kpatch, real kexec and reboot)
- [ ] CI: `go test -race`, plus container integration tests on Debian, Ubuntu, Rocky, Fedora incl. the failing-postinst scenario
- [ ] Elivepatch as a first-class live patch source (once its client's real command line is known)

## Small, high value
- [ ] Shell completion and a man page
- [ ] Drop-in config: `/etc/autopkg/conf.d/*.toml`
- [ ] Per-service restart commands (e.g. `nginx reload` instead of restart)
- [ ] Webhook signing (HMAC, secret read from a file)
- [ ] Metrics over HTTP (loopback listener) in addition to the textfile

## Medium
- [ ] Built-in snapshots and rollback (btrfs, LVM, ZFS, snapper; `autopkg rollback`, `dnf history undo`)
- [ ] Approval mode: download and simulate, wait for `autopkg approve`
- [ ] Freeze periods: blackout dates, calendar-style schedules
- [ ] Safe version-pinned installs (`foo=1.2`, local `.deb`/`.rpm` with checksums)
- [ ] Task scheduling: `autopkg install --at ...`, task dependencies
- [ ] Better apt security-only mode (security pocket / debsecan)
- [ ] Own stale-service detection without needrestart (deleted libraries in `/proc/*/maps`)
- [ ] Boot verification: confirm the new kernel booted, fall back after repeated failed boots (systemd boot counting)
- [ ] Hang watchdog: alert if a cycle runs far longer than usual

## Larger or speculative
- [ ] Fleet coordination: one machine in a group restarts at a time, load balancer drain, Kubernetes cordon hooks
- [ ] Canary rollouts
- [ ] More package managers: zypper (SUSE kernel-livepatch), apk; snap and flatpak refresh control
- [ ] AUR support for Arch (needs a helper such as paru/yay, built as an unprivileged user; deliberately left out of the first pacman version)
- [ ] Firmware and microcode updates (fwupd) with the same gates as kernel restarts
- [ ] TUI or small web status page
- [ ] Signed releases, SBOM, reproducible builds
- [ ] CVE awareness: how many known-vulnerable packages remain
- [ ] `autopkg init` wizard with profiles (web, database, fleet)
