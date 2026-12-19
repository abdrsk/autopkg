#!/bin/sh
# Removes autopkg and its shims. Keeps /etc/autopkg and /var/lib/autopkg.
set -eu
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }
systemctl disable --now autopkg.service 2>/dev/null || true
for t in apt apt-get dnf yum; do
  [ "$(readlink "/usr/local/bin/$t" 2>/dev/null)" = /usr/local/sbin/autopkg ] && rm -f "/usr/local/bin/$t" && echo "removed shim $t"
done
rm -f /etc/systemd/system/autopkg.service /usr/local/sbin/autopkg
rm -rf /usr/local/share/doc/autopkg /usr/local/lib/autopkg
systemctl daemon-reload
echo "removed. Re-enable unattended-upgrades / dnf-automatic yourself if you want them back."
