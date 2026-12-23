#!/bin/sh
# Installs autopkg. Run as root from the unpacked zip.
#   ./install.sh [--enable] [--disable-competitors]
#     --enable               enable and start the service now
#     --disable-competitors  disable apt-daily*, unattended-upgrades, dnf-automatic timers
set -eu

ENABLE=0; COMPETE=0
for a in "$@"; do
  case "$a" in
    --enable) ENABLE=1 ;;
    --disable-competitors) COMPETE=1 ;;
    *) echo "unknown option $a" >&2; exit 2 ;;
  esac
done
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }
here=$(cd "$(dirname "$0")" && pwd)

case "$(uname -m)" in
  x86_64)  bin="$here/dist/autopkg-linux-amd64" ;;
  aarch64) bin="$here/dist/autopkg-linux-arm64" ;;
  *) bin="" ;;
esac
if [ -z "$bin" ] || [ ! -x "$bin" ]; then
  command -v go >/dev/null || { echo "no prebuilt binary for $(uname -m) and no Go toolchain; see README" >&2; exit 1; }
  (cd "$here" && CGO_ENABLED=0 go build -trimpath -o dist/autopkg-local .)
  bin="$here/dist/autopkg-local"
fi

install -D -m 0755 "$bin" /usr/local/sbin/autopkg
install -d -m 0755 /etc/autopkg
if [ -e /etc/autopkg/config.toml ]; then
  echo "keeping your existing /etc/autopkg/config.toml (new defaults: autopkg default-config)"
else
  /usr/local/sbin/autopkg default-config > /etc/autopkg/config.toml
  chmod 0644 /etc/autopkg/config.toml
fi
install -D -m 0644 "$here/packaging/autopkg.service" /etc/systemd/system/autopkg.service
install -D -m 0644 "$here/README.md" /usr/local/share/doc/autopkg/README.md
install -d -m 0755 /usr/local/share/doc/autopkg/docs /usr/local/share/doc/autopkg/examples
install -m 0644 "$here"/docs/*.md /usr/local/share/doc/autopkg/docs/
install -m 0644 "$here"/examples/*.toml /usr/local/share/doc/autopkg/examples/
install -d -m 0700 /var/lib/autopkg
install -d -m 0755 /usr/local/lib/autopkg/hooks
install -m 0755 "$here"/packaging/hooks/*.sh /usr/local/lib/autopkg/hooks/

# The shim: /usr/local/bin/{apt,apt-get,dnf,yum} -> autopkg. Never overwrite a real file.
for t in apt apt-get dnf yum pacman; do
  [ -e "/usr/bin/$t" ] || continue
  if [ -e "/usr/local/bin/$t" ] && [ ! -L "/usr/local/bin/$t" ]; then
    echo "skipping /usr/local/bin/$t: exists and is not a symlink" >&2; continue
  fi
  ln -sf /usr/local/sbin/autopkg "/usr/local/bin/$t"
  echo "shim: /usr/local/bin/$t"
done

if [ "$COMPETE" = 1 ] && [ -d /run/systemd/system ]; then
  for u in apt-daily.timer apt-daily-upgrade.timer unattended-upgrades.service dnf-automatic.timer dnf-automatic-install.timer dnf-automatic-notifyonly.timer; do
    systemctl disable --now "$u" 2>/dev/null && echo "disabled $u" || true
  done
fi

HAVE_SYSTEMD=0; command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ] && HAVE_SYSTEMD=1
[ "$HAVE_SYSTEMD" = 1 ] && systemctl daemon-reload || echo "note: systemd not running here; start the daemon with: autopkg daemon"
/usr/local/sbin/autopkg check-config >/dev/null && echo "config OK"

if [ "$ENABLE" = 1 ] && [ "$HAVE_SYSTEMD" = 1 ]; then
  systemctl enable --now autopkg.service
  echo "autopkg is running: journalctl -u autopkg -f"
else
  echo
  echo "Installed. Docs and examples: /usr/local/share/doc/autopkg/"
  echo "Review /etc/autopkg/config.toml, then:"
  echo "  autopkg doctor                 # what weakens this setup on this host"
  echo "  autopkg -dry-run update        # see what a cycle would do"
  echo "  systemctl enable --now autopkg"
fi

command -v needrestart >/dev/null || [ -x /usr/bin/dnf ] || echo "note: install 'needrestart' so service restarts work on apt systems"
