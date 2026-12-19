#!/bin/sh
# EXAMPLE pre_update hook: snapshot the root filesystem before an update, so a
# bad update can be rolled back. Adapt before use; not tested on real volumes.
#   [hooks]
#   pre_update = "/usr/local/lib/autopkg/hooks/snapshot.sh create 3 5G"
#   usage: snapshot.sh create [KEEP] [LVM_SNAPSHOT_SIZE]
set -eu
[ "${1:-create}" = create ] || { echo "usage: $0 create [keep] [size]" >&2; exit 2; }
keep=${2:-3}
size=${3:-5G}
stamp=$(date +%Y%m%d-%H%M%S)
fstype=$(findmnt -no FSTYPE /)

case "$fstype" in
  btrfs)
    dir=/.autopkg-snapshots
    mkdir -p "$dir"
    btrfs subvolume snapshot -r / "$dir/root-$stamp"
    ls -1d "$dir"/root-* | sort | head -n "-$keep" | while read -r old; do
      btrfs subvolume delete "$old"
    done
    ;;
  *)
    src=$(findmnt -no SOURCE /)
    if lvs --noheadings "$src" >/dev/null 2>&1; then
      vg=$(lvs --noheadings -o vg_name "$src" | tr -d ' ')
      lv=$(lvs --noheadings -o lv_name "$src" | tr -d ' ')
      lvcreate -s -L "$size" -n "autopkg-$stamp" "$vg/$lv"
      lvs --noheadings -o lv_name "$vg" | tr -d ' ' | grep '^autopkg-' | sort | head -n "-$keep" | while read -r old; do
        lvremove -f "$vg/$old"
      done
    else
      echo "snapshot.sh: no btrfs or LVM root detected ($fstype on $src); nothing to snapshot" >&2
      exit 1
    fi
    ;;
esac
