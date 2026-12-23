#!/bin/sh
# Removes autopkg and its shims. Keeps /etc/autopkg and /var/lib/autopkg.
set -eu
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }
HAVE_SYSTEMD=0; command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ] && HAVE_SYSTEMD=1
[ "$HAVE_SYSTEMD" = 1 ] && systemctl disable --now autopkg.service 2>/dev/null || true
for t in apt apt-get dnf yum pacman; do
  [ "$(readlink "/usr/local/bin/$t" 2>/dev/null)" = /usr/local/sbin/autopkg ] && rm -f "/usr/local/bin/$t" && echo "removed shim $t"
done
rm -f /etc/systemd/system/autopkg.service /usr/local/sbin/autopkg
rm -rf /usr/local/share/doc/autopkg /usr/local/lib/autopkg
[ "$HAVE_SYSTEMD" = 1 ] && systemctl daemon-reload || true
echo "removed. Re-enable unattended-upgrades / dnf-automatic yourself if you want them back."
